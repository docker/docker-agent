package chat

import (
	"context"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/app"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tui/animation"
	msgtypes "github.com/docker/docker-agent/pkg/tui/messages"
	"github.com/docker/docker-agent/pkg/tui/service"
)

// compactionEvent builds a completed compaction event for the given session.
func compactionEvent(sessionID, outcome string) *runtime.SessionCompactionEvent {
	return &runtime.SessionCompactionEvent{
		Type:         "session_compaction",
		SessionID:    sessionID,
		Status:       "completed",
		Outcome:      outcome,
		AgentContext: runtime.AgentContext{AgentName: "worker"},
	}
}

// TestSubSessionCompactionKeepsRootWorkState pins the #3439 event-routing
// contract: a sub-agent session finishing a compaction must not flip the
// root chat idle, clear its stream cancel func, or process root queues.
func TestSubSessionCompactionKeepsRootWorkState(t *testing.T) {
	t.Parallel()

	sess := session.New()
	p := New(animation.NewRuntime(), t.Context(), app.New(t.Context(), queueTestRuntime{}, sess), service.NewSessionState(sess)).(*chatPage)

	_, cancel := context.WithCancel(t.Context())
	defer cancel()
	p.stream.msgCancel = cancel
	p.stream.working = true
	p.queue.queued = []queuedMessage{{content: "queued while working"}}

	handled, _ := p.handleRuntimeEvent(compactionEvent("sub-session-1", runtime.CompactionOutcomeApplied))
	require.True(t, handled)

	assert.True(t, p.stream.working, "a sub-session compaction must not mark the root chat idle")
	assert.NotNil(t, p.stream.msgCancel, "the root stream cancel func must stay intact")
	assert.Len(t, p.queue.queued, 1, "root queued messages must not be processed")
}

// TestStandaloneRootCompactionResetsWorkState pins the explicit /compact
// path: it runs without a surrounding stream (Summarize emits no
// StreamStarted), so its completion event is the terminal signal that
// cleans up the work state.
func TestStandaloneRootCompactionResetsWorkState(t *testing.T) {
	t.Parallel()

	sess := session.New()
	p := New(animation.NewRuntime(), t.Context(), app.New(t.Context(), queueTestRuntime{}, sess), service.NewSessionState(sess)).(*chatPage)

	_, cancel := context.WithCancel(t.Context())
	defer cancel()
	p.stream.msgCancel = cancel
	p.stream.working = true
	require.Zero(t, p.stream.depth, "explicit /compact runs outside any stream")

	handled, _ := p.handleRuntimeEvent(compactionEvent(sess.ID, runtime.CompactionOutcomeApplied))
	require.True(t, handled)

	assert.False(t, p.stream.working, "the standalone compaction completion marks the chat idle")
	assert.Nil(t, p.stream.msgCancel)
}

// TestAutoRootCompactionMidStreamKeepsWorkState pins the #3872 contract: an
// automatic (threshold-triggered) root compaction completes inside an active
// RunStream, so whatever the outcome it only updates presentation — the
// outer stream's cancel func, working flag, depth and queued messages stay
// intact until StreamStopped.
func TestAutoRootCompactionMidStreamKeepsWorkState(t *testing.T) {
	t.Parallel()

	outcomes := []string{
		runtime.CompactionOutcomeApplied,
		runtime.CompactionOutcomeSkipped,
		runtime.CompactionOutcomeFailed,
	}
	for _, outcome := range outcomes {
		t.Run(outcome, func(t *testing.T) {
			t.Parallel()

			sess := session.New()
			p := New(animation.NewRuntime(), t.Context(), app.New(t.Context(), queueTestRuntime{}, sess), service.NewSessionState(sess)).(*chatPage)

			_, cancel := context.WithCancel(t.Context())
			defer cancel()
			p.stream.msgCancel = cancel
			p.queue.queued = []queuedMessage{{content: "queued while working"}}

			handled, _ := p.handleRuntimeEvent(runtime.StreamStarted(sess.ID, "root"))
			require.True(t, handled)
			require.Equal(t, 1, p.stream.depth)
			require.True(t, p.stream.working)

			handled, _ = p.handleRuntimeEvent(compactionEvent(sess.ID, outcome))
			require.True(t, handled)

			assert.True(t, p.stream.working, "a mid-stream compaction must not mark the chat idle")
			assert.NotNil(t, p.stream.msgCancel, "the outer stream's cancel func must stay intact")
			assert.Equal(t, 1, p.stream.depth, "a compaction event is not a stream boundary")
			assert.Len(t, p.queue.queued, 1, "queued messages must wait for the stream to stop")
		})
	}
}

// TestStreamStoppedAfterMidStreamCompactionCleansUp proves the cleanup the
// mid-stream compaction deferred actually happens at the outer
// StreamStopped: the chat goes idle and the cancel func is released.
func TestStreamStoppedAfterMidStreamCompactionCleansUp(t *testing.T) {
	t.Parallel()

	sess := session.New()
	p := New(animation.NewRuntime(), t.Context(), app.New(t.Context(), queueTestRuntime{}, sess), service.NewSessionState(sess)).(*chatPage)

	_, cancel := context.WithCancel(t.Context())
	defer cancel()
	p.stream.msgCancel = cancel

	handled, _ := p.handleRuntimeEvent(runtime.StreamStarted(sess.ID, "root"))
	require.True(t, handled)
	handled, _ = p.handleRuntimeEvent(compactionEvent(sess.ID, runtime.CompactionOutcomeApplied))
	require.True(t, handled)
	require.True(t, p.stream.working)

	handled, cmd := p.handleRuntimeEvent(runtime.StreamStopped(sess.ID, "root", "normal"))
	require.True(t, handled)
	require.NotNil(t, cmd)

	assert.Zero(t, p.stream.depth)
	assert.False(t, p.stream.working, "the outermost StreamStopped marks the chat idle")
	assert.Nil(t, p.stream.msgCancel, "the outermost StreamStopped releases the cancel func")
}

// TestStreamStoppedAfterMidStreamCompactionProcessesQueue proves messages
// held back during a mid-stream compaction are released at the outer
// StreamStopped: the queued message is popped and starts processing
// synchronously (working again, fresh cancel func armed).
func TestStreamStoppedAfterMidStreamCompactionProcessesQueue(t *testing.T) {
	t.Parallel()

	sess := session.New()
	p := New(animation.NewRuntime(), t.Context(), app.New(t.Context(), queueTestRuntime{}, sess), service.NewSessionState(sess)).(*chatPage)

	_, cancel := context.WithCancel(t.Context())
	defer cancel()
	p.stream.msgCancel = cancel
	p.queue.queued = []queuedMessage{{content: "queued while working"}}

	handled, _ := p.handleRuntimeEvent(runtime.StreamStarted(sess.ID, "root"))
	require.True(t, handled)
	handled, _ = p.handleRuntimeEvent(compactionEvent(sess.ID, runtime.CompactionOutcomeApplied))
	require.True(t, handled)
	require.Len(t, p.queue.queued, 1, "the compaction must leave the queue to StreamStopped")

	handled, cmd := p.handleRuntimeEvent(runtime.StreamStopped(sess.ID, "root", "normal"))
	require.True(t, handled)
	require.NotNil(t, cmd)

	assert.Empty(t, p.queue.queued, "StreamStopped pops the queued message")
	assert.True(t, p.stream.working, "the popped message starts processing immediately")
	assert.NotNil(t, p.stream.msgCancel, "the new turn arms a fresh cancel func")
	assert.Zero(t, p.stream.depth, "depth resets for the new turn")
}

// TestEscCancelsStreamAfterMidStreamCompaction proves Esc stays wired after
// an automatic mid-stream compaction: the page still reads as working and
// the preserved cancel func cancels the outer stream. InterruptModeNone
// skips the confirmation dialog, making the cancellation synchronous.
func TestEscCancelsStreamAfterMidStreamCompaction(t *testing.T) {
	t.Parallel()

	sess := session.New()
	p := New(animation.NewRuntime(), t.Context(), app.New(t.Context(), queueTestRuntime{}, sess), service.NewSessionState(sess),
		WithInterruptMode(msgtypes.InterruptModeNone)).(*chatPage)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	p.stream.msgCancel = cancel

	handled, _ := p.handleRuntimeEvent(runtime.StreamStarted(sess.ID, "root"))
	require.True(t, handled)
	handled, _ = p.handleRuntimeEvent(compactionEvent(sess.ID, runtime.CompactionOutcomeApplied))
	require.True(t, handled)

	_, cmd := p.handleKeyPress(tea.KeyPressMsg{Code: tea.KeyEscape})
	require.NotNil(t, cmd)

	select {
	case <-ctx.Done():
	default:
		t.Fatal("Esc after a mid-stream compaction must cancel the outer stream")
	}
	assert.Nil(t, p.stream.msgCancel, "cancelStream clears the cancel func after invoking it")
}

// TestSubSessionCompactionNotice verifies the agent-scoped feedback for each
// terminal outcome and the silence of non-terminal events.
func TestSubSessionCompactionNotice(t *testing.T) {
	t.Parallel()

	assert.Nil(t, subSessionCompactionNotice(&runtime.SessionCompactionEvent{Status: "started"}),
		"the request was already announced; started stays silent")

	for _, outcome := range []string{"", runtime.CompactionOutcomeApplied, runtime.CompactionOutcomeSkipped, runtime.CompactionOutcomeFailed} {
		assert.NotNil(t, subSessionCompactionNotice(compactionEvent("sub-1", outcome)),
			"outcome %q must produce user feedback", outcome)
	}
}

// TestIsSubSessionEvent covers the root/sub classification, including the
// empty-session-ID backward-compatibility case.
func TestIsSubSessionEvent(t *testing.T) {
	t.Parallel()

	sess := session.New()
	p := New(animation.NewRuntime(), t.Context(), app.New(t.Context(), queueTestRuntime{}, sess), service.NewSessionState(sess)).(*chatPage)

	assert.False(t, p.isSubSessionEvent(""), "events without a session ID belong to the root")
	assert.False(t, p.isSubSessionEvent(sess.ID))
	assert.True(t, p.isSubSessionEvent("some-other-session"))
}
