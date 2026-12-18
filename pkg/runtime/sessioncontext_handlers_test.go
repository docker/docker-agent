package runtime

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tools"
)

func TestReadSessionSkipsSupersededAttempts(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	store := session.NewInMemorySessionStore()
	t.Cleanup(func() { assert.NoError(t, store.Close()) })
	target := session.New(session.WithID("previous"), session.WithUserMessage("root question"))
	target.AddMessage(session.NewAgentMessage("root", &chat.Message{
		Role: chat.MessageRoleAssistant, MessageID: "first", Content: "root partial",
	}))
	target.AddMessage(session.NewAgentMessage("root", &chat.Message{
		Role: chat.MessageRoleAssistant, MessageID: "second", RetryOf: "first", Content: "root answer",
	}))
	child := session.New(session.WithUserMessage("child question"))
	child.AddMessage(session.NewAgentMessage("child", &chat.Message{
		Role: chat.MessageRoleAssistant, MessageID: "child-first", Content: "child partial",
	}))
	child.AddMessage(session.NewAgentMessage("child", &chat.Message{
		Role: chat.MessageRoleAssistant, MessageID: "child-second", RetryOf: "child-first", FinishReason: chat.FinishReasonStop,
	}))
	target.AddSubSession(child)
	target.AddMessage(session.NewAgentMessage("root", &chat.Message{
		Role: chat.MessageRoleAssistant, MessageID: "unreplaced", Content: "unreplaced reply",
	}))
	require.NoError(t, store.AddSession(ctx, target))

	r := &LocalRuntime{sessionStore: store}
	result, err := r.handleReadSession(ctx, session.New(), tools.ToolCall{
		Function: tools.FunctionCall{Arguments: `{"session_id":"previous"}`},
	}, nil, nil)
	require.NoError(t, err)
	require.False(t, result.IsError)
	assert.Contains(t, result.Output, "Messages: 4\n")
	assert.Contains(t, result.Output, "root question\n\n## assistant\nroot answer\n")
	assert.Contains(t, result.Output, "child question\n\n## assistant\nunreplaced reply\n")
	assert.NotContains(t, result.Output, "root partial")
	assert.NotContains(t, result.Output, "child partial")
	assert.Len(t, target.GetAllMessages(), 7)
}
