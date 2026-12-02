package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"

	"github.com/docker/docker-agent/pkg/api"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
)

// ErrSessionNotFound is returned when a session is unknown to both the live
// runtime registry and the session store.
var ErrSessionNotFound = errors.New("session not found")

// ErrCompactionFailed is returned by [SessionManager.CompactSession] when the
// runtime started a compaction but could not apply it (summarization error,
// unknown context window, persistence failure, ...).
var ErrCompactionFailed = errors.New("compaction failed")

// ErrCompactionUnsupported is returned by [SessionManager.CompactSession]
// when the session's runtime does not implement [sessionCompactor] (e.g. a
// remote runtime attached through --listen).
var ErrCompactionUnsupported = errors.New("session compaction is not supported by this runtime")

// errCompactionInterrupted is the cancellation cause used when the session
// is deleted or detached while a compaction is running.
var errCompactionInterrupted = fmt.Errorf("%w: session was deleted or detached during compaction", ErrSessionNotRunning)

// sessionCompactor is the runtime capability behind
// [SessionManager.CompactSession]: the same manual compaction path as
// [runtime.Runtime.Summarize] (the TUI /compact command), but returning
// precondition errors such as [runtime.ErrCompactionInProgress] instead of
// only emitting them as events. Implemented by [runtime.LocalRuntime].
type sessionCompactor interface {
	CompactSession(ctx context.Context, sess *session.Session, additionalPrompt string, events runtime.EventSink) error
}

// CompactSession forces a manual compaction of an idle live session — the
// HTTP counterpart of the TUI's /compact command — and reports its outcome.
//
// The session must have an active runtime (it ran at least once on this
// server or is attached): compaction needs the session's agent and model.
// The compaction holds the session's streaming guard for its whole duration,
// so it is serialised with RunSession, AddMessage, UpdateMessage and idle
// recalls exactly like any other turn; a session that is already streaming
// is rejected with [ErrSessionBusy] rather than compacted mid-turn.
//
// The compaction is detached from ctx (a client disconnect does not throw
// away a summary that is already being paid for) and is instead bound to the
// session's lifetime: like a run, it registers its cancel func so
// DeleteSession aborts it, and for attached runtimes it also stops when the
// session is detached. An interrupted compaction never applies its summary.
//
// Every event the compaction emits (started/completed, summary, token
// usage, warnings, errors) is appended to the session's event log so
// GET /api/sessions/:id/events subscribers observe it as they would a
// compaction triggered during a run.
//
// Errors: [ErrSessionNotFound] for unknown sessions, [ErrSessionNotRunning]
// for stored sessions without an active runtime (or one deleted/detached
// meanwhile), [ErrSessionBusy] or [runtime.ErrCompactionInProgress] for
// concurrent work, [ErrCompactionUnsupported] for runtimes without the
// capability, and [ErrCompactionFailed] when the compaction ran but failed.
// A no-op (nothing to compact, empty summary, hook veto) is not an error: it
// yields a response with [api.CompactionStatusSkipped].
func (sm *SessionManager) CompactSession(ctx context.Context, sessionID, additionalPrompt string) (*api.CompactSessionResponse, error) {
	sm.mux.Lock()
	rs, ok := sm.runtimeSessions.Load(sessionID)
	if !ok {
		sm.mux.Unlock()
		if _, err := sm.sessionStore.GetSession(ctx, sessionID); err != nil {
			if errors.Is(err, session.ErrNotFound) {
				return nil, ErrSessionNotFound
			}
			return nil, fmt.Errorf("loading session: %w", err)
		}
		return nil, ErrSessionNotRunning
	}
	compactor, ok := rs.runtime.(sessionCompactor)
	if !ok {
		sm.mux.Unlock()
		return nil, ErrCompactionUnsupported
	}
	if !rs.streaming.TryLock() {
		sm.mux.Unlock()
		return nil, ErrSessionBusy
	}
	// Bind the compaction to the session rather than to the request. Same
	// rule as RunSession/recallSession: only server-owned entries swap in
	// the per-operation cancel; attached runtimes keep their attach-lifetime
	// cancel and are watched through rs.done below.
	compactCtx, cancel := context.WithCancelCause(context.WithoutCancel(ctx))
	defer cancel(nil)
	if rs.done == nil {
		rs.cancel = func() { cancel(errCompactionInterrupted) }
	} else {
		go func() {
			select {
			case <-rs.done:
				cancel(errCompactionInterrupted)
			case <-compactCtx.Done():
			}
		}()
	}
	// Do not hold sm.mux across the (slow) summarization call. The guard is
	// released through unlockStream so a detach that landed meanwhile is
	// finished (see finishDetach); that takes sm.mux, hence after Unlock.
	sm.mux.Unlock()
	defer rs.unlockStream(sm, sessionID)

	rs.modelSwitch.Lock()
	if !sm.runtimeActive(sessionID, rs) {
		rs.modelSwitch.Unlock()
		return nil, ErrSessionNotRunning
	}
	sess := rs.session
	if sess == nil {
		loaded, err := sm.sessionStore.GetSession(compactCtx, sessionID)
		if err != nil {
			rs.modelSwitch.Unlock()
			if errors.Is(err, session.ErrNotFound) {
				return nil, ErrSessionNotFound
			}
			return nil, fmt.Errorf("loading session: %w", err)
		}
		sess = loaded
		rs.session = sess
	}
	rs.modelSwitch.Unlock()

	inputBefore, outputBefore := sess.Usage()

	sm.ensureEventLog(sessionID)
	_, skipMirroredElicitation := rs.runtime.(elicitationSinkMirror)
	var obs compactionObservation
	sink := runtime.EventSinkFunc(func(event runtime.Event) {
		obs.observe(event)
		// See recallSession: the OnElicitationRequest sink already logged it.
		if _, isElicitation := event.(*runtime.ElicitationRequestEvent); isElicitation && skipMirroredElicitation {
			return
		}
		sm.appendSessionEvent(sessionID, event)
	})

	err := compactor.CompactSession(compactCtx, sess, additionalPrompt, sink)
	if cause := context.Cause(compactCtx); errors.Is(cause, errCompactionInterrupted) && obs.summary == nil {
		return nil, cause
	}
	if err != nil {
		return nil, err
	}
	if err := obs.failure(); err != nil {
		return nil, err
	}

	inputAfter, outputAfter := sess.Usage()
	resp := &api.CompactSessionResponse{
		SessionID:          sessionID,
		InputTokensBefore:  inputBefore,
		OutputTokensBefore: outputBefore,
		InputTokensAfter:   inputAfter,
		OutputTokensAfter:  outputAfter,
	}
	if s := obs.summary; s != nil {
		resp.Status = api.CompactionStatusCompacted
		resp.Summary = s.Summary
		resp.FirstKeptEntry = s.FirstKeptEntry
		resp.Cost = s.Cost
		resp.Model = s.Model
		return resp, nil
	}
	resp.Status = api.CompactionStatusSkipped
	resp.Reason = obs.skipReason()
	return resp, nil
}

// compactionObservation folds the events of one manual compaction into its
// outcome. The runtime emits them synchronously from the calling goroutine,
// so no locking is needed.
type compactionObservation struct {
	// started/outcome come from the SessionCompactionEvent pair; outcome
	// is empty until the terminal "completed" event is seen.
	started  bool
	outcome  string
	summary  *runtime.SessionSummaryEvent
	lastErr  string
	lastWarn string
}

func (o *compactionObservation) observe(event runtime.Event) {
	switch e := event.(type) {
	case *runtime.SessionCompactionEvent:
		switch e.Status {
		case "started":
			o.started = true
		case "completed":
			o.outcome = e.Outcome
		}
	case *runtime.SessionSummaryEvent:
		o.summary = e
	case *runtime.ErrorEvent:
		o.lastErr = e.Error
	case *runtime.WarningEvent:
		o.lastWarn = e.Message
	}
}

// failure reports the compaction as failed when the runtime said so, or
// when an error surfaced without any summary being applied. The last
// warning is only used to explain a failed outcome that carried no error
// (e.g. an unknown summary-model context window).
func (o *compactionObservation) failure() error {
	failed := o.outcome == runtime.CompactionOutcomeFailed ||
		(o.summary == nil && o.outcome == "" && o.lastErr != "")
	if !failed {
		return nil
	}
	if msg := cmp.Or(o.lastErr, o.lastWarn); msg != "" {
		return fmt.Errorf("%w: %s", ErrCompactionFailed, msg)
	}
	return ErrCompactionFailed
}

// Skip reasons reported by [SessionManager.CompactSession]. They are derived
// from the shape of the compaction events only, never from free-form
// warnings, so they stay stable for clients.
const (
	skipReasonVetoed = "compaction was vetoed by a pre_compact or before_compaction hook"
	skipReasonNoop   = "nothing to compact: no conversation to summarize, the model returned an empty summary, or the compaction budget is exhausted"
)

func (o *compactionObservation) skipReason() string {
	if !o.started {
		// No started/completed pair: a pre_compact or before_compaction
		// hook vetoed the compaction before it began.
		return skipReasonVetoed
	}
	return skipReasonNoop
}
