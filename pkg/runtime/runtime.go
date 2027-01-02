package runtime

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel/trace"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/config/types"
	"github.com/docker/docker-agent/pkg/harness"
	"github.com/docker/docker-agent/pkg/model/provider"
	"github.com/docker/docker-agent/pkg/modelsdev"
	"github.com/docker/docker-agent/pkg/permissions"
	"github.com/docker/docker-agent/pkg/runtime/artifacts"
	"github.com/docker/docker-agent/pkg/runtime/inspection"
	"github.com/docker/docker-agent/pkg/runtime/toolexec"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/sessiontitle"
	"github.com/docker/docker-agent/pkg/team"
	"github.com/docker/docker-agent/pkg/tools"
	"github.com/docker/docker-agent/pkg/tools/builtin/skills"
)

// ToolHandlerFunc handles a runtime-managed tool call. rt is the dispatcher's
// per-call handle, used by handlers that need to talk back to the in-flight
// call (streaming output, asking the user to approve an action).
type ToolHandlerFunc func(ctx context.Context, sess *session.Session, toolCall tools.ToolCall, events EventSink, rt tools.Runtime) (*tools.ToolCallResult, error)

// Runtime defines the contract for runtime execution
type Runtime interface {
	// CurrentAgentInfo returns information about the currently active agent
	CurrentAgentInfo(ctx context.Context) CurrentAgentInfo
	// CurrentAgentName returns the name of the currently active agent
	CurrentAgentName(ctx context.Context) string
	// SetCurrentAgent sets the currently active agent for subsequent user messages
	SetCurrentAgent(ctx context.Context, agentName string) error
	// CurrentAgentTools returns the tools for the active agent
	CurrentAgentTools(ctx context.Context) ([]tools.Tool, error)
	// EmitStartupInfo emits initial agent, team, and toolset information for immediate display.
	// When sess is non-nil and contains token data, a TokenUsageEvent is also emitted
	// so the UI can display context usage percentage on session restore.
	EmitStartupInfo(ctx context.Context, sess *session.Session, events EventSink)
	// EmitAgentInfo emits up-to-date agent and team info (model, thinking
	// level, description) without re-running heavier startup work such as
	// tool discovery. Used to refresh the UI after a lightweight change like
	// cycling the thinking level, avoiding the tool-count flicker that
	// re-emitting full startup info would cause.
	EmitAgentInfo(ctx context.Context, events EventSink)
	// ResetStartupInfo resets the startup info emission flag, allowing re-emission
	ResetStartupInfo()
	// RunStream starts the agent's interaction loop and returns a channel of events.
	// Consumers must drain it to closure before releasing turn ownership, even
	// after cancellation. Cancel the supplied context before draining on errors.
	RunStream(ctx context.Context, sess *session.Session) <-chan Event
	// Run starts the agent's interaction loop and returns the final messages
	Run(ctx context.Context, sess *session.Session) ([]session.Message, error)
	// Resume allows resuming execution after user confirmation.
	// The ResumeRequest carries the decision type and an optional reason (for rejections).
	Resume(ctx context.Context, req ResumeRequest)
	// ResumeElicitation sends an elicitation response back to a waiting
	// elicitation request. elicitationID correlates the response with a
	// specific concurrent request (see ElicitationRequestEvent.ElicitationID);
	// omit it (or pass "") to fall back to resolving the sole pending
	// request, for backward compatibility with older clients. The parameter
	// is variadic — rather than a required 4th positional argument — purely
	// so pre-#3584 callers of this interface method keep compiling unchanged;
	// implementations should treat more than one value as a caller error and
	// use only the first.
	ResumeElicitation(_ context.Context, action tools.ElicitationAction, content map[string]any, elicitationID ...string) error
	// SessionStore returns the session store for browsing/loading past sessions.
	// Returns nil if no persistent session store is configured.
	SessionStore() session.Store

	// Summarize generates a summary for the session
	Summarize(ctx context.Context, sess *session.Session, additionalPrompt string, events EventSink)

	// UpdateSessionTitle persists a new title for the current session.
	UpdateSessionTitle(ctx context.Context, sess *session.Session, title string) error

	// Steer enqueues a user message for urgent mid-turn injection into the
	// running agent loop. Returns an error if the queue is full or steering
	// is not available.
	Steer(ctx context.Context, msg QueuedMessage) error
	// FollowUp enqueues a message for end-of-turn processing. Each follow-up
	// gets a full undivided agent turn. Returns an error if the queue is full.
	FollowUp(ctx context.Context, msg QueuedMessage) error

	// OnBackgroundEvent registers a handler invoked outside of any RunStream
	// for events surfaced from detached background work (e.g. token usage
	// from background agent tasks started via run_background_agent), which
	// has no live event channel of its own. Runtimes that don't run local
	// background work can implement this as a no-op.
	OnBackgroundEvent(handler func(Event))

	// QueueStatus returns the current depth and capacity of message queues
	QueueStatus() QueueStatus

	// Close releases resources held by the runtime (e.g., background
	// agents and pending lifecycles). The session store is *not* closed
	// here: it is supplied by the embedder via WithSessionStore and may
	// be shared with other runtimes (e.g. the TUI's spawner reuses the
	// same store across spawned sessions). Embedders that own the store
	// must close it themselves.
	Close() error
}

// PermissionsInfo contains the allow, ask, and deny patterns for tool permissions.
type PermissionsInfo struct {
	Allow []string
	Ask   []string
	Deny  []string
}

type CurrentAgentInfo struct {
	Name        string
	Description string
	Commands    types.Commands
}

type ModelStore interface {
	GetModel(ctx context.Context, id modelsdev.ID) (*modelsdev.Model, error)
	GetDatabase(ctx context.Context) (*modelsdev.Database, error)
}

// LocalRuntime manages the execution of agents
type LocalRuntime struct {
	apps             *appRegistry
	delegation       delegationRunner
	harnessFactory   *harness.Factory
	commandEvaluator *CommandEvaluatorFactory

	ctx           func() context.Context
	toolMap       map[string]ToolHandlerFunc
	toolDeferrals tools.DeferralTracker
	team          *team.Team
	agents        *agentRouter
	// transferEmitMu serializes transfer stack transitions and handoffs with their
	// AgentSwitching/AgentInfo emissions (lock order: transferEmitMu -> agents.mu;
	// never held across hooks).
	transferEmitMu     sync.Mutex
	tracer             trace.Tracer
	nonInteractive     bool
	startupInfoEmitted atomic.Bool // Track if startup info has been emitted to avoid unnecessary duplication
	elicitation        elicitationCoordinator
	sessionStore       session.Store
	// runs is where a durable runtime records its runs. It is nil on a
	// runtime that keeps no record of them. See [DurableRuntime].
	runs session.RunStore
	// switchedFor records, by agent, who last installed the live model
	// override and the snapshot it stored, so rollback only undoes an
	// override still in force for that session. Background runtimes use
	// root()'s map. Guarded by modelSwitchMu.
	switchedFor map[string]liveModelSwitch
	// activeModelScopes tracks in-flight WithAgentModel scopes by agent so
	// rollback can invalidate a hidden predecessor without clobbering the
	// active scope. Guarded by modelSwitchMu.
	activeModelScopes map[string][]*scopedModelOverride
	// modelSwitchMu serializes live model changes and durable model snapshots.
	modelSwitchMu sync.Mutex
	// modelPersistMu serializes model-switch session writes against durable
	// recovery and discard so a pre-rollback write cannot publish afterward.
	modelPersistMu sync.Mutex
	// modelRecoveryEpoch is bumped per session on recovery or discard, under
	// modelSwitchMu on root().
	modelRecoveryEpoch map[string]uint64
	// modelSwitchSeq and modelSwitchRev track the latest mutation revision per
	// (session, agent) under modelSwitchMu on root(), so out-of-order writes
	// cannot overwrite a newer selection.
	modelSwitchSeq uint64
	modelSwitchRev map[string]map[string]uint64
	// Background calls can outlive a run. Their switches are tracked by root
	// session ID and agent, under modelSwitchMu on root().
	pendingModelSwitches map[string]map[string]*agentModelSwitches
	settledDefaultSeq    uint64
	// generatedFiles caches per-owner-session workspace roots and manifest
	// records for [LocalRuntime.ResolveGeneratedFile]. Seeded by
	// materialization, filled lazily for restored sessions.
	artifactsOnce   sync.Once
	artifactService *artifacts.Service
	workingDir      string // Working directory for hooks execution

	// models owns model catalog resolution, model switching, thinking-level
	// resolution, and discovered model context caching.
	models modelSwitcher

	// hooks owns hook registry setup, auto-injectors, per-agent executors,
	// and lifecycle hook dispatch.
	hooks hookRunner

	// routing owns control-hook routing state transitions, decision
	// recording, session-local agent switching, and routing stop handling.
	routing routingCoordinator

	// toolApproval is the embedder's addition to tool call approval. Set
	// via [WithToolApproval].
	toolApproval toolexec.Approval

	// transforms is the runtime's [MessageTransform] chain, applied to
	// every LLM call in registration order. Populated by
	// [NewLocalRuntime] (for the runtime-shipped strip_generated_media and
	// strip_unsupported_modalities transforms) and by
	// [WithMessageTransform] (for embedder-supplied transforms).
	// Read-only after construction.
	transforms []registeredTransform

	// responseCacheBypass reports the sessions kept out of the response
	// cache; nil keeps none out.
	responseCacheBypass func(sessionID string) bool

	// fallback owns the model-fallback chain (primary + configured
	// fallbacks), per-attempt retry/backoff for transient errors, and
	// the per-agent "sticky" cooldown after a fallback succeeds. It
	// holds the cooldownManager and rate-limit retry flag so that state
	// stays out of LocalRuntime. See [fallbackExecutor].
	fallback *fallbackExecutor

	// control owns interactive stream control: confirmation resume
	// signaling, steer/follow-up queues, idle recall wake-ups, and the
	// pause gate.
	control streamControl

	// budgetCfg is the run-wide budget (nil when unset), budgetsCfg the
	// named budget definitions, and agentBudgets the names each agent
	// declared. All three are immutable templates; budget below is the
	// live accumulator built from them.
	budgetCfg      *latest.BudgetConfig
	budgetWarnings *budgetWarningOps
	budgetsCfg     map[string]latest.BudgetConfig
	agentBudgets   map[string][]string

	// budgetMu guards budget, budgetStarted, budgetWarningQueue, and runBudgets. The first root
	// stream or manual compaction installs the trackers; subsequent non-durable
	// runs reuse them. Delegated and compaction work share the same wallets.
	budgetMu sync.Mutex
	budget   *budgetSet
	// budgetStarted distinguishes "not built yet" from "built, and there
	// was nothing to budget" — without it a nil budget would be rebuilt on
	// every message, and the reset bug would come back for unbudgeted runs.
	budgetStarted      bool
	budgetWarningQueue *budgetWarningQueue
	// runBudgets tracks live durable run budgets by root session ID so a
	// same-runtime continuation shares one wallet with any background child
	// that survived suspension.
	runBudgets map[string]*liveRunBudget
	// bgBudget links a background child runtime back to its durable run's
	// live budget so closeBackgroundRuntime can release it.
	bgBudget *liveRunBudget

	// activeRootStreams tracks top-level RunStream loops. Recalls use this to
	// preserve mid-turn steering while still waking the embedder once the parent
	// stream has gone idle.
	activeRootStreams atomic.Int32

	// recallGeneration increments whenever the embedder retires a conversation
	// (e.g. /new). Tool recall handles capture the generation at dispatch time
	// so delayed or retried recalls cannot be steered into or wake a new conversation.
	recallGeneration atomic.Uint64

	// liveSessions owns the registry of sessions with an active RunStream.
	liveSessions liveSessionRegistry

	// compaction owns session-compaction configuration, in-flight guards,
	// orchestration, and context-window resolution.
	compaction compactionCoordinator

	// toolsets owns toolset lifecycle configuration, tool-list change
	// subscriptions, extra skill toolset runs, MCP prompt discovery/execution,
	// and per-turn tool listing/filtering.
	toolsets toolsetCoordinator

	// now is the runtime's clock. Defaults to time.Now and can be replaced
	// in tests via WithClock to make timestamps and cooldown windows
	// deterministic. Runtime-recorded timestamps (assistant message
	// CreatedAt, fallback cooldown windows, budget turn timing) go through
	// this hook; the toolexec dispatcher and hook timing use time.Now.
	now func() time.Time

	// telemetry receives the runtime's observability events (session
	// start/end, tool calls, token usage, errors). Defaults to
	// defaultTelemetry which forwards to pkg/telemetry. Tests can inject
	// a recorder via WithTelemetry to assert the lifecycle without
	// standing up an OTel pipeline.
	telemetry Telemetry

	// maxOverflowCompactions caps the number of consecutive context-
	// overflow auto-compactions the run loop attempts before surfacing the
	// error. Defaults to defaultMaxOverflowCompactions; tests use
	// WithMaxOverflowCompactions to exercise both the "compaction
	// succeeded" and "compaction exhausted" branches.
	maxOverflowCompactions int

	// streamStoppedDeliveryTimeout bounds how long finalizeEventChannel
	// blocks trying to deliver StreamStopped when the event buffer is full.
	// Defaults to defaultStreamStoppedDeliveryTimeout; tests shrink it to
	// exercise the drop-when-abandoned path without a real-time wait. Zero
	// falls back to the default (see streamStoppedTimeout), so runtimes built
	// directly via a struct literal in tests still get bounded delivery.
	streamStoppedDeliveryTimeout time.Duration
}

// New creates a runtime ready to drive an agent loop. It is a thin
// alias for [NewLocalRuntime] returning the [Runtime] interface.
func New(ctx context.Context, agents *team.Team, opts ...Opt) (Runtime, error) {
	return NewLocalRuntime(ctx, agents, opts...)
}

// NewLocalRuntime creates a LocalRuntime that persists its sessions to the
// configured (default in-memory) session store.
func NewLocalRuntime(ctx context.Context, agents *team.Team, opts ...Opt) (*LocalRuntime, error) {
	defaultAgent, err := agents.DefaultAgent()
	if err != nil {
		return nil, err
	}

	r := &LocalRuntime{
		switchedFor: make(map[string]liveModelSwitch),
		ctx:         func() context.Context { return context.WithoutCancel(ctx) },
		toolMap:     make(map[string]ToolHandlerFunc),
		team:        agents,
		agents:      newAgentRouter(agents, defaultAgent.Name()),
		control: streamControl{
			resumeChan:    make(chan ResumeRequest, 1),
			steerQueue:    NewInMemoryMessageQueue(defaultSteerQueueCapacity),
			followUpQueue: NewInMemoryMessageQueue(defaultFollowUpQueueCapacity),
		},
		compaction: compactionCoordinator{enabled: true},
		toolsets: toolsetCoordinator{
			managedOAuth:     true,
			toolListTimeout:  defaultToolListTimeout,
			toolStartTimeout: defaultToolStartTimeout,
		},
		sessionStore:                 session.NewInMemorySessionStore(),
		fallback:                     newFallbackExecutor(),
		now:                          time.Now,
		telemetry:                    defaultTelemetry{},
		maxOverflowCompactions:       defaultMaxOverflowCompactions,
		streamStoppedDeliveryTimeout: defaultStreamStoppedDeliveryTimeout,
	}
	r.models.initDefaults()
	r.models.init(r.modelSwitcherDeps())
	r.delegation.init(r, opts)
	r.toolsets.init(toolsetDeps{
		team:                r.team,
		ctx:                 r.ctx,
		currentAgent:        r.CurrentAgent,
		resolveSessionAgent: r.resolveSessionAgent,
		telemetry:           r.telemetry,
	})
	r.fallback.prepareMessages = r.prepareMessagesForModel

	// stripUnsupportedModalitiesTransform drops image, audio and video
	// parts the resolved model's capabilities (Input.ModelCapabilities)
	// don't accept, on every model call. Runtime-generated artifact parts
	// are always kept; strip_generated_media handles them.
	//
	// redact_secrets used to live here as a sibling [MessageTransform];
	// it now ships entirely as a [hooks.BuiltinFunc] in
	// pkg/hooks/builtins/redact_secrets.go and is wired into all three
	// of tool_input_transform, before_llm_call, and tool_response_transform via
	// [builtins.ApplyAgentDefaults] (or a user's hooks YAML directly),
	// so the rewrite path is the same for every leak vector and there
	// is no flag-only code path to keep in sync.
	//
	// Ordering matters: strip_generated_media MUST run before
	// strip_unsupported_modalities. The latter strips any image/audio/
	// video-kind document part the resolved model can't accept,
	// regardless of whether that part is a runtime-materialized generated
	// artifact or a user attachment — it has no placeholder logic. If it
	// ran first, a capability-less or unknown model would have a
	// media-only generated-media assistant message stripped down to
	// nothing right there, and strip_generated_media would then see no
	// generated-media part left to react to: its placeholder would never
	// fire, and the turn would silently vanish from outgoing history.
	// Running strip_generated_media first guarantees its placeholder text
	// is already in place — as ordinary text, not a media part — by the
	// time strip_unsupported_modalities runs, so there is nothing left for
	// it to strip from that message.
	r.transforms = append(r.transforms,
		// strip_generated_media has no runtime state to capture (the policy
		// is unconditional), so it registers the free function directly
		// rather than a method value like the transform below.
		registeredTransform{
			name: BuiltinStripGeneratedMedia,
			fn:   stripGeneratedMediaTransform,
		},
		registeredTransform{
			name: BuiltinStripUnsupportedModalities,
			fn:   r.stripUnsupportedModalitiesTransform,
		},
	)

	for _, opt := range opts {
		opt(r)
	}

	r.routing = routingCoordinator{
		team:           r.team,
		agents:         r.agents,
		hooks:          &r.hooks,
		transferEmitMu: &r.transferEmitMu,
		now:            r.now,
		updateSession: func(ctx context.Context, sess *session.Session) error {
			return r.sessionStore.UpdateSession(ctx, sess)
		},
		persist:    r.persist,
		addMessage: r.addMessage,
		withEvaluatorAccounting: func(ctx context.Context, sess *session.Session, a *agent.Agent, events EventSink) context.Context {
			r.ensureBudgetFor(ctx)
			return context.WithValue(ctx, evaluatorAccountingKey{}, &evaluatorAccounting{r: r, sess: sess, a: a, events: events})
		},
		enforceBudget:          r.enforceBudget,
		emitHookDrivenShutdown: r.emitHookDrivenShutdown,
		emitError:              r.emitError,
	}

	if err := r.hooks.initRegistry(r.team, r.models.providerRegistry, r.routing.defaultAgent, r.cacheResponseBuiltin, r.skipsResponseCache); err != nil {
		return nil, err
	}

	// Build cooldowns after opts so they pick up [WithClock].
	if r.fallback.cooldowns == nil {
		r.fallback.cooldowns = newCooldownManager(r.now)
	}

	// Default the runtime's working directory to the process CWD when no
	// caller supplied one. This matches the session's default and ensures
	// builtin hooks that look up files (add_prompt_files) can find them
	// without the embedder having to remember to call WithWorkingDir.
	if r.workingDir == "" {
		if cwd, err := os.Getwd(); err == nil {
			r.workingDir = cwd
		}
	}

	r.models.initStore()

	// Validate that the current agent exists and has a model
	// (the router's current name might have been changed by WithCurrentAgent)
	defaultAgent, err = r.team.Agent(r.agents.Name())
	if err != nil {
		return nil, err
	}

	if defaultAgent.Model(ctx) == nil && !defaultAgent.HasHarness() {
		return nil, fmt.Errorf("agent %s has no valid model", defaultAgent.Name())
	}
	if err := rejectHarnessHandoffs(agents); err != nil {
		return nil, err
	}

	if r.apps != nil && !r.delegation.isBackground() {
		r.enableMCPApps()
	}

	// Register runtime-managed tool handlers once during construction.
	// This avoids concurrent map writes when multiple goroutines call
	// RunStream on the same runtime (e.g. background agent sessions).
	r.registerDefaultTools()

	// Pre-build per-agent hook executors now that workingDir, env and
	// the team are finalized. Read-only afterwards.
	r.hooks.workingDir = r.workingDir
	r.hooks.buildExecutors()
	r.toolsets.deps.telemetry = r.telemetry
	r.compaction.init(r.compactionDeps())

	slog.DebugContext(ctx, "Creating new runtime", "agent", r.agents.Name(), "available_agents", agents.Size())

	return r, nil
}

// rejectHarnessHandoffs refuses harness agents as handoff targets: a handoff
// continues in the run loop, which needs a model.
func rejectHarnessHandoffs(t *team.Team) error {
	for _, a := range t.ReachableAgents() {
		for _, target := range append(slices.Clone(a.Handoffs()), a.ForceHandoff()) {
			if target != nil && target.HasHarness() {
				return fmt.Errorf("agent %s cannot hand off to harness agent %s: list it in sub_agents instead", a.Name(), target.Name())
			}
		}
	}
	return nil
}

func (r *LocalRuntime) CurrentAgentName(context.Context) string {
	return r.currentAgentName()
}

// currentAgentName is the context-free internal accessor. LocalRuntime
// resolves the active agent purely from in-memory state, so its internal
// callers (event callbacks, logging) use this directly; the exported
// context-taking method exists to satisfy the Runtime interface, whose
// remote implementation needs a context for its one-time lookup.
func (r *LocalRuntime) currentAgentName() string {
	return r.agents.Name()
}

func (r *LocalRuntime) setCurrentAgent(name string) {
	r.agents.Set(name)
}

func (r *LocalRuntime) CurrentAgentInfo(context.Context) CurrentAgentInfo {
	currentAgent := r.CurrentAgent()

	return CurrentAgentInfo{
		Name:        currentAgent.Name(),
		Description: currentAgent.Description(),
		Commands:    currentAgent.Commands(),
	}
}

func (r *LocalRuntime) SetCurrentAgent(_ context.Context, agentName string) error {
	return r.agents.SetValidated(agentName)
}

func (r *LocalRuntime) CurrentAgentCommands(context.Context) types.Commands {
	return r.CurrentAgent().Commands()
}

// CurrentAgentTools returns the tools available to the current agent.
// This starts toolsets if needed; returned handlers enforce this agent's skill
// policy without permitting embedded commands outside a tool call.
func (r *LocalRuntime) CurrentAgentTools(ctx context.Context) ([]tools.Tool, error) {
	a := r.CurrentAgent()
	agentTools, err := a.Tools(ctx)
	if err != nil {
		return agentTools, err
	}
	return bindSkillRuntime(agentTools, skillRuntime{runtime: r, agent: a}), nil
}

// AgentConfigInfo inspects an agent without starting tools or drivers.
func (r *LocalRuntime) AgentConfigInfo(ctx context.Context, name string) inspection.AgentConfigInfo {
	current := ""
	if r.agents != nil {
		current = r.agents.Name()
	}
	return (inspection.Service{Team: r.team, CurrentAgent: current}).AgentConfigInfo(ctx, name)
}

// CurrentAgentToolsetStatuses returns one ToolsetStatus per toolset of the
// active agent. The list is in declaration order. Toolsets that wrap
// another (StartableToolSet, Multiplexer) are unwrapped so the inner
// supervisor's state is visible.
func (r *LocalRuntime) CurrentAgentToolsetStatuses() []tools.ToolsetStatus {
	if r.toolsets.deps.currentAgent != nil {
		return r.toolsets.currentAgentStatuses()
	}
	if r.agents == nil {
		return nil
	}
	return agentToolsetStatuses(r.CurrentAgent())
}

// AgentToolsetStatuses returns one ToolsetStatus per toolset of the named
// agent, in declaration order. It mirrors CurrentAgentToolsetStatuses but for
// an arbitrary agent and is side-effect-free: it reads each toolset's live
// lifecycle (state, kind, last error, restart count) without starting it.
// Unknown agents yield nil, so callers degrade gracefully.
func (r *LocalRuntime) AgentToolsetStatuses(name string) []tools.ToolsetStatus {
	if r.toolsets.deps.team != nil {
		return r.toolsets.agentStatuses(name)
	}
	if r.team == nil {
		return nil
	}
	a, err := r.team.Agent(name)
	if err != nil {
		return nil
	}
	return agentToolsetStatuses(a)
}

// RestartToolset locates the named toolset on the active agent and
// asks its canonical lifecycle wrapper to restart it in place. The wrapper
// serializes the operation with start/stop and keeps its lifecycle state in
// sync with the underlying supervisor.
//
// Returns an error when:
//   - no toolset matches name (matching uses the same logic as the
//     /tools dialog: the toolset's Name() if any, otherwise its
//     description),
//   - no matching toolset supports restart,
//   - the supervisor itself returned an error (timeout, classified
//     transport failure, etc.).
//
// Display names are not guaranteed unique (a YAML name: can shadow a
// built-in), so non-restartable matches are skipped rather than aborting:
// the first restartable toolset with the given name wins.
func (r *LocalRuntime) RestartToolset(ctx context.Context, name string) error {
	return r.toolsets.restartToolset(ctx, name)
}

// CurrentMCPPrompts returns the available MCP prompts from all active MCP toolsets
// for the current agent. It discovers prompts by calling ListPrompts on each MCP toolset
// and aggregates the results into a map keyed by prompt name.
func (r *LocalRuntime) CurrentMCPPrompts(ctx context.Context) map[string]tools.PromptInfo {
	return r.toolsets.currentMCPPrompts(ctx)
}

// CurrentAgent returns the current agent
func (r *LocalRuntime) CurrentAgent() *agent.Agent {
	return r.agents.Current()
}

// SelectedAgent returns the agent that new turns run on. During a delegation,
// CurrentAgent returns the subagent instead.
func (r *LocalRuntime) SelectedAgent() *agent.Agent {
	return r.agents.Selected()
}

// resolveSessionAgent returns the agent for the given session. Delegates to
// agentRouter.ResolveSession; kept on LocalRuntime for the existing callsites
// in loop.go and elsewhere.
func (r *LocalRuntime) resolveSessionAgent(sess *session.Session) *agent.Agent {
	return r.agents.ResolveSession(sess)
}

// CurrentAgentSkillsToolset returns the skills toolset for the current agent, or nil if not enabled.
func (r *LocalRuntime) CurrentAgentSkillsToolset() *skills.ToolSet {
	return agentSkillsToolset(r.CurrentAgent())
}

// agentSkillsToolset returns the skills toolset configured on a, or nil if
// a is nil or has none. Session-aware callers (e.g. RunSkillFork) use it
// directly so a pinned session's agent is honoured instead of the shared
// current agent.
func agentSkillsToolset(a *agent.Agent) *skills.ToolSet {
	if a == nil {
		return nil
	}
	for _, ts := range a.ToolSets() {
		if st, ok := tools.Find[*skills.ToolSet](ts); ok {
			return st
		}
	}
	return nil
}

// ExecuteMCPPrompt executes an MCP prompt with provided arguments and returns the content.
func (r *LocalRuntime) ExecuteMCPPrompt(ctx context.Context, promptName string, arguments map[string]string) (string, error) {
	return r.toolsets.executeMCPPrompt(ctx, promptName, arguments)
}

// TitleGenerator returns a title generator for automatic session title
// generation, or nil when no configured model is a usable title candidate
// (see [sessiontitle.New]). A harness agent has no models: its driver titles
// the session when it implements [harness.Completer].
func (r *LocalRuntime) TitleGenerator(ctx context.Context) *sessiontitle.Generator {
	a := r.CurrentAgent()
	if a == nil {
		return nil
	}
	if a.HasHarness() {
		return r.harnessTitleGenerator(a)
	}
	return sessiontitle.New(a.TitleModels(ctx)...)
}

// getAgentModelID returns the model ID for an agent. The zero ID is
// returned when no model is configured.
func getAgentModelID(ctx context.Context, a *agent.Agent) modelsdev.ID {
	if a == nil {
		return modelsdev.ID{}
	}
	if model := a.Model(ctx); model != nil {
		return model.ID()
	}
	return modelsdev.ID{}
}

// getEffectiveModelID returns the currently active model ID for an agent, accounting
// for any active fallback cooldown. During a cooldown period, this returns the fallback
// model ID instead of the configured primary model, so the UI reflects the actual model in use.
func (r *LocalRuntime) getEffectiveModelID(ctx context.Context, a *agent.Agent) modelsdev.ID {
	return r.effectiveModelIDFor(ctx, a, nil)
}

func (r *LocalRuntime) effectiveModelIDFor(ctx context.Context, a *agent.Agent, convModel provider.Provider) modelsdev.ID {
	cooldownState := r.fallback.cooldowns.Get(a.Name())
	if cooldownState != nil {
		fallbacks := a.FallbackModels()
		if cooldownState.fallbackIndex >= 0 && cooldownState.fallbackIndex < len(fallbacks) {
			return fallbacks[cooldownState.fallbackIndex].ID()
		}
	}
	if convModel != nil {
		return convModel.ID()
	}
	return getAgentModelID(ctx, a)
}

// agentDetailsFromTeamWithPending converts team agent info to AgentDetails
// for events and collects any harness configs whose discovery was still pending.
// It accounts for active fallback cooldowns, returning the effective model
// instead of the configured model when a fallback is in effect.
func (r *LocalRuntime) agentDetailsFromTeamWithPending(ctx context.Context) ([]AgentDetails, []*latest.HarnessConfig) {
	agentsInfo := r.team.AgentsInfo(ctx)
	details := make([]AgentDetails, len(agentsInfo))
	var pendingHarnesses []*latest.HarnessConfig
	for i, info := range agentsInfo {
		providerName := info.Provider
		modelName := info.Model
		var thinking string
		var capabilities *inspection.ExecutionCapabilities

		// Get the agent to access fallbacks and the effective thinking level.
		if a, err := r.team.Agent(info.Name); err == nil && a != nil {
			capabilities = inspection.Capabilities(a)
			// Check if this agent has an active fallback cooldown
			cooldownState := r.fallback.cooldowns.Get(info.Name)
			if cooldownState != nil {
				fallbacks := a.FallbackModels()
				if cooldownState.fallbackIndex >= 0 && cooldownState.fallbackIndex < len(fallbacks) {
					fb := fallbacks[cooldownState.fallbackIndex].ID()
					providerName = fb.Provider
					modelName = fb.Model
				}
			}
			if a.HasHarness() {
				var pending bool
				thinking, pending = r.models.harnessThinkingLabelWithPending(ctx, a.Harness())
				if pending {
					pendingHarnesses = append(pendingHarnesses, a.Harness())
				}
			} else {
				thinking = r.models.agentThinkingLabel(ctx, a)
			}
		}

		details[i] = AgentDetails{
			Name:                  info.Name,
			Description:           info.Description,
			Provider:              providerName,
			Model:                 modelName,
			Thinking:              thinking,
			Commands:              info.Commands,
			ExecutionCapabilities: capabilities,
		}
	}
	return details, pendingHarnesses
}

// SessionStore returns the session store for browsing/loading past sessions.
func (r *LocalRuntime) SessionStore() session.Store {
	return r.sessionStore
}

// Close releases resources held by the runtime. The session store is
// *not* closed here: it is provided by the embedder via
// WithSessionStore and may be shared with other runtimes (e.g. the
// TUI's session spawner reuses the same store across spawned
// sessions, so closing it here would break later session lookups).
// Embedders that own the store are responsible for closing it once
// when their process is shutting down.
func (r *LocalRuntime) Close() error {
	if r.apps != nil {
		r.apps.close()
	}
	r.toolsets.setOnToolsChanged(nil)
	r.delegation.close()
	if r.ctx == nil {
		return nil
	}
	return r.toolsets.close(context.WithoutCancel(r.ctx()))
}

// UpdateSessionTitle persists the session title via the session store as manual.
func (r *LocalRuntime) UpdateSessionTitle(ctx context.Context, sess *session.Session, title string) error {
	_, err := sess.RenameTitle(ctx, r.sessionStore, title)
	return err
}

type agentsIgnorePatternProvider interface {
	AgentsIgnorePatterns() []string
}

// PermissionsInfo returns the team-level permission patterns and any advisory
// .agentsignore deny patterns captured by the active agent's filesystem toolset.
// Returns nil if no permissions are configured.
func (r *LocalRuntime) PermissionsInfo() *PermissionsInfo {
	permChecker := r.team.Permissions()
	var allow, ask, deny []string
	if permChecker != nil && !permChecker.IsEmpty() {
		allow = permChecker.AllowPatterns()
		ask = permChecker.AskPatterns()
		deny = append(deny, permChecker.DenyPatterns()...)
	}
	if currentAgent := r.CurrentAgent(); currentAgent != nil {
		seen := make(map[string]struct{}, len(deny))
		for _, p := range deny {
			seen[p] = struct{}{}
		}
		for _, toolset := range currentAgent.ToolSets() {
			for _, provider := range tools.FindAll[agentsIgnorePatternProvider](toolset) {
				ignoreChecker := permissions.FromAgentsIgnorePatterns(provider.AgentsIgnorePatterns())
				if ignoreChecker == nil {
					continue
				}
				for _, p := range ignoreChecker.DenyPatterns() {
					if _, ok := seen[p]; ok {
						continue
					}
					seen[p] = struct{}{}
					deny = append(deny, p)
				}
			}
		}
	}
	if len(allow) == 0 && len(ask) == 0 && len(deny) == 0 {
		return nil
	}
	return &PermissionsInfo{
		Allow: allow,
		Ask:   ask,
		Deny:  deny,
	}
}

// ResetStartupInfo resets the startup info emission flag.
// This should be called when replacing a session to allow re-emission of
// agent, team, and toolset info to the UI.
func (r *LocalRuntime) ResetStartupInfo() {
	r.startupInfoEmitted.Store(false)
}

// OnToolsChanged registers a handler that is called when an MCP toolset
// reports a tool list change outside of a RunStream. This allows the UI
// to update the tool count immediately. The runtime subscribes to the
// team's toolsets on behalf of the handler, replacing only its own previous
// subscriptions so runtimes sharing a toolset do not displace each other;
// a nil handler unsubscribes.
func (r *LocalRuntime) OnToolsChanged(handler func(Event)) {
	r.toolsets.setOnToolsChanged(handler)
}

// OnBackgroundEvent receives lifecycle and usage events from detached agent tasks.
func (r *LocalRuntime) OnBackgroundEvent(handler func(Event)) {
	r.delegation.setEventHandler(handler)
}

// OnBackgroundEventWithContext preserves detached producer ownership.
func (r *LocalRuntime) OnBackgroundEventWithContext(handler func(context.Context, Event)) {
	r.delegation.setContextualEventHandler(handler)
}

// OnBackgroundBudgetWarning registers a user-facing sink for detached budget
// warnings. Return false when the notification was not accepted; it remains
// pending on its owning root stream.
func (r *LocalRuntime) OnBackgroundBudgetWarning(handler func(context.Context, *WarningEvent) bool) {
	r.delegation.setBudgetWarningHandler(handler)
	r.DeliverPendingBudgetWarnings()
}

// DeliverPendingBudgetWarnings retries undelivered local notifications when
// an App callback becomes available or its logical conversation is selected.
func (r *LocalRuntime) DeliverPendingBudgetWarnings() {
	handler, _ := r.delegation.budgetWarningDelivery()
	if handler == nil {
		return
	}
	if budget := r.warningQueue(); budget != nil {
		budget.warningMu.Lock()
		var pending []*WarningEvent
		for _, warning := range budget.pendingWarnings {
			if warning.localCallbackEligible() {
				pending = append(pending, warning)
			}
		}
		budget.warningMu.Unlock()
		if len(pending) != 0 {
			// App.Start/rebind may be wiring a Supervisor-owned subscriber.
			// Do not wait on its mapper lock during registration.
			go budget.deliverLocalWarnings(context.Background(), pending, handler)
		}
	}
}

// OnRetainedPOSTBudgetWarning lets the manager retain an independent
// POST-eligible copy across runtime replacement. The handler must not block on I/O or call
// back into the runtime; it is invoked while the budget claim is serialized.
// Returning false leaves ownership with the runtime's stream.
func (r *LocalRuntime) OnRetainedPOSTBudgetWarning(handler func(*WarningEvent) bool) {
	r.delegation.setRetainedPOSTBudgetWarningHandler(handler)
	if handler == nil {
		return
	}
	if budget := r.warningQueue(); budget != nil {
		budget.warningMu.Lock()
		defer budget.warningMu.Unlock()
		budget.pendingWarnings = slices.DeleteFunc(budget.pendingWarnings, func(warning *WarningEvent) bool {
			if (warning.feed == budgetWarningPOST || warning.feed == budgetWarningDirect) && handler(warning) {
				warning.markBudgetClaimDelivered()
				return true
			}
			return false
		})
	}
}

// SetBackgroundBudgetWarningMirroring tells the API runtime to retain its
// foreground copy of detached warnings independently of the out-of-band sink.
// The sink and RunStream see the same stable ID; dual-feed clients deduplicate it.
func (r *LocalRuntime) SetBackgroundBudgetWarningMirroring(enabled bool) {
	r.delegation.setBudgetWarningMirroring(enabled)
}

func (r *LocalRuntime) startSpan(ctx context.Context, name string, opts ...trace.SpanStartOption) (context.Context, trace.Span) {
	if r.tracer == nil {
		return ctx, trace.SpanFromContext(ctx)
	}
	return r.tracer.Start(ctx, name, opts...)
}
