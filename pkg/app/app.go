package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os/exec"
	"strings"
	"sync"
	"uuid"

	tea "charm.land/bubbletea/v2"

	"github.com/docker/docker-agent/pkg/app/export"
	"github.com/docker/docker-agent/pkg/app/transcript"
	"github.com/docker/docker-agent/pkg/cli"
	"github.com/docker/docker-agent/pkg/config/types"
	"github.com/docker/docker-agent/pkg/hooks/builtins"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/runtime/artifacts"
	"github.com/docker/docker-agent/pkg/runtime/inspection"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/sessiontitle"
	"github.com/docker/docker-agent/pkg/shellpath"
	"github.com/docker/docker-agent/pkg/tools"
	mcptools "github.com/docker/docker-agent/pkg/tools/mcp"
	"github.com/docker/docker-agent/pkg/tui/messages"
)

type App struct {
	ctx func() context.Context

	runtime                runtime.Runtime
	session                *session.Session
	firstMessage           *string
	firstMessageAttach     string
	queuedMessages         []string
	events                 eventHub
	streams                streamController
	currentAgentModel      string                                        // Tracks the current agent's model ID from AgentInfoEvent
	exitAfterFirstResponse bool                                          // Exit TUI after first assistant response completes
	readOnly               bool                                          // When true, no new messages can be sent to the LLM
	titleGen               sessiontitle.Source                           // Title generator for local runtime (nil for remote)
	titleCommitMu          sync.Mutex                                    // Serializes title job registration and explicit renames with generated title commits and retirement
	titleJobs              sessiontitle.Coordinator                      // Active local title generation/refinement jobs by session ID
	snapshotController     builtins.SnapshotController                   // Drives /undo, /snapshots, /reset; nil for runtimes that don't capture snapshots
	onSessionChange        func(context.Context, *App, *session.Session) // Invoked when NewSession/ReplaceSession switches a.session so an attached SessionManager can rebind its RuntimeAttachment
	recallMu               sync.Mutex
	pendingRecalls         int
	recallGeneration       uint64
}

// Opt is an option for creating a new App.
type Opt func(*App)

// MaxQueuedRecalls bounds the number of in-flight recalls accepted by
// InjectRecall before backpressure is returned to the caller.
const MaxQueuedRecalls = 5

// ErrRecallQueueFull is returned by InjectRecall when the bounded in-flight
// recall backlog is full so the caller can retry later instead of dropping
// the recall.
var ErrRecallQueueFull = errors.New("recall queue is full")

// WithFirstMessage sets the first message to send.
func WithFirstMessage(msg string) Opt {
	return func(a *App) {
		a.firstMessage = &msg
	}
}

// WithFirstMessageAttachment sets the attachment path for the first message.
func WithFirstMessageAttachment(path string) Opt {
	return func(a *App) {
		a.firstMessageAttach = path
	}
}

// WithExitAfterFirstResponse configures the app to exit after the first assistant response.
func WithExitAfterFirstResponse() Opt {
	return func(a *App) {
		a.exitAfterFirstResponse = true
	}
}

// WithQueuedMessages supplies the remaining startup prompts in command-line order.
func WithQueuedMessages(msgs []string) Opt {
	return func(a *App) {
		a.queuedMessages = msgs
	}
}

// WithTitleGenerator sets the title generator for local title generation.
// If not set, title generation will be handled by the runtime (for remote) or skipped.
func WithTitleGenerator(gen sessiontitle.Source) Opt {
	if concrete, ok := gen.(*sessiontitle.Generator); ok && concrete == nil {
		gen = nil
	}
	return func(a *App) {
		a.titleGen = gen
	}
}

// WithReadOnly marks the session as read-only: the conversation history
// is displayed but no new messages can be sent to the LLM.
func WithReadOnly() Opt {
	return func(a *App) {
		a.readOnly = true
	}
}

// WithSnapshotController plumbs in the [builtins.SnapshotController]
// the App uses to drive /undo, /snapshots, /reset. Pass the same
// controller to the runtime via runtime.WithAutoInjector so the
// instance that captures the checkpoints is the one the TUI commands
// drive. Pass nil (or omit the option) for runtimes that don't capture
// snapshots; the App then reports SnapshotsEnabled()==false and the
// related commands silently no-op.
func WithSnapshotController(c builtins.SnapshotController) Opt {
	return func(a *App) {
		a.snapshotController = c
	}
}

// WithStreamGuard makes the App hold l for the duration of every direct
// RunStream call (Run, Retry, RunWithMessage). When the App is attached to a
// SessionManager (the --listen control plane or the local recall
// coordinator), l is the SAME lock RunSession and AddMessage/UpdateMessage
// already use (via TryLock) to detect a session's active stream, so a
// concurrent REST mutation correctly sees the App's own stream as busy
// instead of racing it (#3590). Without this option (a bare App with no
// attached SessionManager) there is nothing to race against, so omitting it
// is safe.
func WithStreamGuard(l sync.Locker) Opt {
	return func(a *App) {
		a.SetStreamGuard(l)
	}
}

// WithOnSessionChange registers a hook called whenever NewSession or
// ReplaceSession switches the App's active session. Callers that attach the
// App to a SessionManager use it to rebind the RuntimeAttachment, stream
// guard, and control-plane registrations to the new session.
// The hook runs synchronously while session replacement is serialized and must
// not synchronously call NewSession or ReplaceSession on the same App.
func WithOnSessionChange(fn func(context.Context, *App, *session.Session)) Opt {
	return func(a *App) {
		a.onSessionChange = fn
	}
}

func New(ctx context.Context, rt runtime.Runtime, sess *session.Session, opts ...Opt) *App {
	app := &App{
		ctx:     func() context.Context { return context.WithoutCancel(ctx) },
		runtime: rt,
		session: sess,
	}
	app.events.init(ctx, defaultThrottleDuration)
	if pending, ok := rt.(interface{ DeliverPendingBudgetWarnings() }); ok {
		app.events.retryBudgetWarnings = pending.DeliverPendingBudgetWarnings
	}

	if sess != nil {
		app.events.setBudgetWarningOwner(sess.ID)
	}
	for _, opt := range opts {
		opt(app)
	}

	return app
}

// Start begins App-owned background event producers. Construction stays cheap
// and side-effect free; embedders call Start when the App enters a managed
// lifecycle. Canceling the first Start context also stops the shared event bus.
func (a *App) Start(ctx context.Context) {
	a.events.start(ctx, func() {
		// Emit startup info (agent, team, tools) through the events channel.
		// This runs in the background so the TUI can start immediately while
		// slow operations (like MCP tool loading) complete asynchronously.
		// Snapshot the session on this goroutine: ReplaceSession may swap
		// a.session concurrently, and it re-emits startup info for the new
		// session itself.
		sess := a.session
		startupCtx := a.events.eventContext(ctx)
		go func() {
			startupEvents := make(chan runtime.Event, 10)
			go func() {
				defer close(startupEvents)
				a.runtime.EmitStartupInfo(ctx, sess, runtime.NewChannelSink(startupEvents))
			}()
			for event := range startupEvents {
				a.sendEvent(startupCtx, event)
			}
		}()

		// Subscribe to tool list changes so the sidebar updates immediately
		// when an MCP server adds or removes tools (outside of a RunStream).
		if sub, ok := a.runtime.(runtime.ToolsChangedSubscriber); ok {
			sub.OnToolsChanged(func(event runtime.Event) {
				a.sendEvent(ctx, event)
			})
		}

		// Forward events surfaced from detached background work (token usage
		// from background agent tasks) so the sidebar and agent inspector can
		// account for background agents' context usage.
		backgroundCtx := ctx
		if _, ok := a.runtime.(interface{ RetireBackgroundEvents() }); ok {
			backgroundCtx = a.events.eventContext(ctx)
		}
		if contextual, ok := a.runtime.(interface {
			OnBackgroundEventWithContext(handler func(context.Context, runtime.Event))
		}); ok {
			contextual.OnBackgroundEventWithContext(func(origin context.Context, event runtime.Event) {
				if origin == nil {
					origin = ctx
				}
				a.sendEvent(context.WithoutCancel(origin), event)
			})
		} else {
			a.runtime.OnBackgroundEvent(func(event runtime.Event) { a.sendEvent(backgroundCtx, event) })
		}

		if sink, ok := a.runtime.(interface {
			OnBackgroundBudgetWarning(handler func(context.Context, *runtime.WarningEvent) bool)
		}); ok {
			sink.OnBackgroundBudgetWarning(func(_ context.Context, event *runtime.WarningEvent) bool {
				return a.events.acceptBudgetWarning(event)
			})
		}

		// Forward elicitation requests raised anywhere in the runtime —
		// including background-job (run_background_agent) sub-sessions whose
		// RunStream has no live UI reading its own events channel — so they
		// always reach the TUI as a dialog. For runtimes that mirror sink
		// deliveries onto their RunStream channel too (LocalRuntime: the
		// swap-based bridge best-effort-sends the same event on the very
		// RunStream channel Run/Retry/RunWithMessage read from below), this
		// sink is the single, exactly-once delivery point and those loops skip
		// the mirrored copy (see mustSkipMirroredElicitation). Runtimes that
		// don't mirror it (remote.Runtime, whose OnElicitationRequest below is
		// a no-op) deliver elicitations only through that RunStream copy,
		// which those loops forward unfiltered (#3584 review).
		switch rt := a.runtime.(type) {
		case interface {
			OnElicitationRequestWithContext(handler func(context.Context, runtime.Event))
		}:
			rt.OnElicitationRequestWithContext(func(origin context.Context, event runtime.Event) {
				if origin == nil {
					origin = ctx
				}
				a.sendEvent(origin, event)
			})
		case runtime.ElicitationRequestSubscriber:
			rt.OnElicitationRequest(func(event runtime.Event) { a.sendEvent(ctx, event) })
		}
	})
}

// StartupInput lets the TUI capture a local command before tab restoration replaces the session.
func (a *App) StartupInput() (input, attachment string, queued []string) {
	if a.firstMessage == nil {
		return "", "", nil
	}
	return *a.firstMessage, a.firstMessageAttach, a.queuedMessages
}

func (a *App) SendFirstMessage() tea.Cmd {
	if a.firstMessage == nil {
		return nil
	}

	input, attachment, queued := a.StartupInput()
	sess := a.session
	return func() tea.Msg {
		pending := messages.StartupPromptsMsg{SessionID: sess.ID, Prompts: queued}
		userMsg, attachedPath, err := cli.PrepareSessionUserMessage(a.ctx(), a.runtime, sess, input, attachment)
		if err != nil {
			slog.Error("Failed to prepare first message", "error", err)
			pending.Err = err
			return pending
		}
		if userMsg == nil {
			// An agent-only command switches agents without sending a message.
			return pending
		}
		sess.AddAttachedFile(attachedPath)
		pending.Prompts = append([]string{userMsg.Message.Content}, queued...)
		if len(userMsg.Message.MultiContent) > 0 {
			pending.FirstAttachment = userMsg
		}
		return pending
	}
}

func (a *App) Session() *session.Session {
	return a.session
}

// SessionStore returns the session store for browsing/loading sessions.
// Returns nil if no session store is configured.
func (a *App) SessionStore() session.Store {
	return a.runtime.SessionStore()
}

type remoteRuntimeMarker interface {
	IsRemoteRuntime() bool
}

// IsRemoteRuntime reports whether this App is backed by a remote runtime whose
// model calls and credentials live on a remote server rather than the local host.
func (a *App) IsRemoteRuntime() bool {
	if a == nil || a.runtime == nil {
		return false
	}
	r, ok := a.runtime.(remoteRuntimeMarker)
	return ok && r.IsRemoteRuntime()
}

// ShouldExitAfterFirstResponse returns true if the app is configured to exit
// after the first assistant response completes.
func (a *App) ShouldExitAfterFirstResponse() bool {
	return a.exitAfterFirstResponse
}

// IsReadOnly returns true when the session is in read-only mode and no new
// messages should be sent to the LLM.
func (a *App) IsReadOnly() bool {
	return a.readOnly
}

// SwitchAgent switches the currently active agent for subsequent user messages
func (a *App) SwitchAgent(agentName string) error {
	// Called from the Bubble Tea event loop, which has no context; this is
	// a TUI-root boundary.
	return a.runtime.SetCurrentAgent(a.ctx(), agentName)
}

// Resume resumes the runtime with the given confirmation request
func (a *App) Resume(req runtime.ResumeRequest) {
	a.runtime.Resume(a.ctx(), req)
}

// TogglePause toggles whether the runtime loop is paused at iteration
// boundaries. The second return value is false if the underlying runtime
// doesn't support pausing (e.g. remote runtimes), in which case the first
// return value is meaningless.
func (a *App) TogglePause() (paused, supported bool) {
	pc, ok := a.runtime.(runtime.PauseController)
	if !ok {
		return false, false
	}
	p, err := pc.TogglePause(a.ctx())
	if errors.Is(err, runtime.ErrUnsupported) {
		return false, false
	}
	if err != nil {
		slog.Error("Failed to toggle pause", "error", err)
		return false, false
	}
	return p, true
}

// ResumeElicitation resumes an elicitation request with the given action and
// content. elicitationID is variadic, mirroring runtime.Runtime.ResumeElicitation,
// purely so pre-#3584 3-arg callers keep compiling unchanged; at most the
// first value is meaningful, and "" (or omitting it) falls back to resolving
// the sole pending request.
func (a *App) ResumeElicitation(ctx context.Context, action tools.ElicitationAction, content map[string]any, elicitationID ...string) error {
	return a.runtime.ResumeElicitation(ctx, action, content, elicitationID...)
}

// InjectUserMessage feeds content into the app exactly as if the user had
// typed and submitted it in the TUI. It is the entry point external drivers
// (the --listen control plane) use to send follow-up prompts: routing through
// the normal SendMsg path means the message is queued when the agent is busy,
// triggers title generation on the first turn, and — crucially — starts a
// RunStream whose events flow through a.events to every subscriber (the TUI
// and any SSE consumer). Enqueuing into the runtime's follow-up queue instead
// would do nothing while the agent is idle, since that queue is only drained
// mid-stream.
//
// SendMsg is a TUI message, not a runtime.Event, so SSE subscribers (which
// forward only runtime.Events) ignore it; it reaches the TUI program alone.
func (a *App) InjectUserMessage(ctx context.Context, content string) {
	a.sendEvent(ctx, messages.SendMsg{Content: content, Recall: runtime.IsRecall(ctx)})
}

// InjectRecall feeds a background recall into the app like InjectUserMessage,
// but reserves a slot from a bounded non-blocking capacity and returns
// ErrRecallQueueFull when full so callers (e.g. the background job scheduler)
// can retry later instead of losing the recall.
//
// Recalls carrying a retired event generation are discarded without consuming
// a slot in the current generation.
func (a *App) InjectRecall(ctx context.Context, content string) error {
	gen, ok, retired := a.tryReserveRecallSlot(ctx)
	if retired {
		return nil
	}
	if !ok {
		return ErrRecallQueueFull
	}
	var releaseOnce sync.Once
	release := func() {
		releaseOnce.Do(func() {
			a.releaseRecallSlot(gen)
		})
	}
	msg := messages.SendMsg{
		Content:       content,
		Recall:        runtime.IsRecall(ctx),
		ReleaseRecall: release,
	}
	// Pin the event to the exact generation that owns the reserved slot so a
	// concurrent RetireEvents cannot deliver it under the new generation.
	sendCtx := context.WithValue(ctx, eventGenerationKey{}, gen)
	if err := a.sendEventErr(sendCtx, msg); err != nil {
		release()
		return err
	}
	return nil
}

func (a *App) tryReserveRecallSlot(ctx context.Context) (gen uint64, ok, retired bool) {
	a.recallMu.Lock()
	defer a.recallMu.Unlock()
	curGen := a.events.eventGeneration.Load()
	if a.events.generationOf(ctx) != curGen {
		return 0, false, true
	}
	if a.recallGeneration != curGen {
		a.recallGeneration = curGen
		a.pendingRecalls = 0
	}
	if a.pendingRecalls >= MaxQueuedRecalls {
		return 0, false, false
	}
	a.pendingRecalls++
	return curGen, true, false
}

func (a *App) releaseRecallSlot(gen uint64) {
	a.recallMu.Lock()
	defer a.recallMu.Unlock()
	if gen == a.recallGeneration && gen == a.events.eventGeneration.Load() && a.pendingRecalls > 0 {
		a.pendingRecalls--
	}
}

func (a *App) resetRecallSlots(gen uint64) {
	a.recallMu.Lock()
	defer a.recallMu.Unlock()
	if gen > a.recallGeneration {
		a.recallGeneration = gen
		a.pendingRecalls = 0
	}
}

// CurrentAgentTools returns the tools available to the current agent.
func (a *App) CurrentAgentTools(ctx context.Context) ([]tools.Tool, error) {
	return a.runtime.CurrentAgentTools(ctx)
}

// agentConfigProvider is an optional runtime capability: exposing an agent's
// static configuration (toolsets, sub-agents, handoffs, fallbacks) by name.
// Only the local runtime (which holds the team) implements it; remote runtimes
// don't, so the agent-details config sections are simply omitted for them.
type agentConfigProvider interface {
	AgentConfigInfo(ctx context.Context, agentName string) inspection.AgentConfigInfo
}

// AgentConfigInfo returns the named agent's static configuration for the
// read-only agent-details dialog, or the zero value when it can't be resolved
// (remote runtime or unknown agent). It reads resolved config only and starts
// no toolsets.
func (a *App) AgentConfigInfo(ctx context.Context, agentName string) inspection.AgentConfigInfo {
	cp, ok := a.runtime.(agentConfigProvider)
	if !ok {
		return inspection.AgentConfigInfo{}
	}
	return cp.AgentConfigInfo(ctx, agentName)
}

// CurrentAgentToolsetStatuses returns lifecycle status for each toolset of
// the active agent.
func (a *App) CurrentAgentToolsetStatuses() []tools.ToolsetStatus {
	tm, ok := a.runtime.(runtime.ToolsetManager)
	if !ok {
		return nil
	}
	return tm.CurrentAgentToolsetStatuses()
}

// RestartToolset triggers a supervisor-driven restart of the named toolset.
func (a *App) RestartToolset(ctx context.Context, name string) error {
	tm, ok := a.runtime.(runtime.ToolsetManager)
	if !ok {
		return runtime.ErrUnsupported
	}
	return tm.RestartToolset(ctx, name)
}

// CurrentAgentCommands returns the commands for the active agent
func (a *App) CurrentAgentCommands(ctx context.Context) types.Commands {
	return a.runtime.CurrentAgentInfo(ctx).Commands
}

// CurrentMCPPrompts returns the available MCP prompts for the active agent
func (a *App) CurrentMCPPrompts(ctx context.Context) map[string]mcptools.PromptInfo {
	runner, ok := a.runtime.(runtime.MCPPromptRunner)
	if !ok {
		return make(map[string]mcptools.PromptInfo)
	}
	return runner.CurrentMCPPrompts(ctx)
}

// ExecuteMCPPrompt executes an MCP prompt with provided arguments and returns the content
func (a *App) ExecuteMCPPrompt(ctx context.Context, promptName string, arguments map[string]string) (string, error) {
	runner, ok := a.runtime.(runtime.MCPPromptRunner)
	if !ok {
		return "", runtime.ErrUnsupported
	}
	return runner.ExecuteMCPPrompt(ctx, promptName, arguments)
}

// ResolveCommand converts /command to its prompt text
func (a *App) ResolveCommand(ctx context.Context, userInput string) string {
	return runtime.ResolveSessionCommand(ctx, a.runtime, a.session, userInput)
}

// LookupCommand parses userInput as a /command invocation and returns the
// matching command, the trailing arguments, and whether a match was found.
// Callers that want to act on command metadata (for example switching to a
// sub-agent declared via the `agent:` field) should call this before
// ResolveCommand to inspect the raw command.
func (a *App) LookupCommand(ctx context.Context, userInput string) (types.Command, string, bool) {
	return runtime.LookupSessionCommand(ctx, a.runtime, a.session, userInput)
}

// generatedFileResolver is an optional runtime capability: resolving one
// recorded generated-media reference to its bytes and validated canonical
// path, gated on the generated-media manifest and the owning session's
// workspace (see [runtime.LocalRuntime.ResolveGeneratedFile]). Only the
// local runtime implements it; remote runtimes never deliver generated-file
// payloads, so UIs treat the missing capability as "nothing to resolve".
type generatedFileResolver interface {
	ResolveGeneratedFile(ctx context.Context, ref artifacts.GeneratedFileRef) (*artifacts.ResolvedGeneratedFile, error)
}

// CanResolveGeneratedFiles reports whether the runtime can resolve
// generated-media references at all, letting UIs skip resolution work
// entirely on runtimes without the capability.
func (a *App) CanResolveGeneratedFiles() bool {
	_, ok := a.runtime.(generatedFileResolver)
	return ok
}

// ResolveGeneratedFile resolves one recorded generated-media reference.
// Returns an error wrapping [runtime.ErrUnsupported] when the runtime does
// not own local generated media (e.g. remote runtimes). Callers must treat
// any error as "unavailable" — never surface its text to the user.
func (a *App) ResolveGeneratedFile(ctx context.Context, ref artifacts.GeneratedFileRef) (*artifacts.ResolvedGeneratedFile, error) {
	resolver, ok := a.runtime.(generatedFileResolver)
	if !ok {
		return nil, fmt.Errorf("generated file resolution: %w", runtime.ErrUnsupported)
	}
	return resolver.ResolveGeneratedFile(ctx, ref)
}

// contextBreakdownProvider is an optional runtime capability: computing the
// estimated context-window composition for a session. Only the local runtime
// (which holds the agent and its tools) implements it; remote runtimes
// don't, so the /context dialog reports the feature as unavailable.
type contextBreakdownProvider interface {
	ContextBreakdown(ctx context.Context, sess *session.Session) (*runtime.ContextBreakdown, error)
}

// ContextBreakdown returns the estimated context-window composition for the
// current session. Returns an error wrapping [runtime.ErrUnsupported] when
// the runtime cannot compute it (e.g. remote runtimes).
func (a *App) ContextBreakdown(ctx context.Context) (*runtime.ContextBreakdown, error) {
	cp, ok := a.runtime.(contextBreakdownProvider)
	if !ok {
		return nil, fmt.Errorf("context breakdown: %w", runtime.ErrUnsupported)
	}
	return cp.ContextBreakdown(ctx, a.Session())
}

// liveSessionLister is an optional runtime capability: listing the current
// root session plus every live sub-agent session for the /context team view.
// Only the local runtime (which owns the RunStream registry) implements it;
// remote runtimes degrade to a root-only view.
type liveSessionLister interface {
	LiveSessions(ctx context.Context, current *session.Session) []runtime.LiveSession
}

// LiveSessions returns the current root session plus every currently live
// sub-agent session (foreground children and background agent tasks), or nil
// when the runtime does not expose live-session tracking.
func (a *App) LiveSessions(ctx context.Context) []runtime.LiveSession {
	lister, ok := a.runtime.(liveSessionLister)
	if !ok {
		return nil
	}
	return lister.LiveSessions(ctx, a.Session())
}

// liveSessionCompactor is an optional runtime capability: queueing an
// explicit compaction of one live session onto that session's own run loop.
type liveSessionCompactor interface {
	CompactLiveSession(ctx context.Context, sessionID, additionalPrompt string, events runtime.EventSink) error
}

// CompactLiveSession queues a manual compaction for the identified live
// session and bridges the resulting compaction/usage events into the app's
// event stream. The request executes on the target session's own run loop at
// a safe iteration boundary; neither the root stream nor the target stream
// is cancelled. Returns an error wrapping [runtime.ErrUnsupported] when the
// runtime cannot target live sessions (e.g. remote runtimes), or the
// runtime's rejection for unknown/finished sessions and duplicate requests.
func (a *App) CompactLiveSession(ctx context.Context, sessionID, additionalPrompt string) error {
	ctx = a.events.ensureEventContext(ctx)
	compactor, ok := a.runtime.(liveSessionCompactor)
	if !ok {
		return fmt.Errorf("targeted session compaction: %w", runtime.ErrUnsupported)
	}
	sink := runtime.EventSinkFunc(func(event runtime.Event) {
		a.sendEvent(ctx, event)
	})
	return compactor.CompactLiveSession(ctx, sessionID, additionalPrompt, sink)
}

// PermissionsInfo returns combined permissions info from team and session.
// Returns nil if no permissions are configured at either level.
func (a *App) PermissionsInfo() *runtime.PermissionsInfo {
	// Get team-level permissions from runtime
	var teamPerms *runtime.PermissionsInfo
	if pp, ok := a.runtime.(runtime.PermissionsProvider); ok {
		teamPerms = pp.PermissionsInfo()
	}

	// Get session-level permissions
	var sessionPerms *runtime.PermissionsInfo
	if a.session != nil && a.session.Permissions != nil {
		if len(a.session.Permissions.Allow) > 0 || len(a.session.Permissions.Ask) > 0 || len(a.session.Permissions.Deny) > 0 {
			sessionPerms = &runtime.PermissionsInfo{
				Allow: a.session.Permissions.Allow,
				Ask:   a.session.Permissions.Ask,
				Deny:  a.session.Permissions.Deny,
			}
		}
	}

	// Return nil if no permissions configured at any level
	if teamPerms == nil && sessionPerms == nil {
		return nil
	}

	// Merge permissions, with session taking priority (listed first)
	result := &runtime.PermissionsInfo{}
	if sessionPerms != nil {
		result.Allow = append(result.Allow, sessionPerms.Allow...)
		result.Ask = append(result.Ask, sessionPerms.Ask...)
		result.Deny = append(result.Deny, sessionPerms.Deny...)
	}
	if teamPerms != nil {
		result.Allow = append(result.Allow, teamPerms.Allow...)
		result.Ask = append(result.Ask, teamPerms.Ask...)
		result.Deny = append(result.Deny, teamPerms.Deny...)
	}

	return result
}

// HasPermissions returns true if any permissions are configured (team or session level).
func (a *App) HasPermissions() bool {
	return a.PermissionsInfo() != nil
}

func (a *App) PlainTextTranscript() string {
	return transcript.PlainText(a.session)
}

// ExportHTML exports the current session as a standalone HTML file.
// If filename is empty, a default name based on the session title and timestamp is used.
func (a *App) ExportHTML(ctx context.Context, filename string) (string, error) {
	agentInfo := a.runtime.CurrentAgentInfo(ctx)
	return export.SessionToFile(a.session, agentInfo.Description, filename)
}

func (a *App) RunBangCommand(ctx context.Context, command string) string {
	ctx = a.events.ensureEventContext(ctx)
	command = strings.TrimSpace(command)
	if command == "" {
		a.sendEvent(ctx, runtime.ShellOutput("Error: empty command"))
		return ""
	}

	commandID := uuid.NewV4().String()
	a.sendEvent(ctx, runtime.ShellCommandStarted(commandID, command))

	go func() {
		shell, argsPrefix := shellpath.DetectShell()
		writer := &commandOutputWriter{onWrite: func(output string) {
			a.sendEvent(ctx, runtime.ShellCommandOutput(commandID, output))
		}}
		cmd := exec.CommandContext(ctx, shell, append(argsPrefix, command)...)
		cmd.Stdout = writer
		cmd.Stderr = writer
		err := cmd.Run()
		a.sendEvent(ctx, runtime.ShellCommandFinished(commandID, command, writer.String(), err))
	}()
	return commandID
}

type commandOutputWriter struct {
	mu      sync.Mutex
	output  strings.Builder
	onWrite func(string)
}

func (w *commandOutputWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	_, _ = w.output.Write(p)
	w.mu.Unlock()
	if w.onWrite != nil {
		w.onWrite(string(p))
	}
	return len(p), nil
}

func (w *commandOutputWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.output.String()
}
