package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/docker/docker-agent/pkg/api"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/concurrent"
	"github.com/docker/docker-agent/pkg/config"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/config/legacy"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/runtime/eventmerge"
	"github.com/docker/docker-agent/pkg/runtime/modelcatalog"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/sessiontitle"
	"github.com/docker/docker-agent/pkg/team"
	"github.com/docker/docker-agent/pkg/teamloader"
	loaderdefaults "github.com/docker/docker-agent/pkg/teamloader/defaults"
	"github.com/docker/docker-agent/pkg/tools"
	"github.com/docker/docker-agent/pkg/version"
)

type activeRuntimes struct {
	mcpApps bool
	runtime runtime.Runtime
	// team is the team the server built for this runtime (RunSession), stopped on deletion.
	// Nil for attached runtimes: their embedder owns the team.
	team     *team.Team
	done     <-chan struct{} // Closed when the session is deleted/detached. Nil for sessions without lifetime tracking.
	cancel   context.CancelFunc
	session  *session.Session        // The actual session object used by the runtime
	titleGen *sessiontitle.Generator // Title generator (includes fallback models)

	snapshotBoundary sync.Mutex // Separates idle snapshot ownership from live turn state.
	streaming        sync.Mutex // Held while a RunStream is in progress; serialises concurrent requests
	modelSwitch      sync.Mutex // Serialises model changes with manager-owned session persistence
	titleMu          sync.Mutex // Guards in-flight automatic title job state
	titleJobID       uint64
	titleJobCancel   context.CancelFunc
	titleJobInitial  bool
	deleting         atomic.Bool // Set before deletion waits for an in-flight model transaction
	deleted          atomic.Bool // Set once DeleteSession removes the store row; never cleared
	closing          atomic.Bool // Set when the owning view detached; the entry stays registered until the stream releases streaming (see RuntimeAttachment.Detach).

	// handoffMu serializes modelSwitch release with a same-ID replacement's
	// TryLock so committed metadata updates are recorded iff a replacement is
	// waiting to drain this attachment.
	handoffMu      sync.Mutex
	handoffWaiting bool
	handoffCommits []func(*session.Session)
	clearedModels  map[string]struct{}

	// Protected by SessionManager.mux: carry an in-flight DeleteSession outcome
	// across a same-ID replacement chain.
	deleteInFlight int
	deleteDone     chan struct{}
	awaitingDelete <-chan struct{}
	replacedBy     *activeRuntimes

	// drainPending limits a blocked modelSwitch to one finishDetach waiter.
	// Idle list/status probes otherwise queue a goroutine per poll.
	drainPending atomic.Bool

	// handoffDone is closed once an asynchronous same-ID handoff has finished.
	// Nil when AttachRuntime completed the handoff before returning. Set
	// before AttachRuntime returns and never reassigned.
	handoffDone chan struct{}
}

// unlockModelSwitch releases modelSwitch and, if a same-ID replacement is
// waiting to drain this attachment, records committed metadata updates so the
// replacement's session inherits them before its own writes persist.
func (rs *activeRuntimes) unlockModelSwitch(commits ...func(*session.Session)) {
	rs.handoffMu.Lock()
	defer rs.handoffMu.Unlock()
	if rs.handoffWaiting {
		for _, fn := range commits {
			if fn != nil {
				rs.handoffCommits = append(rs.handoffCommits, fn)
			}
		}
	}
	rs.modelSwitch.Unlock()
}

// recordClearedModel remembers that agent's model override was explicitly
// cleared on this attachment so a same-ID replacement sharing the same
// *session.Session still clears the override on its prebuilt runtime.
func (rs *activeRuntimes) recordClearedModel(agent string) {
	if agent == "" {
		return
	}
	rs.handoffMu.Lock()
	defer rs.handoffMu.Unlock()
	if rs.clearedModels == nil {
		rs.clearedModels = make(map[string]struct{})
	}
	rs.clearedModels[agent] = struct{}{}
}

func (rs *activeRuntimes) startTitleJob(parentCtx context.Context, isInitial bool) (context.Context, uint64, bool) {
	rs.titleMu.Lock()
	defer rs.titleMu.Unlock()
	if rs.titleJobCancel != nil {
		return nil, 0, false
	}
	rs.titleJobID++
	jobCtx, cancel := context.WithCancel(parentCtx)
	rs.titleJobCancel = cancel
	rs.titleJobInitial = isInitial
	return jobCtx, rs.titleJobID, true
}

func (rs *activeRuntimes) finishTitleJob(jobID uint64) {
	rs.titleMu.Lock()
	defer rs.titleMu.Unlock()
	if rs.titleJobID == jobID {
		rs.titleJobCancel = nil
		rs.titleJobInitial = false
	}
}

func (rs *activeRuntimes) cancelTitleJob() {
	rs.titleMu.Lock()
	cancel := rs.titleJobCancel
	rs.titleJobCancel = nil
	rs.titleJobInitial = false
	rs.titleMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (rs *activeRuntimes) hasInitialTitleJob() bool {
	rs.titleMu.Lock()
	defer rs.titleMu.Unlock()
	return rs.titleJobCancel != nil && rs.titleJobInitial
}

// SessionManager manages sessions for the HTTP API server and the --listen
// control plane.
type SessionManager struct {
	mcpApps         bool
	runtimeSessions *concurrent.Map[string, *activeRuntimes]
	deletedSessions *concurrent.Map[string, *activeRuntimes]
	eventLogs       *concurrent.Map[string, *pumpedEventLog]
	sessionStore    session.Store
	Sources         config.Sources

	runConfig *config.RuntimeConfig

	// sessionWorkingDirRoot, when non-empty, confines the user-supplied
	// working_dir of POST /api/sessions to that directory (see
	// WithSessionWorkingDirRoot). It is a dedicated boundary: deriving it
	// from runConfig.WorkingDir or the process cwd broke long-lived daemons
	// that open arbitrary host workspaces and was reverted (#3788).
	sessionWorkingDirRoot string

	// newRuntime, when non-nil, replaces runtime.New as the runtime
	// constructor in runtimeForSession. Test seam: lets a build fail
	// deterministically after the team has been loaded.
	newRuntime func(context.Context, *team.Team, ...runtime.Opt) (runtime.Runtime, error)

	// beforeRunModelSwitch is a test seam for the RunSession lock boundary.
	beforeRunModelSwitch func()
	// afterStoreDelete is a test seam for the gap between the store delete and
	// the manager teardown in DeleteSession.
	afterStoreDelete func()

	// onDetachDeleteSkip runs right after finishDetach left a closing
	// attachment registered because a delete is in flight: the earliest point
	// that delete can complete. Test seam.
	onDetachDeleteSkip func()
	// onDetachDrain runs when a modelSwitch drain goroutine is spawned.
	onDetachDrain func()

	// beforePersistActiveSession is a test seam for the persistence lock boundary.
	beforePersistActiveSession func()

	refreshInterval time.Duration

	// streamCoalesceWindow merges streaming deltas served over HTTP (see
	// WithStreamCoalesceWindow). Zero disables merging.
	streamCoalesceWindow time.Duration

	mux sync.Mutex

	// eventLogsMu serialises event-log lifecycle transitions: on-demand
	// creation (ensureEventLog), source attachment (RegisterEventSource) and
	// teardown (dropEventLog), together with deletedEventLogs. Reads of
	// eventLogs stay lock-free. It is a leaf lock: sm.mux may be held when
	// acquiring it (DeleteSession/BatchDeleteSessions), never the reverse —
	// ensureEventLog runs on runtime goroutines (elicitation sink callbacks)
	// and must not need sm.mux.
	eventLogsMu sync.Mutex

	// deletedEventLogs tombstones the IDs of deleted sessions so a stale
	// elicitation-sink closure — held by an in-flight or detached background
	// elicitation that outlives DeleteSession — cannot lazily recreate an
	// event log for a session that no longer exists (#3584 review). Entries
	// are permanent: session IDs are never reused, and one string per deleted
	// session is far cheaper than the leaked event log it prevents. Guarded
	// by eventLogsMu.
	deletedEventLogs map[string]struct{}

	// eventLogLastSeq remembers the last sequence number each session's
	// detached event log reached, so a same-ID reattachment continues the
	// numbering instead of restarting at zero: a client reconnecting with its
	// previous Last-Event-ID must keep a valid cursor and not silently filter
	// out the replacement's startup events (#4909 review). Guarded by
	// eventLogsMu; entries are dropped with the session (dropEventLog).
	eventLogLastSeq map[string]uint64

	// sessionReady is closed once the first session is attached or created,
	// signalling that the server is ready to accept session-scoped requests.
	sessionReady     chan struct{}
	sessionReadyOnce sync.Once

	// pendingSafetyDefaults tracks sessions created by CreateSession in this
	// process without any user/API safety choice. The author-declared YAML
	// defaults (selected agent safety, then runtime.safety) are only known
	// once the team is loaded, so they are applied when the first runtime is
	// built for such a session (see applyAuthorSafetyDefault) and the ID is
	// dropped. Older persisted sessions resumed with an empty mode never
	// appear here and are never re-defaulted.
	pendingSafetyDefaults *concurrent.Map[string, struct{}]

	// followUpInjectors routes follow-ups and idle recalls for an attached
	// session to its owner instead of queues that are only drained mid-stream.
	// The injector starts a real turn whose events reach the owner and every
	// SSE subscriber. Keyed by session ID; set via RegisterFollowUpInjector.
	followUpInjectors *concurrent.Map[string, FollowUpInjector]

	// followUpKeys deduplicates follow-up requests per session by their
	// caller-supplied Idempotency-Key, so a retried request that already
	// landed is not delivered twice. Created lazily per session.
	followUpKeys *concurrent.Map[string, *idempotencyCache]
}

// EventSource pushes session events to send for the lifetime of ctx. The
// callback is invoked from request goroutines (e.g. an SSE handler), so it
// must be safe to call concurrently across requests.
type EventSource func(ctx context.Context, send func(any))

// FollowUpInjector delivers a follow-up or idle recall message to the
// session's owner as if a user had submitted it, starting a real turn.
// Registered by the attached control plane via
// [SessionManager.RegisterFollowUpInjector].
type FollowUpInjector func(ctx context.Context, content string)

// SessionManagerOpt configures a SessionManager created by NewSessionManager.
type SessionManagerOpt func(*SessionManager)

// WithSessionWorkingDirRoot confines the working_dir accepted by
// CreateSession (POST /api/sessions) to root: after resolving symlinks,
// the requested directory must be root or one of its descendants. Empty
// (the default) keeps the API unrestricted — the intended behaviour for
// local single-user daemons that legitimately open arbitrary host
// workspaces. Multi-user or network-exposed deployments should set a
// root (--session-workingdir-root).
func WithSessionWorkingDirRoot(root string) SessionManagerOpt {
	return func(sm *SessionManager) {
		sm.sessionWorkingDirRoot = root
	}
}

// WithStreamCoalesceWindow sets how long streaming deltas (text, reasoning,
// tool-call arguments and tool output) are held back so consecutive ones can
// be sent as a single SSE event. The merged stream carries the same content
// in the same order; only the chunk boundaries change. Zero or a negative
// value sends one event per delta. Defaults to [eventmerge.DefaultWindow].
func WithStreamCoalesceWindow(window time.Duration) SessionManagerOpt {
	return func(sm *SessionManager) {
		sm.streamCoalesceWindow = window
	}
}

// NewSessionManager creates a new session manager.
func NewSessionManager(ctx context.Context, sources config.Sources, sessionStore session.Store, refreshInterval time.Duration, runConfig *config.RuntimeConfig, opts ...SessionManagerOpt) *SessionManager {
	loaders := make(config.Sources)
	for name, source := range sources {
		loaders[name] = newSourceLoader(ctx, source, refreshInterval)
	}

	sm := &SessionManager{
		runtimeSessions:       concurrent.NewMap[string, *activeRuntimes](),
		deletedSessions:       concurrent.NewMap[string, *activeRuntimes](),
		eventLogs:             concurrent.NewMap[string, *pumpedEventLog](),
		deletedEventLogs:      make(map[string]struct{}),
		eventLogLastSeq:       make(map[string]uint64),
		followUpInjectors:     concurrent.NewMap[string, FollowUpInjector](),
		followUpKeys:          concurrent.NewMap[string, *idempotencyCache](),
		pendingSafetyDefaults: concurrent.NewMap[string, struct{}](),
		sessionStore:          sessionStore,
		Sources:               loaders,
		refreshInterval:       refreshInterval,
		streamCoalesceWindow:  eventmerge.DefaultWindow,
		runConfig:             runConfig,
		sessionReady:          make(chan struct{}),
	}

	for _, opt := range opts {
		opt(sm)
	}

	return sm
}

func (sm *SessionManager) markReady() {
	sm.sessionReadyOnce.Do(func() { close(sm.sessionReady) })
}

// WaitReady blocks until at least one session has been attached or created,
// or ctx is cancelled. Returns nil when ready, ctx.Err() on timeout.
func (sm *SessionManager) WaitReady(ctx context.Context) error {
	select {
	case <-sm.sessionReady:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// pumpedEventLog couples an [eventLog] with the goroutine (the pump) that
// feeds it from a registered [EventSource]. cancel stops the pump; the log
// keeps buffering events for the session's lifetime so reconnecting clients
// can replay.
type pumpedEventLog struct {
	log    *eventLog
	cancel context.CancelFunc

	// lazy marks a log created on demand by ensureEventLog: ring buffer
	// only, no pump goroutine. RegisterEventSource adopts such a log (see
	// there) instead of clobbering it.
	lazy bool
}

// RegisterEventSource attaches an event source for sessionID and immediately
// starts pumping its events into a per-session [eventLog]. It is used by
// callers that own a runtime out-of-band (e.g. the TUI) so that HTTP clients
// can subscribe to events — with sequence numbers and replay — via
// GET /api/sessions/:id/events.
//
// The pump runs for the session's lifetime (until DeleteSession or the source
// returns), buffering events even when no client is connected, so a client
// that connects or reconnects later can replay what it missed.
//
// A lazily-created log (see ensureEventLog) that already exists for
// sessionID — because an out-of-band event beat the source registration —
// is adopted rather than replaced: its buffered events, sequence numbers
// and connected listeners all survive, and only the lifetime owner changes.
// The adopted entry's cancel becomes the pump cancel, whose deferred close
// below ends the log — the exact same contract a brand-new attached source
// gets. The lazy entry's old cancel closure held nothing but the log, so
// dropping it leaks nothing.
//
// Registering for a deleted session is a no-op: like ensureEventLog, the
// registration is serialised with dropEventLog under eventLogsMu and gated
// on the deletedEventLogs tombstone, so a registration racing
// DeleteSession/BatchDeleteSessions can neither store a log nobody will ever
// tear down nor start a pump for a session that is gone — src is never
// invoked. The pump context is only created after the tombstone check, so a
// rejected registration leaves nothing behind to clean up.
func (sm *SessionManager) RegisterEventSource(sessionID string, src EventSource) {
	sm.eventLogsMu.Lock()
	if _, deleted := sm.deletedEventLogs[sessionID]; deleted {
		sm.eventLogsMu.Unlock()
		return
	}
	var log *eventLog
	// Continue the sequence of the session's previous log, if it had one: a
	// reattached session must not restart a reconnecting client's cursor.
	startSeq := sm.eventLogLastSeq[sessionID]
	if pe, ok := sm.eventLogs.Load(sessionID); ok {
		if pe.lazy {
			log = pe.log
		} else if seq := pe.log.lastSeq(); seq > startSeq {
			startSeq = seq
		}
	}
	if log == nil {
		log = newEventLogAt(defaultEventLogCapacity, startSeq)
	}
	pumpCtx, cancel := context.WithCancel(context.Background())
	sm.eventLogs.Store(sessionID, &pumpedEventLog{log: log, cancel: cancel})
	sm.eventLogsMu.Unlock()

	go func() {
		defer log.close("session ended")
		src(pumpCtx, log.append)
	}()
}

// HasEventSource reports whether an event log is registered for sessionID.
func (sm *SessionManager) HasEventSource(sessionID string) bool {
	_, ok := sm.eventLogs.Load(sessionID)
	return ok
}

// ensureEventLog returns sessionID's [pumpedEventLog], creating a bare one —
// ring buffer only, no pump goroutine — if none is registered yet. An
// existing log (e.g. one attached via RegisterEventSource) is always reused,
// never replaced. Used by appendSessionEvent to give a session a replayable
// event route even when it was never attached via RegisterEventSource (the
// common case for a session created directly by the API server rather than
// by an external embedder like the TUI).
//
// Returns nil — and creates nothing — once the session has been deleted:
// creation is serialised with dropEventLog under eventLogsMu and gated on
// the deletedEventLogs tombstone, so a stale elicitation-sink closure that
// fires after DeleteSession cannot resurrect a log for a session whose
// runtime is gone (its events would be permanently unanswerable) or leak
// one nobody will ever tear down (#3584 review). The lock-free fast path is
// safe without the tombstone check: a log that deletion is concurrently
// tearing down is closed before it is removed, and appends to a closed log
// are no-ops.
//
// cancel closes the log (delivering session_exited and disconnecting any
// live listener) instead of being a no-op: there is no external source pump
// to stop, but DeleteSession/BatchDeleteSessions call pe.cancel()
// unconditionally expecting it to end the log's lifetime. A no-op here would
// leave a connected GET /api/sessions/:id/events request on a lazily-created
// log blocked forever after deletion — it would never see session_exited and
// never close, contradicting the end-of-session contract documented on
// Server.sessionEvents.
func (sm *SessionManager) ensureEventLog(sessionID string) *pumpedEventLog {
	if pe, ok := sm.eventLogs.Load(sessionID); ok {
		return pe
	}

	sm.eventLogsMu.Lock()
	defer sm.eventLogsMu.Unlock()
	if _, deleted := sm.deletedEventLogs[sessionID]; deleted {
		return nil
	}
	if pe, ok := sm.eventLogs.Load(sessionID); ok {
		return pe
	}
	log := newEventLogAt(defaultEventLogCapacity, sm.eventLogLastSeq[sessionID])
	pe := &pumpedEventLog{log: log, cancel: func() { log.close("session ended") }, lazy: true}
	sm.eventLogs.Store(sessionID, pe)
	return pe
}

// dropEventLog tombstones sessionID and tears down its event log, if any.
// Serialised with ensureEventLog/RegisterEventSource under eventLogsMu so
// that once it returns, no event log for sessionID exists or can ever be
// created again — neither lazily nor via a source registration. Callers may
// hold sm.mux (see eventLogsMu's lock ordering note).
func (sm *SessionManager) dropEventLog(sessionID string) {
	sm.eventLogsMu.Lock()
	defer sm.eventLogsMu.Unlock()
	sm.deletedEventLogs[sessionID] = struct{}{}
	delete(sm.eventLogLastSeq, sessionID)
	if pe, ok := sm.eventLogs.Load(sessionID); ok {
		pe.cancel()
		sm.eventLogs.Delete(sessionID)
	}
}

// appendSessionEvent appends event to sessionID's event log, creating the
// log on demand (see ensureEventLog) if this is the first out-of-band event
// the session has ever produced. Events for a deleted session are dropped.
func (sm *SessionManager) appendSessionEvent(sessionID string, event any) {
	if pe := sm.ensureEventLog(sessionID); pe != nil {
		pe.log.append(event)
	}
}

// Only API-owned runtimes may create a replay log. Attached views own their log's lifetime.
func (sm *SessionManager) appendTitleEvent(rs *activeRuntimes, id string, event runtime.Event) {
	if rs.done == nil {
		sm.appendSessionEvent(id, event)
	} else if pe, ok := sm.eventLogs.Load(id); ok {
		pe.log.append(event)
	}
}

// sessionElicitationSink returns the OnElicitationRequest handler that
// runtimeForSession registers on every API/server-created runtime: it
// appends the event to sessionID's (lazily created) event log, giving
// out-of-band elicitations — chiefly from detached background jobs — a
// session-scoped route to any client streaming GET /api/sessions/:id/events,
// instead of the runtime treating an absent sink as "no UI" and
// auto-declining (#3584). Split out as its own method so the exact wiring is
// unit-testable without spinning up a real runtime/team.
func (sm *SessionManager) sessionElicitationSink(sessionID string) func(runtime.Event) {
	return func(ev runtime.Event) {
		sm.appendSessionEvent(sessionID, ev)
	}
}

// elicitationSinkMirror is the optional capability marking a runtime whose
// OnElicitationRequest sink is the exactly-once delivery point for
// elicitation requests even though the same event is ALSO best-effort
// mirrored onto its RunStream channel (see
// [runtime.LocalRuntime.MirrorsElicitationOnRunStream]). Consumers that copy
// RunStream events into the session event log must skip that mirror copy or
// the log would carry the same request twice. Runtimes without the
// capability (e.g. remote.Runtime, whose OnElicitationRequest is a no-op)
// deliver ONLY via RunStream, so their copy must never be skipped.
type elicitationSinkMirror interface {
	MirrorsElicitationOnRunStream()
}

// LastEventSeq returns the most recent event sequence number for sessionID,
// so a snapshot can advertise the exact point from which a client should tail.
// Returns 0 and false when no event log exists.
func (sm *SessionManager) LastEventSeq(sessionID string) (uint64, bool) {
	pe, ok := sm.eventLogs.Load(sessionID)
	if !ok {
		return 0, false
	}
	return pe.log.lastSeq(), true
}

// RegisterFollowUpInjector registers fn as the follow-up delivery path for an
// attached sessionID. When set, [SessionManager.FollowUpSession] routes
// messages through fn (which feeds them to the TUI App so a real turn starts)
// instead of the runtime follow-up queue. Used by the --listen control plane.
func (sm *SessionManager) RegisterFollowUpInjector(sessionID string, fn FollowUpInjector) {
	sm.followUpInjectors.Store(sessionID, fn)
}

type recallHandlerSetter interface {
	SetRecallHandler(handler runtime.RecallHandler)
}

func (sm *SessionManager) registerRecallHandler(sessionID string, rt runtime.Runtime) {
	setter, ok := rt.(recallHandlerSetter)
	if !ok {
		return
	}
	setter.SetRecallHandler(func(ctx context.Context, msg runtime.QueuedMessage) bool {
		if err := sm.recallSession(ctx, sessionID, msg); err != nil {
			slog.WarnContext(ctx, "Failed to handle tool recall", "session_id", sessionID, "error", err)
			return false
		}
		return true
	})
}

// StreamEvents replays and tails the events buffered for sessionID, calling
// send for each one with its sequence number. When since is non-nil only
// events newer than *since are replayed before tailing (see [eventLog.stream]
// for the gap semantics). It blocks until ctx is cancelled, the session is
// detached via [SessionManager.DeleteSession], or the source ends. Returns
// false when no event log is registered.
func (sm *SessionManager) StreamEvents(ctx context.Context, sessionID string, since *uint64, send func(seq uint64, event any)) bool {
	pe, ok := sm.eventLogs.Load(sessionID)
	if !ok {
		return false
	}
	pe.log.stream(ctx, since, send)
	return true
}

// AttachRuntime registers a pre-built runtime + session under sessionID so
// that subsequent calls (RunSession, Steer, Resume...) reuse it instead of
// building one from agentFilename. This is what lets a single in-process
// runtime be shared between the TUI and an HTTP control plane.
//
// The internal cancellation signal is fired by [SessionManager.DeleteSession]
// and by [RuntimeAttachment.Detach]; SSE streams and other lifetime-bound
// consumers use it (via [SessionManager.StreamEvents]) to terminate when the
// session is detached.
//
// The returned [RuntimeAttachment] is the same lock RunSession and
// AddMessage/UpdateMessage already use (via TryLock) to detect and reject
// concurrent mutations while a stream is active. Callers that stream the
// attached runtime directly — bypassing RunSession entirely, e.g. the TUI's
// App.Run/Retry/RunWithMessage calling rt.RunStream itself — previously left
// that lock unheld for the whole attached/TUI stream, so a concurrent
// AddMessage/UpdateMessage or RunSession wrongly observed the session as idle
// instead of 409ing (#3590). The caller must hold this lock for the duration of
// every direct RunStream call (see the pkg/app WithStreamGuard option) so the
// busy check sees attached streams too. The same handle owns the detach path
// (see RuntimeAttachment.Detach), so a view closing must detach through the
// handle it attached rather than through the session ID.
func (sm *SessionManager) AttachRuntime(ctx context.Context, sessionID string, rt runtime.Runtime, sess *session.Session) *RuntimeAttachment {
	return sm.AttachRuntimeAfter(ctx, sessionID, rt, sess, nil)
}

// AttachRuntimeAfter is [SessionManager.AttachRuntime] for a runtime being
// rebound from another attachment to another session: the new attachment's stream stays busy
// until a turn still unwinding on from releases its own, so one runtime never
// runs two turns at once. The guard is taken before the attachment is
// published, leaving no window for an HTTP run. It does not block. A nil from
// attaches normally.
func (sm *SessionManager) AttachRuntimeAfter(ctx context.Context, sessionID string, rt runtime.Runtime, sess *session.Session, from *RuntimeAttachment) *RuntimeAttachment {
	ctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	rs := &activeRuntimes{
		runtime: rt,
		done:    ctx.Done(),
		cancel:  cancel,
		session: sess,
	}
	if from != nil {
		sm.holdStreamUntilReleased(sessionID, rs, from)
	}
	// Serialise the registration with Detach/finishDetach and DeleteSession: a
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
	sm.mux.Lock()
	prev, replaced := sm.runtimeSessions.Load(sessionID)
	if replaced && prev.deleted.Load() {
		rs.deleting.Store(true)
		rs.deleted.Store(true)
		cancel()
		sm.mux.Unlock()
		return &RuntimeAttachment{sm: sm, sessionID: sessionID, rs: rs}
	}
	rs.modelSwitch.Lock()
	if replaced {
		// Ask for commits before rs is published: a write on prev may release
		// modelSwitch at any point from here on.
		prev.handoffMu.Lock()
		prev.handoffWaiting = true
		prev.handoffMu.Unlock()
	}
	sm.runtimeSessions.Store(sessionID, rs)
	sm.registerRecallHandler(sessionID, rt)

	var deleteWait <-chan struct{}
	var inheritedBefore map[string]string
	inheritNow := false
	waitAsync := false
	if replaced {
		if prev.deleteDone != nil {
			deleteWait = prev.deleteDone
		} else if prev.awaitingDelete != nil {
			deleteWait = prev.awaitingDelete
		}
		switch {
		case deleteWait != nil:
			prev.replacedBy = rs
			rs.awaitingDelete = deleteWait
			waitAsync = true
		case prev.modelSwitch.TryLock():
			if prev.deleted.Load() || rs.deleted.Load() {
				prev.modelSwitch.Unlock()
				sm.clearDeletedReplacementLocked(sessionID, rs)
			} else {
				// The lock is free, so a write that committed before
				// handoffWaiting is already on prev.session. Inherit it
				// before returning: an idle replacement must detach inline.
				inheritedBefore = sm.snapshotHandoff(prev, rs)
				prev.modelSwitch.Unlock()
				inheritNow = true
			}
		default:
			waitAsync = true
		}
	}

	if !inheritNow && !waitAsync {
		rs.modelSwitch.Unlock()
	}
	sm.mux.Unlock()
	if inheritNow {
		// Model apply can do provider work; do it without sm.mux, but before
		// return so a run cannot observe the previous provider.
		sm.applyInheritedModels(context.WithoutCancel(ctx), sessionID, rs, inheritedBefore)
		rs.unlockModelSwitch()
	} else if waitAsync {
		rs.handoffDone = make(chan struct{})
		go sm.drainReplacedAttachment(context.WithoutCancel(ctx), sessionID, prev, rs, deleteWait)
	}
	sm.markReady()
	return &RuntimeAttachment{sm: sm, sessionID: sessionID, rs: rs}
}

// holdStreamUntilReleased keeps the unpublished rs busy while prev's stream is.
func (sm *SessionManager) holdStreamUntilReleased(sessionID string, rs *activeRuntimes, prev *RuntimeAttachment) {
	if prev.rs.streaming.TryLock() {
		prev.Unlock()
		return
	}
	rs.streaming.Lock()
	go func() {
		prev.rs.streaming.Lock()
		prev.Unlock()
		(&RuntimeAttachment{sm: sm, sessionID: sessionID, rs: rs}).Unlock()
	}()
}

// drainReplacedAttachment waits for any in-flight DeleteSession or metadata
// write on prev before releasing rs.modelSwitch. If prev was deleted, rs is
// torn down so queued writes fail with ErrSessionNotRunning instead of
// upserting the deleted row back. Otherwise the replacement inherits prev's
// committed metadata, including a write that finished before handoffWaiting
// was set and so never landed in handoffCommits, and applies the resulting
// model to the replacement runtime before a run can start.
func (sm *SessionManager) drainReplacedAttachment(ctx context.Context, sessionID string, prev, rs *activeRuntimes, deleteWait <-chan struct{}) {
	defer close(rs.handoffDone)
	if deleteWait != nil {
		<-deleteWait
		if prev.deleted.Load() || rs.deleted.Load() {
			sm.tearDownDeletedReplacement(sessionID, rs)
			rs.unlockModelSwitch()
			return
		}
	}

	sm.handoffReplacement(ctx, sessionID, prev, rs)
	rs.unlockModelSwitch()
}

// handoffReplacement copies prev's committed metadata onto the replacement and
// applies the resulting model overrides to its runtime. Caller holds rs.modelSwitch.
func (sm *SessionManager) handoffReplacement(ctx context.Context, sessionID string, prev, rs *activeRuntimes) {
	if prev == nil || rs == nil {
		return
	}
	prev.modelSwitch.Lock()
	if prev.deleted.Load() || rs.deleted.Load() {
		prev.modelSwitch.Unlock()
		sm.tearDownDeletedReplacement(sessionID, rs)
		return
	}
	before := sm.snapshotHandoff(prev, rs)
	prev.modelSwitch.Unlock()
	sm.applyInheritedModels(ctx, sessionID, rs, before)
}

// snapshotHandoff moves prev's committed metadata onto rs. Caller holds prev.modelSwitch.
func (sm *SessionManager) snapshotHandoff(prev, rs *activeRuntimes) map[string]string {
	prev.handoffMu.Lock()
	commits := prev.handoffCommits
	prev.handoffCommits = nil
	cleared := prev.clearedModels
	prev.clearedModels = nil
	prev.handoffMu.Unlock()

	// A later replacement may have been built before the clear too, so the
	// markers travel down the chain.
	for agent := range cleared {
		rs.recordClearedModel(agent)
	}

	var before map[string]string
	if rs.session == nil || prev.session == nil {
		return nil
	}
	before, _ = rs.session.ModelStateSnapshot()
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
func (sm *SessionManager) applyInheritedModels(ctx context.Context, sessionID string, rs *activeRuntimes, before map[string]string) {
	if rs == nil || rs.runtime == nil || rs.session == nil || !rs.runtime.SupportsModelSwitching() {
		return
	}
	after, _ := rs.session.ModelStateSnapshot()
	for agent, model := range after {
		if err := rs.runtime.SetAgentModel(ctx, agent, model); err != nil {
			slog.WarnContext(ctx, "Failed to apply inherited model override",
				"session_id", sessionID, "agent", agent, "model", model, "error", err)
		}
	}
	for agent := range before {
		if _, ok := after[agent]; ok {
			continue
		}
		if err := rs.runtime.SetAgentModel(ctx, agent, ""); err != nil {
			slog.WarnContext(ctx, "Failed to clear inherited model override",
				"session_id", sessionID, "agent", agent, "error", err)
		}
	}
}

func (sm *SessionManager) tearDownDeletedReplacement(sessionID string, rs *activeRuntimes) {
	sm.mux.Lock()
	defer sm.mux.Unlock()
	sm.clearDeletedReplacementLocked(sessionID, rs)
}

// clearDeletedReplacementLocked marks a same-ID replacement deleted and drops
// its manager registrations if it is still current. Caller holds sm.mux.
func (sm *SessionManager) clearDeletedReplacementLocked(sessionID string, rs *activeRuntimes) {
	rs.deleting.Store(true)
	rs.deleted.Store(true)
	if rs.cancel != nil {
		rs.cancel()
	}
	if setter, ok := rs.runtime.(recallHandlerSetter); ok {
		setter.SetRecallHandler(nil)
	}
	if current, ok := sm.runtimeSessions.Load(sessionID); ok && current == rs {
		sm.runtimeSessions.Delete(sessionID)
		sm.dropEventLog(sessionID)
		sm.followUpInjectors.Delete(sessionID)
		sm.followUpKeys.Delete(sessionID)
	}
}

// RuntimeAttachment is the handle returned by [SessionManager.AttachRuntime]. It
// is the [sync.Locker] callers hold for the duration of every direct RunStream
// call (#3590), and it identifies the attachment for
// [RuntimeAttachment.Detach], so a cleanup that races a same-ID replacement can
// only ever tear down the attachment it owns.
type RuntimeAttachment struct {
	sm        *SessionManager
	sessionID string
	rs        *activeRuntimes
}

// Lock implements [sync.Locker] on the attachment's stream guard.
//
// On a same-ID replacement it first waits for the handoff from the previous
// attachment, so a direct run cannot start on the model that attachment was
// still changing.
func (a *RuntimeAttachment) Lock() {
	if a.rs.handoffDone != nil {
		<-a.rs.handoffDone
	}
	a.rs.streaming.Lock()
}

// Deleted reports whether the attachment was torn down by a session deletion
// (directly or inherited from a replaced attachment's in-flight DeleteSession).
func (a *RuntimeAttachment) Deleted() bool {
	return a.rs.deleted.Load()
}

// PersistIfLive runs persist unless the session has been deleted or the
// attachment detached (a same-ID replacement may own, or have deleted, the
// session by then), holding the
// attachment's metadata lock so a concurrent DeleteSession either waits for the
// write or is observed before it. It reports whether persist ran; committed is
// carried to a same-ID replacement when persist succeeds.
func (a *RuntimeAttachment) PersistIfLive(persist func() error, committed func(*session.Session)) (bool, error) {
	if a.rs.handoffDone != nil {
		<-a.rs.handoffDone
	}
	a.rs.modelSwitch.Lock()
	var commit func(*session.Session)
	defer func() { a.rs.unlockModelSwitch(commit) }()
	if a.rs.deleted.Load() || !a.sm.runtimeActive(a.sessionID, a.rs) {
		return false, nil
	}
	if err := persist(); err != nil {
		return true, err
	}
	commit = committed
	return true, nil
}

// Unlock releases the attachment's stream guard. When the attachment was
// detached while its stream was still running, this is where the manager can
// finally drop the registration: the #3590 busy guard is no longer needed once
// the stream has stopped.
func (a *RuntimeAttachment) Unlock() {
	a.rs.streaming.Unlock()
	a.sm.finishDetach(a.sessionID, a.rs)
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
// also makes the owning run reject new work (see runtimeActive).
func (a *RuntimeAttachment) Detach() {
	sm := a.sm
	sm.mux.Lock()
	if current, ok := sm.runtimeSessions.Load(a.sessionID); !ok || current != a.rs {
		sm.mux.Unlock()
		return // stale cleanup: the ID now belongs to a replacement attachment.
	}
	if !a.rs.closing.CompareAndSwap(false, true) {
		sm.mux.Unlock()
		return // an earlier Detach is already waiting for the stream to stop.
	}
	if a.rs.cancel != nil {
		a.rs.cancel()
	}
	a.rs.cancelTitleJob()
	if setter, ok := a.rs.runtime.(recallHandlerSetter); ok {
		setter.SetRecallHandler(nil)
	}
	sm.followUpInjectors.Delete(a.sessionID)
	sm.followUpKeys.Delete(a.sessionID)
	sm.detachEventLog(a.sessionID)
	sm.mux.Unlock()

	// With no stream in progress the attachment is gone right away; otherwise the
	// stream's Unlock finishes the detach once the guard is released.
	sm.finishDetach(a.sessionID, a.rs)
}

// RegisterEventSource is [SessionManager.RegisterEventSource] scoped to this
// attachment: it is a no-op once the attachment has been detached or replaced
// by a same-ID [SessionManager.AttachRuntime], so a late registration from a
// closed view can neither recreate state for a detached session nor overwrite
// the registration of its replacement.
func (a *RuntimeAttachment) RegisterEventSource(src EventSource) {
	a.sm.mux.Lock()
	defer a.sm.mux.Unlock()
	if a.ownsSessionLocked() {
		a.sm.RegisterEventSource(a.sessionID, src)
	}
}

// RegisterFollowUpInjector is [SessionManager.RegisterFollowUpInjector] scoped
// to this attachment, like [RuntimeAttachment.RegisterEventSource].
func (a *RuntimeAttachment) RegisterFollowUpInjector(fn FollowUpInjector) {
	a.sm.mux.Lock()
	defer a.sm.mux.Unlock()
	if a.ownsSessionLocked() {
		a.sm.RegisterFollowUpInjector(a.sessionID, fn)
	}
}

// ownsSessionLocked reports whether this attachment is still the live one for
// its session ID. Detach clears the per-ID registrations under sm.mux, so
// checking and registering under it too cannot interleave with a detach. The
// caller holds sm.mux.
func (a *RuntimeAttachment) ownsSessionLocked() bool {
	current, ok := a.sm.runtimeSessions.Load(a.sessionID)
	return ok && current == a.rs && !a.rs.closing.Load() && !a.rs.deleting.Load()
}

// finishDetach drops a closing attachment's runtimeSessions entry once its
// streaming guard is released. The identity check keeps a late finish for a
// replaced attachment from deleting its replacement.
//
// finishDetach only ever completes a teardown opportunistically and never
// blocks: it uses TryLock because the guard may be held by a live stream, and
// it is the guard's release that has to call back here. Every holder of
// rs.streaming therefore releases it through RuntimeAttachment.Unlock or
// unlockStream, which invoke finishDetach after Unlock; a plain streaming.Unlock
// would drop the guard without retrying and could leak a closed attachment in
// GET /api/sessions?active=true forever (#4909 review). This matters for
// non-stream holders too: an idle GetSessionSnapshot/GetActiveSessions/
// GetSessionStatus probe or an AddMessage/UpdateMessage busy check acquires the
// same guard for a moment, so a detach that lands during one of those probes
// must be finished by the probe's release.
func (sm *SessionManager) finishDetach(sessionID string, rs *activeRuntimes) {
	if !rs.closing.Load() {
		return
	}
	if !rs.streaming.TryLock() {
		return // a stream is still running; its release calls finishDetach again.
	}
	// Nor while a metadata write (title, model override...) that passed its
	// runtimeActive check before the detach is still persisting: once the entry
	// is gone a later update takes the stored-session path, and the in-flight
	// write would overwrite it. closing rejects new writes, so waiting for
	// modelSwitch drains them; the wait runs in its own goroutine so that
	// finishDetach still never blocks. The streaming guard is released before
	// the retry is started: if the retry then finds it held, that holder took
	// it afterwards and its release calls finishDetach again.
	if !rs.modelSwitch.TryLock() {
		rs.streaming.Unlock()
		// One waiter per attachment. Each idle probe used to queue another
		// goroutine blocked on the same modelSwitch.
		if !rs.drainPending.CompareAndSwap(false, true) {
			return
		}
		if sm.onDetachDrain != nil {
			sm.onDetachDrain()
		}
		go func() {
			rs.modelSwitch.Lock()
			rs.modelSwitch.Unlock() //nolint:gocritic,staticcheck // empty critical section: drain only
			rs.drainPending.Store(false)
			sm.finishDetach(sessionID, rs)
		}()
		return
	}

	// A DeleteSession in flight owns the teardown: the entry has to stay
	// visible so a same-ID reattach learns the outcome. A failed delete calls
	// finishDetach again after clearing deleteInFlight under sm.mux. Both
	// guards are released before sm.mux so that call cannot find them still
	// held by this one, whenever the delete completes.
	skippedForDelete := false
	sm.mux.Lock()
	if current, ok := sm.runtimeSessions.Load(sessionID); ok && current == rs {
		if rs.deleteInFlight == 0 {
			sm.runtimeSessions.Delete(sessionID)
		} else {
			skippedForDelete = true
		}
	}
	rs.modelSwitch.Unlock()
	rs.streaming.Unlock()
	sm.mux.Unlock()
	if skippedForDelete && sm.onDetachDeleteSkip != nil {
		sm.onDetachDeleteSkip()
	}
}

// unlockStream releases the attachment's stream guard and completes a pending
// detach once the stream has stopped.
func (rs *activeRuntimes) unlockStream(sm *SessionManager, sessionID string) {
	rs.streaming.Unlock()
	sm.finishDetach(sessionID, rs)
}

// detachEventLog removes the session's event log without marking the session as
// deleted, so a later AttachRuntime can register a fresh one. The log's last
// sequence number is remembered so a same-ID reattachment continues the
// numbering (see eventLogLastSeq).
func (sm *SessionManager) detachEventLog(sessionID string) {
	sm.eventLogsMu.Lock()
	defer sm.eventLogsMu.Unlock()
	if pe, ok := sm.eventLogs.Load(sessionID); ok {
		if sm.eventLogLastSeq == nil {
			sm.eventLogLastSeq = make(map[string]uint64)
		}
		sm.eventLogLastSeq[sessionID] = pe.log.lastSeq()
		pe.cancel()
		sm.eventLogs.Delete(sessionID)
	}
}

// GetSession retrieves a session by ID.
func (sm *SessionManager) GetSession(ctx context.Context, id string) (*session.Session, error) {
	if rs, ok := sm.runtimeSessions.Load(id); ok && rs.session != nil {
		return rs.session.Clone(), nil
	}
	return sm.sessionStore.GetSession(ctx, id)
}

// WaitSessionAttached blocks until a runtime is attached for sessionID (i.e.
// the session is ready to accept follow-ups and produce events), the timeout
// elapses, or ctx is cancelled. It returns true once the session is attached.
//
// Unlike WaitReady, which fires as soon as *any* session is ready, this is
// session-scoped: a client that launched a specific run can wait for exactly
// that session instead of racing the server's startup.
func (sm *SessionManager) WaitSessionAttached(ctx context.Context, sessionID string, timeout time.Duration) bool {
	if _, ok := sm.runtimeSessions.Load(sessionID); ok {
		return true
	}

	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			_, ok := sm.runtimeSessions.Load(sessionID)
			return ok
		case <-ticker.C:
			if _, ok := sm.runtimeSessions.Load(sessionID); ok {
				return true
			}
		}
	}
}

// GetActiveSessions returns lightweight status for runtimes attached to this
// server. Unlike GetSessions, it never reads historical sessions from disk.
func (sm *SessionManager) GetActiveSessions() []api.SessionsResponse {
	sessions := []api.SessionsResponse{}
	sm.runtimeSessions.Range(func(sessionID string, rs *activeRuntimes) bool {
		if rs.session == nil {
			return true
		}
		streaming := !rs.streaming.TryLock()
		if !streaming {
			// Release through unlockStream, not a plain Unlock: if the
			// attachment was detached while this probe held the guard, the
			// release is what finishes the teardown (see finishDetach).
			rs.unlockStream(sm, sessionID)
		}
		title := rs.session.TitleSnapshot()
		inputTokens, outputTokens := rs.session.Usage()
		sessions = append(sessions, api.SessionsResponse{
			ID:           rs.session.ID,
			Title:        title,
			CreatedAt:    rs.session.CreatedAt.Format(time.RFC3339),
			InputTokens:  inputTokens,
			OutputTokens: outputTokens,
			WorkingDir:   rs.session.WorkingDir,
			Streaming:    streaming,
		})
		return true
	})
	return sessions
}

// GetSessionStatus returns a lightweight snapshot of the session's current
// runtime state. Designed for late-joining SSE consumers that need to know
// the session's state without waiting for the next event transition.
func (sm *SessionManager) GetSessionStatus(ctx context.Context, id string) (*api.SessionStatusResponse, error) {
	rs, ok := sm.runtimeSessions.Load(id)
	if !ok {
		return nil, fmt.Errorf("session %s not found", id)
	}

	sess := rs.session

	// Probe streaming state: TryLock succeeds only when no RunStream is
	// in progress. Immediately unlock so we don't interfere, through
	// unlockStream so a detach that landed while this probe held the guard
	// is finished here (see finishDetach).
	streaming := !rs.streaming.TryLock()
	if !streaming {
		rs.unlockStream(sm, id)
	}

	title := sess.TitleSnapshot()
	inputTokens, outputTokens := sess.Usage()
	return &api.SessionStatusResponse{
		ID:           sess.ID,
		Title:        title,
		Streaming:    streaming,
		Agent:        rs.runtime.CurrentAgentName(ctx),
		InputTokens:  inputTokens,
		OutputTokens: outputTokens,
		NumMessages:  sess.AllMessageCount(),
	}, nil
}

func (sm *SessionManager) sessionQueueStatus(id string) (runtime.QueueStatus, bool) {
	rs, ok := sm.runtimeSessions.Load(id)
	if !ok {
		return runtime.QueueStatus{}, false
	}
	return rs.runtime.QueueStatus(), true
}

// GetSessionSnapshot returns the full, self-contained state of a session: its
// stored fields plus, when an active runtime is attached, its live runtime
// state (streaming, current agent) and the sequence number of the most recent
// event on its /events stream. It is the resync primitive for the control
// plane: a client reads the snapshot, then tails /events?since=<LastEventSeq>
// to continue without a gap.
func (sm *SessionManager) GetSessionSnapshot(ctx context.Context, id string) (*api.SessionSnapshotResponse, error) {
	// Prefer the live in-memory session (it has the freshest messages and
	// title) and fall back to the store when the session is not attached.
	var sess *session.Session
	streaming := false
	agentName := ""
	if rs, ok := sm.runtimeSessions.Load(id); ok {
		rs.snapshotBoundary.Lock()
		defer rs.snapshotBoundary.Unlock()
		// Keep an idle turn stable until messages and cursor have been copied.
		if rs.streaming.TryLock() {
			// Release through unlockStream: this probe is not a stream (there
			// is no later Unlock from a stream goroutine), so if the tab was
			// detached while the snapshot held the guard, this release is the
			// only chance to finish the teardown (#4909 review).
			defer rs.unlockStream(sm, id)
		} else {
			streaming = true
		}
		rs.modelSwitch.Lock()
		defer rs.modelSwitch.Unlock()
		sess = rs.session
		agentName = rs.runtime.CurrentAgentName(ctx)
	}
	if sess == nil {
		var err error
		sess, err = sm.sessionStore.GetSession(ctx, id)
		if err != nil {
			return nil, err
		}
	}

	lastSeq, _ := sm.LastEventSeq(id)
	sess = sess.Clone()
	// Detached background events can advance the log even between turns.
	if seq, _ := sm.LastEventSeq(id); seq != lastSeq {
		streaming = true
	}

	titleState := sess.TitleState()
	inputTokens, outputTokens := sess.Usage()
	return &api.SessionSnapshotResponse{
		ID:            sess.ID,
		Title:         titleState.Title,
		TitleVersion:  titleState.Version,
		TitleSource:   titleState.Source,
		CreatedAt:     sess.CreatedAt,
		WorkingDir:    sess.WorkingDir,
		Messages:      sess.GetAllMessages(),
		ToolsApproved: sess.ToolsApproved,
		SafetyPolicy:  sess.SafetyPolicy,
		Permissions:   sess.ClonePermissions(),
		InputTokens:   inputTokens,
		OutputTokens:  outputTokens,
		Streaming:     streaming,
		Agent:         agentName,
		LastEventSeq:  lastSeq,
		Cost:          sess.TotalCost(),
		Unpriced:      sess.HasUnpricedUsage(),
	}, nil
}

// ErrInvalidWorkingDir marks a rejected client-supplied working_dir in
// CreateSession (raw "..", nonexistent or non-directory path, outside the
// configured root). Matched via errors.Is by the HTTP handler to answer
// 400 instead of 500; operator misconfiguration (a broken configured
// root) deliberately does not wrap it.
var ErrInvalidWorkingDir = errors.New("invalid working directory")

// CreateSession creates a new session from a template.
func (sm *SessionManager) CreateSession(ctx context.Context, sessionTemplate *session.Session) (*session.Session, error) {
	var opts []session.Opt
	opts = append(opts,
		session.WithMaxIterations(sessionTemplate.MaxIterations),
		session.WithMaxConsecutiveToolCalls(sessionTemplate.MaxConsecutiveToolCalls),
		session.WithMaxOldToolCallTokens(sessionTemplate.MaxOldToolCallTokens),
		session.WithMaxToolResultTokens(sessionTemplate.MaxToolResultTokens),
		session.WithToolsApproved(sessionTemplate.ToolsApproved),
	)
	if sessionTemplate.SafetyPolicy != "" {
		opts = append(opts, session.WithSafetyPolicy(sessionTemplate.SafetyPolicy))
	}

	// Carry a caller-supplied title (from the POST /api/sessions request body)
	// into the new session. When set, RunSession's needsTitle check skips the
	// LLM title-generation call and re-emits this title instead.
	if title := strings.TrimSpace(sessionTemplate.Title); title != "" {
		opts = append(opts, session.WithTitle(title))
	}

	// A template without a working_dir creates an intentionally
	// workspace-less session: the API caller is remote and the server must
	// not guess its own process cwd as the session's workspace provenance.
	if wd := strings.TrimSpace(sessionTemplate.WorkingDir); wd != "" {
		// Refuse any raw ".." here in CreateSession, before filepath.Abs
		// cleans it away: the traversal rejection is auditable on the raw
		// value and CodeQL recognizes the direct guard (go/path-injection).
		// Deliberately conservative — even a plain filename like "foo..bar"
		// is rejected. Absolute, already-clean paths — what callers
		// actually send — pass through untouched (#3788).
		if strings.Contains(wd, "..") {
			return nil, fmt.Errorf("%w: %q must not contain %q", ErrInvalidWorkingDir, wd, "..")
		}
		absWd, err := filepath.Abs(wd)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrInvalidWorkingDir, err)
		}
		resolvedWd, err := sm.resolveWithinRoot(absWd)
		if err != nil {
			return nil, err
		}
		// Without a configured root, resolvedWd is the caller-chosen
		// directory, untouched: the unrestricted default is intentional
		// for trusted local daemons, which open sessions on arbitrary
		// host paths (#3788). Deployments that need containment must
		// configure WithSessionWorkingDirRoot, enforced by
		// resolveWithinRoot above.
		info, err := os.Stat(resolvedWd)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrInvalidWorkingDir, err)
		}
		if !info.IsDir() {
			return nil, fmt.Errorf("%w: %q is not a directory", ErrInvalidWorkingDir, resolvedWd)
		}
		opts = append(opts, session.WithWorkingDir(resolvedWd))
	}

	if sessionTemplate.Permissions != nil {
		opts = append(opts, session.WithPermissions(sessionTemplate.Permissions))
	}
	if attributes := sessionTemplate.AttributesSnapshot(); len(attributes) > 0 {
		opts = append(opts, session.WithAttributes(attributes))
	}

	sess := session.New(opts...)

	// Copy model-related fields from the template so callers can pin a
	// specific model when creating a session over the API. The runtime
	// will pick these up the first time it is built for the session
	// (see runtimeForSession). Callers that want a model to also appear
	// in the picker history should include it in CustomModelsUsed.
	overrides, customModels := sessionTemplate.ModelStateSnapshot()
	sess.ReplaceModelState(overrides, customModels)

	if err := sm.sessionStore.AddSession(ctx, sess); err != nil {
		return nil, err
	}

	// The caller expressed no safety choice (no explicit policy, no legacy
	// tools_approved): the author-declared YAML defaults may seed the mode,
	// but they are only known once the team is loaded for the first run.
	// Mark the session so the first runtime build applies them exactly once
	// (see applyAuthorSafetyDefault); a template-supplied choice stands as-is.
	if sess.GetSafetyPolicy() == "" {
		sm.pendingSafetyDefaults.Store(sess.ID, struct{}{})
	}

	return sess, nil
}

// workingDirRoot returns the absolute containment root for user-supplied
// session working directories, or "" when none was configured and the API
// is intentionally unrestricted. A configured root that trims to empty
// (e.g. an unresolved shell variable) is a misconfiguration: the operator
// asked for containment, so it fails loudly instead of silently disabling
// the protection. runConfig.WorkingDir is deliberately never consulted:
// it is a default cwd for tools, not a security boundary (#3788).
func (sm *SessionManager) workingDirRoot() (string, error) {
	if sm.sessionWorkingDirRoot == "" {
		return "", nil
	}
	root := strings.TrimSpace(sm.sessionWorkingDirRoot)
	if root == "" {
		return "", errors.New("session working-dir root is empty after trimming whitespace")
	}
	return filepath.Abs(root)
}

// resolveWithinRoot enforces the opt-in containment of user-supplied
// session working directories (go/path-injection, CodeQL alert #57).
// When a root is configured (WithSessionWorkingDirRoot), root and
// candidate are both canonicalised via filepath.EvalSymlinks and
// inclusion is checked component-wise on the filepath.Rel result — never
// a raw prefix comparison — so ".." traversal, absolute escapes and
// symlinks pointing outside the root are all rejected; the canonicalised
// path is returned for storage. Without a root, absPath is returned
// untouched: arbitrary host directories are the intended,
// backwards-compatible default, and neither the process cwd nor
// --working-dir may serve as an implicit boundary (#3788).
// Failures caused by the submitted path wrap ErrInvalidWorkingDir;
// a broken configured root does not.
func (sm *SessionManager) resolveWithinRoot(absPath string) (string, error) {
	root, err := sm.workingDirRoot()
	if err != nil {
		return "", err
	}
	if root == "" {
		return absPath, nil
	}
	resolvedPath, err := filepath.EvalSymlinks(absPath)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrInvalidWorkingDir, err)
	}
	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(resolvedRoot, resolvedPath)
	// IsLocal accepts "." (the root itself) and any descendant, and
	// rejects "", absolute paths and anything whose first component is
	// ".." — without misclassifying siblings like "..foo".
	if err != nil || !filepath.IsLocal(rel) {
		return "", fmt.Errorf("%w: %q is outside the permitted root %q", ErrInvalidWorkingDir, absPath, root)
	}
	return resolvedPath, nil
}

// Sentinel errors returned by ForkSession. Matched via errors.Is by
// the HTTP handler to classify failures as 400 vs 500, so the messages
// can be reworded safely.
var (
	ErrForkOutOfRange   = errors.New("fork user-message index out of range")
	ErrForkInSubSession = errors.New("fork user-message index falls inside a sub-session")
)

// ForkSession creates a new session whose history is a deep copy of
// the parent session up to (but excluding) the Nth user message, with
// a fork-numbered title ("<parent> (fork N)"). userMessageOrdinal
// counts user-role messages in the flat list returned by
// Session.GetAllMessages.
//
// The read-then-write of the session store is serialised under sm.mux
// to keep two concurrent forks on the same parent from racing on the
// auto-numbered title.
func (sm *SessionManager) ForkSession(ctx context.Context, sessionID string, userMessageOrdinal int) (*session.Session, error) {
	sm.mux.Lock()
	defer sm.mux.Unlock()

	parent, err := sm.sessionStore.GetSession(ctx, sessionID)
	if err != nil {
		return nil, err
	}

	itemIndex, err := userMessageOrdinalToItemIndex(parent, userMessageOrdinal)
	if err != nil {
		return nil, err
	}

	forked, err := session.ForkSession(parent, itemIndex)
	if err != nil {
		return nil, err
	}

	// Sibling-aware title so repeated forks of the same parent get
	// (fork 1), (fork 2), … instead of colliding on (fork 1).
	siblingTitles, err := sm.forkSiblingTitles(ctx)
	if err != nil {
		return nil, err
	}
	parentTitle := parent.TitleState()
	forked.SetDerivedTitle(session.NextForkTitle(parentTitle.Title, siblingTitles), parentTitle)

	if err := sm.sessionStore.AddSession(ctx, forked); err != nil {
		return nil, err
	}
	return forked, nil
}

func (sm *SessionManager) forkSiblingTitles(ctx context.Context) ([]string, error) {
	titles, err := session.GetSessionTitles(ctx, sm.sessionStore)
	if !errors.Is(err, runtime.ErrUnsupported) {
		return titles, err
	}

	sessions, err := sm.sessionStore.GetSessions(ctx)
	if err != nil {
		return nil, err
	}
	titles = make([]string, 0, len(sessions))
	for _, sess := range sessions {
		if sess.ParentID == "" {
			titles = append(titles, sess.TitleSnapshot())
		}
	}
	return titles, nil
}

// userMessageOrdinalToItemIndex maps a 0-based user-message ordinal
// into an index in the parent's Session.Messages Item slice. Returns
// ErrForkOutOfRange or ErrForkInSubSession on invalid input.
//
// It walks a MessagesSnapshot rather than s.Messages directly: s is the
// live, shared session pointer returned by InMemorySessionStore.GetSession,
// which a concurrent HTTP AddMessage or the runtime's own compaction can
// still be mutating while ForkSession runs.
func userMessageOrdinalToItemIndex(s *session.Session, ordinal int) (int, error) {
	if ordinal < 0 {
		return 0, fmt.Errorf("%w: %d", ErrForkOutOfRange, ordinal)
	}
	items := s.MessagesSnapshot()
	seen := 0
	for i, item := range items {
		switch {
		case item.IsMessage():
			if item.Message.Message.Role != chat.MessageRoleUser {
				continue
			}
			if seen == ordinal {
				return i, nil
			}
			seen++
		case item.IsSubSession():
			subCount := countUserMessages(item.SubSession.GetAllMessages())
			if subCount > 0 && ordinal-seen < subCount {
				return 0, fmt.Errorf("%w at ordinal %d", ErrForkInSubSession, ordinal)
			}
			seen += subCount
		}
	}
	return 0, fmt.Errorf("%w: %d", ErrForkOutOfRange, ordinal)
}

func countUserMessages(msgs []session.Message) int {
	n := 0
	for _, m := range msgs {
		if m.Message.Role == chat.MessageRoleUser {
			n++
		}
	}
	return n
}

// GetSessions retrieves all sessions.
func (sm *SessionManager) GetSessions(ctx context.Context) ([]*session.Session, error) {
	sessions, err := sm.sessionStore.GetSessions(ctx)
	if err != nil {
		return nil, err
	}
	return sessions, nil
}

// DeleteSession deletes a session by ID. It cancels the runtime context and
// removes the session from all registries. Callers that need to wait for
// the stream to fully stop should call WaitStopped afterwards. The runtime and
// toolsets the server built for the session are released in the background once
// the stream has ended; WaitStopped does not wait for that.
func (sm *SessionManager) DeleteSession(ctx context.Context, sessionID string) error {
	return sm.deleteSession(ctx, sessionID, true)
}

type deleteSessionFunc func(context.Context, string) error

func runBatchDelete(ctx context.Context, sessionIDs []string, deleteSession deleteSessionFunc) (int, []string) {
	deleted := 0
	var failed []string
	for _, sessionID := range sessionIDs {
		if err := deleteSession(ctx, sessionID); err != nil {
			failed = append(failed, sessionID)
		} else {
			deleted++
		}
	}
	return deleted, failed
}

func (sm *SessionManager) deleteSession(ctx context.Context, sessionID string, trackStopped bool) error {
	sm.mux.Lock()
	sess, err := sm.sessionStore.GetSession(ctx, sessionID)
	if err != nil {
		sm.mux.Unlock()
		return err
	}
	sessionRuntime, active := sm.runtimeSessions.Load(sess.ID)
	if !active {
		if err := sm.sessionStore.DeleteSession(ctx, sessionID); err != nil {
			sm.mux.Unlock()
			return err
		}
		sm.finishSessionDeletion(ctx, sess.ID, nil, trackStopped)
		sm.mux.Unlock()
		return nil
	}
	sessionRuntime.deleting.Store(true)
	sessionRuntime.deleteInFlight++
	if sessionRuntime.deleteDone == nil {
		sessionRuntime.deleteDone = make(chan struct{})
	}
	sm.mux.Unlock()

	sessionRuntime.modelSwitch.Lock()
	if err := sm.sessionStore.DeleteSession(ctx, sessionID); err != nil {
		sessionRuntime.modelSwitch.Unlock()
		sm.mux.Lock()
		sessionRuntime.deleteInFlight--
		if sessionRuntime.deleteInFlight == 0 {
			if !sessionRuntime.deleted.Load() {
				sessionRuntime.deleting.Store(false)
				ch := sessionRuntime.deleteDone
				for r := sessionRuntime; r != nil; {
					next := r.replacedBy
					if next == nil || next.awaitingDelete != ch {
						break
					}
					r.replacedBy = nil
					next.awaitingDelete = nil
					r = next
				}
			}
			if sessionRuntime.deleteDone != nil {
				close(sessionRuntime.deleteDone)
				sessionRuntime.deleteDone = nil
			}
		}
		sm.mux.Unlock()
		sm.finishDetach(sess.ID, sessionRuntime)
		return err
	}
	sessionRuntime.deleted.Store(true)
	sessionRuntime.modelSwitch.Unlock()
	if sm.afterStoreDelete != nil {
		sm.afterStoreDelete()
	}

	sm.mux.Lock()
	defer sm.mux.Unlock()
	sm.finishSessionDeletion(ctx, sess.ID, sessionRuntime, trackStopped)
	sessionRuntime.deleteInFlight--
	if sessionRuntime.deleteDone != nil {
		close(sessionRuntime.deleteDone)
		sessionRuntime.deleteDone = nil
	}
	return nil
}

// finishSessionDeletion removes manager state after the store row is gone.
// The caller holds sm.mux.
func (sm *SessionManager) finishSessionDeletion(ctx context.Context, sessionID string, sessionRuntime *activeRuntimes, trackStopped bool) {
	if sessionRuntime != nil {
		for r := sessionRuntime.replacedBy; r != nil; {
			next := r.replacedBy
			r.replacedBy = nil
			r.awaitingDelete = nil
			sm.clearDeletedReplacementLocked(sessionID, r)
			r = next
		}
		sessionRuntime.replacedBy = nil
		sessionRuntime.awaitingDelete = nil
		// Server-owned runtimes (done == nil) carry the manager's own
		// elicitation sink (see runtimeForSession); clear it so a detached
		// background job that elicits after this point hits the runtime's
		// headless fast-decline path ("no sink means no UI") and terminates,
		// instead of parking a waiter forever on a request nobody can answer
		// or route anymore. Attached runtimes' sinks belong to their embedder
		// (pkg/app) and outlive this session, so they are left alone.
		if sessionRuntime.done == nil {
			if sub, ok := sessionRuntime.runtime.(runtime.ElicitationRequestSubscriber); ok {
				sub.OnElicitationRequest(nil)
			}
			sessionRuntime.runtime.OnBackgroundEvent(nil)
		}
		if sessionRuntime.cancel != nil {
			sessionRuntime.cancel()
		}
		sessionRuntime.cancelTitleJob()
		if current, ok := sm.runtimeSessions.Load(sessionID); ok && current == sessionRuntime {
			sm.runtimeSessions.Delete(sessionID)
		}
		if trackStopped {
			sm.deletedSessions.Store(sessionID, sessionRuntime)
		}
		// Attached runtimes (done != nil) are stopped by their embedder.
		serverOwned := sessionRuntime.done == nil
		if trackStopped || serverOwned {
			// Detached from the request: teardown must outlive it.
			ctx = context.WithoutCancel(ctx)
			go func() {
				// Background cleanup prevents leaks when the caller omits ?wait=true.
				ended := awaitStreamIdle(sessionRuntime, releaseStreamWait)
				if trackStopped {
					sm.deletedSessions.Delete(sessionID)
				}
				if serverOwned {
					if !ended {
						slog.WarnContext(ctx, "Releasing runtime of deleted session while its stream is still running", "session_id", sessionID)
					}
					releaseRuntime(ctx, sessionID, sessionRuntime)
				}
			}()
		}
	}
	sm.dropEventLog(sessionID)
	sm.followUpInjectors.Delete(sessionID)
	sm.followUpKeys.Delete(sessionID)
	sm.pendingSafetyDefaults.Delete(sessionID)
}

// WaitStopped blocks until the session's runtime stream goroutine has fully
// exited (streaming mutex released), the timeout fires, or ctx is cancelled
// (e.g. client disconnect). It should be called after DeleteSession.
// Returns nil when the stream has stopped.
func (sm *SessionManager) WaitStopped(ctx context.Context, sessionID string, timeout time.Duration) error {
	rs, ok := sm.deletedSessions.Load(sessionID)
	if !ok {
		return nil // already cleaned up
	}

	deadline := time.After(timeout)
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()

	for {
		if rs.streaming.TryLock() {
			rs.streaming.Unlock()
			sm.deletedSessions.Delete(sessionID)
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline:
			return fmt.Errorf("timeout waiting for session %s to stop", sessionID)
		case <-ticker.C:
		}
	}
}

// ErrSessionBusy is returned when a session is already processing a request.
var ErrSessionBusy = errors.New("session is already processing a request")

var (
	ErrAgentNotFound          = errors.New("agent source not found")
	ErrAgentSourceUnavailable = errors.New("agent source unavailable")
)

// RunSession runs a session with the given messages.
//
// When modelOverride is non-empty, it is applied to the session's current
// agent before any user messages are appended (and persisted by the
// session metadata update that follows) so the override is in effect for this turn and
// every subsequent one. Validation happens before the messages are
// recorded so a bad ref does not leave an orphaned user message in the
// history.
func (sm *SessionManager) RunSession(ctx context.Context, sessionID, agentFilename, currentAgent string, messages []api.Message, modelOverride string) (<-chan runtime.Event, error) {
	return sm.runSession(ctx, sessionID, agentFilename, currentAgent, messages, modelOverride, false)
}

func (sm *SessionManager) runSession(ctx context.Context, sessionID, agentFilename, currentAgent string, messages []api.Message, modelOverride string, apps bool) (<-chan runtime.Event, error) {
	sm.mux.Lock()
	runtimeSession, exists := sm.runtimeSessions.Load(sessionID)

	streamCtx, cancel := context.WithCancel(ctx)
	var (
		sess     *session.Session
		titleGen *sessiontitle.Generator
		err      error
	)
	if !exists {
		sess, err = sm.sessionStore.GetSession(ctx, sessionID)
		if err != nil {
			sm.mux.Unlock()
			cancel()
			return nil, err
		}

		var rt runtime.Runtime
		var sessionTeam *team.Team
		var opts []runtime.Opt
		if apps {
			opts = append(opts, runtime.WithMCPApps())
		}
		rt, titleGen, sessionTeam, err = sm.runtimeForSession(ctx, sess, agentFilename, currentAgent, sm.runConfig, opts...)
		if err != nil {
			sm.mux.Unlock()
			cancel()
			return nil, err
		}
		runtimeSession = &activeRuntimes{
			mcpApps:  apps,
			runtime:  rt,
			team:     sessionTeam,
			cancel:   cancel,
			session:  sess,
			titleGen: titleGen,
		}
		sm.runtimeSessions.Store(sessionID, runtimeSession)
		sm.registerRecallHandler(sessionID, rt)
		sm.markReady()
	} else {
		if runtimeSession.closing.Load() {
			// The owning view was closed and the entry is only kept until its
			// stream stops (see RuntimeAttachment.Detach): do not start a new
			// turn on a session that is being detached.
			sm.mux.Unlock()
			cancel()
			return nil, ErrSessionNotRunning
		}
		titleGen = runtimeSession.titleGen
	}

	// Reject the request immediately if the session is already streaming.
	// This prevents interleaving user messages while a tool call is in
	// progress, which would produce a tool_use without a matching
	// tool_result and cause provider errors.
	if !runtimeSession.streaming.TryLock() {
		sm.mux.Unlock()
		cancel()
		return nil, ErrSessionBusy
	}
	// Track the current stream's cancel so DeleteSession aborts it — but only
	// for server-owned entries. Attached runtimes (done != nil) keep their
	// attach-lifetime cancel: DELETE must cancel the attach context, not the
	// in-flight stream, which WaitStopped waits on to end naturally.
	if runtimeSession.done == nil {
		runtimeSession.cancel = cancel
	}
	sm.mux.Unlock()

	// Model mutation may perform provider I/O. Coordinate it per session,
	// outside sm.mux, while streaming excludes both direct and managed runs.
	if sm.beforeRunModelSwitch != nil {
		sm.beforeRunModelSwitch()
	}
	runtimeSession.modelSwitch.Lock()
	var committed func(*session.Session)
	modelSwitchLocked := true
	unlockModelSwitch := func() {
		if modelSwitchLocked {
			modelSwitchLocked = false
			runtimeSession.unlockModelSwitch(committed)
		}
	}
	defer unlockModelSwitch()

	if !sm.runtimeActive(sessionID, runtimeSession) {
		runtimeSession.unlockStream(sm, sessionID)
		cancel()
		return nil, ErrSessionNotRunning
	}

	if exists {
		sess = runtimeSession.session
	}

	// Apply the model override (if any) before appending the user
	// messages so that an invalid ref does not leave an orphaned user
	// message in the history. The streaming and modelSwitch locks keep the
	// runtime, persisted snapshot, live session, and rollback in one transaction.
	var overrideAgent string
	if modelOverride != "" {
		overrideAgent = runtimeSession.runtime.CurrentAgentName(ctx)
	}
	undoModelOverride, err := sm.applyRunModelOverride(ctx, runtimeSession, overrideAgent, modelOverride)
	if err != nil {
		runtimeSession.unlockStream(sm, sessionID)
		cancel()
		return nil, err
	}

	if modelOverride != "" {
		if err := ctx.Err(); err != nil {
			undoModelOverride(context.WithoutCancel(ctx))
			runtimeSession.unlockStream(sm, sessionID)
			cancel()
			return nil, err
		}
	}
	if err := sm.applyAgentSwitchCommands(ctx, runtimeSession.runtime, sess, messages); err != nil {
		undoModelOverride(context.WithoutCancel(ctx))
		runtimeSession.unlockStream(sm, sessionID)
		cancel()
		return nil, err
	}

	// Now that we hold the streaming lock, it is safe to mutate the session.
	for _, msg := range messages {
		sess.AddMessage(session.UserMessage(msg.Content, msg.MultiContent...))
	}

	if err := session.UpdateTurnMetadata(ctx, sm.sessionStore, sess, false); err != nil {
		undoModelOverride(context.WithoutCancel(ctx))
		runtimeSession.unlockStream(sm, sessionID)
		cancel()
		return nil, err
	}
	if modelOverride != "" {
		committed = func(s *session.Session) { s.SetAgentModelOverride(overrideAgent, modelOverride) }
	}

	// Update the session pointer so the runtime sees the latest messages.
	runtimeSession.session = sess
	unlockModelSwitch()

	streamChan := make(chan runtime.Event)

	startState := sess.TitleState()
	rootStarted := make(chan struct{})
	// Room for an initial title and the refinement it can chain into.
	titleEvents := make(chan runtime.Event, 2)
	titleStarted := sm.startAutoTitle(ctx, runtimeSession, sess, rootStarted, titleEvents)

	go func() {
		// Defers run LIFO: close(streamChan) last, so by the time the
		// consumer's range loop terminates, streaming.Unlock has already
		// fired. Otherwise a caller that immediately calls RunSession
		// after draining the channel can race the Unlock and spuriously
		// see ErrSessionBusy.
		defer close(streamChan)
		defer cancel()
		defer runtimeSession.unlockStream(sm, sessionID)
		// A stream can end without a root start, including on cancellation.
		releaseTitle := sync.OnceFunc(func() { close(rootStarted) })
		defer releaseTitle()

		if startState.Title != "" {
			// Re-emit the existing title so late-joining SSE consumers
			// and boards can pick it up without an extra API call.
			if !sendStreamEvent(streamCtx, streamChan, runtime.SessionTitleVersioned(sess.ID, startState.Title, startState.Version, startState.Source)) {
				return
			}
		}

		stream := runtimeSession.runtime.RunStream(streamCtx, sess)
		// Teardown must finish before the deferred streaming.Unlock.
		defer func(events <-chan runtime.Event) {
			cancel()
			for range events {
			}
		}(stream)
		for stream != nil {
			select {
			case event := <-titleEvents:
				if !sendStreamEvent(streamCtx, streamChan, event) {
					return
				}
			case event, ok := <-stream:
				if !ok {
					stream = nil
					continue
				}
				if _, isApp := event.(*runtime.MCPAppEvent); isApp && !apps {
					continue
				}
				if streamCtx.Err() != nil || !sendStreamEvent(streamCtx, streamChan, event) {
					return
				}
				if ss, ok := event.(*runtime.StreamStartedEvent); ok && (ss.SessionID == "" || ss.SessionID == sess.ID) {
					releaseTitle()
					if !titleStarted && (runtimeSession.done == nil || titleGen != nil) && !runtimeSession.hasInitialTitleJob() && sess.TitleSnapshot() == "" {
						event := runtime.SessionTitle(sess.ID, "")
						sm.appendTitleEvent(runtimeSession, sess.ID, event)
						if !sendStreamEvent(streamCtx, streamChan, event) {
							return
						}
					}
				}
			}
		}
		// Later results remain available on the session's replay log.
	drain:
		for {
			select {
			case event := <-titleEvents:
				if !sendStreamEvent(streamCtx, streamChan, event) {
					return
				}
			default:
				break drain
			}
		}
		// Steer and follow-up messages can reach the refinement turn mid-stream.
		if sess.TitleState().Source == session.TitleSourceAuto {
			sm.startAutoTitle(ctx, runtimeSession, sess, rootStarted, titleEvents)
		}

		if err := sm.persistActiveSession(ctx, sessionID, runtimeSession, sess); err != nil {
			return
		}
	}()

	return streamChan, nil
}

func sendStreamEvent(ctx context.Context, events chan<- runtime.Event, event runtime.Event) bool {
	select {
	case events <- event:
		return true
	case <-ctx.Done():
		return false
	}
}

func (sm *SessionManager) runtimeActive(sessionID string, rs *activeRuntimes) bool {
	if rs.deleting.Load() || rs.closing.Load() {
		return false
	}
	active, ok := sm.runtimeSessions.Load(sessionID)
	return ok && active == rs
}

// ResumeSession resumes a paused session with an optional rejection reason or tool name.
func (sm *SessionManager) ResumeSession(ctx context.Context, sessionID, confirmation, reason, toolName string) error {
	rt, exists := sm.runtimeSessions.Load(sessionID)
	if !exists {
		return errors.New("session not found")
	}

	rt.modelSwitch.Lock()
	var committed func(*session.Session)
	defer func() {
		rt.unlockModelSwitch(committed)
	}()
	if !sm.runtimeActive(sessionID, rt) {
		return ErrSessionNotRunning
	}

	// Mirror + persist mid-turn session mutations synchronously — the
	// runtime only stores session metadata when a run starts. Legacy verbs
	// (approve-session, approve-safe, approve-safer) are normalized
	// so old clients keep working.
	resumeType := runtime.NormalizeResumeType(runtime.ResumeType(confirmation))
	if rt.session != nil {
		var (
			rollback    func()
			applyCommit func(*session.Session)
		)
		switch resumeType {
		case runtime.ResumeTypeApproveBalanced:
			oldPolicy, oldPrior := rt.session.GetSafetyPolicy(), rt.session.GetPriorSafetyPolicy()
			dirtyBefore := rt.session.CaptureDirtyState()
			rt.session.SetSafetyPolicy(session.SafetyPolicyBalanced)
			rollback = func() {
				rt.session.RollbackSafetyState(oldPolicy, oldPrior, dirtyBefore)
			}
			applyCommit = func(s *session.Session) { s.SetSafetyPolicy(session.SafetyPolicyBalanced) }
		case runtime.ResumeTypeApproveAutonomous:
			oldPolicy, oldPrior := rt.session.GetSafetyPolicy(), rt.session.GetPriorSafetyPolicy()
			dirtyBefore := rt.session.CaptureDirtyState()
			rt.session.SetSafetyPolicy(session.SafetyPolicyAutonomous)
			rollback = func() {
				rt.session.RollbackSafetyState(oldPolicy, oldPrior, dirtyBefore)
			}
			applyCommit = func(s *session.Session) { s.SetSafetyPolicy(session.SafetyPolicyAutonomous) }
		case runtime.ResumeTypeApproveTool:
			// Skip when toolName is empty — the dispatcher's own
			// fallback (pending tool call name) isn't reachable here.
			if toolName != "" {
				oldPerms := rt.session.ClonePermissions()
				dirtyBefore := rt.session.CaptureDirtyState()
				rt.session.AppendPermissionAllow(toolName)
				rollback = func() {
					rt.session.RollbackPermissions(oldPerms, dirtyBefore)
				}
				applyCommit = func(s *session.Session) { s.AppendPermissionAllow(toolName) }
			}
		}
		if applyCommit != nil {
			if err := session.UpdateTurnMetadata(ctx, sm.sessionStore, rt.session, false); err != nil {
				if rollback != nil {
					rollback()
				}
				slog.WarnContext(ctx, "failed to persist mid-turn session state",
					"session_id", sessionID, "confirmation", confirmation, "err", err)
				// The session-wide verbs make the runtime reapply the change
				// to the live session, which would undo the rollback. Approve
				// only the pending call.
				resumeType = runtime.ResumeTypeApprove
			} else {
				committed = applyCommit
			}
		}
	}

	rt.runtime.Resume(ctx, runtime.ResumeRequest{
		Type:     resumeType,
		Reason:   reason,
		ToolName: toolName,
	})
	return nil
}

// SteerSession enqueues user messages for mid-turn injection into a running
// session. The messages are picked up by the agent loop after the current tool
// calls finish but before the next LLM call. Returns an error if the session
// is not actively running or if the steer buffer is full.
func (sm *SessionManager) SteerSession(ctx context.Context, sessionID string, messages []api.Message) error {
	rt, exists := sm.runtimeSessions.Load(sessionID)
	if !exists || rt.closing.Load() {
		return ErrSessionNotRunning
	}

	for _, msg := range messages {
		if err := rt.runtime.Steer(ctx, runtime.QueuedMessage{
			Content:      msg.Content,
			MultiContent: msg.MultiContent,
		}); err != nil {
			return err
		}
	}

	return nil
}

// FollowUpSession enqueues user messages for end-of-turn processing in a
// running session. Each message is popped one at a time after the current
// turn finishes, giving each follow-up a full undivided agent turn.
//
// idempotencyKey, when non-empty, makes the call safe to retry: if a request
// with the same key already landed for this session, this one is a no-op and
// returns duplicate=true. The reservation is rolled back if delivery fails, so
// a genuine failure stays retryable.
//
// When a follow-up injector is registered for the session (the --listen
// control plane attaches one for the TUI App), messages are delivered through
// it: the App submits them as normal user input, which starts a turn even when
// the agent is idle and streams events to the TUI and every SSE subscriber.
// The returned streaming flag is true in this case because a turn is (or is
// about to be) running.
//
// Without an injector (headless server-owned sessions) the messages go to the
// runtime follow-up queue. If no stream is currently running the messages are
// still enqueued but are not consumed until the next RunSession starts a
// stream; the returned boolean indicates whether a stream is active.
func (sm *SessionManager) FollowUpSession(ctx context.Context, sessionID string, messages []api.Message, idempotencyKey string) (streaming, duplicate bool, err error) {
	rt, exists := sm.runtimeSessions.Load(sessionID)
	if !exists || rt.closing.Load() {
		return false, false, ErrSessionNotRunning
	}

	if idempotencyKey != "" {
		cache, _ := sm.followUpKeys.LoadOrStore(sessionID, newIdempotencyCache(defaultIdempotencyCapacity))
		if cache.reserve(idempotencyKey) {
			return false, true, nil
		}
		// Roll the reservation back if we end up returning an error, so the
		// caller can safely retry a failed request with the same key.
		defer func() {
			if err != nil {
				cache.release(idempotencyKey)
			}
		}()
	}

	// Attached session: hand the follow-up to its owner (the TUI App) so a
	// real turn starts and events reach all subscribers.
	if inject, ok := sm.followUpInjectors.Load(sessionID); ok {
		for _, msg := range messages {
			inject(ctx, msg.Content)
		}
		return true, false, nil
	}

	for _, msg := range messages {
		if err := rt.runtime.FollowUp(ctx, runtime.QueuedMessage{
			Content:      msg.Content,
			MultiContent: msg.MultiContent,
		}); err != nil {
			return false, false, err
		}
	}

	// Probe streaming state so the caller knows whether the follow-up
	// will be consumed by the current turn or sit idle until the next.
	// unlockStream (not a plain Unlock) also completes a detach that landed
	// while this probe held the guard (see finishDetach).
	streaming = !rt.streaming.TryLock()
	if !streaming {
		rt.unlockStream(sm, sessionID)
	}

	return streaming, false, nil
}

func (sm *SessionManager) recallSession(ctx context.Context, sessionID string, msg runtime.QueuedMessage) error {
	if inject, ok := sm.followUpInjectors.Load(sessionID); ok {
		inject(runtime.WithRecall(ctx, msg.Recall), msg.Content)
		return nil
	}

	rt, exists := sm.runtimeSessions.Load(sessionID)
	if !exists || rt.closing.Load() {
		return ErrSessionNotRunning
	}
	rt.snapshotBoundary.Lock()
	acquired := rt.streaming.TryLock()
	rt.snapshotBoundary.Unlock()
	if !acquired {
		return rt.runtime.Steer(ctx, msg)
	}

	runCtx, runCancel := context.WithCancel(context.WithoutCancel(ctx))
	rt.modelSwitch.Lock()
	if !sm.runtimeActive(sessionID, rt) {
		rt.modelSwitch.Unlock()
		rt.unlockStream(sm, sessionID)
		runCancel()
		return ErrSessionNotRunning
	}
	sess := rt.session
	if sess == nil {
		var err error
		sess, err = sm.sessionStore.GetSession(ctx, sessionID)
		if err != nil {
			rt.modelSwitch.Unlock()
			rt.unlockStream(sm, sessionID)
			runCancel()
			return err
		}
	}
	recalled := session.UserMessage(msg.Content, msg.MultiContent...)
	recalled.Message.Recall = msg.Recall
	sess.AddMessage(recalled)
	if err := session.UpdateTurnMetadata(ctx, sm.sessionStore, sess, false); err != nil {
		rt.modelSwitch.Unlock()
		rt.unlockStream(sm, sessionID)
		runCancel()
		return err
	}
	rt.session = sess
	// Same rule as RunSession: never clobber an attached runtime's
	// attach-lifetime cancel with a per-stream cancel.
	if rt.done == nil {
		rt.cancel = runCancel
	}
	rt.modelSwitch.Unlock()

	sm.ensureEventLog(sessionID)
	_, skipMirroredElicitation := rt.runtime.(elicitationSinkMirror)
	go func() {
		defer rt.unlockStream(sm, sessionID)
		defer runCancel()
		// Merge before appending so replay sequence numbers name merged events.
		// The log must still get the events emitted while the run is torn
		// down, hence the uncancelled context.
		stream := eventmerge.Coalesce(context.WithoutCancel(runCtx), rt.runtime.RunStream(runCtx, sess), sm.streamCoalesceWindow)
		for event := range stream {
			// Already appended exactly once via the OnElicitationRequest
			// sink (see runtimeForSession); skip the best-effort RunStream
			// mirror copy so the event log doesn't carry the same request
			// twice (#3584).
			if _, isElicitation := event.(*runtime.ElicitationRequestEvent); isElicitation && skipMirroredElicitation {
				continue
			}
			if _, app := event.(*runtime.MCPAppEvent); app {
				continue // Host-only payloads never enter the replay log.
			}
			sm.appendSessionEvent(sessionID, event)
		}
		if err := sm.persistActiveSession(context.WithoutCancel(ctx), sessionID, rt, sess); err != nil && !errors.Is(err, ErrSessionNotRunning) {
			slog.WarnContext(ctx, "Failed to persist recalled session", "session_id", sessionID, "error", err)
		}
	}()

	return nil
}

// ResumeElicitation resumes an elicitation request. elicitationID is
// additive: pass "" to fall back to resolving the sole pending request.
func (sm *SessionManager) ResumeElicitation(ctx context.Context, sessionID, action string, content map[string]any, elicitationID string) error {
	sm.mux.Lock()
	defer sm.mux.Unlock()
	rt, exists := sm.runtimeSessions.Load(sessionID)
	if !exists {
		return errors.New("session not found")
	}

	return rt.runtime.ResumeElicitation(ctx, tools.ElicitationAction(action), content, elicitationID)
}

// ToggleToolApproval toggles the legacy blanket tool approval for a
// session. Routed through the safety mode (see [session.Session.ToggleYolo])
// so the two signals cannot disagree, a toggle-off genuinely revokes the
// blanket approval, and an explicit Balanced/Strict choice survives a
// toggle round-trip.
func (sm *SessionManager) ToggleToolApproval(ctx context.Context, sessionID string) error {
	sm.mux.Lock()
	rt, active := sm.runtimeSessions.Load(sessionID)
	if active && rt.session != nil {
		sess := rt.session
		sm.mux.Unlock()
		var dirtyBefore session.DirtyMarker
		return sm.updateActiveSession(ctx, sessionID, rt, sess, func() {
			dirtyBefore = sess.CaptureDirtyState()
			sess.ToggleYolo()
		}, func() {
			sess.RollbackToggleYolo(dirtyBefore)
		}, func() func(*session.Session) {
			policy, prior := sess.GetSafetyPolicy(), sess.GetPriorSafetyPolicy()
			return func(s *session.Session) { s.RestoreSafetyState(policy, prior) }
		})
	}
	defer sm.mux.Unlock()

	sess, err := sm.sessionStore.GetSession(ctx, sessionID)
	if err != nil {
		return err
	}
	sess.ToggleYolo()
	return session.UpdateTurnMetadata(ctx, sm.sessionStore, sess, false)
}

// SetSessionSafetyPolicy updates the SafetyPolicy for a session.
func (sm *SessionManager) SetSessionSafetyPolicy(ctx context.Context, sessionID string, policy session.SafetyPolicy) error {
	if !policy.IsValid() {
		return fmt.Errorf("invalid safety_policy: %q", policy)
	}
	sm.mux.Lock()
	rt, active := sm.runtimeSessions.Load(sessionID)
	if active && rt.session != nil {
		sess := rt.session
		sm.mux.Unlock()
		var oldPolicy, oldPrior session.SafetyPolicy
		var dirtyBefore session.DirtyMarker
		return sm.updateActiveSession(ctx, sessionID, rt, sess, func() {
			dirtyBefore = sess.CaptureDirtyState()
			oldPolicy, oldPrior = sess.GetSafetyPolicy(), sess.GetPriorSafetyPolicy()
			sess.SetSafetyPolicy(policy)
		}, func() {
			sess.RollbackSafetyState(oldPolicy, oldPrior, dirtyBefore)
		}, func() func(*session.Session) {
			return func(s *session.Session) { s.SetSafetyPolicy(policy) }
		})
	}
	defer sm.mux.Unlock()

	sess, err := sm.sessionStore.GetSession(ctx, sessionID)
	if err != nil {
		return err
	}
	sess.SetSafetyPolicy(policy)
	return session.UpdateTurnMetadata(ctx, sm.sessionStore, sess, false)
}

// UpdateSessionPermissions updates the permissions for a session.
func (sm *SessionManager) UpdateSessionPermissions(ctx context.Context, sessionID string, perms *session.PermissionsConfig) error {
	sm.mux.Lock()
	rt, active := sm.runtimeSessions.Load(sessionID)
	if active && rt.session != nil {
		sess := rt.session
		sm.mux.Unlock()
		var oldPerms *session.PermissionsConfig
		var dirtyBefore session.DirtyMarker
		return sm.updateActiveSession(ctx, sessionID, rt, sess, func() {
			dirtyBefore = sess.CaptureDirtyState()
			oldPerms = sess.ClonePermissions()
			sess.SetPermissions(perms)
		}, func() {
			sess.RollbackPermissions(oldPerms, dirtyBefore)
		}, func() func(*session.Session) {
			cloned := perms.Clone()
			return func(s *session.Session) { s.SetPermissions(cloned) }
		})
	}
	defer sm.mux.Unlock()

	sess, err := sm.sessionStore.GetSession(ctx, sessionID)
	if err != nil {
		return err
	}
	sess.SetPermissions(perms)
	return session.UpdateTurnMetadata(ctx, sm.sessionStore, sess, false)
}

func (sm *SessionManager) persistActiveSession(ctx context.Context, sessionID string, rt *activeRuntimes, sess *session.Session) error {
	return sm.updateActiveSession(ctx, sessionID, rt, sess, nil, nil, nil)
}

func (sm *SessionManager) updateActiveSession(ctx context.Context, sessionID string, rt *activeRuntimes, sess *session.Session, update, rollback func(), commit func() func(*session.Session)) error {
	if sm.beforePersistActiveSession != nil {
		sm.beforePersistActiveSession()
	}
	rt.modelSwitch.Lock()
	var committed func(*session.Session)
	defer func() {
		rt.unlockModelSwitch(committed)
	}()
	if !sm.runtimeActive(sessionID, rt) || rt.session != sess {
		return ErrSessionNotRunning
	}
	if update != nil {
		update()
	}
	if err := session.UpdateTurnMetadata(ctx, sm.sessionStore, sess, false); err != nil {
		if rollback != nil {
			rollback()
		}
		return err
	}
	if commit != nil {
		committed = commit()
	}
	return nil
}

// UpdateSessionTitle updates the title for a session.
func (sm *SessionManager) UpdateSessionTitle(ctx context.Context, sessionID, title string) error {
	_, err := sm.UpdateSessionTitleWithState(ctx, sessionID, title)
	return err
}

// UpdateSessionTitleWithState updates the title for a session as manual and
// returns the committed title state.
func (sm *SessionManager) UpdateSessionTitleWithState(ctx context.Context, sessionID, title string) (session.TitleState, error) {
	sm.mux.Lock()
	rt, active := sm.runtimeSessions.Load(sessionID)
	if active && rt.session != nil {
		sess := rt.session
		sm.mux.Unlock()
		if sm.beforePersistActiveSession != nil {
			sm.beforePersistActiveSession()
		}
		rt.modelSwitch.Lock()
		var committed func(*session.Session)
		defer func() {
			rt.unlockModelSwitch(committed)
		}()
		if !sm.runtimeActive(sessionID, rt) || rt.session != sess {
			return session.TitleState{}, ErrSessionNotRunning
		}

		st, err := sess.RenameTitle(ctx, sm.sessionStore, title)
		if err != nil {
			return session.TitleState{}, err
		}
		committed = func(s *session.Session) { s.MergeTitleState(st) }
		rt.cancelTitleJob()
		sm.appendTitleEvent(rt, sessionID, runtime.SessionTitleVersioned(sessionID, st.Title, st.Version, st.Source))
		return st, nil
	}
	defer sm.mux.Unlock()

	sess, err := sm.sessionStore.GetSession(ctx, sessionID)
	if err != nil {
		return session.TitleState{}, err
	}
	st, _, err := sess.SaveManualTitle(ctx, sm.sessionStore, title, -1)
	return st, err
}

// startAutoTitle starts an eligible title job. API-owned sessions get their
// replay log now so clients can tail /events while the job runs.
func (sm *SessionManager) startAutoTitle(ctx context.Context, rs *activeRuntimes, sess *session.Session, rootStarted <-chan struct{}, events chan<- runtime.Event) bool {
	attempt := sessiontitle.Prepare(sess, rs.titleGen)
	if attempt == nil {
		return false
	}
	jobCtx, jobID, ok := rs.startTitleJob(context.WithoutCancel(ctx), attempt.Start.Source == session.TitleSourceUnset)
	if !ok {
		return false
	}
	if rs.done == nil {
		sm.ensureEventLog(sess.ID)
	}
	go sm.runAutoTitle(jobCtx, rs, sess, attempt, jobID, rootStarted, events)
	return true
}

func (sm *SessionManager) runAutoTitle(ctx context.Context, rs *activeRuntimes, sess *session.Session,
	attempt *sessiontitle.Attempt, jobID uint64, rootStarted <-chan struct{}, events chan<- runtime.Event,
) {
	defer rs.finishTitleJob(jobID)
	// Retire the job first: a turn starting after the event must not see it running.
	publish := func(event runtime.Event) {
		rs.finishTitleJob(jobID)
		sm.appendTitleEvent(rs, sess.ID, event)
		select {
		case events <- event:
		default: // No turn stream left to read it; the replay log has it.
		}
	}
	claim, title := attempt.Generate(ctx, sess, sm.sessionStore)
	if sm.beforePersistActiveSession != nil {
		sm.beforePersistActiveSession()
	}

	rs.modelSwitch.Lock()
	if ctx.Err() != nil || !sm.runtimeActive(sess.ID, rs) || rs.session != sess {
		rs.modelSwitch.Unlock()
		return
	}
	if strings.TrimSpace(title) != "" {
		state, applied, err := sess.SaveAutoTitle(ctx, sm.sessionStore, claim, title)
		if err != nil {
			slog.ErrorContext(ctx, "Failed to persist session title", "session_id", sess.ID, "error", err)
		}
		if applied && state.Version > claim.Version {
			publish(runtime.SessionTitleVersioned(sess.ID, state.Title, state.Version, state.Source))
			rs.unlockModelSwitch(func(s *session.Session) { s.MergeTitleState(state) })
			// The refinement turn may have arrived while this job ran.
			sm.startAutoTitle(ctx, rs, sess, rootStarted, events)
			return
		}
	}
	rs.modelSwitch.Unlock()

	if attempt.Start.Source != session.TitleSourceUnset {
		return
	}
	// A clear sent before the root stream starts would leave its spinner running.
	select {
	case <-rootStarted:
	case <-ctx.Done():
		return
	}
	rs.modelSwitch.Lock()
	defer rs.modelSwitch.Unlock()
	if ctx.Err() == nil && sm.runtimeActive(sess.ID, rs) && rs.session == sess && sess.TitleSnapshot() == "" {
		publish(runtime.SessionTitle(sess.ID, ""))
	}
}

func (sm *SessionManager) runtimeForSession(ctx context.Context, sess *session.Session, agentFilename, currentAgent string, rc *config.RuntimeConfig, extra ...runtime.Opt) (_ runtime.Runtime, _ *sessiontitle.Generator, _ *team.Team, err error) {
	// Caller (RunSession) holds sm.mux and has already verified that no
	// active runtime exists for this session. This function is purely a
	// constructor: it must not touch sm.runtimeSessions, otherwise it would
	// briefly publish a half-initialised activeRuntimes (e.g. without the
	// cancel func) that other goroutines could observe.
	//
	// Every call is a cold-path construction (caller short-circuits
	// cached hits), so a span here attributes per-request first-use
	// latency (team load + runtime construction) without adding noise
	// on warm paths.
	ctx, span := otel.Tracer("github.com/docker/docker-agent/pkg/server").Start(
		ctx, "session.runtime_init",
		trace.WithSpanKind(trace.SpanKindInternal),
		trace.WithAttributes(attribute.String("gen_ai.conversation.id", sess.ID)),
	)
	defer func() {
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		}
		span.End()
	}()

	loadResult, err := sm.loadTeamWithConfig(ctx, agentFilename, rc, teamloader.WithWorkingDir(sess.WorkingDir))
	if err != nil {
		return nil, nil, nil, err
	}
	t := loadResult.Team

	// Resolve the team's default agent when no specific agent was requested.
	agt, err := t.AgentOrDefault(currentAgent)
	if err != nil {
		return nil, nil, nil, err
	}
	currentAgent = agt.Name()
	session.WithAgentLimits(agt)(sess)

	// Select (but do not yet commit) the author-declared safety default:
	// the selected agent's safety first, then the config-wide
	// runtime.safety. Committing — mutating the session, persisting,
	// consuming the pending marker — waits until the whole construction
	// below has succeeded, so a failed build leaves the session eligible
	// for a retry with a different config/agent whose default may differ
	// (see applyAuthorSafetyDefault).
	authorSafetyDefault := session.SafetyPolicy(agt.Safety())
	if authorSafetyDefault == "" {
		authorSafetyDefault = session.SafetyPolicy(t.RuntimeSafety())
	}

	modelSwitcherCfg := &modelcatalog.Config{
		Models:             loadResult.Models,
		Providers:          loadResult.Providers,
		ModelsGateway:      rc.ModelsGateway,
		EncryptedConfig:    loadResult.EncryptedConfig,
		EnvProvider:        rc.EnvProvider(),
		ProviderRegistry:   loadResult.ProviderRegistry,
		AgentDefaultModels: loadResult.AgentDefaultModels,
	}
	// Reuse the models.dev store the team loader already warmed so the
	// /api/sessions/:id/models picker doesn't re-pay the cold catalog parse.
	if store, storeErr := rc.ModelsDevStore(); storeErr == nil {
		modelSwitcherCfg.ModelsStore = store
	} else {
		slog.WarnContext(ctx, "Failed to obtain shared models.dev store; runtime will use its own", "error", storeErr)
	}

	opts := []runtime.Opt{
		runtime.WithCurrentAgent(currentAgent),
		runtime.WithManagedOAuth(false),
		runtime.WithUnmanagedOAuthRedirectURI(rc.MCPOAuthRedirectURI),
		runtime.WithSessionStore(sm.sessionStore),
		// Match the tracer scope used by the CLI; without this the
		// API-server runtime's startSpan is a no-op so all the
		// runtime.* spans go silent in HTTP-server mode.
		runtime.WithTracer(otel.Tracer(version.AppName)),
		runtime.WithModelSwitcherConfig(modelSwitcherCfg),
		runtime.WithModelsDevFallback(rc.ModelsDevFallback),
		runtime.WithBudget(loadResult.Budget),
		runtime.WithNamedBudgets(loadResult.Budgets, loadResult.AgentBudgets),
	}
	opts = append(opts, extra...)
	newRuntime := runtime.New
	if sm.newRuntime != nil {
		newRuntime = sm.newRuntime
	}
	run, err := newRuntime(ctx, t, opts...)
	if err != nil {
		return nil, nil, nil, err
	}
	// If any later construction step fails, close the runtime before
	// returning: the caller only ever sees the error, so an unclosed
	// runtime would leak its tool sets.
	defer func() {
		if err != nil {
			if closeErr := run.Close(); closeErr != nil {
				slog.WarnContext(ctx, "Failed to close runtime after failed construction", "session_id", sess.ID, "error", closeErr)
			}
		}
	}()

	// Give this session an out-of-band, session-scoped route for
	// elicitations raised while nobody is synchronously reading this
	// specific RunSession call's stream — most notably background jobs
	// (run_background_agent) that outlive the request that started them.
	// Without a sink, elicitationHandler's headless fast-decline path ("no
	// sink means no UI") fires for every background elicitation raised
	// through the API even though an HTTP client CAN answer it via POST
	// /api/sessions/:id/elicitation. Appending to this session's event log
	// makes the request replayable via GET /api/sessions/:id/events (lazily
	// creating the log if this session was never attached with
	// RegisterEventSource) and answerable through the existing elicitation
	// route (#3584).
	if sub, ok := run.(runtime.ElicitationRequestSubscriber); ok {
		sub.OnElicitationRequest(sm.sessionElicitationSink(sess.ID))
	}
	run.OnBackgroundEvent(sm.sessionElicitationSink(sess.ID))

	// Apply any stored per-agent model overrides so that a session
	// resumed (or freshly created with overrides via CreateSession) uses
	// the requested models instead of the agent's defaults.
	overrides, _ := sess.ModelStateSnapshot()
	applyStoredOverrides(ctx, sess.ID, run, overrides)

	// May be nil when the agent has no configured title candidate; a nil
	// generator skips title generation.
	titleGen := sessiontitle.New(agt.TitleModels(ctx)...)

	// Construction succeeded: the selected author default may now be
	// committed and the pending marker consumed, exactly once.
	sm.applyAuthorSafetyDefault(ctx, sess, authorSafetyDefault)

	slog.DebugContext(ctx, "Runtime created for session", "session_id", sess.ID)

	return run, titleGen, t, nil
}

// applyAuthorSafetyDefault seeds an API-created session that carries no
// user safety choice with the author-declared YAML default selected by
// runtimeForSession (the selected agent's safety first, then the
// config-wide runtime.safety). It must only run once the session's first
// runtime has been fully constructed: a failed build keeps the pending
// marker and leaves the session untouched, so a retry — possibly with a
// different config or agent — applies that configuration's default
// instead. Only sessions this process created via CreateSession
// (pendingSafetyDefaults) are seeded, so an older persisted session
// resumed with an empty mode is never re-defaulted behind the user's
// back. The marker is consumed even when no default applies: later
// rebuilds and agent switches must not change an established mode.
func (sm *SessionManager) applyAuthorSafetyDefault(ctx context.Context, sess *session.Session, policy session.SafetyPolicy) {
	if _, pending := sm.pendingSafetyDefaults.Load(sess.ID); !pending {
		return
	}
	sm.pendingSafetyDefaults.Delete(sess.ID)

	// Re-check: the client may have chosen a mode between CreateSession and
	// this first run (safety_policy update or the legacy tools_approved
	// toggle); a user choice always wins over author defaults.
	if sess.GetSafetyPolicy() != "" {
		return
	}
	if policy == "" {
		return
	}

	// SetSafetyPolicy keeps the legacy ToolsApproved flag in sync.
	sess.SetSafetyPolicy(policy)
	// Persist so the default survives resumes after this process exits.
	// RunSession persists the session again right after building the
	// runtime, so a failure here is logged rather than failing the run.
	if err := session.UpdateTurnMetadata(ctx, sm.sessionStore, sess, false); err != nil {
		slog.WarnContext(ctx, "failed to persist author-declared safety default",
			"session_id", sess.ID, "safety_policy", string(policy), "err", err)
	}
}

func (sm *SessionManager) sourceLoadError(agentFilename string, err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if errors.Is(err, config.ErrSourceFetchFailed) {
		return fmt.Errorf("%w: load %q: %w", ErrAgentSourceUnavailable, agentFilename, err)
	}
	return fmt.Errorf("load %q: %w", agentFilename, err)
}

func (sm *SessionManager) loadTeam(ctx context.Context, agentFilename string, runConfig *config.RuntimeConfig) (*team.Team, error) {
	agentSource, err := sm.resolveSource(agentFilename)
	if err != nil {
		return nil, err
	}

	t, err := teamloader.Load(ctx, agentSource, runConfig, loaderdefaults.Opts()...)
	if err != nil {
		return nil, sm.sourceLoadError(agentFilename, err)
	}
	return t, nil
}

// loadTeamWithConfig is like loadTeam but also returns the loaded model and
// provider configuration so the runtime can be wired for model switching.
func (sm *SessionManager) loadTeamWithConfig(ctx context.Context, agentFilename string, runConfig *config.RuntimeConfig, opts ...teamloader.Opt) (*teamloader.LoadResult, error) {
	agentSource, err := sm.resolveSource(agentFilename)
	if err != nil {
		return nil, err
	}

	allOpts := append(loaderdefaults.Opts(), opts...)
	result, err := teamloader.LoadWithConfig(ctx, agentSource, runConfig, allOpts...)
	if err != nil {
		return nil, sm.sourceLoadError(agentFilename, err)
	}
	return result, nil
}

// LoadAgentConfig loads an agent configuration through the same source
// resolution boundary as agent execution.
func (sm *SessionManager) LoadAgentConfig(ctx context.Context, agentFilename string) (*latest.Config, error) {
	agentSource, err := sm.resolveSource(agentFilename)
	if err != nil {
		return nil, err
	}

	cfg, err := config.Load(ctx, agentSource, config.WithVersions(legacy.Register))
	if err != nil {
		return nil, sm.sourceLoadError(agentFilename, err)
	}
	return cfg, nil
}

// resolveSource looks up the agent source for agentFilename.
//
// An exact match is always preferred so that distinct variants served side by
// side (e.g. two gordonTag values in the same process) keep their own sources.
// When there is no exact match, it falls back to matching on a stable identity
// that ignores volatile URL query parameters (see config.StableSourceKey). This
// lets a session created under one variant resume under another after the
// server is relaunched with a different tag — the exact key recorded by the
// client no longer exists, but the underlying agent does.
//
// The fallback only fires when it is unambiguous: if several live sources share
// the same stable identity, resolving would be a guess, so it returns the
// not-found error instead of silently picking one.
func (sm *SessionManager) resolveSource(agentFilename string) (config.Source, error) {
	if agentSource, found := sm.Sources[agentFilename]; found {
		return agentSource, nil
	}

	want := config.StableSourceKey(agentFilename)
	var match config.Source
	var matches int
	for key, source := range sm.Sources {
		if config.StableSourceKey(key) == want {
			match = source
			matches++
		}
	}
	if matches == 1 {
		return match, nil
	}

	return nil, fmt.Errorf("%w: agent not found: %s", ErrAgentNotFound, agentFilename)
}

// applyRunModelOverride applies modelRef to the runtime and live session.
// The caller holds modelSwitch and persists the resulting session snapshot.
// The returned undo restores both runtime and complete model state.
func (sm *SessionManager) applyRunModelOverride(ctx context.Context, rs *activeRuntimes, agentName, modelRef string) (undo func(context.Context), err error) {
	noop := func(context.Context) {}
	if modelRef == "" {
		return noop, nil
	}
	if !rs.runtime.SupportsModelSwitching() {
		return noop, ErrModelSwitchingNotSupported
	}

	sess := rs.session
	var previousOverrides map[string]string
	var previousCustomModels []string
	var dirtyBefore session.DirtyMarker
	if sess != nil {
		dirtyBefore = sess.CaptureDirtyState()
		previousOverrides, previousCustomModels = sess.ModelStateSnapshot()
	}
	prevOverride, hadPrev := previousOverrides[agentName]

	if err := rs.runtime.SetAgentModel(ctx, agentName, modelRef); err != nil {
		return noop, err
	}

	if sess != nil {
		sess.SetAgentModelOverride(agentName, modelRef)
	}

	undo = func(ctx context.Context) {
		rollback := prevOverride
		if !hadPrev {
			rollback = ""
		}
		if rbErr := rs.runtime.SetAgentModel(ctx, agentName, rollback); rbErr != nil {
			slog.ErrorContext(ctx, "Failed to roll back runtime model override", "agent", agentName, "error", rbErr)
		}
		if sess != nil {
			sess.RollbackModelState(previousOverrides, previousCustomModels, dirtyBefore)
		}
	}
	return undo, nil
}

// applyAgentSwitchCommands is the HTTP analogue of
// pkg/cli/runner.PrepareUserMessage. Scoped to agent-switch commands so
// expanding an instruction-only command doesn't silently rewrite text
// existing HTTP callers send as literal user input.
//
// Two-pass: resolve every message against the pre-batch agent first,
// then apply switches. This keeps each message's interpretation
// consistent regardless of how earlier messages in the same batch might
// have mutated the runtime.
func (sm *SessionManager) applyAgentSwitchCommands(ctx context.Context, rt runtime.Runtime, sess *session.Session, messages []api.Message) error {
	originalAgent := rt.CurrentAgentName(ctx)

	type pending struct {
		idx     int
		target  string
		content string
	}
	var switches []pending
	for i := range messages {
		if messages[i].Role != chat.MessageRoleUser {
			continue
		}
		cmd, _, ok := runtime.LookupSessionCommand(ctx, rt, sess, messages[i].Content)
		if !ok || cmd.Agent == "" {
			continue
		}
		switches = append(switches, pending{
			idx:     i,
			target:  cmd.Agent,
			content: runtime.ResolveSessionCommand(ctx, rt, sess, messages[i].Content),
		})
	}

	for _, s := range switches {
		if s.target != rt.CurrentAgentName(ctx) {
			if err := rt.SetCurrentAgent(ctx, s.target); err != nil {
				if rbErr := rt.SetCurrentAgent(ctx, originalAgent); rbErr != nil {
					slog.WarnContext(ctx, "failed to restore agent after switch error; session may be on wrong agent",
						"original_agent", originalAgent, "stuck_on", s.target, "err", rbErr)
				}
				return fmt.Errorf("switch agent to %q: %w", s.target, err)
			}
		}
		messages[s.idx].Content = s.content
	}
	return nil
}

// applyStoredOverrides applies the persisted per-agent model overrides on
// the freshly created runtime. Failures are logged at WARN and otherwise
// ignored: a stored override that no longer resolves (e.g. because the
// model was removed from the agent's config) must not prevent the
// session from being resumed with the agent's default model.
func applyStoredOverrides(ctx context.Context, sessionID string, run runtime.Runtime, overrides map[string]string) {
	if len(overrides) == 0 || !run.SupportsModelSwitching() {
		return
	}
	for agentName, modelRef := range overrides {
		if err := run.SetAgentModel(ctx, agentName, modelRef); err != nil {
			slog.WarnContext(ctx, "Failed to apply stored model override", "session_id", sessionID, "agent", agentName, "model", modelRef, "error", err)
		}
	}
}

// GetAgentToolCount loads the agent's team and returns the number of
// tools available to the given agent. When agentName is empty, it
// resolves to the team's default agent.
func (sm *SessionManager) GetAgentToolCount(ctx context.Context, agentFilename, agentName string) (int, error) {
	t, err := sm.loadTeam(ctx, agentFilename, sm.runConfig)
	if err != nil {
		return 0, err
	}
	return countAgentToolsAndDispose(ctx, t, agentName)
}

func countAgentToolsAndDispose(ctx context.Context, t *team.Team, agentName string) (int, error) {
	defer func() {
		if err := t.Dispose(ctx); err != nil {
			slog.ErrorContext(ctx, "Failed to dispose toolsets after counting agent tools", "error", err)
		}
	}()

	a, err := t.AgentOrDefault(agentName)
	if err != nil {
		return 0, err
	}

	agentTools, err := a.Tools(ctx)
	if err != nil {
		return 0, fmt.Errorf("failed to get tools: %w", err)
	}

	return len(agentTools), nil
}

// AddMessage adds a message to a session.
//
// It rejects the mutation with ErrSessionBusy while the session has an
// active RunStream: session.Session.mu makes the append itself race-free,
// but a message added mid-stream (mid-tool-call in particular) can still
// desynchronize the in-flight turn from what the model/tools expect, so we
// also reject at the API boundary. The busy check TryLocks the same
// activeRuntimes.streaming lock RunSession/AttachRuntime use, and — unlike
// a bare check-then-release probe — HOLDS it across the entire mutation
// below, releasing only via defer once AddMessage returns. sm.mux alone
// cannot close this gap: an attached runtime's stream (see AttachRuntime,
// pkg/app's WithStreamGuard) only ever acquires streaming, never sm.mux, so
// a stream that starts the instant after the TryLock check but before the
// store write completes would otherwise interleave with it (#3590).
func (sm *SessionManager) AddMessage(ctx context.Context, sessionID string, msg *session.Message) error {
	sm.mux.Lock()

	rt, ok := sm.runtimeSessions.Load(sessionID)
	if ok && !rt.streaming.TryLock() {
		sm.mux.Unlock()
		return ErrSessionBusy
	}
	// The guard must be released through unlockStream so a detach that landed
	// while the busy check held it is finished (see finishDetach). Do it after
	// sm.mux is dropped: finishDetach takes sm.mux.
	defer func() {
		sm.mux.Unlock()
		if ok {
			rt.unlockStream(sm, sessionID)
		}
	}()

	rowID, err := sm.sessionStore.AddMessage(ctx, sessionID, msg)
	if err != nil {
		return err
	}

	if ok && rt.session != nil {
		// A prompt without a client ID is identified by its stored row on retry.
		live := *msg
		live.ID = rowID
		rt.session.AddMessage(&live)
	}

	return nil
}

// UpdateMessage updates a message in a session.
//
// Rejected with ErrSessionBusy while the session has an active RunStream;
// see AddMessage's comment for why the busy check holds streaming across
// the whole mutation instead of releasing it right after the check.
func (sm *SessionManager) UpdateMessage(ctx context.Context, sessionID, msgID string, msg *session.Message) error {
	sm.mux.Lock()

	rt, ok := sm.runtimeSessions.Load(sessionID)
	if ok && !rt.streaming.TryLock() {
		sm.mux.Unlock()
		return ErrSessionBusy
	}
	// See AddMessage: release the guard through unlockStream, after sm.mux.
	defer func() {
		sm.mux.Unlock()
		if ok {
			rt.unlockStream(sm, sessionID)
		}
	}()

	msgPos, err := strconv.ParseInt(msgID, 10, 64)
	if err != nil {
		return fmt.Errorf("invalid message ID %q: %w", msgID, err)
	}

	return sm.sessionStore.UpdateMessage(ctx, sessionID, msgPos, msg)
}

// AddSummary adds a summary to a session.
func (sm *SessionManager) AddSummary(ctx context.Context, sessionID string, item session.Item) error {
	sm.mux.Lock()
	defer sm.mux.Unlock()

	return sm.sessionStore.AddSummary(ctx, sessionID, item)
}

// UpdateSessionTokens updates the token counts for a session.
func (sm *SessionManager) UpdateSessionTokens(ctx context.Context, sessionID string, inputTokens, outputTokens int64, cost float64) error {
	sm.mux.Lock()
	defer sm.mux.Unlock()

	return sm.sessionStore.UpdateSessionTokens(ctx, sessionID, inputTokens, outputTokens, cost)
}

// SetSessionStarred sets the starred status for a session.
func (sm *SessionManager) SetSessionStarred(ctx context.Context, sessionID string, starred bool) error {
	sm.mux.Lock()
	defer sm.mux.Unlock()

	return sm.sessionStore.SetSessionStarred(ctx, sessionID, starred)
}

// ErrModelSwitchingNotSupported is returned when the runtime backing a
// session does not support runtime model switching (e.g. when the agent
// was created without a ModelSwitcherConfig).
var ErrModelSwitchingNotSupported = errors.New("model switching not supported by this runtime")

// ErrSessionNotRunning is returned by methods that require an active
// runtime for the session (i.e. RunSession must have been called or
// AttachRuntime invoked) when none is found. GET /sessions/:id/models maps
// this to 404; steer and followup surface it as 409.
var ErrSessionNotRunning = errors.New("session not found or not running")

// AvailableSessionModels returns the list of models available for the
// session's current agent. The agent's name and the active model override
// (if any) are returned alongside the choices so callers don't have to
// peek into the runtime registry. A session-scoped runtime is required,
// so the session must have been started at least once (RunSession called)
// or be attached out-of-band via AttachRuntime.
//
// Each returned ModelChoice has IsCurrent set so the picker can highlight
// the active selection without a second round-trip. When no override is
// active, the agent's configured default carries IsCurrent=true; if the
// override points at an inline provider/model not present in the agent
// config, a synthetic choice is appended (mirrors App.AvailableModels via
// the shared modelcatalog.DecorateModelChoices helper).
func (sm *SessionManager) AvailableSessionModels(ctx context.Context, sessionID string) (string, string, []modelcatalog.ModelChoice, error) {
	rs, ok := sm.runtimeSessions.Load(sessionID)
	if !ok {
		return "", "", nil, ErrSessionNotRunning
	}

	if !rs.runtime.SupportsModelSwitching() {
		return "", "", nil, ErrModelSwitchingNotSupported
	}

	agentName := rs.runtime.CurrentAgentName(ctx)

	// Model state is protected by Session.mu; modelSwitch only serializes runtime
	// calls and store transactions for this active runtime.
	if rs.deleting.Load() {
		return "", "", nil, ErrSessionNotRunning
	}
	rs.modelSwitch.Lock()
	current := ""
	var customRefs []string
	if rs.session != nil {
		overrides, refs := rs.session.ModelStateSnapshot()
		current = overrides[agentName]
		customRefs = refs
	}
	rs.modelSwitch.Unlock()

	choices := modelcatalog.DecorateModelChoices(rs.runtime.AvailableModels(ctx), current, customRefs)
	return agentName, current, choices, nil
}

// SetSessionAgentModel applies modelRef as the model override for the
// current agent of the session and persists it. Pass an empty modelRef
// to clear the override and revert to the agent's default model.
//
// On store-write failure the in-memory session state and the runtime
// override are rolled back so the next call observes a consistent state.
//
// The HTTP server no longer exposes this directly: model overrides are
// folded into the runAgent request body. The method is kept so in-process
// callers (notably the TUI's App) can switch models without going through
// HTTP.
func (sm *SessionManager) SetSessionAgentModel(ctx context.Context, sessionID, modelRef string) (string, string, error) {
	rs, ok := sm.runtimeSessions.Load(sessionID)
	if !ok {
		return "", "", ErrSessionNotRunning
	}

	if !rs.runtime.SupportsModelSwitching() {
		return "", "", ErrModelSwitchingNotSupported
	}

	rs.modelSwitch.Lock()
	var committed func(*session.Session)
	defer func() {
		rs.unlockModelSwitch(committed)
	}()

	if err := ctx.Err(); err != nil {
		return "", "", err
	}
	if !sm.runtimeActive(sessionID, rs) {
		return "", "", ErrSessionNotRunning
	}

	agentName := rs.runtime.CurrentAgentName(ctx)
	sess := rs.session
	var prevOverride string
	var hadOverride bool
	if sess != nil {
		prevOverride, hadOverride = sess.AgentModelOverride(agentName)
	}

	if err := rs.runtime.SetAgentModel(ctx, agentName, modelRef); err != nil {
		return "", "", err
	}

	if sess == nil {
		return agentName, modelRef, nil
	}

	if err := ctx.Err(); err != nil {
		rollback := prevOverride
		if !hadOverride {
			rollback = ""
		}
		if rbErr := rs.runtime.SetAgentModel(context.WithoutCancel(ctx), agentName, rollback); rbErr != nil {
			slog.ErrorContext(ctx, "Failed to roll back runtime model override", "session_id", sessionID, "agent", agentName, "error", rbErr)
		}
		return "", "", err
	}
	if !sm.runtimeActive(sessionID, rs) {
		rollback := prevOverride
		if !hadOverride {
			rollback = ""
		}
		if err := rs.runtime.SetAgentModel(context.WithoutCancel(ctx), agentName, rollback); err != nil {
			slog.ErrorContext(ctx, "Failed to roll back runtime model override", "session_id", sessionID, "agent", agentName, "error", err)
		}
		return "", "", ErrSessionNotRunning
	}

	// Persist a complete snapshot so model changes cannot discard messages or
	// metadata added since the runtime was attached.
	updatedSess := sess.Clone()
	updatedSess.Origin = sess.Origin
	updatedSess.SetAgentModelOverride(agentName, modelRef)

	if err := session.UpdateTurnMetadata(ctx, sm.sessionStore, updatedSess, false); err != nil {
		rollback := prevOverride
		if !hadOverride {
			rollback = ""
		}
		if rbErr := rs.runtime.SetAgentModel(context.WithoutCancel(ctx), agentName, rollback); rbErr != nil {
			slog.ErrorContext(ctx, "Failed to roll back runtime model override", "session_id", sessionID, "agent", agentName, "error", rbErr)
		}
		return "", "", fmt.Errorf("failed to persist model override: %w", err)
	}

	sess.SyncCommittedAgentModelOverride(agentName, modelRef)
	if modelRef == "" {
		rs.recordClearedModel(agentName)
	}
	committed = func(s *session.Session) { s.SetAgentModelOverride(agentName, modelRef) }

	slog.DebugContext(ctx, "Updated session model override", "session_id", sessionID, "agent", agentName, "model", modelRef)
	return agentName, modelRef, nil
}

// BatchDeleteSessions deletes multiple sessions in a single operation.
func (sm *SessionManager) BatchDeleteSessions(ctx context.Context, sessionIDs []string) (int, []string) {
	return runBatchDelete(ctx, sessionIDs, func(ctx context.Context, sessionID string) error {
		return sm.deleteSession(ctx, sessionID, false)
	})
}

// BatchExportSessions exports multiple sessions as JSON
func (sm *SessionManager) BatchExportSessions(ctx context.Context, sessionIDs []string) (map[string]any, error) {
	sm.mux.Lock()
	defer sm.mux.Unlock()

	export := make(map[string]any)
	export["export_format"] = "json"
	export["timestamp"] = time.Now().Format(time.RFC3339)

	exportedSessions := make([]map[string]any, 0, len(sessionIDs))
	for _, sessionID := range sessionIDs {
		sess, err := sm.sessionStore.GetSession(ctx, sessionID)
		if err != nil {
			continue // Skip sessions that can't be retrieved
		}

		inputTokens, outputTokens := sess.Usage()
		sessData := map[string]any{
			"id":             sess.ID,
			"title":          sess.TitleSnapshot(),
			"created_at":     sess.CreatedAt,
			"messages":       sess.GetAllMessages(),
			"input_tokens":   inputTokens,
			"output_tokens":  outputTokens,
			"working_dir":    sess.WorkingDir,
			"tools_approved": sess.ToolsApproved,
		}
		exportedSessions = append(exportedSessions, sessData)
	}

	export["sessions"] = exportedSessions
	export["session_count"] = len(exportedSessions)

	return export, nil
}

// ExportSessionForRecovery exports a single session as JSON for recovery
func (sm *SessionManager) ExportSessionForRecovery(ctx context.Context, sessionID string) (map[string]any, error) {
	sm.mux.Lock()
	defer sm.mux.Unlock()

	sess, err := sm.sessionStore.GetSession(ctx, sessionID)
	if err != nil {
		return nil, err
	}

	inputTokens, outputTokens := sess.Usage()
	export := map[string]any{
		"id":             sess.ID,
		"title":          sess.TitleSnapshot(),
		"created_at":     sess.CreatedAt,
		"messages":       sess.GetAllMessages(),
		"input_tokens":   inputTokens,
		"output_tokens":  outputTokens,
		"working_dir":    sess.WorkingDir,
		"tools_approved": sess.ToolsApproved,
		"permissions":    sess.ClonePermissions(),
	}
	// Recorded errors are session items, not messages, so GetAllMessages
	// drops them. Export them separately: recovery exports feed diagnostics,
	// and a run that died with e.g. a context overflow is invisible without
	// the error that ended it.
	if errs := sess.GetAllErrors(); len(errs) > 0 {
		export["errors"] = errs
	}
	return export, nil
}
