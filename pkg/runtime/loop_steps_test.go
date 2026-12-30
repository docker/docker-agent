package runtime

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/trace/noop"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/hooks"
	"github.com/docker/docker-agent/pkg/modelerrors"
	"github.com/docker/docker-agent/pkg/modelsdev"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/team"
	"github.com/docker/docker-agent/pkg/tools"
)

// drainEvents reads non-blocking from the events channel and returns
// everything currently buffered, so a test can collect what
// enforceMaxIterations / handleStreamError emitted before exiting.
func drainEvents(ch <-chan Event) []Event {
	var out []Event
	for {
		select {
		case ev, ok := <-ch:
			if !ok {
				return out
			}
			out = append(out, ev)
		default:
			return out
		}
	}
}

func TestDrainEvents(t *testing.T) {
	t.Parallel()

	t.Run("empty", func(t *testing.T) {
		t.Parallel()
		assert.Empty(t, drainEvents(make(chan Event)))
	})
	t.Run("nil", func(t *testing.T) {
		t.Parallel()
		assert.Empty(t, drainEvents(nil))
	})
	for _, closed := range []bool{false, true} {
		name := "open"
		if closed {
			name = "closed"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			first, last := Warning("first", "root"), Warning("last", "root")
			ch := make(chan Event, 3)
			ch <- first
			ch <- nil
			ch <- last
			if closed {
				close(ch)
			}
			assert.Equal(t, []Event{first, nil, last}, drainEvents(ch))
			assert.Empty(t, drainEvents(ch))
		})
	}
}

func newTestRuntime(t *testing.T) (*LocalRuntime, *agent.Agent) {
	t.Helper()
	prov := &mockProvider{id: "test/mock-model"}
	root := agent.New("root", "test", agent.WithModel(prov))
	tm := team.New(team.WithAgents(root))
	rt, err := NewLocalRuntime(t.Context(), tm, WithModelStore(mockModelStore{}))
	require.NoError(t, err)
	return rt, root
}

// --- enforceMaxIterations tests ---

func TestEnforceMaxIterations_BelowLimit_Continues(t *testing.T) {
	t.Parallel()

	rt, a := newTestRuntime(t)
	sess := session.New()
	events := make(chan Event, 8)

	newMax, decision := rt.enforceMaxIterations(t.Context(), sess, a, 3, 10, NewChannelSink(events))

	assert.Equal(t, iterationContinue, decision)
	assert.Equal(t, 10, newMax, "limit must be unchanged when below the cap")
	assert.Empty(t, drainEvents(events), "no events should fire below the cap")
}

func TestEnforceMaxIterations_DisabledLimit_Continues(t *testing.T) {
	t.Parallel()

	rt, a := newTestRuntime(t)
	sess := session.New()
	events := make(chan Event, 8)

	// runtimeMaxIterations <= 0 disables the cap entirely.
	newMax, decision := rt.enforceMaxIterations(t.Context(), sess, a, 1_000_000, 0, NewChannelSink(events))

	assert.Equal(t, iterationContinue, decision)
	assert.Equal(t, 0, newMax)
	assert.Empty(t, drainEvents(events))
}

func TestEnforceMaxIterations_NonInteractive_AutoStops(t *testing.T) {
	t.Parallel()

	rt, a := newTestRuntime(t)
	sess := session.New()
	sess.NonInteractive = true
	events := make(chan Event, 8)

	_, decision := rt.enforceMaxIterations(t.Context(), sess, a, 10, 10, NewChannelSink(events))

	assert.Equal(t, iterationStop, decision, "non-interactive must auto-stop when at the cap")

	got := drainEvents(events)
	require.NotEmpty(t, got)

	// First event is MaxIterationsReached; an assistant message-added
	// event must follow with the configured stop text.
	_, ok := got[0].(*MaxIterationsReachedEvent)
	require.True(t, ok, "first event must be MaxIterationsReachedEvent, got %T", got[0])

	var saw bool
	for _, ev := range got {
		if added, ok := ev.(*MessageAddedEvent); ok {
			saw = true
			assert.Contains(t, added.Message.Message.Content, "max_iterations limit (10)")
		}
	}
	assert.True(t, saw, "expected a MessageAddedEvent with the stop text")
}

func TestEnforceMaxIterations_Interactive_ApproveExtends(t *testing.T) {
	t.Parallel()

	rt, a := newTestRuntime(t)
	sess := session.New()
	events := make(chan Event, 8)

	sink := EventSinkFunc(func(ev Event) {
		events <- ev
		if _, ok := ev.(*MaxIterationsReachedEvent); ok {
			rt.Resume(t.Context(), ResumeApprove())
		}
	})

	newMax, decision := rt.enforceMaxIterations(t.Context(), sess, a, 10, 10, sink)

	assert.Equal(t, iterationContinue, decision)
	assert.Equal(t, 20, newMax, "approve must extend by 10 iterations beyond the current iteration")
}

func TestEnforceMaxIterations_Interactive_RejectStops(t *testing.T) {
	t.Parallel()

	rt, a := newTestRuntime(t)
	sess := session.New()
	events := make(chan Event, 8)

	sink := EventSinkFunc(func(ev Event) {
		events <- ev
		if _, ok := ev.(*MaxIterationsReachedEvent); ok {
			rt.Resume(t.Context(), ResumeReject("no thanks"))
		}
	})

	_, decision := rt.enforceMaxIterations(t.Context(), sess, a, 10, 10, sink)

	assert.Equal(t, iterationStop, decision)

	got := drainEvents(events)
	var sawStopMessage bool
	for _, ev := range got {
		if added, ok := ev.(*MessageAddedEvent); ok {
			sawStopMessage = true
			assert.Contains(t, added.Message.Message.Content, "max_iterations limit (10)")
		}
	}
	assert.True(t, sawStopMessage, "rejection should emit the stop assistant message")
}

func TestEnforceMaxIterations_ContextCancelled_Stops(t *testing.T) {
	t.Parallel()

	rt, a := newTestRuntime(t)
	sess := session.New()
	events := make(chan Event, 8)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	_, decision := rt.enforceMaxIterations(ctx, sess, a, 10, 10, NewChannelSink(events))
	assert.Equal(t, iterationStop, decision)
}

// --- handleStreamError tests ---

func TestHandleStreamError_ContextCanceled_Fatal(t *testing.T) {
	t.Parallel()

	rt, a := newTestRuntime(t)
	sess := session.New()
	events := make(chan Event, 8)
	span := noop.NewTracerProvider().Tracer("t").Start
	_, sp := span(t.Context(), "x")

	overflowCount := 0
	outcome := rt.handleStreamError(t.Context(), sess, a, context.Canceled, 1000, &overflowCount, sp, NewChannelSink(events))

	assert.Equal(t, streamErrorFatal, outcome)
	assert.Empty(t, drainEvents(events), "context cancel should not emit any events")
	assert.Equal(t, 0, overflowCount, "context cancel should not bump overflow counter")
}

// errModelStore is a ModelStore that always returns an error from GetModel,
// so compaction bails at its context-limit guard. It lets
// handleStreamError tests exercise the retry branch without
// compactWithReason driving a real compaction agent.
type errModelStore struct{ ModelStore }

func (errModelStore) GetModel(_ context.Context, _ modelsdev.ID) (*modelsdev.Model, error) {
	return nil, errors.New("no model")
}

func TestHandleStreamError_OverflowWithCompactionEnabled_Retries(t *testing.T) {
	t.Parallel()

	prov := &mockProvider{id: "test/mock-model"}
	root := agent.New("root", "test", agent.WithModel(prov))
	tm := team.New(team.WithAgents(root))
	rt, err := NewLocalRuntime(t.Context(), tm, WithModelStore(errModelStore{}))
	require.NoError(t, err)

	sess := session.New()
	events := make(chan Event, 16)
	_, sp := noop.NewTracerProvider().Tracer("t").Start(t.Context(), "x")

	overflow := modelerrors.NewContextOverflowError(errors.New("too long"))
	overflowCount := 0

	outcome := rt.handleStreamError(t.Context(), sess, root, overflow, 1000, &overflowCount, sp, NewChannelSink(events))

	assert.Equal(t, streamErrorRetry, outcome)
	assert.Equal(t, 1, overflowCount, "overflow counter should bump on retry")

	got := drainEvents(events)
	var sawWarn bool
	for _, ev := range got {
		if w, ok := ev.(*WarningEvent); ok && strings.Contains(w.Message, "exceeded the model's context window") {
			sawWarn = true
		}
	}
	assert.True(t, sawWarn, "expected a Warning event when retrying after overflow")
}

func TestHandleStreamError_TooLargeRequestIsNotCompacted(t *testing.T) {
	t.Parallel()

	for msg, wantCode := range map[string]string{
		"413 payload too large":      ErrorCodeRequestTooLarge,
		"image exceeds 5 MB maximum": ErrorCodeMediaTooLarge,
	} {
		t.Run(wantCode, func(t *testing.T) {
			t.Parallel()

			rt, a := newTestRuntime(t)
			events := make(chan Event, 16)
			_, sp := noop.NewTracerProvider().Tracer("t").Start(t.Context(), "x")
			overflowCount := 0

			outcome := rt.handleStreamError(t.Context(), session.New(), a, modelerrors.NewContextOverflowError(errors.New(msg)), 1000, &overflowCount, sp, NewChannelSink(events))

			assert.Equal(t, streamErrorFatal, outcome)
			got := drainEvents(events)
			require.Len(t, got, 1, "only the error, without a compaction")
			require.IsType(t, &ErrorEvent{}, got[0])
			assert.Equal(t, wantCode, got[0].(*ErrorEvent).Code)
		})
	}
}

func TestHandleStreamError_OverflowExhausted_Fatal(t *testing.T) {
	t.Parallel()

	rt, a := newTestRuntime(t)
	sess := session.New()
	events := make(chan Event, 16)
	_, sp := noop.NewTracerProvider().Tracer("t").Start(t.Context(), "x")

	overflow := modelerrors.NewContextOverflowError(errors.New("too long"))
	// Counter is already at the cap, so we must NOT retry again.
	overflowCount := rt.maxOverflowCompactions

	outcome := rt.handleStreamError(t.Context(), sess, a, overflow, 1000, &overflowCount, sp, NewChannelSink(events))

	assert.Equal(t, streamErrorFatal, outcome)
	assert.Equal(t, rt.maxOverflowCompactions, overflowCount, "exhausted path must not bump counter further")

	got := drainEvents(events)
	var sawError bool
	for _, ev := range got {
		if _, ok := ev.(*ErrorEvent); ok {
			sawError = true
		}
	}
	assert.True(t, sawError, "expected an ErrorEvent when overflow recovery is exhausted")
}

func TestHandleStreamError_OverflowWithCompactionDisabled_Fatal(t *testing.T) {
	t.Parallel()

	prov := &mockProvider{id: "test/mock-model"}
	root := agent.New("root", "test", agent.WithModel(prov))
	tm := team.New(team.WithAgents(root))
	rt, err := NewLocalRuntime(t.Context(), tm,
		WithSessionCompaction(false),
		WithModelStore(mockModelStore{}),
	)
	require.NoError(t, err)

	sess := session.New()
	events := make(chan Event, 16)
	_, sp := noop.NewTracerProvider().Tracer("t").Start(t.Context(), "x")

	overflow := modelerrors.NewContextOverflowError(errors.New("too long"))
	overflowCount := 0

	outcome := rt.handleStreamError(t.Context(), sess, root, overflow, 1000, &overflowCount, sp, NewChannelSink(events))

	assert.Equal(t, streamErrorFatal, outcome, "overflow must be fatal when session compaction is disabled")
	assert.Equal(t, 0, overflowCount)
}

func TestHandleStreamError_GenericError_FatalAndEmitsError(t *testing.T) {
	t.Parallel()

	rt, a := newTestRuntime(t)
	sess := session.New()
	events := make(chan Event, 16)
	_, sp := noop.NewTracerProvider().Tracer("t").Start(t.Context(), "x")

	overflowCount := 0
	outcome := rt.handleStreamError(t.Context(), sess, a, errors.New("boom"), 1000, &overflowCount, sp, NewChannelSink(events))

	assert.Equal(t, streamErrorFatal, outcome)

	got := drainEvents(events)
	var sawError bool
	for _, ev := range got {
		if _, ok := ev.(*ErrorEvent); ok {
			sawError = true
		}
	}
	assert.True(t, sawError, "generic error should emit ErrorEvent")
}

// --- streamRun phase helper tests ---

func TestStreamRun_CheckTurnGates(t *testing.T) {
	t.Parallel()

	t.Run("max iterations non-interactive stops with max_iterations reason", func(t *testing.T) {
		t.Parallel()
		rt, a := newTestRuntime(t)
		sess := session.New()
		sess.NonInteractive = true
		events := make(chan Event, 8)
		sr := &streamRun{
			r:     rt,
			sess:  sess,
			agent: a,
			sink:  NewChannelSink(events),
			ls:    &loopState{runState: runState{Iteration: 3, MaxIterations: 3}},
		}

		assert.False(t, sr.checkTurnGates(t.Context(), true))
		assert.Equal(t, StreamStopReasonMaxIterations, sr.streamReason)
	})

	t.Run("max iterations with canceled context reports canceled reason", func(t *testing.T) {
		t.Parallel()
		rt, a := newTestRuntime(t)
		sess := session.New()
		events := make(chan Event, 8)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		sr := &streamRun{
			r:     rt,
			sess:  sess,
			agent: a,
			sink:  NewChannelSink(events),
			ls:    &loopState{runState: runState{Iteration: 3, MaxIterations: 3}},
		}

		assert.False(t, sr.checkTurnGates(ctx, true))
		assert.Equal(t, turnEndReasonCanceled, sr.streamReason)
	})

	t.Run("budget exceeded stops with budget reason", func(t *testing.T) {
		t.Parallel()
		prov := &mockProvider{id: "test/mock-model"}
		root := agent.New("root", "test", agent.WithModel(prov))
		tm := team.New(team.WithAgents(root))
		rt, err := NewLocalRuntime(t.Context(), tm,
			WithModelStore(mockModelStore{}),
			WithBudget(&latest.BudgetConfig{MaxTokens: 1}),
		)
		require.NoError(t, err)
		rt.ensureBudget()
		rt.currentBudget().trackers[runBudgetName].record("root", &chat.Usage{InputTokens: 10}, nil, 0)

		sess := session.New()
		events := make(chan Event, 8)
		sr := &streamRun{
			r:     rt,
			sess:  sess,
			agent: root,
			sink:  NewChannelSink(events),
			ls:    &loopState{},
		}

		assert.False(t, sr.checkTurnGates(t.Context(), true))
		assert.Equal(t, turnEndReasonBudgetExceeded, sr.streamReason)
	})

	t.Run("entering false skips iteration and budget caps", func(t *testing.T) {
		t.Parallel()
		prov := &mockProvider{id: "test/mock-model"}
		root := agent.New("root", "test", agent.WithModel(prov))
		tm := team.New(team.WithAgents(root))
		rt, err := NewLocalRuntime(t.Context(), tm,
			WithModelStore(mockModelStore{}),
			WithBudget(&latest.BudgetConfig{MaxTokens: 1}),
		)
		require.NoError(t, err)
		rt.ensureBudget()
		rt.currentBudget().trackers[runBudgetName].record("root", &chat.Usage{InputTokens: 10}, nil, 0)

		sess := session.New()
		sess.NonInteractive = true
		events := make(chan Event, 8)
		sr := &streamRun{
			r:     rt,
			sess:  sess,
			agent: root,
			sink:  NewChannelSink(events),
			ls:    &loopState{runState: runState{Iteration: 3, MaxIterations: 3}},
		}

		assert.True(t, sr.checkTurnGates(t.Context(), false))
		assert.Empty(t, sr.streamReason)
	})

	t.Run("canceled context stops even when entering is false", func(t *testing.T) {
		t.Parallel()
		rt, a := newTestRuntime(t)
		sess := session.New()
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		sr := &streamRun{
			r:     rt,
			sess:  sess,
			agent: a,
			sink:  NewChannelSink(make(chan Event, 8)),
			ls:    &loopState{},
		}

		assert.False(t, sr.checkTurnGates(ctx, false))
	})
}

func TestStreamRun_PrepareIterationAgent_ResetsStateOnSwitch(t *testing.T) {
	t.Parallel()

	prov := &mockProvider{id: "test/mock-model"}
	root := agent.New("root", "test", agent.WithModel(prov))
	helper := agent.New("helper", "test", agent.WithModel(prov))
	tm := team.New(team.WithAgents(root, helper))
	rt, err := NewLocalRuntime(t.Context(), tm, WithModelStore(mockModelStore{}))
	require.NoError(t, err)

	sess := session.New()
	events := make(chan Event, 16)
	_, sp := noop.NewTracerProvider().Tracer("t").Start(t.Context(), "runtime.session")
	sr := &streamRun{
		r:           rt,
		sess:        sess,
		sink:        NewChannelSink(events),
		sessionSpan: sp,
		ar:          &agentRun{r: rt, sess: sess, parent: sp},
		ls: &loopState{
			runState: runState{
				PrevAgentName:             "root",
				ToolModelOverride:         "cheap/model",
				PrevTurnMadeToolCalls:     true,
				StructuredOutputReminders: 2,
				RetryOf:                   "prev-turn",
			},
		},
	}

	// Same agent: tool-derived state is preserved.
	_, _, ok := sr.prepareIterationAgent(t.Context(), true)
	require.True(t, ok)
	assert.Equal(t, "root", sr.ls.PrevAgentName)
	assert.Equal(t, "cheap/model", sr.ls.ToolModelOverride)
	assert.True(t, sr.ls.PrevTurnMadeToolCalls)
	assert.Equal(t, 2, sr.ls.StructuredOutputReminders)
	assert.Equal(t, "prev-turn", sr.ls.RetryOf)

	// Switch to helper: tool-derived state resets.
	require.NoError(t, rt.SetCurrentAgent(t.Context(), "helper"))
	_, _, ok = sr.prepareIterationAgent(t.Context(), true)
	require.True(t, ok)
	assert.Equal(t, "helper", sr.ls.PrevAgentName)
	assert.Empty(t, sr.ls.ToolModelOverride)
	assert.False(t, sr.ls.PrevTurnMadeToolCalls)
	assert.Zero(t, sr.ls.StructuredOutputReminders)
	assert.Empty(t, sr.ls.RetryOf)
}

type panickingElicitableToolSet struct{}

func (panickingElicitableToolSet) Tools(context.Context) ([]tools.Tool, error) { return nil, nil }
func (panickingElicitableToolSet) SetElicitationHandler(tools.ElicitationHandler) {
	panic("boom")
}

func assertChannelClosed(t *testing.T, ch <-chan Event) []Event {
	t.Helper()
	var out []Event
	for {
		select {
		case ev, ok := <-ch:
			if !ok {
				return out
			}
			out = append(out, ev)
		default:
			t.Fatal("events channel was not closed after runStreamLoop returned")
			return out
		}
	}
}

func TestStreamRun_Teardown_PanicPreservesRunRecord(t *testing.T) {
	t.Parallel()

	var hookScope tools.HandlerScope
	reg := hooks.NewRegistry()
	require.NoError(t, reg.RegisterBuiltin("notify_oauth", func(ctx context.Context, _ *hooks.Input, _ []string) (*hooks.Output, error) {
		hookScope, _ = tools.HandlerScopeFrom(ctx)
		tools.NotifyScopedOAuthSuccess(ctx)
		return &hooks.Output{}, nil
	}))

	prov := &mockProvider{id: "test/mock-model"}
	root := agent.New(
		"root",
		"test",
		agent.WithModel(prov),
		agent.WithToolSets(panickingElicitableToolSet{}),
		agent.WithHooks(&latest.HooksConfig{
			SessionEnd: []latest.HookDefinition{{Type: "builtin", Command: "notify_oauth"}},
		}),
	)
	store := durableStore(t)
	dr, err := NewDurableRuntime(
		t.Context(),
		team.New(team.WithAgents(root)),
		WithSessionStore(store),
		WithSessionCompaction(false),
		WithModelStore(mockModelStore{}),
		WithHooksRegistry(reg),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, dr.Close()) })

	parentOAuthCalls := 0
	ctx := tools.WithHandlerScope(t.Context(), tools.HandlerScope{
		OAuthSuccess: func() { parentOAuthCalls++ },
	})

	sess := session.New()
	events := make(chan Event, 16)
	entry := dr.registerLiveSessionWithIdleRetry(sess, defaultIdleStreamRetryPolicy())

	assert.PanicsWithValue(t, "boom", func() {
		dr.runStreamLoop(ctx, sess, entry, nil, events, nil)
	})

	// Channel must already be closed without blocking once runStreamLoop returns.
	drained := assertChannelClosed(t, events)

	// session_end must see this stream's HandlerScope rather than the parent's.
	assert.NotNil(t, hookScope.Elicitation, "only this stream's HandlerScope handles elicitations")
	assert.Equal(t, 1, parentOAuthCalls, "a stopped stream must hand the sign-in to its parent")
	require.NotEmpty(t, drained)
	assert.IsType(t, &StreamStoppedEvent{}, drained[len(drained)-1])

	// Durable run record must remain unsettled after a panic.
	runs := store.(session.RunStore)
	run, err := runs.ResumeRun(t.Context(), sess.ID, nil)
	require.NoError(t, err)
	assert.Equal(t, sess.ID, run.SessionID)
}

func TestStreamRun_Teardown_PanicReleasesActiveRootStreamsOnce(t *testing.T) {
	t.Parallel()

	prov := &mockProvider{id: "test/mock-model"}
	root := agent.New(
		"root",
		"test",
		agent.WithModel(prov),
		agent.WithToolSets(panickingElicitableToolSet{}),
	)
	rt, err := NewLocalRuntime(
		t.Context(),
		team.New(team.WithAgents(root)),
		WithSessionCompaction(false),
		WithModelStore(mockModelStore{}),
	)
	require.NoError(t, err)

	sess := session.New()
	events := make(chan Event, 16)
	entry := rt.registerLiveSessionWithIdleRetry(sess, defaultIdleStreamRetryPolicy())

	rt.activeRootStreams.Add(1)
	releaseRootStream := sync.OnceFunc(func() {
		rt.activeRootStreams.Add(-1)
	})

	assert.PanicsWithValue(t, "boom", func() {
		defer releaseRootStream()
		rt.runStreamLoop(t.Context(), sess, entry, nil, events, releaseRootStream)
	})

	assertChannelClosed(t, events)
	assert.Equal(t, int32(0), rt.activeRootStreams.Load(), "panic teardown must decrement activeRootStreams exactly once")
}
