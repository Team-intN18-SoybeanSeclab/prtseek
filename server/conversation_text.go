package server

import (
	"context"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
)

func (s *Server) replyWithUnreadableMemory(ctx context.Context, ca *agent.ChatAgent, c *db.Conversation, question string, duration time.Duration, cause error, emit func(db.Activity)) {
	log.Printf("[conv %d] research memory unavailable: %v", c.ID, cause)
	if duration > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, duration)
		defer cancel()
	}
	_, err := s.meterConversationTurn(ctx, c, emit, func(ctx context.Context) (string, error) {
		emit(db.Activity{Worker: c.AgentKey, Kind: "text", Summary: "研究记录暂不可读，本轮仅文字问答。已有文件可在「会话文件」查看。"})
		history, err := s.recentChatText(ctx, c.ID)
		if err != nil {
			return "", err
		}
		if question == "" {
			question = "（本条消息仅含附件，用户未附文字。）"
		}
		reply, err := ca.AnswerChatText(ctx, history, question)
		if err != nil {
			return "", err
		}
		emit(db.Activity{Worker: c.AgentKey, Kind: "result", Summary: firstLine(reply, 400), Detail: reply})
		return reply, nil
	})
	if err != nil && ctx.Err() != context.Canceled {
		emit(db.Activity{Worker: c.AgentKey, Kind: "text", IsError: true, Summary: "文字问答未完成", Detail: err.Error()})
	}
	_ = s.m.pg.TouchConversation(c.ID)
}

// Use only text visible in this conversation, independent of its workspace.
// The current human message is passed in full separately. Exclude notices
// emitted after it and omit raw tool output and attachment manifests.
func (s *Server) recentChatText(ctx context.Context, id int64) (string, error) {
	rows, err := s.m.pg.QueryContext(ctx, `SELECT kind, body FROM (
		SELECT id, kind, substr(COALESCE(CASE WHEN kind='result' THEN COALESCE(NULLIF(detail,''),summary) ELSE summary END,''),1,1000) AS body
		FROM conversation_activities WHERE conversation_id=$1 AND kind IN ('user','text','result')
		AND id < (SELECT MAX(id) FROM conversation_activities WHERE conversation_id=$1 AND kind='user')
		ORDER BY id DESC LIMIT 12
	) ORDER BY id`, id)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var history strings.Builder
	for rows.Next() {
		var kind, body string
		if err := rows.Scan(&kind, &body); err != nil {
			return "", err
		}
		label := "助手"
		if kind == "user" {
			label = "用户"
		}
		fmt.Fprintf(&history, "%s：%s\n", label, body)
	}
	return history.String(), rows.Err()
}
