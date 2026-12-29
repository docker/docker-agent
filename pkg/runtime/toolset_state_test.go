package runtime

import (
	"context"
	"encoding/json"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/config/types"
	"github.com/docker/docker-agent/pkg/hooks"
	"github.com/docker/docker-agent/pkg/model/provider"
	"github.com/docker/docker-agent/pkg/model/provider/base"
	"github.com/docker/docker-agent/pkg/modelsdev"
	"github.com/docker/docker-agent/pkg/runtime/toolexec"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/team"
	"github.com/docker/docker-agent/pkg/tools"
	"github.com/docker/docker-agent/pkg/tools/builtin/deferred"
	"github.com/docker/docker-agent/pkg/tools/mcp"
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
	assert.Contains(t, reloaded.AttributesSnapshot()[toolsetStateAttributeKey("root", "deferred")], `"secret_ping"`)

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

	// Startup info restoration also exposes the activated tool immediately for this session.
	rt2.RestoreSessionToolsetState(ctx, reloaded)
	currentTools, err := rt2.CurrentAgentTools(tools.WithStateScope(ctx, reloaded.ID))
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
			var cp checkpoint
			if json.Unmarshal(data, &cp) == nil && cp.Session.Attributes[toolsetStateAttributeKey("root", "deferred")] != "" {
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

// A durable run that finishes normally must persist final toolset attributes
// to SQLite before dropping the run record so a fresh runtime can reload without ContinueStream.
func TestDurableRuntime_NormalCompletionPersistsAcrossSQLiteReload(t *testing.T) {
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
				AddToolCallStopWithUsage(1, 1).
				Build(),
			newStreamBuilder().
				AddContent("activated").
				AddStopWithUsage(1, 1).
				Build(),
		},
	}

	rt1 := durableRuntime(t, store, newDeferredAgent(model1, &pingCalls))
	t.Cleanup(func() { require.NoError(t, rt1.Close()) })

	sess := session.New(session.WithUserMessage("activate tool"), session.WithToolsApproved(true))
	drain(rt1.RunStream(ctx, sess))
	assert.Empty(t, recordedRuns(t, store), "completed durable run drops its run record")

	reloaded, err := store.GetSession(ctx, sess.ID)
	require.NoError(t, err)
	assert.Contains(t, reloaded.AttributesSnapshot()[toolsetStateAttributeKey("root", "deferred")], `"secret_ping"`)

	model2 := &queueProvider{
		id: "test/mock-model",
		streams: []chat.MessageStream{
			newStreamBuilder().
				AddToolCallName("call_2", "secret_ping").
				AddToolCallArguments("call_2", `{}`).
				AddToolCallStopWithUsage(1, 1).
				Build(),
			newStreamBuilder().
				AddContent("done").
				AddStopWithUsage(1, 1).
				Build(),
		},
	}
	rt2 := durableRuntime(t, store, newDeferredAgent(model2, &pingCalls))
	t.Cleanup(func() { require.NoError(t, rt2.Close()) })

	reloaded.AddMessage(session.UserMessage("run secret_ping without ContinueStream"))
	drain(rt2.RunStream(ctx, reloaded))

	assert.Equal(t, int32(1), pingCalls.Load(), "fresh runtime loading SQLite after normal durable run must keep secret_ping active")
}

// Suspending inside a post_tool_use hook (CallRecorded checkpoint) happens before
// CallFinished; resume skips add_tool and runs only the hook, so the activation
// must already be checkpointed with CallRecorded.
func TestDurableRuntime_DeferredToolsSurviveCallRecordedSuspendInPostHook(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	store := durableStore(t)

	runCtx, cancelRun := context.WithCancelCause(ctx)
	defer cancelRun(nil)

	var pingCalls atomic.Int32
	var postHookCalls atomic.Int32

	makeRegistry := func(suspendFirstCall bool) *hooks.Registry {
		reg := hooks.NewRegistry()
		require.NoError(t, reg.RegisterBuiltin("post_add_hook", func(context.Context, *hooks.Input, []string) (*hooks.Output, error) {
			n := postHookCalls.Add(1)
			if suspendFirstCall && n == 1 {
				// Confirm CallRecorded + toolset activation are ALREADY checkpointed before hook finishes.
				runs := recordedRuns(t, store)
				if assert.Len(t, runs, 1) {
					var cp checkpoint
					require.NoError(t, json.Unmarshal(runs[0].Checkpoint, &cp))
					assert.Equal(t, toolexec.CallRecorded, cp.Calls["call_1"].Progress)
					assert.Contains(t, cp.Session.Attributes[toolsetStateAttributeKey("root", "deferred")], `"secret_ping"`)
				}
				cancelRun(ErrSuspended)
			}
			return nil, nil
		}))
		return reg
	}

	hookCfg := &latest.HooksConfig{
		PostToolUse: []latest.HookMatcherConfig{{
			Matcher: deferred.ToolNameAddTool,
			Hooks:   []latest.HookDefinition{{Type: "builtin", Command: "post_add_hook"}},
		}},
	}

	model1 := &queueProvider{
		id: "test/mock-model",
		streams: []chat.MessageStream{
			newStreamBuilder().
				AddToolCallName("call_1", deferred.ToolNameAddTool).
				AddToolCallArguments("call_1", `{"name":"secret_ping"}`).
				AddToolCallStopWithUsage(1, 1).
				Build(),
		},
	}
	rt1 := durableRuntime(t, store, newDeferredAgentWithHooks(model1, &pingCalls, hookCfg))
	rt1.hooks.registry = makeRegistry(true)
	rt1.hooks.buildExecutors()
	t.Cleanup(func() { require.NoError(t, rt1.Close()) })

	sess := session.New(session.WithUserMessage("activate with post hook"), session.WithToolsApproved(true))
	drain(rt1.RunStream(runCtx, sess))
	assert.Equal(t, int32(1), postHookCalls.Load())

	model2 := &queueProvider{
		id: "test/mock-model",
		streams: []chat.MessageStream{
			newStreamBuilder().
				AddToolCallName("call_2", "secret_ping").
				AddToolCallArguments("call_2", `{}`).
				AddToolCallStopWithUsage(1, 1).
				Build(),
			newStreamBuilder().
				AddContent("done").
				AddStopWithUsage(1, 1).
				Build(),
		},
	}
	rt2 := durableRuntime(t, store, newDeferredAgentWithHooks(model2, &pingCalls, hookCfg))
	rt2.hooks.registry = makeRegistry(false)
	rt2.hooks.buildExecutors()
	t.Cleanup(func() { require.NoError(t, rt2.Close()) })

	continued(t, rt2, sess.ID)

	assert.Equal(t, int32(2), postHookCalls.Load(), "resumed CallRecorded step must re-run post_tool_use hook")
	assert.Equal(t, int32(1), pingCalls.Load(), "secret_ping activation saved at CallRecorded must survive resume without re-running add_tool")
}

func newDeferredAgentWithHooks(m provider.Provider, pingCalls *atomic.Int32, hookCfg *latest.HooksConfig, extraTools ...tools.Tool) *agent.Agent {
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
		agent.WithHooks(hookCfg),
	}
	if len(extraTools) > 0 {
		opts = append(opts, agent.WithTools(extraTools...))
	}
	return agent.New("root", "You are a test agent", opts...)
}

// Pre-change v1 checkpoints omit `attributes`; DiscardRun and ContinueStream
// must preserve unrelated host attributes stored in SQLite.
func TestDurableRuntime_PreChangeV1CheckpointPreservesAttributes(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	store := durableStore(t)
	runs := store.(session.RunStore)

	preChangePayload := []byte(`{"version":1,"phase":"starting","agent":{"current":"root"},"session":{},"state":{}}`)

	t.Run("DiscardRun", func(t *testing.T) {
		sess := session.New(
			session.WithUserMessage("legacy run"),
			session.WithAttributes(map[string]string{
				"daw.workspace_path": "/ws",
				"daw.worktree_id":    "wt-1",
			}),
		)
		require.NoError(t, runs.BeginRun(ctx, sess, nil, preChangePayload))
		require.NoError(t, runs.SuspendRun(ctx, sess.ID))

		rt := durableRuntime(t, store, rootAgent(&transcriptProvider{}))
		t.Cleanup(func() { require.NoError(t, rt.Close()) })

		require.NoError(t, rt.DiscardRun(ctx, sess.ID))

		reloaded, err := store.GetSession(ctx, sess.ID)
		require.NoError(t, err)
		assert.Equal(t, map[string]string{
			"daw.workspace_path": "/ws",
			"daw.worktree_id":    "wt-1",
		}, reloaded.AttributesSnapshot())
	})

	t.Run("ContinueStream", func(t *testing.T) {
		sess := session.New(
			session.WithUserMessage("legacy resume"),
			session.WithAttributes(map[string]string{
				"daw.workspace_path": "/ws2",
				"daw.worktree_id":    "wt-2",
			}),
		)
		require.NoError(t, runs.BeginRun(ctx, sess, nil, preChangePayload))
		require.NoError(t, runs.SuspendRun(ctx, sess.ID))

		model := &transcriptProvider{
			answer: func(context.Context) chat.MessageStream {
				return newStreamBuilder().AddContent("resumed").AddStopWithUsage(1, 1).Build()
			},
		}
		rt := durableRuntime(t, store, rootAgent(model))
		t.Cleanup(func() { require.NoError(t, rt.Close()) })

		continued(t, rt, sess.ID)

		reloaded, err := store.GetSession(ctx, sess.ID)
		require.NoError(t, err)
		assert.Equal(t, map[string]string{
			"daw.workspace_path": "/ws2",
			"daw.worktree_id":    "wt-2",
		}, reloaded.AttributesSnapshot())
	})
}

// Two overlapping streams pinned to the same agent must keep their activated
// deferred tools isolated across restore, listing, execution, and snapshotting.
func TestLocalRuntime_OverlappingSessionsIsolateDeferredTools(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	store := durableStore(t)

	var aCalls, bCalls atomic.Int32
	barrierStarted := make(chan struct{})
	releaseA := make(chan struct{})

	toolA := tools.Tool{
		Name:        "tool_a",
		Description: "Session A tool",
		Parameters:  map[string]any{"type": "object"},
		Handler: func(context.Context, tools.ToolCall, tools.Runtime) (*tools.ToolCallResult, error) {
			aCalls.Add(1)
			return tools.ResultSuccess("ok a"), nil
		},
	}
	toolB := tools.Tool{
		Name:        "tool_b",
		Description: "Session B tool",
		Parameters:  map[string]any{"type": "object"},
		Handler: func(context.Context, tools.ToolCall, tools.Runtime) (*tools.ToolCallResult, error) {
			bCalls.Add(1)
			return tools.ResultSuccess("ok b"), nil
		},
	}
	syncTool := tools.Tool{
		Name:        "pause_a",
		Description: "Pauses session A mid-turn before next tool listing",
		Parameters:  map[string]any{"type": "object"},
		Handler: func(context.Context, tools.ToolCall, tools.Runtime) (*tools.ToolCallResult, error) {
			close(barrierStarted)
			<-releaseA
			return tools.ResultSuccess("continued"), nil
		},
	}

	dt := deferred.New()
	dt.AddSource(&staticToolSet{list: []tools.Tool{toolA, toolB}}, true, nil)

	streamA := []chat.MessageStream{
		// Session A activates tool_a.
		newStreamBuilder().
			AddToolCallName("a1", deferred.ToolNameAddTool).
			AddToolCallArguments("a1", `{"name":"tool_a"}`).
			AddToolCallStopWithUsage(1, 1).
			Build(),
		// Session A pauses in pause_a before listing tools for its next turn.
		newStreamBuilder().
			AddToolCallName("a2", "pause_a").
			AddToolCallArguments("a2", `{}`).
			AddToolCallStopWithUsage(1, 1).
			Build(),
		// After Session B runs concurrently and restores empty state, A must still call tool_a cleanly.
		newStreamBuilder().
			AddToolCallName("a3", "tool_a").
			AddToolCallArguments("a3", `{}`).
			AddToolCallStopWithUsage(1, 1).
			Build(),
		newStreamBuilder().AddContent("A done").AddStopWithUsage(1, 1).Build(),
	}
	streamB := []chat.MessageStream{
		// Session B starts while A has tool_a active, tries calling tool_a directly (must fail), then activates tool_b.
		newStreamBuilder().
			AddToolCallName("b1", "tool_a").
			AddToolCallArguments("b1", `{}`).
			AddToolCallStopWithUsage(1, 1).
			Build(),
		newStreamBuilder().
			AddToolCallName("b2", deferred.ToolNameAddTool).
			AddToolCallArguments("b2", `{"name":"tool_b"}`).
			AddToolCallStopWithUsage(1, 1).
			Build(),
		newStreamBuilder().
			AddToolCallName("b3", "tool_b").
			AddToolCallArguments("b3", `{}`).
			AddToolCallStopWithUsage(1, 1).
			Build(),
		newStreamBuilder().AddContent("B done").AddStopWithUsage(1, 1).Build(),
	}

	var idxA, idxB atomic.Int32
	routingModel := &funcProvider{
		id: "test/mock-model",
		fn: func(_ context.Context, msgs []chat.Message) chat.MessageStream {
			for _, m := range msgs {
				if m.Role == chat.MessageRoleUser && m.Content == "session A prompt" {
					i := int(idxA.Add(1)) - 1
					return streamA[i]
				}
			}
			i := int(idxB.Add(1)) - 1
			return streamB[i]
		},
	}

	root := agent.New("root", "You are a test agent",
		agent.WithModel(routingModel),
		agent.WithToolSets(dt),
		agent.WithTools(syncTool),
	)
	rt, err := NewLocalRuntime(ctx, team.New(team.WithAgents(root)),
		WithSessionStore(store), WithSessionCompaction(false), WithModelStore(mockModelStore{}))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, rt.Close()) })

	sessA := session.New(session.WithUserMessage("session A prompt"), session.WithAgentName("root"), session.WithToolsApproved(true))
	sessB := session.New(session.WithUserMessage("session B prompt"), session.WithAgentName("root"), session.WithToolsApproved(true))
	require.NoError(t, store.AddSession(ctx, sessA))
	require.NoError(t, store.AddSession(ctx, sessB))

	doneA := make(chan struct{})
	go func() {
		defer close(doneA)
		drain(rt.RunStream(ctx, sessA))
	}()

	<-barrierStarted
	drain(rt.RunStream(ctx, sessB))
	close(releaseA)
	<-doneA

	assert.Equal(t, int32(1), aCalls.Load(), "Session A must still execute tool_a after Session B overlapped on same agent")
	assert.Equal(t, int32(1), bCalls.Load(), "Session B must execute only its own tool_b")
	assert.Contains(t, sessA.AttributesSnapshot()[toolsetStateAttributeKey("root", "deferred")], `"tool_a"`)
	assert.NotContains(t, sessA.AttributesSnapshot()[toolsetStateAttributeKey("root", "deferred")], `"tool_b"`)
	assert.Contains(t, sessB.AttributesSnapshot()[toolsetStateAttributeKey("root", "deferred")], `"tool_b"`)
	assert.NotContains(t, sessB.AttributesSnapshot()[toolsetStateAttributeKey("root", "deferred")], `"tool_a"`)
}

type funcProvider struct {
	id string
	fn func(ctx context.Context, msgs []chat.Message) chat.MessageStream
}

func (p *funcProvider) ID() modelsdev.ID { return modelsdev.ParseIDOrZero(p.id) }

func (p *funcProvider) CreateChatCompletionStream(ctx context.Context, msgs []chat.Message, _ []tools.Tool) (chat.MessageStream, error) {
	return p.fn(ctx, msgs), nil
}

func (p *funcProvider) BaseConfig() base.Config { return base.Config{} }

func (p *funcProvider) MaxTokens() int { return 0 }

// BranchSession and ForkSession truncate the transcript at a point; activation
// state must follow that fork point (before vs after add_tool).
func TestLocalRuntime_BranchedSessionFollowsActivationPoint(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	store := durableStore(t)

	var pingCalls atomic.Int32
	secondTool := tools.Tool{
		Name:        "second_ping",
		Description: "Second deferred tool",
		Parameters:  map[string]any{"type": "object"},
		Handler: func(context.Context, tools.ToolCall, tools.Runtime) (*tools.ToolCallResult, error) {
			return tools.ResultSuccess("second"), nil
		},
	}
	newTwoDeferredAgent := func(m provider.Provider) *agent.Agent {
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
		dt.AddSource(&staticToolSet{list: []tools.Tool{ping, secondTool}}, true, nil)
		return agent.New("root", "You are a test agent", agent.WithModel(m), agent.WithToolSets(dt))
	}

	model1 := &queueProvider{
		id: "test/mock-model",
		streams: []chat.MessageStream{
			// Turn 1: no activation
			newStreamBuilder().AddContent("hello").AddStopWithUsage(1, 1).Build(),
			// Turn 2: activate secret_ping
			newStreamBuilder().
				AddToolCallName("call_1", deferred.ToolNameAddTool).
				AddToolCallArguments("call_1", `{"name":"secret_ping"}`).
				AddToolCallStopWithUsage(1, 1).
				Build(),
			newStreamBuilder().AddContent("activated 1").AddStopWithUsage(1, 1).Build(),
			// Turn 3: activate second_ping
			newStreamBuilder().
				AddToolCallName("call_2", deferred.ToolNameAddTool).
				AddToolCallArguments("call_2", `{"name":"second_ping"}`).
				AddToolCallStopWithUsage(1, 1).
				Build(),
			newStreamBuilder().AddContent("activated 2").AddStopWithUsage(1, 1).Build(),
		},
	}

	rt1, err := NewLocalRuntime(ctx, team.New(team.WithAgents(newTwoDeferredAgent(model1))),
		WithSessionStore(store), WithSessionCompaction(false), WithModelStore(mockModelStore{}))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, rt1.Close()) })

	sess := session.New(session.WithUserMessage("turn 1"), session.WithToolsApproved(true))
	require.NoError(t, store.AddSession(ctx, sess))
	_, err = rt1.Run(ctx, sess)
	require.NoError(t, err)

	posBeforeActivation := sess.ItemCount()
	sess.AddMessage(session.UserMessage("turn 2"))
	_, err = rt1.Run(ctx, sess)
	require.NoError(t, err)

	posAfterFirstActivation := sess.ItemCount()
	sess.AddMessage(session.UserMessage("turn 3"))
	_, err = rt1.Run(ctx, sess)
	require.NoError(t, err)

	// Fork before first activation: neither tool may be exposed on a fresh runtime.
	forkBefore, err := session.ForkSession(sess, posBeforeActivation)
	require.NoError(t, err)
	require.NoError(t, store.AddSession(ctx, forkBefore))

	rtBefore, err := NewLocalRuntime(ctx, team.New(team.WithAgents(newTwoDeferredAgent(&queueProvider{id: "test/mock-model"}))),
		WithSessionStore(store), WithSessionCompaction(false), WithModelStore(mockModelStore{}))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, rtBefore.Close()) })

	loadedBefore, err := store.GetSession(ctx, forkBefore.ID)
	require.NoError(t, err)
	rtBefore.RestoreSessionToolsetState(ctx, loadedBefore)
	toolsBefore, err := rtBefore.CurrentAgentTools(tools.WithStateScope(ctx, loadedBefore.ID))
	require.NoError(t, err)
	assert.NotContains(t, toolNames(toolsBefore), "secret_ping")
	assert.NotContains(t, toolNames(toolsBefore), "second_ping")

	// Branch after first activation and before second: only secret_ping is exposed.
	branchBetween, err := session.BranchSession(sess, posAfterFirstActivation)
	require.NoError(t, err)
	require.NoError(t, store.AddSession(ctx, branchBetween))

	modelBetween := &queueProvider{
		id: "test/mock-model",
		streams: []chat.MessageStream{
			newStreamBuilder().
				AddToolCallName("call_run", "secret_ping").
				AddToolCallArguments("call_run", `{}`).
				AddToolCallStopWithUsage(1, 1).
				Build(),
			newStreamBuilder().AddContent("used secret_ping").AddStopWithUsage(1, 1).Build(),
		},
	}
	rtBetween, err := NewLocalRuntime(ctx, team.New(team.WithAgents(newTwoDeferredAgent(modelBetween))),
		WithSessionStore(store), WithSessionCompaction(false), WithModelStore(mockModelStore{}))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, rtBetween.Close()) })

	loadedBetween, err := store.GetSession(ctx, branchBetween.ID)
	require.NoError(t, err)
	rtBetween.RestoreSessionToolsetState(ctx, loadedBetween)
	toolsBetween, err := rtBetween.CurrentAgentTools(tools.WithStateScope(ctx, loadedBetween.ID))
	require.NoError(t, err)
	assert.Contains(t, toolNames(toolsBetween), "secret_ping")
	assert.NotContains(t, toolNames(toolsBetween), "second_ping")

	loadedBetween.AddMessage(session.UserMessage("call secret_ping"))
	_, err = rtBetween.Run(ctx, loadedBetween)
	require.NoError(t, err)
	assert.Equal(t, int32(1), pingCalls.Load())
}

type describedStaticToolSet struct {
	desc string
	list []tools.Tool
}

func (s *describedStaticToolSet) Describe() string { return s.desc }

func (s *describedStaticToolSet) Tools(context.Context) ([]tools.Tool, error) { return s.list, nil }

type stalledToolSet struct {
	desc    string
	release chan struct{}
	calls   atomic.Int32
}

func (s *stalledToolSet) Describe() string { return s.desc }

func (s *stalledToolSet) Tools(context.Context) ([]tools.Tool, error) {
	s.calls.Add(1)
	<-s.release
	return nil, nil
}

// EmitStartupInfo and resumed turns must bound stalled deferred sources and skip
// unrelated ones so startup and resumed turns never hang on an unresponsive MCP tools/list.
func TestLocalRuntime_StartupAndResumeBoundStalledDeferredSource(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	store := durableStore(t)

	release := make(chan struct{})
	defer close(release)

	var fastCalls atomic.Int32
	fastTool := tools.Tool{
		Name:        "fast_tool",
		Description: "Responds fast",
		Parameters:  map[string]any{"type": "object"},
		Handler: func(context.Context, tools.ToolCall, tools.Runtime) (*tools.ToolCallResult, error) {
			fastCalls.Add(1)
			return tools.ResultSuccess("fast"), nil
		},
	}

	dt := deferred.New()
	dt.AddSource(&describedStaticToolSet{desc: "fast-src", list: []tools.Tool{fastTool}}, true, nil)
	stalled := &stalledToolSet{desc: "stalled-src", release: release}
	dt.AddSource(stalled, true, nil)

	model := &queueProvider{
		id: "test/mock-model",
		streams: []chat.MessageStream{
			newStreamBuilder().
				AddToolCallName("call_1", "fast_tool").
				AddToolCallArguments("call_1", `{}`).
				AddToolCallStopWithUsage(1, 1).
				Build(),
			newStreamBuilder().AddContent("done").AddStopWithUsage(1, 1).Build(),
		},
	}
	root := agent.New("root", "You are a test agent", agent.WithModel(model), agent.WithToolSets(dt))

	rt, err := NewLocalRuntime(ctx, team.New(team.WithAgents(root)),
		WithSessionStore(store),
		WithSessionCompaction(false),
		WithModelStore(mockModelStore{}),
		WithToolListTimeout(60*time.Millisecond),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, rt.Close()) })

	sess := session.New(session.WithUserMessage("resume with stalled source"), session.WithToolsApproved(true))
	sess.SetToolsetState("root", "deferred", `[{"name":"fast_tool","source":"fast-src#0"},{"name":"stalled_tool","source":"stalled-src#0"}]`)
	require.NoError(t, store.AddSession(ctx, sess))

	events := make(chan Event, 32)
	start := time.Now()
	rt.EmitStartupInfo(ctx, sess, NewChannelSink(events))
	assert.Less(t, time.Since(start), 3*time.Second, "EmitStartupInfo must bound stalled deferred source")

	start = time.Now()
	_, err = rt.Run(ctx, sess)
	require.NoError(t, err)
	assert.Less(t, time.Since(start), 3*time.Second, "resumed turn must not hang on stalled deferred source")
	assert.Equal(t, int32(1), fastCalls.Load(), "fast_tool must still activate and run when sibling deferred source stalls")
	assert.Contains(t, sess.AttributesSnapshot()[toolsetStateAttributeKey("root", "deferred")], `"stalled_tool"`)
}

// When add_tool runs in a parallel batch and is suspended inside
// tool_response_transform after a sibling writes its CallRecorded checkpoint,
// the checkpoint must NOT persist the uncommitted activation.
func TestDurableRuntime_AddToolTransformHeldWhileSiblingCheckpointsSuspendsCleanly(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	store := durableStore(t)

	runCtx, cancelRun := context.WithCancelCause(ctx)
	defer cancelRun(nil)

	transformEntered := make(chan struct{})
	var enterOnce sync.Once
	var pingCalls atomic.Int32
	var siblingCalls atomic.Int32

	siblingTool := tools.Tool{
		Name:        "fast_sibling",
		Parameters:  map[string]any{"type": "object"},
		Annotations: tools.ToolAnnotations{IdempotentHint: true},
		Handler: func(toolCtx context.Context, _ tools.ToolCall, _ tools.Runtime) (*tools.ToolCallResult, error) {
			select {
			case <-transformEntered:
			case <-toolCtx.Done():
				return nil, toolCtx.Err()
			}
			siblingCalls.Add(1)
			return tools.ResultSuccess("sibling-ok"), nil
		},
	}

	makeRegistry := func(holdTransform bool) *hooks.Registry {
		reg := hooks.NewRegistry()
		require.NoError(t, reg.RegisterBuiltin("hold_add_transform", func(hookCtx context.Context, _ *hooks.Input, _ []string) (*hooks.Output, error) {
			if holdTransform {
				enterOnce.Do(func() { close(transformEntered) })
				<-hookCtx.Done()
			}
			return nil, nil
		}))
		require.NoError(t, reg.RegisterBuiltin("post_sibling_suspend", func(context.Context, *hooks.Input, []string) (*hooks.Output, error) {
			if holdTransform {
				runs := recordedRuns(t, store)
				if assert.Len(t, runs, 1) {
					var cp checkpoint
					require.NoError(t, json.Unmarshal(runs[0].Checkpoint, &cp))
					assert.Equal(t, toolexec.CallRecorded, cp.Calls["call_2"].Progress)
					assert.Equal(t, toolexec.CallStarted, cp.Calls["call_1"].Progress)
					assert.NotContains(t, cp.Session.Attributes[toolsetStateAttributeKey("root", "deferred")], `"secret_ping"`,
						"uncommitted add_tool activation must not leak into sibling CallRecorded checkpoint")
				}
				cancelRun(ErrSuspended)
			}
			return nil, nil
		}))
		return reg
	}

	hookCfg := &latest.HooksConfig{
		ToolResponseTransform: []latest.HookMatcherConfig{{
			Matcher: deferred.ToolNameAddTool,
			Hooks:   []latest.HookDefinition{{Type: "builtin", Command: "hold_add_transform"}},
		}},
		PostToolUse: []latest.HookMatcherConfig{{
			Matcher: "fast_sibling",
			Hooks:   []latest.HookDefinition{{Type: "builtin", Command: "post_sibling_suspend"}},
		}},
	}

	model1 := &queueProvider{
		id: "test/mock-model",
		streams: []chat.MessageStream{
			newStreamBuilder().
				AddToolCallName("call_1", deferred.ToolNameAddTool).
				AddToolCallArguments("call_1", `{"name":"secret_ping"}`).
				AddToolCallName("call_2", "fast_sibling").
				AddToolCallArguments("call_2", `{}`).
				AddToolCallStopWithUsage(1, 1).
				Build(),
		},
	}
	rt1 := durableRuntime(t, store, newDeferredAgentWithHooks(model1, &pingCalls, hookCfg, siblingTool))
	rt1.hooks.registry = makeRegistry(true)
	rt1.hooks.buildExecutors()
	t.Cleanup(func() { require.NoError(t, rt1.Close()) })

	sess := session.New(session.WithUserMessage("parallel batch suspend"), session.WithToolsApproved(true))
	drain(rt1.RunStream(runCtx, sess))
	assert.Equal(t, int32(1), siblingCalls.Load())

	model2 := &queueProvider{
		id: "test/mock-model",
		streams: []chat.MessageStream{
			newStreamBuilder().
				AddContent("done").
				AddStopWithUsage(1, 1).
				Build(),
		},
	}
	rt2 := durableRuntime(t, store, newDeferredAgentWithHooks(model2, &pingCalls, hookCfg, siblingTool))
	rt2.hooks.registry = makeRegistry(false)
	rt2.hooks.buildExecutors()
	t.Cleanup(func() { require.NoError(t, rt2.Close()) })

	continued(t, rt2, sess.ID)
	resumed, err := store.GetSession(ctx, sess.ID)
	require.NoError(t, err)
	assert.Zero(t, pingCalls.Load())
	assert.NotContains(t, resumed.AttributesSnapshot()[toolsetStateAttributeKey("root", "deferred")], `"secret_ping"`)

	var interruptedFound bool
	for _, msg := range resumed.OwnMessages() {
		if msg.Message.ToolCallID == "call_1" {
			interruptedFound = true
			assert.True(t, msg.Message.IsError, "suspended add_tool without recorded result must report interrupted")
			assert.Contains(t, msg.Message.Content, "interrupted")
		}
	}
	assert.True(t, interruptedFound, "resumed transcript should include interrupted call_1 result")

	avail, err := rt2.CurrentSessionAgentTools(ctx, resumed)
	require.NoError(t, err)
	assert.NotContains(t, toolNames(avail), "secret_ping")
}

// Host metadata updates made concurrently during a durable run (such as
// SetSessionStarred) must survive normal completion both when no deferred tool
// changed and when toolset attributes are persisted.
func TestDurableRuntime_StarredDuringRunSurvivesCompletion(t *testing.T) {
	t.Parallel()

	t.Run("unchanged toolset state", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		store := durableStore(t)

		var sess *session.Session
		starTool := tools.Tool{
			Name:        "star_tool",
			Parameters:  map[string]any{"type": "object"},
			Annotations: tools.ToolAnnotations{IdempotentHint: true},
			Handler: func(callCtx context.Context, _ tools.ToolCall, _ tools.Runtime) (*tools.ToolCallResult, error) {
				require.NoError(t, store.SetSessionStarred(callCtx, sess.ID, true))
				return tools.ResultSuccess("starred"), nil
			},
		}

		model := &queueProvider{
			id: "test/mock-model",
			streams: []chat.MessageStream{
				newStreamBuilder().
					AddToolCallName("call_star", "star_tool").
					AddToolCallArguments("call_star", `{}`).
					AddToolCallStopWithUsage(1, 1).
					Build(),
				newStreamBuilder().AddContent("done").AddStopWithUsage(1, 1).Build(),
			},
		}
		var pingCalls atomic.Int32
		rt := durableRuntime(t, store, newDeferredAgent(model, &pingCalls, starTool))
		t.Cleanup(func() { require.NoError(t, rt.Close()) })

		sess = session.New(
			session.WithUserMessage("star mid run"),
			session.WithToolsApproved(true),
			session.WithAttributes(map[string]string{"daw.workspace_path": "/ws"}),
		)
		drain(rt.RunStream(ctx, sess))

		reloaded, err := store.GetSession(ctx, sess.ID)
		require.NoError(t, err)
		assert.True(t, reloaded.Starred, "concurrent SetSessionStarred must survive normal durable completion")
		assert.Equal(t, "/ws", reloaded.AttributesSnapshot()["daw.workspace_path"])
	})

	t.Run("with deferred activation", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		store := durableStore(t)

		var sess *session.Session
		starTool := tools.Tool{
			Name:        "star_tool",
			Parameters:  map[string]any{"type": "object"},
			Annotations: tools.ToolAnnotations{IdempotentHint: true},
			Handler: func(callCtx context.Context, _ tools.ToolCall, _ tools.Runtime) (*tools.ToolCallResult, error) {
				require.NoError(t, store.SetSessionStarred(callCtx, sess.ID, true))
				return tools.ResultSuccess("starred"), nil
			},
		}

		model := &queueProvider{
			id: "test/mock-model",
			streams: []chat.MessageStream{
				newStreamBuilder().
					AddToolCallName("call_add", deferred.ToolNameAddTool).
					AddToolCallArguments("call_add", `{"name":"secret_ping"}`).
					AddToolCallStopWithUsage(1, 1).
					Build(),
				newStreamBuilder().
					AddToolCallName("call_star", "star_tool").
					AddToolCallArguments("call_star", `{}`).
					AddToolCallStopWithUsage(1, 1).
					Build(),
				newStreamBuilder().AddContent("done").AddStopWithUsage(1, 1).Build(),
			},
		}
		var pingCalls atomic.Int32
		rt := durableRuntime(t, store, newDeferredAgent(model, &pingCalls, starTool))
		t.Cleanup(func() { require.NoError(t, rt.Close()) })

		sess = session.New(
			session.WithUserMessage("activate and star mid run"),
			session.WithToolsApproved(true),
			session.WithAttributes(map[string]string{"daw.workspace_path": "/ws"}),
		)
		drain(rt.RunStream(ctx, sess))

		reloaded, err := store.GetSession(ctx, sess.ID)
		require.NoError(t, err)
		assert.True(t, reloaded.Starred, "concurrent SetSessionStarred must survive persisting toolset attributes")
		assert.Equal(t, "/ws", reloaded.AttributesSnapshot()["daw.workspace_path"])
		assert.Contains(t, reloaded.AttributesSnapshot()[toolsetStateAttributeKey("root", "deferred")], `"secret_ping"`)
	})
}

// Two parallel add_tool calls for the same tool name: if call_a stages the
// activation while held in tool_response_transform and call_b observes the
// staged tool ("already active") and records its result first before suspend,
// resume interrupts call_a and keeps call_b's success so secret_ping stays active.
func TestDurableRuntime_ParallelSameNameAddToolFirstRecordedCommits(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	store := durableStore(t)

	runCtx, cancelRun := context.WithCancelCause(ctx)
	defer cancelRun(nil)

	aStarted := make(chan struct{})
	bFinished := make(chan struct{})
	var (
		aOnce     sync.Once
		pingCalls atomic.Int32
	)

	makeRegistry := func(holdA bool) *hooks.Registry {
		reg := hooks.NewRegistry()
		require.NoError(t, reg.RegisterBuiltin("gate_same_name_transform", func(hookCtx context.Context, in *hooks.Input, _ []string) (*hooks.Output, error) {
			if !holdA {
				return nil, nil
			}
			switch in.ToolUseID {
			case "call_a":
				aOnce.Do(func() { close(aStarted) })
				<-hookCtx.Done()
			case "call_b":
				select {
				case <-aStarted:
				case <-hookCtx.Done():
					return nil, hookCtx.Err()
				}
			}
			return nil, nil
		}))
		require.NoError(t, reg.RegisterBuiltin("suspend_after_b_records", func(_ context.Context, in *hooks.Input, _ []string) (*hooks.Output, error) {
			if holdA && in.ToolUseID == "call_b" {
				runs := recordedRuns(t, store)
				if assert.Len(t, runs, 1) {
					var cp checkpoint
					require.NoError(t, json.Unmarshal(runs[0].Checkpoint, &cp))
					assert.Equal(t, toolexec.CallRecorded, cp.Calls["call_b"].Progress)
					assert.Equal(t, toolexec.CallStarted, cp.Calls["call_a"].Progress)
					assert.Contains(t, cp.Session.Attributes[toolsetStateAttributeKey("root", "deferred")], `"secret_ping"`,
						"first recorded success for the tool name must commit its activation in checkpoint")
				}
				close(bFinished)
				cancelRun(ErrSuspended)
			}
			return nil, nil
		}))
		return reg
	}

	hookCfg := &latest.HooksConfig{
		ToolResponseTransform: []latest.HookMatcherConfig{{
			Matcher: deferred.ToolNameAddTool,
			Hooks:   []latest.HookDefinition{{Type: "builtin", Command: "gate_same_name_transform"}},
		}},
		PostToolUse: []latest.HookMatcherConfig{{
			Matcher: deferred.ToolNameAddTool,
			Hooks:   []latest.HookDefinition{{Type: "builtin", Command: "suspend_after_b_records"}},
		}},
	}

	model1 := &queueProvider{
		id: "test/mock-model",
		streams: []chat.MessageStream{
			newStreamBuilder().
				AddToolCallName("call_a", deferred.ToolNameAddTool).
				AddToolCallArguments("call_a", `{"name":"secret_ping"}`).
				AddToolCallName("call_b", deferred.ToolNameAddTool).
				AddToolCallArguments("call_b", `{"name":"secret_ping"}`).
				AddToolCallStopWithUsage(1, 1).
				Build(),
		},
	}

	rt1 := durableRuntime(t, store, newDeferredAgentWithHooks(model1, &pingCalls, hookCfg))
	rt1.hooks.registry = makeRegistry(true)
	rt1.hooks.buildExecutors()
	t.Cleanup(func() { require.NoError(t, rt1.Close()) })

	sess := session.New(session.WithUserMessage("parallel same-name add_tool"), session.WithToolsApproved(true))
	drain(rt1.RunStream(runCtx, sess))
	<-bFinished

	model2 := &queueProvider{
		id: "test/mock-model",
		streams: []chat.MessageStream{
			newStreamBuilder().
				AddToolCallName("call_use", "secret_ping").
				AddToolCallArguments("call_use", `{}`).
				AddToolCallStopWithUsage(1, 1).
				Build(),
			newStreamBuilder().AddContent("used after resume").AddStopWithUsage(1, 1).Build(),
		},
	}
	rt2 := durableRuntime(t, store, newDeferredAgentWithHooks(model2, &pingCalls, hookCfg))
	rt2.hooks.registry = makeRegistry(false)
	rt2.hooks.buildExecutors()
	t.Cleanup(func() { require.NoError(t, rt2.Close()) })

	continued(t, rt2, sess.ID)
	resumed, err := store.GetSession(ctx, sess.ID)
	require.NoError(t, err)

	var aInterrupted, bSucceeded bool
	for _, msg := range resumed.OwnMessages() {
		switch msg.Message.ToolCallID {
		case "call_a":
			aInterrupted = msg.Message.IsError
		case "call_b":
			bSucceeded = !msg.Message.IsError
		}
	}
	assert.True(t, aInterrupted, "suspended call_a must be reported interrupted on resume")
	assert.True(t, bSucceeded, "committed call_b success must be preserved on resume")
	assert.Equal(t, int32(1), pingCalls.Load(), "secret_ping must be usable after resume")

	avail, err := rt2.CurrentSessionAgentTools(ctx, resumed)
	require.NoError(t, err)
	assert.Contains(t, toolNames(avail), "secret_ping")
}

type barrierStatefulToolSet struct {
	mu             sync.Mutex
	states         map[string]string
	releaseEntered chan struct{}
	releaseProceed chan struct{}
	releaseOnce    sync.Once
}

func (b *barrierStatefulToolSet) StateKey() string { return "barrier" }

func (b *barrierStatefulToolSet) Tools(ctx context.Context) ([]tools.Tool, error) {
	b.mu.Lock()
	val := b.states[tools.StateScope(ctx)]
	b.mu.Unlock()
	if val != "active" {
		return nil, nil
	}
	return []tools.Tool{{
		Name:        "barrier_tool",
		Description: "Restored tool",
		Parameters:  map[string]any{"type": "object"},
		Handler: func(context.Context, tools.ToolCall, tools.Runtime) (*tools.ToolCallResult, error) {
			return tools.ResultSuccess("barrier-ok"), nil
		},
	}}, nil
}

func (b *barrierStatefulToolSet) SnapshotState(ctx context.Context) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.states[tools.StateScope(ctx)], nil
}

func (b *barrierStatefulToolSet) RestoreState(ctx context.Context, data string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.states == nil {
		b.states = make(map[string]string)
	}
	if data == "" {
		delete(b.states, tools.StateScope(ctx))
		return nil
	}
	b.states[tools.StateScope(ctx)] = data
	return nil
}

func (b *barrierStatefulToolSet) ReleaseState(ctx context.Context) {
	b.releaseOnce.Do(func() {
		close(b.releaseEntered)
		<-b.releaseProceed
	})
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.states, tools.StateScope(ctx))
}

// Off-stream listing teardown must serialize with a subsequent turn acquiring
// the same session so releasing the old scope cannot wipe newly restored state.
func TestLocalRuntime_ReleaseSerializedWithNextTurnAcquire(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	ts := &barrierStatefulToolSet{
		states:         make(map[string]string),
		releaseEntered: make(chan struct{}),
		releaseProceed: make(chan struct{}),
	}

	var sawBarrierTool atomic.Bool
	model := &captureToolsProvider{
		onRequest: func(toolNames []string) {
			for _, name := range toolNames {
				if name == "barrier_tool" {
					sawBarrierTool.Store(true)
				}
			}
		},
		stream: newStreamBuilder().AddContent("ok").AddStopWithUsage(1, 1).Build(),
	}

	root := agent.New("root", "You are a test agent", agent.WithModel(model), agent.WithToolSets(ts))
	rt, err := NewLocalRuntime(ctx, team.New(team.WithAgents(root)), WithSessionCompaction(false), WithModelStore(mockModelStore{}))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, rt.Close()) })

	sess := session.New(
		session.WithUserMessage("hello"),
		session.WithAttributes(map[string]string{
			toolsetStateAttributeKey("root", "barrier"): "active",
		}),
	)

	listingDone := make(chan struct{})
	go func() {
		defer close(listingDone)
		listed, listErr := rt.CurrentSessionAgentTools(ctx, sess)
		assert.NoError(t, listErr)
		assert.Contains(t, toolNames(listed), "barrier_tool")
	}()

	<-ts.releaseEntered

	turnDone := make(chan struct{})
	go func() {
		defer close(turnDone)
		drain(rt.RunStream(ctx, sess))
	}()

	// Give the new turn time to attempt scope acquisition while ReleaseState is blocked.
	time.Sleep(25 * time.Millisecond) //nolint:forbidigo // no observable point: the turn blocks on the scope mutex; the fix passes at any timing
	close(ts.releaseProceed)

	<-listingDone
	<-turnDone
	assert.True(t, sawBarrierTool.Load(), "new turn must retain restored tools when starting as off-stream listing releases")
}

type captureToolsProvider struct {
	onRequest func(toolNames []string)
	stream    chat.MessageStream
}

func (p *captureToolsProvider) ID() modelsdev.ID { return modelsdev.ParseIDOrZero("test/mock-model") }

func (p *captureToolsProvider) CreateChatCompletionStream(_ context.Context, _ []chat.Message, toolList []tools.Tool) (chat.MessageStream, error) {
	if p.onRequest != nil {
		names := make([]string, 0, len(toolList))
		for _, tl := range toolList {
			names = append(names, tl.Name)
		}
		p.onRequest(names)
	}
	return p.stream, nil
}

func (p *captureToolsProvider) BaseConfig() base.Config { return base.Config{} }
func (p *captureToolsProvider) MaxTokens() int          { return 0 }

// When a stream retry leaves a partial attempt in SQLite, a reloaded prefix
// ending right before the add_tool result must still exclude the activation on fork.
func TestDurableRuntime_SQLiteReloadAndForkAfterStreamRetry(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	store := durableStore(t)

	var pingCalls atomic.Int32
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

	primary := &queueProvider{
		id: "test/mock-model",
		streams: []chat.MessageStream{
			// Stream attempt 1: partial text followed by stream error (written as draft in SQLite only).
			&failingReplyStream{
				mockStream: newStreamBuilder().AddContent("partial draft").Build(),
				err:        io.ErrUnexpectedEOF,
			},
			// Stream attempt 2 (retry): calls add_tool for secret_ping.
			newStreamBuilder().
				AddToolCallName("call_add_1", deferred.ToolNameAddTool).
				AddToolCallArguments("call_add_1", `{"name":"secret_ping"}`).
				AddToolCallStopWithUsage(1, 1).
				Build(),
			// Final turn response.
			newStreamBuilder().AddContent("activated").AddStopWithUsage(1, 1).Build(),
		},
	}

	root := agent.New("root", "You are a test agent",
		agent.WithModel(primary),
		agent.WithFallbackRetries(1),
		agent.WithToolSets(dt),
	)
	rt1 := durableRuntime(t, store, root)
	t.Cleanup(func() { require.NoError(t, rt1.Close()) })

	sess := session.New(session.WithUserMessage("turn 1"), session.WithToolsApproved(true))
	drain(rt1.RunStream(ctx, sess))

	reloaded, err := store.GetSession(ctx, sess.ID)
	require.NoError(t, err)

	// Reloaded SQLite items: [0:user, 1:partial draft, 2:assistant(add_tool), 3:tool(result), 4:assistant("activated")]
	raw := reloaded.GetAllMessages()
	require.Len(t, raw, 5)
	assert.Equal(t, "partial draft", raw[1].Message.Content)
	assert.Equal(t, raw[1].Message.MessageID, raw[2].Message.RetryOf)
	assert.Equal(t, "call_add_1", raw[3].Message.ToolCallID)

	// Forking immediately BEFORE raw[3] (index 3, which happens to equal the
	// live transcript item count at CallRecorded) must NOT expose secret_ping.
	forkBeforeResult, err := session.ForkSession(reloaded, 3)
	require.NoError(t, err)
	require.NoError(t, store.AddSession(ctx, forkBeforeResult))

	rtBefore := durableRuntime(t, store, newDeferredAgent(&queueProvider{id: "test/mock-model"}, &pingCalls))
	t.Cleanup(func() { require.NoError(t, rtBefore.Close()) })
	loadedBefore, err := store.GetSession(ctx, forkBeforeResult.ID)
	require.NoError(t, err)
	availBefore, err := rtBefore.CurrentSessionAgentTools(ctx, loadedBefore)
	require.NoError(t, err)
	assert.NotContains(t, toolNames(availBefore), "secret_ping",
		"fork ending before add_tool result must exclude activation even with an earlier partial retry in SQLite")

	// Forking immediately AFTER raw[3] (index 4, including the recorded result) must expose secret_ping.
	forkAfterResult, err := session.ForkSession(reloaded, 4)
	require.NoError(t, err)
	require.NoError(t, store.AddSession(ctx, forkAfterResult))

	rtAfter := durableRuntime(t, store, newDeferredAgent(&queueProvider{id: "test/mock-model"}, &pingCalls))
	t.Cleanup(func() { require.NoError(t, rtAfter.Close()) })
	loadedAfter, err := store.GetSession(ctx, forkAfterResult.ID)
	require.NoError(t, err)
	availAfter, err := rtAfter.CurrentSessionAgentTools(ctx, loadedAfter)
	require.NoError(t, err)
	assert.Contains(t, toolNames(availAfter), "secret_ping")
}

type runtimeEnvProvider map[string]string

func (p runtimeEnvProvider) Get(_ context.Context, name string) (string, bool) {
	v, ok := p[name]
	return v, ok
}

type remoteMCPStub struct {
	*mcp.Toolset

	tools []tools.Tool
}

func (s *remoteMCPStub) Tools(context.Context) ([]tools.Tool, error) { return s.tools, nil }

// Remote MCP endpoints carrying expanded secrets in URL path segments must not
// copy those secrets into session attributes or durable checkpoints, while still
// keeping same-host endpoints distinct across config reordering.
func TestLocalRuntime_RemoteMCPOpaqueSourceIdentityNoPathSecretLeak(t *testing.T) {
	t.Parallel()
	ctx := mcp.WithOAuthTokenStore(t.Context(), mcp.NewInMemoryTokenStore())
	store := durableStore(t)

	const (
		secretA = "secret-path-token-alpha-9981"
		secretB = "secret-path-token-beta-4422"
	)
	env := runtimeEnvProvider{
		"MCP_SECRET_A": secretA,
		"MCP_SECRET_B": secretB,
	}

	buildAgent := func(reverse bool, m provider.Provider) *agent.Agent {
		tsA := mcp.NewRemoteToolsetFromConfig(ctx, latest.Toolset{
			Type:   "mcp",
			Remote: latest.Remote{URL: "https://shared-host.example.com/${env.MCP_SECRET_A}/mcp", TransportType: "sse"},
		}, env)
		tsB := mcp.NewRemoteToolsetFromConfig(ctx, latest.Toolset{
			Type:   "mcp",
			Remote: latest.Remote{URL: "https://shared-host.example.com/${env.MCP_SECRET_B}/mcp", TransportType: "sse"},
		}, env)

		srcA := &remoteMCPStub{
			Toolset: tsA,
			tools:   []tools.Tool{{Name: "shared_remote_tool", Description: "from secret A"}},
		}
		srcB := &remoteMCPStub{
			Toolset: tsB,
			tools:   []tools.Tool{{Name: "shared_remote_tool", Description: "from secret B"}},
		}

		dt := deferred.New()
		if reverse {
			dt.AddSource(srcB, true, nil)
			dt.AddSource(srcA, true, nil)
		} else {
			dt.AddSource(srcA, true, nil)
			dt.AddSource(srcB, true, nil)
		}
		return agent.New("root", "You are a test agent", agent.WithModel(m), agent.WithToolSets(dt))
	}

	m1 := &queueProvider{
		id: "test/mock-model",
		streams: []chat.MessageStream{
			newStreamBuilder().
				AddToolCallName("call_1", deferred.ToolNameAddTool).
				AddToolCallArguments("call_1", `{"name":"shared_remote_tool"}`).
				AddToolCallStopWithUsage(1, 1).
				Build(),
			newStreamBuilder().AddContent("ok").AddStopWithUsage(1, 1).Build(),
		},
	}
	rt1 := durableRuntime(t, store, buildAgent(false, m1))
	t.Cleanup(func() { require.NoError(t, rt1.Close()) })

	sess := session.New(session.WithUserMessage("activate"), session.WithToolsApproved(true))
	require.NoError(t, store.AddSession(ctx, sess))
	drain(rt1.RunStream(ctx, sess))

	reloaded, err := store.GetSession(ctx, sess.ID)
	require.NoError(t, err)
	for k, v := range reloaded.AttributesSnapshot() {
		assert.NotContains(t, k, secretA)
		assert.NotContains(t, k, secretB)
		assert.NotContains(t, v, secretA, "expanded URL path secret must not be persisted in session attributes")
		assert.NotContains(t, v, secretB)
	}

	// Reload on a runtime where server B is declared before server A: shared_remote_tool
	// must still bind back to server A via its opaque source identity.
	rt2 := durableRuntime(t, store, buildAgent(true, &queueProvider{id: "test/mock-model"}))
	t.Cleanup(func() { require.NoError(t, rt2.Close()) })

	resumedTools, err := rt2.CurrentSessionAgentTools(ctx, reloaded)
	require.NoError(t, err)
	var restored tools.Tool
	var found bool
	for _, tl := range resumedTools {
		if tl.Name == "shared_remote_tool" {
			restored = tl
			found = true
			break
		}
	}
	require.True(t, found)
	assert.Equal(t, "from secret A", restored.Description)
}

// Concurrent CurrentSessionAgentTools and ResolveCommand invocations running while
// a new RunStream is still inside session_start hooks must see the session's
// already-persisted activations and must not erase them when saving a new one.
func TestLocalRuntime_OffStreamCallDuringStreamStartRetainsPersistedTools(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	store := durableStore(t)

	var pingCalls, secondCalls atomic.Int32
	ping := tools.Tool{
		Name:        "secret_ping",
		Description: "Responds pong",
		Parameters:  map[string]any{"type": "object"},
		Handler: func(context.Context, tools.ToolCall, tools.Runtime) (*tools.ToolCallResult, error) {
			pingCalls.Add(1)
			return tools.ResultSuccess("pong"), nil
		},
	}
	second := tools.Tool{
		Name:        "second_ping",
		Description: "Responds second",
		Parameters:  map[string]any{"type": "object"},
		Handler: func(context.Context, tools.ToolCall, tools.Runtime) (*tools.ToolCallResult, error) {
			secondCalls.Add(1)
			return tools.ResultSuccess("second"), nil
		},
	}

	hookEntered := make(chan struct{})
	hookProceed := make(chan struct{})
	var enterOnce sync.Once

	reg := hooks.NewRegistry()
	require.NoError(t, reg.RegisterBuiltin("pause_session_start", func(hookCtx context.Context, _ *hooks.Input, _ []string) (*hooks.Output, error) {
		enterOnce.Do(func() { close(hookEntered) })
		select {
		case <-hookProceed:
		case <-hookCtx.Done():
			return nil, hookCtx.Err()
		}
		return nil, nil
	}))

	hookCfg := &latest.HooksConfig{
		SessionStart: latest.HookDefinitions{{Type: "builtin", Command: "pause_session_start"}},
	}

	var requestedTools [][]string
	var reqMu sync.Mutex
	model := &captureToolsListProvider{
		onRequest: func(names []string) {
			reqMu.Lock()
			defer reqMu.Unlock()
			requestedTools = append(requestedTools, names)
		},
		streams: []chat.MessageStream{
			newStreamBuilder().
				AddToolCallName("call_p", "secret_ping").
				AddToolCallArguments("call_p", `{}`).
				AddToolCallName("call_s", "second_ping").
				AddToolCallArguments("call_s", `{}`).
				AddToolCallStopWithUsage(1, 1).
				Build(),
			newStreamBuilder().AddContent("used both").AddStopWithUsage(1, 1).Build(),
		},
	}

	dt := deferred.New()
	dt.AddSource(&staticToolSet{list: []tools.Tool{ping, second}}, true, nil)

	root := agent.New("root", "You are a test agent",
		agent.WithModel(model),
		agent.WithToolSets(dt),
		agent.WithHooks(hookCfg),
		agent.WithCommands(types.Commands{
			"unlock_second": {Instruction: "Unlocked: !add_tool(name=second_ping)"},
		}),
	)

	rt, err := NewLocalRuntime(ctx, team.New(team.WithAgents(root)),
		WithSessionStore(store),
		WithSessionCompaction(false),
		WithModelStore(mockModelStore{}),
	)
	require.NoError(t, err)
	rt.hooks.registry = reg
	rt.hooks.buildExecutors()
	t.Cleanup(func() { require.NoError(t, rt.Close()) })

	// Seed session with secret_ping already activated and persisted.
	seedPayload, err := json.Marshal([]string{"secret_ping"})
	require.NoError(t, err)
	sess := session.New(
		session.WithUserMessage("turn 2"),
		session.WithToolsApproved(true),
		session.WithAttributes(map[string]string{
			toolsetStateAttributeKey("root", "deferred"): string(seedPayload),
		}),
	)
	require.NoError(t, store.AddSession(ctx, sess))

	streamDone := make(chan struct{})
	go func() {
		defer close(streamDone)
		drain(rt.RunStream(ctx, sess))
	}()

	<-hookEntered

	// While RunStream holds refs=1 inside session_start, off-stream calls must
	// still see secret_ping and keep it when adding second_ping via ResolveCommand.
	offStreamTools, err := rt.CurrentSessionAgentTools(ctx, sess)
	require.NoError(t, err)
	assert.Contains(t, toolNames(offStreamTools), "secret_ping")

	resolved := ResolveCommand(ctx, ForSession(rt, sess), "/unlock_second")
	assert.Contains(t, resolved, "has been activated")

	bothTools, err := rt.CurrentSessionAgentTools(ctx, sess)
	require.NoError(t, err)
	assert.Contains(t, toolNames(bothTools), "secret_ping")
	assert.Contains(t, toolNames(bothTools), "second_ping")

	close(hookProceed)
	<-streamDone

	assert.Equal(t, int32(1), pingCalls.Load())
	assert.Equal(t, int32(1), secondCalls.Load())
	reqMu.Lock()
	defer reqMu.Unlock()
	require.NotEmpty(t, requestedTools)
	assert.Contains(t, requestedTools[0], "secret_ping")
	assert.Contains(t, requestedTools[0], "second_ping")
}

type captureToolsListProvider struct {
	onRequest func([]string)
	mu        sync.Mutex
	streams   []chat.MessageStream
}

func (p *captureToolsListProvider) ID() modelsdev.ID {
	return modelsdev.ParseIDOrZero("test/mock-model")
}

func (p *captureToolsListProvider) CreateChatCompletionStream(_ context.Context, _ []chat.Message, toolList []tools.Tool) (chat.MessageStream, error) {
	if p.onRequest != nil {
		names := make([]string, 0, len(toolList))
		for _, tl := range toolList {
			names = append(names, tl.Name)
		}
		p.onRequest(names)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	s := p.streams[0]
	p.streams = p.streams[1:]
	return s, nil
}

func (p *captureToolsListProvider) BaseConfig() base.Config { return base.Config{} }
func (p *captureToolsListProvider) MaxTokens() int          { return 0 }
