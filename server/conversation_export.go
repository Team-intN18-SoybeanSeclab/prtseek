package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/Autumn-27/artex/agent"
)

type sessionAttachment struct {
	Name string `json:"name"`
	Size int64  `json:"size"`
}

type sessionEvent struct {
	Type             string              `json:"type"`
	Timestamp        time.Time           `json:"timestamp"`
	SessionID        int64               `json:"session_id"`
	Seq              int64               `json:"seq"`
	Worker           string              `json:"worker,omitempty"`
	Role             string              `json:"role,omitempty"`
	Content          string              `json:"content,omitempty"`
	Attachments      []sessionAttachment `json:"attachments,omitempty"`
	Tool             string              `json:"tool,omitempty"`
	ToolUseID        string              `json:"tool_use_id,omitempty"`
	IsError          bool                `json:"is_error"`
	InputTokens      *int                `json:"input_tokens,omitempty"`
	OutputTokens     *int                `json:"output_tokens,omitempty"`
	CacheReadTokens  *int                `json:"cache_read_tokens,omitempty"`
	CacheWriteTokens *int                `json:"cache_write_tokens,omitempty"`
}

func (e *sessionEvent) prepare() {
	switch e.Type {
	case "user":
		e.Role = "user"
		// userActivityWithAttachments stores a JSON envelope in detail. Keep
		// plain JSON messages intact and never copy upload paths into the log.
		var body struct {
			Text        *string             `json:"text"`
			Attachments []sessionAttachment `json:"attachments"`
		}
		if strings.HasPrefix(strings.TrimSpace(e.Content), "{") &&
			json.Unmarshal([]byte(e.Content), &body) == nil && body.Text != nil && len(body.Attachments) > 0 {
			e.Content, e.Attachments = *body.Text, body.Attachments
			for i := range e.Attachments {
				e.Attachments[i].Name = agent.RedactResearchText(e.Attachments[i].Name)
			}
		}
	case "text", "result":
		e.Role = "assistant"
	}
	e.Content = agent.RedactResearchText(e.Content)
	e.Worker = agent.RedactResearchText(e.Worker)
	e.Tool = agent.RedactResearchText(e.Tool)
	e.ToolUseID = agent.RedactResearchText(e.ToolUseID)
}

func (s *Server) pgExportConversation(w http.ResponseWriter, r *http.Request) {
	pg, c, ok := s.convByID(w, r)
	if !ok {
		return
	}
	// One ordered SQLite read gives a finite snapshot even during a live
	// conversation. Only chat messages have a body in the portable log.
	rows, err := pg.QueryContext(r.Context(), `
		SELECT id, created_at, COALESCE(kind,'activity'), COALESCE(worker,''),
			CASE WHEN kind IN ('user','text','result') THEN COALESCE(NULLIF(detail,''),summary,'') ELSE '' END,
			COALESCE(tool,''), COALESCE(tool_use_id,''), is_error,
			input_tokens, output_tokens, cache_read_tokens, cache_write_tokens
		FROM conversation_activities WHERE conversation_id=$1 ORDER BY id`, c.ID)
	if err != nil {
		writeErr(w, 500, "无法读取会话日志")
		return
	}
	defer rows.Close()

	w.Header().Set("Content-Type", "application/x-ndjson; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="prtseek-session-%d.jsonl"`, c.ID))
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	enc := json.NewEncoder(w)
	// After headers are sent, abort a failed transfer so the browser cannot
	// mistake a truncated file (or an appended JSON error) for a valid export.
	if err := enc.Encode(map[string]any{
		"type": "session_meta", "version": 1, "session_id": c.ID, "timestamp": c.CreatedAt,
		"title": agent.RedactResearchText(c.Title), "agent_key": agent.RedactResearchText(c.AgentKey),
		"llm_profile_id": c.LLMProfileID, "exported_at": time.Now().UTC(),
	}); err != nil {
		panic(http.ErrAbortHandler)
	}
	for rows.Next() {
		event := sessionEvent{SessionID: c.ID}
		if err := rows.Scan(&event.Seq, &event.Timestamp, &event.Type, &event.Worker, &event.Content,
			&event.Tool, &event.ToolUseID, &event.IsError, &event.InputTokens, &event.OutputTokens,
			&event.CacheReadTokens, &event.CacheWriteTokens); err != nil {
			panic(http.ErrAbortHandler)
		}
		event.prepare()
		if err := enc.Encode(event); err != nil {
			panic(http.ErrAbortHandler)
		}
	}
	if rows.Err() != nil {
		panic(http.ErrAbortHandler)
	}
}
