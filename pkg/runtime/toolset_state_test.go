package runtime

import (
	"context"
	"encoding/json"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/hooks"
	"github.com/docker/docker-agent/pkg/model/provider"
	"github.com/docker/docker-agent/pkg/model/provider/base"
	"github.com/docker/docker-agent/pkg/modelsdev"
	"github.com/docker/docker-agent/pkg/runtime/toolexec"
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
	rt1.hooksRegistry = makeRegistry(true)
	rt1.buildHooksExecutors()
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
	rt2.hooksRegistry = makeRegistry(false)
	rt2.buildHooksExecutors()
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
	assert.Less(t, time.Since(start), 500*time.Millisecond, "EmitStartupInfo must bound stalled deferred source")

	start = time.Now()
	_, err = rt.Run(ctx, sess)
	require.NoError(t, err)
	assert.Less(t, time.Since(start), 500*time.Millisecond, "resumed turn must not hang on stalled deferred source")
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
	rt1.hooksRegistry = makeRegistry(true)
	rt1.buildHooksExecutors()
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
	rt2.hooksRegistry = makeRegistry(false)
	rt2.buildHooksExecutors()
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
