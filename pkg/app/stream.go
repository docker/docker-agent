package app

import (
	"context"
	"log/slog"
	"sync"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tui/messages"
)

// defaultRuntimeEventBuffer matches Summarize and Runtime.RunStream;
// wide enough that a fork-skill sub-session won't block the producer.
const defaultRuntimeEventBuffer = 100

// SetStreamGuard replaces the stream guard held around direct RunStream calls
// and title persistence.
func (a *App) SetStreamGuard(l sync.Locker) {
	a.streamGuardMu.Lock()
	defer a.streamGuardMu.Unlock()
	a.streamGuard = l
}

func (a *App) currentStreamGuard() sync.Locker {
	a.streamGuardMu.RLock()
	defer a.streamGuardMu.RUnlock()
	return a.streamGuard
}

// deletableStreamGuard is optionally implemented by a streamGuard backed by a
// SessionManager attachment so direct runs abort when the attachment was torn
// down by a session deletion (including one inherited from a handoff).
type deletableStreamGuard interface {
	Deleted() bool
}

// acquireStreamGuard locks a.streamGuard (set via WithStreamGuard) and
// returns the matching release func and whether the run may proceed, or a
// no-op release and true when no guard is attached (a bare App with no
// SessionManager to race against). Callers must hold the lock for the entire
// direct RunStream call — acquire it before mutating the session and defer the
// release only after the stream ends — mirroring the order
// SessionManager.RunSession already uses so a concurrent AddMessage/
// UpdateMessage/RunSession sees this stream as busy the same way (#3590).
func (a *App) acquireStreamGuard() (func(), bool) {
	return a.acquireStreamGuardFor(a.currentStreamGuard())
}

func (a *App) acquireStreamGuardFor(guard sync.Locker) (func(), bool) {
	if guard == nil {
		return func() {}, true
	}
	guard.Lock()
	if g, ok := guard.(deletableStreamGuard); ok && g.Deleted() {
		guard.Unlock()
		return func() {}, false
	}
	return guard.Unlock, true
}

// rejectDirectRun finishes a Run, Retry or RunWithMessage whose stream guard
// was refused because the session was deleted. The runtime is never started,
// so the terminal event is emitted here: consumers clear their "Working…"
// state and advance their message queue only on a StreamStoppedEvent.
func (a *App) rejectDirectRun(ctx context.Context, sess *session.Session) {
	ctx = context.WithoutCancel(ctx)
	a.sendEvent(ctx, runtime.StreamStopped(sess.ID, a.runtime.CurrentAgentName(ctx), runtime.TurnEndReasonError))
}

func (a *App) runGuardedStream(ctx context.Context, cancel context.CancelFunc, run func(ctx context.Context, sess *session.Session)) {
	ctx = a.operationContext(ctx)
	ctx = a.ensureEventContext(ctx)
	a.cancel = cancel
	sess := a.session
	guard := a.currentStreamGuard()

	go func() {
		release, ok := a.acquireStreamGuardFor(guard)
		if !ok {
			a.rejectDirectRun(ctx, sess)
			return
		}
		defer release()
		if ctx.Err() != nil {
			return
		}
		run(ctx, sess)
	}()
}

// Run one agent loop
func (a *App) Run(ctx context.Context, cancel context.CancelFunc, message string, attachments []messages.Attachment) {
	a.runGuardedStream(ctx, cancel, func(ctx context.Context, sess *session.Session) {
		var multiContent []chat.MessagePart
		if len(attachments) > 0 {
			multiContent = a.buildUserMultiContent(ctx, sess, message, attachments)
		}
		msg := session.UserMessage(message, multiContent...)
		msg.Message.Recall = runtime.IsRecall(ctx)
		sess.AddMessage(msg)
		stream := a.runtime.RunStream(ctx, sess)
		a.maybeStartAutoTitle(ctx, sess)
		a.forwardRunStreamEvents(ctx, sess, stream, nil)
	})
}

// Retry re-runs the agent loop on the current session without adding a new
// user message. It is used to resume the conversation after an error: the
// session already holds the messages exchanged so far, so RunStream picks up
// from where it left off.
//
// RunStream re-emits a UserMessageEvent for the trailing session message at
// startup (before StreamStarted) whenever SendUserMessage is set. On retry
// that message is already displayed, so forwarding the re-emission would
// duplicate the user bubble — or, when the tail is a tool/assistant message,
// render non-user content inside a spurious user bubble. We suppress any
// UserMessageEvent observed before StreamStarted to drop exactly that
// re-emission; genuine user messages injected mid-run (steer / follow-up)
// arrive after StreamStarted and are forwarded normally.
func (a *App) Retry(ctx context.Context, cancel context.CancelFunc) {
	a.runGuardedStream(ctx, cancel, func(ctx context.Context, sess *session.Session) {
		streamStarted := false
		a.forwardRunStreamEvents(ctx, sess, a.runtime.RunStream(ctx, sess), func(event runtime.Event) bool {
			switch event.(type) {
			case *runtime.StreamStartedEvent:
				streamStarted = true
			case *runtime.UserMessageEvent:
				if !streamStarted {
					return false
				}
			}
			return true
		})
	})
}

// RunWithMessage runs the agent loop with a pre-constructed message.
// This is used for special cases like image attachments.
func (a *App) RunWithMessage(ctx context.Context, cancel context.CancelFunc, msg *session.Message) {
	a.runGuardedStream(ctx, cancel, func(ctx context.Context, sess *session.Session) {
		sess.AddMessage(msg)
		stream := a.runtime.RunStream(ctx, sess)
		a.maybeStartAutoTitle(ctx, sess)
		a.forwardRunStreamEvents(ctx, sess, stream, nil)
	})
}

func (a *App) CompactSession(ctx context.Context, cancel context.CancelFunc, additionalPrompt string) {
	ctx = a.operationContext(ctx)
	ctx = a.ensureEventContext(ctx)
	a.cancel = cancel

	sess := a.session
	if sess == nil {
		cancel()
		return
	}

	go func() {
		defer cancel()

		agentName := a.runtime.CurrentAgentName(ctx)
		completed := false
		events := make(chan runtime.Event, defaultRuntimeEventBuffer)
		go func() {
			defer close(events)
			a.runtime.Summarize(ctx, sess, additionalPrompt, runtime.NewChannelSink(events))
		}()
		for event := range events {
			if ctx.Err() != nil {
				continue
			}
			if e, ok := event.(*runtime.SessionCompactionEvent); ok && e.Status == "completed" {
				completed = true
			}
			a.sendEvent(ctx, event)
		}
		if !completed && ctx.Err() == nil {
			// The compaction never emitted its started/completed pair (e.g. a
			// pre_compact / before_compaction hook vetoed it). Synthesize the
			// terminal event so the TUI unsticks, but report it as skipped —
			// nothing was compacted.
			a.sendEvent(ctx, runtime.SessionCompactionCompleted(sess.ID, runtime.CompactionOutcomeSkipped, agentName))
		}
	}()
}

// isElicitationRequestEvent reports whether event is an
// *runtime.ElicitationRequestEvent.
func isElicitationRequestEvent(event runtime.Event) bool {
	_, ok := event.(*runtime.ElicitationRequestEvent)
	return ok
}

// elicitationSinkMirror is an optional runtime capability satisfied by
// runtimes whose OnElicitationRequest sink is the single, exactly-once
// delivery point for elicitation requests even though the runtime ALSO
// best-effort-mirrors the same event onto its RunStream channel, for the
// benefit of out-of-process consumers reading RunStream directly (see
// runtime.LocalRuntime.MirrorsElicitationOnRunStream and elicitationHandler,
// #3584).
type elicitationSinkMirror interface {
	MirrorsElicitationOnRunStream()
}

// mustSkipMirroredElicitation reports whether rt implements
// elicitationSinkMirror, i.e. whether Start's OnElicitationRequest sink
// already delivers every elicitation from rt exactly once, making
// any *runtime.ElicitationRequestEvent read directly off RunStream a
// duplicate that Run/Retry/RunWithMessage must skip to avoid a second
// dialog for the same request.
//
// Runtimes that do NOT implement it (remote.Runtime, whose
// OnElicitationRequest is a documented no-op) deliver elicitations ONLY via
// RunStream, so that copy is the sole delivery and must reach a.events
// unfiltered — an earlier fix skipped this event unconditionally and
// silently dropped every remote elicitation as a result (#3584 review).
func mustSkipMirroredElicitation(rt runtime.Runtime) bool {
	_, ok := rt.(elicitationSinkMirror)
	return ok
}

// forwardRunStreamEvents drains ch and forwards each event to a.events,
// applying the bookkeeping shared by Run, Retry, and RunWithMessage. This is
// the SINGLE place that decides whether a RunStream event reaches a.events:
// centralizing it here (instead of three copies of the same loop) is what
// lets one set of tests cover all three entry points, and makes it
// impossible for one of them to silently regress independently of the
// others (#3584 review — Retry and RunWithMessage had duplicated this exact
// logic untested).
//
// filter, when non-nil, runs after the elicitation-mirroring skip below and
// may itself veto forwarding an event by returning false. Retry uses it to
// suppress the pre-StreamStarted re-emitted user message; Run and
// RunWithMessage pass nil.
func (a *App) forwardRunStreamEvents(ctx context.Context, sess *session.Session, ch <-chan runtime.Event, filter func(event runtime.Event) (forward bool)) {
	ctx = a.ensureEventContext(ctx)
	skipMirroredElicitation := mustSkipMirroredElicitation(a.runtime)

	// sawRootStop/sawRootError/agentName drive the #4136 fallback below: the
	// runtime documents channel close (not receipt of StreamStoppedEvent) as
	// the terminal signal, and may drop the event under back-pressure
	// (LocalRuntime.finalizeEventChannel). Only a root-session stop counts —
	// a sub-session (delegation/fork) stop leaves the root stream running.
	var (
		sawRootStop  bool
		sawRootStart bool
		sawRootError bool
		agentName    string
	)

	for event := range ch {
		isRoot := isRootSessionEvent(event, sess.ID)
		isRootStart := false
		if isRoot {
			if name := event.GetAgentName(); name != "" {
				agentName = name
			}
			switch event.(type) {
			case *runtime.StreamStartedEvent:
				if !sawRootStart {
					sawRootStart = true
					isRootStart = true
				}
			case *runtime.StreamStoppedEvent:
				// Tracked here — before the cancellation/filter/dedupe checks
				// below — so a filter that happens to veto a genuine root stop
				// can never leave this bookkeeping thinking none arrived and
				// synthesize a spurious duplicate.
				sawRootStop = true
			case *runtime.ErrorEvent:
				sawRootError = true
			}
		}

		// If context is cancelled, continue draining but don't forward events
		// — except StreamStoppedEvent, which must always propagate so the
		// supervisor can mark the session as no longer running.
		if ctx.Err() != nil {
			if _, ok := event.(*runtime.StreamStoppedEvent); ok {
				// ctx is cancelled; detach cancellation but keep its trace
				// context so the stop event still reaches subscribers.
				a.sendEvent(context.WithoutCancel(ctx), event)
			}
			continue
		}

		// Already delivered via the OnElicitationRequest sink (Start) for
		// runtimes that mirror it onto RunStream too; skip that duplicate
		// copy to avoid a second dialog for the same request. Runtimes that
		// deliver ONLY via RunStream (e.g. remote.Runtime) are unaffected —
		// mustSkipMirroredElicitation is false for them (#3584 review).
		if skipMirroredElicitation && isElicitationRequestEvent(event) {
			continue
		}

		if filter != nil && !filter(event) {
			continue
		}

		a.sendEvent(ctx, event)
		if isRootStart && a.titleGen != nil && !a.titleJobs.HasSpinner(sess.ID) && sess.TitleSnapshot() == "" {
			a.sendEvent(ctx, runtime.SessionTitle(sess.ID, ""))
		}
	}

	if !sawRootStop {
		a.synthesizeStreamStopped(ctx, sess.ID, agentName, sawRootError)
	}
	a.maybeRefineTitle(ctx, sess)
}

// isRootSessionEvent reports whether event belongs to the given root
// session rather than a sub-session (delegation or fork-skill child).
// Events that don't implement [runtime.SessionScoped], or that carry an
// empty SessionID, are treated as root-scoped by convention — matching how
// [runtime.SessionScoped] consumers elsewhere (e.g. the supervisor's
// isTopLevelStream) already interpret an absent session id.
func isRootSessionEvent(event runtime.Event, sessionID string) bool {
	scoped, ok := event.(runtime.SessionScoped)
	if !ok {
		return true
	}
	id := scoped.GetSessionID()
	return id == "" || id == sessionID
}

// synthesizeStreamStopped sends a StreamStoppedEvent for sessionID when the
// runtime's event channel closed without forwarding one (#4136). Consumers
// (the chat page, the supervisor) clear their "Working…" state only on
// receipt of this event and treat channel close as the terminal signal only
// in the runtime's documentation, not in their own code — so a dropped
// event (see LocalRuntime.finalizeEventChannel's non-blocking emit) leaves
// them stuck indefinitely without this fallback.
func (a *App) synthesizeStreamStopped(ctx context.Context, sessionID, agentName string, sawError bool) {
	reason := runtime.TurnEndReasonNormal
	switch {
	case ctx.Err() != nil:
		reason = runtime.TurnEndReasonCanceled
	case sawError:
		reason = runtime.TurnEndReasonError
	}
	if agentName == "" {
		agentName = a.runtime.CurrentAgentName(ctx)
	}
	slog.WarnContext(ctx, "runtime stream closed without a StreamStoppedEvent; synthesizing one",
		"session_id", sessionID, "reason", reason)
	// ctx may already be cancelled; detach cancellation but keep its trace
	// context so the synthesized stop still reaches subscribers, mirroring
	// the ctx-cancelled StreamStoppedEvent forwarding above.
	a.sendEvent(context.WithoutCancel(ctx), runtime.StreamStopped(sessionID, agentName, reason))
}
