package chat

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStreamState(t *testing.T) {
	t.Parallel()

	base := time.Date(2026, time.April, 1, 12, 0, 0, 0, time.UTC)

	t.Run("zero value is idle and safe", func(t *testing.T) {
		t.Parallel()

		var s streamState
		assert.False(t, s.isActive())
		assert.False(t, s.isCancelled())

		sender, label := s.pendingSpinnerContext()
		assert.Empty(t, sender)
		assert.Empty(t, label)

		// Stop at depth 0 handles unstarted stream cleanly without panicking or going negative.
		res := s.stop("s1", "", base)
		assert.True(t, res.handled)
		assert.True(t, res.sessionFinished)
		assert.False(t, res.nested)
		assert.Zero(t, res.duration)
		assert.Zero(t, s.depth)
		assert.Empty(t, s.agentStack)
	})

	t.Run("nested start and stop tracks depth, agent stack, duration, and group breaks", func(t *testing.T) {
		t.Parallel()

		var s streamState
		assert.True(t, s.trackContentSession("root-sess"))
		assert.False(t, s.trackContentSession("root-sess"))

		breakGroup := s.start("root-sess", "stream-root", "root", base)
		assert.True(t, breakGroup)
		assert.True(t, s.isActive())
		assert.Equal(t, 1, s.depth)
		assert.Equal(t, []string{"root"}, s.agentStack)

		sender, label := s.pendingSpinnerContext()
		assert.Empty(t, sender)
		assert.Empty(t, label)

		breakGroup = s.start("child-sess", "stream-child", "worker", base.Add(2*time.Second))
		assert.False(t, breakGroup)
		assert.Equal(t, 2, s.depth)
		assert.Equal(t, []string{"root", "worker"}, s.agentStack)

		sender, label = s.pendingSpinnerContext()
		assert.Equal(t, "worker", sender)
		assert.Equal(t, "root → worker", label)

		childStop := s.stop("child-sess", "stream-child", base.Add(5*time.Second))
		assert.True(t, childStop.handled)
		assert.True(t, childStop.sessionFinished)
		assert.False(t, childStop.breakGroup)
		assert.True(t, childStop.nested)
		assert.Zero(t, childStop.duration)
		assert.Equal(t, 1, s.depth)
		assert.Equal(t, []string{"root"}, s.agentStack)

		rootStop := s.stop("root-sess", "stream-root", base.Add(9*time.Second))
		assert.True(t, rootStop.handled)
		assert.True(t, rootStop.sessionFinished)
		assert.True(t, rootStop.breakGroup)
		assert.False(t, rootStop.nested)
		assert.Equal(t, 7*time.Second, rootStop.duration)
		assert.False(t, s.isActive())
		assert.Empty(t, s.agentStack)
	})

	t.Run("parallel streams in same session complete only their own replies", func(t *testing.T) {
		t.Parallel()

		var s streamState
		s.start("s1", "stream-a", "root", base)
		s.start("s1", "stream-b", "child", base.Add(time.Second))

		idA := s.resolveContent("s1", "stream-a", "msg-a")
		idB := s.resolveContent("s1", "stream-b", "msg-b")
		require.NotEqual(t, idA.MessageID, idB.MessageID)

		stopB := s.stop("s1", "stream-b", base.Add(2*time.Second))
		assert.True(t, stopB.handled)
		assert.False(t, stopB.sessionFinished)
		assert.Equal(t, map[string]struct{}{idB.MessageID: {}}, stopB.replies)
		assert.True(t, stopB.nested)

		// Duplicate stop for already-finished stream-b is ignored while stream-a is active.
		dupB := s.stop("s1", "stream-b", base.Add(3*time.Second))
		assert.False(t, dupB.handled)
		assert.Equal(t, 1, s.depth)

		stopA := s.stop("s1", "stream-a", base.Add(4*time.Second))
		assert.True(t, stopA.handled)
		assert.True(t, stopA.sessionFinished)
		assert.Equal(t, map[string]struct{}{idA.MessageID: {}}, stopA.replies)
		assert.False(t, stopA.nested)
	})

	t.Run("markCancelled, reset, recover, finishReply, and resetContentSession", func(t *testing.T) {
		t.Parallel()

		var s streamState
		s.trackContentSession("s1")
		s.start("s1", "stream-1", "root", base)
		id1 := s.resolveContent("s1", "stream-1", "")
		s.finishReply("s1", "stream-1")
		id2 := s.resolveContent("s1", "stream-1", "")
		assert.NotEqual(t, id1.MessageID, id2.MessageID)

		s.markCancelled()
		assert.True(t, s.isCancelled())
		assert.False(t, s.isActive())
		assert.Empty(t, s.agentStack)
		assert.Equal(t, "s1", s.contentSessionID)

		// reset preserves cancelled and contentSessionID.
		s.reset()
		assert.True(t, s.isCancelled())
		assert.Equal(t, "s1", s.contentSessionID)

		// recover clears cancelled as well as active stream tracking.
		s.start("s1", "stream-2", "root", base.Add(time.Second))
		s.markCancelled()
		s.recover()
		assert.False(t, s.isCancelled())
		assert.False(t, s.isActive())

		s.resetContentSession()
		assert.Empty(t, s.contentSessionID)
		assert.True(t, s.trackContentSession("s1"))
	})
}

func TestRunLifecycle(t *testing.T) {
	t.Parallel()

	base := time.Date(2026, time.April, 1, 12, 0, 0, 0, time.UTC)

	t.Run("zero value is idle and non-interruptible", func(t *testing.T) {
		t.Parallel()

		var r runLifecycle
		assert.False(t, r.isWorking())
		assert.False(t, r.hasCancel())
		assert.False(t, r.canInterrupt())
		assert.True(t, r.isIdle())
		assert.False(t, r.cancel())

		changed, elapsed := r.finishTurn(base)
		assert.False(t, changed)
		assert.Zero(t, elapsed)
	})

	t.Run("begin, working, pause, and finishTurn elapsed settling", func(t *testing.T) {
		t.Parallel()

		var r runLifecycle
		var starts int
		var finishReason string
		r.setCallbacks(
			func() { starts++ },
			nil,
			func(reason string) { finishReason = reason },
		)

		var cancelled bool
		r.begin(func() { cancelled = true }, base)
		assert.Equal(t, 1, starts)
		assert.True(t, r.hasCancel())
		assert.True(t, r.canInterrupt())
		assert.False(t, r.isIdle())

		assert.True(t, r.setWorking(true, base.Add(time.Second)))
		assert.False(t, r.setWorking(true, base.Add(2*time.Second)))
		assert.True(t, r.isWorking())

		// Pause for an attention prompt: working becomes false, workStartedAt stays set.
		assert.True(t, r.setWorking(false, base.Add(3*time.Second)))
		assert.False(t, r.isWorking())
		assert.True(t, r.canInterrupt(), "still interruptible while cancel func is armed")

		// finishTurn still settles elapsed time from begin even while working is false.
		changed, elapsed := r.finishTurn(base.Add(10 * time.Second))
		assert.False(t, changed)
		assert.Equal(t, 10*time.Second, elapsed)

		r.finish("normal")
		assert.Equal(t, "normal", finishReason)
		assert.False(t, cancelled)
		assert.False(t, r.hasCancel())
		assert.True(t, r.isIdle())
	})

	t.Run("cancel vs cancelDetached vs clearCancel", func(t *testing.T) {
		t.Parallel()

		var r runLifecycle
		var onCancelCalls int
		r.setCallbacks(nil, func() { onCancelCalls++ }, nil)

		var cancelCalls int
		r.begin(func() { cancelCalls++ }, base)
		assert.True(t, r.cancel())
		assert.Equal(t, 1, cancelCalls)
		assert.Equal(t, 1, onCancelCalls)
		assert.False(t, r.hasCancel())
		assert.False(t, r.cancel())

		r.begin(func() { cancelCalls++ }, base.Add(time.Second))
		r.cancelDetached()
		assert.Equal(t, 2, cancelCalls)
		assert.Equal(t, 1, onCancelCalls, "detached cancel must not invoke onCancel")
		assert.False(t, r.hasCancel())

		r.begin(func() { cancelCalls++ }, base.Add(2*time.Second))
		r.clearCancel()
		assert.Equal(t, 2, cancelCalls, "clearCancel must not invoke cancel func")
		assert.False(t, r.hasCancel())
	})

	t.Run("shell commands block idle until finished", func(t *testing.T) {
		t.Parallel()

		var r runLifecycle
		r.startShellCommand("")
		assert.True(t, r.isIdle(), "empty command id is ignored")

		r.startShellCommand("cmd-1")
		assert.False(t, r.isIdle())
		assert.False(t, r.finishShellCommand("unknown"))
		assert.False(t, r.isIdle())

		assert.True(t, r.finishShellCommand("cmd-1"))
		assert.False(t, r.finishShellCommand("cmd-1"))
		assert.True(t, r.isIdle())
	})
}
