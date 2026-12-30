package runtime

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/hooks"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/team"
	"github.com/docker/docker-agent/pkg/tools"
)

func TestElicitationError_Error(t *testing.T) {
	t.Parallel()

	err := &ElicitationError{Action: "decline", Message: "user said no"}
	assert.Equal(t, "elicitation decline: user said no", err.Error())
}

func TestElicitationBridge_SendBeforeSwapReturnsError(t *testing.T) {
	t.Parallel()

	var b elicitationBridge
	err := b.send(t.Context(), Error("nothing"))
	assert.ErrorIs(t, err, errNoElicitationChannel)
}

func TestElicitationBridge_SwapReturnsPrevious(t *testing.T) {
	t.Parallel()

	var b elicitationBridge
	first := make(chan Event, 1)
	second := make(chan Event, 1)

	prev := b.swap(first)
	assert.Nil(t, prev, "first swap should return nil prev")

	prev = b.swap(second)
	assert.Equal(t, first, prev, "swap should return the previously stored channel")

	prev = b.swap(nil)
	assert.Equal(t, second, prev, "swap(nil) should return the previously stored channel")
}

func TestElicitationBridge_SendDeliversToCurrentChannel(t *testing.T) {
	t.Parallel()

	var b elicitationBridge
	ch := make(chan Event, 1)
	b.swap(ch)

	require.NoError(t, b.send(t.Context(), Error("hello")))

	select {
	case ev := <-ch:
		ee, ok := ev.(*ErrorEvent)
		require.True(t, ok)
		assert.Equal(t, "hello", ee.Error)
	case <-time.After(time.Second):
		t.Fatal("expected event, none received")
	}
}

func TestElicitationBridge_SendRecoversClosedChannel(t *testing.T) {
	t.Parallel()

	var b elicitationBridge
	ch := make(chan Event)
	b.swap(ch)
	close(ch)

	err := b.send(t.Context(), Error("closed"))
	assert.ErrorIs(t, err, errNoElicitationChannel)
}

// TestElicitationBridge_RestoreAndCloseWaitsForInflightSenders is the
// regression test for issue #3069: stream teardown must not close an event
// channel while an MCP elicitation goroutine is blocked sending to it.
//
// The test parks a send on the current channel, starts restoreAndClose, and
// verifies teardown cannot close the channel until the parked send drains.
// Running under -race exercises the close-vs-send coordination that used to
// panic with "send on closed channel".
func TestElicitationBridge_RestoreAndCloseWaitsForInflightSenders(t *testing.T) {
	t.Parallel()

	var b elicitationBridge
	current := make(chan Event)
	parent := make(chan Event, 1)
	b.swap(current)

	sendDone := make(chan error, 1)
	go func() {
		sendDone <- b.send(t.Context(), Error("inflight"))
	}()

	// Wait until the sender holds the read lock: TryLock fails only while
	// another lock is held, and the sender is the only other lock user.
	// From that point on, restoreAndClose's write lock (and therefore the
	// close) cannot possibly precede the parked send.
	require.Eventually(t, func() bool {
		if b.mu.TryLock() {
			b.mu.Unlock()
			return false
		}
		return true
	}, time.Second, time.Microsecond, "sender never acquired the read lock")

	closed := make(chan struct{})
	go func() {
		b.restoreAndClose(current, parent)
		close(closed)
	}()

	// The teardown ordering itself is verified below: the parked send must
	// complete without a send-on-closed-channel panic, which is only
	// possible if restoreAndClose waited for the read lock.

	select {
	case ev := <-current:
		ee, ok := ev.(*ErrorEvent)
		require.True(t, ok)
		assert.Equal(t, "inflight", ee.Error)
	case <-time.After(time.Second):
		t.Fatal("expected in-flight event")
	}

	select {
	case err := <-sendDone:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("in-flight send never completed after reader drained")
	}

	select {
	case <-closed:
	case <-time.After(time.Second):
		t.Fatal("restoreAndClose never completed after reader drained")
	}

	select {
	case _, ok := <-current:
		assert.False(t, ok, "current channel should be closed after in-flight send completed")
	default:
		t.Fatal("current channel should be closed")
	}
}

// TestElicitationBridge_ConcurrentSendsAndCloseAreSerializedSafely runs many
// concurrent sends while closing the stream under -race to confirm the bridge
// owns all close-vs-send synchronization.
func TestElicitationBridge_ConcurrentSendsAndCloseAreSerializedSafely(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		var b elicitationBridge
		ch := make(chan Event, 64)
		parent := make(chan Event, 1)
		b.swap(ch)

		var wg sync.WaitGroup
		for range 10 {
			wg.Go(func() {
				for range 5 {
					_ = b.send(t.Context(), Error("x"))
				}
			})
		}

		received := make(chan struct{})
		go func() {
			defer close(received)
			for range ch {
			}
		}()

		wg.Wait()
		b.restoreAndClose(ch, parent)

		select {
		case <-received:
		case <-time.After(time.Second):
			t.Fatal("reader did not observe channel close")
		}
	})
}

func TestLocalRuntime_FinalizeEventChannelEmitsStreamStoppedOnce(t *testing.T) {
	t.Parallel()

	rt := newElicitationTestRuntime(t)
	sess := session.New()
	events := make(chan Event, 1)
	parent := make(chan Event, 1)
	rt.elicitation.swap(events)

	rt.finalizeEventChannel(t.Context(), sess, "test-stream", turnEndReasonNormal, "", false, parent, events, nil)

	var stopped int
	for ev := range events {
		if _, ok := ev.(*StreamStoppedEvent); ok {
			stopped++
		}
	}
	assert.Equal(t, 1, stopped, "StreamStopped should be emitted exactly once")
}

// TestLocalRuntime_FinalizeEventChannelDropsStreamStoppedAfterBoundedTimeout
// pins the #4136 fix's bound: the StreamStopped send waits for the
// abandoned-consumer timeout (proving it is a bounded blocking send, not the
// old plain non-blocking one) but still returns — and still drops the event
// — rather than hanging forever when nothing ever drains the buffer.
func TestLocalRuntime_FinalizeEventChannelDropsStreamStoppedAfterBoundedTimeout(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		rt := newElicitationTestRuntime(t)
		const timeout = 50 * time.Millisecond
		rt.streamStoppedDeliveryTimeout = timeout
		sess := session.New()
		events := make(chan Event, 1)
		parent := make(chan Event, 1)
		events <- Error("buffer already full")
		rt.elicitation.swap(events)

		done := make(chan struct{})
		start := time.Now()
		go func() {
			rt.finalizeEventChannel(t.Context(), sess, "test-stream", turnEndReasonNormal, "", false, parent, events, nil)
			close(done)
		}()

		select {
		case <-done:
		case <-time.After(timeout + 2*time.Second):
			t.Fatal("finalizeEventChannel deadlocked with a full buffer and no consumer")
		}
		elapsed := time.Since(start)

		assert.GreaterOrEqual(t, elapsed, timeout, "the send should wait out the full deadline before giving up")
		assert.Less(t, elapsed, timeout+2*time.Second, "finalizeEventChannel should return shortly after the deadline, not hang")

		var stopped int
		for ev := range events {
			if _, ok := ev.(*StreamStoppedEvent); ok {
				stopped++
			}
		}
		assert.Zero(t, stopped, "StreamStopped should be dropped instead of blocking forever when the buffer is full and abandoned")
	})
}

// TestLocalRuntime_FinalizeEventChannelStreamStoppedIsLastBeforeClose pins the
// Option B decision from #3074: StreamStopped is emitted before the session-end
// hooks and telemetry run (so the UI reacts immediately), but it must still be
// the final event a consumer observes before the channel close that terminates
// its range. Session-end hooks dispatch with a nil event sink, so nothing is
// delivered onto the stream after StreamStopped and the close is the terminal
// signal. If a future change emits onto the events channel after StreamStopped
// (for example by handing the events sink to a session_end hook), this fails.
func TestLocalRuntime_FinalizeEventChannelStreamStoppedIsLastBeforeClose(t *testing.T) {
	t.Parallel()

	rt := newElicitationTestRuntime(t)
	sess := session.New()
	events := make(chan Event, defaultEventChannelCapacity)
	parent := make(chan Event, 1)

	// Seed events that stand in for the stream's prior output so asserting
	// StreamStopped is *last* is a real ordering check, not merely "it was the
	// only event delivered".
	events <- Error("prior stream output 1")
	events <- Error("prior stream output 2")
	rt.elicitation.swap(events)

	rt.finalizeEventChannel(t.Context(), sess, "test-stream", turnEndReasonNormal, "", false, parent, events, nil)

	var delivered []Event
	for ev := range events {
		delivered = append(delivered, ev)
	}

	require.NotEmpty(t, delivered, "expected events delivered before the channel close")

	var stopped int
	for _, ev := range delivered {
		if _, ok := ev.(*StreamStoppedEvent); ok {
			stopped++
		}
	}
	assert.Equal(t, 1, stopped, "exactly one StreamStopped should be delivered")
	assert.IsType(t, &StreamStoppedEvent{}, delivered[len(delivered)-1],
		"StreamStopped must be the last event delivered before the channel closes")
}

// TestRunStreamClosesChannelAndRestoresElicitationOnEarlyReturn is the
// regression test for issue #3073: runStreamLoop swapped this stream's
// events channel into the elicitation bridge before registering the
// finalize defer, so the early-return paths (tool setup failure, a
// user_prompt_submit hook signalling termination) exited without closing
// the events channel or restoring the bridge. A `for range RunStream(...)`
// consumer then hung forever and the bridge kept pointing at the dead
// stream's channel.
//
// We drive the reachable early return — a user_prompt_submit hook that
// stops the run — and assert the consumer's range terminates and the
// previously-swapped elicitation channel is restored.
func TestRunStreamClosesChannelAndRestoresElicitationOnEarlyReturn(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		const hookName = "test-stop-user-prompt-submit"
		dontContinue := false

		root := agent.New("root", "test agent",
			agent.WithModel(&mockProvider{id: "test/mock-model"}),
			agent.WithHooks(&latest.HooksConfig{
				UserPromptSubmit: []latest.HookDefinition{
					{Type: "builtin", Command: hookName},
				},
			}),
		)
		rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root)),
			WithSessionCompaction(false),
			WithModelStore(mockModelStore{}),
		)
		require.NoError(t, err)

		require.NoError(t, rt.hooks.registry.RegisterBuiltin(
			hookName,
			func(_ context.Context, _ *hooks.Input, _ []string) (*hooks.Output, error) {
				return &hooks.Output{Continue: &dontContinue, StopReason: "stop the run"}, nil
			},
		))

		// Seed a sentinel "parent" elicitation channel. After the stream tears
		// down, the bridge must be restored to this channel — not left pointing
		// at the stream's own (now closed) events channel.
		parent := make(chan Event, 1)
		rt.elicitation.swap(parent)

		sess := session.New(session.WithUserMessage("hi"))
		sess.Title = "Unit Test"

		drained := make(chan struct{})
		go func() {
			defer close(drained)
			for range rt.RunStream(t.Context(), sess) {
			}
		}()

		select {
		case <-drained:
		case <-time.After(5 * time.Second):
			t.Fatal("RunStream consumer hung: events channel was never closed on the hook-driven early return")
		}

		restored := rt.elicitation.swap(nil)
		assert.Equal(t, parent, restored,
			"the previous elicitation channel must be restored on the early-return path")
	})
}

func newElicitationTestRuntime(t *testing.T) *LocalRuntime {
	t.Helper()

	prov := &mockProvider{id: "test/mock-model"}
	root := agent.New("root", "test", agent.WithModel(prov))
	rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root)), WithModelStore(mockModelStore{}))
	require.NoError(t, err)
	return rt
}

func TestDirectElicitationHandlerBypassesEventsAndHonorsHeadless(t *testing.T) {
	t.Parallel()
	for _, headless := range []bool{false, true} {
		calls := 0
		rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(agent.New("root", "test", agent.WithModel(&mockProvider{id: "test/model", stream: &mockStream{}})))),
			WithNonInteractive(headless), WithElicitationHandler(func(ctx context.Context, req *mcp.ElicitParams) (tools.ElicitationResult, error) {
				calls++
				assert.Equal(t, "ask", req.Message)
				return tools.ElicitationResult{Action: tools.ElicitationActionAccept, Content: map[string]any{"answer": "yes"}}, nil
			}))
		require.NoError(t, err)
		rt.OnElicitationRequest(func(Event) { t.Error("direct handler must not also emit a request") })
		result, err := rt.elicitationHandler(tools.WithoutInteractivePrompts(t.Context()), &mcp.ElicitParams{Message: "ask"})
		require.NoError(t, err)
		if headless {
			assert.Equal(t, 0, calls)
			assert.Equal(t, tools.ElicitationActionDecline, result.Action)
		} else {
			assert.Equal(t, 1, calls)
			assert.Equal(t, tools.ElicitationActionAccept, result.Action)
		}
		require.NoError(t, rt.Close())
	}
}

func TestContextualElicitationPreservesProducerContext(t *testing.T) {
	t.Parallel()
	rt := &LocalRuntime{}
	type ownerKey struct{}
	origin := context.WithValue(t.Context(), ownerKey{}, "original-conversation")
	var observed string
	rt.OnElicitationRequestWithContext(func(ctx context.Context, event Event) { observed = ctx.Value(ownerKey{}).(string) })
	rt.elicitation.emit(origin, ElicitationRequest("request", "form", nil, "", "id", "", "child", nil, "root"))
	require.Equal(t, "original-conversation", observed)
	require.True(t, rt.elicitation.hasSink())
}

func TestElicitationClosureDelivery(t *testing.T) {
	t.Parallel()
	for _, cancelRequest := range []bool{false, true} {
		t.Run(fmt.Sprintf("cancel=%t", cancelRequest), func(t *testing.T) {
			t.Parallel()
			rt := newElicitationTestRuntime(t)
			defer rt.Close()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var request *ElicitationRequestEvent
			rt.OnElicitationRequest(func(event Event) {
				request = event.(*ElicitationRequestEvent)
				if cancelRequest {
					cancel()
				} else {
					require.NoError(t, rt.ResumeElicitation(ctx, tools.ElicitationActionAccept, nil, request.ElicitationID))
				}
			})
			var closed *ElicitationClosedEvent
			rt.OnBackgroundEventWithContext(func(origin context.Context, event Event) {
				require.NoError(t, origin.Err(), "closure survives producer cancellation")
				closed = event.(*ElicitationClosedEvent)
			})
			_, err := rt.elicitationHandler(ctx, &mcp.ElicitParams{Message: "Question"})
			if cancelRequest {
				require.ErrorIs(t, err, context.Canceled)
			} else {
				require.NoError(t, err)
			}
			require.NotNil(t, closed)
			assert.Equal(t, request.ElicitationID, closed.ElicitationID)
			assert.Equal(t, "elicitation_closed", closed.Type)
		})
	}
}

func TestElicitationCoordinator_ZeroValueSafety(t *testing.T) {
	t.Parallel()

	var c elicitationCoordinator
	assert.False(t, c.hasSink())
	require.ErrorIs(t, c.resume(t.Context(), "root", tools.ElicitationActionAccept, nil), errNoSuchElicitation)
	c.cancelAll()
	c.emit(t.Context(), ElicitationRequest("msg", "form", nil, "", "id", "", "sess", nil, "root"))
	assert.Nil(t, c.drainDeclines("sess"))

	ch := make(chan Event, 1)
	assert.Nil(t, c.swap(ch))
	c.restoreAndClose(ch, nil)
	_, open := <-ch
	assert.False(t, open)
}

func TestElicitationCoordinator_SinkRegistrationAndReplacement(t *testing.T) {
	t.Parallel()

	var c elicitationCoordinator
	ev := ElicitationRequest("msg", "form", nil, "", "id", "", "sess", nil, "root")

	var plainCalls, ctxCalls int
	c.setSink(func(Event) { plainCalls++ })
	require.True(t, c.hasSink())
	c.emit(t.Context(), ev)
	assert.Equal(t, 1, plainCalls)
	assert.Equal(t, 0, ctxCalls)

	type key struct{}
	var observed string
	c.setSinkWithContext(func(ctx context.Context, _ Event) {
		ctxCalls++
		observed, _ = ctx.Value(key{}).(string)
	})
	require.True(t, c.hasSink())
	c.emit(context.WithValue(t.Context(), key{}, "owner"), ev)
	assert.Equal(t, 1, plainCalls, "contextual sink must replace plain sink")
	assert.Equal(t, 1, ctxCalls)
	assert.Equal(t, "owner", observed)

	c.setSink(nil)
	assert.False(t, c.hasSink())
	c.emit(t.Context(), ev)
	assert.Equal(t, 1, plainCalls)
	assert.Equal(t, 1, ctxCalls)
}

func TestElicitationCoordinator_DirectHandler(t *testing.T) {
	t.Parallel()

	var c elicitationCoordinator
	var directCalls, userInputCalls, sinkCalls int
	c.setSink(func(Event) { sinkCalls++ })
	c.setDirectHandler(func(_ context.Context, req *mcp.ElicitParams) (tools.ElicitationResult, error) {
		directCalls++
		assert.Equal(t, "confirm", req.Message)
		return tools.ElicitationResult{Action: tools.ElicitationActionAccept, Content: map[string]any{"ok": true}}, nil
	})
	askHooks := elicitationAskHooks{onUserInput: func(context.Context) { userInputCalls++ }}

	// Interactive request uses direct handler and fires onUserInput without touching sink.
	res, err := c.request(tools.WithoutInteractivePrompts(t.Context()), elicitationSpec{message: "confirm"}, false, nil, askHooks)
	require.NoError(t, err)
	assert.Equal(t, tools.ElicitationActionAccept, res.Action)
	assert.Equal(t, map[string]any{"ok": true}, res.Content)
	assert.Equal(t, 1, directCalls)
	assert.Equal(t, 1, userInputCalls)
	assert.Equal(t, 0, sinkCalls)

	// Non-interactive root declines before invoking direct handler or recording a note.
	res, err = c.request(t.Context(), elicitationSpec{sessionID: "root", message: "confirm"}, true, nil, askHooks)
	require.NoError(t, err)
	assert.Equal(t, tools.ElicitationActionDecline, res.Action)
	assert.Equal(t, 1, directCalls)
	assert.Empty(t, c.drainDeclines("root"))
}

func TestElicitationCoordinator_ParentDelegationAndDeclineNotes(t *testing.T) {
	t.Parallel()

	t.Run("delegates interactive request to parent", func(t *testing.T) {
		t.Parallel()

		var parent, child elicitationCoordinator
		var parentSinkEvents []*ElicitationRequestEvent
		parent.setSink(func(ev Event) {
			req := ev.(*ElicitationRequestEvent)
			parentSinkEvents = append(parentSinkEvents, req)
			require.NoError(t, parent.resume(t.Context(), "root", tools.ElicitationActionAccept, map[string]any{"v": 1}, req.ElicitationID))
		})
		var closed *ElicitationClosedEvent
		res, err := child.request(t.Context(), elicitationSpec{
			message:   "parent-ask",
			sessionID: "child-sess",
			agentName: "worker",
		}, false, &parent, elicitationAskHooks{
			onClosed: func(_ context.Context, ev *ElicitationClosedEvent) { closed = ev },
		})
		require.NoError(t, err)
		assert.Equal(t, tools.ElicitationActionAccept, res.Action)
		require.Len(t, parentSinkEvents, 1)
		assert.Equal(t, "child-sess", parentSinkEvents[0].SessionID)
		assert.Equal(t, "worker", parentSinkEvents[0].AgentName)
		require.NotNil(t, closed)
		assert.Equal(t, parentSinkEvents[0].ElicitationID, closed.ElicitationID)
		assert.Empty(t, child.drainDeclines("child-sess"))
		assert.Empty(t, parent.drainDeclines("child-sess"))
	})

	t.Run("declines record notes on child when parent is foreground-only or child is non-interactive", func(t *testing.T) {
		t.Parallel()

		var parent, child elicitationCoordinator
		parent.setSink(func(Event) { t.Error("declined background request must not reach parent sink") })
		parent.setForegroundOnly(true)

		bgCtx := withBackgroundAgent(t.Context())
		res, err := child.request(bgCtx, elicitationSpec{message: "bg-only", sessionID: "child-1"}, false, &parent, elicitationAskHooks{})
		require.NoError(t, err)
		assert.Equal(t, tools.ElicitationActionDecline, res.Action)
		notes := child.drainDeclines("child-1")
		require.Len(t, notes, 1)
		assert.Contains(t, notes[0], "bg-only")
		assert.Empty(t, parent.drainDeclines("child-1"))

		// Non-interactive child also records a note on child rather than silently declining.
		res, err = child.request(t.Context(), elicitationSpec{message: "non-interactive-child", sessionID: "child-2"}, true, &parent, elicitationAskHooks{})
		require.NoError(t, err)
		assert.Equal(t, tools.ElicitationActionDecline, res.Action)
		notes = child.drainDeclines("child-2")
		require.Len(t, notes, 1)
		assert.Contains(t, notes[0], "non-interactive-child")
		assert.Empty(t, parent.drainDeclines("child-2"))
	})
}

func TestElicitationCoordinator_RequestResumeCancelAndClosedHook(t *testing.T) {
	t.Parallel()

	t.Run("cancelAll resolves pending requests as cancel", func(t *testing.T) {
		t.Parallel()

		var c elicitationCoordinator
		c.setSink(func(Event) { c.cancelAll() })
		var closed *ElicitationClosedEvent
		res, err := c.request(t.Context(), elicitationSpec{message: "wait", sessionID: "s1"}, false, nil, elicitationAskHooks{
			onClosed: func(_ context.Context, ev *ElicitationClosedEvent) { closed = ev },
		})
		require.NoError(t, err)
		assert.Equal(t, tools.ElicitationActionCancel, res.Action)
		require.NotNil(t, closed)
		assert.Zero(t, c.waiters.count())
	})

	t.Run("context cancellation fires onClosed with uncancelled context", func(t *testing.T) {
		t.Parallel()

		var c elicitationCoordinator
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		c.setSink(func(Event) { cancel() })

		var closedCtxErr error
		var closed *ElicitationClosedEvent
		_, err := c.request(ctx, elicitationSpec{message: "wait", sessionID: "s2"}, false, nil, elicitationAskHooks{
			onClosed: func(closeCtx context.Context, ev *ElicitationClosedEvent) {
				closedCtxErr = closeCtx.Err()
				closed = ev
			},
		})
		require.ErrorIs(t, err, context.Canceled)
		require.NotNil(t, closed)
		require.NoError(t, closedCtxErr)
		assert.Zero(t, c.waiters.count())
	})
}

func TestElicitationCoordinator_ConcurrentSinkAccess(t *testing.T) {
	t.Parallel()

	var c elicitationCoordinator
	ev := ElicitationRequest("msg", "form", nil, "", "id", "", "sess", nil, "root")

	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 50 {
				c.setSink(func(Event) {})
				_ = c.hasSink()
				c.emit(t.Context(), ev)
				c.setSinkWithContext(func(context.Context, Event) {})
				c.emit(t.Context(), ev)
			}
		})
	}
	wg.Wait()
}
