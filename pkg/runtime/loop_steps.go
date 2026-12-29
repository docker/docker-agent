package runtime

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"
	"uuid"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/httpclient"
	"github.com/docker/docker-agent/pkg/model/provider"
	"github.com/docker/docker-agent/pkg/modelerrors"
	"github.com/docker/docker-agent/pkg/modelsdev"
	"github.com/docker/docker-agent/pkg/runtime/toolexec"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/telemetry/genai"
	"github.com/docker/docker-agent/pkg/tools"
	bgagent "github.com/docker/docker-agent/pkg/tools/builtin/agent"
	"github.com/docker/docker-agent/pkg/tools/builtin/backgroundjobs"
	"github.com/docker/docker-agent/pkg/userconfig"
)

type runPrompt struct {
	msg   chat.Message
	event *UserMessageEvent
	input *session.Message
}

// streamRun holds the stream-scoped state for one [LocalRuntime.runStreamLoop]
// execution so each lifecycle and turn phase can be expressed as a focused
// method without passing a dozen parameters between helpers.
type streamRun struct {
	r                 *LocalRuntime
	sess              *session.Session
	liveEntry         *liveSessionEntry
	resume            *checkpoint
	events            chan Event
	late              *lateEvents
	lifetime          *runLifetime
	releaseRootStream func()
	streamID          string
	sink              EventSink
	sessionSpan       trace.Span
	ar                *agentRun
	prevElicitationCh chan Event
	rec               *runRecord
	ls                *loopState
	route             *routeState
	agent             *agent.Agent
	starting          bool
	streamReason      string
	finishReason      chat.FinishReason

	// Turn cursor: a resumed run enters its first turn at resume.Phase with
	// resume.Answer and recorded=true; subsequent turns enter at phaseModel.
	from     runPhase
	answer   *modelAnswer
	recorded bool
}

func (r *LocalRuntime) newStreamRun(ctx context.Context, sess *session.Session, liveEntry *liveSessionEntry, resume *checkpoint, events chan Event, releaseRootStream func()) (context.Context, *streamRun) {
	streamID := uuid.NewV4().String()
	sink := streamDisplaySink{next: &channelSink{ch: events}, id: streamID}
	ctx = context.WithValue(ctx, scratchpadRootKey{}, liveEntry.treeRootID)

	// Seed the cagent session ID at the run-loop boundary so any
	// gateway-bound HTTP call originating from this loop can correlate
	// back to the originating session. Plumbing happens in
	// pkg/httpclient/userAgentTransport, gated on `X-Cagent-Forward`.
	initialAgent := r.streamStartAgentName(sess)
	ctx = httpclient.ContextWithSessionID(ctx, sess.ID)
	r.telemetry.RecordSessionStart(ctx, initialAgent, sess.ID)

	// Seed `gen_ai.conversation.id` into baggage at the session boundary so
	// downstream spans and W3C-baggage-aware boundaries pick it up automatically.
	ctx = genai.WithConversationID(ctx, sess.ID)

	// Non-interactive sessions have no live UI to answer OAuth elicitations;
	// fail fast with AuthorizationRequiredError instead of hanging (#3200).
	if sess.NonInteractive {
		ctx = tools.WithoutInteractivePrompts(ctx)
	}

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
	// previous one so nested RunStream calls restore the parent's channel.
	prevElicitationCh := r.elicitation.swap(events)

	rec := r.newRunRecord(sess, resume)
	ctx = withRunRecord(ctx, rec)
	if resume != nil {
		ctx = withConfiguredModelAgents(ctx, resume.configuredModelAgents)
	} else if !sess.IsSubSession() || r.delegation.isolatedWorktree || r.team != r.root().team {
		ctx = withConfiguredModelAgents(ctx, nil)
	}
	ctx, lifetime := withRunLifetime(ctx, r, sess)

	return ctx, &streamRun{
		r:                 r,
		sess:              sess,
		liveEntry:         liveEntry,
		resume:            resume,
		events:            events,
		late:              newLateEvents(events),
		lifetime:          lifetime,
		releaseRootStream: releaseRootStream,
		streamID:          streamID,
		sink:              sink,
		sessionSpan:       sessionSpan,
		ar:                ar,
		prevElicitationCh: prevElicitationCh,
		rec:               rec,
		starting:          resume == nil || resume.Phase == phaseStarting,
	}
}

func (sr *streamRun) teardown(ctx context.Context, crash any) {
	// A panic is a crash: the record stays, so the run is found again
	// and the crash counted. The stream is still closed before the
	// panic goes on.
	if crash == nil {
		if err := sr.rec.settle(ctx); err != nil {
			sr.streamReason = sr.r.stopUnrecorded(ctx, sr.sess, sr.r.resolveSessionAgent(sr.sess), err, sr.sink)
		}
	}
	sr.lifetime.end(ctx)
	spanReason := sr.streamReason
	if crash != nil {
		spanReason = turnEndReasonError
	}
	sr.ar.finish(spanReason, sr.finishReason)
	sr.r.finalizeEventChannel(
		trace.ContextWithSpan(ctx, sr.sessionSpan),
		sr.sess,
		sr.streamID,
		sr.streamReason,
		sr.finishReason,
		sr.prevElicitationCh,
		sr.events,
		sr.beforeClose,
	)
	if crash != nil {
		panic(crash)
	}
}

func (sr *streamRun) beforeClose() {
	sr.late.close()
	// Decrement activeRootStreams before closing events so closing the channel
	// happens-before consumers observe stream completion.
	if sr.releaseRootStream != nil {
		sr.releaseRootStream()
	}
}

func (sr *streamRun) beginRun(ctx context.Context) (context.Context, runPrompt, bool) {
	if sr.starting {
		sr.route = sr.r.routing.start(ctx, sr.sess)
	} else {
		sr.route = sr.resume.State.Route
	}
	sr.agent = sr.r.turnAgent(sr.sess, sr.resume)

	var prompt runPrompt
	if sr.starting && sr.sess.SendUserMessage {
		if item, position, ok := sr.sess.PromptItem(); ok {
			prompt.msg = item.Message
			if sr.resume == nil {
				prompt.event = userMessageEvent(prompt.msg, sr.sess.ID, position).(*UserMessageEvent)
				prompt.input = prompt.event.sessionMessage()
				// Older transcripts only have the database row ID.
				prompt.input.ID = item.ID
				if prompt.msg.CreatedAt != "" {
					prompt.input.Message.CreatedAt = prompt.msg.CreatedAt
				}
				prompt.input.Message.Recall = prompt.msg.Recall
			}
		}
	}

	if sr.resume == nil {
		if err := sr.rec.begin(ctx, prompt.input); err != nil {
			sr.streamReason = sr.r.stopUnrecorded(ctx, sr.sess, sr.agent, err, sr.sink)
			return ctx, prompt, false
		}
	}

	var stop *routeStop
	switch {
	case sr.route == nil:
		stop = sr.r.routing.unsupported(sr.route, sr.agent)
	case sr.starting:
		// The prompt precedes any route taken by a before_agent_run hook.
		sr.emitPrompt(ctx, prompt)
		sr.agent, stop = sr.r.routing.activateAgent(ctx, sr.sess, sr.agent, sr.route, sr.sink)
	}
	if stop != nil {
		sr.streamReason = sr.r.routing.stop(ctx, sr.sess, sr.agent, stop, sr.sink)
		return ctx, prompt, false
	}

	return sr.ar.enter(ctx, sr.agent), prompt, true
}

func (sr *streamRun) emitPrompt(ctx context.Context, prompt runPrompt) {
	if prompt.event == nil {
		return
	}
	// A durable run stored its prompt as it began.
	if sr.rec == nil {
		sr.r.persist(ctx, sr.sess, "run prompt", func(ctx context.Context, store session.Store) error {
			if prompts, ok := store.(interface {
				AddRunPrompt(ctx context.Context, sessionID string, msg *session.Message) (int64, error)
			}); ok {
				_, err := prompts.AddRunPrompt(ctx, sr.sess.ID, prompt.input)
				return err
			}
			_, err := store.AddMessage(ctx, sr.sess.ID, prompt.input)
			return err
		})
	}
	sr.sink.Emit(prompt.event)
}

func (sr *streamRun) initLoopState(ctx context.Context) {
	sr.ls = &loopState{
		idleRetry:  sr.liveEntry.idleRetry,
		compaction: newCompactionController(&sr.r.compaction, sr.sess, sr.sink, userconfig.Get()),
	}
	if sr.starting {
		// session_start fires once per run; its AdditionalContext rides as
		// transient extras rather than entering the visible transcript.
		sessionStart := sr.r.hooks.sessionStart(ctx, sr.sess, sr.agent, sr.sink)
		sr.ls.runState = runState{
			MaxIterations:          sr.sess.MaxIterations,
			SessionStartMsgs:       sessionStart.messages,
			SessionStartLegacyMsgs: sessionStart.legacyMessages(),
			SessionStartSources:    sessionStart.sources,
			Route:                  sr.route,
		}
	} else {
		sr.ls.runState = sr.resume.State
	}
}

func (sr *streamRun) emitTeamInfo(ctx context.Context) func() {
	details, pendingHarnesses := sr.r.agentDetailsFromTeamWithPending(ctx)
	sr.sink.Emit(TeamInfo(details, sr.agent.Name()))
	if len(pendingHarnesses) == 0 {
		return func() {}
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		sr.r.refreshPendingHarnesses(ctx, pendingHarnesses, func(ev Event) bool {
			wait := sr.r.streamStoppedTimeout()
			timer := time.NewTimer(wait)
			defer timer.Stop()
			select {
			case sr.events <- ev:
				return true
			case <-timer.C:
				slog.WarnContext(ctx, "dropping harness refresh event: consumer did not drain within the delivery deadline", "wait", wait)
				return false
			case <-ctx.Done():
				return false
			}
		})
	}()
	return func() { <-done }
}

func (sr *streamRun) emitInitialBudget() {
	// Surface the run budget from the first frame, before any model call.
	if b := sr.r.currentBudget(); b != nil {
		sr.sink.Emit(BudgetUsage(sr.sess.ID, sr.agent.Name(), b.snapshot()))
	}
}

func (sr *streamRun) withHandlerScope(ctx context.Context) context.Context {
	parent, _ := tools.HandlerScopeFrom(ctx)
	return tools.WithHandlerScope(ctx, tools.HandlerScope{
		Elicitation: sr.r.elicitationHandler,
		// A sign-in may outlive this stream: the nearest open one reports it.
		OAuthSuccess: func() {
			ev := Authorization(tools.ElicitationActionAccept, sr.r.resolveSessionAgent(sr.sess).Name())
			switch {
			case sr.late.send(ev):
			case parent.OAuthSuccess != nil:
				parent.OAuthSuccess()
			default:
				sr.r.delegation.emitEvent(context.WithoutCancel(ctx), ev)
			}
		},
	})
}

func (sr *streamRun) prepareTools(ctx context.Context) bool {
	sr.r.toolsets.emitAgentWarnings(sr.agent, sr.sink)
	for _, name := range sr.r.team.AgentNames() {
		if configured, err := sr.r.team.Agent(name); err == nil {
			sr.r.toolsets.configureHandlers(configured)
		}
	}

	agentTools, err := sr.r.toolsets.getTools(ctx, sr.sess, sr.agent, sr.sessionSpan, sr.sink, true)
	if err != nil {
		sr.r.emitError(ctx, sr.sess, ErrorCodeToolFailed, fmt.Sprintf("failed to get tools: %v", err), sr.sink)
		return false
	}

	// Stamped after exclusion filters so the count matches what is offered to the model.
	sr.sessionSpan.SetAttributes(attribute.Int("cagent.agent.tools.count", len(agentTools)))
	sr.sink.Emit(ToolsetInfo(len(agentTools), false, sr.agent.Name()))
	return true
}

func (sr *streamRun) startStream(ctx context.Context, prompt runPrompt) (done bool) {
	if sr.route == nil {
		sr.emitPrompt(ctx, prompt)
	}
	if prompt.msg.Role == chat.MessageRoleUser {
		text, attached := promptText(prompt.msg.Content, prompt.msg.MultiContent)
		stop, msg, ctxMsgs := sr.r.hooks.userPromptSubmit(promptHookContext(ctx, attached), sr.sess, sr.agent, text, sr.sink)
		if stop {
			slog.WarnContext(ctx, "user_prompt_submit hook signalled run termination",
				"agent", sr.agent.Name(), "session_id", sr.sess.ID, "reason", msg)
			sr.r.emitHookDrivenShutdown(ctx, sr.agent, sr.sess, msg, sr.sink)
			return true
		}
		if sr.sess.Origin == session.OriginAGUI {
			sr.ls.pendingPromptAcceptance = prompt.input
		}
		sr.ls.UserPromptMsgs = ctxMsgs
	}

	sr.sink.Emit(StreamStarted(sr.sess.ID, sr.agent.Name()))

	if sr.starting && sr.agent.HasHarness() && sr.rec == nil {
		sr.streamReason = sr.r.runHarnessAgent(ctx, sr.sess, sr.agent, sr.ls.pendingPromptAcceptance, sr.sink)
		return true
	}

	// Response cache lookup. On a hit, replay the stored answer and skip the model.
	if sr.starting && sr.r.tryReplayCachedResponse(ctx, sr.sess, sr.agent, sr.sink) {
		if sr.ls.Route == nil {
			return true
		}
		outcome, stop := sr.r.routing.routeCompletion(ctx, sr.sess, sr.agent, sr.sess.GetLastAssistantMessageContent(), sr.ls, sr.sink)
		switch outcome {
		case routeStopped:
			sr.streamReason = sr.r.routing.stop(ctx, sr.sess, sr.agent, stop, sr.sink)
			return true
		case routeFinished:
			return true
		case routeContinued:
		}
	}

	// Polling and waiting legitimately repeat identical arguments.
	loopThreshold := sr.sess.MaxConsecutiveToolCalls
	if loopThreshold == 0 {
		loopThreshold = 5
	}
	sr.ls.loopDetector = toolexec.NewLoopDetector(loopThreshold,
		bgagent.ToolNameViewBackgroundAgent,
		bgagent.ToolNameListBackgroundAgents,
		bgagent.ToolNameWaitBackgroundAgents,
		backgroundjobs.ToolNameViewBackgroundJob,
	)
	sr.ls.loopDetector.Restore(sr.ls.Loop)

	sr.from, sr.answer = phaseModel, nil
	if !sr.starting {
		sr.from, sr.answer = sr.resume.Phase, sr.resume.Answer
	}
	// recorded says the record already stands where the run is; saving it again would pass for progress.
	sr.recorded = !sr.starting
	return false
}

func (sr *streamRun) runIteration(ctx context.Context) bool {
	// A turn is prepared for its model step unless the run is taken up past it.
	entering := sr.from == phaseModel
	iterCtx := sr.ar.current(ctx)

	if !sr.awaitUnpaused(iterCtx) {
		return false
	}
	if entering {
		sr.r.liveSessions.runQueuedCompaction(iterCtx, sr.liveEntry, sr.r.compaction.runLiveRequest)
	}

	iterCtx, agentTools, ok := sr.prepareIterationAgent(iterCtx, entering)
	if !ok {
		return false
	}
	if !sr.checkTurnGates(iterCtx, entering) {
		return false
	}

	model, modelID, m, contextLimit := sr.resolveTurnModel(iterCtx)
	if !sr.prepareModelTurn(iterCtx, entering, contextLimit) {
		return false
	}

	ctrl := sr.r.runTurn(iterCtx, &turn{
		sess: sr.sess, a: sr.agent, m: m, model: model, modelID: modelID, contextLimit: contextLimit,
		sessionSpan: sr.sessionSpan, agentTools: agentTools, ls: sr.ls, events: sr.sink, rec: sr.rec,
	}, sr.from, sr.answer)
	sr.from, sr.answer = phaseModel, nil
	sr.streamReason = sr.ls.exitReason
	if ctrl == turnExit {
		sr.finishReason = sr.ls.finishReason
		return false
	}
	return true
}

func (sr *streamRun) awaitUnpaused(ctx context.Context) bool {
	if !sr.r.isPaused() {
		return true
	}
	sr.sink.Emit(Paused(sr.sess.ID, sr.agent.Name()))
	return sr.r.waitIfPaused(ctx) == nil
}

func (sr *streamRun) prepareIterationAgent(ctx context.Context, entering bool) (context.Context, []tools.Tool, bool) {
	a := sr.r.resolveSessionAgent(sr.sess)
	var stop *routeStop
	switch {
	case !entering:
		a = sr.r.turnAgent(sr.sess, sr.resume)
	case sr.ls.Route != nil:
		a, stop = sr.r.routing.activateAgent(ctx, sr.sess, a, sr.ls.Route, sr.sink)
	default:
		stop = sr.r.routing.unsupported(sr.ls.Route, a)
	}
	sr.agent = a
	if stop != nil {
		sr.streamReason = sr.r.routing.stop(ctx, sr.sess, a, stop, sr.sink)
		return ctx, nil, false
	}
	ctx = sr.ar.enter(ctx, a)
	if sr.rec != nil && a.HasHarness() {
		// External harnesses run outside the conversation so there is no checkpointable step.
		sr.r.emitError(ctx, sr.sess, "", fmt.Sprintf("Agent %q runs in an external harness, which a durable runtime cannot run.", a.Name()), sr.sink)
		sr.streamReason = turnEndReasonError
		return ctx, nil, false
	}

	// Reset tool-derived state on agent switch so warnings and model
	// overrides do not inherit the previous agent's tool activity.
	if a.Name() != sr.ls.PrevAgentName {
		sr.ls.ToolModelOverride = ""
		sr.ls.PrevTurnMadeToolCalls = false
		sr.ls.StructuredOutputReminders = 0
		sr.ls.RetryOf = ""
		sr.ls.PrevAgentName = a.Name()
	}

	sr.r.toolsets.emitAgentWarnings(a, sr.sink)

	agentTools, err := sr.r.toolsets.getTools(ctx, sr.sess, a, sr.sessionSpan, sr.sink, true)
	if err != nil {
		sr.r.emitError(ctx, sr.sess, ErrorCodeToolFailed, fmt.Sprintf("failed to get tools: %v", err), sr.sink)
		return ctx, nil, false
	}
	// Re-emit tool count in case a ToolListChanged notification invalidated the cache.
	sr.sink.Emit(ToolsetInfo(len(agentTools), false, a.Name()))
	return ctx, agentTools, true
}

func (sr *streamRun) checkTurnGates(ctx context.Context, entering bool) bool {
	if entering {
		newMax, decision := sr.r.enforceMaxIterations(ctx, sr.sess, sr.agent, sr.ls.Iteration, sr.ls.MaxIterations, sr.sink)
		if decision == iterationStop {
			sr.streamReason = StreamStopReasonMaxIterations
			if ctx.Err() != nil {
				sr.streamReason = turnEndReasonCanceled
			}
			return false
		}
		sr.ls.MaxIterations = newMax

		if sr.r.enforceBudget(ctx, sr.sess, sr.agent, sr.sink) == iterationStop {
			sr.streamReason = turnEndReasonBudgetExceeded
			return false
		}
	}

	if err := ctx.Err(); err != nil {
		slog.DebugContext(ctx, "Runtime stream context cancelled, stopping loop", "agent", sr.agent.Name(), "session_id", sr.sess.ID)
		return false
	}
	slog.DebugContext(ctx, "Starting conversation loop iteration", "agent", sr.agent.Name())
	return true
}

func (sr *streamRun) resolveTurnModel(ctx context.Context) (provider.Provider, modelsdev.ID, *modelsdev.Model, int64) {
	model := sr.r.turnModel(ctx, sr.sess, sr.agent)

	// Per-tool model routing: use a cheaper model for this turn if the previous
	// tool calls specified one.
	if sr.ls.ToolModelOverride != "" {
		if overrideModel, err := sr.r.resolveModelRef(ctx, sr.ls.ToolModelOverride); err != nil {
			slog.WarnContext(ctx, "Failed to resolve per-tool model override; using agent default",
				"model_override", sr.ls.ToolModelOverride, "error", err)
		} else {
			slog.InfoContext(ctx, "Using per-tool model override for this turn",
				"agent", sr.agent.Name(), "override", overrideModel.ID().String(), "primary", model.ID().String())
			model = overrideModel
		}
	}

	modelID := model.ID()

	info := AgentInfo(sr.agent.Name(), modelID.String(), sr.agent.Description(), sr.agent.WelcomeMessage()).(*AgentInfoEvent)
	info.SessionID = sr.sess.ID
	sr.sink.Emit(info)

	slog.DebugContext(ctx, "Using agent", "agent", sr.agent.Name(), "model", modelID.String())
	slog.DebugContext(ctx, "Getting model definition", "model_id", modelID.String())
	m, err := sr.r.modelsStore.GetModel(ctx, modelID)
	if err != nil {
		slog.DebugContext(ctx, "Failed to get model definition", "error", err)
	}
	// m is kept for per-turn cost computation; effectiveContextLimit caps the
	// primary window to a dedicated compaction model's window when configured (#3241).
	contextLimit := sr.r.compaction.effectiveContextLimit(ctx, sr.agent, sr.r.compaction.resolveContextLimit(ctx, model, modelID))
	return model, modelID, m, contextLimit
}

func (sr *streamRun) prepareModelTurn(ctx context.Context, entering bool, contextLimit int64) bool {
	if entering {
		sr.ls.compaction.BeforeTurn(ctx, sr.agent, contextLimit)

		// Drain steer messages queued while idle or before the first model call.
		if steered := sr.r.drainAndEmitSteered(ctx, sr.sess, sr.agent, sr.sink); steered.drained {
			sr.ls.RetryOf = ""
			if sr.r.applySteering(ctx, sr.sess, sr.agent, sr.ls, steered, sr.sink) {
				return false
			}
			sr.ls.compaction.AfterMessages(ctx, sr.agent, contextLimit, steered.messageCountBefore)
			// The run has new input: where it stands is no longer what is on record.
			sr.recorded = false
		}

		// Proactive compaction may have exhausted the budget since the first check.
		if sr.r.enforceBudget(ctx, sr.sess, sr.agent, sr.sink) == iterationStop {
			sr.streamReason = turnEndReasonBudgetExceeded
			return false
		}

		if !sr.recorded {
			if err := sr.rec.commit(ctx, phaseModel, sr.ls, nil); err != nil {
				sr.streamReason = sr.r.stopUnrecorded(ctx, sr.sess, sr.agent, err, sr.sink)
				return false
			}
		}
		// Count the turn and consume any per-tool model override once on record.
		sr.ls.Iteration++
		sr.ls.ToolModelOverride = ""
	}
	sr.recorded = false
	return true
}

// iterationDecision is the outcome of enforceMaxIterations. The run loop
// uses it to decide whether to keep going, raise the limit, or stop.
type iterationDecision int

const (
	// iterationContinue means the limit hasn't been reached (or the user
	// approved more iterations). The loop should keep running and the
	// returned newMax is what the loop should use going forward.
	iterationContinue iterationDecision = iota
	// iterationStop means the loop should exit (limit reached and the
	// user/non-interactive policy declined to continue, or the context
	// was cancelled before or while waiting for a resume decision).
	iterationStop
)

// enforceMaxIterations runs at the top of every loop iteration. When the
// iteration count has reached the limit, it emits MaxIterationsReached and
// drives the appropriate exit/resume flow:
//
//   - non-interactive sessions auto-stop with an assistant message,
//   - interactive sessions block on r.control.resumeChan until the user approves
//     (raising the limit by 10 more iterations) or rejects (auto-stop).
//
// The newMax return is what the run loop should use as its iteration cap
// from this point onward. Below the limit it equals runtimeMaxIterations.
//
// Extracted from RunStream so the policy can be exercised in isolation by
// tests that pump the resume channel and assert the resulting events
// without standing up a full model + toolset pipeline.
func (r *LocalRuntime) enforceMaxIterations(
	ctx context.Context,
	sess *session.Session,
	a *agent.Agent,
	iteration int,
	runtimeMaxIterations int,
	events EventSink,
) (newMax int, decision iterationDecision) {
	if runtimeMaxIterations <= 0 || iteration < runtimeMaxIterations {
		return runtimeMaxIterations, iterationContinue
	}

	slog.DebugContext(ctx, "Maximum iterations reached",
		"agent", a.Name(),
		"iterations", iteration,
		"max", runtimeMaxIterations,
	)

	if !sess.NonInteractive && ctx.Err() == nil {
		r.control.armResume()
	}
	events.Emit(MaxIterationsReached(runtimeMaxIterations))

	maxIterMsg := fmt.Sprintf("Maximum iterations reached (%d)", runtimeMaxIterations)
	r.hooks.notifyMaxIterations(ctx, a, sess.ID, maxIterMsg)

	stopMsg := fmt.Sprintf(
		"Execution stopped after reaching the configured max_iterations limit (%d).",
		runtimeMaxIterations,
	)
	appendStopMsg := func() {
		r.addAgentMessage(ctx, sess, a, nil, &chat.Message{
			Role:      chat.MessageRoleAssistant,
			Content:   stopMsg,
			CreatedAt: r.now().Format(time.RFC3339),
		}, events)
	}

	// In non-interactive mode (e.g. MCP server), auto-stop instead of
	// blocking forever waiting for user input.
	if sess.NonInteractive {
		slog.DebugContext(ctx, "Auto-stopping after max iterations (non-interactive)", "agent", a.Name())
		appendStopMsg()
		return runtimeMaxIterations, iterationStop
	}

	// A cancelled run can never deliver a resume decision. Bail out
	// before signalling a bogus "waiting for user input" (#4004);
	// mirrors the ctx.Done() branch below, which also skips the stop
	// message.
	if ctx.Err() != nil {
		slog.DebugContext(ctx, "Context already cancelled at max iterations; stopping",
			"agent", a.Name(),
			"session_id", sess.ID,
		)
		return runtimeMaxIterations, iterationStop
	}

	// Only now is the runtime actually waiting for the user; the
	// non-interactive auto-stop above never is (#4004).
	r.hooks.onUserInput(ctx, a, sess.ID, "max iterations reached")

	// Wait for user decision (resume / reject)
	select {
	case req := <-r.control.resumeChan:
		if req.Type == ResumeTypeApprove {
			slog.DebugContext(ctx, "User chose to continue after max iterations", "agent", a.Name())
			newMax := iteration + 10
			r.hooks.onSessionResume(ctx, a, sess.ID, runtimeMaxIterations, newMax)
			return newMax, iterationContinue
		}
		slog.DebugContext(ctx, "User rejected continuation", "agent", a.Name())
		appendStopMsg()
		return runtimeMaxIterations, iterationStop

	case <-ctx.Done():
		slog.DebugContext(ctx, "Context cancelled while waiting for resume confirmation",
			"agent", a.Name(),
			"session_id", sess.ID,
		)
		return runtimeMaxIterations, iterationStop
	}
}

// streamErrorOutcome is the outcome of handleStreamError. The run loop
// uses it to decide whether to retry the model after auto-compaction
// (continue) or to surface the error and exit (return).
type streamErrorOutcome int

const (
	// streamErrorRetry means the loop should run another iteration. The
	// helper has already emitted any intermediate events (Warning,
	// SessionCompaction…) and bumped *overflowCompactions; the caller
	// should call streamSpan.End() and continue.
	streamErrorRetry streamErrorOutcome = iota
	// streamErrorFatal means the loop should exit. The helper has
	// already emitted the Error event, recorded telemetry, and set the
	// span status; the caller should call streamSpan.End() and return.
	streamErrorFatal
)

// handleStreamError classifies the error returned by fallbackExecutor.execute
// and either drives auto-compaction recovery (allowed at most
// r.maxOverflowCompactions consecutive times) or surfaces a fatal error.
// Context cancellation is treated as a graceful stop.
//
// *overflowCompactions is incremented on retry so consecutive overflows
// within the same RunStream are bounded across iterations.
//
// Extracted from RunStream so the recovery-vs-fatal branching can be
// exercised in isolation: tests can drive a ContextOverflowError and
// verify both the "compaction succeeded → retry" and "compaction
// exhausted → fatal" outcomes without instantiating models.
func (r *LocalRuntime) handleStreamError(
	ctx context.Context,
	sess *session.Session,
	a *agent.Agent,
	err error,
	contextLimit int64,
	overflowCompactions *int,
	streamSpan trace.Span,
	events EventSink,
) streamErrorOutcome {
	// Treat context cancellation as a graceful stop.
	if errors.Is(err, context.Canceled) {
		slog.DebugContext(ctx, "Model stream canceled by context", "agent", a.Name(), "session_id", sess.ID)
		return streamErrorFatal
	}

	// Auto-recovery: if the error is a context overflow and session
	// compaction is enabled, compact the conversation and retry the
	// request instead of surfacing raw errors. We allow at most
	// r.maxOverflowCompactions consecutive attempts to avoid an infinite
	// loop when compaction cannot reduce the context enough.
	// A request or attachment that is too large is not compacted: the summary
	// request would contain it too, and be refused as well.
	if modelerrors.OverflowKindOf(err) == modelerrors.OverflowKindTokens && r.compaction.isEnabled(a) && *overflowCompactions < r.maxOverflowCompactions {
		*overflowCompactions++
		inputTokens, outputTokens := sess.Usage()
		slog.WarnContext(ctx, "Context window overflow detected, attempting auto-compaction",
			"agent", a.Name(),
			"session_id", sess.ID,
			"input_tokens", inputTokens,
			"output_tokens", outputTokens,
			"context_limit", contextLimit,
			"attempt", *overflowCompactions,
		)
		events.Emit(Warning(
			"The conversation has exceeded the model's context window. Automatically compacting the conversation history...",
			a.Name(),
		))
		if err := r.compaction.compactWithReason(ctx, sess, "", compactionReasonOverflow, events); err != nil {
			r.emitError(ctx, sess, "", err.Error(), events)
			return streamErrorFatal
		}
		return streamErrorRetry
	}

	streamSpan.RecordError(err)
	streamSpan.SetStatus(codes.Error, "error handling stream")
	slog.ErrorContext(ctx, "All models failed", "agent", a.Name(), "error", err)
	r.telemetry.RecordError(ctx, err.Error())
	errMsg := modelerrors.FormatError(err)
	r.emitError(ctx, sess, classifyErrorCode(err), errMsg, events)
	r.hooks.notifyError(ctx, a, sess.ID, errMsg)
	return streamErrorFatal
}

// classifyErrorCode maps a model error to an ErrorCode constant for
// structured error events. The classification mirrors [modelerrors]
// but reduces the granularity to a small set of codes that external
// consumers can act on.
//
// Overflow errors are split by [modelerrors.OverflowKind] so the client
// can render kind-specific messages (e.g. "request too large" vs "context
// window exceeded") instead of one generic string.
func classifyErrorCode(err error) string {
	switch modelerrors.OverflowKindOf(err) {
	case modelerrors.OverflowKindWire:
		return ErrorCodeRequestTooLarge
	case modelerrors.OverflowKindMedia:
		return ErrorCodeMediaTooLarge
	case modelerrors.OverflowKindTokens:
		return ErrorCodeContextExceeded
	}
	_, rateLimited, _ := modelerrors.ClassifyModelError(err)
	if rateLimited {
		return ErrorCodeRateLimited
	}
	return ErrorCodeModelError
}
