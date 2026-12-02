package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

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
	CompactSession(ctx context.Context, sess *session.Session, additionalPrompt string, events runtime.EventSink, opts ...runtime.CompactOption) (*runtime.CompactionResult, error)
}

// [runtime.LocalRuntime] must keep implementing the capabilities the
// compaction endpoint relies on; the type assertions would silently fail.
var (
	_ sessionCompactor   = (*runtime.LocalRuntime)(nil)
	_ queuedMessageTaker = (*runtime.LocalRuntime)(nil)
)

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
	// Release the stream guard, or hand it straight to a turn for input
	// queued during the compaction (see releaseAfterCompaction).
	defer sm.releaseAfterCompaction(context.WithoutCancel(ctx), sessionID, rs)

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

	sm.ensureEventLog(sessionID)
	_, skipMirroredElicitation := rs.runtime.(elicitationSinkMirror)
	sink := runtime.EventSinkFunc(func(event runtime.Event) {
		// See recallSession: the OnElicitationRequest sink already logged it.
		if _, isElicitation := event.(*runtime.ElicitationRequestEvent); isElicitation && skipMirroredElicitation {
			return
		}
		sm.appendSessionEvent(sessionID, event)
	})

	// Persist the summary under the same lock deleteSession holds while it
	// removes the store row, and only if the session is still live: a
	// DELETE either waits for the commit (and then removes the summary with
	// the session) or makes the commit refuse, so a compaction can never
	// resurrect a deleted session.
	guard := runtime.WithCompactionCommitGuard(func() (func(), error) {
		rs.modelSwitch.Lock()
		if !sm.runtimeActive(sessionID, rs) {
			rs.modelSwitch.Unlock()
			return nil, errCompactionInterrupted
		}
		return rs.modelSwitch.Unlock, nil
	})

	res, err := compactor.CompactSession(compactCtx, sess, additionalPrompt, sink, guard)
	if err != nil {
		return nil, err
	}
	if res.Status != runtime.CompactionCompacted && (errors.Is(context.Cause(compactCtx), errCompactionInterrupted) || errors.Is(res.Err, errCompactionInterrupted)) {
		return nil, errCompactionInterrupted
	}
	return compactResponse(sessionID, res)
}

// Skip reasons reported by [SessionManager.CompactSession], mapped from the
// runtime's typed [runtime.CompactionSkipReason] so they stay stable.
const (
	skipReasonVetoed = "compaction was vetoed by a pre_compact or before_compaction hook"
	skipReasonNoop   = "nothing to compact: no conversation to summarize, the model returned an empty summary, or the compaction budget is exhausted"
)

func compactResponse(sessionID string, res *runtime.CompactionResult) (*api.CompactSessionResponse, error) {
	resp := &api.CompactSessionResponse{
		SessionID:          sessionID,
		InputTokensBefore:  res.InputTokensBefore,
		OutputTokensBefore: res.OutputTokensBefore,
		InputTokensAfter:   res.InputTokensAfter,
		OutputTokensAfter:  res.OutputTokensAfter,
	}
	switch res.Status {
	case runtime.CompactionCompacted:
		resp.Status = api.CompactionStatusCompacted
		resp.Summary = res.Summary
		resp.FirstKeptEntry = res.FirstKeptEntry
		resp.Cost = res.Cost
		resp.Model = res.Model
	case runtime.CompactionSkipped:
		resp.Status = api.CompactionStatusSkipped
		resp.Reason = skipReasonNoop
		if res.SkipReason == runtime.CompactionSkipVetoed {
			resp.Reason = skipReasonVetoed
		}
	default:
		if res.Err != nil {
			return nil, fmt.Errorf("%w: %w", ErrCompactionFailed, res.Err)
		}
		return nil, ErrCompactionFailed
	}
	return resp, nil
}

// queuedMessageTaker is implemented by runtimes whose steer/follow-up queues
// can be popped from outside a run (see [runtime.LocalRuntime]).
type queuedMessageTaker interface {
	TakeQueuedMessage(ctx context.Context) (runtime.QueuedMessage, runtime.QueueKind, bool)
	RequeueQueuedMessage(ctx context.Context, msg runtime.QueuedMessage, kind runtime.QueueKind) error
}

// releaseAfterCompaction releases rs.streaming at the end of a manual
// compaction. Follow-ups and recalls accepted while the compaction held the
// guard were answered "queued_streaming", but no agent loop was running to
// consume them, so when one is pending the guard is handed over to a new
// turn for it (the turn's loop consumes the rest at its turn boundaries)
// instead of being released: releasing and re-acquiring would let a probe
// (status, snapshot, AddMessage) grab the guard in between, and the message
// would be steered into a queue no run drains.
//
// This also happens after a skipped or failed compaction: the queued input
// was accepted for "the current turn" either way. A runtime attached from a
// TUI without a follow-up injector is resumed server-side too, exactly like
// an idle recall (see recallSession); with an injector the message goes to
// the TUI instead. If the turn cannot start, the message is put back at the
// front of its original queue; if even that fails, the failure is logged
// and reported on the session's event log rather than dropped silently.
func (sm *SessionManager) releaseAfterCompaction(ctx context.Context, sessionID string, rs *activeRuntimes) {
	if hook := sm.beforeCompactionRelease.Load(); hook != nil {
		(*hook)(sessionID, rs)
	}
	taker, ok := rs.runtime.(queuedMessageTaker)
	if !ok || !sm.runtimeActive(sessionID, rs) {
		rs.unlockStream(sm, sessionID)
		return
	}
	msg, kind, ok := taker.TakeQueuedMessage(ctx)
	if !ok {
		rs.unlockStream(sm, sessionID)
		return
	}
	if inject, ok := sm.followUpInjectors.Load(sessionID); ok {
		// The TUI owns its turns (and takes the stream guard to run them).
		// The injector only carries text; MultiContent is dropped here as
		// for every other injected follow-up/recall.
		rs.unlockStream(sm, sessionID)
		inject(ctx, msg.Content)
		return
	}
	err := sm.startTurnLocked(ctx, sessionID, rs, msg)
	if err == nil {
		return // the turn now owns rs.streaming
	}
	if errors.Is(err, errTurnMessageAdded) {
		// Already in the live session's history: queuing it again would
		// duplicate it.
		sm.reportResumeFailure(ctx, sessionID, fmt.Errorf("resuming input queued during compaction: %w", err))
	} else if rqErr := taker.RequeueQueuedMessage(ctx, msg, kind); rqErr != nil {
		sm.reportResumeFailure(ctx, sessionID, fmt.Errorf("resuming input queued during compaction: %w (and putting it back failed: %w)", err, rqErr))
	} else {
		slog.WarnContext(ctx, "Could not resume input queued during compaction; kept it queued",
			"session_id", sessionID, "queue", kind, "error", err)
	}
	rs.unlockStream(sm, sessionID)
}

func (sm *SessionManager) reportResumeFailure(ctx context.Context, sessionID string, err error) {
	slog.ErrorContext(ctx, "Queued input not processed", "session_id", sessionID, "error", err)
	sm.appendSessionEvent(sessionID, runtime.ErrorForSession(sessionID, err.Error()))
}
