package chat

import (
	"context"
	"time"

	"github.com/docker/docker-agent/pkg/tui/streamcontent"
)

type streamStopResult struct {
	handled         bool
	sessionFinished bool
	replies         map[string]struct{}
	breakGroup      bool
	nested          bool
	duration        time.Duration
}

// streamState tracks foreground stream nesting, the delegation agent stack,
// cancellation state, stream timing, and per-session content/reply identity.
// Its zero value is ready for use.
type streamState struct {
	cancelled bool
	// depth is the nesting depth of active streams (StreamStarted++,
	// StreamStopped--). >0 during a root compaction marks it as automatic
	// (nested mid-run); standalone /compact emits no StreamStarted.
	depth            int
	agentStack       []string // agent per active stream level; len(agentStack)==depth
	startTime        time.Time
	contentSessionID string
	contentIdentity  streamcontent.Tracker
	sessionStreams   streamcontent.Streams // active streams per session, for reply completion
}

func (s *streamState) isActive() bool {
	return s.depth > 0
}

func (s *streamState) isCancelled() bool {
	return s.cancelled
}

func (s *streamState) reset() {
	s.depth = 0
	s.agentStack = nil
	s.sessionStreams.Reset()
	s.contentIdentity.Reset()
}

func (s *streamState) markCancelled() {
	s.cancelled = true
	s.reset()
}

func (s *streamState) recover() {
	s.reset()
	s.cancelled = false
}

func (s *streamState) resetContentSession() {
	s.contentSessionID = ""
}

func (s *streamState) start(sessionID, streamID, agentName string, now time.Time) (breakGroup bool) {
	s.contentIdentity.FinishReply(sessionID, streamID)
	s.sessionStreams.Start(sessionID, streamID)
	breakGroup = s.contentSessionID == sessionID
	s.cancelled = false
	s.depth++
	s.agentStack = append(s.agentStack, agentName)
	s.startTime = now
	return breakGroup
}

func (s *streamState) stop(sessionID, streamID string, now time.Time) streamStopResult {
	replies := s.contentIdentity.FinishStream(sessionID, streamID)
	finished, handle := s.sessionStreams.Stop(sessionID, streamID)
	if !handle {
		return streamStopResult{}
	}
	res := streamStopResult{
		handled:         true,
		sessionFinished: finished,
		replies:         replies,
		breakGroup:      s.contentSessionID == sessionID,
	}
	if s.depth > 0 {
		s.depth--
		// Keep agentStack in sync: only pop when there was a depth to decrement,
		// so spurious/duplicate StreamStopped events at depth 0 cannot cause
		// the two slices to diverge.
		if n := len(s.agentStack); n > 0 {
			s.agentStack = s.agentStack[:n-1]
		}
	}
	if s.depth > 0 {
		res.nested = true
		return res
	}
	if !s.startTime.IsZero() {
		res.duration = now.Sub(s.startTime)
	}
	s.cancelled = false
	return res
}

// pendingSpinnerContext labels the waiting spinner during delegation only.
// Depth < 2 → empty (default playful spinner); nested → child + "parent → child".
func (s *streamState) pendingSpinnerContext() (sender, label string) {
	n := len(s.agentStack)
	if n < 2 {
		return "", ""
	}
	child := s.agentStack[n-1]
	return child, s.agentStack[n-2] + " → " + child
}

func (s *streamState) trackContentSession(sessionID string) (changed bool) {
	if sessionID == s.contentSessionID {
		return false
	}
	s.contentSessionID = sessionID
	return true
}

func (s *streamState) resolveContent(sessionID, streamID, messageID string) streamcontent.Identity {
	return s.contentIdentity.ResolveStream(sessionID, streamID, messageID)
}

func (s *streamState) finishReply(sessionID, streamID string) {
	s.contentIdentity.FinishReply(sessionID, streamID)
}

// runLifecycle tracks foreground turn working state, turn wall-clock timing,
// active run cancellation, lifecycle callbacks, and foreground shell commands.
// Its zero value is ready for use.
type runLifecycle struct {
	onStart       func()
	onCancel      func()
	onFinish      func(string)
	working       bool
	workStartedAt time.Time
	msgCancel     context.CancelFunc
	shellCommands map[string]bool
}

func (r *runLifecycle) setCallbacks(start, cancel func(), finish func(string)) {
	r.onStart, r.onCancel, r.onFinish = start, cancel, finish
}

func (r *runLifecycle) begin(cancel context.CancelFunc, now time.Time) {
	r.msgCancel = cancel
	r.workStartedAt = now
	if r.onStart != nil {
		r.onStart()
	}
}

func (r *runLifecycle) cancel() bool {
	if r.msgCancel == nil {
		return false
	}
	cancel := r.msgCancel
	r.msgCancel = nil
	cancel()
	if r.onCancel != nil {
		r.onCancel()
	}
	return true
}

func (r *runLifecycle) cancelDetached() {
	if r.msgCancel == nil {
		return
	}
	cancel := r.msgCancel
	r.msgCancel = nil
	cancel()
}

func (r *runLifecycle) clearCancel() {
	r.msgCancel = nil
}

func (r *runLifecycle) finish(reason string) {
	r.msgCancel = nil
	if r.onFinish != nil {
		r.onFinish(reason)
	}
}

func (r *runLifecycle) setWorking(working bool, now time.Time) (changed bool) {
	if working && r.workStartedAt.IsZero() {
		r.workStartedAt = now
	}
	if working == r.working {
		return false
	}
	r.working = working
	return true
}

func (r *runLifecycle) finishTurn(now time.Time) (changed bool, elapsed time.Duration) {
	if !r.workStartedAt.IsZero() {
		elapsed = now.Sub(r.workStartedAt)
		r.workStartedAt = time.Time{}
	}
	changed = r.working
	r.working = false
	return changed, elapsed
}

func (r *runLifecycle) isWorking() bool {
	return r.working
}

func (r *runLifecycle) hasCancel() bool {
	return r.msgCancel != nil
}

func (r *runLifecycle) canInterrupt() bool {
	return r.working || r.msgCancel != nil
}

func (r *runLifecycle) isIdle() bool {
	return !r.working && r.msgCancel == nil && len(r.shellCommands) == 0
}

func (r *runLifecycle) startShellCommand(id string) {
	if id == "" {
		return
	}
	if r.shellCommands == nil {
		r.shellCommands = make(map[string]bool)
	}
	r.shellCommands[id] = true
}

func (r *runLifecycle) finishShellCommand(id string) bool {
	if !r.shellCommands[id] {
		return false
	}
	delete(r.shellCommands, id)
	return true
}
