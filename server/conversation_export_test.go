package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
)

func TestConversationExport(t *testing.T) {
	pg, err := db.Open(filepath.Join(t.TempDir(), "export.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer pg.Close()
	s := &Server{m: &Manager{pg: pg}, jwtKey: []byte("test-only")}
	handler := s.Handler()
	token, err := signJWT(s.jwtKey)
	if err != nil {
		t.Fatal(err)
	}
	get := func(id string, authenticated bool, wantStatus int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, "/api/conversations/"+id+"/export", nil)
		if authenticated {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != wantStatus {
			t.Fatalf("status = %d, want %d: %s", w.Code, wantStatus, w.Body)
		}
		return w
	}
	c, err := pg.CreateConversation("auto", "测试 token=hidden-title", nil)
	if err != nil {
		t.Fatal(err)
	}
	id := fmt.Sprint(c.ID)
	get(id, false, 401)
	get("bad", true, 400)
	get(fmt.Sprint(c.ID+1), true, 404)
	empty := get(id, true, 200)
	if bytes.Count(empty.Body.Bytes(), []byte("\n")) != 1 || !json.Valid(empty.Body.Bytes()) {
		t.Fatal("empty conversation must contain just a metadata line")
	}
	other, err := pg.CreateConversation("auto", "other", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pg.AppendConvActivity(other.ID, db.Activity{Kind: "user", Detail: "hidden-other"}); err != nil {
		t.Fatal(err)
	}
	input, cached := 120, 0
	events := []db.Activity{
		userActivityWithAttachments("auto", "请阅读\n第二行", []chatAttachment{{Name: "资料.txt", Size: 42, Path: "hidden-path", Abs: "hidden-abs"}}),
		{Kind: "tool_use", Tool: "read", ToolUseID: "call-1", Summary: "hidden-input", Detail: "hidden-args"},
		{Kind: "tool_result", ToolUseID: "call-1", IsError: true, Summary: "hidden-output", Detail: "hidden-body"},
		{Kind: "thinking", Summary: "hidden-summary", Detail: "hidden-thinking"},
		{Kind: "text", Summary: "进度"},
		{Kind: "result", Summary: "简略", Detail: "完整回复\n密码：hidden-value", InputTokens: &input, CacheReadTokens: &cached},
		{Kind: "user", Detail: `{"message":"ordinary JSON"}`},
	}
	for i := 0; i < 205; i++ {
		events = append(events, db.Activity{Kind: "text", Summary: fmt.Sprint(i)})
	}
	for i, event := range events {
		events[i].ID, err = pg.AppendConvActivity(c.ID, event)
		if err != nil {
			t.Fatal(err)
		}
	}
	w := get(id, true, 200)
	if w.Header().Get("Content-Disposition") != `attachment; filename="prtseek-session-`+id+`.jsonl"` ||
		w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Content-Type") != "application/x-ndjson; charset=utf-8" {
		t.Fatal(w.Header())
	}
	if strings.Contains(w.Body.String(), "hidden-") {
		t.Fatal("unexpected private data in export")
	}
	lines := bytes.Split(w.Body.Bytes(), []byte("\n"))
	if len(lines) != len(events)+2 || len(lines[len(lines)-1]) != 0 {
		t.Fatalf("wrong JSONL line count: %d", len(lines))
	}
	var meta map[string]any
	if err := json.Unmarshal(lines[0], &meta); err != nil || meta["type"] != "session_meta" ||
		meta["version"] != float64(1) || meta["session_id"] != float64(c.ID) || meta["agent_key"] != c.AgentKey {
		t.Fatalf("bad metadata: %s", lines[0])
	}
	got := make([]sessionEvent, len(events))
	for i, event := range events {
		if err := json.Unmarshal(lines[i+1], &got[i]); err != nil {
			t.Fatal(err)
		}
		e := got[i]
		if e.Seq != event.ID || e.Type != event.Kind || e.SessionID != c.ID || e.Timestamp.IsZero() {
			t.Fatalf("event %d: %+v", i, e)
		}
	}
	if got[0].Role != "user" || got[0].Content != "请阅读\n第二行" || len(got[0].Attachments) != 1 ||
		got[0].Attachments[0] != (sessionAttachment{Name: "资料.txt", Size: 42}) {
		t.Fatal(got[0])
	}
	if got[1].Tool != "read" || got[1].ToolUseID != "call-1" || got[2].ToolUseID != "call-1" || !got[2].IsError {
		t.Fatal("tool event correlation or status lost")
	}
	answer := got[5]
	if got[4].Content != "进度" || answer.Role != "assistant" || answer.Content != "完整回复\n[REDACTED_CREDENTIAL]" ||
		answer.InputTokens == nil || *answer.InputTokens != input || answer.CacheReadTokens == nil || *answer.CacheReadTokens != 0 ||
		got[6].Content != events[6].Detail {
		t.Fatalf("unexpected message data: %+v", got[4:7])
	}

	t.Run("live snapshot", func(t *testing.T) {
		// Simulate another writer once the first event has been streamed.
		live := &sessionExportRecorder{ResponseRecorder: httptest.NewRecorder(), appendMessage: func() {
			if _, err := pg.AppendConvActivity(c.ID, db.Activity{Kind: "user", Detail: "later-message"}); err != nil {
				t.Fatal(err)
			}
		}}
		r := httptest.NewRequest(http.MethodGet, "/api/conversations/"+id+"/export", nil)
		r.Header.Set("Authorization", "Bearer "+token)
		handler.ServeHTTP(live, r)
		if live.Code != 200 || strings.Contains(live.Body.String(), "later-message") ||
			!strings.Contains(get(id, true, 200).Body.String(), "later-message") {
			t.Fatal("a later message should appear only in the next export")
		}
	})
}

type sessionExportRecorder struct {
	*httptest.ResponseRecorder
	appendMessage func()
}

func (w *sessionExportRecorder) Write(p []byte) (int, error) {
	n, err := w.ResponseRecorder.Write(p)
	if w.appendMessage != nil && bytes.Count(w.Body.Bytes(), []byte("\n")) >= 2 {
		w.appendMessage()
		w.appendMessage = nil
	}
	return n, err
}
