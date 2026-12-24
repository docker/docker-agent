package runtime

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tools"
	"github.com/docker/docker-agent/pkg/tools/builtin/sessioncontext"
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

func TestRelativeRefsFollowTheListedSessions(t *testing.T) {
	t.Parallel()
	store := session.NewInMemorySessionStore()
	sessions := map[string]*session.Session{}
	for i, name := range []string{"newer", "resumed", "older"} {
		sess := session.New(session.WithUserMessage(name + " question"))
		sess.CreatedAt = sess.CreatedAt.Add(-time.Duration(i) * time.Hour)
		require.NoError(t, store.AddSession(t.Context(), sess))
		sessions[name] = sess
	}
	r := &LocalRuntime{sessionStore: store}
	running := sessions["resumed"]

	listed, err := r.handleListSessions(t.Context(), running, tools.ToolCall{}, nil, nil)
	require.NoError(t, err)
	var infos []sessioncontext.SessionInfo
	require.NoError(t, json.Unmarshal([]byte(listed.Output), &infos))
	require.Len(t, infos, 2)

	for i, name := range []string{"newer", "older"} {
		assert.Equal(t, sessions[name].ID, infos[i].ID)
		read, err := r.handleReadSession(t.Context(), running, tools.ToolCall{
			Function: tools.FunctionCall{Arguments: fmt.Sprintf(`{"session_id":"-%d"}`, i+1)},
		}, nil, nil)
		require.NoError(t, err)
		assert.Contains(t, read.Output, name+" question")
	}
}
