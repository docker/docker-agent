package chat

import (
	"context"
	"time"

	"github.com/docker/docker-agent/pkg/tui/streamcontent"
)

type runLifecycle struct {
	onStart  func()
	onCancel func()
	onFinish func(string)
}

// streamStopResult describes the state transition produced by a StreamStoppedEvent.
type streamStopResult struct {
	handled         bool
	sessionFinished bool
	replies         map[string]struct{}
	breakGroup      bool
	stillNested     bool
}

// streamState owns foreground turn/stream lifecycle state, nesting depth,
// content session/reply identity, and active shell command tracking.
// Its zero value is ready for use.
type streamState struct {
	lifecycle runLifecycle

	working       bool
	workStartedAt time.Time

	msgCancel       context.CancelFunc
	cancelled       bool
	depth           int
	agentStack      []string // agent per active stream level; len(agentStack)==depth
	startTime       time.Time
	contentSession  string
	contentIdentity streamcontent.Tracker
	sessionStreams  streamcontent.Streams
	receivedContent bool
	shellCommands   map[string]bool
}

func (s *streamState) isWorking() bool {
	return s.working
}

func (s *streamState) isActive() bool {
	return s.working || s.msgCancel != nil
}

func (s *streamState) readyForNextTurn() bool {
	return !s.working && s.msgCancel == nil && s.depth == 0 && len(s.shellCommands) == 0
}

// routeCancelled reports whether a route event arrived after cancellation
// without a replacement run having been accepted yet.
func (s *streamState) routeCancelled() bool {
	return s.cancelled && s.msgCancel == nil
}

func (s *streamState) beginRun() {
	s.workStartedAt = time.Now()
	if s.lifecycle.onStart != nil {
		s.lifecycle.onStart()
	}
}

func (s *streamState) setWorking(working bool) bool {
	if working && s.workStartedAt.IsZero() {
		s.workStartedAt = time.Now()
	}
	if working == s.working {
		return false
	}
	s.working = working
	return true
}

// finishTurn settles elapsed wall time at the turn boundary, even when
// working is already false because the user was answering an attention prompt.
func (s *streamState) finishTurn() (changed bool, elapsed time.Duration) {
	if !s.workStartedAt.IsZero() {
		elapsed = time.Since(s.workStartedAt)
		s.workStartedAt = time.Time{}
	}
	if s.working {
		s.working = false
		changed = true
	}
	return changed, elapsed
}

func (s *streamState) resetTracking() {
	s.depth = 0
	s.agentStack = nil
	s.sessionStreams.Reset()
	s.contentIdentity.Reset()
}

func (s *streamState) recover() {
	s.resetTracking()
	s.msgCancel = nil
	s.cancelled = false
}

func (s *streamState) armCancel(cancel context.CancelFunc) {
	s.msgCancel = cancel
}

func (s *streamState) clearCancel() {
	s.msgCancel = nil
}

// cancelDetached cancels any active run without marking the stream as
// user-cancelled or firing UI cancellation callbacks.
func (s *streamState) cancelDetached() {
	if s.msgCancel != nil {
		s.msgCancel()
		s.msgCancel = nil
	}
}

// cancelActive cancels the active foreground run and resets stream tracking.
// Returns false if no cancellable run is active.
func (s *streamState) cancelActive() bool {
	if s.msgCancel == nil {
		return false
	}
	s.msgCancel()
	if s.lifecycle.onCancel != nil {
		s.lifecycle.onCancel()
	}
	s.msgCancel = nil
	s.cancelled = true
	s.resetTracking()
	return true
}

func (s *streamState) startStream(sessionID, streamID, agentName string) (breakGroup bool) {
	s.contentIdentity.FinishReply(sessionID, streamID)
	s.sessionStreams.Start(sessionID, streamID)
	breakGroup = s.contentSession == sessionID
	s.cancelled = false
	s.depth++
	s.agentStack = append(s.agentStack, agentName)
	s.startTime = time.Now()
	return breakGroup
}

func (s *streamState) stopStream(sessionID, streamID, reason string) streamStopResult {
	replies := s.contentIdentity.FinishStream(sessionID, streamID)
	finished, handle := s.sessionStreams.Stop(sessionID, streamID)
	if !handle {
		return streamStopResult{}
	}
	res := streamStopResult{
		handled:         true,
		sessionFinished: finished,
		replies:         replies,
		breakGroup:      s.contentSession == sessionID,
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
		res.stillNested = true
		return res
	}
	if s.lifecycle.onFinish != nil {
		s.lifecycle.onFinish(reason)
	}
	s.msgCancel = nil
	s.cancelled = false
	return res
}

// trackContentSession switches the active content session and reports whether
// the message group boundary should be broken (e.g. interleaving parallel forks).
func (s *streamState) trackContentSession(sessionID string) bool {
	if sessionID == s.contentSession {
		return false
	}
	s.contentSession = sessionID
	return true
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

func (s *streamState) trackShellCommand(id string) {
	if s.shellCommands == nil {
		s.shellCommands = make(map[string]bool)
	}
	s.shellCommands[id] = true
}

func (s *streamState) finishShellCommand(id string) bool {
	if !s.shellCommands[id] {
		return false
	}
	delete(s.shellCommands, id)
	return true
}
