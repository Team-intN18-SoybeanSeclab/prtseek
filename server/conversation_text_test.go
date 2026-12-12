package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
)

func TestCTFPlainChatIndependentDeadlineAndIsolation(t *testing.T) {
	t.Setenv("prtseek_DB_PATH", filepath.Join(t.TempDir(), "test.db"))
	s, a := ctfRegressionServer(t)
	if err := s.m.pg.SetAgentRunSeconds(a.AgentKey, 1); err != nil {
		t.Fatal(err)
	}
	started, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	useCTFFixtureModel(t, s, a, func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Tools    []json.RawMessage
			Messages []struct{ Role, Content string }
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Tools) != 0 || len(req.Messages) == 0 {
			t.Errorf("invalid plain chat request: %v", err)
			return
		}
		calls.Add(1)
		msg := req.Messages[len(req.Messages)-1].Content
		switch {
		case strings.HasSuffix(msg, "slow-A"):
			close(started)
			select {
			case <-release:
			case <-r.Context().Done():
				return
			case <-time.After(6 * time.Second):
				t.Error("other conversation blocked")
				return
			}
			fixtureReply(w, "reply-A")
			return
		case strings.HasSuffix(msg, "fast-B"):
			if strings.Contains(msg, "slow-A") || strings.Contains(msg, "private-A") {
				t.Error("history crossed conversations")
			}
		case strings.HasSuffix(msg, "again-A"):
			if !strings.Contains(msg, "private-A") || !strings.Contains(msg, "reply-A") || strings.Contains(msg, "fast-B") || strings.Contains(msg, "uploads/") {
				t.Error("lost multiline history or leaked unrelated data")
			}
		default:
			t.Error("unexpected question")
		}
		fixtureReply(w, "ok")
	})
	b, err := s.m.pg.CreateConversation(a.AgentKey, "separate text chat", a.LLMProfileID)
	if err != nil {
		t.Fatal(err)
	}
	// Well-formed JSON with a 582-character, 866-byte summary, including replacement characters.
	summary := strings.Repeat("\uFFFD", 126) + strings.Repeat("字", 16) + strings.Repeat("a", 440)
	hash := strings.Repeat("a", 64)
	bad := fmt.Sprintf(`{"version":1,"next_id":8,"entries":[],"observations":[{"id":"t000007","tool":"text","summary":%q,"path":".research/evidence/example.json","sha256":%q,"result_sha256":%q}]}`, summary, hash, hash)
	for _, id := range []int64{a.ID, b.ID} {
		dir := filepath.Join(s.conversationWorkDir(id), ".research")
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "state.json"), []byte(bad), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, row := range []db.Activity{
		{Kind: "user", Summary: "first line", Detail: "first line\nprivate-A"},
		{Kind: "user", Summary: "attachment", Detail: `{"text":"attachment","attachments":[{"path":"uploads/private"}]}`},
		{Kind: "user", Summary: "incomplete attachment", Detail: `{"attachments":[{"path":"uploads/incomplete`},
	} {
		if _, err := s.m.pg.AppendConvActivity(a.ID, row); err != nil {
			t.Fatal(err)
		}
	}
	send := func(id int64, question string) {
		t.Helper()
		body, _ := json.Marshal(map[string]string{"message": question})
		w := retestRequest(s.pgSendConversationMessage, http.MethodPost, id, string(body))
		if w.Code != http.StatusAccepted {
			t.Fatalf("send: %d %s", w.Code, w.Body)
		}
	}
	send(a.ID, "slow-A")
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("first chat never started")
	}
	send(b.ID, "fast-B")
	// Outlive the role limit, but allow a slow CI host to finish B before releasing A.
	time.Sleep(1200 * time.Millisecond)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		s.chatMu.Lock()
		busy := s.chatBusy[s.convBusyKey(b.ID)]
		s.chatMu.Unlock()
		if !busy {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	var state string
	if err := s.m.pg.QueryRow(`SELECT state FROM conversation_turns WHERE conversation_id=$1`, b.ID).Scan(&state); err != nil || state != "chat_only" {
		t.Errorf("second chat did not finish independently: %s %v", state, err)
	}
	close(release)
	waitRetestIdle(t, s)
	send(a.ID, "again-A")
	waitRetestIdle(t, s)
	var n int
	if err := s.m.pg.QueryRow(`SELECT count(*) FROM conversation_turns WHERE state='chat_only'`).Scan(&n); err != nil || n != 3 || calls.Load() != 3 {
		t.Fatalf("completed=%d calls=%d err=%v", n, calls.Load(), err)
	}
	for _, id := range []int64{a.ID, b.ID} {
		got, err := os.ReadFile(filepath.Join(s.conversationWorkDir(id), ".research", "state.json"))
		if err != nil || string(got) != bad {
			t.Fatalf("original record changed: %v", err)
		}
	}
}

func TestCTFPlainChatHistoryAndPersistenceFailures(t *testing.T) {
	t.Setenv("prtseek_DB_PATH", filepath.Join(t.TempDir(), "test.db"))
	s, c := ctfRegressionServer(t)
	dir := s.conversationWorkDir(c.ID)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".research"), []byte("preserve"), 0600); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	useCTFFixtureModel(t, s, c, func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Tools    []json.RawMessage
			Messages []struct{ Content string }
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Tools) != 0 || len(req.Messages) == 0 {
			t.Errorf("invalid plain chat request: %v", err)
			return
		}
		if calls.Add(1) == 1 && req.Messages[len(req.Messages)-1].Content != "current only" {
			t.Error("history failure must not change the current question")
		}
		fixtureReply(w, "plain answer")
	})
	pg := s.m.pg
	exec := func(q string) {
		t.Helper()
		if _, err := pg.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	// Make only the optional history query fail. Restore the column before
	// the reply is written, keeping all messaging and accounting tables real.
	ca := s.resolveChatAgent(c)
	if ca == nil {
		t.Fatal("missing fixture provider")
	}
	exec(`ALTER TABLE conversation_activities RENAME COLUMN detail TO hidden_detail`)
	var warned bool
	s.replyWithUnreadableMemory(s.ctx, ca, c, "current only", os.ErrInvalid, func(a db.Activity) {
		if strings.Contains(a.Summary, "历史摘录暂不可读") {
			warned = true
			exec(`ALTER TABLE conversation_activities RENAME COLUMN hidden_detail TO detail`)
		}
	})
	if !warned || calls.Load() != 1 {
		t.Fatal("history failure prevented the text reply")
	}
	exec(`CREATE TRIGGER reject_reply BEFORE INSERT ON conversation_activities WHEN NEW.kind='result'
		BEGIN SELECT RAISE(FAIL,'fixture write failure'); END`)
	for _, want := range []string{"failed", "chat_only"} {
		resp := retestRequest(s.pgSendConversationMessage, http.MethodPost, c.ID, `{"message":"retry"}`)
		if resp.Code != http.StatusAccepted {
			t.Fatalf("%d %s", resp.Code, resp.Body)
		}
		waitRetestIdle(t, s)
		var state string
		if err := pg.QueryRow(`SELECT state FROM conversation_turns WHERE conversation_id=$1 ORDER BY id DESC LIMIT 1`, c.ID).Scan(&state); err != nil || state != want {
			t.Fatalf("want %s, got %s: %v", want, state, err)
		}
		if want == "failed" {
			exec(`DROP TRIGGER reject_reply`)
		}
	}
	var n int
	if err := pg.QueryRow(`SELECT count(*) FROM conversation_activities WHERE conversation_id=$1 AND kind='result' AND detail='plain answer'`, c.ID).Scan(&n); err != nil || n != 2 || calls.Load() != 3 {
		t.Fatalf("saved=%d calls=%d err=%v", n, calls.Load(), err)
	}
}

func TestCTFTriageTimeoutAndTextFollowups(t *testing.T) {
	t.Setenv("prtseek_DB_PATH", filepath.Join(t.TempDir(), "test.db"))
	s, c := ctfRegressionServer(t)
	c.AgentKey = "triage"
	if _, err := s.m.pg.Exec("UPDATE conversations SET agent_key='triage' WHERE id=$1", c.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.m.pg.SetAgentRunSeconds(c.AgentKey, 1); err != nil {
		t.Fatal(err)
	}
	const reply = "可以继续文字交流，上一轮已停止。"
	var researchCalls, textCalls atomic.Int32
	useCTFFixtureModel(t, s, c, func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Tools    []json.RawMessage
			Messages []struct{ Role, Content string }
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		if len(req.Tools) > 0 {
			researchCalls.Add(1)
			select {
			case <-r.Context().Done():
			case <-time.After(1500 * time.Millisecond):
			}
			return
		}
		n := textCalls.Add(1)
		if len(req.Messages) == 0 {
			t.Error("missing user message")
			return
		}
		last := req.Messages[len(req.Messages)-1]
		if last.Role != "user" || !strings.Contains(last.Content, "context deadline exceeded") {
			t.Errorf("missing visible deadline in reply %d", n)
		}
		if n == 1 && !strings.HasSuffix(last.Content, "继续") || n == 2 && (!strings.HasSuffix(last.Content, "？") || !strings.Contains(last.Content, reply)) {
			t.Errorf("lost question or prior answer on reply %d", n)
		}
		fixtureReply(w, reply)
	})
	send := func(message string) ctfOverview {
		t.Helper()
		body, err := json.Marshal(map[string]string{"message": message})
		if err != nil {
			t.Fatal(err)
		}
		resp := retestRequest(s.pgSendConversationMessage, http.MethodPost, c.ID, string(body))
		if resp.Code != http.StatusAccepted {
			t.Fatalf("%d %s", resp.Code, resp.Body)
		}
		waitRetestIdle(t, s)
		resp = retestRequest(s.conversationOverview, http.MethodGet, c.ID, "")
		var view ctfOverview
		if resp.Code != http.StatusOK || json.Unmarshal(resp.Body.Bytes(), &view) != nil {
			t.Fatal(resp.Body)
		}
		return view
	}
	for _, msg := range []string{"等待测试时钟", "控制组"} {
		if v := send(msg); v.State != "timed_out" || v.EndReason != "timeout" {
			t.Fatalf("deadline: %+v", v)
		}
	}
	if researchCalls.Load() != 2 || textCalls.Load() != 0 {
		t.Fatal("healthy conversation did not use both fresh time budgets")
	}

	dir := s.conversationWorkDir(c.ID)
	statePath := filepath.Join(dir, ".research", "state.json")
	const damaged = "{"
	if err := os.WriteFile(statePath, []byte(damaged), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("earlier notes"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.m.pg.Exec(`INSERT INTO conversation_outcomes(conversation_id, report_json) VALUES($1,'{"state":"partial"}')`, c.ID); err != nil {
		t.Fatal(err)
	}
	for _, message := range []string{"继续", "？"} {
		v := send(message)
		if v.State != "chat_only" || v.EndReason != "research_memory_unavailable" || v.ModelCalls != 1 || v.ModelCallLimit != 1 || v.Outcome.State != "partial" {
			t.Fatalf("%s: %+v", message, v)
		}
		if v.Latest == nil || v.Latest.Kind != "result" || v.Latest.IsError || v.Latest.Summary != reply {
			t.Fatalf("missing visible answer: %+v", v.Latest)
		}
	}
	if researchCalls.Load() != 2 || textCalls.Load() != 2 {
		t.Fatalf("research=%d text=%d", researchCalls.Load(), textCalls.Load())
	}
	if data, err := os.ReadFile(statePath); err != nil || string(data) != damaged {
		t.Fatal("original research state changed", err)
	}
	files := retestRequest(s.conversationFiles, http.MethodGet, c.ID, "")
	if files.Code != http.StatusOK || !strings.Contains(files.Body.String(), "notes.txt") || !strings.Contains(files.Body.String(), "turn-archive-") {
		t.Fatal(files.Body)
	}
}

func TestCTFTextFollowupAfterStopAndModelFailure(t *testing.T) {
	t.Setenv("prtseek_DB_PATH", filepath.Join(t.TempDir(), "test.db"))
	s, c := ctfRegressionServer(t)
	dir := s.conversationWorkDir(c.ID)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".research"), []byte("not a directory"), 0600); err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	var calls atomic.Int32
	useCTFFixtureModel(t, s, c, func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Tools  []json.RawMessage
			Stream bool
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Tools) != 0 || !req.Stream {
			t.Errorf("expected streaming text request: %v", err)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		switch calls.Add(1) {
		case 1:
			close(started)
			select {
			case <-r.Context().Done():
			case <-time.After(3 * time.Second):
			}
			return
		case 2:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprint(w, `{"error":{"message":"fixture rejected this request","type":"invalid_request_error"}}`)
		default:
			fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"文本回复\"},\"finish_reason\":null}]}\n\n")
			fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
		}
	})
	if _, err := s.m.pg.Exec("UPDATE llm_profiles SET streaming=true WHERE id=$1", *c.LLMProfileID); err != nil {
		t.Fatal(err)
	}
	for i, want := range []string{"cancelled", "failed", "chat_only"} {
		resp := retestRequest(s.pgSendConversationMessage, http.MethodPost, c.ID, `{"message":"会话状态？"}`)
		if resp.Code != http.StatusAccepted {
			t.Fatal(resp.Body)
		}
		if i == 0 {
			select {
			case <-started:
			case <-time.After(5 * time.Second):
				t.Fatal("request did not start")
			}
			resp = retestRequest(s.pgStopConversation, http.MethodPost, c.ID, "")
			if resp.Code != http.StatusOK {
				t.Fatal(resp.Body)
			}
		}
		waitRetestIdle(t, s)
		var state string
		if err := s.m.pg.QueryRow("SELECT state FROM conversation_turns WHERE conversation_id=$1 ORDER BY id DESC LIMIT 1", c.ID).Scan(&state); err != nil || state != want {
			t.Fatalf("turn %d: state=%s want=%s err=%v", i, state, want, err)
		}
	}
	if calls.Load() != 3 {
		t.Fatalf("unexpected requests: %d", calls.Load())
	}
}
