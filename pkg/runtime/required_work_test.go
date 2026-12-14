package runtime

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/config"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/team"
	"github.com/docker/docker-agent/pkg/tools"
	"github.com/docker/docker-agent/pkg/tools/builtin/backgroundjobs"
)

func TestRequiredWorkCompletionBoundary(t *testing.T) {
	for _, output := range []string{"Exit Code: 0", "Status: failed; Exit Code: 1"} {
		t.Run(output, func(t *testing.T) {
			rt, a := newTestRuntime(t)
			sess := session.New(session.WithUserMessage("run validation"))
			var waited bool
			require.NoError(t, rt.requiredWork.register(t.Context(), sess.ID, tools.RequiredWork{ID: "build", Deadline: time.Now().Add(time.Minute), Wait: func(context.Context) (string, error) { waited = true; return output, nil }}))
			events := make(chan Event, 32)
			turn := &turn{sess: sess, a: a, ls: &loopState{}, events: NewChannelSink(events)}
			control, reason := rt.afterAnswer(t.Context(), turn, &modelAnswer{Content: "done"}, 0)
			assert.True(t, waited)
			assert.Equal(t, turnContinue, control)
			assert.Equal(t, turnEndReasonContinue, reason)
			assert.Contains(t, sess.GetLastUserMessageContent(), output)
			assert.Contains(t, sess.GetLastUserMessageContent(), "failed operation is not a successful verification")
			assert.Empty(t, rt.requiredWork.take(sess.ID))
		})
	}
}

func TestRequiredWorkSessionIsolation(t *testing.T) {
	rt, _ := newTestRuntime(t)
	require.NoError(t, rt.requiredWork.register(t.Context(), "other", tools.RequiredWork{ID: "job", Deadline: time.Now().Add(time.Minute), Wait: func(context.Context) (string, error) { t.Fatal("wrong session"); return "", nil }}))
	resolved, err := rt.resolveRequiredWork(t.Context(), session.New(), NewChannelSink(make(chan Event, 8)))
	require.NoError(t, err)
	assert.False(t, resolved)
	assert.Len(t, rt.requiredWork.take("other"), 1)
}

func TestRequiredWorkDeadlineAndCancellation(t *testing.T) {
	for _, cancelled := range []bool{false, true} {
		t.Run(map[bool]string{false: "deadline", true: "cancellation"}[cancelled], func(t *testing.T) {
			rt, a := newTestRuntime(t)
			sess := session.New(session.WithUserMessage("validate"))
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if cancelled {
				cancel()
			}
			require.NoError(t, rt.requiredWork.register(t.Context(), sess.ID, tools.RequiredWork{ID: "job", Deadline: time.Now().Add(-time.Second), Wait: func(ctx context.Context) (string, error) { <-ctx.Done(); return "", ctx.Err() }}))
			events := make(chan Event, 32)
			control, reason := rt.afterAnswer(ctx, &turn{sess: sess, a: a, ls: &loopState{}, events: NewChannelSink(events)}, &modelAnswer{Content: "done", FinishReason: chat.FinishReasonStop}, 0)
			assert.Equal(t, turnExit, control)
			if cancelled {
				assert.Equal(t, turnEndReasonCanceled, reason)
			} else {
				assert.Equal(t, turnEndReasonError, reason)
			}
		})
	}
}

func TestRequiredWorkRegistrationThroughDispatcher(t *testing.T) {
	var registered bool
	agentTools := []tools.Tool{{Name: "finite_job", Parameters: map[string]any{}, Handler: func(ctx context.Context, _ tools.ToolCall, host tools.Runtime) (*tools.ToolCallResult, error) {
		require.True(t, host.Supports(tools.CapabilityRequiredWork))
		registrar, ok := host.(tools.RequiredWorkRegistrar)
		require.True(t, ok)
		err := registrar.RegisterRequiredWork(ctx, tools.RequiredWork{ID: "job", Deadline: time.Now().Add(time.Minute), Wait: func(context.Context) (string, error) { registered = true; return "Exit Code: 0", nil }})
		return tools.ResultSuccess("started"), err
	}}}
	root := agent.New("root", "test", agent.WithModel(&mockProvider{id: "test/mock-model", stream: &mockStream{}}), agent.WithToolSets(newStubToolSet(nil, agentTools, nil)))
	rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root)), WithSessionCompaction(false), WithModelStore(mockModelStore{}))
	require.NoError(t, err)
	sess := session.New(session.WithUserMessage("validate"), session.WithToolsApproved(true))
	events := NewChannelSink(make(chan Event, 32))
	stopped, message := rt.processToolCalls(t.Context(), sess, root, []tools.ToolCall{{ID: "call", Type: "function", Function: tools.FunctionCall{Name: "finite_job", Arguments: "{}"}}}, agentTools, events, nil)
	require.False(t, stopped, message)
	resolved, err := rt.resolveRequiredWork(t.Context(), sess, events)
	require.NoError(t, err)
	assert.True(t, resolved)
	assert.True(t, registered)
}

func TestRequiredWorkRunStreamWithRealBackgroundJob(t *testing.T) {
	background := backgroundjobs.New(nil, &config.RuntimeConfig{Config: config.Config{WorkingDir: t.TempDir()}})
	prov := &queueProvider{id: "test/mock-model", streams: []chat.MessageStream{
		newStreamBuilder().AddToolCallName("build", "run_background_job").AddToolCallArguments("build", `{"cmd":"echo checked","required":true}`).AddToolCallStopWithUsage(1, 1).Build(),
		newStreamBuilder().AddContent("Draft before observing completion").AddStopWithUsage(1, 1).Build(),
		newStreamBuilder().AddContent("Verified terminal result").AddStopWithUsage(1, 1).Build(),
	}}
	root := agent.New("root", "test", agent.WithModel(prov), agent.WithToolSets(tools.WithName(background, "background_jobs")))
	rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root)), WithSessionCompaction(false), WithModelStore(mockModelStore{}))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, rt.Close()) })
	sess := session.New(session.WithUserMessage("run validation"), session.WithToolsApproved(true))
	var terminalOutputSeen bool
	for event := range rt.RunStream(t.Context(), sess) {
		if message, ok := event.(*UserMessageEvent); ok && strings.Contains(message.Message, "Exit Code: 0") {
			terminalOutputSeen = true
		}
		if stopped, ok := event.(*StreamStoppedEvent); ok {
			assert.Equal(t, turnEndReasonNormal, stopped.Reason)
			assert.True(t, terminalOutputSeen)
		}
		if failure, ok := event.(*ErrorEvent); ok {
			t.Errorf("unexpected runtime error: %s", failure.Error)
		}
	}
	assert.True(t, terminalOutputSeen)
	assert.Equal(t, "Verified terminal result", sess.GetLastAssistantMessageContent())
}

func TestRequiredWorkRegistrationValidation(t *testing.T) {
	var registry requiredWorkRegistry
	require.Error(t, registry.register(t.Context(), "s", tools.RequiredWork{}))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, registry.register(ctx, "s", tools.RequiredWork{}), context.Canceled)
}
