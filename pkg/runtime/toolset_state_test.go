package runtime

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/model/provider"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/team"
	"github.com/docker/docker-agent/pkg/tools"
	"github.com/docker/docker-agent/pkg/tools/builtin/deferred"
)

type staticToolSet struct {
	list []tools.Tool
}

func (s *staticToolSet) Tools(context.Context) ([]tools.Tool, error) {
	return s.list, nil
}

func newDeferredAgent(m provider.Provider, pingCalls *atomic.Int32, extraTools ...tools.Tool) *agent.Agent {
	ping := tools.Tool{
		Name:        "secret_ping",
		Description: "Responds pong",
		Parameters:  map[string]any{"type": "object"},
		Handler: func(context.Context, tools.ToolCall, tools.Runtime) (*tools.ToolCallResult, error) {
			pingCalls.Add(1)
			return tools.ResultSuccess("pong"), nil
		},
	}

	dt := deferred.New()
	dt.AddSource(&staticToolSet{list: []tools.Tool{ping}}, true, nil)

	opts := []agent.Opt{
		agent.WithModel(m),
		agent.WithToolSets(dt),
	}
	if len(extraTools) > 0 {
		opts = append(opts, agent.WithTools(extraTools...))
	}
	return agent.New("root", "You are a test agent", opts...)
}

func TestLocalRuntime_DeferredToolsPersistAcrossSQLiteResume(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	store := durableStore(t)

	var pingCalls atomic.Int32
	model1 := &queueProvider{
		id: "test/mock-model",
		streams: []chat.MessageStream{
			newStreamBuilder().
				AddToolCallName("call_1", deferred.ToolNameAddTool).
				AddToolCallArguments("call_1", `{"name":"secret_ping"}`).
				AddStopWithUsage(1, 1).
				Build(),
			newStreamBuilder().
				AddContent("activated").
				AddStopWithUsage(1, 1).
				Build(),
		},
	}

	rt1, err := NewLocalRuntime(ctx, team.New(team.WithAgents(newDeferredAgent(model1, &pingCalls))),
		WithSessionStore(store), WithSessionCompaction(false), WithModelStore(mockModelStore{}))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, rt1.Close()) })

	sess := session.New(session.WithUserMessage("activate secret_ping"), session.WithToolsApproved(true))
	require.NoError(t, store.AddSession(ctx, sess))

	_, err = rt1.Run(ctx, sess)
	require.NoError(t, err)

	// New process: brand-new runtime, agent, and empty deferred toolset loading from SQLite.
	reloaded, err := store.GetSession(ctx, sess.ID)
	require.NoError(t, err)
	assert.Equal(t, `["secret_ping"]`, reloaded.AttributesSnapshot()[toolsetStateAttributeKey("root", "deferred")])

	model2 := &queueProvider{
		id: "test/mock-model",
		streams: []chat.MessageStream{
			newStreamBuilder().
				AddToolCallName("call_2", "secret_ping").
				AddToolCallArguments("call_2", `{}`).
				AddStopWithUsage(1, 1).
				Build(),
			newStreamBuilder().
				AddContent("done").
				AddStopWithUsage(1, 1).
				Build(),
		},
	}

	rt2, err := NewLocalRuntime(ctx, team.New(team.WithAgents(newDeferredAgent(model2, &pingCalls))),
		WithSessionStore(store), WithSessionCompaction(false), WithModelStore(mockModelStore{}))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, rt2.Close()) })

	// Startup info restoration also exposes the activated tool immediately before a new prompt runs.
	rt2.RestoreSessionToolsetState(ctx, reloaded)
	currentTools, err := rt2.CurrentAgentTools(ctx)
	require.NoError(t, err)
	assert.Contains(t, toolNames(currentTools), "secret_ping")

	reloaded.AddMessage(session.UserMessage("call secret_ping now"))
	msgs, err := rt2.Run(ctx, reloaded)
	require.NoError(t, err)
	require.NotEmpty(t, msgs)
	assert.Equal(t, int32(1), pingCalls.Load(), "secret_ping should execute directly after resume without add_tool")
}

func TestLocalRuntime_StatefulSessionIsolation(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	store := durableStore(t)

	var pingCalls atomic.Int32
	model := &queueProvider{
		id: "test/mock-model",
		streams: []chat.MessageStream{
			// Session A activates secret_ping.
			newStreamBuilder().
				AddToolCallName("call_1", deferred.ToolNameAddTool).
				AddToolCallArguments("call_1", `{"name":"secret_ping"}`).
				AddStopWithUsage(1, 1).
				Build(),
			newStreamBuilder().AddContent("activated").AddStopWithUsage(1, 1).Build(),
			// Session B tries to call secret_ping directly without activating it.
			newStreamBuilder().
				AddToolCallName("call_2", "secret_ping").
				AddToolCallArguments("call_2", `{}`).
				AddStopWithUsage(1, 1).
				Build(),
			newStreamBuilder().AddContent("failed as expected").AddStopWithUsage(1, 1).Build(),
		},
	}

	rt, err := NewLocalRuntime(ctx, team.New(team.WithAgents(newDeferredAgent(model, &pingCalls))),
		WithSessionStore(store), WithSessionCompaction(false), WithModelStore(mockModelStore{}))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, rt.Close()) })

	sessA := session.New(session.WithUserMessage("activate"), session.WithToolsApproved(true))
	require.NoError(t, store.AddSession(ctx, sessA))
	_, err = rt.Run(ctx, sessA)
	require.NoError(t, err)

	sessB := session.New(session.WithUserMessage("call directly"), session.WithToolsApproved(true))
	require.NoError(t, store.AddSession(ctx, sessB))
	_, err = rt.Run(ctx, sessB)
	require.NoError(t, err)

	assert.Zero(t, pingCalls.Load(), "session B must not inherit session A's activated deferred tools")
	assert.NotContains(t, sessB.AttributesSnapshot(), toolsetStateAttributeKey("root", "deferred"))
}

func TestDurableRuntime_DeferredToolsSurviveSuspendAndContinueStream(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	store := durableStore(t)

	var pingCalls atomic.Int32
	running := make(chan struct{})
	pauseTool := tools.Tool{
		Name:        "pause_here",
		Parameters:  map[string]any{"type": "object"},
		Annotations: tools.ToolAnnotations{IdempotentHint: true},
		Handler: func(toolCtx context.Context, _ tools.ToolCall, _ tools.Runtime) (*tools.ToolCallResult, error) {
			close(running)
			<-toolCtx.Done()
			return nil, toolCtx.Err()
		},
	}

	model1 := &queueProvider{
		id: "test/mock-model",
		streams: []chat.MessageStream{
			newStreamBuilder().
				AddToolCallName("call_1", deferred.ToolNameAddTool).
				AddToolCallArguments("call_1", `{"name":"secret_ping"}`).
				AddToolCallStopWithUsage(1, 1).
				Build(),
			newStreamBuilder().
				AddToolCallName("call_2", "pause_here").
				AddToolCallArguments("call_2", `{}`).
				AddToolCallStopWithUsage(1, 1).
				Build(),
		},
	}
	rt1 := durableRuntime(t, store, newDeferredAgent(model1, &pingCalls, pauseTool))
	t.Cleanup(func() { require.NoError(t, rt1.Close()) })

	runCtx, cancelRun := context.WithCancelCause(ctx)
	defer cancelRun(nil)
	sess := session.New(session.WithUserMessage("activate and pause"), session.WithToolsApproved(true))
	for ev := range rt1.RunStream(runCtx, sess) {
		if tcEv, ok := ev.(*ToolCallEvent); ok && tcEv.ToolCall.Function.Name == "pause_here" {
			<-running
			cancelRun(ErrSuspended)
		}
	}

	// New durable runtime takes up the suspended run: call_2 resumes cleanly,
	// and on the next model step secret_ping is available without calling add_tool again.
	var pauseRuns atomic.Int32
	resumePauseTool := tools.Tool{
		Name:        "pause_here",
		Parameters:  map[string]any{"type": "object"},
		Annotations: tools.ToolAnnotations{IdempotentHint: true},
		Handler: func(context.Context, tools.ToolCall, tools.Runtime) (*tools.ToolCallResult, error) {
			pauseRuns.Add(1)
			return tools.ResultSuccess("resumed"), nil
		},
	}
	model2 := &queueProvider{
		id: "test/mock-model",
		streams: []chat.MessageStream{
			newStreamBuilder().
				AddToolCallName("call_3", "secret_ping").
				AddToolCallArguments("call_3", `{}`).
				AddToolCallStopWithUsage(1, 1).
				Build(),
			newStreamBuilder().
				AddContent("done").
				AddStopWithUsage(1, 1).
				Build(),
		},
	}
	rt2 := durableRuntime(t, store, newDeferredAgent(model2, &pingCalls, resumePauseTool))
	t.Cleanup(func() { require.NoError(t, rt2.Close()) })

	continued(t, rt2, sess.ID)

	assert.Equal(t, int32(1), pauseRuns.Load())
	assert.Equal(t, int32(1), pingCalls.Load(), "secret_ping must stay activated across DurableRuntime.ContinueStream")
}

type runSaveNotifier struct {
	session.Store
	session.RunStore
	onSave func(checkpoint []byte)
}

func (s *runSaveNotifier) SaveRun(ctx context.Context, sessionID string, data []byte) error {
	err := s.RunStore.SaveRun(ctx, sessionID, data)
	if err == nil && s.onSave != nil {
		s.onSave(data)
	}
	return err
}

// Exercises a durable run interrupted mid-batch right after add_tool checkpoints,
// before the second tool call finishes.
func TestDurableRuntime_DeferredToolsSurviveMidBatchSuspend(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	sqlite := durableStore(t)

	addToolCheckpointed := make(chan struct{})
	var notifyOnce sync.Once
	store := &runSaveNotifier{
		Store:    sqlite,
		RunStore: sqlite.(session.RunStore),
		onSave: func(data []byte) {
			if strings.Contains(string(data), `\"secret_ping\"`) {
				notifyOnce.Do(func() { close(addToolCheckpointed) })
			}
		},
	}

	var pingCalls atomic.Int32
	pauseTool := tools.Tool{
		Name:        "pause_here",
		Parameters:  map[string]any{"type": "object"},
		Annotations: tools.ToolAnnotations{IdempotentHint: true},
		Handler: func(toolCtx context.Context, _ tools.ToolCall, _ tools.Runtime) (*tools.ToolCallResult, error) {
			<-toolCtx.Done()
			return nil, toolCtx.Err()
		},
	}

	model1 := &queueProvider{
		id: "test/mock-model",
		streams: []chat.MessageStream{
			newStreamBuilder().
				AddToolCallName("call_1", deferred.ToolNameAddTool).
				AddToolCallArguments("call_1", `{"name":"secret_ping"}`).
				AddToolCallName("call_2", "pause_here").
				AddToolCallArguments("call_2", `{}`).
				AddToolCallStopWithUsage(1, 1).
				Build(),
		},
	}
	rt1 := durableRuntime(t, store, newDeferredAgent(model1, &pingCalls, pauseTool))
	t.Cleanup(func() { require.NoError(t, rt1.Close()) })

	runCtx, cancelRun := context.WithCancelCause(ctx)
	defer cancelRun(nil)
	sess := session.New(session.WithUserMessage("activate and pause mid-batch"), session.WithToolsApproved(true))
	go func() {
		<-addToolCheckpointed
		cancelRun(ErrSuspended)
	}()
	drain(rt1.RunStream(runCtx, sess))

	var pauseRuns atomic.Int32
	resumePauseTool := tools.Tool{
		Name:        "pause_here",
		Parameters:  map[string]any{"type": "object"},
		Annotations: tools.ToolAnnotations{IdempotentHint: true},
		Handler: func(context.Context, tools.ToolCall, tools.Runtime) (*tools.ToolCallResult, error) {
			pauseRuns.Add(1)
			return tools.ResultSuccess("resumed"), nil
		},
	}
	model2 := &queueProvider{
		id: "test/mock-model",
		streams: []chat.MessageStream{
			newStreamBuilder().
				AddToolCallName("call_3", "secret_ping").
				AddToolCallArguments("call_3", `{}`).
				AddToolCallStopWithUsage(1, 1).
				Build(),
			newStreamBuilder().
				AddContent("done").
				AddStopWithUsage(1, 1).
				Build(),
		},
	}
	rt2 := durableRuntime(t, sqlite, newDeferredAgent(model2, &pingCalls, resumePauseTool))
	t.Cleanup(func() { require.NoError(t, rt2.Close()) })

	continued(t, rt2, sess.ID)

	assert.Equal(t, int32(1), pauseRuns.Load())
	assert.Equal(t, int32(1), pingCalls.Load(), "add_tool activation recorded mid-batch must survive ContinueStream")
}
