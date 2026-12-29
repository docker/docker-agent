package runtime

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/attachment"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/evaluator"
	"github.com/docker/docker-agent/pkg/hooks"
	"github.com/docker/docker-agent/pkg/hooks/builtins"
	"github.com/docker/docker-agent/pkg/model/provider"
	sessionprompt "github.com/docker/docker-agent/pkg/prompt"
	"github.com/docker/docker-agent/pkg/promptfiles"
	"github.com/docker/docker-agent/pkg/runtime/toolexec"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/team"
	"github.com/docker/docker-agent/pkg/tools"
	"github.com/docker/docker-agent/pkg/userconfig"
)

// hookRunner owns hook registry setup, auto-injector registration, per-agent
// executor construction, and lifecycle hook dispatch for a [LocalRuntime].
// Its zero value is safe to dispatch against (all lookups miss and no-op).
type hookRunner struct {
	team       *team.Team
	workingDir string
	env        []string

	// registry is the runtime-private hooks.Registry used to build every
	// Executor. Carries builtins from [builtins.RegisterRuntime] plus
	// runtime-owned ones (e.g. cache_response), registered once during
	// [NewLocalRuntime].
	registry *hooks.Registry

	// autoInjectors run on every per-agent hook config during
	// [hookRunner.buildExecutors]. Set via [WithAutoInjector].
	autoInjectors []builtins.AutoInjector

	// execByAgent holds the per-agent [hooks.Executor], keyed by agent name.
	// Built once in [hookRunner.buildExecutors] and read-only afterwards.
	execByAgent map[string]*hooks.Executor

	skipsResponseCache func(*session.Session) bool
}

// initRegistry configures the runtime-private hooks registry, layering
// runtime-owned builtins and hook factories onto any embedder-supplied
// registry (from [WithHooksRegistry]).
func (h *hookRunner) initRegistry(
	t *team.Team,
	providerRegistry *provider.Registry,
	routingDefaultAgent func(string) string,
	cacheResponse hooks.BuiltinFunc,
	skipsResponseCache func(*session.Session) bool,
) error {
	h.team = t
	h.skipsResponseCache = skipsResponseCache

	if h.registry == nil {
		h.registry = hooks.NewRegistry()
	}
	if err := builtins.RegisterRuntime(h.registry); err != nil {
		return fmt.Errorf("register builtin hooks: %w", err)
	}
	RegisterModelHook(h.registry, providerRegistry)
	h.registry.Register(hooks.HookTypeEvaluator, hooks.NewEvaluatorFactory(func(agentName, name string) (evaluator.Evaluator, bool) {
		a, err := h.team.Agent(agentName)
		if err != nil {
			return nil, false
		}
		var client evaluator.Evaluator
		var ok bool
		if a.HasEvaluatorScope() {
			client, ok = a.Evaluator(name)
		} else {
			client, ok = h.team.Evaluator(name)
		}
		if !ok || client == nil {
			return nil, false
		}
		return &accountedEvaluator{client: client, name: name}, true
	}, hooks.WithRoutingDefaults(routingDefaultAgent)))

	// cache_response is registered here (not in pkg/hooks/builtins)
	// because it needs to capture the runtime to resolve the agent
	// referenced by Input.AgentName.
	if err := h.registry.RegisterBuiltin(BuiltinCacheResponse, cacheResponse); err != nil {
		return fmt.Errorf("register %q builtin: %w", BuiltinCacheResponse, err)
	}
	return nil
}

// buildExecutors builds a [hooks.Executor] for every agent in the
// team. Every agent receives the always-on limit_large_tool_results
// tool_response_transform hook; user-configured hooks, agent-flag builtins,
// [builtins.AutoInjector]s, and response-cache hooks are layered onto that
// base configuration.
//
// Called once from [NewLocalRuntime] after workingDir, env and
// registry are finalized; the resulting map is read-only for
// the lifetime of the runtime, so per-dispatch lookups don't need to
// lock.
func (h *hookRunner) buildExecutors() {
	if h.team == nil {
		return
	}
	h.execByAgent = make(map[string]*hooks.Executor)
	for _, name := range h.team.AgentNames() {
		a, err := h.team.Agent(name)
		if err != nil {
			continue
		}
		// Workspace agents share source configuration; only mutate a runtime-local copy.
		cfg := builtins.ApplyAgentDefaults(a.Hooks().Clone(), builtins.AgentDefaults{
			AddDate:             a.AddDate(),
			AddEnvironmentInfo:  a.AddEnvironmentInfo(),
			AddPromptFiles:      slices.Clone(a.AddPromptFiles()),
			AddPromptFilesDepth: a.AddPromptFilesDepth(),
			RedactSecrets:       a.RedactSecrets(),
		})
		cfg = applyAutoInjectors(cfg, h.autoInjectors)
		cfg = applyCacheDefault(cfg, a)
		cfg = builtins.GuardPromptFiles(cfg)
		if cfg == nil {
			continue
		}
		builtins.WarnIfSaferShellConfigured(cfg)
		h.execByAgent[name] = hooks.NewExecutorWithRegistry(cfg, h.workingDir, h.env, h.registry)
	}
}

// applyAutoInjectors runs each AutoInjector against cfg, allocating a
// fresh Config when needed so a previously-empty agent picks up the
// injector's hooks. Returns nil iff cfg ends up empty after every
// injector has run, mirroring [builtins.ApplyAgentDefaults].
func applyAutoInjectors(cfg *hooks.Config, injectors []builtins.AutoInjector) *hooks.Config {
	if len(injectors) == 0 {
		return cfg
	}
	if cfg == nil {
		cfg = &hooks.Config{}
	}
	for _, inj := range injectors {
		if inj != nil {
			inj.AutoInject(cfg)
		}
	}
	if cfg.IsEmpty() {
		return nil
	}
	return cfg
}

// exec returns the pre-built [hooks.Executor] for a, or nil for a
// nil or unknown agent (see [hookRunner.buildExecutors]).
func (h *hookRunner) exec(a *agent.Agent) *hooks.Executor {
	if a == nil {
		return nil
	}
	return h.execByAgent[a.Name()]
}

// dispatch is the common dispatch path shared by every hook
// callsite: resolve the pre-built executor, dispatch, and emit any
// [hooks.Result.SystemMessage] as a Warning event. Errors are logged at warn
// level; for blockable events they become a deny Result (fail-closed),
// otherwise nil. Not-configured, no-agent and unknown-agent cases also
// return nil.
//
// events may be nil for fire-and-forget callsites (notification,
// on_error, on_max_iterations, ...) where there's no Warning channel
// to emit on; the SystemMessage is then dropped by design rather than
// silently logged, since those events are themselves the user-facing
// notification mechanism.
func (h *hookRunner) dispatch(
	ctx context.Context,
	a *agent.Agent,
	event hooks.EventType,
	input *hooks.Input,
	events EventSink,
) *hooks.Result {
	exec := h.exec(a)
	if exec == nil || !exec.Has(event) {
		return nil
	}

	// Auto-fill AgentName for events whose Input builder omits it (tool
	// events via toolexec.NewHooksInput), mirroring Cwd auto-fill in
	// Executor.Dispatch. Caller-set values win.
	if input != nil && input.AgentName == "" {
		input.AgentName = a.Name()
	}

	started := time.Now()
	if events != nil {
		events.Emit(HookStarted(event, input.SessionID, a.Name()))
	}
	result, err := exec.Dispatch(ctx, event, input)
	if events != nil {
		events.Emit(HookFinished(event, input.SessionID, result, err, time.Since(started), a.Name()))
	}
	if err != nil {
		slog.WarnContext(ctx, "Hook execution failed", "event", event, "agent", a.Name(), "error", err)
		if hooks.EventContract(event).CanBlock {
			return &hooks.Result{ExitCode: -1, Message: err.Error()}
		}
		return nil
	}

	if events != nil && result.SystemMessage != "" {
		events.Emit(Warning(result.SystemMessage, a.Name()))
	}
	return result
}

// sessionStart fires session_start once at the top of RunStream.
// Its context is fed into the cache-stable instruction snapshot rather than
// appended to the visible transcript.
func (h *hookRunner) sessionStart(ctx context.Context, sess *session.Session, a *agent.Agent, events EventSink) instructionObservation {
	return observeInstructions(h.dispatch(ctx, a, hooks.EventSessionStart, &hooks.Input{
		SessionID: sess.ID,
		Source:    "startup",
	}, events), h.hasPromptFileGuard(a))
}

// turnStart fires turn_start before each model call. Recomputing
// its context each turn lets the instruction layer detect date and prompt-file
// changes without mutating the initial system prefix.
func (h *hookRunner) turnStart(ctx context.Context, sess *session.Session, a *agent.Agent, events EventSink) instructionObservation {
	return observeInstructions(h.dispatch(ctx, a, hooks.EventTurnStart, &hooks.Input{
		SessionID: sess.ID,
	}, events), h.hasPromptFileGuard(a))
}

// Reason values reported in [hooks.Input.Reason] when [hooks.EventTurnEnd]
// fires. The same values (including the exported ones below, plus
// hook_blocked/loop_detected/budget_exceeded) are also reported verbatim in
// [StreamStoppedEvent.Reason] — loop.go passes its turnEndReason*
// classification straight through to StreamStopped. The runtime guarantees
// that turn_end runs once per turn that fired turn_start, no matter how the
// turn exited; the reason classifies which exit path the runtime took.
const (
	// TurnEndReasonNormal — the model finished the turn cleanly and the
	// run loop is about to break out (no further iterations).
	TurnEndReasonNormal = "normal"
	// TurnEndReasonError — the turn failed: a model-call error (including
	// when handleStreamError recovers via overflow compaction and retries),
	// a rejected routing decision, a structured-output failure, or a
	// harness error.
	TurnEndReasonError = "error"
	// TurnEndReasonCanceled — the turn ended because the stream context
	// was cancelled (e.g. user Ctrl+C). The deferred guard also maps a
	// still-"normal" exit to canceled when ctx is done; a cancelled model
	// call may report "error" instead.
	TurnEndReasonCanceled = "canceled"
	// TurnEndReasonClientToolCalls — the model called client-executed
	// tools ([session.Session.ClientTools]): the run stops, leaving their
	// calls for the client application to answer in a later run.
	TurnEndReasonClientToolCalls = "client_tool_calls"
)

// The remaining turnEndReason values below also end up in
// StreamStoppedEvent.Reason via loop.go's streamReason/ls.exitReason
// plumbing, same as the exported trio above. They stay unexported because
// nothing outside pkg/runtime constructs one of these values directly —
// consumers (e.g. the TUI's isSuccessfulStop) only ever compare against the
// string, never need to produce it.
const (
	// turnEndReasonNormal aliases [TurnEndReasonNormal] to avoid churning
	// the call sites below.
	turnEndReasonNormal = TurnEndReasonNormal
	// turnEndReasonContinue — the turn finished cleanly and the loop is
	// about to start a new iteration (e.g. after tool calls, or after a
	// stop with a queued follow-up).
	turnEndReasonContinue = "continue"
	// turnEndReasonSteered — the turn finished and was followed by
	// drained steered messages, prompting a new iteration.
	turnEndReasonSteered = "steered"
	// turnEndReasonError aliases [TurnEndReasonError].
	turnEndReasonError = TurnEndReasonError
	// turnEndReasonCanceled aliases [TurnEndReasonCanceled].
	turnEndReasonCanceled = TurnEndReasonCanceled
	// turnEndReasonHookBlocked — a blocking hook (e.g. before_llm_call or
	// post_tool_use) signalled run termination via a deny verdict.
	turnEndReasonHookBlocked = "hook_blocked"
	// turnEndReasonLoopDetected — the consecutive-tool-call loop
	// detector terminated the turn.
	turnEndReasonLoopDetected = "loop_detected"
	// turnEndReasonForceHandoff — the turn finished cleanly and the
	// runtime routed the conversation to the agent's configured
	// force_handoff target, prompting a new iteration.
	turnEndReasonForceHandoff = "force_handoff"
	// turnEndReasonBudgetExceeded — the run crossed a configured
	// budget ceiling (max_cost / max_tokens / max_time) and was
	// stopped. Distinct from "normal" so a budget-killed run is
	// distinguishable from a completed one in downstream analytics.
	turnEndReasonBudgetExceeded = "budget_exceeded"
)

// turnEnd fires turn_end once per turn — symmetric to
// turn_start. Observational; the result is discarded. Reason is one
// of the turnEndReason* constants above and is reported via
// [hooks.Input.Reason] so handlers can branch on the exit path.
func (h *hookRunner) turnEnd(ctx context.Context, sess *session.Session, a *agent.Agent, reason string, events EventSink) {
	h.dispatch(ctx, a, hooks.EventTurnEnd, &hooks.Input{
		SessionID: sess.ID,
		AgentName: a.Name(),
		Reason:    reason,
	}, events)
}

// contextMessages converts a context-providing hook's AdditionalContext
// into a one-element transient system-message slice ready to thread
// through [sessionprompt.Messages]. Returns nil for empty results
// so callers can pass it straight to [slices.Concat] without a guard.
func contextMessages(result *hooks.Result) []chat.Message {
	if result == nil || result.AdditionalContext == "" {
		return nil
	}
	return []chat.Message{{
		Role:    chat.MessageRoleSystem,
		Content: result.AdditionalContext,
	}}
}

type instructionObservation struct {
	messages []chat.Message
	sources  []session.InstructionSource
}

func (o instructionObservation) legacyMessages() []chat.Message {
	messages := slices.Clone(o.messages)
	for _, source := range o.sources {
		if !source.Available || source.Removed || source.SetMarker || strings.TrimSpace(source.Content) == "" {
			continue
		}
		messages = append(messages, chat.Message{Role: chat.MessageRoleSystem, Content: source.Content})
	}
	return messages
}

func observeInstructions(result *hooks.Result, promptFileGuard bool) instructionObservation {
	observation := instructionObservation{messages: contextMessages(result)}
	if result == nil {
		return observation
	}
	for _, failed := range result.FailedHooks {
		if promptFileGuard && failed.Type == hooks.HookTypeBuiltin && failed.Command == builtins.AddPromptFiles {
			observation.sources = append(observation.sources, session.InstructionSource{Group: promptfiles.InstructionGroup, SetMarker: true})
		}
	}
	for _, source := range result.InstructionContext {
		observation.sources = append(observation.sources, session.InstructionSource{
			Key:            source.Key,
			Path:           source.Path,
			Group:          source.Group,
			Label:          source.Label,
			Content:        source.Content,
			ChangedContent: source.ChangedContent,
			RemovedContent: source.RemovedContent,
			Removed:        source.Removed,
			Available:      !source.Unavailable,
			CompleteGroup:  source.CompleteGroup,
			SetMarker:      source.SetMarker,
		})
	}
	return observation
}

func instructionSources(sessionStart, userPrompt []chat.Message, turnStart instructionObservation, additional ...session.InstructionSource) []session.InstructionSource {
	sources := []session.InstructionSource{
		instructionSource("hooks/session-start", "environment context", sessionStart),
		instructionSource("hooks/user-prompt", "user-request context", userPrompt),
		instructionSource("hooks/turn-start", "dynamic context", turnStart.messages),
	}
	sources = append(sources, additional...)
	return append(sources, turnStart.sources...)
}

func (r *LocalRuntime) messagesWithDynamicContext(
	ctx context.Context,
	sess *session.Session,
	a *agent.Agent,
	sources []session.InstructionSource,
	legacyExtras []chat.Message,
) ([]chat.Message, error) {
	stable := userconfig.Get().CacheStablePromptsEnabled()
	if err := r.hooks.checkPromptFiles(ctx, sess, a, sources, stable); err != nil {
		return nil, err
	}
	if !stable {
		if sess.ClearInstructionContext() {
			if err := r.sessionStore.UpdateSession(ctx, sess); err != nil {
				slog.WarnContext(ctx, "Failed to clear instruction context", "session_id", sess.ID, "error", err)
			}
		}
		return sessionprompt.Messages(sess, a, sessionprompt.WithoutInstructionContext(), sessionprompt.WithExtraSystemMessages(legacyExtras...)), nil
	}
	if sess.PrepareInstructionContext(sources) {
		if err := r.sessionStore.UpdateSession(ctx, sess); err != nil {
			slog.WarnContext(ctx, "Failed to persist instruction context", "session_id", sess.ID, "error", err)
		}
	}
	return sessionprompt.Messages(sess, a), nil
}

func instructionSource(key, label string, messages []chat.Message) session.InstructionSource {
	contents := make([]string, 0, len(messages))
	for _, message := range messages {
		if strings.TrimSpace(message.Content) != "" {
			contents = append(contents, message.Content)
		}
	}
	content := strings.Join(contents, "\n")
	return session.InstructionSource{
		Key:       key,
		Label:     label,
		Content:   content,
		Removed:   content == "",
		Available: true,
	}
}

// sessionEnd fires session_end when the run loop exits.
func (h *hookRunner) sessionEnd(ctx context.Context, sess *session.Session, a *agent.Agent) {
	h.dispatch(ctx, a, hooks.EventSessionEnd, &hooks.Input{
		SessionID: sess.ID,
		Reason:    "stream_ended",
	}, nil)
}

// stop fires stop hooks when the model finishes responding,
// passing the final response content as stop_response. SystemMessage is
// surfaced as a Warning by [hookRunner.dispatch]. AgentName + LastUserMessage
// are populated so builtins like cache_response can key on the user's
// question and resolve the agent through the runtime closure.
func (h *hookRunner) stop(ctx context.Context, sess *session.Session, a *agent.Agent, responseContent string, events EventSink) {
	if a == nil {
		return
	}
	if a.Cache() != nil {
		bypass := h.skipsResponseCache != nil && h.skipsResponseCache(sess)
		ctx = context.WithValue(ctx, responseCacheBypassKey{}, bypass)
	}
	h.dispatch(ctx, a, hooks.EventStop, &hooks.Input{
		SessionID:       sess.ID,
		AgentName:       a.Name(),
		StopResponse:    responseContent,
		LastUserMessage: sess.GetLastUserMessageContent(),
	}, events)
}

// notifyError fires both notification(level=error) and on_error in one
// call. They're always emitted together (an error is always also a
// user-facing notification), so collapsing them into one call expresses
// intent more directly than firing two events at every callsite.
func (h *hookRunner) notifyError(ctx context.Context, a *agent.Agent, sessionID, message string) {
	h.notify(ctx, a, hooks.EventNotification, sessionID, "error", message)
	h.notify(ctx, a, hooks.EventOnError, sessionID, "error", message)
}

// notifyMaxIterations fires both notification(level=warning) and
// on_max_iterations. Same rationale as [hookRunner.notifyError]: the two are
// always emitted together when the iteration limit is reached.
func (h *hookRunner) notifyMaxIterations(ctx context.Context, a *agent.Agent, sessionID, message string) {
	h.notify(ctx, a, hooks.EventNotification, sessionID, "warning", message)
	h.notify(ctx, a, hooks.EventOnMaxIterations, sessionID, "warning", message)
}

// notifyBudgetExceeded fires notification(level=warning) when a run is
// stopped by its budget. It deliberately reuses the generic notification
// event rather than introducing a dedicated on_budget_exceeded: the
// budget_exceeded runtime event already carries the structured payload
// (limit, used, max) that an audit consumer wants, so a second hook
// surface would duplicate it for no gain. A dedicated event is easy to
// add later if hook authors ask to match on it specifically.
func (h *hookRunner) notifyBudgetExceeded(ctx context.Context, a *agent.Agent, sessionID, message string) {
	h.notify(ctx, a, hooks.EventNotification, sessionID, "warning", message)
}

// notify is the shared dispatch path for the (level, message)-shaped
// hook events: notification, on_error, on_max_iterations. They all
// take the same Input fields and are observational (no Result is
// honored), so a single helper covers them all.
func (h *hookRunner) notify(ctx context.Context, a *agent.Agent, event hooks.EventType, sessionID, level, message string) {
	h.dispatch(ctx, a, event, &hooks.Input{
		SessionID:           sessionID,
		NotificationLevel:   level,
		NotificationMessage: message,
	}, nil)
}

// Agent-switch kinds passed via [hooks.Input.AgentSwitchKind] to
// describe what kind of transition triggered the on_agent_switch
// event. Constants instead of literals so the hook contract is
// discoverable from the runtime side and a typo trips a compile
// error.
const (
	agentSwitchKindTransferTask       = "transfer_task"
	agentSwitchKindTransferTaskReturn = "transfer_task_return"
	agentSwitchKindHandoff            = "handoff"
	agentSwitchKindForceHandoff       = "force_handoff"
)

// onAgentSwitch fires on_agent_switch when the runtime
// changes the active agent. Observational; failures are logged. The
// hook runs alongside the existing [AgentSwitching] event, so users
// who already consume that event see no behaviour change.
//
// The previous agent's model-endpoint snapshot is built only when at
// least one hook is configured for this event so audit-free
// deployments don't pay the team-lookup + per-model allocation on
// every agent switch (matches the cheap-when-unused property of the
// other hook callsites).
func (h *hookRunner) onAgentSwitch(ctx context.Context, a *agent.Agent, sessionID, fromAgent, toAgent, kind string) {
	exec := h.exec(a)
	if exec == nil || !exec.Has(hooks.EventOnAgentSwitch) {
		return
	}
	h.dispatch(ctx, a, hooks.EventOnAgentSwitch, &hooks.Input{
		SessionID:       sessionID,
		FromAgent:       fromAgent,
		ToAgent:         toAgent,
		AgentSwitchKind: kind,
		FromAgentModels: h.fromAgentModels(fromAgent),
	}, nil)
}

// fromAgentModels snapshots the previous agent's configured model
// endpoints into the wire-friendly [hooks.ModelEndpoint] form. Hooks
// that act on the previous agent's models (e.g. the stock `unload`
// builtin) read this slice instead of poking at the runtime, so the
// hook payload stays self-contained.
//
// Returns nil when there is no previous agent or the lookup fails so
// the JSON wire payload omits the field via `omitempty`.
func (h *hookRunner) fromAgentModels(fromAgent string) []hooks.ModelEndpoint {
	if fromAgent == "" || h.team == nil {
		return nil
	}
	from, err := h.team.Agent(fromAgent)
	if err != nil {
		slog.Debug("on_agent_switch: from-agent lookup failed",
			"agent", fromAgent, "error", err)
		return nil
	}
	configured := from.ConfiguredModels()
	out := make([]hooks.ModelEndpoint, 0, len(configured))
	for _, p := range configured {
		cfg := p.BaseConfig()
		out = append(out, hooks.ModelEndpoint{
			Provider:  cfg.ModelConfig.Provider,
			Model:     cfg.ModelConfig.Model,
			BaseURL:   cfg.BaseURL,
			UnloadAPI: cfg.ModelConfig.UnloadAPI(),
		})
	}
	return out
}

// onSessionResume fires on_session_resume when the user
// explicitly approves continuation past the configured
// max_iterations limit. Observational; failures are logged. The hook
// runs alongside the existing event-channel signalling so audit /
// quota / alerting pipelines can react without subscribing to the
// per-session channel.
func (h *hookRunner) onSessionResume(ctx context.Context, a *agent.Agent, sessionID string, prevMax, newMax int) {
	h.dispatch(ctx, a, hooks.EventOnSessionResume, &hooks.Input{
		SessionID:             sessionID,
		PreviousMaxIterations: prevMax,
		NewMaxIterations:      newMax,
	}, nil)
}

// Verdicts and sources for [hooks.EventOnToolApprovalDecision]. Constants
// instead of literals so the contract between executeWithApproval and
// the hook protocol is discoverable from the runtime side and a typo
// trips a compile error.
const (
	ApprovalDecisionAllow    = "allow"
	ApprovalDecisionDeny     = "deny"
	ApprovalDecisionCanceled = "canceled"

	ApprovalSourceYolo                    = "yolo"
	ApprovalSourceSessionPermissionsAllow = "session_permissions_allow"
	ApprovalSourceSessionPermissionsDeny  = "session_permissions_deny"
	ApprovalSourceTeamPermissionsAllow    = "team_permissions_allow"
	ApprovalSourceTeamPermissionsDeny     = "team_permissions_deny"
	ApprovalSourcePreToolUseHookAllow     = "pre_tool_use_hook_allow"
	ApprovalSourcePreToolUseHookDeny      = "pre_tool_use_hook_deny"
	ApprovalSourceToolInputTransformDeny  = toolexec.ApprovalSourceToolInputTransformDeny
	ApprovalSourceToolGuardDeny           = toolexec.ApprovalSourceToolGuardDeny
	ApprovalSourceReadOnlyHint            = "readonly_hint"
	ApprovalSourceModeBalanced            = "mode_balanced"
	ApprovalSourceModeRestricted          = "mode_restricted"
	ApprovalSourceModeStrict              = "mode_strict"
	ApprovalSourceModeLegacy              = "mode_legacy"
	ApprovalSourceUserApproved            = "user_approved"
	ApprovalSourceUserApprovedBalanced    = "user_approved_balanced"
	ApprovalSourceUserApprovedAutonomous  = "user_approved_autonomous"
	ApprovalSourceUserApprovedTool        = "user_approved_tool"
	ApprovalSourceUserRejected            = "user_rejected"
	ApprovalSourceContextCanceled         = "context_canceled"
)

// onToolApprovalDecision fires on_tool_approval_decision
// after the runtime's approval chain has resolved a verdict for a
// tool call. Fired once per call from each return path of
// [executeWithApproval], so a single hook gets one record per tool
// call regardless of which step decided.
func (h *hookRunner) onToolApprovalDecision(
	ctx context.Context,
	sess *session.Session,
	a *agent.Agent,
	toolCall tools.ToolCall,
	decision, source, safetyLabel string,
) {
	input := toolexec.NewHooksInput(sess, toolCall)
	input.ApprovalDecision = decision
	input.ApprovalSource = source
	input.SafetyLabel = safetyLabel
	h.dispatch(ctx, a, hooks.EventOnToolApprovalDecision, input, nil)
}

// beforeLLMCall fires before_llm_call just before each
// model call. A terminating verdict (decision="block" / continue=false
// / exit 2) stops the run loop — see [hooks.EventBeforeLLMCall] for
// the contract. Hooks that just want to contribute system messages
// should target turn_start instead.
//
// modelID and iteration are surfaced verbatim via
// [hooks.Input.ModelID] / [hooks.Input.Iteration] so handlers (notably
// the max_iterations builtin) don't have to recompute them — the
// loop's resolved values reflect per-tool overrides and alloy-mode
// selection that an Agent.Model() lookup would miss.
//
// messages is the conversation snapshot the runtime is about to send
// to the model. Hooks may return a rewrite via
// [hooks.HookSpecificOutput.UpdatedMessages] (e.g. the redact_secrets
// builtin scrubbing outbound chat content); the rewrite is returned
// in the third tuple value when present, nil otherwise. Callers must
// swap the rewrite in BEFORE the model call so the LLM never sees the
// original content.
func (h *hookRunner) beforeLLMCall(
	ctx context.Context,
	sess *session.Session,
	a *agent.Agent,
	modelID string,
	iteration int,
	messages []chat.Message,
) (stop bool, message string, rewritten []chat.Message) {
	exec := h.exec(a)
	if exec == nil || !exec.Has(hooks.EventBeforeLLMCall) {
		return false, "", nil
	}
	// Only carry the conversation snapshot when at least one hook is
	// actually wired — dispatch short-circuits before then, but the
	// JSON-encoded copy of `messages` would still be paid here.
	result := h.dispatch(ctx, a, hooks.EventBeforeLLMCall, &hooks.Input{
		SessionID: sess.ID,
		AgentName: a.Name(),
		ModelID:   modelID,
		Iteration: iteration,
		Messages:  messages,
	}, nil)
	if result == nil {
		return false, "", nil
	}
	if !result.Allowed {
		return true, result.Message, nil
	}
	return false, "", result.UpdatedMessages
}

// afterLLMCall fires after_llm_call after a successful
// model call, before the response is recorded into the session and
// tool calls are dispatched. The assistant text content is passed via
// stop_response (matching the stop event), so handlers can reuse the
// same parsing logic. The per-turn token usage and computed USD cost
// are forwarded via [hooks.Input.Usage] and [hooks.Input.Cost] so
// sidecar cost ledgers can record per-call spend from the payload
// alone. cost is a *float64 so an unpriced model (nil) is distinct on
// the wire from a priced free call (a pointer to 0); the caller owns
// that distinction. Failed model calls fire on_error instead and skip
// this event.
func (h *hookRunner) afterLLMCall(ctx context.Context, sess *session.Session, a *agent.Agent, modelID, responseContent string, usage *chat.Usage, cost *float64) {
	h.dispatch(ctx, a, hooks.EventAfterLLMCall, &hooks.Input{
		SessionID:       sess.ID,
		AgentName:       a.Name(),
		ModelID:         modelID,
		StopResponse:    responseContent,
		LastUserMessage: sess.GetLastUserMessageContent(),
		Usage:           usage,
		Cost:            cost,
	}, nil)
}

// onUserInput fires on_user_input when the runtime is about
// to wait for the user (tool confirmation, elicitation, max iterations,
// stream stopped). The agent is passed explicitly so callsites that
// already resolved the session's agent (pinned sessions included)
// attribute the event to that agent; paths without an agent handle
// (like the elicitation handler) fall back to CurrentAgent at the
// callsite. A nil agent is a no-op.
func (h *hookRunner) onUserInput(ctx context.Context, a *agent.Agent, sessionID, logContext string) {
	if a == nil {
		return
	}
	slog.DebugContext(ctx, "Executing on-user-input hooks", "context", logContext)
	h.dispatch(ctx, a, hooks.EventOnUserInput, &hooks.Input{
		SessionID: sessionID,
	}, nil)
}

// beforeCompaction fires before a session compaction. The
// hook may veto the compaction (Decision: "block") or supply a custom
// summary string via [hooks.HookSpecificOutput.Summary] to skip the
// LLM-based summarization. The Result is returned verbatim so the
// caller (doCompact) can act on Allowed and Summary.
//
// Returns nil when no hook is configured for this event so the caller
// can use a single nil check to mean "nothing to do, fall through to
// the default LLM-based path".
func (h *hookRunner) beforeCompaction(
	ctx context.Context,
	sess *session.Session,
	a *agent.Agent,
	reason string,
	contextLimit int64,
	events EventSink,
) *hooks.Result {
	inputTokens, outputTokens := sess.Usage()
	return h.dispatch(ctx, a, hooks.EventBeforeCompaction, &hooks.Input{
		SessionID:        sess.ID,
		InputTokens:      inputTokens,
		OutputTokens:     outputTokens,
		ContextLimit:     contextLimit,
		CompactionReason: reason,
	}, events)
}

// afterCompaction fires after a successful compaction has
// applied a summary to the session. Purely observational — the result
// is discarded.
//
// The Input carries the *pre-compaction* token counts (what was
// summarized), not the new ones, so handlers can naturally express
// "compacted from X to Y". The post-compaction counts are reflected
// in the next [NewTokenUsageEvent] the runtime emits.
func (h *hookRunner) afterCompaction(
	ctx context.Context,
	sess *session.Session,
	a *agent.Agent,
	reason string,
	contextLimit int64,
	preInputTokens, preOutputTokens int64,
	summary string,
	events EventSink,
) {
	h.dispatch(ctx, a, hooks.EventAfterCompaction, &hooks.Input{
		SessionID:        sess.ID,
		InputTokens:      preInputTokens,
		OutputTokens:     preOutputTokens,
		ContextLimit:     contextLimit,
		CompactionReason: reason,
		Summary:          summary,
	}, events)
}

// promptText returns the user text of a message as the model reads it: a
// message with parts reaches it through them only, text documents included.
// attached reports whether it holds document text.
func promptText(content string, parts []chat.MessagePart) (text string, attached bool) {
	if len(parts) == 0 {
		return content, false
	}
	var texts []string
	if !slices.ContainsFunc(parts, func(p chat.MessagePart) bool { return p.Type == chat.MessagePartTypeText }) && content != "" {
		texts = append(texts, content)
	}
	for _, p := range parts {
		switch {
		case p.Type == chat.MessagePartTypeText:
			texts = append(texts, p.Text)
		case p.Type == chat.MessagePartTypeDocument && p.Document != nil && p.Document.Source.InlineText != "":
			texts = append(texts, p.Document.Source.InlineText)
			attached = true
		}
	}
	return strings.Join(texts, "\n"), attached
}

// promptHookContext marks ctx when the hook input holds document text, so a
// model hook rendering it keeps it out of the provider's request log.
func promptHookContext(ctx context.Context, attached bool) context.Context {
	if attached {
		return attachment.WithPlainText(ctx)
	}
	return ctx
}

// userPromptSubmit fires user_prompt_submit once per user
// message, after the prompt has been added to the session and before
// the first model call of the turn. A terminating verdict
// (decision="block" / continue=false / exit 2) stops the run loop;
// AdditionalContext is returned as a transient system message that
// callers splice into the conversation for that turn only.
func (h *hookRunner) userPromptSubmit(ctx context.Context, sess *session.Session, a *agent.Agent, prompt string, events EventSink) (stop bool, message string, contextMsgs []chat.Message) {
	result := h.dispatch(ctx, a, hooks.EventUserPromptSubmit, &hooks.Input{
		SessionID: sess.ID,
		Prompt:    prompt,
	}, events)
	return submissionResult(result)
}

// userSteeringMessagesSubmit fires
// user_steering_messages_submit each time the runtime drains the
// steering queue and appends the queued user messages to the session.
// It is the steering-queue analogue of user_prompt_submit: the drained
// messages are passed in SteeringMessages, a terminating verdict
// (decision="block" / continue=false / exit 2) stops the run loop, and
// AdditionalContext is returned as a transient system message that the
// caller threads into the steered turn only — never persisted.
func (h *hookRunner) userSteeringMessagesSubmit(ctx context.Context, sess *session.Session, a *agent.Agent, steeringMessages []string, events EventSink) (stop bool, message string, contextMsgs []chat.Message) {
	result := h.dispatch(ctx, a, hooks.EventUserSteeringMessagesSubmit, &hooks.Input{
		SessionID:        sess.ID,
		SteeringMessages: steeringMessages,
	}, events)
	return submissionResult(result)
}

// userFollowupSubmit fires user_followup_submit each time
// the runtime dequeues a follow-up message at the end of a turn and
// starts a fresh turn for it. Follow-ups are user messages queued for
// end-of-turn processing (the FollowUp API / queue), distinct from
// mid-turn steering. It mirrors user_prompt_submit: the follow-up text
// is passed in Prompt, a terminating verdict (decision="block" /
// continue=false / exit 2) stops the run loop, and AdditionalContext is
// returned as a transient system message that the caller threads into
// the follow-up turn only — never persisted.
func (h *hookRunner) userFollowupSubmit(ctx context.Context, sess *session.Session, a *agent.Agent, prompt string, events EventSink) (stop bool, message string, contextMsgs []chat.Message) {
	result := h.dispatch(ctx, a, hooks.EventUserFollowupSubmit, &hooks.Input{
		SessionID: sess.ID,
		Prompt:    prompt,
	}, events)
	return submissionResult(result)
}

// preCompact fires pre_compact just before compaction.
// The trigger reason ("manual", "auto", "overflow", "tool_overflow")
// is reported in [hooks.Input.Source]. A terminating verdict skips
// compaction entirely; AdditionalContext is appended to the
// compaction prompt so handlers can steer the summary.
func (h *hookRunner) preCompact(ctx context.Context, sess *session.Session, a *agent.Agent, source string, events EventSink) (skip bool, message, additionalPrompt string) {
	result := h.dispatch(ctx, a, hooks.EventPreCompact, &hooks.Input{
		SessionID: sess.ID,
		Source:    source,
	}, events)
	if result == nil {
		return false, "", ""
	}
	if !result.Allowed {
		return true, result.Message, ""
	}
	return false, "", result.AdditionalContext
}

// subagentStop fires subagent_stop when a sub-agent
// (transferred task, background agent, skill sub-session) finishes.
// It always runs against the *parent* agent's executor: subagent_stop
// is by design observed by whoever spawned the sub-agent, so handlers
// configured on the parent see every child completion in one place
// without having to be replicated on each child.
func (h *hookRunner) subagentStop(ctx context.Context, parent, child *session.Session, parentAgent *agent.Agent, subAgentName, response string) {
	h.dispatch(ctx, parentAgent, hooks.EventSubagentStop, &hooks.Input{
		SessionID:       child.ID,
		ParentSessionID: parent.ID,
		AgentName:       subAgentName,
		StopResponse:    response,
	}, nil)
}

func submissionResult(result *hooks.Result) (stop bool, message string, contextMsgs []chat.Message) {
	if result == nil {
		return false, "", nil
	}
	if !result.Allowed {
		return true, result.Message, nil
	}
	return false, "", contextMessages(result)
}
