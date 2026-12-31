package runtime

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/team"
	"github.com/docker/docker-agent/pkg/tools"
	agenttool "github.com/docker/docker-agent/pkg/tools/builtin/agent"
)

func TestDeriveBackground_InheritsConfigurationAndAnswersThroughParent(t *testing.T) {
	t.Parallel()

	var askedBy string
	model := &queueProvider{id: "test/mock-model", streams: []chat.MessageStream{
		newStreamBuilder().AddContent("done").AddStopWithUsage(1, 1).Build(),
	}}
	agents := team.New(team.WithAgents(
		agent.New("root", "root agent", agent.WithModel(&mockProvider{id: "test/mock-model"})),
		agent.New("child", "child agent", agent.WithModel(model)),
	))
	parent, err := NewLocalRuntime(t.Context(), agents,
		WithModelStore(mockModelStore{}),
		WithRetryOnRateLimit(),
		WithElicitationHandler(func(ctx context.Context, req *mcp.ElicitParams) (tools.ElicitationResult, error) {
			askedBy = req.Message
			return tools.ElicitationResult{Action: tools.ElicitationActionAccept}, nil
		}),
	)
	require.NoError(t, err)
	child, err := parent.delegation.deriveBackground(t.Context(), parent.team, "child", withParentBackgroundTasks())
	require.NoError(t, err)
	t.Cleanup(func() { closeBackgroundRuntime(context.WithoutCancel(t.Context()), child, false) })

	assert.True(t, child.fallback.retryOnRateLimit, "options are inherited")
	assert.Equal(t, "child", child.currentAgentName())
	assert.NotSame(t, parent.control.steerQueue, child.control.steerQueue, "steering the parent must not reach the task")
	assert.Same(t, parent.delegation.bgAgents, child.delegation.bgAgents)
	assert.Same(t, parent.currentBudget(), child.currentBudget())

	result, err := child.requestElicitation(t.Context(), elicitationSpec{message: "ask"})
	require.NoError(t, err)
	assert.Equal(t, tools.ElicitationActionAccept, result.Action)
	assert.Equal(t, "ask", askedBy)

	_, err = parent.TogglePause(t.Context())
	require.NoError(t, err)
	sess := session.New(session.WithUserMessage("work"))
	events := child.RunStream(t.Context(), sess)
	for event := range events {
		if _, ok := event.(*PausedEvent); ok {
			break
		}
	}
	assert.Len(t, model.streams, 1, "the task pauses with its parent before calling the model")
	_, err = parent.TogglePause(t.Context())
	require.NoError(t, err)
	for range events {
	}
	assert.Empty(t, model.streams)
	assert.Equal(t, "done", sess.GetLastAssistantMessageContent(), "the task continues after resume")
}

func TestBackgroundTaskRecallsReachParentAfterItEnds(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		parent, err := NewLocalRuntime(t.Context(), newTestTeam(t), WithModelStore(mockModelStore{}))
		require.NoError(t, err)
		defer func() { assert.NoError(t, parent.Close()) }()
		var (
			mu       sync.Mutex
			accept   bool
			recalled []string
		)
		parent.SetRecallHandler(func(_ context.Context, msg QueuedMessage) bool {
			mu.Lock()
			defer mu.Unlock()
			if accept {
				recalled = append(recalled, msg.Content)
			}
			return accept
		})
		setAccept := func(v bool) {
			mu.Lock()
			defer mu.Unlock()
			accept = v
		}
		delivered := func() []string {
			mu.Lock()
			defer mu.Unlock()
			return slices.Clone(recalled)
		}
		child, err := parent.delegation.deriveBackground(t.Context(), parent.team, "child", withParentBackgroundTasks())
		require.NoError(t, err)

		require.NoError(t, child.recall(t.Context(), QueuedMessage{Content: "undelivered"}))
		closeBackgroundRuntime(t.Context(), child, false)
		assert.Empty(t, delivered(), "the parent refuses recalls for now")

		setAccept(true)
		synctest.Sleep(recallHandOverRetryDelay)
		synctest.Wait()
		require.Equal(t, []string{"undelivered"}, delivered())
		require.NoError(t, child.recall(t.Context(), QueuedMessage{Content: "scheduled"}))

		assert.Equal(t, []string{"undelivered", "scheduled"}, delivered(), "each recall reaches the parent exactly once")
	})
}

func TestBackgroundTasksShareFallbackCooldown(t *testing.T) {
	t.Parallel()

	primary := &countingProvider{id: "primary/rate-limited", failCount: 100, err: errors.New("POST /v1/chat/completions: 429 Too Many Requests")}
	fallback := &queueProvider{id: "fallback/ok", streams: []chat.MessageStream{
		newStreamBuilder().AddContent("first").AddStopWithUsage(1, 1).Build(),
		newStreamBuilder().AddContent("second").AddStopWithUsage(1, 1).Build(),
	}}
	worker := agent.New("worker", "worker agent", agent.WithModel(primary), agent.WithFallbackModel(fallback))
	root := agent.New("root", "root agent", agent.WithModel(&mockProvider{id: "test/mock-model", stream: &mockStream{}}))
	agent.WithSubAgents(worker)(root)
	rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root, worker)),
		WithSessionCompaction(false), WithModelStore(mockModelStore{}))
	require.NoError(t, err)

	parent := session.New(session.WithUserMessage("go"))
	for _, want := range []string{"first", "second"} {
		result := rt.RunAgent(t.Context(), agenttool.RunParams{AgentName: "worker", Task: "work", ParentSession: parent})
		require.Empty(t, result.ErrMsg)
		assert.Equal(t, want, result.Result)
	}
	assert.Equal(t, 1, primary.callCount, "the second task skips the rate-limited model")
}

func TestDelegationRunner_ZeroValueAndEventHandlers(t *testing.T) {
	t.Parallel()

	var d delegationRunner
	assert.False(t, d.isBackground())
	assert.False(t, d.hasActiveTasks())
	assert.True(t, d.ownsBackgroundTasks())
	d.registerTools(map[string]ToolHandlerFunc{})
	d.emitEvent(t.Context(), BackgroundAgentStatus("s1", "worker", true))
	d.close()

	var plain, contextual int
	d.setEventHandler(func(Event) { plain++ })
	d.emitEvent(t.Context(), BackgroundAgentStatus("s1", "worker", true))
	assert.Equal(t, 1, plain)
	assert.Equal(t, 0, contextual)

	d.setContextualEventHandler(func(context.Context, Event) { contextual++ })
	d.emitEvent(t.Context(), BackgroundAgentStatus("s1", "worker", false))
	assert.Equal(t, 1, plain, "contextual handler must replace plain handler")
	assert.Equal(t, 1, contextual)

	d.setEventHandler(nil)
	d.emitEvent(t.Context(), BackgroundAgentStatus("s1", "worker", false))
	assert.Equal(t, 1, plain)
	assert.Equal(t, 1, contextual)
}

func TestBackgroundTaskRecallsDroppedWhenParentRetiresBeforeHandOver(t *testing.T) {
	t.Parallel()

	parent, err := NewLocalRuntime(t.Context(), newTestTeam(t), WithModelStore(mockModelStore{}))
	require.NoError(t, err)
	defer func() { assert.NoError(t, parent.Close()) }()

	var (
		mu       sync.Mutex
		recalled []string
	)
	parent.SetRecallHandler(func(_ context.Context, msg QueuedMessage) bool {
		mu.Lock()
		defer mu.Unlock()
		recalled = append(recalled, msg.Content)
		return true
	})

	child, err := parent.delegation.deriveBackground(t.Context(), parent.team, "root")
	require.NoError(t, err)

	require.NoError(t, child.recall(t.Context(), QueuedMessage{Content: "queued-before-retire"}))

	// /new retires the parent's conversation while the background task is still running.
	parent.RetireRecalls()

	// Closing the background task hands over its recalls to parent, which must drop them.
	closeBackgroundRuntime(t.Context(), child, false)
	require.NoError(t, child.recall(t.Context(), QueuedMessage{Content: "late-after-handover"}))

	mu.Lock()
	got := slices.Clone(recalled)
	mu.Unlock()
	assert.Empty(t, got, "recalls from a background task started before RetireRecalls must not reach the replacement conversation")
	assert.Zero(t, parent.QueueStatus().SteerDepth)
}
