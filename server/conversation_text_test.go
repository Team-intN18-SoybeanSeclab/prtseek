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
)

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
