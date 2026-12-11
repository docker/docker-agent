package runtime

import (
	"context"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/tools"
)

func TestDeriveBackground_InheritsConfigurationAndAnswersThroughParent(t *testing.T) {
	t.Parallel()

	var askedBy string
	parent, err := NewLocalRuntime(t.Context(), newTestTeam(t),
		WithModelStore(mockModelStore{}),
		WithRetryOnRateLimit(),
		WithElicitationHandler(func(ctx context.Context, req *mcp.ElicitParams) (tools.ElicitationResult, error) {
			askedBy = req.Message
			return tools.ElicitationResult{Action: tools.ElicitationActionAccept}, nil
		}),
	)
	require.NoError(t, err)
	child, err := parent.deriveBackground(t.Context(), parent.team, "child", withParentBackgroundTasks())
	require.NoError(t, err)
	t.Cleanup(func() { closeBackgroundRuntime(context.WithoutCancel(t.Context()), child, false) })

	assert.True(t, child.fallback.retryOnRateLimit, "options are inherited")
	assert.Equal(t, "child", child.currentAgentName())
	assert.NotSame(t, parent.steerQueue, child.steerQueue, "steering the parent must not reach the task")
	assert.Same(t, parent.bgAgents, child.bgAgents)
	assert.Same(t, parent.currentBudget(), child.currentBudget())

	result, err := child.requestElicitation(t.Context(), elicitationSpec{message: "ask"})
	require.NoError(t, err)
	assert.Equal(t, tools.ElicitationActionAccept, result.Action)
	assert.Equal(t, "ask", askedBy)

	_, err = parent.TogglePause(t.Context())
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	assert.ErrorIs(t, child.waitIfPaused(ctx), context.DeadlineExceeded, "the task pauses with its parent")
}
