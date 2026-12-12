package server

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
)

const chatOnlyNotice = "研究记录暂不可读，本轮仅文字问答。已有文件可在「会话文件」查看。"

func (s *Server) replyWithUnreadableMemory(ctx context.Context, ca *agent.ChatAgent, c *db.Conversation, question string, cause error, emit func(db.Activity)) {
	log.Printf("[conv %d] research memory unavailable: %v", c.ID, cause)
	// A single text completion has its own deadline, but still honours stop/delete.
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	_, err := s.meterConversationTurn(ctx, c, emit, func(ctx context.Context) (string, error) {
		emit(db.Activity{Worker: c.AgentKey, Kind: "text", Summary: chatOnlyNotice})
		historyCtx, stop := context.WithTimeout(ctx, 3*time.Second)
		history, err := s.recentChatText(historyCtx, c.ID)
		stop()
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if err != nil {
			log.Printf("[conv %d] chat history unavailable: %v", c.ID, err)
			history = ""
			emit(db.Activity{Worker: c.AgentKey, Kind: "text", Summary: "历史摘录暂不可读，本次只回答当前消息。"})
		}
		if question == "" {
			question = "（本条消息仅含附件，用户未附文字。）"
		}
		reply, err := ca.AnswerChatText(ctx, history, question)
		if err != nil {
			return "", err
		}
		if _, err := s.m.pg.AppendConvActivity(c.ID, db.Activity{Worker: c.AgentKey, Kind: "result", Summary: firstLine(reply, 400), Detail: reply}); err != nil {
			log.Printf("[conv %d] save text reply: %v", c.ID, err)
			return "", errors.New("文字回复未能保存，请重新发送")
		}
		return reply, nil
	})
	if err != nil {
		switch ctx.Err() {
		case context.Canceled:
			emit(db.Activity{Worker: c.AgentKey, Kind: "text", Summary: "文字问答已停止"})
		case context.DeadlineExceeded:
			emit(db.Activity{Worker: c.AgentKey, Kind: "text", IsError: true, Summary: "文字回复超时，可以重新发送。"})
		default:
			emit(db.Activity{Worker: c.AgentKey, Kind: "text", IsError: true, Summary: "文字问答未完成", Detail: err.Error()})
		}
	}
	_ = s.m.pg.TouchConversation(c.ID)
}

// Use only text visible in this conversation, independent of its workspace.
// The current human message is passed in full separately. Exclude notices
// emitted after it and omit raw tool output and attachment manifests.
func (s *Server) recentChatText(ctx context.Context, id int64) (string, error) {
	rows, err := s.m.pg.QueryContext(ctx, `SELECT kind, body FROM (
		SELECT id, kind, substr(COALESCE(CASE
			WHEN kind='result' THEN NULLIF(detail,'')
			WHEN kind='user' AND substr(ltrim(detail),1,1)='{' THEN CASE WHEN json_valid(detail) THEN
				CASE WHEN json_type(detail,'$.attachments')='array' THEN json_extract(detail,'$.text') ELSE detail END END
			WHEN kind='user' THEN NULLIF(detail,'')
		END,summary,''),1,1000) AS body
		FROM conversation_activities WHERE conversation_id=$1 AND kind IN ('user','text','result')
		AND NOT (kind='text' AND COALESCE(summary,'')=$2)
		AND id < (SELECT MAX(id) FROM conversation_activities WHERE conversation_id=$1 AND kind='user')
		ORDER BY id DESC LIMIT 12
	) ORDER BY id`, id, chatOnlyNotice)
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
