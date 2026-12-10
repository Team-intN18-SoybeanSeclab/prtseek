package agent

import (
	"context"
	"errors"

	"github.com/Autumn-27/artex/sidequestion"
	"github.com/Autumn-27/norma/llm"
)

// AnswerChatText answers one user message directly through the conversation's
// configured provider. It has no agent loop, transcript store or tool executor.
func (c *ChatAgent) AnswerChatText(ctx context.Context, history, question string) (string, error) {
	const prompt = "当前研究记录无法读取，任务已暂停。请用普通对话回答用户。你能看到本会话最近的文字摘录，可以解释已记录的状态。用户要求继续执行时，说明本轮只能文字问答。不要声称已执行操作、读取附件或恢复了任务。"
	if history != "" {
		question = "最近对话摘录：\n" + history + "\n\n当前消息：\n" + question
	}
	service := sidequestion.SideQuestionService{Provider: meterProvider(ctx, c.prov)}
	answer, err := service.Answer(ctx, llm.CompletionRequest{
		System:    []string{prompt + responseLanguageBlock(ctx)},
		Messages:  []llm.Message{llm.UserText(question)},
		MaxTokens: c.maxTokens(),
	}, !c.nonStreaming(), nil)
	if err == nil && answer.ToolUse {
		err = errors.New("文字问答收到工具请求，本轮未执行操作")
	}
	if observer, ok := ctx.Value(modelObserverKey{}).(*ModelObserver); ok && observer.Terminal != nil {
		if err != nil {
			observer.Terminal("model_error")
		} else {
			observer.Terminal("research_memory_unavailable")
		}
	}
	if err != nil {
		return "", err
	}
	return answer.Text, nil
}
