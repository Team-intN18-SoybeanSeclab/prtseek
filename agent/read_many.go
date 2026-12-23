package agent

// read_many is a bounded, read-only batch file tool for long-horizon agents.
// It lets a model request independent files in one tool round while keeping
// path resolution confined to the current run directory. The tool deliberately
// does not replace Read, because Read still provides the richer single-file
// navigation behavior used for follow-up inspection.

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/Autumn-27/norma/permission"
	actool "github.com/Autumn-27/norma/tool"
)

const (
	readManyMaxInputBytes = 512 << 10
	readManyMaxFiles      = 16
	readManyDefaultChars  = 16000
	readManyMaxChars      = 64000
	readManyMaxTotalBytes = 1 << 20
	readManyMaxPathChars  = 4096
	readManyParallelism   = 8
)

type readManyInput struct {
	Paths    []string `json:"paths"`
	MaxChars int      `json:"max_chars"`
}

type readManyRecord struct {
	Path      string `json:"path"`
	OK        bool   `json:"ok"`
	Bytes     int    `json:"bytes,omitempty"`
	Truncated bool   `json:"truncated,omitempty"`
	Content   string `json:"content,omitempty"`
	Error     string `json:"error,omitempty"`
}

// readManyTool returns an independently safe tool value. It is added to every
// local agent's base tool set, and remains outside the editable domain catalog.
func readManyTool() actool.CoreTool {
	return actool.Build(actool.Spec{
		Name:        "read_many",
		Description: "并行读取当前工作目录内的多个文本文件。paths 可用相对路径或当前工作目录内的绝对路径，最多16个文件。每个文件有界返回内容，超出部分标记 truncated；需要完整原文时使用 Read 或返回的产物路径。只读，不执行命令，不解析工作目录外路径。",
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"paths": map[string]any{
					"type": "array", "minItems": 1, "maxItems": readManyMaxFiles,
					"items": map[string]any{"type": "string", "minLength": 1},
				},
				"max_chars": map[string]any{"type": "integer", "minimum": 1000, "maximum": readManyMaxChars, "default": readManyDefaultChars},
			},
			"required":             []string{"paths"},
			"additionalProperties": false,
		},
		ReadOnly:   func(json.RawMessage) bool { return true },
		Concurrent: func(json.RawMessage) bool { return true },
		Permissions: func(context.Context, json.RawMessage, permission.Context) permission.Decision {
			return permission.Allowed()
		},
		Run: runReadMany,
	})
}

func runReadMany(ctx context.Context, raw json.RawMessage, tc *actool.ToolContext) (actool.Result, error) {
	if len(raw) > readManyMaxInputBytes {
		return actool.Errorf("read_many 输入超过 512 KiB"), nil
	}
	var in readManyInput
	if err := json.Unmarshal(raw, &in); err != nil {
		return actool.Errorf("read_many 输入不是有效 JSON：" + err.Error()), nil
	}
	if len(in.Paths) == 0 || len(in.Paths) > readManyMaxFiles {
		return actool.Errorf("paths 必须包含 1 至 16 个文件"), nil
	}
	if in.MaxChars == 0 {
		in.MaxChars = readManyDefaultChars
	}
	if in.MaxChars < 1000 || in.MaxChars > readManyMaxChars {
		return actool.Errorf("max_chars 必须在 1000 至 64000 之间"), nil
	}
	if tc == nil || strings.TrimSpace(tc.WorkingDir) == "" {
		return actool.Errorf("read_many 缺少当前工作目录"), nil
	}
	if err := ctx.Err(); err != nil {
		return actool.Errorf("read_many 已取消：" + err.Error()), nil
	}

	root, err := os.OpenRoot(tc.WorkingDir)
	if err != nil {
		return actool.Errorf("无法打开当前工作目录：" + err.Error()), nil
	}
	defer root.Close()

	records := make([]readManyRecord, len(in.Paths))
	sem := make(chan struct{}, readManyParallelism)
	var wg sync.WaitGroup
	for i, requested := range in.Paths {
		wg.Add(1)
		go func(index int, requestedPath string) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				records[index] = readManyRecord{Path: requestedPath, Error: "已取消"}
				return
			}
			defer func() { <-sem }()
			records[index] = readManyOne(ctx, root, tc.WorkingDir, requestedPath, in.MaxChars)
		}(i, requested)
	}
	wg.Wait()
	trimReadManyAggregate(records, readManyMaxTotalBytes)

	encoded, err := json.Marshal(map[string]any{"files": records, "count": len(records)})
	if err != nil {
		return actool.Errorf("read_many 结果编码失败：" + err.Error()), nil
	}
	return actool.Text(actool.Capture(tc, string(encoded))), nil
}

// trimReadManyAggregate keeps the batch response bounded even when every file
// individually fits its max_chars budget. Input order is preserved so the model
// can still match each result to its requested path. Later records are trimmed
// first because earlier paths usually carry the primary evidence.
func trimReadManyAggregate(records []readManyRecord, maxBytes int) {
	if maxBytes < 0 {
		maxBytes = 0
	}
	encodedSize := func() int {
		b, _ := json.Marshal(map[string]any{"files": records, "count": len(records)})
		return len(b)
	}
	if encodedSize() <= maxBytes {
		return
	}
	for i := len(records) - 1; i >= 0 && encodedSize() > maxBytes; i-- {
		if !records[i].OK || records[i].Content == "" {
			continue
		}
		original := []rune(records[i].Content)
		lo, hi := 0, len(original)
		for lo < hi {
			mid := (lo + hi + 1) / 2
			records[i].Content = string(original[:mid])
			records[i].Truncated = true
			if encodedSize() <= maxBytes {
				lo = mid
			} else {
				hi = mid - 1
			}
		}
		records[i].Content = string(original[:lo])
		records[i].Truncated = true
	}
}

// trimReadManyUTF8 returns at most maxBytes while preserving valid UTF-8. The
// input is normally valid text, but using utf8.Valid here also keeps arbitrary
// bytes from becoming an invalid JSON string when a file is cut at a code point
// boundary.
func trimReadManyUTF8(content []byte, maxBytes int) []byte {
	if maxBytes <= 0 {
		return nil
	}
	if len(content) <= maxBytes && utf8.Valid(content) {
		return content
	}
	if len(content) > maxBytes {
		content = content[:maxBytes]
	}
	for len(content) > 0 && !utf8.Valid(content) {
		content = content[:len(content)-1]
	}
	return content
}

func readManyOne(ctx context.Context, root *os.Root, workDir, requested string, maxChars int) readManyRecord {
	record := readManyRecord{Path: readManyPathLabel(requested)}
	rel, err := readManyRelativePath(workDir, requested)
	if err != nil {
		record.Error = err.Error()
		return record
	}
	if err := ctx.Err(); err != nil {
		record.Error = "已取消"
		return record
	}
	f, err := root.Open(rel)
	if err != nil {
		record.Error = "无法读取文件"
		return record
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		record.Error = "目标不是普通文件"
		return record
	}
	// Read by bytes for a hard aggregate bound, then trim the returned string by
	// runes so UTF-8 text is never cut in the middle of a code point.
	b, err := io.ReadAll(io.LimitReader(f, int64(maxChars*4)+1))
	if err != nil {
		record.Error = "文件读取失败"
		return record
	}
	if len(b) > maxChars*4 {
		record.Truncated = true
		b = trimReadManyUTF8(b[:maxChars*4], maxChars*4)
	}
	if !utf8.Valid(b) {
		record.Error = "目标不是有效 UTF-8 文本"
		return record
	}
	text := string(b)
	runes := []rune(text)
	if len(runes) > maxChars {
		record.Truncated = true
		text = string(runes[:maxChars])
	}
	if len(text) > readManyMaxTotalBytes {
		text = string(trimReadManyUTF8([]byte(text), readManyMaxTotalBytes))
		record.Truncated = true
	}
	record.OK = true
	record.Bytes = len([]byte(text))
	record.Content = text
	return record
}

func readManyPathLabel(requested string) string {
	const maxLabelChars = 1024
	runes := []rune(requested)
	if len(runes) <= maxLabelChars {
		return requested
	}
	return string(runes[:maxLabelChars]) + "…"
}

func readManyRelativePath(workDir, requested string) (string, error) {
	requested = strings.TrimSpace(requested)
	if requested == "" || strings.ContainsRune(requested, '\x00') {
		return "", errors.New("路径为空或包含非法字符")
	}
	if len([]rune(requested)) > readManyMaxPathChars {
		return "", errors.New("路径超过允许长度")
	}
	base, err := filepath.Abs(workDir)
	if err != nil {
		return "", errors.New("当前工作目录无效")
	}
	path := requested
	if filepath.IsAbs(path) {
		path, err = filepath.Abs(path)
		if err != nil {
			return "", errors.New("绝对路径无效")
		}
	} else {
		path = filepath.Join(base, path)
	}
	rel, err := filepath.Rel(base, path)
	if err != nil {
		return "", errors.New("路径不在当前工作目录内")
	}
	rel = filepath.Clean(rel)
	if rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", errors.New("路径必须位于当前工作目录内")
	}
	return rel, nil
}
