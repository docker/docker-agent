package prompt_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/prompt"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tools"
)

func TestMessagesMaxOldToolCallTokensDefaultDoesNotTruncate(t *testing.T) {
	t.Parallel()
	oldResult := strings.Repeat("old-result-", 15000)
	newResult := "new result"

	s := session.New()
	addToolExchange(s, "old", oldResult)
	addToolExchange(s, "new", newResult)

	messages := prompt.Messages(s, agent.New("test-agent", "test instruction"))

	assert.Equal(t, oldResult, toolResultContent(t, messages, "old"))
	assert.Equal(t, newResult, toolResultContent(t, messages, "new"))
}

func TestMessagesMaxOldToolCallTokensPositiveTruncatesOldContent(t *testing.T) {
	t.Parallel()
	oldResult := strings.Repeat("old-result-", 15000)
	newResult := "new result"

	s := session.New(session.WithMaxOldToolCallTokens(10))
	addToolExchange(s, "old", oldResult)
	addToolExchange(s, "new", newResult)

	messages := prompt.Messages(s, agent.New("test-agent", "test instruction"))

	assert.Equal(t, chat.ToolContentPlaceholder, toolResultContent(t, messages, "old"))
	assert.Equal(t, newResult, toolResultContent(t, messages, "new"))
}

func addToolExchange(s *session.Session, toolCallID, result string) {
	s.AddMessage(session.UserMessage("run " + toolCallID))
	s.AddMessage(session.NewAgentMessage("test-agent", &chat.Message{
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
	}))
	s.AddMessage(session.NewAgentMessage("test-agent", &chat.Message{
		Role:       chat.MessageRoleTool,
		ToolCallID: toolCallID,
		Content:    result,
	}))
}

func toolResultContent(t *testing.T, messages []chat.Message, toolCallID string) string {
	t.Helper()

	for _, msg := range messages {
		if msg.Role == chat.MessageRoleTool && msg.ToolCallID == toolCallID {
			return msg.Content
		}
	}

	require.Failf(t, "tool result not found", "tool_call_id=%s", toolCallID)
	return ""
}
