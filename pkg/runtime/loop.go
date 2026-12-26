package runtime

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"
	"uuid"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/httpclient"
	"github.com/docker/docker-agent/pkg/model/provider"
	"github.com/docker/docker-agent/pkg/modelsdev"
	"github.com/docker/docker-agent/pkg/runtime/pricing"
	"github.com/docker/docker-agent/pkg/runtime/toolexec"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/telemetry/genai"
	"github.com/docker/docker-agent/pkg/tools"
	bgagent "github.com/docker/docker-agent/pkg/tools/builtin/agent"
	"github.com/docker/docker-agent/pkg/tools/builtin/backgroundjobs"
	"github.com/docker/docker-agent/pkg/tools/builtin/plan"
	"github.com/docker/docker-agent/pkg/tools/builtin/sessioncontext"
	"github.com/docker/docker-agent/pkg/userconfig"
)

// registerDefaultTools wires up the built-in tool handlers (session context,
// background agents) into the runtime's tool dispatch map. Caller-bound
// handlers (transfer_task, handoff, change_model, ...) are bound per call in
// processToolCalls.
func (r *LocalRuntime) registerDefaultTools() {
	r.toolMap[sessioncontext.ToolNameListSessions] = r.handleListSessions
	r.toolMap[sessioncontext.ToolNameReadSession] = r.handleReadSession

	r.bgAgents.RegisterHandlers(func(name string, fn func(context.Context, *session.Session, tools.ToolCall) (*tools.ToolCallResult, error)) {
		r.toolMap[name] = func(ctx context.Context, sess *session.Session, tc tools.ToolCall, _ EventSink, _ tools.Runtime) (*tools.ToolCallResult, error) {
			return fn(ctx, sess, tc)
		}
	})
}

// emitHookDrivenShutdown fans out the standard Error /
// notification(level=error) / on_error stanzas when a blocking hook
// (e.g. post_tool_use or before_llm_call) signals run termination.
func (r *LocalRuntime) emitHookDrivenShutdown(
	ctx context.Context,
	a *agent.Agent,
	sess *session.Session,
	message string,
	events EventSink,
) {
	if message == "" {
		// aggregate() may leave Result.Message empty on a deny
		// verdict (e.g. exit 2 without stderr, or block without a
		// reason).
		message = "Agent terminated by a hook."
	}
	r.emitError(ctx, sess, ErrorCodeHookBlocked, message, events)
	r.notifyError(ctx, a, sess.ID, message)
}

// finalizeEventChannel performs cleanup at the end of a RunStream goroutine:
// emits the StreamStopped event, fires hooks, records telemetry, restores the
// previous elicitation channel, and closes the events channel.
//
// reason is one of the turnEndReason* constants (or
// StreamStopReasonMaxIterations), or empty when the stream exits before any
// turn classifies it (e.g. tool setup failure), and classifies how the
// stream ended (e.g. "normal", "error", "canceled"). It is surfaced in
// the StreamStoppedEvent so external consumers (boards, dashboards) can
// distinguish between successful completion, crashes, and user-initiated
// stops without reverse-engineering reconnect failures.
//
// Ordering (decided in #3074): StreamStopped is emitted before the session-end
// hooks and telemetry run, not after, so consumers react immediately (the TUI
// stops its spinner and drains its queued messages) instead of waiting behind
// potentially slow user-configured session_end hooks. This is safe because
// those hooks dispatch with a nil event sink and never emit onto this channel,
// so StreamStopped stays the last event a consumer observes. The authoritative
// "all cleanup done" signal is the channel close (done last, in
// restoreAndClose) that terminates a `for range`, not the StreamStopped event.
//
// Delivery: StreamStopped is delivered with a bounded blocking send (see
// [boundedChannelSink]) rather than a plain non-blocking one. A consumer
// still draining the channel — including one that already got Esc or
// otherwise cancelled its context, since the TUI keeps draining until close —
// reliably receives it. It is dropped only if nothing accepts it within
// streamStoppedTimeout, i.e. the consumer has genuinely abandoned the channel
// (#4136 fixed the non-blocking drop that caused this; #3070 is why the send
// is bounded rather than unbounded). Consumers must still rely on the channel
// close, not on receiving StreamStopped, as the one guaranteed terminal
// signal.
func (r *LocalRuntime) finalizeEventChannel(ctx context.Context, sess *session.Session, streamID, reason string, finishReason chat.FinishReason, prevElicitationCh chan Event, events chan<- Event) {
	a := r.resolveSessionAgent(sess)

	if ctx.Err() != nil && reason == "" {
		reason = turnEndReasonCanceled
	}

	// Bounded, not unbounded: an abandoned consumer must not hang teardown
	// forever (#3070), but a live one draining past cancellation must still
	// get this event (#4136) — so this never selects on ctx.Done().
	stopped := StreamStopped(sess.ID, a.Name(), reason).(*StreamStoppedEvent)
	stopped.StreamID = streamID
	stopped.FinishReason = finishReason
	bounded(&channelSink{ch: events}, r.streamStoppedTimeout()).Emit(stopped)

	// Execute session end hooks with a context that won't be cancelled so
	// cleanup hooks run even when the stream was interrupted (e.g. Ctrl+C).
	r.executeSessionEndHooks(context.WithoutCancel(ctx), sess, a)

	// on_user_input means "the agent is now waiting for the user". Only a
	// root interactive stream hands control back to a user when it ends;
	// sub-session and non-interactive teardowns (background agents, MCP
	// serve, A2A, evals) have nobody to wait for and must not fire it (#4004).
	if !sess.IsSubSession() && !sess.NonInteractive {
		r.executeOnUserInputHooks(ctx, a, sess.ID, "stream stopped")
	}

	r.telemetry.RecordSessionEnd(ctx)

	// End the stream's span (runtime.session) before closing the channel:
	// consumers return as soon as it closes, and the process may then shut
	// telemetry down and exit.
	trace.SpanFromContext(ctx).End()

	if !sess.IsSubSession() && r.apps != nil {
		r.apps.end()
	}
	r.elicitation.restoreAndClose(events, prevElicitationCh)
}

// streamStoppedTimeout returns the bounded-delivery deadline for the
// StreamStopped emit in finalizeEventChannel, falling back to
// defaultStreamStoppedDeliveryTimeout when unset (e.g. a *LocalRuntime built
// directly as a struct literal in tests, bypassing NewLocalRuntime).
func (r *LocalRuntime) streamStoppedTimeout() time.Duration {
	if r.streamStoppedDeliveryTimeout > 0 {
		return r.streamStoppedDeliveryTimeout
	}
	return defaultStreamStoppedDeliveryTimeout
}

// RunStream starts the agent's interaction loop and returns a channel of events.
// The returned channel is closed when the loop terminates (success, error, or
// context cancellation). Each iteration: sends messages to the model, streams
// the response, executes any tool calls, and loops until the model signals stop
// or the iteration limit is reached.
func (r *LocalRuntime) RunStream(ctx context.Context, sess *session.Session) <-chan Event {
	return r.runStream(ctx, sess, defaultIdleStreamRetryPolicy(), nil)
}

func (r *LocalRuntime) streamStartAgentName(sess *session.Session) string {
	// Routed root sessions restart at the shared entry agent in beginRouting;
	// ignore any RouteAgent left over from the previous request.
	if sess.Routed() && sess.AgentName == "" {
		return r.currentAgentName()
	}
	return r.sessionAgentName(sess)
}

// runStream starts the run loop for sess. resume is the checkpoint the run is
// taken up from; it is nil for a new run.
func (r *LocalRuntime) runStream(ctx context.Context, sess *session.Session, idleRetryPolicy idleStreamRetryPolicy, resume *checkpoint) <-chan Event {
	slog.DebugContext(ctx, "Starting runtime stream", "agent", r.streamStartAgentName(sess), "session_id", sess.ID)
	events := make(chan Event, defaultEventChannelCapacity)
	rootStream := !sess.IsSubSession()
	if rootStream {
		if r.apps != nil {
			if err := r.apps.begin(nil); err != nil {
				events <- ErrorForSession(sess.ID, err.Error())
				close(events)
				return events
			}
		}
		r.activeRootStreams.Add(1)
		// Install a fresh budget for this run. Sub-sessions deliberately
		// skip this: they share the root's tracker so a fan-out spends
		// against one wallet rather than one allowance per child.
		r.ensureBudget()
	}

	// Register before the run goroutine starts so the session is listed in
	// the /context team view (and targetable for explicit compaction) for
	// the whole lifetime of its stream.
	entry := r.registerLiveSessionWithIdleRetry(sess, idleRetryPolicy)

	// Acquire the scope before persisting so any store-side toolset activations
	// (e.g. slash commands run against another row) are hydrated into the scope
	// and mirrored onto sess rather than overwritten by UpdateSession, carrying
	// the store's toolset-history forward rather than re-anchoring on a stale
	// sess snapshot. For a resumed run (continuing), keep the checkpoint
	// authoritative while keeping any slash-command activations made since the
	// session was read.
	agents := r.teamAgents()
	fresh, freshSeq := r.acquireSessionToolsetScope(tools.WithStateScope(ctx, sess.ID), sess, agents, resume != nil)
	persistRoot := func(changed bool) error {
		// When fresh was loaded from store on a non-resumed stream, the session row
		// already exists; persist only runtime-managed toolset attributes so a stale
		// caller snapshot cannot overwrite concurrent Starred/Title/daw.* metadata.
		if resume == nil && fresh != nil {
			if changed {
				r.persistMetadata(ctx, sess, "session", func(ctx context.Context, _ session.Store) error {
					return r.persistToolsetAttributes(ctx, sess)
				})
			}
			return nil
		}
		r.persistMetadata(ctx, sess, "session", func(ctx context.Context, store session.Store) error {
			return store.UpdateSession(ctx, sess)
		})
		return nil
	}
	_ = r.storeWithLiveToolsetStateWithBase(ctx, sess, fresh, freshSeq, resume == nil, resume == nil, false, persistRoot)
	go func() {
		if rootStream {
			defer r.activeRootStreams.Add(-1)
		}
		r.runStreamLoop(ctx, sess, entry, resume, events)
	}()
	return events
}

// runStreamLoop is the body of RunStream. Pulled out of the anonymous
// goroutine so it has a real name in stack traces and is easier to navigate
// in editors.
func (r *LocalRuntime) runStreamLoop(ctx context.Context, sess *session.Session, liveEntry *liveSessionEntry, resume *checkpoint, events chan Event) {
	streamID := uuid.NewV4().String()
	sink := streamDisplaySink{next: &channelSink{ch: events}, id: streamID}
	ctx = context.WithValue(ctx, scratchpadRootKey{}, liveEntry.treeRootID)
	ctx = tools.WithStateScope(ctx, sess.ID)

	// Seed the cagent session ID at the run-loop boundary so any
	// gateway-bound HTTP call originating from this loop can correlate
	// back to the originating session. Plumbing happens in
	// pkg/httpclient/userAgentTransport, gated on `X-Cagent-Forward`.
	initialAgent := r.streamStartAgentName(sess)
	ctx = httpclient.ContextWithSessionID(ctx, sess.ID)
	r.telemetry.RecordSessionStart(ctx, initialAgent, sess.ID)

	// Seed `gen_ai.conversation.id` into baggage at the session
	// boundary. Every span the runtime, providers, MCP client, RAG,
	// sandbox, evaluation, hooks, and (downstream) any subprocess
	// or remote service create from here on will pick it up
	// automatically without per-helper plumbing — and the value
	// rides over W3C `baggage` so it crosses MCP / sandbox /
	// HTTP boundaries too.
	ctx = genai.WithConversationID(ctx, sess.ID)

	// A non-interactive session (background_agents via runCollecting, MCP
	// serve, A2A, evals) has no live UI that can answer an OAuth elicitation,
	// and runCollecting drops events rather than forwarding them. If a remote
	// MCP toolset needs first-time OAuth, blocking on an elicitation that
	// nobody can answer hangs the sub-agent forever (issue #3200): the
	// connection context is detached with context.WithoutCancel, so not even
	// cancellation can unblock it. Mark the context so toolset Start() fails
	// fast with an AuthorizationRequiredError — the same fast-fail the startup
	// tool probe uses (see EmitStartupInfo) — instead of eliciting. A real user
	// authorizes such servers from an interactive turn (or transfer_task, which
	// keeps NonInteractive=false and forwards the dialog to the TUI).
	if sess.NonInteractive {
		ctx = tools.WithoutInteractivePrompts(ctx)
	}

	// runtime.session is the root span for one stream. gen_ai.* keys
	// are emitted alongside the legacy `agent` / `session.id` keys
	// so existing dashboards keep matching while spec-aware tooling
	// can filter by `gen_ai.conversation.id` and
	// `cagent.agent.name`. Legacy keys drop out under
	// OTEL_SEMCONV_STABILITY_OPT_IN=gen_ai_latest_experimental.
	sessionAttrs := []attribute.KeyValue{
		attribute.String(genai.AttrConversationID, sess.ID),
		attribute.String(genai.AttrAgentNameRuntime, initialAgent),
	}
	if genai.EmitLegacyAttributes() {
		sessionAttrs = append(sessionAttrs,
			attribute.String("agent", initialAgent),
			attribute.String("session.id", sess.ID),
		)
	}
	ctx, sessionSpan := r.startSpan(ctx, "runtime.session", trace.WithAttributes(sessionAttrs...))
	ar := &agentRun{r: r, sess: sess, parent: sessionSpan}
	ctx = withAgentRun(ctx, ar)

	// Swap in this stream's events channel for elicitation and save the
	// previous one so it can be restored on teardown. This allows nested
	// RunStream calls to temporarily own elicitation without losing the
	// parent's channel.
	prevElicitationCh := r.elicitation.swap(events)

	// streamReason records the exit reason from the final turn so
	// finalizeEventChannel can surface it in the StreamStoppedEvent.
	// It is copied from ls.exitReason after each runTurn.
	//
	// Register the cleanup defer immediately after the swap so every exit
	// path finalizes, including the early returns below (tool setup
	// failure, a user_prompt_submit hook signalling termination). Without
	// this, those early returns leak the events channel: a
	// `for range RunStream(...)` consumer hangs forever, and the elicitation bridge is left pointing
	// at this dead stream's channel.
	var streamReason string
	var streamFinishReason chat.FinishReason
	// rec is the record a durable runtime keeps of the run; it is nil, and
	// does nothing, on any other.
	rec := r.newRunRecord(sess, resume)
	ctx = withRunRecord(ctx, rec)
	defer func() {
		// A panic is a crash: the record stays, so the run is found again
		// and the crash counted. The stream is still closed before the
		// panic goes on.
		crash := recover()
		if crash == nil {
			if err := rec.settle(ctx); err != nil {
				// The run got to its end and its record is still there: it
				// did not end as far as the store knows.
				streamReason = r.stopUnrecorded(ctx, sess, r.resolveSessionAgent(sess), err, sink)
			}
		}
		r.releaseSessionToolsetScope(ctx, sess)
		spanReason := streamReason
		if crash != nil {
			spanReason = turnEndReasonError
		}
		ar.finish(spanReason, streamFinishReason)
		r.finalizeEventChannel(trace.ContextWithSpan(ctx, sessionSpan), sess, streamID, streamReason, streamFinishReason, prevElicitationCh, events)
		if crash != nil {
			panic(crash)
		}
	}()

	// Unregister from the live-session registry and execute any accepted
	// explicit-compaction request before the stream lifecycle closes.
	// Registered after the finalize defer so it runs first (LIFO): an
	// accepted request is processed before StreamStopped is emitted and
	// the events channel closes, so it can never be stranded.
	defer r.finishLiveSession(ctx, liveEntry)

	// Subscribe this stream to shared-plan change notifications for its
	// whole lifecycle. Registered once here rather than per iteration, and
	// the deferred release runs (LIFO) before finalizeEventChannel closes
	// the events channel — on every exit path, including errors and
	// cancellation — so no subscription outlives its sink.
	defer r.subscribePlanChanges(sess, sink)()
	defer r.subscribeToolsetEvents(sess, sink)()

	// A run does some things once, when it starts: it announces its prompt,
	// fires the hooks of a new run and looks for a cached answer. A run taken
	// up past that point has its state back instead.
	starting := resume == nil || resume.Phase == phaseStarting

	// Routed conversations restart at the entry agent and let before_agent_run
	// pick the agent that actually runs, before anything is prepared for it.
	var route *routeState
	if starting {
		route = r.startRouting(ctx, sess)
	} else {
		route = resume.State.Route
	}
	a := r.turnAgent(sess, resume)
	// The prompt is what the user last wrote, when a run that is starting
	// has that to answer. A new run announces it; one taken up again has
	// announced it already.
	var prompt chat.Message
	var promptEvent *UserMessageEvent
	var input *session.Message
	if starting && sess.SendUserMessage {
		if item, position, ok := sess.PromptItem(); ok {
			prompt = item.Message
			if resume == nil {
				promptEvent = userMessageEvent(prompt, sess.ID, position).(*UserMessageEvent)
				input = promptEvent.sessionMessage()
				// Older transcripts only have the database row ID.
				input.ID = item.ID
				if prompt.CreatedAt != "" {
					input.Message.CreatedAt = prompt.CreatedAt
				}
				input.Message.Recall = prompt.Recall
			}
		}
	}
	if resume == nil {
		if err := rec.begin(ctx, input); err != nil {
			streamReason = r.stopUnrecorded(ctx, sess, a, err, sink)
			return
		}
	}
	emitPrompt := func() {
		if promptEvent == nil {
			return
		}
		// A durable run stored its prompt as it began.
		if rec == nil {
			r.persist(ctx, sess, "run prompt", func(ctx context.Context, store session.Store) error {
				if prompts, ok := store.(interface {
					AddRunPrompt(ctx context.Context, sessionID string, msg *session.Message) (int64, error)
				}); ok {
					_, err := prompts.AddRunPrompt(ctx, sess.ID, input)
					return err
				}
				_, err := store.AddMessage(ctx, sess.ID, input)
				return err
			})
		}
		sink.Emit(promptEvent)
	}
	var stop *routeStop
	switch {
	case route == nil:
		stop = r.routingUnsupported(route, a)
	case starting:
		// The prompt precedes any route taken by a before_agent_run hook.
		emitPrompt()
		a, stop = r.activateAgent(ctx, sess, a, route, sink)
	}
	if stop != nil {
		streamReason = r.stopRouting(ctx, sess, a, stop, sink)
		return
	}
	ctx = ar.enter(ctx, a)

	ls := &loopState{
		idleRetry:  liveEntry.idleRetry,
		compaction: newCompactionController(r, sess, sink, userconfig.Get()),
	}
	defer ls.compaction.Close(ctx)
	if starting {
		// session_start fires once per run. Its AdditionalContext
		// (typically the AddEnvironmentInfo env block) is held as transient
		// extras and threaded into every model call below — never added to
		// the visible transcript (with cache_stable_prompts it is persisted
		// only in the instruction-context snapshot), to keep the transcript
		// clean and the user message tail stable.
		sessionStart := r.executeSessionStartHooks(ctx, sess, a, sink)
		ls.runState = runState{
			MaxIterations:          sess.MaxIterations,
			SessionStartMsgs:       sessionStart.messages,
			SessionStartLegacyMsgs: sessionStart.legacyMessages(),
			SessionStartSources:    sessionStart.sources,
			Route:                  route,
		}
	} else {
		ls.runState = resume.State
	}

	// Emit team information
	details, pendingHarnesses := r.agentDetailsFromTeamWithPending(ctx)
	sink.Emit(TeamInfo(details, a.Name()))
	if len(pendingHarnesses) > 0 {
		refreshCtx := ctx
		done := make(chan struct{})
		go func() {
			defer close(done)
			r.refreshPendingHarnesses(refreshCtx, pendingHarnesses, func(ev Event) bool {
				wait := r.streamStoppedTimeout()
				timer := time.NewTimer(wait)
				defer timer.Stop()
				select {
				case events <- ev:
					return true
				case <-timer.C:
					slog.WarnContext(refreshCtx, "dropping harness refresh event: consumer did not drain within the delivery deadline", "wait", wait)
					return false
				case <-refreshCtx.Done():
					return false
				}
			})
		}()
		defer func() {
			<-done
		}()
	}

	// Surface the run budget from the first frame, before any model call,
	// so the configured ceilings are visible immediately rather than only
	// after the first priced turn. A run that fails on its very first call
	// (e.g. a bad API key) still shows its budget was active.
	if b := r.currentBudget(); b != nil {
		sink.Emit(BudgetUsage(sess.ID, a.Name(), b.snapshot()))
	}

	ctx = tools.WithHandlerScope(ctx, tools.HandlerScope{
		Elicitation: r.elicitationHandler,
		OAuthSuccess: func() {
			sink.Emit(Authorization(tools.ElicitationActionAccept, r.resolveSessionAgent(sess).Name()))
		},
	})

	r.emitAgentWarnings(a, sink)
	for _, name := range r.team.AgentNames() {
		if configured, err := r.team.Agent(name); err == nil {
			r.configureToolsetHandlers(configured)
		}
	}

	agentTools, err := r.getTools(ctx, sess, a, sessionSpan, sink, true)
	if err != nil {
		r.emitError(ctx, sess, ErrorCodeToolFailed, fmt.Sprintf("failed to get tools: %v", err), sink)
		return
	}

	// Record the catalogue size on the session span — answers "how
	// many tools could this turn actually use?" without having to
	// walk into per-toolset spans. Stamped after exclusion filters
	// so the count matches what was offered to the model.
	sessionSpan.SetAttributes(attribute.Int("cagent.agent.tools.count", len(agentTools)))

	sink.Emit(ToolsetInfo(len(agentTools), false, a.Name()))

	if route == nil {
		emitPrompt()
	}
	if prompt.Role == chat.MessageRoleUser {
		text, attached := promptText(prompt.Content, prompt.MultiContent)
		stop, msg, ctxMsgs := r.executeUserPromptSubmitHooks(promptHookContext(ctx, attached), sess, a, text, sink)
		if stop {
			slog.WarnContext(ctx, "user_prompt_submit hook signalled run termination",
				"agent", a.Name(), "session_id", sess.ID, "reason", msg)
			r.emitHookDrivenShutdown(ctx, a, sess, msg, sink)
			return
		}
		if sess.Origin == session.OriginAGUI {
			ls.pendingPromptAcceptance = input
		}
		ls.UserPromptMsgs = ctxMsgs
	}

	sink.Emit(StreamStarted(sess.ID, a.Name()))

	if starting && a.HasHarness() && rec == nil {
		streamReason = r.runHarnessAgent(ctx, sess, a, ls.pendingPromptAcceptance, sink)
		return
	}

	// Response cache lookup. On a hit, replay the stored answer and
	// skip the model entirely. The matching storage half is
	// implemented as the cache_response stop-hook builtin (see
	// runtime/cache.go and getHooksExecutor).
	if starting && r.tryReplayCachedResponse(ctx, sess, a, sink) {
		if ls.Route == nil {
			return
		}
		// A replayed answer is a completion like any other: it may still route onward.
		outcome, stop := r.routeCompletion(ctx, sess, a, sess.GetLastAssistantMessageContent(), ls, sink)
		switch outcome {
		case routeStopped:
			streamReason = r.stopRouting(ctx, sess, a, stop, sink)
			return
		case routeFinished:
			return
		case routeContinued:
		}
	}

	// Polling and waiting legitimately repeat identical arguments.
	loopThreshold := sess.MaxConsecutiveToolCalls
	if loopThreshold == 0 {
		loopThreshold = 5 // default: always active
	}
	ls.loopDetector = toolexec.NewLoopDetector(loopThreshold,
		bgagent.ToolNameViewBackgroundAgent,
		bgagent.ToolNameListBackgroundAgents,
		bgagent.ToolNameWaitBackgroundAgents,
		backgroundjobs.ToolNameViewBackgroundJob,
	)
	ls.loopDetector.Restore(ls.Loop)

	// A run taken up again enters its first turn at the step it was cut off
	// in, with the answer that turn's model step had left.
	from, answer := phaseModel, (*modelAnswer)(nil)
	if !starting {
		from, answer = resume.Phase, resume.Answer
	}
	// recorded says the record already stands where the run is: at the step
	// it is taken up at. Saving it again would pass for progress.
	recorded := !starting

	for {
		// A turn is prepared for its model step unless the run is taken up
		// past it: what comes before the model is asked has no place between
		// a model's tool calls and their results.
		entering := from == phaseModel

		// What precedes the turn's agent belongs to the agent still running.
		ctx := ar.current(ctx)

		// Pause the loop here if /pause has been toggled on. Any in-flight
		// LLM request and its tool calls have already completed. Emit a
		// RuntimePaused event right before blocking so the TUI can flip its
		// indicator from "Pausing…" to "Paused".
		if r.isPaused() {
			sink.Emit(Paused(sess.ID, a.Name()))
			if err := r.waitIfPaused(ctx); err != nil {
				return
			}
		}

		// Execute any explicitly requested (/context) compaction for this
		// session now, at the iteration boundary: no model turn is in flight,
		// so the compaction snapshot cannot race with messages being appended
		// between the snapshot and ApplyCompaction.
		if entering {
			r.runQueuedCompaction(ctx, liveEntry)
		}

		a = r.resolveSessionAgent(sess)
		switch {
		case !entering:
			a = r.turnAgent(sess, resume)
		case ls.Route != nil:
			a, stop = r.activateAgent(ctx, sess, a, ls.Route, sink)
		default:
			stop = r.routingUnsupported(ls.Route, a)
		}
		if stop != nil {
			streamReason = r.stopRouting(ctx, sess, a, stop, sink)
			return
		}
		ctx = ar.enter(ctx, a)
		if rec != nil && a.HasHarness() {
			// A harness does its work outside the conversation: there
			// would be no step to take the run up at. This holds for the
			// agent a run starts with and for any it is handed to.
			r.emitError(ctx, sess, "", fmt.Sprintf("Agent %q runs in an external harness, which a durable runtime cannot run.", a.Name()), sink)
			streamReason = turnEndReasonError
			return
		}

		// Reset tool-derived state on agent switch so warnings and model
		// overrides do not inherit the previous agent's tool activity.
		if a.Name() != ls.PrevAgentName {
			ls.ToolModelOverride = ""
			ls.PrevTurnMadeToolCalls = false
			ls.StructuredOutputReminders = 0
			ls.RetryOf = ""
			ls.PrevAgentName = a.Name()
		}

		r.emitAgentWarnings(a, sink)

		r.hydrateSessionAgent(ctx, sess, a)

		agentTools, err := r.getTools(ctx, sess, a, sessionSpan, sink, true)
		if err != nil {
			r.emitError(ctx, sess, ErrorCodeToolFailed, fmt.Sprintf("failed to get tools: %v", err), sink)
			return
		}

		// Emit updated tool count. After a ToolListChanged MCP notification
		// the cache is invalidated, so getTools above re-fetches from the
		// server and may return a different count.
		sink.Emit(ToolsetInfo(len(agentTools), false, a.Name()))

		// A turn entered past its model step was let through before the run
		// was cut off.
		if entering {
			// Check iteration limit
			newMax, decision := r.enforceMaxIterations(ctx, sess, a, ls.Iteration, ls.MaxIterations, sink)
			if decision == iterationStop {
				streamReason = StreamStopReasonMaxIterations
				if ctx.Err() != nil {
					streamReason = turnEndReasonCanceled
				}
				return
			}
			ls.MaxIterations = newMax

			// Check the run budget. Placed next to the iteration cap because
			// both are "should this run keep going" questions answered at the
			// turn boundary, before a model call is paid for.
			if r.enforceBudget(ctx, sess, a, sink) == iterationStop {
				streamReason = turnEndReasonBudgetExceeded
				return
			}
		}

		// Exit immediately if the stream context has been cancelled (e.g., Ctrl+C)
		if err := ctx.Err(); err != nil {
			slog.DebugContext(ctx, "Runtime stream context cancelled, stopping loop", "agent", a.Name(), "session_id", sess.ID)
			return
		}
		slog.DebugContext(ctx, "Starting conversation loop iteration", "agent", a.Name())

		model := a.Model(ctx)

		// Per-tool model routing: use a cheaper model for this turn
		// if the previous tool calls specified one, then reset.
		if ls.ToolModelOverride != "" {
			if overrideModel, err := r.resolveModelRef(ctx, ls.ToolModelOverride); err != nil {
				slog.WarnContext(ctx, "Failed to resolve per-tool model override; using agent default",
					"model_override", ls.ToolModelOverride, "error", err)
			} else {
				slog.InfoContext(ctx, "Using per-tool model override for this turn",
					"agent", a.Name(), "override", overrideModel.ID().String(), "primary", model.ID().String())
				model = overrideModel
			}
		}

		modelID := model.ID()

		// Notify sidebar of the model for this turn. For rule-based
		// routing, the actual routed model is emitted from within the
		// stream once the first chunk arrives.
		info := AgentInfo(a.Name(), modelID.String(), a.Description(), a.WelcomeMessage()).(*AgentInfoEvent)
		info.SessionID = sess.ID
		sink.Emit(info)

		slog.DebugContext(ctx, "Using agent", "agent", a.Name(), "model", modelID.String())
		slog.DebugContext(ctx, "Getting model definition", "model_id", modelID.String())
		m, err := r.modelsStore.GetModel(ctx, modelID)
		if err != nil {
			slog.DebugContext(ctx, "Failed to get model definition", "error", err)
		}
		// We can only compact if we know the context limit.
		// resolveContextLimit prefers the declared context_window (or
		// provider_opts.context_size), then tries provider discovery and
		// the models.dev catalogue. The lookup above is reused inside resolveContextLimit
		// only when no window is declared; we keep the explicit call
		// here because m is also passed to [pricing.ComputeMessageCost] for
		// per-turn cost computation.
		// resolveContextLimit yields the primary model's window; effectiveContextLimit
		// caps it to the dedicated compaction model's (smaller) window when one is
		// configured, so the session operates within a budget the summary call can
		// always ingest. The capped value drives both the proactive compaction
		// trigger and the UI context gauge (issue #3241); it equals the primary
		// window unless a smaller compaction model is configured.
		contextLimit := r.effectiveContextLimit(ctx, a, r.resolveContextLimit(ctx, model, modelID))

		if entering {
			ls.compaction.BeforeTurn(ctx, a, contextLimit)

			// Drain steer messages queued while idle or before the first model call
			// (covers idle-window and first-turn-miss races).
			if sr := r.drainAndEmitSteered(ctx, sess, a, sink); sr.drained {
				ls.RetryOf = ""
				if r.applySteering(ctx, sess, a, ls, sr, sink) {
					return
				}
				ls.compaction.AfterMessages(ctx, a, contextLimit, sr.messageCountBefore)
				// The run has new input: where it stands is no longer what
				// is on record.
				recorded = false
			}

			// Proactive compaction may have exhausted the budget since the first check.
			if r.enforceBudget(ctx, sess, a, sink) == iterationStop {
				streamReason = turnEndReasonBudgetExceeded
				return
			}

			// All that comes before the model is asked is done, and is in
			// the record with the run's state as the turn found it: taken up
			// from here, the turn is prepared again and comes out the same.
			if !recorded {
				if err := rec.commit(ctx, phaseModel, ls, nil); err != nil {
					streamReason = r.stopUnrecorded(ctx, sess, a, err, sink)
					return
				}
			}
			// The turn is counted, and the model its tools asked for is
			// used up, once it is on record.
			ls.Iteration++
			ls.ToolModelOverride = ""
		}
		recorded = false

		// Everything from turn_start onwards is extracted into runTurn so a
		// single deferred turn_end hook fires on every exit path: a normal
		// stop, a follow-up continue, an error, a hook-driven shutdown, the
		// loop-detector tripping, ctx cancellation, even a panic. runTurn
		// returns the loop control directive and records the reason reported
		// via [hooks.Input.Reason] in ls.exitReason; the deferred dispatch
		// runs AFTER both are set, so callers see the same reason the
		// runtime took. ctrl drives the outer for-loop's
		// continue-or-exit decision.
		ctrl := r.runTurn(ctx, &turn{
			sess: sess, a: a, m: m, model: model, modelID: modelID, contextLimit: contextLimit,
			sessionSpan: sessionSpan, agentTools: agentTools, ls: ls, events: sink, rec: rec,
		}, from, answer)
		from, answer = phaseModel, nil
		streamReason = ls.exitReason
		switch ctrl {
		case turnContinue:
			continue
		case turnExit:
			streamFinishReason = ls.finishReason
			return
		}
	}
}

// turnControl is what [LocalRuntime.runTurn] reports back to the outer
// run-stream loop: continue to the next iteration, or exit the loop
// entirely. break and return are equivalent here because the loop is
// the last statement in runStreamLoop, so we collapse them into one.
type turnControl int

const (
	// turnContinue — outer loop should re-iterate (e.g. follow-up,
	// drained steered, retry after stream error, more tool calls).
	turnContinue turnControl = iota
	// turnExit — outer loop should stop and let runStreamLoop’s
	// deferred cleanup run (normal stop, error, hook-blocked,
	// loop-detected, ctx cancelled).
	turnExit
)

// runState is what a run carries from one step to the next: everything the
// loop needs to pick the run up where a step left it. It holds data only, so
// it can be kept as it is. What the loop works with but cannot keep, such as
// the compaction controller, lives on [loopState].
type runState struct {
	Iteration           int    `json:"iteration,omitempty"`
	MaxIterations       int    `json:"max_iterations,omitempty"`
	OverflowCompactions int    `json:"overflow_compactions,omitempty"`
	ToolModelOverride   string `json:"tool_model_override,omitempty"`
	PrevAgentName       string `json:"prev_agent_name,omitempty"`
	// RetryOf survives an overflow compaction before the next model step.
	RetryOf string `json:"retry_of,omitempty"`
	// Context that session_start and user_prompt_submit hooks added to the
	// run. It rides with every model call and never enters the transcript.
	SessionStartMsgs       []chat.Message              `json:"session_start_msgs,omitempty"`
	SessionStartLegacyMsgs []chat.Message              `json:"session_start_legacy_msgs,omitempty"`
	SessionStartSources    []session.InstructionSource `json:"session_start_sources,omitempty"`
	UserPromptMsgs         []chat.Message              `json:"user_prompt_msgs,omitempty"`
	// StructuredOutputReminders counts the transient reminders injected
	// after a tool-mode turn stopped without calling the internal output
	// tool. Bounded by maxStructuredOutputReminders; reset on agent switch
	// so it never carries across agents.
	StructuredOutputReminders int `json:"structured_output_reminders,omitempty"`
	// PrevTurnMadeToolCalls gives empty-reply warnings context from this agent's previous turn.
	PrevTurnMadeToolCalls bool `json:"prev_turn_made_tool_calls,omitempty"`
	// Route is non-nil only for hook-routed conversations.
	Route *routeState `json:"route,omitempty"`
	// Loop is what the loop detector has counted.
	Loop toolexec.LoopState `json:"loop"`
}

// loopState is the per-RunStream state that persists across iterations: the
// run's state, and the working parts of this stream that serve it. Grouping
// them keeps the function signatures small and makes it trivial to add new
// per-stream tracking without touching any signature.
type loopState struct {
	runState

	compaction   *compactionController
	loopDetector *toolexec.LoopDetector
	exitReason   string
	finishReason chat.FinishReason
	// idleRetry is shared by every turn and fallback attempt in this child run.
	idleRetry *idleStreamRetryAllowance
	// Only the first model admission may mark this run's prompt accepted.
	pendingPromptAcceptance *session.Message
}

// recordToolCalls counts a batch of tool calls and reports whether the model
// is repeating itself without making progress.
func (ls *loopState) recordToolCalls(calls []tools.ToolCall, exemptCallIDs ...string) bool {
	looping := ls.loopDetector.Record(calls, exemptCallIDs...)
	ls.Loop = ls.loopDetector.State()
	return looping
}

// resetToolCallCount starts counting repeated tool calls afresh.
func (ls *loopState) resetToolCallCount() {
	ls.loopDetector.Reset()
	ls.Loop = ls.loopDetector.State()
}

// emptyTurnWarning explains a terminal turn without a user-facing reply.
// Tool execution alone does not establish that the user's task is complete.
func emptyTurnWarning(res streamResult, prevTurnMadeToolCalls bool, modelID string, reason chat.FinishReason) string {
	switch {
	case strings.TrimSpace(res.ReasoningContent) != "":
		return fmt.Sprintf(
			"Model %s produced only reasoning and no reply (stop reason: %s). "+
				"Thinking-mode models can emit reasoning tokens without a final answer; "+
				"the reasoning is not used as the response. Send a follow-up to continue if the task is unfinished.",
			modelID, reason,
		)
	case reason == chat.FinishReasonStop && prevTurnMadeToolCalls:
		return fmt.Sprintf(
			"Model %s stopped without a final reply after using tools (stop reason: %s). "+
				"Send a follow-up to continue if the task is unfinished.",
			modelID, reason,
		)
	default:
		return fmt.Sprintf(
			"Model %s returned an empty response (stop reason: %s). "+
				"Send a follow-up to continue if the task is unfinished.",
			modelID, reason,
		)
	}
}

// runPhase names the step a run takes next. A run starts once, then takes
// turns of three steps each: the model is asked, the tool calls it made are
// run, and what follows an answer is done. The run loop enters every turn at
// the first of them, except the turn a run is taken up again in.
type runPhase string

const (
	phaseStarting runPhase = "starting"
	phaseModel    runPhase = "model"
	phaseTools    runPhase = "tools"
	phaseAnswered runPhase = "answered"
)

// turn is what one pass of the loop works with: the agent it runs, what that
// agent runs with, and where its events go.
type turn struct {
	sess         *session.Session
	a            *agent.Agent
	m            *modelsdev.Model
	model        provider.Provider
	modelID      modelsdev.ID
	contextLimit int64
	sessionSpan  trace.Span
	agentTools   []tools.Tool
	ls           *loopState
	events       EventSink
	// rec is the record kept of the run, if one is.
	rec *runRecord
	// takenUp says the turn is entered past its model step, by a run that
	// was cut off in it.
	takenUp bool
}

// modelAnswer is what the model step of a turn leaves for the steps after
// it: the tool calls to run, and the answer the model stopped on, if it did.
type modelAnswer struct {
	// Agent is the agent whose turn it is.
	Agent        string            `json:"agent,omitempty"`
	Calls        []tools.ToolCall  `json:"calls,omitempty"`
	Content      string            `json:"content,omitempty"`
	HasMedia     bool              `json:"has_media,omitempty"`
	FinishReason chat.FinishReason `json:"finish_reason,omitempty"`
	Stopped      bool              `json:"stopped,omitempty"`
	// Model is the model that answered, which a fallback or a routing rule
	// may have chosen over the agent's own.
	Model modelsdev.ID `json:"model"`
	// Validated is set when the answer is a tool-mode structured output
	// that passed validation.
	Validated bool `json:"validated,omitempty"`
	// Messages is how many messages the session held once the answer was
	// in it. What the turn adds to them are its tool results, whose size
	// decides whether the context is compacted before the next model call.
	Messages int `json:"messages,omitempty"`
}

// runTurn performs one iteration of the run-stream loop, from
// turn_start onwards. Wrapping the body in its own function exists for
// one reason: a deferred call can fire turn_end on every exit path — a
// normal stop, an error from handleStreamError, a hook-driven
// shutdown, the loop detector, context cancellation, even a panic —
// without sprinkling explicit dispatch calls at every return / break /
// continue. endReason is captured by reference so each branch can set
// it before falling out; the deferred call reads it AFTER the body has
// assigned the final value.
//
// A turn is three steps: [LocalRuntime.callModel], [LocalRuntime.runTools] and
// [LocalRuntime.afterAnswer]. from names the one it is entered at; a turn
// entered past the first is given the answer the model step had left.
//
// The outer loop owns persistent per-stream state via ls ([loopState]);
// per-turn state that needs to survive into the next iteration
// (overflowCompactions, toolModelOverride) is mutated through the
// shared loopState pointer.
func (r *LocalRuntime) runTurn(ctx context.Context, t *turn, from runPhase, answer *modelAnswer) turnControl {
	sess, a, ls, events := t.sess, t.a, t.ls, t.events
	ls.finishReason = ""
	agentRunFrom(ctx).noteFinish("")
	t.takenUp = from != phaseModel

	// endReason is set by every exit branch below and read by the
	// deferred turn_end dispatch. Default = normal so a clean fall-
	// through (model produced output, more tool calls, no hook
	// blocked) reports "continue" or "normal" depending on which
	// branch ran last. Branches overwrite this before returning.
	endReason := turnEndReasonNormal
	defer func() {
		if ctxErr := ctx.Err(); ctxErr != nil && endReason == turnEndReasonNormal {
			// Context cancellation is detected after the fact: a
			// branch that returned early because of ctx.Err overrides
			// the default, but a panic-recovered branch may not have
			// had the chance, so re-check here.
			endReason = turnEndReasonCanceled
		}
		// Use a non-cancellable context so turn_end runs even when
		// the stream was interrupted (Ctrl+C, parent cancellation),
		// matching the same guarantee session_end has at the
		// finalizeEventChannel level.
		r.executeTurnEndHooks(context.WithoutCancel(ctx), sess, a, endReason, events)
		ls.exitReason = endReason
	}()

	if from == phaseModel {
		var ctrl turnControl
		if answer, ctrl, endReason = r.callModel(ctx, t); answer == nil {
			return ctrl
		}
		answer.Messages = sess.OwnMessageCount()
		agentRunFrom(ctx).noteFinish(answer.FinishReason)
		if err := t.rec.commit(ctx, phaseTools, ls, answer); err != nil {
			endReason = r.stopUnrecorded(ctx, sess, a, err, events)
			return turnExit
		}
	} else {
		// A turn taken up past its model step starts again as far as its
		// hooks can tell: the turn_end that fires however it ends has a
		// turn_start of this stream's before it. What turn_start has to
		// say is for a model call, and this turn makes none.
		r.executeTurnStartHooks(ctx, sess, a, events)
	}

	// The message count before tool calls measures how much content was
	// added by tool results.
	messageCountBeforeTools := answer.Messages

	if from != phaseAnswered {
		if ctrl, reason, done := r.runTools(ctx, t, answer, messageCountBeforeTools); done {
			endReason = reason
			return ctrl
		}
	}

	if answer.Stopped {
		if from != phaseAnswered {
			if err := t.rec.commit(ctx, phaseAnswered, ls, answer); err != nil {
				endReason = r.stopUnrecorded(ctx, sess, a, err, events)
				return turnExit
			}
		}
		ctrl, reason := r.afterAnswer(ctx, t, answer, messageCountBeforeTools)
		endReason = reason
		return ctrl
	}

	ls.compaction.AfterMessages(ctx, a, t.contextLimit, messageCountBeforeTools)
	endReason = turnEndReasonContinue
	return turnContinue
}

// callModel is the first step of a turn: it asks the model and records its
// answer. It returns nil when the turn ends there, along with what the loop
// does next and the reason the turn ended with.
func (r *LocalRuntime) callModel(ctx context.Context, t *turn) (*modelAnswer, turnControl, string) {
	sess, a, ls, events := t.sess, t.a, t.ls, t.events
	m, model, modelID, contextLimit, agentTools := t.m, t.model, t.modelID, t.contextLimit, t.agentTools

	// turnStart bounds this turn's active time, attributed to the agent
	// below so the run budget can show how long each agent spent working.
	turnStart := r.now()
	streamAttrs := []attribute.KeyValue{
		attribute.String(genai.AttrConversationID, sess.ID),
		attribute.String(genai.AttrAgentNameRuntime, a.Name()),
	}
	if genai.EmitLegacyAttributes() {
		streamAttrs = append(streamAttrs,
			attribute.String("agent", a.Name()),
			attribute.String("session.id", sess.ID),
		)
	}
	streamCtx, streamSpan := r.startSpan(ctx, "runtime.stream", trace.WithAttributes(streamAttrs...))
	// streamSpan ends inline at the natural points (success path before
	// recordAssistantMessage, error path after handleStreamError) so its
	// duration tracks the model call only, not the whole iteration. The
	// boolean prevents a double-End on paths that already closed it.
	spanEnded := false
	endStreamSpan := func() {
		if !spanEnded {
			streamSpan.End()
			spanEnded = true
		}
	}
	defer endStreamSpan()

	// Run turn_start hooks before assembly so dynamic context can be diffed
	// against what the model already knows. Changes extend the conversation;
	// they never rewrite the frozen instruction prefix.
	turnStartMsgs := r.executeTurnStartHooks(ctx, sess, a, events)
	// Pending tool-mode structured-output reminder rides with the transient
	// system extras: threaded per call, never persisted as a user message.
	reminderMsgs := ls.structuredOutputReminderMessages()
	legacyExtras := slices.Concat(ls.SessionStartLegacyMsgs, ls.UserPromptMsgs, turnStartMsgs.legacyMessages(), reminderMsgs)
	sources := instructionSources(ls.SessionStartMsgs, ls.UserPromptMsgs, turnStartMsgs, ls.SessionStartSources...)
	sources = append(sources, instructionSource("runtime/structured-output", "structured-output reminder", reminderMsgs))
	messages, err := r.messagesWithDynamicContext(ctx, sess, a, sources, legacyExtras)
	if err != nil {
		if ctx.Err() != nil {
			return nil, turnExit, turnEndReasonCanceled
		}
		r.emitHookDrivenShutdown(ctx, a, sess, err.Error(), events)
		return nil, turnExit, turnEndReasonHookBlocked
	}
	slog.DebugContext(ctx, "Retrieved messages for processing", "agent", a.Name(), "message_count", len(messages))

	// before_llm_call hooks fire just before the model is invoked.
	// A terminating verdict (e.g. from the max_iterations builtin)
	// stops the run loop here, before any tokens are spent. Hooks
	// may also rewrite the outgoing messages by returning
	// HookSpecificOutput.UpdatedMessages — the redact_secrets
	// builtin uses this to scrub secrets from chat content before
	// the LLM ever sees it. The rewrite happens BEFORE the
	// runtime's Go-only message transforms so a hook that drops a
	// message (e.g. a custom "strip system reminders") doesn't get
	// silently overridden by a transform later in the chain.
	stop, msg, rewritten := r.executeBeforeLLMCallHooks(ctx, sess, a, modelID.String(), ls.Iteration, messages)
	if stop {
		slog.WarnContext(ctx, "before_llm_call hook signalled run termination",
			"agent", a.Name(), "session_id", sess.ID, "reason", msg)
		r.emitHookDrivenShutdown(ctx, a, sess, msg, events)
		endStreamSpan()
		return nil, turnExit, turnEndReasonHookBlocked
	}
	if rewritten != nil {
		messages = rewritten
	}

	// Runtime message transforms run inside fallback.execute so each attempt
	// uses the capabilities of the provider that will receive it.

	// Try primary model with fallback chain if configured. The attempt budget
	// belongs to this loop invocation so a denial can stop this exact session
	// before generic model-error handling runs.
	agentTools = r.toolDeferrals.MarkAt(sess.ID, lastSuccessfulToolCallID(messages), agentTools)
	charged := turnStart
	sinceCharged := func() time.Duration {
		last := charged
		charged = r.now()
		return charged.Sub(last)
	}
	budget := &attemptBudget{
		charge: func(ctx context.Context, failed streamResult, model provider.Provider) {
			cost := r.failedAttemptCost(ctx, failed, model)
			r.recordBudget(sess, a, budgetUsage(failed.Usage, failed.UsageAttempts), cost, sinceCharged(), events)
		},
		admit: func() error {
			// Failed connections and retry waits are working time too.
			r.recordBudget(sess, a, nil, nil, sinceCharged(), events)
			if r.enforceBudget(ctx, sess, a, events) == iterationStop {
				return budgetAdmissionError{}
			}
			return nil
		},
	}
	draft := r.newAnswerDraft(sess, a.Name())
	// A prompt may pass submission hooks but be denied before the model call.
	// Record acceptance here so a provider failure still preserves its history.
	if pending := ls.pendingPromptAcceptance; pending != nil && ctx.Err() == nil {
		ls.pendingPromptAcceptance = nil
		r.recordPromptAcceptance(ctx, sess, pending)
	}
	res, usedModel, err := r.fallback.execute(streamCtx, a, model, messages, agentTools, sess, events, draft, ls.RetryOf, ls.idleRetry, budget)
	ls.RetryOf = ""
	if _, ok := errors.AsType[budgetAdmissionError](err); ok {
		endStreamSpan()
		return nil, turnExit, turnEndReasonBudgetExceeded
	}
	if err != nil {
		// A stopped stream ends the turn as an error; the run did not fail.
		if errors.Is(err, context.Canceled) {
			agentRunFrom(ctx).noteCanceled()
		}
		r.recordBudget(sess, a, nil, nil, sinceCharged(), events)
		outcome := r.handleStreamError(ctx, sess, a, err, contextLimit, &ls.OverflowCompactions, streamSpan, events)
		endStreamSpan()
		if outcome == streamErrorRetry {
			ls.RetryOf = res.RetryOf
			return nil, turnContinue, turnEndReasonError
		}
		return nil, turnExit, turnEndReasonError
	}

	if usedModel != nil {
		agentTools = toolsForProvider(ctx, usedModel, agentTools)
		servingID, servingConfig := usedModel.ID(), usedModel.BaseConfig()
		if res.Serving != nil {
			servingID, servingConfig = res.Serving.ID, res.Serving.Config
		}
		if servingID != modelID {
			if servingID == usedModel.ID() {
				slog.InfoContext(ctx, "Used fallback model", "agent", a.Name(), "primary", modelID.String(), "used", servingID.String())
			}
			modelID = servingID
			m, err = r.modelsStore.GetModel(ctx, modelID)
			if err != nil {
				slog.DebugContext(ctx, "Failed to get fallback model definition", "model_id", modelID.String(), "error", err)
				m = nil
			}
		}
		// Serving endpoints may share an ID but have different rates or cost overrides.
		m = pricing.ApplyModelCost(m, modelID, res.Usage, servingConfig)
	}

	// A successful model call resets the overflow compaction counter.
	ls.OverflowCompactions = 0

	// Compute the per-turn cost once, here, so the exact same value
	// reaches telemetry, the after_llm_call hook payload and the recorded
	// assistant message — the hook's cost is therefore guaranteed to
	// equal the cost the session bills for this turn. It is nil when
	// the turn cannot be priced (no usage, or a model with no pricing
	// table); see pricing.ComputeMessageCost.
	msgCost := pricing.ComputeMessageCost(res.Usage, m)
	if len(res.UsageAttempts) > 0 && usedModel != nil {
		msgCost = attemptsCost(ctx, res.UsageAttempts, dispatchedConfig(res, usedModel.BaseConfig()), r.modelsStore)
	}
	if res.Usage != nil {
		modelName := "unknown"
		if m != nil {
			modelName = m.Name
		}
		var cost float64
		if msgCost != nil {
			cost = *msgCost
		}
		r.telemetry.RecordTokenUsage(ctx, modelName, res.Usage.PromptTokens(), res.Usage.OutputTokens, cost)
		agentRunFrom(ctx).addUsage(res.Usage.PromptTokens(), res.Usage.OutputTokens)
	}

	// Fold this turn into the run budget from the same computed value, so
	// what the ceiling counts can never disagree with what the session
	// bills or what after_llm_call reports. Sub-sessions reach the root
	// run's tracker here, which is how delegated spend lands on the
	// parent's budget. The turn's duration is attributed to this agent.
	r.recordBudget(sess, a, budgetUsage(res.Usage, res.UsageAttempts), msgCost, sinceCharged(), events)

	// after_llm_call hooks fire on success only; failed calls
	// fire on_error above. The assistant text content is passed
	// via stop_response, matching the stop event's payload, so
	// handlers can reuse the same parsing. Usage and Cost carry the
	// per-turn billing data for sidecar cost ledgers.
	r.executeAfterLLMCallHooks(ctx, sess, a, modelID.String(), res.Content, res.Usage, msgCost)

	streamSpan.SetAttributes(
		attribute.Int("tool.calls", len(res.Calls)),
		attribute.Int("content.length", len(res.Content)),
		attribute.Bool("stopped", res.Stopped),
	)
	endStreamSpan()
	slog.DebugContext(ctx, "Stream processed", "agent", a.Name(), "tool_calls", len(res.Calls), "content_length", len(res.Content), "stopped", res.Stopped)

	// Surface refusals (e.g. Anthropic safety classifiers): the API returns a
	// successful, often empty response that would otherwise look like the model
	// silently said nothing.
	emptyTurn := strings.TrimSpace(res.Content) == "" && len(res.Calls) == 0
	switch {
	case res.FinishReason == chat.FinishReasonRefusal:
		slog.WarnContext(ctx, "Model refused to respond", "agent", a.Name(), "model", modelID.String(), "session_id", sess.ID)
		events.Emit(Warning(fmt.Sprintf("Model %s refused to respond (stop reason: refusal).", modelID.String()), a.Name()))
	case emptyTurn && len(res.Media) > 0:
		slog.DebugContext(ctx, "Media-only assistant turn", "agent", a.Name(), "model", modelID.String(), "media_items", len(res.Media), "session_id", sess.ID)
	case emptyTurn:
		// Retained usage records carry no visible reply; explain the empty turn.
		reason := res.FinishReason
		if reason == "" {
			reason = chat.FinishReasonNull
		}
		warning := emptyTurnWarning(res, ls.PrevTurnMadeToolCalls, modelID.String(), reason)
		slog.WarnContext(ctx, "Empty assistant turn",
			"agent", a.Name(), "model", modelID.String(),
			"finish_reason", string(reason), "reasoning_length", len(res.ReasoningContent), "session_id", sess.ID)
		events.Emit(Warning(warning, a.Name()))
	}

	msgUsage := r.recordAssistantMessage(ctx, sess, a, draft, res, agentTools, modelID.String(), msgCost, events)
	if msgUsage != nil && usedModel != nil {
		msgUsage.Attempts = reportedAttempts(res.UsageAttempts, dispatchedConfig(res, usedModel.BaseConfig()))
	}

	usage := SessionUsage(sess, contextLimit, a.CompactionTrigger().EffectiveFraction(contextLimit))
	usage.LastMessage = msgUsage
	usageEvent := NewTokenUsageEvent(sess.ID, a.Name(), usage).(*TokenUsageEvent)
	usageEvent.AssistantMessageEmpty = strings.TrimSpace(res.Content) == "" && len(res.Calls) == 0
	r.storeUsage(ctx, sess)
	events.Emit(usageEvent)
	if res.ProviderState != nil && res.ProviderState.CacheDiagnostics != nil {
		d := res.ProviderState.CacheDiagnostics
		if d.MissedInputTokens > 0 {
			events.Emit(Warning(fmt.Sprintf("Prompt cache miss: %s (%d input tokens).", d.Reason, d.MissedInputTokens), a.Name()))
		}
	}
	if shouldWarnOnCacheMiss(sess, msgUsage) {
		events.Emit(Warning("This agent turn did not use the prompt cache.", a.Name()))
	}

	// The steps after this one work with the tools the answering model was
	// offered.
	t.agentTools = agentTools
	return &modelAnswer{
		Agent:        a.Name(),
		Calls:        res.Calls,
		Content:      res.Content,
		HasMedia:     len(res.Media) > 0,
		FinishReason: res.FinishReason,
		Stopped:      res.Stopped,
		Model:        modelID,
	}, turnContinue, turnEndReasonNormal
}

// runTools is the second step of a turn: it runs the tool calls the model
// made. done reports that the turn ends there, with what the loop does next
// and the reason the turn ended with.
func (r *LocalRuntime) runTools(ctx context.Context, t *turn, answer *modelAnswer, messageCountBeforeTools int) (ctrl turnControl, reason string, done bool) {
	sess, a, ls, events := t.sess, t.a, t.ls, t.events
	contextLimit, sessionSpan, agentTools := t.contextLimit, t.sessionSpan, t.agentTools

	// Intercept internal structured-output calls before dispatch: they bypass
	// approval and the user's tool hooks, and an exclusive valid call
	// finalizes the turn (the answer is rewritten so the stop path runs on
	// the validated JSON).
	dispatchCalls, finalized := r.handleStructuredOutputCalls(ctx, sess, a, answer, agentTools, answer.Model.String(), t.rec, events)
	answer.Validated = finalized

	loopSink := &toolCallLoopSink{EventSink: events}
	if t.takenUp {
		own := sess.OwnMessages()
		loopSink.recall(own[min(messageCountBeforeTools, len(own)):], answer.Calls, agentTools)
	}
	stopRun, stopMsg := r.processToolCalls(ctx, sess, a, dispatchCalls, agentTools, loopSink, t.rec.journal())
	if len(answer.Calls) > 0 {
		r.saveAgentToolsetState(ctx, sess, a, r.runs == nil)
	}
	if err := t.rec.failure(); err != nil {
		return turnExit, r.stopUnrecorded(ctx, sess, a, err, events), true
	}
	if stopRun && r.enforceBudget(ctx, sess, a, events) == iterationStop {
		return turnExit, turnEndReasonBudgetExceeded, true
	}

	// Re-probe toolsets after tool calls: an install/setup tool call may
	// have made a previously-unavailable LSP or MCP connectable. reprobe()
	// calls ensureToolSetsAreStarted, emits pending failure warnings, and
	// updates the TUI tool-count immediately.
	//
	// The new tools are picked up by the next iteration's getTools() call
	// at the top of this loop, so the model sees them on its very next
	// response — within the same user turn, without requiring a new user
	// message. reprobe deliberately returns nothing; the top-of-loop
	// getTools() is the authoritative source.
	if len(answer.Calls) > 0 {
		r.reprobe(ctx, sess, a, agentTools, sessionSpan, events)
	}

	// Check for degenerate tool call loops
	if ls.recordToolCalls(answer.Calls, loopSink.exemptCalls(answer.Calls)...) {
		toolName := "unknown"
		if len(answer.Calls) > 0 {
			toolName = answer.Calls[0].Function.Name
		}
		consecutive := ls.loopDetector.Consecutive()
		slog.WarnContext(ctx, "Repetitive tool call loop detected",
			"agent", a.Name(), "tool", toolName,
			"consecutive", consecutive, "session_id", sess.ID)
		errMsg := fmt.Sprintf(
			"Agent terminated: detected %d consecutive identical calls to %s. "+
				"This indicates a degenerate loop where the model is not making progress.",
			consecutive, toolName,
		)
		// Mark the session span as Error so loop-termination shows up
		// in trace status / error-rate dashboards instead of blending
		// in with normal completions.
		sessionSpan.SetAttributes(
			attribute.String("error.type", "loop_detected"),
			attribute.String("cagent.session.terminated_by", "loop_detector"),
			attribute.Int("cagent.loop.consecutive_calls", consecutive),
		)
		sessionSpan.SetStatus(codes.Error, errMsg)
		r.emitError(ctx, sess, ErrorCodeLoopDetected, errMsg, events)
		r.notifyError(ctx, a, sess.ID, errMsg)
		ls.resetToolCallCount()
		return turnExit, turnEndReasonLoopDetected, true
	}

	// post_tool_use hook signalled run termination via a deny
	// verdict (decision="block" / continue=false / exit 2).
	// User-authored hooks can use this to stop the run; the
	// runtime fans out the standard Error / notification /
	// on_error stanzas before exiting.
	if stopRun {
		slog.WarnContext(ctx, "post_tool_use hook signalled run termination",
			"agent", a.Name(), "session_id", sess.ID, "reason", stopMsg)
		r.emitHookDrivenShutdown(ctx, a, sess, stopMsg, events)
		return turnExit, turnEndReasonHookBlocked, true
	}

	// Before the steered messages: the client answers its calls first.
	if awaitsClient(sess, dispatchCalls, agentTools, messageCountBeforeTools) {
		return turnExit, TurnEndReasonClientToolCalls, true
	}

	// Record completed tool work for the next turn's empty-reply warning.
	ls.PrevTurnMadeToolCalls = len(answer.Calls) > 0

	// Record per-toolset model override for the next LLM turn.
	ls.ToolModelOverride = toolexec.ResolveModelOverride(answer.Calls, agentTools)

	// Drain steer messages that arrived during tool calls.
	if sr := r.drainAndEmitSteered(ctx, sess, a, events); sr.drained {
		if r.applySteering(ctx, sess, a, ls, sr, events) {
			return turnExit, turnEndReasonHookBlocked, true
		}
		ls.compaction.AfterMessages(ctx, a, contextLimit, messageCountBeforeTools)
		return turnContinue, turnEndReasonSteered, true
	}

	return turnContinue, "", false
}

// awaitsClient reports whether a call of the batch to a client-executed tool
// has no result yet: the client application answers it in a later run. The
// result may also come while the batch runs, e.g. with a tool approval.
func awaitsClient(sess *session.Session, calls []tools.ToolCall, agentTools []tools.Tool, since int) bool {
	client := make(map[string]bool)
	for _, t := range agentTools {
		if t.ClientExecuted {
			client[t.Name] = true
		}
	}
	if len(client) == 0 {
		return false
	}
	answered := make(map[string]bool)
	own := sess.OwnMessages()
	for _, m := range own[min(since, len(own)):] {
		if m.Message.Role == chat.MessageRoleTool {
			answered[m.Message.ToolCallID] = true
		}
	}
	for _, tc := range calls {
		if client[tc.Function.Name] && !answered[tc.ID] {
			return true
		}
	}
	return false
}

// afterAnswer runs what follows an answer the model stopped on: structured
// output enforcement, stop hooks, a completion route or forced handoff, then
// input queued meanwhile. It returns whether the loop goes on and the reason
// the turn ended with.
func (r *LocalRuntime) afterAnswer(ctx context.Context, t *turn, answer *modelAnswer, messageCountBefore int) (turnControl, string) {
	sess, a, ls, events, contextLimit := t.sess, t.a, t.ls, t.events, t.contextLimit

	// Tool-mode structured output never accepts a plain-text stop as the
	// final answer: remind the model (bounded) or fail with a coded error.
	if structuredOutputEnabled(sess, a) {
		if !answer.Validated {
			return r.structuredOutputStop(ctx, sess, a, answer.Model.Model, ls, events)
		}
		// Accepted result: give a potential next turn (follow-up,
		// steered continuation) a fresh reminder budget.
		ls.StructuredOutputReminders = 0
	}

	if a.StructuredOutput() == nil && answer.Content != "" && !answer.HasMedia && hasExplicitImageGenerationIntent(sess.GetLastUserMessageContent()) {
		events.Emit(Warning(missingGeneratedImageWarning, a.Name()))
	}

	finishReason := answer.FinishReason
	if answer.Validated {
		finishReason = chat.FinishReasonStop
	}
	agentRunFrom(ctx).noteFinish(finishReason)

	slog.DebugContext(ctx, "Conversation stopped", "agent", a.Name())
	r.executeStopHooks(ctx, sess, a, answer.Content, events)

	// --- ROUTED COMPLETION: after_agent_complete or forced handoff ---
	// Routed conversations decide continuation here, for every
	// successful completion, with session-local agent switching.
	if ls.Route != nil {
		outcome, stop := r.routeCompletion(ctx, sess, a, answer.Content, ls, events)
		switch outcome {
		case routeStopped:
			return turnExit, r.stopRouting(ctx, sess, a, stop, events)
		case routeContinued:
			return turnContinue, turnEndReasonContinue
		case routeFinished:
		}
	} else if next := a.ForceHandoff(); next != nil && (sess.AgentName == "" || sess.AllowsAgentHandoffs()) {
		// --- FORCED HANDOFF: deterministic routing on natural stop ---
		// When the agent's config names a force_handoff target, the
		// runtime intercepts the finish state and routes the conversation
		// to that agent without involving the LLM. Hard-pinned background
		// tasks stay put; skill forks route handoffs within their own session.
		r.applyRoute(ctx, sess, a, next, nil, agentSwitchKindForceHandoff, nil, events)
		return turnContinue, turnEndReasonForceHandoff
	}

	// Re-check steer queue: closes the race between the mid-loop drain and this stop.
	// Routed conversations defer it to this boundary and start a new invocation.
	if sr := r.drainSteeredQueueAtBoundary(ctx, sess, a, ls, events); sr.drained {
		return r.continueSteered(ctx, t, sr, messageCountBefore)
	}

	// --- FOLLOW-UP: end-of-turn injection ---
	// Pop exactly one follow-up message. Unlike steered
	// messages, follow-ups are plain user messages that start
	// a new turn — the model sees them as fresh input, not a
	// mid-stream interruption. Each follow-up gets a full
	// undivided agent turn.
	if followUp, ok := r.followUpQueue.Dequeue(ctx); ok {
		r.addUserMessage(ctx, sess, followUp, events)
		text, attached := promptText(followUp.Content, followUp.MultiContent)
		stop, msg, ctxMsgs := r.executeUserFollowupSubmitHooks(promptHookContext(ctx, attached), sess, a, text, events)
		if stop {
			slog.WarnContext(ctx, "user_followup_submit hook signalled run termination",
				"agent", a.Name(), "session_id", sess.ID, "reason", msg)
			r.emitHookDrivenShutdown(ctx, a, sess, msg, events)
			return turnExit, turnEndReasonHookBlocked
		}
		ls.UserPromptMsgs = ctxMsgs
		r.restartRouting(sess, ls)
		ls.compaction.AfterMessages(ctx, a, contextLimit, messageCountBefore)
		return turnContinue, turnEndReasonContinue // re-enter the loop for a new turn
	}

	// Last read before stopping: covers steers sent during the follow-up check.
	if sr := r.drainSteeredQueueAtBoundary(ctx, sess, a, ls, events); sr.drained {
		return r.continueSteered(ctx, t, sr, messageCountBefore)
	}

	ls.finishReason = finishReason
	return turnExit, turnEndReasonNormal
}

// continueSteered runs the turn on with steers drained where it would stop.
func (r *LocalRuntime) continueSteered(ctx context.Context, t *turn, sr steerResult, messageCountBefore int) (turnControl, string) {
	if r.applySteering(ctx, t.sess, t.a, t.ls, sr, t.events) {
		return turnExit, turnEndReasonHookBlocked
	}
	r.restartRouting(t.sess, t.ls)
	t.ls.compaction.AfterMessages(ctx, t.a, t.contextLimit, messageCountBefore)
	return turnContinue, turnEndReasonSteered
}

// Run executes the agent loop synchronously and returns the final session
// messages. This is a convenience wrapper around RunStream for non-streaming
// callers.
func (r *LocalRuntime) Run(ctx context.Context, sess *session.Session) ([]session.Message, error) {
	ctx, cancel := context.WithCancel(ctx)
	events := r.RunStream(ctx, sess)
	// Cancel before draining so error returns cannot strand the producer.
	defer func() {
		cancel()
		for range events {
		}
	}()
	for event := range events {
		if errEvent, ok := event.(*ErrorEvent); ok {
			return nil, fmt.Errorf("%s", errEvent.Error)
		}
	}
	return sess.GetAllMessages(), nil
}

func shouldWarnOnCacheMiss(sess *session.Session, usage *MessageUsage) bool {
	if !userconfig.Get().CacheMissWarningsEnabled() || usage == nil || usage.CachedInputTokens > 0 {
		return false
	}
	if usage.InputTokens == 0 && usage.CacheWriteTokens == 0 {
		return false
	}

	assistantMessages := 0
	for _, message := range sess.OwnMessages() {
		if message.Message.Role != chat.MessageRoleAssistant {
			continue
		}
		assistantMessages++
		if assistantMessages > 1 {
			return true
		}
	}
	return false
}

// recordAssistantMessage adds the model's response to the session, storing it
// in place of its streamed draft, and returns
// per-message usage information for the token-usage event. Empty responses with
// usage or retry lineage are kept without adding an empty message to the prompt.
// cost is the precomputed per-turn cost (see pricing.ComputeMessageCost); nil records
// as 0, matching the previous "no pricing data" behaviour.
func (r *LocalRuntime) recordAssistantMessage(
	ctx context.Context,
	sess *session.Session,
	a *agent.Agent,
	draft *answerDraft,
	res streamResult,
	agentTools []tools.Tool,
	modelID string,
	cost *float64,
	events EventSink,
) *MessageUsage {
	if strings.TrimSpace(res.Content) == "" && len(res.Calls) == 0 && len(res.Media) == 0 {
		if res.Usage == nil && res.RetryOf == "" {
			slog.DebugContext(ctx, "Skipping empty assistant message without usage", "agent", a.Name())
			return nil
		}
		res.Content = ""
	}

	// Sanitize tool call names before persisting. A model may hallucinate
	// attribute-style syntax into the name field (e.g. `view_file" path="..."`);
	// strict providers like AWS Bedrock reject names outside [a-zA-Z0-9_-]{1,64}
	// with a non-retriable ValidationException when the poisoned name is replayed
	// in conversation history.
	calls := res.Calls
	for i, tc := range calls {
		if safe := canonicalToolName(tc.Function.Name); safe != tc.Function.Name {
			slog.WarnContext(ctx, "Sanitizing malformed tool call name",
				"agent", a.Name(),
				"original", tc.Function.Name,
				"sanitized", safe,
			)
			calls[i].Function.Name = safe
		}
	}

	// Resolve tool definitions for the tool calls.
	var toolDefs []tools.Tool
	if len(calls) > 0 {
		toolMap := make(map[string]tools.Tool, len(agentTools))
		for _, t := range agentTools {
			toolMap[t.Name] = t
		}
		for _, call := range calls {
			if def, ok := toolMap[call.Function.Name]; ok {
				toolDefs = append(toolDefs, def)
			}
		}
	}

	// The per-turn cost was computed once in runTurn and threaded in;
	// nil means the response could not be priced and records as 0,
	// preserving the previous "no pricing data" behaviour. When the model
	// is absent from the catalogue (or carries no price table) the cost is
	// silently 0 even though tokens were spent; warn so the otherwise-
	// invisible "uncatalogued model bills $0" leak is at least observable
	// in logs and any spend guardrail built on top of it.
	unpriced := cost == nil && (res.Usage != nil || len(res.UsageAttempts) > 0)
	var messageCost float64
	if cost != nil {
		messageCost = *cost
	} else if usageHasTokens(res.Usage) {
		slog.WarnContext(ctx, "Model is missing from the pricing catalogue; recording $0 cost despite token usage",
			"agent", a.Name(),
			"model", modelID,
			"input_tokens", res.Usage.InputTokens,
			"output_tokens", res.Usage.OutputTokens,
			"cached_input_tokens", res.Usage.CachedInputTokens,
			"cache_write_tokens", res.Usage.CacheWriteTokens)
	}

	messageModel := modelID

	assistantMessage := chat.Message{
		MessageID:         res.MessageID,
		RetryOf:           res.RetryOf,
		Role:              chat.MessageRoleAssistant,
		Content:           res.Content,
		ReasoningContent:  res.ReasoningContent,
		ThinkingSignature: res.ThinkingSignature,
		ThoughtSignature:  res.ThoughtSignature,
		OpenAIResponse:    res.OpenAIResponse,
		ToolCalls:         calls,
		ToolDefinitions:   toolDefs,
		CreatedAt:         r.now().Format(time.RFC3339),
		Usage:             res.Usage,
		Model:             messageModel,
		Cost:              messageCost,
		Unpriced:          unpriced,
		FinishReason:      res.FinishReason,
	}
	if len(res.Media) > 0 {
		mediaParts := r.materializeGeneratedMedia(ctx, sess, res.Media, a.Name(), events)
		if len(mediaParts) > 0 && strings.TrimSpace(res.Content) != "" {
			// Providers that treat MultiContent as authoritative once it is
			// non-empty (e.g. pkg/model/provider/oaistream, which reads ONLY
			// MultiContent's text-type parts and ignores .Content entirely
			// in that case) would otherwise silently drop the assistant's
			// text the moment a document part is present alongside it.
			assistantMessage.MultiContent = append(assistantMessage.MultiContent, chat.MessagePart{
				Type: chat.MessagePartTypeText,
				Text: res.Content,
			})
		}
		assistantMessage.MultiContent = append(assistantMessage.MultiContent, mediaParts...)
	}
	// Sealed after name sanitization and media so the hash reflects what is persisted.
	assistantMessage.AttachProviderState(res.ProviderState)

	r.addAgentMessage(ctx, sess, a, draft, &assistantMessage, events)
	slog.DebugContext(ctx, "Added assistant message to session", "agent", a.Name(), "total_messages", sess.AllMessageCount())

	// Build per-message usage for the event.
	if res.Usage == nil {
		return nil
	}
	msgUsage := &MessageUsage{
		Usage:        *res.Usage,
		Cost:         messageCost,
		Model:        messageModel,
		FinishReason: res.FinishReason,
	}
	return msgUsage
}

// validToolNameRe matches the subset of tool names providers like AWS Bedrock
// accept (pattern [a-zA-Z0-9_-]+, 1–64 chars). Names that fall outside this
// set are sanitized by sanitizeToolCallName before being persisted.
var validToolNameRe = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)

// sanitizeToolCallName returns a provider-safe version of a model-emitted tool
// call name by keeping only the leading [a-zA-Z0-9_-]+ run and capping at 64
// chars. A model may hallucinate attribute-style syntax into the name field
// (e.g. `view_file" path="foo.php" ...`); truncating at the first illegal
// character recovers the intended name and prevents the poisoned string from
// being replayed to strict providers. Falls back to "unknown_tool" when the
// entire name is invalid.
func sanitizeToolCallName(name string) string {
	end := strings.IndexFunc(name, func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '_' && r != '-'
	})
	if end >= 0 {
		name = name[:end]
	}
	if len(name) > 64 {
		name = name[:64]
	}
	if name == "" {
		return "unknown_tool"
	}
	return name
}

// canonicalToolName is the name a call is recorded and dispatched under.
func canonicalToolName(name string) string {
	if validToolNameRe.MatchString(name) {
		return name
	}
	return sanitizeToolCallName(name)
}

// usageHasTokens reports whether any billable tokens were recorded for a turn.
// Used to suppress the missing-price warning for empty/no-op turns.
func usageHasTokens(usage *chat.Usage) bool {
	if usage == nil {
		return false
	}
	return usage.InputTokens > 0 ||
		usage.OutputTokens > 0 ||
		usage.CachedInputTokens > 0 ||
		usage.CacheWriteTokens > 0
}

// getTools executes tool retrieval with automatic OAuth handling and applies
// the session's tool-visibility rules: exclusion filters, the skill
// sub-session allow-list and extra toolsets, then the internal tool-mode
// structured-output tool. The internal tool is appended after every session
// filter so a skill allow-list can never strip active enforcement, and it is
// omitted entirely for sessions that disable structured output (fork-mode
// skill children).
// emitLifecycleEvents controls whether MCPInitStarted/Finished are emitted;
// pass false when calling from reprobe to avoid spurious TUI spinner flicker.
func (r *LocalRuntime) getTools(ctx context.Context, sess *session.Session, a *agent.Agent, sessionSpan trace.Span, events EventSink, emitLifecycleEvents bool) ([]tools.Tool, error) {
	if emitLifecycleEvents && len(a.ToolSets()) > 0 {
		events.Emit(MCPInitStarted(a.Name()))
		defer func() { events.Emit(MCPInitFinished(a.Name())) }()
	}

	// Catalog tools ride through the same session filters below.
	listCtx := tools.WithDiscoveryTimeout(ctx, r.toolListTimeout)
	agentTools, err := listAgentTools(listCtx, a)
	if err == nil {
		agentTools = filterExcludedTools(agentTools, sess.ExcludedTools)
		agentTools = r.skillSubSessionTools(ctx, sess, a, agentTools)
		// Tool-mode structured output rides on the same error path: a name
		// collision with the reserved internal tool or an uncompilable schema
		// must fail the turn loudly, not mask one of the two tools.
		agentTools, err = appendStructuredOutputTool(agentTools, sess, a)
		agentTools = appendClientTools(agentTools, sess.ClientTools)
	}
	if err != nil {
		slog.ErrorContext(ctx, "Failed to get agent tools", "agent", a.Name(), "error", err)
		sessionSpan.RecordError(err)
		sessionSpan.SetStatus(codes.Error, "failed to get tools")
		r.telemetry.RecordError(ctx, err.Error())
		return nil, err
	}

	slog.DebugContext(ctx, "Retrieved agent tools", "agent", a.Name(), "tool_count", len(agentTools))
	return agentTools, nil
}

// appendClientTools offers the session's client-executed tools. A tool of
// the agent keeps its name: a client tool never shadows it.
func appendClientTools(agentTools, client []tools.Tool) []tools.Tool {
	if len(client) == 0 {
		return agentTools
	}
	taken := make(map[string]bool, len(agentTools))
	for _, t := range agentTools {
		taken[t.Name] = true
	}
	for _, t := range client {
		if taken[t.Name] {
			continue
		}
		t.ClientExecuted = true
		if t.Parameters == nil {
			t.Parameters = map[string]any{"type": "object", "properties": map[string]any{}}
		}
		agentTools = append(agentTools, t)
	}
	return agentTools
}

// configureToolsetHandlers installs stable request-scoped dispatchers.
func (r *LocalRuntime) configureToolsetHandlers(a *agent.Agent) {
	for _, toolset := range a.ToolSets() {
		tools.ConfigureHandlers(toolset,
			tools.ScopedElicitationHandler,
			nil,
			r.managedOAuth,
			r.unmanagedOAuthRedirectURI,
		)
	}
}

// subscribePlanChanges subscribes this stream's event sink to every plan
// ChangeNotifier reachable from the team's toolsets (plus the session's
// skill-provided extra toolsets) so an open /plans browser refreshes live,
// and returns a release function that unsubscribes them all. Called once per
// stream from runStreamLoop — not per iteration — and released before the
// events channel closes, so subscriptions never leak past the stream.
// Notifier instances are deduplicated: the registry-created plan toolset is
// a process-wide singleton shared by all agents, and one mutation must emit
// one event per stream, not one per agent.
//
// The emitted event carries no agent attribution: the shared toolset
// executes mutations for whichever session's agent is calling, so this
// subscriber cannot know the mutator (see plan.Change). An empty agent name
// follows the AgentContext convention for events without a meaningful agent;
// consumers read the plan's Author field for collaborative attribution.
//
// The fan-out is deliberately process-global: the registry plan toolset is
// one process-wide notifier, so every active local runtime stream subscribed
// to it — API/SSE streams of other sessions included — receives a
// PlanChangedEvent for any session's mutation. The payload identifies the
// plan by name (plus scope, action, and version), never the mutating
// session; inventing a session attribution here would be false, and the
// global reach is what keeps every open /plans view live.
//
// Non-blocking sink like the RAG forwarder: the callback fires from
// another session's tool call, and a blocking send into this stream's
// events channel could hang that session's tool call.
func (r *LocalRuntime) subscribePlanChanges(sess *session.Session, events EventSink) (release func()) {
	sink := nonBlocking(events)
	forward := func(c plan.Change) {
		sink.Emit(PlanChanged("shared", c.Name, c.Action, c.Revision, ""))
	}

	toolsets := slices.Clone(sess.ExtraToolSets)
	for _, name := range r.team.AgentNames() {
		if a, err := r.team.Agent(name); err == nil {
			toolsets = append(toolsets, a.ToolSets()...)
		}
	}

	seen := make(map[notifierIdentity]struct{})
	var unsubs []func()
	for _, ts := range toolsets {
		for _, notifier := range tools.FindAll[plan.ChangeNotifier](ts) {
			if key, identifiable := pointerIdentity(notifier); identifiable {
				if _, dup := seen[key]; dup {
					continue
				}
				seen[key] = struct{}{}
			}
			unsubs = append(unsubs, notifier.SubscribeChanges(forward))
		}
	}
	return func() {
		for _, unsub := range unsubs {
			unsub()
		}
	}
}

// notifierIdentity keys subscribePlanChanges' dedup map: dynamic type plus
// pointer, so two pointers of different types sharing an address (an outer
// struct and its first field) stay distinct.
type notifierIdentity struct {
	typ reflect.Type
	ptr uintptr
}

// emitAgentWarnings drains and emits any pending toolset warnings as
// persistent TUI notifications. Failures ("start failed", "list failed")
// are surfaced so the user can act on them; recoveries are intentionally
// not emitted — "X is now available" reads as a spurious warning right
// after the user completes an OAuth dance, and adds no signal for other
// recoveries either.
func (r *LocalRuntime) emitAgentWarnings(a *agent.Agent, events EventSink) {
	warnings := a.DrainWarnings()
	if len(warnings) == 0 {
		return
	}
	slog.Warn("Tool setup partially failed; continuing", "agent", a.Name(), "warnings", warnings)
	events.Emit(Warning(formatToolWarning(a, warnings), a.Name()))
}

func formatToolWarning(a *agent.Agent, warnings []string) string {
	var builder strings.Builder
	fmt.Fprintf(&builder, "Some toolsets failed to initialize for agent '%s'.\n\nDetails:\n\n", a.Name())
	for _, warning := range warnings {
		fmt.Fprintf(&builder, "- %s\n", warning)
	}
	return strings.TrimSuffix(builder.String(), "\n")
}

// lastSuccessfulToolCallID picks the load point for newly deferred tools.
// Error results are skipped: Anthropic rejects tool_reference content in an
// is_error tool_result, and load points never move once set.
func lastSuccessfulToolCallID(messages []chat.Message) string {
	for _, message := range slices.Backward(messages) {
		if message.Role == chat.MessageRoleTool && !message.IsError {
			return message.ToolCallID
		}
	}
	return ""
}

// filterExcludedTools removes tools whose names appear in the excluded list.
// This is used by skill sub-sessions to prevent recursive run_skill calls.
func filterExcludedTools(agentTools []tools.Tool, excluded []string) []tools.Tool {
	if len(excluded) == 0 {
		return agentTools
	}
	excludeSet := make(map[string]bool, len(excluded))
	for _, name := range excluded {
		excludeSet[name] = true
	}
	filtered := make([]tools.Tool, 0, len(agentTools))
	for _, t := range agentTools {
		if !excludeSet[t.Name] {
			filtered = append(filtered, t)
		}
	}
	return filtered
}

// filterAllowedTools keeps only tools whose names match an entry in allowed
// (filepath.Match-style glob, falling back to an exact match). An empty
// allow-list imposes no restriction. Used by fork-mode skill sub-sessions
// that declare an allowed-tools list.
func filterAllowedTools(agentTools []tools.Tool, allowed []string) []tools.Tool {
	if len(allowed) == 0 {
		return agentTools
	}
	filtered := make([]tools.Tool, 0, len(agentTools))
	for _, t := range agentTools {
		if toolNameMatchesAny(t.Name, allowed) {
			filtered = append(filtered, t)
		}
	}
	return filtered
}

// toolNameMatchesAny reports whether name matches any of the patterns. Each
// pattern is tried as a filepath.Match glob; a malformed pattern falls back
// to an exact string comparison.
func toolNameMatchesAny(name string, patterns []string) bool {
	for _, p := range patterns {
		if p == name {
			return true
		}
		if ok, err := filepath.Match(p, name); err == nil && ok {
			return true
		}
	}
	return false
}

// skillSubSessionTools augments the agent's tools for a fork-mode skill
// sub-session: it applies the skill's allowed-tools allow-list to the
// inherited agent tools, then appends the tools from the skill's assistive
// toolsets (which bypass the allow-list — the skill explicitly asked for
// them). It is a no-op for ordinary sessions that set neither field.
func (r *LocalRuntime) skillSubSessionTools(ctx context.Context, sess *session.Session, a *agent.Agent, agentTools []tools.Tool) []tools.Tool {
	if len(sess.AllowedTools) == 0 && len(sess.ExtraToolSets) == 0 {
		return agentTools
	}

	agentTools = filterAllowedTools(agentTools, sess.AllowedTools)

	for i, ts := range sess.ExtraToolSets {
		tools.ConfigureHandlers(ts,
			tools.ScopedElicitationHandler,
			nil,
			r.managedOAuth,
			r.unmanagedOAuthRedirectURI,
		)
		if err := r.extraToolsetRuns.start(ctx, sess, i, ts); err != nil {
			slog.WarnContext(ctx, "Skill toolset failed to start; skipping",
				"agent", a.Name(), "toolset", tools.DescribeToolSet(ts), "error", err)
			continue
		}
		extra, err := ts.Tools(ctx)
		if err != nil {
			slog.WarnContext(ctx, "Skill toolset listing failed; skipping",
				"agent", a.Name(), "toolset", tools.DescribeToolSet(ts), "error", err)
			continue
		}
		agentTools = append(agentTools, extra...)
	}
	return agentTools
}

// reprobe re-runs ensureToolSetsAreStarted after a batch of tool calls.
// If new tools became available (by name-set diff), it emits a ToolsetInfo
// event to update the TUI immediately. The new tools will be picked up by
// the next iteration's getTools() call at the top of the loop.
//
// reprobe deliberately does NOT return the new tool list: the top-of-loop
// getTools() is the single authoritative source for agentTools each iteration.
func (r *LocalRuntime) reprobe(
	ctx context.Context,
	sess *session.Session,
	a *agent.Agent,
	currentTools []tools.Tool,
	sessionSpan trace.Span,
	events EventSink,
) {
	updated, err := r.getTools(ctx, sess, a, sessionSpan, events, false)
	if err != nil {
		slog.WarnContext(ctx, "reprobe: getTools failed", "agent", a.Name(), "error", err)
		return
	}

	// Emit any pending warnings that getTools just generated.
	r.emitAgentWarnings(a, events)

	// Compute added tools by comparing name-sets (not just counts), so we
	// correctly handle a toolset that replaced one tool with another.
	prev := make(map[string]struct{}, len(currentTools))
	for _, t := range currentTools {
		prev[t.Name] = struct{}{}
	}
	var added []string
	for _, t := range updated {
		if _, exists := prev[t.Name]; !exists {
			added = append(added, t.Name)
		}
	}

	if len(added) == 0 {
		return
	}

	slog.InfoContext(ctx, "New tools available after toolset re-probe",
		"agent", a.Name(), "added", added)

	// Emit updated tool count to the TUI immediately.
	events.Emit(ToolsetInfo(len(updated), false, a.Name()))
}
