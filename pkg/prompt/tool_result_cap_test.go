package prompt_test

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/prompt"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tools"
)

func reloadedToolExchangeItems(toolCallID, content string, multiContent []chat.MessagePart) []session.Item {
	return []session.Item{
		session.NewMessageItem(session.UserMessage("run " + toolCallID)),
		session.NewMessageItem(session.NewAgentMessage("test-agent", &chat.Message{
			Role: chat.MessageRoleAssistant,
			ToolCalls: []tools.ToolCall{
				{
					ID: toolCallID,
					Function: tools.FunctionCall{
						Name:      "test_tool",
						Arguments: `{"input":"` + toolCallID + `"}`,
					},
				},
			},
		})),
		session.NewMessageItem(session.NewAgentMessage("test-agent", &chat.Message{
			Role:         chat.MessageRoleTool,
			ToolCallID:   toolCallID,
			Content:      content,
			MultiContent: multiContent,
		})),
	}
}

func toolResultMessage(t *testing.T, messages []chat.Message, toolCallID string) chat.Message {
	t.Helper()

	for _, msg := range messages {
		if msg.Role == chat.MessageRoleTool && msg.ToolCallID == toolCallID {
			return msg
		}
	}

	require.Failf(t, "tool result not found", "tool_call_id=%s", toolCallID)
	return chat.Message{}
}

func storedToolResult(t *testing.T, s *session.Session, toolCallID string) chat.Message {
	t.Helper()
	for _, item := range s.MessagesSnapshot() {
		if item.IsMessage() && item.Message.Message.Role == chat.MessageRoleTool && item.Message.Message.ToolCallID == toolCallID {
			return item.Message.Message
		}
	}
	require.Failf(t, "stored tool result not found", "tool_call_id=%s", toolCallID)
	return chat.Message{}
}

func toolResultTextTokens(msg chat.Message) int {
	total := len(msg.Content)
	contentDuplicateSeen := false
	for i := range msg.MultiContent {
		part := &msg.MultiContent[i]
		switch part.Type {
		case chat.MessagePartTypeText:
			if !contentDuplicateSeen && part.Text == msg.Content {
				contentDuplicateSeen = true
			} else {
				total += len(part.Text)
			}
		case chat.MessagePartTypeDocument:
			if part.Document != nil {
				total += len(part.Document.Source.InlineText)
			}
		}
	}
	return total / 4
}

func TestMessagesMaxToolResultTokensCapsReloadedResult(t *testing.T) {
	t.Parallel()
	oversized := strings.Repeat("x", 100_000)
	docText := strings.Repeat("€", 50_000)
	documents := []tools.DocumentContent{
		{Name: "big.md", MimeType: "text/markdown", Text: docText},
	}

	s := session.New(
		session.WithMessages(reloadedToolExchangeItems("tc", oversized, chat.BuildToolResultMultiContent(oversized, nil, documents))),
		session.WithMaxToolResultTokens(100),
	)

	messages := prompt.Messages(s, agent.New("test-agent", "test instruction"))

	got := toolResultMessage(t, messages, "tc")
	assert.Contains(t, got.Content, chat.ToolResultTruncationMarker)
	assert.LessOrEqual(t, toolResultTextTokens(got), 100, "aggregate must never exceed the per-result cap")
	require.Len(t, got.MultiContent, 2)
	assert.Equal(t, got.Content, got.MultiContent[0].Text, "duplicate text part must stay in sync with Content")
	doc := got.MultiContent[1].Document
	require.NotNil(t, doc)
	assert.Equal(t, "big.md", doc.Name, "document metadata must be preserved")
	assert.Less(t, len(doc.Source.InlineText), len(docText))
	assert.True(t, utf8.ValidString(doc.Source.InlineText), "truncated document must stay valid UTF-8")
	assert.Equal(t, int64(len(doc.Source.InlineText)), doc.Size, "size must track the kept text")

	stored := storedToolResult(t, s, "tc")
	assert.Equal(t, oversized, stored.Content)
	require.Len(t, stored.MultiContent, 2)
	assert.Equal(t, oversized, stored.MultiContent[0].Text)
	require.NotNil(t, stored.MultiContent[1].Document)
	assert.Equal(t, docText, stored.MultiContent[1].Document.Source.InlineText)
}

func TestMessagesMaxToolResultTokensDefaultPreservesReloadedResult(t *testing.T) {
	t.Parallel()
	oversized := strings.Repeat("x", 100_000)

	s := session.New(session.WithMessages(reloadedToolExchangeItems("tc", oversized, nil)))

	messages := prompt.Messages(s, agent.New("test-agent", "test instruction"))

	assert.Equal(t, oversized, toolResultMessage(t, messages, "tc").Content)
}
