package runtime

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"uuid"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/hooks"
	"github.com/docker/docker-agent/pkg/session"
)

const (
	// maxRouteTransitions bounds hook routes and forced handoffs in one
	// invocation, even after static cycle validation.
	maxRouteTransitions = 100
	// maxRoutingConversation bounds the prior visible messages sent to control hooks.
	maxRoutingConversation = 10
)

// routeState is the per-invocation state of a hook-routed conversation. It
// lives on the run loop, never on shared agent definitions or evaluator clients.
type routeState struct {
	InvocationID string                      `json:"invocation_id"`
	Input        string                      `json:"input,omitempty"`
	Conversation []hooks.ConversationMessage `json:"conversation,omitempty"`
	// PreviousOutput is the last successfully completed step's answer.
	PreviousOutput string `json:"previous_output,omitempty"`
	Step           int    `json:"step,omitempty"`
	Transitions    int    `json:"transitions,omitempty"`
	// Activated names the agent whose before_agent_run has already fired for
	// the current activation.
	Activated string `json:"activated,omitempty"`
}

// newRouteState starts an invocation for the newest user request, with the
// visible conversation that request arrived in. Once the request has its
// reply, a new invocation brings no input and has the whole conversation
// behind it.
func newRouteState(sess *session.Session) *routeState {
	state := &routeState{InvocationID: uuid.NewV4().String()}
	input, exchanges, answered := sess.NewestRequest()
	if answered {
		input, exchanges = "", sess.VisibleExchanges()
	}
	state.Input = input
	if len(exchanges) > maxRoutingConversation {
		exchanges = exchanges[len(exchanges)-maxRoutingConversation:]
	}
	for _, m := range exchanges {
		state.Conversation = append(state.Conversation, hooks.ConversationMessage{Role: string(m.Role), Content: m.Content})
	}
	return state
}

func (s *routeState) stepID() string { return "step-" + strconv.Itoa(s.Step) }

func (s *routeState) countTransition() *routeStop {
	s.Transitions++
	if s.Transitions > maxRouteTransitions {
		return &routeStop{message: fmt.Sprintf("routing exceeded the limit of %d transitions in one invocation", maxRouteTransitions)}
	}
	return nil
}

// routeStop describes why routing ended the stream.
type routeStop struct {
	message string
	// hookBlocked is true when a control hook blocked or failed; otherwise the
	// runtime rejected the routing decision.
	hookBlocked bool
}

// routeOutcome is what completion routing decided for a finished agent.
type routeOutcome int

const (
	routeFinished routeOutcome = iota
	routeContinued
	routeStopped
)

// hasControlHooks reports whether a declares a before_agent_run or after_agent_complete hook.
func (r *LocalRuntime) hasControlHooks(a *agent.Agent) bool {
	exec := r.hooksExec(a)
	return exec != nil && (exec.Has(hooks.EventBeforeAgentRun) || exec.Has(hooks.EventAfterAgentComplete))
}

// beginRouting opts a root session into hook routing and restarts it at the
// shared entry agent. Routing never mutates the shared agent, so the entry the
// user selected survives every request. It returns nil for non-routed sessions.
func (r *LocalRuntime) beginRouting(sess *session.Session) *routeState {
	if sess.AgentName != "" {
		return nil
	}
	if !sess.Routed() && !r.hasControlHooks(r.agents.Current()) {
		return nil
	}
	sess.SetRouted()
	r.agents.setRouteAgent(sess, "")
	return newRouteState(sess)
}

// routeAttribute keeps the routing activation of a session that offers
// client-executed tools: the run that continues the turn with their answers
// takes it up instead of starting a new invocation.
const routeAttribute = "runtime.route"

// savedRoute is a routing activation as a later run takes it up.
type savedRoute struct {
	Route *routeState `json:"route"`
	// Agent is the session's route agent, "" at the entry agent.
	Agent string `json:"agent,omitempty"`
}

// startRouting returns the routing state a starting run begins with: the
// saved activation for a run that continues the turn, otherwise a new
// invocation, which drops any saved one.
func (r *LocalRuntime) startRouting(ctx context.Context, sess *session.Session) *routeState {
	raw, saved := sess.AttributesSnapshot()[routeAttribute]
	if saved && sess.ContinuesTurn {
		var s savedRoute
		if err := json.Unmarshal([]byte(raw), &s); err == nil && s.Route != nil {
			sess.SetRouted()
			r.agents.setRouteAgent(sess, s.Agent)
			return s.Route
		}
		slog.WarnContext(ctx, "Ignoring unreadable routing activation", "session_id", sess.ID)
	}
	if saved {
		sess.DeleteAttribute(routeAttribute)
		r.persistRoute(ctx, sess)
	}
	return r.beginRouting(sess)
}

// saveRoute keeps the activation of a session whose turn may end on calls the
// client answers in a later run, as soon as it changes.
func (r *LocalRuntime) saveRoute(ctx context.Context, sess *session.Session, route *routeState) {
	if route == nil || len(sess.ClientTools) == 0 || sess.IsSubSession() {
		return
	}
	raw, err := json.Marshal(savedRoute{Route: route, Agent: sess.RouteAgent()})
	if err != nil || sess.AttributesSnapshot()[routeAttribute] == string(raw) {
		return
	}
	sess.SetAttribute(routeAttribute, string(raw))
	r.persistRoute(ctx, sess)
}

func (r *LocalRuntime) persistRoute(ctx context.Context, sess *session.Session) {
	if err := r.sessionStore.UpdateSession(context.WithoutCancel(ctx), sess); err != nil {
		slog.WarnContext(ctx, "Failed to persist the routing activation", "session_id", sess.ID, "error", err)
	}
}

// restartRouting starts a new invocation at the entry agent for input that
// arrived while the previous one was running.
func (r *LocalRuntime) restartRouting(sess *session.Session, ls *loopState) {
	if ls.Route == nil {
		return
	}
	r.agents.setRouteAgent(sess, "")
	ls.Route = newRouteState(sess)
}

// routingUnsupported rejects control hooks outside a routed root conversation
// rather than silently ignoring them.
func (r *LocalRuntime) routingUnsupported(route *routeState, a *agent.Agent) *routeStop {
	if route != nil || !r.hasControlHooks(a) {
		return nil
	}
	return &routeStop{message: fmt.Sprintf(
		"agent %q declares before_agent_run/after_agent_complete routing hooks, which are supported only in a root conversation whose entry agent declares routing hooks (pinned sub-sessions and handoffs from non-routed agents are unsupported)",
		a.Name())}
}

// activateAgent fires before_agent_run once for a new activation and follows
// route transitions, returning the agent that should actually run.
func (r *LocalRuntime) activateAgent(ctx context.Context, sess *session.Session, a *agent.Agent, route *routeState, events EventSink) (*agent.Agent, *routeStop) {
	for route.Activated != a.Name() {
		route.Step++
		route.Activated = a.Name()

		result := r.dispatchControlHook(ctx, sess, a, hooks.EventBeforeAgentRun, route, "", events)
		next, stop := r.resolveTransition(a, result, route)
		if next == nil {
			r.recordUnroutedDecision(ctx, sess, a, route, string(hooks.EventBeforeAgentRun), result, stop, events)
		}
		if stop != nil {
			return a, stop
		}
		if next == nil {
			break
		}
		r.applyRoute(ctx, sess, a, next, route, string(hooks.EventBeforeAgentRun), result, events)
		a = next
	}
	r.saveRoute(ctx, sess, route)
	return a, nil
}

// routeCompletion fires after_agent_complete, or applies the agent's forced
// handoff, for an agent that completed successfully with content.
func (r *LocalRuntime) routeCompletion(ctx context.Context, sess *session.Session, a *agent.Agent, content string, ls *loopState, events EventSink) (routeOutcome, *routeStop) {
	route := ls.Route
	if strings.TrimSpace(content) == "" {
		return routeFinished, nil
	}

	var next *agent.Agent
	var result *hooks.Result
	phase := string(hooks.EventAfterAgentComplete)
	if exec := r.hooksExec(a); exec != nil && exec.Has(hooks.EventAfterAgentComplete) {
		result = r.dispatchControlHook(ctx, sess, a, hooks.EventAfterAgentComplete, route, content, events)
		var stop *routeStop
		next, stop = r.resolveTransition(a, result, route)
		if next == nil {
			r.recordUnroutedDecision(ctx, sess, a, route, phase, result, stop, events)
		}
		if stop != nil {
			return routeStopped, stop
		}
	} else if forced := a.ForceHandoff(); forced != nil {
		phase = agentSwitchKindForceHandoff
		if stop := route.countTransition(); stop != nil {
			return routeStopped, stop
		}
		next = forced
	}
	if next == nil {
		return routeFinished, nil
	}
	route.PreviousOutput = content
	r.applyRoute(ctx, sess, a, next, route, phase, result, events)
	return routeContinued, nil
}

// dispatchControlHook runs a control event with evaluator accounting attached,
// so routing assessments are charged like tool-dispatch ones.
func (r *LocalRuntime) dispatchControlHook(ctx context.Context, sess *session.Session, a *agent.Agent, event hooks.EventType, route *routeState, output string, events EventSink) *hooks.Result {
	r.ensureBudget()
	ctx = context.WithValue(ctx, evaluatorAccountingKey{}, &evaluatorAccounting{r: r, sess: sess, a: a, events: events})
	return r.dispatchHook(ctx, a, event, &hooks.Input{
		SessionID:      sess.ID,
		AgentName:      a.Name(),
		InvocationID:   route.InvocationID,
		StepID:         route.stepID(),
		TaskInput:      route.Input,
		PreviousOutput: route.PreviousOutput,
		Output:         output,
		Conversation:   route.Conversation,
	}, events)
}

// resolveTransition authorizes a hook result against a's routing declaration.
// It returns the destination, nil when the hook asked for no route, or a stop.
func (r *LocalRuntime) resolveTransition(a *agent.Agent, result *hooks.Result, route *routeState) (*agent.Agent, *routeStop) {
	if result == nil {
		return nil, nil
	}
	if !result.Allowed {
		return nil, &routeStop{message: result.Message, hookBlocked: true}
	}
	if result.Transition == nil {
		return nil, nil
	}
	target := result.Transition.Agent
	if !a.Routing().Allows(target) {
		return nil, &routeStop{message: fmt.Sprintf("agent %q is not allowed to route to %q", a.Name(), target)}
	}
	next, err := r.team.Agent(target)
	if err != nil {
		return nil, &routeStop{message: fmt.Sprintf("routing target %q: %v", target, err)}
	}
	if stop := route.countTransition(); stop != nil {
		return nil, stop
	}
	return next, nil
}

// applyRoute switches the session to next. A completion route appends the same
// implicit handoff note as force_handoff so the next model call never starts
// on a dangling assistant message; an entry route replaces the activation and
// leaves the user's request as the last message.
func (r *LocalRuntime) applyRoute(ctx context.Context, sess *session.Session, from, next *agent.Agent, route *routeState, phase string, result *hooks.Result, events EventSink) {
	action := hooks.TransitionActionRoute
	if phase == agentSwitchKindForceHandoff {
		action = agentSwitchKindForceHandoff
	}
	r.executeOnAgentSwitchHooks(ctx, from, sess.ID, from.Name(), next.Name(), action)
	r.switchSessionAgent(ctx, sess, next, events)
	if phase != string(hooks.EventBeforeAgentRun) {
		// The note is part of what the next agent answers: it is stored
		// with the conversation, like any other message.
		r.addMessage(ctx, sess, session.ImplicitUserMessage(forcedHandoffNote(from.Name())), from.Name(), events)
	}

	decision := r.recordRoutingDecision(ctx, sess, from.Name(), next.Name(), route, phase, action, "", result, events)
	slog.InfoContext(ctx, "Routing conversation", "from_agent", from.Name(), "to_agent", next.Name(),
		"session_id", sess.ID, "invocation_id", decision.InvocationID, "step_id", decision.StepID, "phase", phase)
	event := &AgentRouteEvent{
		Type: "agent_route", SessionID: sess.ID, InvocationID: decision.InvocationID, StepID: decision.StepID,
		Phase: phase, FromAgent: from.Name(), ToAgent: next.Name(),
		AgentContext: newAgentContext(from.Name()),
	}
	event.Evaluator, event.Selected, event.Model = decision.Evaluator, decision.Selected, decision.Model
	event.Probability, event.FallbackReason = decision.Probability, decision.FallbackReason
	events.Emit(event)
	if event.FallbackReason != "" {
		events.Emit(Warning(fmt.Sprintf("Routing fell back to %q (%s).", next.Name(), event.FallbackReason), from.Name()))
	}
}

// Routing decision actions beyond route and force_handoff.
const (
	routingActionNone    = "none"
	routingActionBlocked = "blocked"
)

// recordRoutingDecision stores the decision as a session item, so it survives
// reloads and exports. toAgent is empty when no route was taken.
func (r *LocalRuntime) recordRoutingDecision(ctx context.Context, sess *session.Session, fromAgent, toAgent string, route *routeState, phase, action, reason string, result *hooks.Result, events EventSink) *session.RoutingDecision {
	decision := &session.RoutingDecision{
		ID: uuid.NewV4().String(), CreatedAt: r.now(),
		Phase: phase, FromAgent: fromAgent, ToAgent: toAgent, Action: action, Reason: reason,
	}
	if route != nil {
		decision.InvocationID, decision.StepID = route.InvocationID, route.stepID()
	}
	if result != nil {
		decision.Evaluator = result.Metadata["evaluator"]
		decision.Selected = result.Metadata["evaluator_choice"]
		decision.Model = result.Metadata["evaluator_model"]
		decision.FallbackReason = result.Metadata["fallback_reason"]
		if p, err := strconv.ParseFloat(result.Metadata["evaluator_probability"], 64); err == nil {
			decision.Probability = &p
		}
	}
	sess.AddRoutingDecision(decision)
	r.persist(ctx, sess, "routing decision", func(ctx context.Context, store session.Store) error {
		return store.AddRoutingDecision(ctx, sess.ID, decision)
	})
	events.Emit(&RoutingDecisionEvent{
		Type: "routing_decision", SessionID: sess.ID, Decision: decision,
		AgentContext: newAgentContext(fromAgent),
	})
	return decision
}

// recordUnroutedDecision records a control hook that ran but did not change the agent.
func (r *LocalRuntime) recordUnroutedDecision(ctx context.Context, sess *session.Session, a *agent.Agent, route *routeState, phase string, result *hooks.Result, stop *routeStop, events EventSink) {
	if result == nil {
		return
	}
	action, reason := routingActionNone, ""
	if stop != nil {
		action, reason = routingActionBlocked, stop.message
	}
	r.recordRoutingDecision(ctx, sess, a.Name(), "", route, phase, action, reason, result, events)
}

// switchSessionAgent makes next the active agent. Routed sessions switch only
// their own session; others keep the shared-agent behavior handoffs always had.
func (r *LocalRuntime) switchSessionAgent(ctx context.Context, sess *session.Session, next *agent.Agent, evts EventSink) {
	name := next.Name()
	// Serialized with transfer returns so the last AgentInfo matches the session's agent.
	r.transferEmitMu.Lock()
	defer r.transferEmitMu.Unlock()
	switch {
	case sess.Routed():
		r.agents.setRouteAgent(sess, name)
	case r.agents.handoffSession(sess, name), sess.AgentName != "":
		return
	default:
		r.setCurrentAgent(name)
		runRecordFrom(ctx).currentAgentIs(sess, name)
	}
	// An active transfer's final return publishes the switch instead.
	if evts != nil && !r.agents.transferring() {
		evts.Emit(AgentInfo(name, agentModelLabel(ctx, next), next.Description(), next.WelcomeMessage()))
	}
}

// stopRouting reports a routing stop to the user and classifies the stream exit.
// Budget exhaustion and cancellation take precedence: they are terminal, not hook failures.
func (r *LocalRuntime) stopRouting(ctx context.Context, sess *session.Session, a *agent.Agent, stop *routeStop, events EventSink) string {
	switch {
	case ctx.Err() != nil:
		return turnEndReasonCanceled
	case r.enforceBudget(ctx, sess, a, events) == iterationStop:
		return turnEndReasonBudgetExceeded
	case stop.hookBlocked:
		r.emitHookDrivenShutdown(ctx, a, sess, stop.message, events)
		return turnEndReasonHookBlocked
	}
	r.emitError(ctx, sess, ErrorCodeRoutingFailed, stop.message, events)
	r.notifyError(ctx, a, sess.ID, stop.message)
	return turnEndReasonError
}

// routingDefaultAgent returns the agent's configured fallback route.
func (r *LocalRuntime) routingDefaultAgent(agentName string) string {
	a, err := r.team.Agent(agentName)
	if err != nil {
		return ""
	}
	return a.Routing().DefaultAgent
}

// AgentRouteEvent reports a routing transition without the task text.
type AgentRouteEvent struct {
	AgentContext

	Type         string `json:"type"`
	SessionID    string `json:"session_id"`
	InvocationID string `json:"invocation_id"`
	StepID       string `json:"step_id"`
	// Phase is before_agent_run, after_agent_complete, or force_handoff.
	Phase     string `json:"phase"`
	FromAgent string `json:"from_agent"`
	ToAgent   string `json:"to_agent"`
	// Evaluator fields are empty for command selectors and forced handoffs.
	Evaluator      string   `json:"evaluator,omitempty"`
	Selected       string   `json:"selected,omitempty"`
	Probability    *float64 `json:"probability,omitempty"`
	Model          string   `json:"model,omitempty"`
	FallbackReason string   `json:"fallback_reason,omitempty"`
}

func (e *AgentRouteEvent) GetSessionID() string { return e.SessionID }

// RoutingDecisionEvent reports a persisted control decision, including those
// that left the active agent unchanged.
type RoutingDecisionEvent struct {
	AgentContext

	Type      string                   `json:"type"`
	SessionID string                   `json:"session_id"`
	Decision  *session.RoutingDecision `json:"decision"`
}

func (e *RoutingDecisionEvent) GetSessionID() string { return e.SessionID }
