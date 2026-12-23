package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	actool "github.com/Autumn-27/norma/tool"
)

func readManyResultText(t *testing.T, result actool.Result) string {
	t.Helper()
	if len(result.Content) != 1 {
		t.Fatalf("unexpected result blocks: %d", len(result.Content))
	}
	return result.Content[0].Text
}

func TestReadManyReadsFilesInInputOrderAndMarksTruncation(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("alpha"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "b.txt"), []byte(strings.Repeat("界", 1200)), 0600); err != nil {
		t.Fatal(err)
	}
	tool := readManyTool()
	result, err := tool.Call(context.Background(), json.RawMessage(`{"paths":["b.txt","a.txt"],"max_chars":1000}`), &actool.ToolContext{WorkingDir: dir})
	if err != nil || result.IsError {
		t.Fatalf("read_many failed: result=%+v err=%v", result, err)
	}
	var got struct {
		Files []readManyRecord `json:"files"`
	}
	if err := json.Unmarshal([]byte(readManyResultText(t, result)), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Files) != 2 || got.Files[0].Path != "b.txt" || got.Files[1].Path != "a.txt" {
		t.Fatalf("input order was not preserved: %+v", got.Files)
	}
	if !got.Files[0].Truncated || len([]rune(got.Files[0].Content)) != 1000 || got.Files[1].Content != "alpha" {
		t.Fatalf("unexpected bounded output: first=%d runes records=%+v", len([]rune(got.Files[0].Content)), got.Files)
	}
}

func TestReadManyRejectsPathsOutsideWorkingDirectory(t *testing.T) {
	dir := t.TempDir()
	tool := readManyTool()
	result, err := tool.Call(context.Background(), json.RawMessage(`{"paths":["../outside.txt"]}`), &actool.ToolContext{WorkingDir: dir})
	if err != nil || result.IsError {
		t.Fatalf("invalid path should be a per-file result, not a tool failure: result=%+v err=%v", result, err)
	}
	var got struct {
		Files []readManyRecord `json:"files"`
	}
	if err := json.Unmarshal([]byte(readManyResultText(t, result)), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Files) != 1 || got.Files[0].OK || got.Files[0].Error == "" {
		t.Fatalf("outside path was not rejected: %+v", got.Files)
	}
}

func TestReadManyAcceptsAbsolutePathUnderWorkingDirectory(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "nested.txt")
	if err := os.WriteFile(path, []byte("inside"), 0600); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(map[string]any{"paths": []string{path}})
	if err != nil {
		t.Fatal(err)
	}
	result, err := readManyTool().Call(context.Background(), raw, &actool.ToolContext{WorkingDir: dir})
	if err != nil || result.IsError {
		t.Fatalf("absolute in-root path failed: result=%+v err=%v", result, err)
	}
	var got struct {
		Files []readManyRecord `json:"files"`
	}
	if err := json.Unmarshal([]byte(readManyResultText(t, result)), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Files) != 1 || !got.Files[0].OK || got.Files[0].Content != "inside" {
		t.Fatalf("unexpected absolute-path result: %+v", got.Files)
	}
}

func TestReadManyRejectsInvalidUTF8AndCapsEncodedAggregate(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "binary.dat"), []byte{0xff, 0xfe, 'x'}, 0600); err != nil {
		t.Fatal(err)
	}
	result, err := readManyTool().Call(context.Background(), json.RawMessage(`{"paths":["binary.dat"]}`), &actool.ToolContext{WorkingDir: dir})
	if err != nil || result.IsError {
		t.Fatalf("invalid UTF-8 should be isolated to its file: result=%+v err=%v", result, err)
	}
	var got struct {
		Files []readManyRecord `json:"files"`
	}
	if err := json.Unmarshal([]byte(readManyResultText(t, result)), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Files) != 1 || got.Files[0].OK || !strings.Contains(got.Files[0].Error, "UTF-8") {
		t.Fatalf("invalid UTF-8 was not rejected: %+v", got.Files)
	}

	records := make([]readManyRecord, 16)
	for i := range records {
		records[i] = readManyRecord{Path: "control.txt", OK: true, Content: strings.Repeat("\x01", readManyDefaultChars)}
	}
	trimReadManyAggregate(records, readManyMaxTotalBytes)
	encoded, err := json.Marshal(map[string]any{"files": records, "count": len(records)})
	if err != nil {
		t.Fatal(err)
	}
	if len(encoded) > readManyMaxTotalBytes {
		t.Fatalf("JSON response exceeded aggregate cap: got %d want <= %d", len(encoded), readManyMaxTotalBytes)
	}
	truncated := false
	for _, record := range records {
		truncated = truncated || record.Truncated
	}
	if !truncated {
		t.Fatal("aggregate cap was reached without marking truncated records")
	}
}

func TestReadManyBoundsModelControlledInputAndPathLabels(t *testing.T) {
	ctx := &actool.ToolContext{WorkingDir: t.TempDir()}
	tooLarge := json.RawMessage(`{"paths":["` + strings.Repeat("a", readManyMaxInputBytes) + `"]}`)
	result, err := readManyTool().Call(context.Background(), tooLarge, ctx)
	if err != nil || !result.IsError {
		t.Fatalf("oversized input was not rejected: result=%+v err=%v", result, err)
	}
	if got := readManyPathLabel(strings.Repeat("界", 2000)); len([]rune(got)) > 1025 {
		t.Fatalf("returned path label was not bounded: %d runes", len([]rune(got)))
	}
}

func TestReadManyAdvertisesReadOnlyConcurrency(t *testing.T) {
	tool := readManyTool()
	if !tool.IsReadOnly(nil) || !tool.IsConcurrencySafe(nil) {
		t.Fatal("read_many must be marked read-only and concurrency-safe")
	}
}
