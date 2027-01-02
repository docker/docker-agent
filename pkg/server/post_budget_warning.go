package server

import (
	"context"
	"slices"
	"sync"

	"github.com/docker/docker-agent/pkg/runtime"
)

// postRunState belongs to the logical session, not its current runtime.
// The manager's leaf runStateMu protects one logical delivery queue; the
// active run alone attempts delivery, without holding that lock across I/O.
type postRunState struct {
	cancel      context.CancelFunc
	done        chan struct{}
	deleted     chan struct{}
	pending     []*postBudgetWarning
	runtime     *activeRuntimes // Non-nil only during the runtime-owned handoff.
	runtimePOST bool
}

func (s *postRunState) busy() bool {
	return s.cancel != nil || slices.ContainsFunc(s.pending, func(w *postBudgetWarning) bool {
		return w.inFlight()
	})
}

// The caller holds sm.mux to serialize runtime setup, reservation and deletion.
// Startup may block on I/O, so release runStateMu before constructing a runtime.
func (sm *SessionManager) postRunBusy(sessionID string) bool {
	sm.runStateMu.Lock()
	defer sm.runStateMu.Unlock()
	state := sm.postRuns[sessionID]
	return state != nil && state.busy()
}

// The caller holds sm.mux and has checked that no previous run is busy.
func (sm *SessionManager) reservePostRun(sessionID string, cancel context.CancelFunc) *postRunState {
	sm.runStateMu.Lock()
	defer sm.runStateMu.Unlock()
	// Pruning may have removed an idle state during cold startup.
	state := sm.ensurePostRunLocked(sessionID)
	state.cancel = cancel
	state.done = make(chan struct{})
	state.deleted = make(chan struct{})
	return state
}

func (sm *SessionManager) ensurePostRunLocked(sessionID string) *postRunState {
	state := sm.postRuns[sessionID]
	if state == nil {
		state = &postRunState{}
		if sm.postRuns == nil {
			sm.postRuns = make(map[string]*postRunState)
		}
		sm.postRuns[sessionID] = state
	}
	return state
}

func (sm *SessionManager) configurePOSTWarningHandoff(rs *activeRuntimes) {
	if owner, ok := rs.runtime.(interface {
		OnRetainedPOSTBudgetWarning(handler func(*runtime.WarningEvent) bool)
	}); ok {
		owner.OnRetainedPOSTBudgetWarning(func(warning *runtime.WarningEvent) bool {
			return sm.retainPOSTWarning(rs, warning)
		})
	}
}

// Keep a detached warning with its logical session even if its runtime has
// no current attachment. The active owner still uses the runtime handoff.
func (sm *SessionManager) retainPOSTWarning(rs *activeRuntimes, warning *runtime.WarningEvent) bool {
	return sm.retainPOSTWarningFor(warning.BudgetWarningOwner(), rs, warning)
}

// A recalled event is already outside any managed POST, so a nil rs queues
// its POST copy directly to the logical session, not the replaceable runtime.
func (sm *SessionManager) retainPOSTWarningFor(sessionID string, rs *activeRuntimes, warning *runtime.WarningEvent) bool {
	if sessionID == "" {
		return false
	}
	sm.runStateMu.Lock()
	defer sm.runStateMu.Unlock()
	if _, deleted := sm.eventLogReg.deleted.Load(sessionID); deleted {
		return true // Definitive deletion discards the owed delivery.
	}
	state := sm.ensurePostRunLocked(sessionID)
	postOnly := rs == nil || !warning.IsBudgetWarningDirectCopy()
	// Register every managed claim at the same logical-session queue before
	// the producer's runtime buffer can delay it. Active claims still emit
	// their stream marker, which makes the reserved position deliverable.
	waiting := rs != nil && state.runtime == rs && (state.runtimePOST || !postOnly)
	for _, pending := range state.pending {
		if pending.matches(warning) {
			// A second offer is the same reservation, not a new warning.
			if !waiting {
				pending.waitingForStream = false
			}
			return !pending.waitingForStream
		}
	}
	state.pending = append(state.pending, &postBudgetWarning{warning: warning, postOnly: postOnly, waitingForStream: waiting})
	return !waiting
}

func (sm *SessionManager) setPostRunRuntime(state *postRunState, rs *activeRuntimes, post bool) {
	sm.runStateMu.Lock()
	defer sm.runStateMu.Unlock()
	state.runtime = rs
	state.runtimePOST = post
}

// The caller holds sm.mux and has successfully deleted the stored session.
func (sm *SessionManager) deletePostRun(sessionID string) <-chan struct{} {
	sm.runStateMu.Lock()
	// A retired runtime may still have background work after store deletion.
	// IDs are never reused, so it cannot resurrect a pending POST delivery.
	// Mark the authoritative deletion fact before releasing POST ownership.
	// This shared map has its own leaf lock; do not acquire eventLogRegistry.mu
	// or close a log while a runtime callback is waiting on runStateMu.
	sm.eventLogReg.deleted.Store(sessionID, struct{}{})
	var (
		runDone <-chan struct{}
		deleted chan struct{}
		cancel  context.CancelFunc
	)
	if state := sm.postRuns[sessionID]; state != nil {
		if state.cancel != nil {
			runDone, deleted, cancel = state.done, state.deleted, state.cancel
		}
		delete(sm.postRuns, sessionID)
	}
	sm.runStateMu.Unlock()
	if cancel != nil {
		// Detach may already have entered a natural drain. Cancel first,
		// then release the receipt wait, without holding the leaf lock.
		cancel()
		close(deleted)
	}
	return runDone
}

func (sm *SessionManager) finishPostRun(sessionID string, state *postRunState) {
	sm.runStateMu.Lock()
	defer sm.runStateMu.Unlock()
	state.runtime = nil
	state.runtimePOST = false
	close(state.done)
	state.cancel = nil
	if sm.postRuns[sessionID] == state {
		sm.prunePostRunLocked(sessionID, state)
	}
}

// The writer can acknowledge a retained delivery after the run detached.
func (sm *SessionManager) prunePostRun(sessionID string) {
	sm.runStateMu.Lock()
	defer sm.runStateMu.Unlock()
	if state := sm.postRuns[sessionID]; state != nil && state.cancel == nil {
		sm.prunePostRunLocked(sessionID, state)
	}
}

func (sm *SessionManager) prunePostRunLocked(sessionID string, state *postRunState) {
	state.pending = slices.DeleteFunc(state.pending, func(w *postBudgetWarning) bool {
		return w.isAcknowledged()
	})
	if len(state.pending) == 0 {
		delete(sm.postRuns, sessionID)
	}
}

func (s *postRunState) retainBudgetWarning(sm *SessionManager, rs *activeRuntimes, event runtime.Event, postOnly bool) {
	if warning, ok := event.(*runtime.WarningEvent); ok && rs.isPostBudgetWarning(warning) {
		sm.runStateMu.Lock()
		defer sm.runStateMu.Unlock()
		for _, pending := range s.pending {
			if pending.matches(warning) {
				pending.waitingForStream = false
				return
			}
		}
		// Runtimes without the configured warning handoff still enter at
		// their stream boundary.
		s.pending = append(s.pending, &postBudgetWarning{warning: warning, postOnly: postOnly})
	}
}

func (s *postRunState) drainBudgetWarnings(sm *SessionManager, ctx context.Context, rs *activeRuntimes, stream chan<- runtime.Event, postDone <-chan struct{}) bool {
	sm.runStateMu.Lock()
	var pending []*postBudgetWarning
	for _, delivery := range s.pending {
		// An in-process run cannot acknowledge a failed SSE delivery; POST
		// does not replay the independent local copy of a mirror.
		if (postDone == nil && delivery.postOnly) || (postDone != nil && !delivery.postOnly && delivery.warning.IsBudgetWarningLocalCopy()) {
			continue
		}
		if delivery.waitingForStream {
			break // A later retired claim must not overtake this stream marker.
		}
		pending = append(pending, delivery)
	}
	sm.runStateMu.Unlock()
	for _, delivery := range pending {
		if !s.sendQueuedBudgetWarning(sm, ctx, rs, stream, postDone, delivery) {
			return false
		}
	}
	return true
}

func (s *postRunState) sendRunEvent(sm *SessionManager, ctx context.Context, rs *activeRuntimes, stream chan<- runtime.Event, event runtime.Event, postDone <-chan struct{}) bool {
	if warning, ok := event.(*runtime.WarningEvent); ok && rs.isPostBudgetWarning(warning) {
		s.retainBudgetWarning(sm, rs, warning, postDone != nil)
		return s.drainBudgetWarnings(sm, ctx, rs, stream, postDone)
	}
	return sendStreamEvent(ctx, stream, event)
}

// A failed handoff leaves the original queue slot intact; only a successful
// delivery removes this exact warning. No lock is held while waiting for I/O.
func (s *postRunState) sendQueuedBudgetWarning(sm *SessionManager, ctx context.Context, rs *activeRuntimes, stream chan<- runtime.Event, postDone <-chan struct{}, pending *postBudgetWarning) bool {
	if !pending.send(ctx, stream, postDone, rs.done, s.deleted) {
		return false
	}
	sm.runStateMu.Lock()
	defer sm.runStateMu.Unlock()
	s.pending = slices.DeleteFunc(s.pending, func(w *postBudgetWarning) bool { return w == pending })
	return true
}

type postBudgetWarning struct {
	warning          *runtime.WarningEvent
	postOnly         bool // An owed SSE delivery requires a successful write and flush.
	waitingForStream bool // Reserved at claim; cleared by the owning stream marker or its drain.

	// The handler can settle this delivery after its managed run releases
	// the runtime's streaming lock.
	mu           sync.Mutex
	acknowledged bool
	active       <-chan struct{}
}

// Managed and independent local copies may share an ID, but belong to
// different feeds. Unmirrored warnings retain pointer identity.
func (r *postBudgetWarning) matches(warning *runtime.WarningEvent) bool {
	return r.warning == warning ||
		(warning.BudgetWarningID != "" && r.warning.BudgetWarningID == warning.BudgetWarningID &&
			r.warning.IsBudgetWarningLocalCopy() == warning.IsBudgetWarningLocalCopy())
}

// budgetWarningDelivery is private to the HTTP POST transport. Coalescing may
// accept it before the writer has delivered it.
type budgetWarningDelivery struct {
	*runtime.WarningEvent

	ack     chan struct{}
	pending *postBudgetWarning
}

func (r *postBudgetWarning) send(ctx context.Context, stream chan<- runtime.Event, postDone, attachmentDone, deleted <-chan struct{}) bool {
	if r.isAcknowledged() {
		return true
	}
	if postDone == nil {
		return !r.postOnly && sendStreamEvent(ctx, stream, r.warning)
	}
	// A native delivery retried through POST now requires its SSE receipt.
	r.postOnly = true
	if !r.beginAttempt(postDone) {
		return r.isAcknowledged()
	}
	delivery := &budgetWarningDelivery{WarningEvent: r.warning, ack: make(chan struct{}), pending: r}
	select {
	case stream <- delivery:
	case <-ctx.Done():
		r.abortAttempt(postDone)
		return false
	case <-attachmentDone:
		r.abortAttempt(postDone)
		return false
	case <-deleted:
		r.abortAttempt(postDone)
		return false
	}
	// Cancellation alone cannot distinguish a discarded event from a writer
	// still flushing it. An attachment retiring or being deleted may release
	// the run before the old HTTP handler ends.
	select {
	case <-delivery.ack:
	case <-attachmentDone:
	case <-deleted:
	case <-postDone:
	}
	return r.isAcknowledged()
}

func (r *postBudgetWarning) isAcknowledged() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.acknowledged
}

func (r *postBudgetWarning) inFlightLocked() bool {
	if r.acknowledged || r.active == nil {
		return false
	}
	select {
	case <-r.active:
		return false
	default:
		return true
	}
}

func (r *postBudgetWarning) inFlight() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.inFlightLocked()
}

func (r *postBudgetWarning) beginAttempt(done <-chan struct{}) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.acknowledged || r.inFlightLocked() {
		return false
	}
	r.active = done
	return true
}

func (r *postBudgetWarning) abortAttempt(done <-chan struct{}) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.active == done {
		r.active = nil
	}
}

func (r *postBudgetWarning) acknowledge() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.acknowledged = true
}
