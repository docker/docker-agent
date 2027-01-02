package server

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"

	"github.com/docker/docker-agent/pkg/concurrent"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
)

// Attachment lifecycle state machine and lock ordering invariants:
//
// Phase transitions (atomic on attachmentState.phase):
//
//	live ──Detach──▶ closing
//	live ──beginDelete──▶ deleting ──abortDelete(inFlight==0)──▶ live
//	closing ──beginDelete──▶ closingDeleting ──abortDelete(inFlight==0)──▶ closing
//	deleting ──Detach──▶ closingDeleting
//	live, deleting ──markDeleted──▶ deleted ──Detach──▶ deletedClosing
//	closing, closingDeleting ──markDeleted──▶ deletedClosing
//	(deleted and deletedClosing are terminal for deletion; never transition back)
//
// Lock ordering:
//  1. Within one attachment: snapshotBoundary -> streaming -> modelSwitch -> handoffMu (leaf).
//  2. Coordinator mu (SessionManager.mux) may be held during non-blocking TryLock on
//     streaming/modelSwitch and uncontended Lock on an unpublished replacement, never
//     during blocking Lock. finishDetach acquires mu.TryLock -> streaming.TryLock ->
//     modelSwitch.TryLock and releases them in reverse order.
//  3. Across a same-ID replacement chain: replacement.modelSwitch -> prev.modelSwitch.
//  4. deleteInFlight, deleteDone, awaitingDelete, replacedBy are owned by mu.
//     handoffDone is allocated under mu before attach returns and never reassigned.
//  5. eventLogRegistry.mu is a leaf lock (mu -> eventLogRegistry.mu, never the reverse).

type attachmentPhase uint32

const (
	phaseLive attachmentPhase = iota
	phaseClosing
	phaseDeleting
	phaseClosingDeleting
	phaseDeleted
	phaseDeletedClosing
)

func (p attachmentPhase) String() string {
	switch p {
	case phaseLive:
		return "live"
	case phaseClosing:
		return "closing"
	case phaseDeleting:
		return "deleting"
	case phaseClosingDeleting:
		return "closing_deleting"
	case phaseDeleted:
		return "deleted"
	case phaseDeletedClosing:
		return "deleted_closing"
	default:
		return "unknown"
	}
}

type handoffPlan uint8

const (
	handoffNone handoffPlan = iota
	handoffInline
	handoffAsync
	handoffDeleted
)

// attachmentState owns all per-attachment concurrency and lifecycle state.
type attachmentState struct {
	phase atomic.Uint32

	snapshotBoundary sync.Mutex // Separates idle snapshot ownership from live turn state.
	streaming        sync.Mutex // Held while a RunStream is in progress; serialises concurrent requests.
	modelSwitch      sync.Mutex // Serialises model changes with manager-owned session persistence.

	// handoffMu serializes modelSwitch release with a same-ID replacement's
	// TryLock so committed metadata updates are recorded iff a replacement is
	// waiting to drain this attachment.
	handoffMu      sync.Mutex
	handoffWaiting bool
	handoffCommits []func(*session.Session)
	clearedModels  map[string]struct{}

	// Protected by attachmentCoordinator.mu: carry an in-flight DeleteSession
	// outcome across a same-ID replacement chain.
	deleteInFlight int
	deleteDone     chan struct{}
	awaitingDelete <-chan struct{}
	replacedBy     *activeRuntimes

	// drainPending limits a blocked modelSwitch or manager lock to one finishDetach waiter.
	// Idle list/status probes otherwise queue a goroutine per poll.
	drainPending atomic.Bool

	// handoffDone is closed once an asynchronous same-ID handoff has finished.
	// Nil when attach completed the handoff before returning. Set under mu
	// before attach returns and never reassigned.
	handoffDone chan struct{}
}

func (s *attachmentState) currentPhase() attachmentPhase {
	return attachmentPhase(s.phase.Load())
}

func (s *attachmentState) isLive() bool {
	return s.currentPhase() == phaseLive
}

func (s *attachmentState) isClosing() bool {
	p := s.currentPhase()
	return p == phaseClosing || p == phaseClosingDeleting || p == phaseDeletedClosing
}

func (s *attachmentState) isDeleting() bool {
	p := s.currentPhase()
	return p == phaseDeleting || p == phaseClosingDeleting || p == phaseDeleted || p == phaseDeletedClosing
}

func (s *attachmentState) isDeleted() bool {
	p := s.currentPhase()
	return p == phaseDeleted || p == phaseDeletedClosing
}

func (s *attachmentState) markClosing() bool {
	for {
		cur := attachmentPhase(s.phase.Load())
		var next attachmentPhase
		switch cur {
		case phaseLive:
			next = phaseClosing
		case phaseDeleting:
			next = phaseClosingDeleting
		case phaseDeleted:
			next = phaseDeletedClosing
		default:
			return false
		}
		if s.phase.CompareAndSwap(uint32(cur), uint32(next)) {
			return true
		}
	}
}

func (s *attachmentState) beginDelete() {
	for {
		cur := attachmentPhase(s.phase.Load())
		var next attachmentPhase
		switch cur {
		case phaseLive:
			next = phaseDeleting
		case phaseClosing:
			next = phaseClosingDeleting
		default:
			return
		}
		if s.phase.CompareAndSwap(uint32(cur), uint32(next)) {
			return
		}
	}
}

func (s *attachmentState) abortDelete() {
	for {
		cur := attachmentPhase(s.phase.Load())
		var next attachmentPhase
		switch cur {
		case phaseDeleting:
			next = phaseLive
		case phaseClosingDeleting:
			next = phaseClosing
		default:
			return
		}
		if s.phase.CompareAndSwap(uint32(cur), uint32(next)) {
			return
		}
	}
}

func (s *attachmentState) markDeleted() {
	for {
		cur := attachmentPhase(s.phase.Load())
		var next attachmentPhase
		switch cur {
		case phaseLive, phaseDeleting:
			next = phaseDeleted
		case phaseClosing, phaseClosingDeleting:
			next = phaseDeletedClosing
		default:
			return
		}
		if s.phase.CompareAndSwap(uint32(cur), uint32(next)) {
			return
		}
	}
}

func (s *attachmentState) beginDeleteLocked() {
	s.beginDelete()
	s.deleteInFlight++
	if s.deleteDone == nil {
		s.deleteDone = make(chan struct{})
	}
}

func (s *attachmentState) completeDeleteLocked() {
	s.deleteInFlight--
	if s.deleteDone != nil {
		close(s.deleteDone)
		s.deleteDone = nil
	}
}

func (s *attachmentState) pendingDeleteChanLocked() <-chan struct{} {
	if s.deleteDone != nil {
		return s.deleteDone
	}
	return s.awaitingDelete
}

func (s *attachmentState) waitHandoff() {
	if s.handoffDone != nil {
		<-s.handoffDone
	}
}

func (s *attachmentState) tryAcquireStream() bool {
	return s.streaming.TryLock()
}

func (s *attachmentState) acquireStreamAfterHandoff() {
	s.waitHandoff()
	s.streaming.Lock()
}

// probeStreamIdle reports whether no stream currently holds streaming without
// triggering detach cleanup. Used for already-deleted runtimes in WaitStopped
// and awaitStreamIdle.
func (s *attachmentState) probeStreamIdle() bool {
	if !s.streaming.TryLock() {
		return false
	}
	s.streaming.Unlock()
	return true
}

func (s *attachmentState) tryAcquireStreamAtSnapshotBoundary() bool {
	s.snapshotBoundary.Lock()
	defer s.snapshotBoundary.Unlock()
	return s.streaming.TryLock()
}

func (s *attachmentState) setHandoffWaiting() {
	s.handoffMu.Lock()
	defer s.handoffMu.Unlock()
	s.handoffWaiting = true
}

func (s *attachmentState) drainHandoffState() ([]func(*session.Session), map[string]struct{}) {
	s.handoffMu.Lock()
	defer s.handoffMu.Unlock()
	commits := s.handoffCommits
	s.handoffCommits = nil
	cleared := s.clearedModels
	s.clearedModels = nil
	return commits, cleared
}

// unlockModelSwitch releases modelSwitch and, if a same-ID replacement is
// waiting to drain this attachment, records committed metadata updates so the
// replacement's session inherits them before its own writes persist.
func (s *attachmentState) unlockModelSwitch(commits ...func(*session.Session)) {
	s.handoffMu.Lock()
	defer s.handoffMu.Unlock()
	if s.handoffWaiting {
		for _, fn := range commits {
			if fn != nil {
				s.handoffCommits = append(s.handoffCommits, fn)
			}
		}
	}
	s.modelSwitch.Unlock()
}

// withMetadataLock acquires modelSwitch, runs fn, and releases modelSwitch
// while recording the returned commit callback if a same-ID replacement is
// waiting to drain this attachment.
func (s *attachmentState) withMetadataLock(fn func() func(*session.Session)) {
	s.modelSwitch.Lock()
	var commit func(*session.Session)
	defer func() { s.unlockModelSwitch(commit) }()
	commit = fn()
}

// withMetadataRead acquires modelSwitch for a read-only critical section.
func (s *attachmentState) withMetadataRead(fn func()) {
	s.modelSwitch.Lock()
	defer s.modelSwitch.Unlock()
	fn()
}

// recordClearedModel remembers that agent's model override was explicitly
// cleared on this attachment so a same-ID replacement sharing the same
// *session.Session still clears the override on its prebuilt runtime.
func (s *attachmentState) recordClearedModel(agent string) {
	if agent == "" {
		return
	}
	s.handoffMu.Lock()
	defer s.handoffMu.Unlock()
	if s.clearedModels == nil {
		s.clearedModels = make(map[string]struct{})
	}
	s.clearedModels[agent] = struct{}{}
}

type attachmentHooks struct {
	registerRecall     func(sessionID string, rt runtime.Runtime)
	hasActiveTitleJob  func(sessionID string, rs *activeRuntimes) bool
	cancelTitleJob     func(sessionID string, rs *activeRuntimes)
	detachResources    func(sessionID string)
	dropResources      func(sessionID string)
	markReady          func()
	onDetachDrain      func()
	onDetachDeleteSkip func()
}

// attachmentCoordinator owns cross-attachment lifecycle transitions: attach,
// same-ID replacement handoff, detach draining, and delete propagation.
type attachmentCoordinator struct {
	mu       *sync.Mutex
	sessions *concurrent.Map[string, *activeRuntimes]
	hooks    attachmentHooks
}

func newAttachmentCoordinator(mu *sync.Mutex, sessions *concurrent.Map[string, *activeRuntimes], hooks attachmentHooks) *attachmentCoordinator {
	return &attachmentCoordinator{
		mu:       mu,
		sessions: sessions,
		hooks:    hooks,
	}
}

func (c *attachmentCoordinator) attach(
	ctx context.Context,
	sessionID string,
	rt runtime.Runtime,
	sess *session.Session,
	from *RuntimeAttachment,
) *RuntimeAttachment {
	ctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	rs := &activeRuntimes{
		runtime: rt,
		done:    ctx.Done(),
		cancel:  cancel,
		session: sess,
	}
	if from != nil {
		c.holdStreamUntilReleased(sessionID, rs, from)
	}

	// Serialise registration with Detach/finishDetach and DeleteSession: a
	// detach or delete for a previous attachment must observe either the old
	// entry or this one, never a half-swapped state.
	//
	// A metadata write or DeleteSession that started on the previous attachment
	// may still be in flight. This attachment's modelSwitch stays held until it
	// finishes: if the previous attachment committed metadata, those fields are
	// applied to this session before replacement writes persist; if it was
	// deleted, this replacement is torn down and queued writes are rejected.
	// Only this session ID waits. An in-flight write is drained in the
	// background; a write that already finished is inherited before return.
	c.mu.Lock()
	prev, replaced := c.sessions.Load(sessionID)
	if replaced && prev.state.isDeleted() {
		rs.state.markDeleted()
		cancel()
		c.mu.Unlock()
		return &RuntimeAttachment{coord: c, sessionID: sessionID, rs: rs}
	}
	rs.state.modelSwitch.Lock()
	if replaced {
		// Ask for commits before rs is published: a write on prev may release
		// modelSwitch at any point from here on.
		prev.state.setHandoffWaiting()
	}
	c.sessions.Store(sessionID, rs)
	if c.hooks.registerRecall != nil {
		c.hooks.registerRecall(sessionID, rt)
	}

	plan := handoffNone
	var deleteWait <-chan struct{}
	var inheritedBefore map[string]string
	if replaced {
		deleteWait = prev.state.pendingDeleteChanLocked()
		switch {
		case deleteWait != nil:
			prev.state.replacedBy = rs
			rs.state.awaitingDelete = deleteWait
			plan = handoffAsync
		case prev.state.modelSwitch.TryLock():
			switch {
			case prev.state.isDeleted() || rs.state.isDeleted():
				prev.state.modelSwitch.Unlock()
				c.clearDeletedReplacementLocked(sessionID, rs)
				plan = handoffDeleted
			case c.hooks.hasActiveTitleJob != nil && c.hooks.hasActiveTitleJob(sessionID, prev):
				// Drain prev's title job asynchronously so attach never blocks
				// mu or the caller on title-store I/O.
				prev.state.modelSwitch.Unlock()
				plan = handoffAsync
			default:
				// The lock is free, so a write that committed before
				// handoffWaiting is already on prev.session. Inherit it
				// before returning: an idle replacement must detach inline.
				inheritedBefore = snapshotHandoff(prev, rs)
				prev.state.modelSwitch.Unlock()
				plan = handoffInline
			}
		default:
			plan = handoffAsync
		}
	}

	switch plan {
	case handoffNone, handoffDeleted:
		rs.state.modelSwitch.Unlock()
	case handoffAsync:
		rs.state.handoffDone = make(chan struct{})
	}
	c.mu.Unlock()

	switch plan {
	case handoffInline:
		// Model apply can do provider work; do it without mu, but before
		// return so a run cannot observe the previous provider.
		applyInheritedModels(context.WithoutCancel(ctx), sessionID, rs, inheritedBefore)
		rs.state.unlockModelSwitch()
	case handoffAsync:
		go c.drainReplacedAttachment(context.WithoutCancel(ctx), sessionID, prev, rs, deleteWait)
	}
	if c.hooks.markReady != nil {
		c.hooks.markReady()
	}
	return &RuntimeAttachment{coord: c, sessionID: sessionID, rs: rs}
}

// holdStreamUntilReleased keeps the unpublished rs busy while prev's stream is.
func (c *attachmentCoordinator) holdStreamUntilReleased(sessionID string, rs *activeRuntimes, prev *RuntimeAttachment) {
	if prev.rs.state.streaming.TryLock() {
		prev.Unlock()
		return
	}
	rs.state.streaming.Lock()
	go func() {
		prev.rs.state.streaming.Lock()
		prev.Unlock()
		c.releaseStream(sessionID, rs)
	}()
}

// drainReplacedAttachment waits for any in-flight DeleteSession or metadata
// write on prev before releasing rs.state.modelSwitch. If prev was deleted, rs
// is torn down so queued writes fail with ErrSessionNotRunning instead of
// upserting the deleted row back. Otherwise the replacement inherits prev's
// committed metadata, including a write that finished before handoffWaiting
// was set and so never landed in handoffCommits, and applies the resulting
// model to the replacement runtime before a run can start.
func (c *attachmentCoordinator) drainReplacedAttachment(ctx context.Context, sessionID string, prev, rs *activeRuntimes, deleteWait <-chan struct{}) {
	defer close(rs.state.handoffDone)
	if deleteWait != nil {
		<-deleteWait
		if prev.state.isDeleted() || rs.state.isDeleted() {
			c.tearDownDeletedReplacement(sessionID, rs)
			rs.state.unlockModelSwitch()
			return
		}
	}

	c.handoffReplacement(ctx, sessionID, prev, rs)
	rs.state.unlockModelSwitch()
}

// handoffReplacement copies prev's committed metadata onto the replacement and
// applies the resulting model overrides to its runtime. Caller holds rs.state.modelSwitch.
func (c *attachmentCoordinator) handoffReplacement(ctx context.Context, sessionID string, prev, rs *activeRuntimes) {
	if prev == nil || rs == nil {
		return
	}
	prev.state.modelSwitch.Lock()
	if c.hooks.cancelTitleJob != nil {
		c.hooks.cancelTitleJob(sessionID, prev)
	}
	if prev.state.isDeleted() || rs.state.isDeleted() {
		prev.state.modelSwitch.Unlock()
		c.tearDownDeletedReplacement(sessionID, rs)
		return
	}
	before := snapshotHandoff(prev, rs)
	prev.state.modelSwitch.Unlock()
	applyInheritedModels(ctx, sessionID, rs, before)
}

// snapshotHandoff moves prev's committed metadata onto rs. Caller holds prev.state.modelSwitch.
func snapshotHandoff(prev, rs *activeRuntimes) map[string]string {
	commits, cleared := prev.state.drainHandoffState()

	// A later replacement may have been built before the clear too, so the
	// markers travel down the chain.
	for agent := range cleared {
		rs.state.recordClearedModel(agent)
	}

	if rs.session == nil || prev.session == nil {
		return nil
	}
	before, _ := rs.session.ModelStateSnapshot()
	if len(cleared) > 0 {
		if before == nil {
			before = make(map[string]string, len(cleared))
		}
		for agent := range cleared {
			if _, ok := before[agent]; !ok {
				before[agent] = ""
			}
		}
	}
	if rs.session == prev.session {
		return before
	}
	// A write that committed before handoffWaiting was set never landed in
	// commits, but it is already on prev.session. Copy that snapshot, then
	// overlay recorded commits so a chained replacement still sees them.
	rs.session.InheritPersistedMetadata(prev.session)
	for _, apply := range commits {
		if apply != nil {
			apply(rs.session)
		}
	}
	return before
}

// applyInheritedModels pushes the replacement session's model onto its runtime
// before a run can observe the previous provider. Clears drop overrides the
// stale clone still had. Failures are logged: a stored override that no longer
// resolves must not wedge the handoff.
func applyInheritedModels(ctx context.Context, sessionID string, rs *activeRuntimes, before map[string]string) {
	if rs == nil || rs.runtime == nil || rs.session == nil {
		return
	}
	ms, ok := rs.runtime.(runtime.ModelSwitcher)
	if !ok || !ms.SupportsModelSwitching() {
		return
	}
	after, _ := rs.session.ModelStateSnapshot()
	for agent, model := range after {
		if err := ms.SetAgentModel(ctx, agent, model); err != nil {
			slog.WarnContext(ctx, "Failed to apply inherited model override",
				"session_id", sessionID, "agent", agent, "model", model, "error", err)
		}
	}
	for agent := range before {
		if _, ok := after[agent]; ok {
			continue
		}
		if err := ms.SetAgentModel(ctx, agent, ""); err != nil {
			slog.WarnContext(ctx, "Failed to clear inherited model override",
				"session_id", sessionID, "agent", agent, "error", err)
		}
	}
}

func (c *attachmentCoordinator) tearDownDeletedReplacement(sessionID string, rs *activeRuntimes) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.clearDeletedReplacementLocked(sessionID, rs)
}

// clearDeletedReplacementLocked marks a same-ID replacement deleted and drops
// its manager registrations if it is still current. Caller holds c.mu.
func (c *attachmentCoordinator) clearDeletedReplacementLocked(sessionID string, rs *activeRuntimes) {
	rs.state.markDeleted()
	if rs.cancel != nil {
		rs.cancel()
	}
	if setter, ok := rs.runtime.(recallHandlerSetter); ok {
		setter.SetRecallHandler(nil)
	}
	if current, ok := c.sessions.Load(sessionID); ok && current == rs {
		c.sessions.Delete(sessionID)
		if c.hooks.dropResources != nil {
			c.hooks.dropResources(sessionID)
		}
	}
}

func (c *attachmentCoordinator) tearDownReplacementChainLocked(sessionID string, rs *activeRuntimes) {
	for r := rs.state.replacedBy; r != nil; {
		next := r.state.replacedBy
		r.state.replacedBy = nil
		r.state.awaitingDelete = nil
		c.clearDeletedReplacementLocked(sessionID, r)
		r = next
	}
	rs.state.replacedBy = nil
	rs.state.awaitingDelete = nil
}

func (c *attachmentCoordinator) detach(sessionID string, rs *activeRuntimes) {
	c.mu.Lock()
	if current, ok := c.sessions.Load(sessionID); !ok || current != rs {
		c.mu.Unlock()
		return // stale cleanup: the ID now belongs to a replacement attachment.
	}
	if !rs.state.markClosing() {
		c.mu.Unlock()
		return // an earlier Detach is already waiting for the stream to stop, or the session is deleted.
	}
	if rs.cancel != nil {
		rs.cancel()
	}
	if setter, ok := rs.runtime.(recallHandlerSetter); ok {
		setter.SetRecallHandler(nil)
	}
	if c.hooks.detachResources != nil {
		c.hooks.detachResources(sessionID)
	}
	c.mu.Unlock()

	if c.hooks.cancelTitleJob != nil {
		c.hooks.cancelTitleJob(sessionID, rs)
	}

	// With no stream in progress the attachment is gone right away; otherwise the
	// stream's Unlock finishes the detach once the guard is released.
	c.finishDetach(sessionID, rs)
}

// finishDetach drops a closing attachment's sessions entry once its streaming
// guard is released. The identity check keeps a late finish for a replaced
// attachment from deleting its replacement.
//
// finishDetach only ever completes a teardown opportunistically and never
// blocks: it uses TryLock because the guard may be held by a live stream, and
// it is the guard's release that has to call back here. Every holder of
// rs.state.streaming therefore releases it through RuntimeAttachment.Unlock or
// attachmentCoordinator.releaseStream, which invoke finishDetach after Unlock;
// a plain streaming.Unlock would drop the guard without retrying and could leak
// a closed attachment in GET /api/sessions?active=true forever (#4909 review).
// This matters for non-stream holders too: an idle GetSessionSnapshot/
// GetActiveSessions/GetSessionStatus probe or an AddMessage/UpdateMessage busy
// check acquires the same guard for a moment, so a detach that lands during one
// of those probes must be finished by the probe's release.
func (c *attachmentCoordinator) finishDetach(sessionID string, rs *activeRuntimes) {
	if !rs.state.isClosing() || rs.state.isDeleted() {
		return
	}
	// Never queue unrelated manager work ahead of EOF. Admission and
	// teardown use the same non-blocking lock order.
	if !c.mu.TryLock() {
		c.deferFinishDetach(sessionID, rs, c.mu)
		return
	}
	if !rs.state.streaming.TryLock() {
		c.mu.Unlock()
		return // a stream is still running; its release calls finishDetach again.
	}
	if !rs.state.modelSwitch.TryLock() {
		rs.state.streaming.Unlock()
		c.mu.Unlock()
		c.deferFinishDetach(sessionID, rs, &rs.state.modelSwitch)
		return
	}
	skippedForDelete := false
	if current, ok := c.sessions.Load(sessionID); ok && current == rs {
		if rs.state.deleteInFlight == 0 {
			c.sessions.Delete(sessionID)
		} else {
			skippedForDelete = true
		}
	}
	rs.state.modelSwitch.Unlock()
	rs.state.streaming.Unlock()
	c.mu.Unlock()
	if skippedForDelete && c.hooks.onDetachDeleteSkip != nil {
		c.hooks.onDetachDeleteSkip()
	}
}

// Wait for a contended lock without holding the stream or metadata guard.
// A later release retries teardown if another holder acquires either guard.
func (c *attachmentCoordinator) deferFinishDetach(sessionID string, rs *activeRuntimes, lock *sync.Mutex) {
	if !rs.state.drainPending.CompareAndSwap(false, true) {
		return
	}
	if lock == &rs.state.modelSwitch && c.hooks.onDetachDrain != nil {
		c.hooks.onDetachDrain()
	}
	go func() {
		lock.Lock()
		lock.Unlock() //nolint:gocritic,staticcheck // empty critical section: drain only
		rs.state.drainPending.Store(false)
		c.finishDetach(sessionID, rs)
	}()
}

// loadForAdmissionLocked completes an idle closing attachment before deciding
// whether a normal request needs a new runtime or the stored-session path.
// The manager lock already serializes replacement and teardown.
func (c *attachmentCoordinator) loadForAdmissionLocked(sessionID string) (*activeRuntimes, bool) {
	rs, ok := c.sessions.Load(sessionID)
	if ok && c.lockIdleClosing(sessionID, rs) {
		retired := rs.state.currentPhase() == phaseClosing && rs.state.deleteInFlight == 0
		if retired {
			c.sessions.Delete(sessionID)
		}
		rs.state.modelSwitch.Unlock()
		rs.state.streaming.Unlock()
		if retired {
			return nil, false
		}
	}
	return rs, ok
}

// Try both existing guards without waiting for unrelated manager work.
// Only a fully drained ordinary closing attachment is retired from live views.
func (c *attachmentCoordinator) lockIdleClosing(sessionID string, rs *activeRuntimes) bool {
	s := &rs.state
	if s.currentPhase() != phaseClosing || !s.streaming.TryLock() {
		return false
	}
	if !s.modelSwitch.TryLock() {
		s.streaming.Unlock()
		c.deferFinishDetach(sessionID, rs, &s.modelSwitch)
		return false
	}
	return true
}

// loadForView omits only an ordinary attachment whose teardown guards have
// both drained, even when its map removal is waiting on unrelated work.
func (c *attachmentCoordinator) loadForView(sessionID string) (*activeRuntimes, bool) {
	rs, ok := c.sessions.Load(sessionID)
	if ok && c.retiredFromView(sessionID, rs) {
		return nil, false
	}
	return rs, ok
}

func (c *attachmentCoordinator) retiredFromView(sessionID string, rs *activeRuntimes) bool {
	if !c.lockIdleClosing(sessionID, rs) {
		return false
	}
	retired := rs.state.currentPhase() == phaseClosing
	rs.state.modelSwitch.Unlock()
	c.releaseStream(sessionID, rs)
	return retired
}

// releaseStream releases the attachment's stream guard and completes a pending
// detach once the stream has stopped.
func (c *attachmentCoordinator) releaseStream(sessionID string, rs *activeRuntimes) {
	rs.state.streaming.Unlock()
	c.finishDetach(sessionID, rs)
}

// isStreaming probes whether rs currently has an active stream. When idle, the
// probe releases through releaseStream so a concurrent detach is completed.
func (c *attachmentCoordinator) isStreaming(sessionID string, rs *activeRuntimes) bool {
	if !rs.state.streaming.TryLock() {
		return true
	}
	c.releaseStream(sessionID, rs)
	return false
}

// withSnapshotRead holds snapshotBoundary, opportunistically acquires streaming
// to keep an idle turn stable, and holds modelSwitch while fn copies snapshot
// state. Locks are released in reverse order (modelSwitch -> streaming ->
// snapshotBoundary), completing any pending detach on streaming release.
func (c *attachmentCoordinator) withSnapshotRead(sessionID string, rs *activeRuntimes, fn func(streaming bool)) {
	rs.state.snapshotBoundary.Lock()
	defer rs.state.snapshotBoundary.Unlock()
	streaming := false
	if rs.state.streaming.TryLock() {
		// Release through releaseStream: this probe is not a stream (there is
		// no later Unlock from a stream goroutine), so if the tab was detached
		// while the snapshot held the guard, this release is the only chance
		// to finish the teardown (#4909 review).
		defer c.releaseStream(sessionID, rs)
	} else {
		streaming = true
	}
	rs.state.modelSwitch.Lock()
	defer rs.state.modelSwitch.Unlock()
	fn(streaming)
}

func (c *attachmentCoordinator) isActive(sessionID string, rs *activeRuntimes) bool {
	if !rs.state.isLive() {
		return false
	}
	active, ok := c.sessions.Load(sessionID)
	return ok && active == rs
}

// ifLiveOwner runs fn under c.mu iff rs is still the live registered attachment
// for sessionID.
func (c *attachmentCoordinator) ifLiveOwner(sessionID string, rs *activeRuntimes, fn func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	current, ok := c.sessions.Load(sessionID)
	if ok && current == rs && rs.state.isLive() {
		fn()
	}
}

func (c *attachmentCoordinator) persistIfLive(sessionID string, rs *activeRuntimes, persist func() error, committed func(*session.Session)) (bool, error) {
	rs.state.waitHandoff()
	var (
		ran bool
		err error
	)
	rs.state.withMetadataLock(func() func(*session.Session) {
		if rs.state.isDeleted() || !c.isActive(sessionID, rs) {
			return nil
		}
		ran = true
		if err = persist(); err != nil {
			return nil
		}
		return committed
	})
	return ran, err
}

// deleteTransaction tracks an in-flight DeleteSession on an active attachment,
// encapsulating modelSwitch serialization, store-delete failure rollback
// (including selective replacement-chain unlinking), and teardown propagation.
type deleteTransaction struct {
	coord     *attachmentCoordinator
	sessionID string
	rs        *activeRuntimes
}

// beginDeleteLocked starts a deleteTransaction for sessionID if an active
// attachment is registered. Caller holds c.mu.
func (c *attachmentCoordinator) beginDeleteLocked(sessionID string) (*deleteTransaction, bool) {
	rs, active := c.sessions.Load(sessionID)
	if !active {
		return nil, false
	}
	rs.state.beginDeleteLocked()
	return &deleteTransaction{
		coord:     c,
		sessionID: sessionID,
		rs:        rs,
	}, true
}

func (tx *deleteTransaction) execute(
	deleteStore func() error,
	afterStoreDelete func(),
	finishLocked func(rs *activeRuntimes),
) error {
	rs := tx.rs
	rs.state.modelSwitch.Lock()
	if err := deleteStore(); err != nil {
		rs.state.modelSwitch.Unlock()
		tx.coord.mu.Lock()
		tx.abortLocked()
		tx.coord.mu.Unlock()
		tx.coord.finishDetach(tx.sessionID, rs)
		return err
	}
	rs.state.markDeleted()
	rs.state.modelSwitch.Unlock()
	if afterStoreDelete != nil {
		afterStoreDelete()
	}

	tx.coord.mu.Lock()
	defer tx.coord.mu.Unlock()
	tx.coord.tearDownReplacementChainLocked(tx.sessionID, rs)
	if finishLocked != nil {
		finishLocked(rs)
	}
	rs.state.completeDeleteLocked()
	return nil
}

func (tx *deleteTransaction) abortLocked() {
	rs := tx.rs
	rs.state.deleteInFlight--
	if rs.state.deleteInFlight == 0 {
		if !rs.state.isDeleted() {
			rs.state.abortDelete()
			ch := rs.state.deleteDone
			for r := rs; r != nil; {
				next := r.state.replacedBy
				if next == nil || next.state.awaitingDelete != ch {
					break
				}
				r.state.replacedBy = nil
				next.state.awaitingDelete = nil
				r = next
			}
		}
		if rs.state.deleteDone != nil {
			close(rs.state.deleteDone)
			rs.state.deleteDone = nil
		}
	}
}

// RuntimeAttachment is the handle returned by [SessionManager.AttachRuntime]. It
// is the [sync.Locker] callers hold for the duration of every direct RunStream
// call (#3590), and it identifies the attachment for
// [RuntimeAttachment.Detach], so a cleanup that races a same-ID replacement can
// only ever tear down the attachment it owns.
type RuntimeAttachment struct {
	sm        *SessionManager
	coord     *attachmentCoordinator
	sessionID string
	rs        *activeRuntimes
}

// Lock implements [sync.Locker] on the attachment's stream guard.
//
// On a same-ID replacement it first waits for the handoff from the previous
// attachment, so a direct run cannot start on the model that attachment was
// still changing.
func (a *RuntimeAttachment) Lock() {
	a.rs.state.acquireStreamAfterHandoff()
}

// Deleted reports whether the attachment was torn down by a session deletion
// (directly or inherited from a replaced attachment's in-flight DeleteSession).
func (a *RuntimeAttachment) Deleted() bool {
	return a.rs.state.isDeleted()
}

// PersistIfLive runs persist unless the session has been deleted or the
// attachment detached (a same-ID replacement may own, or have deleted, the
// session by then), holding the attachment's metadata lock so a concurrent
// DeleteSession either waits for the write or is observed before it. It reports
// whether persist ran; committed is carried to a same-ID replacement when
// persist succeeds.
func (a *RuntimeAttachment) PersistIfLive(persist func() error, committed func(*session.Session)) (bool, error) {
	return a.coord.persistIfLive(a.sessionID, a.rs, persist, committed)
}

// Unlock releases the attachment's stream guard. When the attachment was
// detached while its stream was still running, this is where the manager can
// finally drop the registration: the #3590 busy guard is no longer needed once
// the stream has stopped.
func (a *RuntimeAttachment) Unlock() {
	a.coord.releaseStream(a.sessionID, a.rs)
}

// Detach releases this attachment: the attach context is cancelled, the recall
// handler and the follow-up injector/key cache are unregistered, and the event
// log is torn down, while the persisted session and its history are left alone.
// It is idempotent.
//
// Detach is scoped to the attachment it is called on. A same-ID
// [SessionManager.AttachRuntime] replaces the registration, so a stale cleanup
// for the old attachment must not touch the replacement: Detach no-ops unless
// this attachment is still the one registered for the session ID.
//
// The runtimeSessions entry is not dropped until the attachment's stream has
// stopped. AddMessage and UpdateMessage take their #3590 busy decision from that
// entry, so deleting it while the old stream still holds the guard would let a
// REST edit interleave with the very stream it has to be rejected against (an
// HTTP-started stream is not stopped by canceling the attach context: RunSession
// uses the request context). Until teardown the entry is marked closing, which
// also makes the owning run reject new work (see attachmentCoordinator.isActive).
func (a *RuntimeAttachment) Detach() {
	a.coord.detach(a.sessionID, a.rs)
}

// RegisterEventSource is [SessionManager.RegisterEventSource] scoped to this
// attachment: it is a no-op once the attachment has been detached or replaced
// by a same-ID [SessionManager.AttachRuntime], so a late registration from a
// closed view can neither recreate state for a detached session nor overwrite
// the registration of its replacement.
func (a *RuntimeAttachment) RegisterEventSource(src EventSource) {
	a.registerEventSource(src)
}

// RegisterEventSourceAndWait waits for a registered local subscriber to be
// ready, or for the attachment to retire. The existing asynchronous
// RegisterEventSource contract is unchanged.
func (a *RuntimeAttachment) RegisterEventSourceAndWait(src EventSource, ready <-chan struct{}) {
	if a.registerEventSource(src) {
		select {
		case <-ready:
		case <-a.rs.done:
		}
	}
}

func (a *RuntimeAttachment) registerEventSource(src EventSource) bool {
	var registered bool
	a.coord.ifLiveOwner(a.sessionID, a.rs, func() {
		// A just-retired App subscription can still have a queued event. Only
		// write a locally produced budget notification to its logical owner;
		// a foreground child's event SessionID need not be that owner ID.
		registered = a.sm.registerEventSource(a.sessionID, func(ctx context.Context, send func(any)) {
			src(ctx, func(event any) {
				if warning, ok := event.(*runtime.WarningEvent); ok && warning.IsBudgetWarning() && warning.BudgetWarningOwner() != a.sessionID {
					warning.RejectAppBudgetWarning()
					return
				}
				send(event)
			})
		})
		if registered {
			// Retain the independent POST copy of detached App warnings.
			if mirror, ok := a.rs.runtime.(interface{ SetBackgroundBudgetWarningMirroring(enabled bool) }); ok {
				mirror.SetBackgroundBudgetWarningMirroring(true)
			}
		}
	})
	return registered
}

// RegisterFollowUpInjector is [SessionManager.RegisterFollowUpInjector] scoped
// to this attachment, like [RuntimeAttachment.RegisterEventSource].
func (a *RuntimeAttachment) RegisterFollowUpInjector(fn FollowUpInjector) {
	a.coord.ifLiveOwner(a.sessionID, a.rs, func() {
		a.sm.RegisterFollowUpInjector(a.sessionID, fn)
	})
}

// RegisterRecallInjector is [SessionManager.RegisterRecallInjector] scoped
// to this attachment, like [RuntimeAttachment.RegisterFollowUpInjector].
func (a *RuntimeAttachment) RegisterRecallInjector(fn RecallInjector) {
	a.coord.ifLiveOwner(a.sessionID, a.rs, func() {
		a.sm.RegisterRecallInjector(a.sessionID, fn)
	})
}
