package runtime

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/runtime/inspection"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/telemetry/genai"
	"github.com/docker/docker-agent/pkg/tools"
	agenttool "github.com/docker/docker-agent/pkg/tools/builtin/agent"
	"github.com/docker/docker-agent/pkg/tools/builtin/handoff"
)

// delegationRunner owns agent delegation (transfer_task, handoff) and detached
// background agent execution (run_background_agent, derived background
// runtimes, isolated worktrees, recall handover, and background event dispatch)
// for a [LocalRuntime]. Its zero value is safe for struct-literal test
// runtimes.
type delegationRunner struct {
	rt *LocalRuntime

	// opts configured the runtime. A background agent's runtime is
	// configured with them too: see deriveBackground.
	opts []Opt
	// parent is the runtime a background runtime runs a task for. Live
	// sessions, background tasks, questions to the user and /pause are
	// its parent's.
	parent           *LocalRuntime
	parentRecallGen  uint64
	isolatedWorktree bool
	worktreePrompt   worktreePrompt
	worktreeRoot     string

	bgAgents *agenttool.Handler

	// onBackgroundEvent is called for events surfaced from detached
	// background work (e.g. background agent tasks). Protected by
	// backgroundEventMu because background tasks read it from their own
	// goroutines.
	backgroundEventMu              sync.RWMutex
	onBackgroundEvent              func(Event)
	onBackgroundContext            func(context.Context, Event)
	onBackgroundBudgetWarning      func(context.Context, *WarningEvent) bool
	onRetainedPOSTBudgetWarning    func(*WarningEvent) bool
	mirrorBackgroundBudgetWarnings bool

	recallRetries recallRetries
}

func (d *delegationRunner) init(rt *LocalRuntime, opts []Opt) {
	d.rt = rt
	d.opts = slices.Clone(opts)
	d.bgAgents = agenttool.NewHandler(d)
}

func (d *delegationRunner) registerTools(toolMap map[string]ToolHandlerFunc) {
	if d.bgAgents == nil {
		return
	}
	d.bgAgents.RegisterHandlers(func(name string, fn func(context.Context, *session.Session, tools.ToolCall) (*tools.ToolCallResult, error)) {
		toolMap[name] = func(ctx context.Context, sess *session.Session, tc tools.ToolCall, _ EventSink, _ tools.Runtime) (*tools.ToolCallResult, error) {
			return fn(ctx, sess, tc)
		}
	})
}

func (d *delegationRunner) close() {
	if d.ownsBackgroundTasks() && d.bgAgents != nil {
		d.bgAgents.StopAll()
	}
	d.recallRetries.close()
}

func (d *delegationRunner) isBackground() bool {
	return d.parent != nil
}

func (d *delegationRunner) hasActiveTasks() bool {
	return d.bgAgents != nil && d.bgAgents.HasActiveTasks()
}

func (d *delegationRunner) setEventHandler(handler func(Event)) {
	d.backgroundEventMu.Lock()
	defer d.backgroundEventMu.Unlock()
	d.onBackgroundEvent = handler
	d.onBackgroundContext = nil
}

func (d *delegationRunner) setContextualEventHandler(handler func(context.Context, Event)) {
	d.backgroundEventMu.Lock()
	defer d.backgroundEventMu.Unlock()
	d.onBackgroundContext = handler
	d.onBackgroundEvent = nil
}

func (d *delegationRunner) setBudgetWarningHandler(handler func(context.Context, *WarningEvent) bool) {
	d.backgroundEventMu.Lock()
	defer d.backgroundEventMu.Unlock()
	d.onBackgroundBudgetWarning = handler
}

func (d *delegationRunner) setRetainedPOSTBudgetWarningHandler(handler func(*WarningEvent) bool) {
	d.backgroundEventMu.Lock()
	defer d.backgroundEventMu.Unlock()
	d.onRetainedPOSTBudgetWarning = handler
}

func (d *delegationRunner) handoffPOSTBudgetWarning(warning *WarningEvent) bool {
	d.backgroundEventMu.RLock()
	handler := d.onRetainedPOSTBudgetWarning
	d.backgroundEventMu.RUnlock()
	return handler != nil && handler(warning)
}

func (d *delegationRunner) setBudgetWarningMirroring(enabled bool) {
	d.backgroundEventMu.Lock()
	defer d.backgroundEventMu.Unlock()
	d.mirrorBackgroundBudgetWarnings = enabled
}

func (d *delegationRunner) budgetWarningDelivery() (func(context.Context, *WarningEvent) bool, bool) {
	d.backgroundEventMu.RLock()
	defer d.backgroundEventMu.RUnlock()
	return d.onBackgroundBudgetWarning, d.mirrorBackgroundBudgetWarnings
}

// emitEvent forwards an event from detached background work to the
// registered handler, if any.
func (d *delegationRunner) emitEvent(ctx context.Context, event Event) {
	d.backgroundEventMu.RLock()
	handler := d.onBackgroundEvent
	contextual := d.onBackgroundContext
	d.backgroundEventMu.RUnlock()
	if contextual != nil {
		contextual(ctx, event)
		return
	}
	if handler != nil {
		handler(event)
	}
}

// Preserve accounting during cancellation drains, including nested children.
func (d *delegationRunner) forwardUsage(ctx context.Context, event Event) {
	switch event.(type) {
	case *TokenUsageEvent, *EvaluationUsageEvent:
		d.emitEvent(ctx, event)
	}
}

// agentNames returns the names of the given agents.
func agentNames(agents []*agent.Agent) []string {
	names := make([]string, len(agents))
	for i, a := range agents {
		names[i] = a.Name()
	}
	return names
}

// validateAgentInList checks that targetAgent appears in the given agent list.
// Returns a tool error result if not found, or nil if the target is valid.
// The action describes the attempted operation (e.g. "transfer task to"),
// and listDesc is a human-readable description of the list (e.g. "sub-agents list").
func validateAgentInList(currentAgent, targetAgent, action, listDesc string, agents []*agent.Agent) *tools.ToolCallResult {
	if slices.ContainsFunc(agents, func(a *agent.Agent) bool { return a.Name() == targetAgent }) {
		return nil
	}
	if names := agentNames(agents); len(names) > 0 {
		return tools.ResultError(fmt.Sprintf(
			"Agent %s cannot %s %s: target agent not in %s. Available agent IDs are: %s",
			currentAgent, action, targetAgent, listDesc, strings.Join(names, ", "),
		))
	}
	return tools.ResultError(fmt.Sprintf(
		"Agent %s cannot %s %s: target agent not in %s. No agents are configured in this list.",
		currentAgent, action, targetAgent, listDesc,
	))
}

// maxDelegationDepth caps the number of chained agent-delegation edges
// (transfer_task and run_background_agent) below a root session. The root
// agent delegating to its first child is depth 1; a delegation is allowed at
// exactly this depth and rejected beyond it. Handoffs and skill sub-sessions
// are not delegation edges and do not count. This is a fixed runtime guard
// against runaway recursion, not user configuration: legitimate teams stay
// well below it.
const maxDelegationDepth = 10

// validateDelegation guards one agent-delegation edge from caller to target
// against the parent session's recorded delegation lineage. On success it
// returns the child session's lineage (parent lineage plus caller, freshly
// allocated so concurrent fan-out from one parent never shares backing
// arrays). On a direct or indirect cycle, or when the chain would exceed
// maxDelegationDepth, it returns a non-empty actionable error message and
// the caller must not spawn the child session.
func validateDelegation(parent *session.Session, caller, target string) ([]string, string) {
	childLineage := append(parent.DelegationLineageSnapshot(), caller)
	if slices.Contains(childLineage, target) {
		path := strings.Join(append(slices.Clone(childLineage), target), " -> ")
		return nil, fmt.Sprintf(
			"delegation cycle detected: %s. Agent %s is already part of the active delegation chain; complete the task directly or delegate to a different agent.",
			path, target,
		)
	}
	if len(childLineage) > maxDelegationDepth {
		return nil, fmt.Sprintf(
			"delegation depth limit exceeded: agent %s is at delegation depth %d and delegating to %s would reach depth %d, exceeding the maximum of %d. Complete the task directly instead of delegating further.",
			caller, len(childLineage)-1, target, len(childLineage), maxDelegationDepth,
		)
	}
	return childLineage, ""
}

const delegationPathInstructions = "\n\nIf the task references files, treat any absolute paths in <task> as authoritative and use them as-is. If a referenced file is given by name only (e.g. \"foo.go\"), do not guess: search the workspace or ask the calling agent for the absolute path before reading or modifying the file."

// buildTaskSystemMessage constructs the system message for a delegated task.
// attachedFiles, when non-empty, lists absolute paths of files the user
// attached to the parent conversation; they are surfaced to the sub-agent so
// it can use them directly without scanning the workspace or guessing from a
// bare filename.
func buildTaskSystemMessage(task, expectedOutput string, attachedFiles []string) string {
	var b strings.Builder
	b.WriteString("You are a member of a team of agents. Your goal is to complete the following task:")
	fmt.Fprintf(&b, "\n\n<task>\n%s\n</task>", task)
	if expectedOutput != "" {
		fmt.Fprintf(&b, "\n\n<expected_output>\n%s\n</expected_output>", expectedOutput)
	}
	if len(attachedFiles) > 0 {
		b.WriteString("\n\nThe user attached these files in the original conversation. They are available for you to read at these absolute paths; prefer them over any bare filenames mentioned in <task>:\n<attached_files>")
		for _, p := range attachedFiles {
			fmt.Fprintf(&b, "\n- %s", p)
		}
		b.WriteString("\n</attached_files>")
	}
	b.WriteString(delegationPathInstructions)
	return b.String()
}

// SubSessionConfig describes the shape of a child session: system prompt,
// implicit user message, agent identity, tool approval, exclusions, etc.
// It is the data input to [newSubSession]; the orchestration around running
// such a session (telemetry, current-agent switching, event forwarding)
// lives in [delegationRunner.runForwarding] and [delegationRunner.runCollecting].
type SubSessionConfig struct {
	// workspace owns the isolated checkout and execution resources, when requested.
	workspace *backgroundWorktree
	// worktreePrompt describes a borrowed workspace without transferring ownership.
	worktreePrompt worktreePrompt
	// Task is the user-facing task description.
	Task string
	// ExpectedOutput is an optional description of what the sub-agent should produce.
	ExpectedOutput string
	// SystemMessage, when non-empty, replaces the default task-based system
	// message. This is used by skill sub-agents, whose system prompt is a
	// skill-specific preamble rather than the team delegation boilerplate.
	SystemMessage string
	// AgentName is the name of the agent that will execute the sub-session.
	AgentName string
	// Title is a human-readable label for the sub-session (e.g. "Transferred task").
	Title string
	// ToolsApproved overrides whether tools are pre-approved in the child session.
	//
	// Deprecated: prefer SafetyPolicy; kept for callers that only know
	// the legacy blanket-approval flag.
	ToolsApproved bool
	// SafetyPolicy is the safety mode the child session inherits from
	// its parent, so a Balanced/Autonomous opt-in (or a Strict pin)
	// survives task transfers, skills, and background agents.
	SafetyPolicy session.SafetyPolicy
	// Permissions defines session-level tool permission overrides.
	Permissions *session.PermissionsConfig
	// NonInteractive marks the child session as running without a user present
	// (e.g. MCP server, A2A adapter, background agent). This causes the runtime
	// to auto-stop on max iterations instead of blocking for user input.
	NonInteractive bool
	// PinAgent, when true, pins the child session to AgentName via
	// session.WithAgentName. This is required for concurrent background
	// tasks that must not share the runtime's shared current-agent slot.
	PinAgent bool
	// AllowHandoffs permits intentional routing inside a pinned skill fork.
	AllowHandoffs bool
	// ImplicitUserMessage, when non-empty, overrides the default "Please proceed."
	// user message sent to the child session. This allows callers like skill
	// sub-agents to pass the skill instructions (and task) as the user message.
	ImplicitUserMessage string
	// ExcludedTools lists tool names that should be filtered out of the agent's
	// tool list for the child session. This prevents recursive tool calls
	// (e.g. run_skill calling itself in a skill sub-session).
	ExcludedTools []string
	// AllowedTools, when non-empty, restricts the child session's inherited
	// agent tools to those whose names match an entry (glob or exact). Used by
	// fork-mode skills that declare an allowed-tools list. ExtraToolSets are
	// exempt from this filter.
	AllowedTools []string
	// ExtraToolSets are additional toolsets exposed in the child session on
	// top of the agent's own toolsets. Used by fork-mode skills that declare
	// assistive toolsets.
	ExtraToolSets []tools.ToolSet
	// DisableStructuredOutput exempts the child session from tool-mode
	// structured-output enforcement. Set only by fork-mode skills, whose
	// answer is free-form text for the calling agent; ordinary delegations
	// and background agents stay enforced.
	DisableStructuredOutput bool
	// DelegationLineage is the chain of agents that delegated to produce this
	// child session (parent lineage plus the delegating caller), as computed
	// by validateDelegation. Set only for true delegation edges
	// (transfer_task, run_background_agent); when nil the child inherits the
	// parent session's lineage unchanged, so non-delegation sub-sessions
	// (e.g. skills) preserve ancestry without adding an edge.
	DelegationLineage []string
}

// delegationRequest bundles a [SubSessionConfig] with the single
// orchestration knob [delegationRunner.runForwarding] needs: whether to
// swap the runtime's current agent for the lifetime of the call.
//
// Adding a new "spawn a sub-agent" feature is a matter of building one
// of these and calling runForwarding (or runCollecting for the
// non-interactive variant); the boilerplate around AgentInfo events,
// agent restoration, and event forwarding stays in runForwarding.
//
// The OpenTelemetry span is owned by the caller (each public-facing
// handler opens its own span before calling runForwarding) so that
// pre-delegation work — most importantly the model override applied
// by [LocalRuntime.runSkillFork] before forwarding — is recorded
// under the caller's span.
type delegationRequest struct {
	SubSessionConfig

	// SwitchCurrentAgent swaps the router's active agent for foreground
	// delegations and emits AgentSwitching/AgentInfo events on entry and exit.
	// The child is still pinned to AgentName so parallel transfer_task calls
	// in the same tool batch cannot misroute each other; non-foreground pinned
	// parents (background agents, skill forks) skip the shared switch.
	SwitchCurrentAgent bool
	// directNativeTransfer enables the idle-stream recovery reserved for the
	// native transfer_task handler. Other runForwarding callers leave it false.
	directNativeTransfer bool
}

// newSubSession builds a *session.Session from a SubSessionConfig and a parent
// session. It consolidates the session options that were previously duplicated
// across handleTaskTransfer and RunAgent.
func newSubSession(parent *session.Session, cfg SubSessionConfig, childAgent *agent.Agent) *session.Session {
	// Sub-agents start in a fresh session, so they don't see the user's
	// original messages or attached files. Snapshot the parent's attached
	// files once and propagate them both to the system prompt (so the agent
	// is told about them) and to the child session (so further nested
	// transfers keep inheriting them).
	attachedFiles := parent.AttachedFilesSnapshot()

	sysMsg := cfg.SystemMessage
	if sysMsg == "" {
		sysMsg = buildTaskSystemMessage(cfg.Task, cfg.ExpectedOutput, attachedFiles)
	}

	workingDir := parent.WorkingDir
	prompt := cfg.worktreePrompt
	if cfg.workspace != nil {
		workingDir = cfg.workspace.tree.Dir
		prompt = cfg.workspace.prompt()
	}
	if prompt.isolationInstructions != "" {
		sysMsg = strings.TrimSuffix(sysMsg, delegationPathInstructions)
		sysMsg = joinPrompts(prompt.setupContext, sysMsg)
		sysMsg += "\n\n" + prompt.isolationInstructions
	}

	userMsg := cfg.ImplicitUserMessage
	if userMsg == "" {
		userMsg = "Please proceed."
	}

	lineage := cfg.DelegationLineage
	if lineage == nil {
		lineage = parent.DelegationLineageSnapshot()
	}

	opts := []session.Opt{
		session.WithSystemMessage(sysMsg),
		session.WithImplicitUserMessage(userMsg),
		session.WithMaxIterations(childAgent.MaxIterations()),
		session.WithMaxConsecutiveToolCalls(childAgent.MaxConsecutiveToolCalls()),
		session.WithMaxOldToolCallTokens(childAgent.MaxOldToolCallTokens()),
		session.WithMaxToolResultTokens(childAgent.MaxToolResultTokens()),
		session.WithTitle(cfg.Title),
		session.WithToolsApproved(cfg.ToolsApproved),
		session.WithSafetyPolicy(cfg.SafetyPolicy),
		session.WithNonInteractive(cfg.NonInteractive),
		session.WithSendUserMessage(false),
		session.WithStructuredOutputDisabled(cfg.DisableStructuredOutput),
		session.WithParentID(parent.ID),
		session.WithRootOf(parent),
		// Preserve workspace provenance, including an isolated checkout override.
		session.WithWorkingDir(workingDir),
		session.WithAttachedFiles(attachedFiles),
		session.WithAttributes(parent.AttributesSnapshot()),
	}
	if cfg.AllowHandoffs {
		opts = append(opts, session.WithAgentHandoffs())
	}
	if cfg.PinAgent {
		opts = append(opts, session.WithAgentName(cfg.AgentName))
	}
	if len(lineage) > 0 {
		opts = append(opts, session.WithDelegationLineage(lineage))
	}
	opts = append(opts, session.WithPermissions(cfg.Permissions))
	// Merge parent's excluded tools with config's excluded tools so that
	// nested sub-sessions (e.g. skill → transfer_task → child) inherit
	// exclusions from all ancestors and don't re-introduce filtered tools.
	excludedTools := mergeExcludedTools(parent.ExcludedTools, cfg.ExcludedTools)
	if len(excludedTools) > 0 {
		opts = append(opts, session.WithExcludedTools(excludedTools))
	}
	if len(cfg.AllowedTools) > 0 {
		opts = append(opts, session.WithAllowedTools(cfg.AllowedTools))
	}
	if len(cfg.ExtraToolSets) > 0 {
		opts = append(opts, session.WithExtraToolSets(cfg.ExtraToolSets))
	}
	s := session.New(opts...)
	if cfg.workspace != nil {
		wt := cfg.workspace.tree
		s.SetAttribute("worktree.path", wt.Dir)
		s.SetAttribute("worktree.branch", wt.Branch)
		s.SetAttribute("worktree.base_commit", wt.BaseCommit)
	}
	return s
}

// mergeExcludedTools combines two excluded-tool lists, deduplicating entries.
// It returns nil when both inputs are empty.
func mergeExcludedTools(parent, child []string) []string {
	if len(parent) == 0 {
		return child
	}
	if len(child) == 0 {
		return parent
	}
	set := make(map[string]struct{}, len(parent)+len(child))
	for _, t := range parent {
		set[t] = struct{}{}
	}
	for _, t := range child {
		set[t] = struct{}{}
	}
	merged := make([]string, 0, len(set))
	for t := range set {
		merged = append(merged, t)
	}
	return merged
}

// swapCurrentAgent pushes `to` onto the router's active transfer stack,
// emitting AgentSwitching/AgentInfo events and invoking on_agent_switch hooks
// on entry, and returns a closure that runs return-side hooks, pops the
// transfer, and emits AgentSwitching/AgentInfo for the remaining transfer or
// the parent session's resolved agent.
//
// Use as `defer d.swapCurrentAgent(ctx, parent, childSessionID, from, to, evts)()` so the
// swap takes effect immediately and the restore runs at function exit.
func (d *delegationRunner) swapCurrentAgent(ctx context.Context, parent *session.Session, childSessionID string, from, to *agent.Agent, evts EventSink) func() {
	r := d.rt
	evts.Emit(AgentSwitching(true, from.Name(), to.Name()))
	r.hooks.onAgentSwitch(ctx, from, parent.ID, from.Name(), to.Name(), agentSwitchKindTransferTask)
	r.transferEmitMu.Lock()
	defer r.transferEmitMu.Unlock()
	token := r.agents.pushTransfer(childSessionID, to.Name())
	evts.Emit(AgentInfo(to.Name(), agentModelLabel(ctx, to), to.Description(), to.WelcomeMessage()))
	return func() {
		r.hooks.onAgentSwitch(ctx, from, parent.ID, to.Name(), from.Name(), agentSwitchKindTransferTaskReturn)
		r.transferEmitMu.Lock()
		defer r.transferEmitMu.Unlock()
		restored, remaining := r.agents.popTransfer(token, from.Name())
		evts.Emit(AgentSwitching(false, to.Name(), from.Name()))
		restoredAgent := from
		if remaining {
			if active, err := r.team.Agent(restored); err == nil {
				restoredAgent = active
			}
		} else if resolved := r.resolveSessionAgent(parent); resolved != nil {
			// Routed parents resume on their RouteAgent while the shared router stays on the entry agent.
			restoredAgent = resolved
		}
		evts.Emit(AgentInfo(restoredAgent.Name(), agentModelLabel(ctx, restoredAgent), restoredAgent.Description(), restoredAgent.WelcomeMessage()))
	}
}

// runForwarding manages the lifecycle of a blocking sub-session, forwarding
// events to evts. The child's approval state stays scoped to the sub-session
// and never flows back to the parent. This is the "interactive" path used by transfer_task and
// run_skill: the parent loop is blocked while the child executes, and
// the user sees the child's events live.
//
// On success it returns a tool result whose output is the child's last
// assistant message. On error it returns a non-nil error; when the child
// stream failed, its ErrorEvent or BudgetExceededEvent has already been
// forwarded to evts.
//
// The caller is expected to have opened a tracing span before calling
// runForwarding; the function records sub-session status (Ok / Error)
// on whatever span is attached to ctx — a no-op if none.
//
// runForwarding handles every concern the callers used to duplicate:
// rejecting a nil caller agent (callers resolve it), pinning the child and
// swapping the current agent (when foreground or an active transfer),
// resolving the child agent, building the sub-session, driving RunStream,
// and recording the sub-session on the parent.
func (d *delegationRunner) runForwarding(ctx context.Context, parent *session.Session, callerAgent *agent.Agent, evts EventSink, req delegationRequest) (*tools.ToolCallResult, error) {
	r := d.rt
	span := trace.SpanFromContext(ctx)

	// Retain the requesting agent for completion hooks, even if routing changed during preparation.
	if callerAgent == nil {
		return nil, errors.New("no agent resolved for the parent session")
	}
	child, err := r.team.Agent(req.AgentName)
	if err != nil {
		return nil, err
	}

	switchCurrent := false
	if req.SwitchCurrentAgent {
		req.PinAgent = true
		if parent.AgentName == "" || r.agents.isActiveTransfer(parent.ID) {
			req.AllowHandoffs = true
			switchCurrent = true
		} else {
			req.AllowHandoffs = parent.AllowsAgentHandoffs()
		}
	}

	req.worktreePrompt = d.worktreePrompt
	s := newSubSession(parent, req.SubSessionConfig, child)

	if switchCurrent {
		defer d.swapCurrentAgent(ctx, parent, s.ID, callerAgent, child, evts)()
	}

	// subagent_stop fires after the child's stream has fully drained,
	// using the *parent* agent's executor so handlers configured on the
	// orchestrator see every child completion in one place — success or
	// failure. On failure, stop_response carries any assistant content the
	// child produced before stopping; an empty value means no content existed.
	defer func() {
		r.hooks.subagentStop(ctx, parent, s, callerAgent, req.AgentName, s.GetLastAssistantMessageContent())
	}()

	idleRetryPolicy := defaultIdleStreamRetryPolicy()
	if req.directNativeTransfer {
		idleRetryPolicy = idleStreamRetryPolicy{enabled: true, parentSessionID: parent.ID}
	}
	childCtx, ownerStream := r.warningRunContext(ctx, parent, warningForward)
	childEvents := r.runStream(childCtx, s, idleRetryPolicy, nil)
	var subSessionErr error
	for event := range childEvents {
		warning, isWarning := event.(*WarningEvent)
		if ownerStream && isWarning && warning.budgetWarning {
			r.flushOwnerBudgetWarnings(ctx, parent.Root().ID, evts)
			continue
		}
		if _, stop := event.(*BudgetExceededEvent); stop && ownerStream {
			r.flushOwnerBudgetWarnings(ctx, parent.Root().ID, evts)
		}
		evts.Emit(event)
		if budgetEvent, ok := event.(*BudgetExceededEvent); ok &&
			req.directNativeTransfer && budgetEvent.SessionID == s.ID && subSessionErr == nil {
			subSessionErr = errors.New(budgetEvent.Message)
		}
		if errEvent, ok := event.(*ErrorEvent); ok && subSessionErr == nil {
			// Capture the first ErrorEvent but keep draining the channel so
			// the sub-session's full transcript still streams through. The
			// child's run loop may emit additional events (e.g. notifications,
			// hook output) after the error before its channel closes; dropping
			// them here would leave the TUI's streamDepth counter unbalanced
			// and the user without context for what actually went wrong.
			subSessionErr = fmt.Errorf("%s", errEvent.Error)
		}
	}

	// Persist the sub-session unconditionally — even on error, the partial
	// transcript is the most valuable artifact for debugging.
	parent.AddLiveSubSession(s)
	if !parent.IsSubSession() {
		r.storeSubSession(ctx, parent.ID, s)
	}
	evts.Emit(SubSessionCompleted(parent.ID, s, callerAgent.Name()))

	if subSessionErr == nil && ctx.Err() != nil {
		subSessionErr = ctx.Err()
	}
	if subSessionErr != nil {
		span.RecordError(subSessionErr)
		span.SetStatus(codes.Error, "sub-session error")
		return nil, subSessionErr
	}

	span.SetStatus(codes.Ok, "sub-session completed")
	return tools.ResultSuccess(s.GetLastAssistantMessageContent()), nil
}

// runCollecting runs a child session and collects its output via an
// optional content callback instead of forwarding events. This is the
// non-interactive path used by background agents: there's no live UI, so
// events are dropped and only the final assistant message (or the first
// error) matters.
//
// Unlike runForwarding it does not emit AgentSwitching/AgentInfo events:
// callers like background agents PinAgent the child session so the
// runtime never mutates the shared currentAgent state.
func (d *delegationRunner) runCollecting(ctx context.Context, executionRuntime *LocalRuntime, parent *session.Session, cfg SubSessionConfig, onContent func(string)) *agenttool.RunResult {
	r := d.rt
	ctx = withBackgroundAgent(ctx)
	ctx = context.WithValue(ctx, modelSwitchCallKey{}, modelSwitchCall{})
	if executionRuntime.delegation.isolatedWorktree || executionRuntime.team != r.root().team {
		r.seedIsolatedModelOverrides(executionRuntime, configuredModelAgentsFrom(ctx), parent.Root().ID)
		ctx = withConfiguredModelAgents(ctx, nil)
	}
	ctx, _ = r.warningRunContext(ctx, parent, warningBackground)
	var s *session.Session
	defer func() {
		closeBackgroundRuntime(ctx, executionRuntime, cfg.workspace != nil)
		if s != nil {
			d.emitEvent(context.WithoutCancel(ctx), BackgroundAgentStatus(s.ID, cfg.AgentName, false))
		}
	}()
	// The caller resolves from the parent session, not the shared current
	// agent: a nested background dispatch from a pinned session must
	// attribute the child's completion to the pinned agent, no matter
	// where the concurrent foreground loop points (#3886). Resolved once
	// up front so the subagent_stop defer below can't drift to a
	// different agent if the shared current changes mid-run.
	callerAgent := r.resolveSessionAgent(parent)
	if callerAgent == nil {
		return &agenttool.RunResult{ErrMsg: "no agent resolved for the parent session"}
	}
	child, err := executionRuntime.team.Agent(cfg.AgentName)
	if err != nil {
		return &agenttool.RunResult{ErrMsg: fmt.Sprintf("agent %q not found: %s", cfg.AgentName, err)}
	}

	s = newSubSession(parent, cfg, child)
	d.emitEvent(ctx, BackgroundAgentStatus(s.ID, cfg.AgentName, true))

	// subagent_stop fires after the background sub-session has fully
	// drained — success or failure. The caller agent (whoever dispatched
	// run_background_agent) owns the executor. The deferred call ensures
	// the hook fires even when an ErrorEvent or ctx cancellation breaks
	// us out of the loop.
	defer func() {
		r.hooks.subagentStop(ctx, parent, s, callerAgent, cfg.AgentName, s.GetLastAssistantMessageContent())
	}()

	var errMsg string
	events := executionRuntime.RunStream(ctx, s)
	for event := range events {
		d.forwardUsage(ctx, event)
		if ctx.Err() != nil {
			break
		}
		if choice, ok := event.(*AgentChoiceEvent); ok && choice.Content != "" {
			if onContent != nil {
				onContent(choice.Content)
			}
		}
		// Elicitation requests are NOT re-forwarded here: elicitationHandler
		// already delivered this event to the OnElicitationRequest sink
		// directly, synchronously, and exactly once (#3584). Forwarding it
		// again here — as the bridge's best-effort copy happens to flow
		// through this same channel when this background sub-session
		// currently owns the bridge slot — used to cause a second sink
		// delivery for the same request, which only a stateful App-side
		// dedupe (since removed) papered over. This branch is intentionally
		// absent; ElicitationRequestEvents seen here are simply ignored.
		if errEvt, ok := event.(*ErrorEvent); ok {
			errMsg = errEvt.Error
			break
		}
		if cfg.workspace != nil {
			switch e := event.(type) {
			case *BudgetExceededEvent:
				if e.SessionID == s.ID {
					errMsg = e.Message
				}
			case *StreamStoppedEvent:
				if e.SessionID == s.ID && e.Reason != "" && e.Reason != turnEndReasonNormal && e.Reason != turnEndReasonCanceled {
					errMsg = "background task stopped: " + e.Reason
				}
			}
		}
	}
	// Drain remaining events so the RunStream goroutine can complete and
	// close the channel without blocking on a full buffer.
	for event := range events {
		d.forwardUsage(ctx, event)
	}
	usageCtx := context.WithoutCancel(ctx)
	if r.root().runs != nil {
		r.discardPendingModelSwitches(usageCtx, s.Root(), s.ID)
	}

	// Emit one authoritative final snapshot before the child
	// is attached: AddLiveSubSession marks it live-attached, so the parent's
	// own events will never fold this cost back in. UI snapshots replace by
	// session ID, which makes the duplicate on the clean path harmless.
	// A child that failed before recording any usage or cost gets no
	// snapshot at all: a zero-usage event would only add an empty
	// sub-session row to the UI and clobber per-agent context accounting.
	// Check that before resolving the context limit — the model lookup is
	// pure overhead for a snapshot that is never emitted.
	finalUsage := SessionUsage(s, 0)
	if finalUsage.ContextLength > 0 || finalUsage.Cost > 0 {
		// usageCtx: the context-limit lookup must still resolve for a
		// cancelled task.
		finalUsage.ContextLimit = r.contextLimitForAgentModel(usageCtx, child, r.getEffectiveModelID(usageCtx, child))
		finalUsage.CompactionThreshold = child.CompactionTrigger().EffectiveFraction(finalUsage.ContextLimit)
		d.emitEvent(ctx, NewTokenUsageEvent(s.ID, cfg.AgentName, finalUsage))
	}

	// Persist the sub-session unconditionally — the partial transcript is
	// the most valuable artifact for debugging a failed background agent.
	// AddLiveSubSession records it in-memory on both the success and error
	// paths.
	parent.AddLiveSubSession(s)

	// Without this the background sub-session never reaches the store — its
	// tokens and cost are recorded as $0 and escape any spend accounting that
	// reads the store.
	r.storeSubSession(usageCtx, parent.ID, s)

	if errMsg != "" {
		return &agenttool.RunResult{ErrMsg: errMsg}
	}

	result := s.GetLastAssistantMessageContent()
	// A remote MCP toolset that needs first-time interactive OAuth fails fast
	// in a background (non-interactive) session instead of hanging on an
	// unanswerable elicitation (issue #3200). The resulting "needs auth" state
	// never reaches the orchestrating model on its own — runCollecting drops
	// warning events — so the sub-agent would silently lack a capability with
	// no explanation. Prepend an actionable note so the model (and, through it,
	// the user) learns the server must be authorized interactively first.
	if note := backgroundAuthRequiredNote(child); note != "" {
		result = joinPrompts(note, result)
	}
	// Mid-call elicitations that were auto-declined because this background
	// session had no UI to answer them (see elicitationHandler) are recorded
	// against this sub-session's ID; surface them the same way (#3584).
	for _, note := range executionRuntime.elicitation.drainDeclines(s.ID) {
		result = joinPrompts(note, result)
	}
	return &agenttool.RunResult{Result: result}
}

// backgroundAuthRequiredNote returns a model-readable note naming the child
// agent's MCP toolsets that could not start because they require first-time
// interactive OAuth authorization, which a background agent cannot complete
// (issue #3200). It returns "" when no toolset is in that state. Detection is
// typed (tools.IsAuthorizationRequired against the toolset's recorded
// LastError) rather than string-matched, so it stays correct if the user-facing
// error text changes.
func backgroundAuthRequiredNote(child *agent.Agent) string {
	var needAuth []string
	for _, ts := range child.ToolSets() {
		status := inspection.ToolsetStatus(ts)
		if tools.IsAuthorizationRequired(status.LastError) {
			needAuth = append(needAuth, status.Name)
		}
	}
	if len(needAuth) == 0 {
		return ""
	}
	return fmt.Sprintf(
		"Note: the following MCP tool server(s) could not be used because they "+
			"require first-time interactive OAuth authorization, which cannot be "+
			"completed by a background agent: %s. Ask the user to authorize them "+
			"once from an interactive session (run the agent in the foreground and "+
			"approve the OAuth prompt), then retry this task.",
		strings.Join(needAuth, ", "),
	)
}

// SubAgentNames implements agenttool.SessionSubAgentResolver, which
// HandleRun prefers over the legacy CurrentAgentSubAgentNames. The
// sub-agent list resolves from the calling session — a pinned background
// session yields its pinned agent — so a nested run_background_agent
// dispatched from a detached background task is validated against the
// actual caller, not whatever the concurrent foreground loop's shared
// current agent points at (#3886).
func (d *delegationRunner) SubAgentNames(sess *session.Session) []string {
	if sess == nil {
		return nil
	}
	a := d.rt.resolveSessionAgent(sess)
	if a == nil {
		return nil
	}
	return agentNames(a.SubAgents())
}

// CurrentAgentSubAgentNames implements agenttool.Runner. It is the legacy
// shared current-agent resolver, kept so the Runner contract stays
// source-compatible; HandleRun never takes this path for LocalRuntime
// because the session-aware SubAgentNames above is preferred.
func (d *delegationRunner) CurrentAgentSubAgentNames() []string {
	a := d.rt.CurrentAgent()
	if a == nil {
		return nil
	}
	return agentNames(a.SubAgents())
}

// RunAgent implements agenttool.Runner. It starts a sub-agent synchronously
// and blocks until completion or cancellation.
//
// Background tasks inherit the parent session's permissions because there is no user
// present to respond to interactive approval prompts during async execution.
// Tool calls that result in an "Ask" outcome will be auto-denied by the dispatcher
// due to the non-interactive context.
func (d *delegationRunner) RunAgent(ctx context.Context, params agenttool.RunParams) *agenttool.RunResult {
	r := d.rt
	// Caller identity must come from the parent session, not the shared
	// current agent: nested background delegation runs on pinned sessions
	// whose agent can differ from whatever the foreground loop points at.
	if d.isolatedWorktree {
		return &agenttool.RunResult{ErrMsg: "nested background agents are not supported inside an isolated worktree; dispatch sibling worktree tasks from the top-level agent or use transfer_task"}
	}
	caller := r.resolveSessionAgent(params.ParentSession)
	if caller == nil {
		return &agenttool.RunResult{ErrMsg: "no agent resolved for the parent session"}
	}
	childLineage, guardErr := validateDelegation(params.ParentSession, caller.Name(), params.AgentName)
	if guardErr != "" {
		return &agenttool.RunResult{ErrMsg: guardErr}
	}
	cfg := SubSessionConfig{
		Task:              params.Task,
		ExpectedOutput:    params.ExpectedOutput,
		AgentName:         params.AgentName,
		Title:             "Background agent task",
		ToolsApproved:     params.ParentSession.IsToolsApproved(),
		SafetyPolicy:      params.ParentSession.GetSafetyPolicy(),
		Permissions:       params.ParentSession.ClonePermissions(),
		NonInteractive:    true,
		PinAgent:          true,
		DelegationLineage: childLineage,
	}
	var executionRuntime *LocalRuntime
	var err error
	if params.Worktree {
		cfg.workspace, executionRuntime, err = d.prepareBackgroundWorktree(ctx, params)
	} else {
		executionRuntime, err = d.deriveBackground(ctx, r.team, params.AgentName, withParentBackgroundTasks())
	}
	if err != nil {
		return &agenttool.RunResult{ErrMsg: err.Error()}
	}
	return d.runCollecting(ctx, executionRuntime, params.ParentSession, cfg, params.OnContent)
}

// RetainTask implements agenttool.TaskRetainer so a durable run's live budget
// stays retained from the moment HandleRun admits a background task until its
// detached goroutine exits, closing the window before deriveBackground runs.
func (d *delegationRunner) RetainTask(ctx context.Context) func() {
	if !durableModelRecoveryEnabled {
		return nil
	}
	entry := d.rt.liveRunBudgetFor(ctx)
	if entry == nil {
		return nil
	}
	root := d.rt.root()
	root.attachBackgroundBudget(entry)
	return sync.OnceFunc(func() {
		root.detachBackgroundBudget(entry)
	})
}

// SubAgentNames implements agenttool.SessionSubAgentResolver.
func (r *LocalRuntime) SubAgentNames(sess *session.Session) []string {
	return r.delegation.SubAgentNames(sess)
}

// CurrentAgentSubAgentNames implements agenttool.Runner.
func (r *LocalRuntime) CurrentAgentSubAgentNames() []string {
	return r.delegation.CurrentAgentSubAgentNames()
}

// RunAgent implements agenttool.Runner.
func (r *LocalRuntime) RunAgent(ctx context.Context, params agenttool.RunParams) *agenttool.RunResult {
	return r.delegation.RunAgent(ctx, params)
}

// transferAttributes describes a transfer attempt on its execute_tool span.
// The target is model input, which may hold conversation text: it is named
// only when it is one of the team's agents.
func (d *delegationRunner) transferAttributes(mode, target string) []attribute.KeyValue {
	attrs := []attribute.KeyValue{attribute.String(genai.AttrTransferMode, mode)}
	if a, err := d.rt.team.Agent(target); err == nil {
		attrs = append(attrs, attribute.String(genai.AttrTransferTargetName, a.Name()))
	}
	return attrs
}

func (d *delegationRunner) handleTaskTransfer(ctx context.Context, sess *session.Session, toolCall tools.ToolCall, evts EventSink, a *agent.Agent) (*tools.ToolCallResult, error) {
	r := d.rt
	var params struct {
		Agent          string `json:"agent"`
		Task           string `json:"task"`
		ExpectedOutput string `json:"expected_output"`
	}
	if err := tools.UnmarshalToolArguments(ctx, toolCall, &params); err != nil {
		return nil, fmt.Errorf("invalid arguments: %w", err)
	}

	if a == nil {
		return nil, errors.New("no agent resolved for the calling session")
	}

	// GenAI semconv models a transfer made through a tool as a refinement of
	// its execute_tool span, with no span of its own; the target's run is
	// the invoke_agent span of the sub-session. The mode and a known target
	// describe a refused transfer too.
	r.toolSpan(ctx).SetAttributes(d.transferAttributes(genai.TransferModeReturnToCaller, params.Agent)...)

	if errResult := validateAgentInList(a.Name(), params.Agent, "transfer task to", "sub-agents list", a.SubAgents()); errResult != nil {
		return errResult, nil
	}

	childLineage, guardErr := validateDelegation(sess, a.Name(), params.Agent)
	if guardErr != "" {
		return tools.ResultError(guardErr), nil
	}

	delegationAttrs := []attribute.KeyValue{
		attribute.String("cagent.delegation.from_agent", a.Name()),
		attribute.String("cagent.delegation.to_agent", params.Agent),
		attribute.String("cagent.delegation.kind", "transfer_task"),
	}
	if params.Task != "" {
		delegationAttrs = append(delegationAttrs, attribute.Int("cagent.delegation.task_length", len(params.Task)))
	}
	if genai.EmitLegacyAttributes() {
		delegationAttrs = append(delegationAttrs,
			attribute.String("from.agent", a.Name()),
			attribute.String("to.agent", params.Agent),
		)
	}
	r.toolSpan(ctx).SetAttributes(delegationAttrs...)

	slog.DebugContext(ctx, "Transferring task to agent", "from_agent", a.Name(), "to_agent", params.Agent, "task", params.Task)

	return d.runForwarding(ctx, sess, a, evts, delegationRequest{
		SubSessionConfig: SubSessionConfig{
			Task:              params.Task,
			ExpectedOutput:    params.ExpectedOutput,
			AgentName:         params.Agent,
			Title:             "Transferred task",
			ToolsApproved:     sess.IsToolsApproved(),
			SafetyPolicy:      sess.GetSafetyPolicy(),
			Permissions:       sess.ClonePermissions(),
			NonInteractive:    sess.NonInteractive,
			DelegationLineage: childLineage,
		},
		SwitchCurrentAgent:   true,
		directNativeTransfer: true,
	})
}

func (d *delegationRunner) handleHandoff(ctx context.Context, sess *session.Session, toolCall tools.ToolCall, evts EventSink, currentAgent *agent.Agent) (*tools.ToolCallResult, error) {
	r := d.rt
	var params handoff.Args
	if err := tools.UnmarshalToolArguments(ctx, toolCall, &params); err != nil {
		return nil, fmt.Errorf("invalid arguments: %w", err)
	}

	ca := currentAgent.Name()

	// A handoff swaps the agent in place: the tool span carries the
	// transfer, refused or not, and the loop opens the target's invoke_agent
	// span on the next turn.
	r.toolSpan(ctx).SetAttributes(d.transferAttributes(genai.TransferModePassControl, params.Agent)...)

	if sess.AgentName != "" && !sess.AllowsAgentHandoffs() {
		return tools.ResultError("handoffs are disabled for this pinned session"), nil
	}

	if errResult := validateAgentInList(ca, params.Agent, "hand off to", "handoffs list", currentAgent.Handoffs()); errResult != nil {
		return errResult, nil
	}

	next, err := r.team.Agent(params.Agent)
	if err != nil {
		return nil, err
	}

	r.toolSpan(ctx).SetAttributes(
		attribute.String("cagent.delegation.from_agent", ca),
		attribute.String("cagent.delegation.to_agent", next.Name()),
		attribute.String("cagent.delegation.kind", "handoff"),
	)

	r.hooks.onAgentSwitch(ctx, currentAgent, sess.ID, ca, next.Name(), agentSwitchKindHandoff)
	r.routing.switchSessionAgent(ctx, sess, next, evts)
	handoffMessage := "The agent " + ca + " handed off the conversation to you. " +
		"Your available handoff agents and tools are specified in the system messages that follow. " +
		"Only use those capabilities - do not attempt to use tools or hand off to agents that you see " +
		"in the conversation history from previous agents, as those were available to different agents " +
		"with different capabilities. Look at the conversation history for context, but only use the " +
		"handoff agents and tools that are listed in your system messages below. " +
		"Complete your part of the task and hand off to the next appropriate agent in your workflow " +
		"(if any are available to you), or respond directly to the user if you are the final agent."
	return tools.ResultSuccess(handoffMessage), nil
}

func forcedHandoffNote(from string) string {
	return "The agent " + from + " finished its response and the conversation was automatically " +
		"handed off to you. Your available handoff agents and tools are specified in the system " +
		"messages that follow. Only use those capabilities - do not attempt to use tools or hand " +
		"off to agents that you see in the conversation history from previous agents, as those were " +
		"available to different agents with different capabilities. Look at the conversation history " +
		"for context, continue the work from where the previous agent stopped, and complete your " +
		"part of the task."
}
