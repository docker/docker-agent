package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"uuid"

	tea "charm.land/bubbletea/v2"

	"github.com/docker/docker-agent/pkg/app/export"
	"github.com/docker/docker-agent/pkg/app/transcript"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/cli"
	"github.com/docker/docker-agent/pkg/config/types"
	"github.com/docker/docker-agent/pkg/effort"
	"github.com/docker/docker-agent/pkg/hooks/builtins"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/runtime/artifacts"
	"github.com/docker/docker-agent/pkg/runtime/eventmerge"
	"github.com/docker/docker-agent/pkg/runtime/inspection"
	"github.com/docker/docker-agent/pkg/runtime/modelcatalog"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/sessiontitle"
	"github.com/docker/docker-agent/pkg/shellpath"
	"github.com/docker/docker-agent/pkg/skills"
	"github.com/docker/docker-agent/pkg/tools"
	skillstool "github.com/docker/docker-agent/pkg/tools/builtin/skills"
	mcptools "github.com/docker/docker-agent/pkg/tools/mcp"
	"github.com/docker/docker-agent/pkg/tui/messages"
)

type titleGenerator interface {
	Generate(ctx context.Context, sessionID string, userMessages []string) (string, error)
}

type boundedTitleGenerator interface {
	GenerateWithBudget(ctx context.Context, sessionID string, userMessages []string, maxModelCalls int) (sessiontitle.GenerateResult, error)
}

type titleCandidateCounter interface {
	CandidateCount() int
	ModelCount() int
}

type titleRefiner interface {
	SupportsRefinement() bool
	Refine(ctx context.Context, sessionID string, req sessiontitle.RefineRequest) (sessiontitle.RefineResult, error)
}

type titleJob struct {
	cancel      context.CancelFunc
	showSpinner bool
}

type App struct {
	operation atomic.Uint64
	ctx       func() context.Context

	runtime                 runtime.Runtime
	session                 *session.Session
	firstMessage            *string
	firstMessageAttach      string
	queuedMessages          []string
	events                  chan tea.Msg
	eventsDone              <-chan struct{}
	stopEvents              context.CancelFunc
	throttleDuration        time.Duration
	cancel                  context.CancelFunc
	currentAgentModel       string                      // Tracks the current agent's model ID from AgentInfoEvent
	exitAfterFirstResponse  bool                        // Exit TUI after first assistant response completes
	readOnly                bool                        // When true, no new messages can be sent to the LLM
	titleMu                 sync.Mutex                  // Protects activeTitleSession, activeTitleSessionID, titleInFlight, and coordinates titleGenerating
	titleEventMu            sync.Mutex                  // Serializes title-event publication against concurrent manual edits
	activeTitleSession      *session.Session            // Active session for background title goroutines
	activeTitleSessionID    string                      // ID of the active session for background title goroutines
	titleInFlight           map[string]*titleJob        // Active title jobs keyed by session ID
	titleGenerating         atomic.Bool                 // True when title generation is in progress for the active session
	titleGen                titleGenerator              // Title generator for local runtime (nil for remote)
	beforePublishTitleEvent func()                      // Optional test seam invoked between auto-title commit and UI publication
	snapshotController      builtins.SnapshotController // Drives /undo, /snapshots, /reset; nil for runtimes that don't capture snapshots
	streamGuard             sync.Locker                 // Held for the duration of every direct RunStream call; nil when not attached to a SessionManager (see WithStreamGuard)

	eventGeneration atomic.Uint64
	startOnce       sync.Once
	subsMu          sync.Mutex
	subs            []*eventSubscriber
	fanoutOnce      sync.Once
}

// Opt is an option for creating a new App.
type Opt func(*App)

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

// WithQueuedMessages sets messages to be queued after the first message is sent.
// These messages will be delivered to the TUI as SendMsg events, which the
// chat page will queue and process sequentially after each agent response.
func WithQueuedMessages(msgs []string) Opt {
	return func(a *App) {
		a.queuedMessages = msgs
	}
}

// WithTitleGenerator sets the title generator for local title generation.
// If not set, title generation will be handled by the runtime (for remote) or skipped.
func WithTitleGenerator(gen titleGenerator) Opt {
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
		a.streamGuard = l
	}
}

func New(ctx context.Context, rt runtime.Runtime, sess *session.Session, opts ...Opt) *App {
	eventsCtx, stopEvents := context.WithCancel(ctx) //nolint:gosec // G118: Start binds cancellation to the App owner.
	app := &App{
		ctx:              func() context.Context { return context.WithoutCancel(ctx) },
		runtime:          rt,
		session:          sess,
		events:           make(chan tea.Msg, 128),
		eventsDone:       eventsCtx.Done(),
		stopEvents:       stopEvents,
		throttleDuration: 50 * time.Millisecond, // Throttle rapid events
	}

	for _, opt := range opts {
		opt(app)
	}
	app.setActiveTitleSession(sess)

	return app
}

// Start begins App-owned background event producers. Construction stays cheap
// and side-effect free; embedders call Start when the App enters a managed
// lifecycle. Canceling the first Start context also stops the shared event bus.
func (a *App) Start(ctx context.Context) {
	a.startOnce.Do(func() {
		// The shared bus belongs to the App owner, not any one subscriber.
		if a.stopEvents != nil {
			context.AfterFunc(ctx, a.stopEvents)
		}

		// Emit startup info (agent, team, tools) through the events channel.
		// This runs in the background so the TUI can start immediately while
		// slow operations (like MCP tool loading) complete asynchronously.
		// Snapshot the session on this goroutine: ReplaceSession may swap
		// a.session concurrently, and it re-emits startup info for the new
		// session itself.
		sess := a.session
		startupCtx := a.eventContext(ctx)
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
		a.runtime.OnToolsChanged(func(event runtime.Event) {
			a.sendEvent(ctx, event)
		})

		// Forward events surfaced from detached background work (token usage
		// from background agent tasks) so the sidebar and agent inspector can
		// account for background agents' context usage.
		backgroundCtx := ctx
		if _, ok := a.runtime.(interface{ RetireBackgroundEvents() }); ok {
			backgroundCtx = a.eventContext(ctx)
		}
		if contextual, ok := a.runtime.(interface {
			OnBackgroundEventWithContext(handler func(context.Context, runtime.Event))
		}); ok {
			contextual.OnBackgroundEventWithContext(func(origin context.Context, event runtime.Event) {
				if origin == nil {
					origin = ctx
				}
				a.forwardBackgroundEvent(context.WithoutCancel(origin), event)
			})
		} else {
			a.runtime.OnBackgroundEvent(func(event runtime.Event) { a.forwardBackgroundEvent(backgroundCtx, event) })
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
		if contextual, ok := a.runtime.(interface {
			OnElicitationRequestWithContext(handler func(context.Context, runtime.Event))
		}); ok {
			contextual.OnElicitationRequestWithContext(func(origin context.Context, event runtime.Event) {
				if origin == nil {
					origin = ctx
				}
				a.sendEvent(origin, event)
			})
		} else {
			a.runtime.OnElicitationRequest(func(event runtime.Event) { a.sendEvent(ctx, event) })
		}
	})
}

func (a *App) SendFirstMessage() tea.Cmd {
	if a.firstMessage == nil {
		return nil
	}

	cmds := []tea.Cmd{
		func() tea.Msg {
			// Use the shared PrepareUserMessage function for consistent attachment handling
			userMsg, attachedPath, err := cli.PrepareUserMessage(a.ctx(), a.runtime, *a.firstMessage, a.firstMessageAttach)
			if err != nil {
				slog.Error("Failed to prepare first message", "error", err)
				return nil
			}
			if userMsg == nil {
				// Agent-only command with no content - agent switched but no message to send
				return nil
			}
			// Inherit the attachment in any sub-session created by this turn.
			a.session.AddAttachedFile(attachedPath)

			// If the message has multi-content (attachments), we need to handle it specially
			if len(userMsg.Message.MultiContent) > 0 {
				return messages.SendAttachmentMsg{
					Content: userMsg,
				}
			}

			return messages.SendMsg{
				Content: userMsg.Message.Content,
			}
		},
	}

	// Queue additional messages to be sent after the first one.
	// The TUI's message queue will hold them until the agent finishes
	// processing the previous message.
	for _, msg := range a.queuedMessages {
		cmds = append(cmds, func() tea.Msg {
			return messages.SendMsg{
				Content: msg,
			}
		})
	}

	return tea.Sequence(cmds...)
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
	return a.runtime.CurrentAgentToolsetStatuses()
}

// RestartToolset triggers a supervisor-driven restart of the named toolset.
func (a *App) RestartToolset(ctx context.Context, name string) error {
	return a.runtime.RestartToolset(ctx, name)
}

// agentThinkingLevelsProvider is an optional runtime capability: resolving
// the thinking-effort levels the current agent's active model supports.
// Only the local runtime (which holds the agent and its model config)
// implements it; remote runtimes don't, so /effort argument completion
// simply offers no candidates for them.
type agentThinkingLevelsProvider interface {
	CurrentAgentThinkingLevels(ctx context.Context) []effort.Level
}

// CurrentAgentThinkingLevels returns the thinking-effort levels supported by
// the current agent's active model, or nil when the runtime cannot resolve
// this (remote runtime, unresolvable agent/model, or a model that does not
// support thinking at all). Backs the /effort argument completer (#3731).
func (a *App) CurrentAgentThinkingLevels(ctx context.Context) []effort.Level {
	p, ok := a.runtime.(agentThinkingLevelsProvider)
	if !ok {
		return nil
	}
	return p.CurrentAgentThinkingLevels(ctx)
}

// CurrentAgentCommands returns the commands for the active agent
func (a *App) CurrentAgentCommands(ctx context.Context) types.Commands {
	return a.runtime.CurrentAgentInfo(ctx).Commands
}

// CurrentAgentSkills returns the available skills if skills are enabled for the current agent.
func (a *App) CurrentAgentSkills(ctx context.Context) []skills.Skill {
	st := a.runtime.CurrentAgentSkillsToolset()
	if st == nil {
		return nil
	}
	return st.Skills(ctx)
}

// ResolveSkillCommand checks if the input matches a skill slash command (e.g. /skill-name args).
// If matched, it reads the skill content and returns the resolved prompt. Otherwise returns "".
//
// Fork-mode skills are NOT resolved here; chat dispatches them via
// SkillCommandFork + RunSkillFork to keep the parent transcript clean.
func (a *App) ResolveSkillCommand(ctx context.Context, input string) (string, error) {
	if !strings.HasPrefix(input, "/") {
		return "", nil
	}

	st := a.runtime.CurrentAgentSkillsToolset()
	if st == nil {
		return "", nil
	}

	cmd, arg, _ := strings.Cut(input[1:], " ")
	arg = strings.TrimSpace(arg)

	for _, skill := range st.Skills(ctx) {
		if skill.Name != cmd {
			continue
		}

		if skill.IsFork() {
			// Fall through to ResolveCommand for non-chat callers; the
			// chat layer already routed fork-mode skills via
			// SkillCommandFork before reaching this point.
			return "", nil
		}

		// NopRuntime refuses the commands the body embeds instead of running
		// them: input resolution is synchronous inside the UI loop, so there is
		// no way to raise an approval prompt here. Each refusal is inlined in
		// the content the agent receives, and the agent can still run the
		// command itself through its own (gated) shell tool.
		content, err := a.runtime.ReadSkillContent(ctx, a.session, skill.Name)
		if err != nil {
			return "", fmt.Errorf("reading skill %q: %w", skill.Name, err)
		}

		if arg != "" {
			return fmt.Sprintf("Use the following skill.\n\nUser's request: %s\n\n<skill name=%q>\n%s\n</skill>", arg, skill.Name, content), nil
		}
		return fmt.Sprintf("Use the following skill.\n\n<skill name=%q>\n%s\n</skill>", skill.Name, content), nil
	}

	return "", nil
}

// SkillCommandFork returns (skillName, task, true) when input is a slash
// command for a `context: fork` skill, otherwise (_, _, false). Chat layers
// must call this before ResolveInput and route to RunSkillFork on a hit.
func (a *App) SkillCommandFork(ctx context.Context, input string) (skillName, task string, ok bool) {
	if !strings.HasPrefix(input, "/") {
		return "", "", false
	}

	st := a.runtime.CurrentAgentSkillsToolset()
	if st == nil {
		return "", "", false
	}

	cmd, arg, _ := strings.Cut(input[1:], " ")
	arg = strings.TrimSpace(arg)

	for _, skill := range st.Skills(ctx) {
		if skill.Name != cmd {
			continue
		}
		if !skill.IsFork() {
			return "", "", false
		}
		return skill.Name, arg, true
	}

	return "", "", false
}

// RunSkillFork dispatches a fork-mode skill in an isolated sub-session of
// the current parent. The parent gains a SubSession item once the runtime
// opens the child; the sub-session's first user message is the expanded
// SKILL.md body. Companion of SkillCommandFork.
func (a *App) RunSkillFork(ctx context.Context, cancel context.CancelFunc, skillName, task string, _ []messages.Attachment) {
	ctx = a.operationContext(ctx)
	ctx = a.ensureEventContext(ctx)
	a.cancel = cancel
	// Snapshot the session like Run does: the goroutines below outlive any
	// concurrent ReplaceSession and must keep working against this session.
	sess := a.session

	// Mirrors App.Run's drain loop: forward events to the App bus and
	// always let StreamStoppedEvent through, even after ctx cancellation,
	// so the supervisor marks the session idle.
	go func() {
		events := make(chan runtime.Event, defaultRuntimeEventBuffer)
		var failed atomic.Bool
		go func() {
			defer close(events)
			result, err := a.runtime.RunSkillFork(ctx, sess, skillstool.RunSkillArgs{
				Name: skillName,
				Task: task,
			}, runtime.NewChannelSink(events))
			switch {
			case errors.Is(err, runtime.ErrUnsupported):
				slog.WarnContext(ctx, "Runtime does not support fork-mode skills; skill not executed", "skill", skillName)
				failed.Store(true)
				a.sendEvent(ctx, runtime.Error(fmt.Sprintf("Skill %q cannot run: this runtime does not support fork-mode skills.", skillName)))
			case err != nil:
				slog.ErrorContext(ctx, "Failed to run fork-mode skill", "skill", skillName, "error", err)
				failed.Store(true)
				a.sendEvent(ctx, runtime.Error(fmt.Sprintf("Skill %q failed: %v", skillName, err)))
			case result != nil && result.IsError:
				failed.Store(true)
				a.sendEvent(ctx, runtime.Error(result.Output))
			}
		}()

		// sawStop tracks ANY StreamStoppedEvent forwarded here — unlike
		// forwardRunStreamEvents' root-only rule (#4136), every event on this
		// channel belongs to the fork's own sub-session, so a root-session
		// check would always be false here and synthesize a spurious
		// duplicate stop on every fork run, successful or not.
		var (
			sawStop       bool
			lastSessionID string
			agentName     string
		)
		for event := range events {
			if scoped, ok := event.(runtime.SessionScoped); ok {
				if id := scoped.GetSessionID(); id != "" {
					lastSessionID = id
				}
			}
			if name := event.GetAgentName(); name != "" {
				agentName = name
			}
			if _, ok := event.(*runtime.StreamStoppedEvent); ok {
				sawStop = true
			}

			if ctx.Err() != nil {
				if _, ok := event.(*runtime.StreamStoppedEvent); ok {
					// ctx is cancelled; detach cancellation but keep its trace
					// context so the stop event still reaches subscribers.
					a.sendEvent(context.WithoutCancel(ctx), event)
				}
				continue
			}
			a.sendEvent(ctx, event)
		}

		if !sawStop {
			a.synthesizeStreamStopped(ctx, cmp.Or(lastSessionID, sess.ID), agentName, failed.Load())
		}
	}()
}

// defaultRuntimeEventBuffer matches Summarize and Runtime.RunStream;
// wide enough that a fork-skill sub-session won't block the producer.
const defaultRuntimeEventBuffer = 100

// ResolveInput resolves the user input by trying skill commands first,
// then agent commands. Returns the resolved content ready to send to the agent.
func (a *App) ResolveInput(ctx context.Context, input string) string {
	if resolved, err := a.ResolveSkillCommand(ctx, input); err != nil {
		return fmt.Sprintf("Error loading skill: %v", err)
	} else if resolved != "" {
		return resolved
	}

	return a.ResolveCommand(ctx, input)
}

// CurrentAgentModel returns the model ID for the current agent.
// Returns the tracked model from AgentInfoEvent, or falls back to session overrides.
// Returns empty string if no model information is available (fail-open scenario).
func (a *App) CurrentAgentModel(ctx context.Context) string {
	if a.currentAgentModel != "" {
		return a.currentAgentModel
	}
	// Fallback to session overrides
	if a.session != nil {
		agentName := a.runtime.CurrentAgentName(ctx)
		if modelRef, ok := a.session.AgentModelOverride(agentName); ok {
			return modelRef
		}
	}
	return ""
}

// TrackCurrentAgentModel updates the tracked model ID for the current agent.
// This is called when AgentInfoEvent is received from the runtime.
func (a *App) TrackCurrentAgentModel(model string) {
	a.currentAgentModel = model
}

// CurrentMCPPrompts returns the available MCP prompts for the active agent
func (a *App) CurrentMCPPrompts(ctx context.Context) map[string]mcptools.PromptInfo {
	return a.runtime.CurrentMCPPrompts(ctx)
}

// ExecuteMCPPrompt executes an MCP prompt with provided arguments and returns the content
func (a *App) ExecuteMCPPrompt(ctx context.Context, promptName string, arguments map[string]string) (string, error) {
	return a.runtime.ExecuteMCPPrompt(ctx, promptName, arguments)
}

// ResolveCommand converts /command to its prompt text
func (a *App) ResolveCommand(ctx context.Context, userInput string) string {
	return runtime.ResolveCommand(ctx, a.runtime, userInput)
}

// LookupCommand parses userInput as a /command invocation and returns the
// matching command, the trailing arguments, and whether a match was found.
// Callers that want to act on command metadata (for example switching to a
// sub-agent declared via the `agent:` field) should call this before
// ResolveCommand to inspect the raw command.
func (a *App) LookupCommand(ctx context.Context, userInput string) (types.Command, string, bool) {
	return runtime.LookupCommand(ctx, a.runtime, userInput)
}

// EmitStartupInfo emits initial agent, team, and toolset information to the provided channel
func (a *App) EmitStartupInfo(ctx context.Context, events chan<- runtime.Event) {
	a.runtime.EmitStartupInfo(ctx, a.session, runtime.NewChannelSink(events))
}

// Run one agent loop
func (a *App) Run(ctx context.Context, cancel context.CancelFunc, message string, attachments []messages.Attachment) {
	ctx = a.operationContext(ctx)
	ctx = a.ensureEventContext(ctx)
	a.cancel = cancel
	sess := a.session

	go func() {
		release := a.acquireStreamGuard()
		defer release()
		if ctx.Err() != nil {
			return
		}

		if len(attachments) > 0 {
			multiContent := a.buildUserMultiContent(ctx, sess, message, attachments)
			sess.AddMessage(session.UserMessage(message, multiContent...))
		} else {
			sess.AddMessage(session.UserMessage(message))
		}
		a.maybeStartAutoTitle(ctx, sess)
		a.forwardRunStreamEvents(ctx, sess, a.runtime.RunStream(ctx, sess), nil)
	}()
}

// buildUserMultiContent assembles the MultiContent parts for a user message
// with attachments. It builds a single text string with the user's message
// and inlined text files — keeping everything in one text block ensures the
// model sees file content together with the message, rather than as separate
// content blocks — followed by any binary parts (images, PDFs, …).
func (a *App) buildUserMultiContent(ctx context.Context, sess *session.Session, message string, attachments []messages.Attachment) []chat.MessagePart {
	var textBuilder strings.Builder
	textBuilder.WriteString(message)

	// binaryParts holds non-text file parts (images, PDFs, etc.)
	var binaryParts []chat.MessagePart

	for _, att := range attachments {
		switch {
		case att.FilePath != "":
			// File-reference attachment: read and classify from disk.
			// Only remember the path on the session when the file actually
			// exists as a regular file — we don't want sub-agents to inherit
			// dangling references to directories or missing paths. The editor
			// resolves @-mentions to absolute paths before this point.
			if a.processFileAttachment(ctx, att, &textBuilder, &binaryParts) {
				sess.AddAttachedFile(att.FilePath)
			}
		case att.Content != "":
			// Inline content attachment (e.g. pasted text).
			a.processInlineAttachment(att, &textBuilder)
		case len(att.Data) > 0:
			// Binary inline content.
			doc, resizeMeta, procErr := chat.ProcessAttachmentWithMetadata(chat.MessagePart{
				Type: chat.MessagePartTypeDocument,
				Document: &chat.Document{
					Name:     att.Name,
					MimeType: att.MimeType,
					Source: chat.DocumentSource{
						InlineData: att.Data,
					},
				},
			})
			if procErr != nil {
				slog.WarnContext(ctx, "skipping inline attachment: processing failed", "name", att.Name, "error", procErr)
				a.sendEvent(ctx, runtime.Warning(fmt.Sprintf("Skipped attachment %s: %s", att.Name, procErr), ""))
				continue
			}
			if resizeMeta != nil {
				if note := chat.FormatDimensionNote(resizeMeta); note != "" {
					textBuilder.WriteString("\n")
					textBuilder.WriteString(note)
				}
			}
			binaryParts = append(binaryParts, chat.MessagePart{
				Type:     chat.MessagePartTypeDocument,
				Document: &doc,
			})
		default:
			slog.DebugContext(ctx, "skipping attachment with no file path, content, or data", "name", att.Name)
		}
	}

	multiContent := []chat.MessagePart{
		{Type: chat.MessagePartTypeText, Text: textBuilder.String()},
	}
	return append(multiContent, binaryParts...)
}

// processFileAttachment reads a file from disk, classifies it, and either
// appends its text content to textBuilder or adds a binary part to binaryParts.
// Returns true when the path resolved to a real, regular file that we attempted
// to surface to the model — even if the content itself was rejected (too
// large, unsupported MIME, transient read error, etc.). The boolean is meant
// for callers that want to record the path on the session for later reuse by
// sub-agents; we don't want those references to point at directories or
// missing files, but we do want them to cover "the agent has bigger tools
// than us" cases.
func (a *App) processFileAttachment(ctx context.Context, att messages.Attachment, textBuilder *strings.Builder, binaryParts *[]chat.MessagePart) bool {
	absPath := att.FilePath

	fi, err := os.Stat(absPath)
	if err != nil {
		var reason string
		switch {
		case os.IsNotExist(err):
			reason = "file does not exist"
		case os.IsPermission(err):
			reason = "permission denied"
		default:
			reason = fmt.Sprintf("cannot access file: %v", err)
		}
		slog.WarnContext(ctx, "skipping attachment", "path", absPath, "reason", reason)
		a.sendEvent(ctx, runtime.Warning(fmt.Sprintf("Skipped attachment %s: %s", att.Name, reason), ""))
		return false
	}

	if !fi.Mode().IsRegular() {
		slog.WarnContext(ctx, "skipping attachment: not a regular file", "path", absPath, "mode", fi.Mode().String())
		a.sendEvent(ctx, runtime.Warning(fmt.Sprintf("Skipped attachment %s: not a regular file", att.Name), ""))
		return false
	}

	const maxAttachmentSize = 100 * 1024 * 1024 // 100MB
	if fi.Size() > maxAttachmentSize {
		slog.WarnContext(ctx, "skipping attachment: file too large", "path", absPath, "size", fi.Size(), "max", maxAttachmentSize)
		a.sendEvent(ctx, runtime.Warning(fmt.Sprintf("Skipped attachment %s: file too large (max 100MB)", att.Name), ""))
		return true
	}

	mimeType := chat.DetectMimeType(absPath)

	switch {
	case chat.IsTextFile(absPath):
		if fi.Size() > chat.MaxInlineFileSize {
			slog.WarnContext(ctx, "skipping attachment: text file too large to inline", "path", absPath, "size", fi.Size(), "max", chat.MaxInlineFileSize)
			a.sendEvent(ctx, runtime.Warning(fmt.Sprintf("Skipped attachment %s: text file too large to inline (max 5MB)", att.Name), ""))
			return true
		}
		content, err := chat.ReadFileForInline(absPath)
		if err != nil {
			slog.WarnContext(ctx, "skipping attachment: failed to read file", "path", absPath, "error", err)
			a.sendEvent(ctx, runtime.Warning(fmt.Sprintf("Skipped attachment %s: failed to read file", att.Name), ""))
			return true
		}
		textBuilder.WriteString("\n\n")
		textBuilder.WriteString(content)

	case chat.IsSupportedMimeType(mimeType):
		// Route through ProcessAttachmentWithMetadata for normalised Document output.
		// For images this also returns resize metadata used to emit a dimension note.
		doc, resizeMeta, procErr := chat.ProcessAttachmentWithMetadata(chat.MessagePart{
			Type: chat.MessagePartTypeFile,
			File: &chat.MessageFile{Path: absPath, MimeType: mimeType},
		})
		if procErr != nil {
			slog.WarnContext(ctx, "skipping attachment: processing failed", "path", absPath, "error", procErr)
			a.sendEvent(ctx, runtime.Warning(fmt.Sprintf("Skipped attachment %s: %s", att.Name, procErr), ""))
			return true
		}
		// For images, emit a dimension note so the model can map coordinates back to the original.
		if resizeMeta != nil {
			if note := chat.FormatDimensionNote(resizeMeta); note != "" {
				textBuilder.WriteString("\n" + note)
			}
		}
		*binaryParts = append(*binaryParts, chat.MessagePart{
			Type:     chat.MessagePartTypeDocument,
			Document: &doc,
		})

	default:
		slog.WarnContext(ctx, "skipping attachment: unsupported file type", "path", absPath, "mime_type", mimeType)
		a.sendEvent(ctx, runtime.Warning(fmt.Sprintf("Skipped attachment %s: unsupported file type", att.Name), ""))
	}

	return true
}

// sendEvent sends an event to the TUI, respecting context cancellation to
// avoid blocking on the channel when the consumer has stopped reading.
func (a *App) sendEvent(ctx context.Context, event tea.Msg) {
	select {
	case <-a.eventsDone:
		return
	default:
	}
	if a.cancelRetiredElicitation(ctx, event) {
		return
	}
	select {
	case a.events <- a.stampEvent(ctx, operationEvent(ctx, event)):
	case <-ctx.Done():
	case <-a.eventsDone:
	}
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
// (below) already delivers every elicitation from rt exactly once, making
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
		sawRootError bool
		agentName    string
	)

	for event := range ch {
		isRoot := isRootSessionEvent(event, sess.ID)
		if isRoot {
			if name := event.GetAgentName(); name != "" {
				agentName = name
			}
			switch event.(type) {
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

		// Clear titleGenerating flag when title is generated (from server for remote runtime)
		// and suppress delayed/replayed remote title events superseded by a newer or manual title.
		if te, ok := event.(*runtime.SessionTitleEvent); ok && a.titleGen == nil && isRootSessionEvent(event, sess.ID) {
			a.titleGenerating.Store(false)
			a.forwardRemoteTitleEvent(ctx, sess, te)
			continue
		}

		a.sendEvent(ctx, event)

		// The sidebar shows "Generating title…" on StreamStarted whenever no
		// title has been generated yet. When local automatic title attempts
		// are exhausted (or no title job is running for an untitled session),
		// emit an empty completion right after StreamStarted so the spinner
		// does not stay stuck permanently.
		if _, ok := event.(*runtime.StreamStartedEvent); ok && a.titleGen != nil && isRootSessionEvent(event, sess.ID) && !a.IsTitleGenerating() && sess.TitleSnapshot() == "" {
			a.sendEvent(ctx, runtime.SessionTitle(sess.ID, ""))
		}
	}

	if !sawRootStop {
		a.synthesizeStreamStopped(ctx, sess.ID, agentName, sawRootError)
	}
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

// acquireStreamGuard locks a.streamGuard (set via WithStreamGuard) and
// returns the matching release func, or a no-op release when no guard is
// attached (a bare App with no SessionManager to race against). Callers must
// hold the lock for the entire direct RunStream call — acquire it before
// mutating the session and defer the release only after the stream ends —
// mirroring the order SessionManager.RunSession already uses so a concurrent
// AddMessage/UpdateMessage/RunSession sees this stream as busy the same way
// (#3590).
func (a *App) acquireStreamGuard() func() {
	if a.streamGuard == nil {
		return func() {}
	}
	a.streamGuard.Lock()
	return a.streamGuard.Unlock
}

// processInlineAttachment handles content that is already in memory (e.g. pasted
// text). The content is appended to textBuilder wrapped in an XML tag for context.
func (a *App) processInlineAttachment(att messages.Attachment, textBuilder *strings.Builder) {
	textBuilder.WriteString("\n\n")
	fmt.Fprintf(textBuilder, "<attached_file path=%q>\n%s\n</attached_file>", att.Name, att.Content)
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
	ctx = a.operationContext(ctx)
	ctx = a.ensureEventContext(ctx)
	a.cancel = cancel
	sess := a.session

	go func() {
		release := a.acquireStreamGuard()
		defer release()
		if ctx.Err() != nil {
			return
		}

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
	}()
}

// RunWithMessage runs the agent loop with a pre-constructed message.
// This is used for special cases like image attachments.
func (a *App) RunWithMessage(ctx context.Context, cancel context.CancelFunc, msg *session.Message) {
	ctx = a.operationContext(ctx)
	ctx = a.ensureEventContext(ctx)
	a.cancel = cancel
	sess := a.session

	go func() {
		release := a.acquireStreamGuard()
		defer release()
		if ctx.Err() != nil {
			return
		}

		sess.AddMessage(msg)
		a.maybeStartAutoTitle(ctx, sess)
		a.forwardRunStreamEvents(ctx, sess, a.runtime.RunStream(ctx, sess), nil)
	}()
}

func (a *App) RunBangCommand(ctx context.Context, command string) {
	ctx = a.ensureEventContext(ctx)
	command = strings.TrimSpace(command)
	if command == "" {
		a.sendEvent(ctx, runtime.ShellOutput("Error: empty command"))
		return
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
	a.sendEvent(ctx, messages.SendMsg{Content: content})
}

// SubscribeWith subscribes to app events using a custom send function.
// Multiple concurrent subscribers are supported: a single fan-out goroutine
// drains the throttled event stream and dispatches a copy to each one.
// Slow subscribers drop events rather than block the bus.
func (a *App) SubscribeWith(ctx context.Context, send func(tea.Msg)) {
	ch := make(chan tea.Msg, subscriberBufferSize)
	sub := &eventSubscriber{ch: ch}
	a.addSubscriber(sub)
	defer a.removeSubscriber(sub)

	a.fanoutOnce.Do(a.startFanOut)

	for {
		select {
		case <-ctx.Done():
			return
		case <-a.eventsDone:
			return
		case msg := <-ch:
			send(msg)
		}
	}
}

// SubscribeReliable delivers every event in order, buffering without a size
// limit while send is blocked. Use it for the TUI: dropped deltas cannot recover.
// Cancellation discards pending events; send must unblock when ctx is canceled.
func (a *App) SubscribeReliable(ctx context.Context, send func(tea.Msg), opts ...SubscribeOption) {
	queue := newEventQueue()
	sub := &eventSubscriber{queue: queue}
	for _, opt := range opts {
		opt(sub)
	}
	a.addSubscriber(sub)
	if sub.registered != nil {
		sub.registered()
	}
	cleanup := func() {
		queue.close()
		a.removeSubscriber(sub)
	}
	finished := make(chan struct{})
	defer close(finished)
	defer cleanup()
	go func() {
		select {
		case <-ctx.Done():
		case <-a.eventsDone:
		case <-finished:
			return
		}
		cleanup()
	}()

	a.fanoutOnce.Do(a.startFanOut)

	for {
		msg, ok := queue.next(ctx, a.eventsDone)
		if !ok {
			return
		}
		send(msg)
	}
}

const subscriberBufferSize = 1024

func (a *App) addSubscriber(sub *eventSubscriber) {
	a.subsMu.Lock()
	defer a.subsMu.Unlock()
	a.subs = append(a.subs, sub)
}

func (a *App) removeSubscriber(sub *eventSubscriber) {
	a.subsMu.Lock()
	defer a.subsMu.Unlock()
	a.subs = slices.DeleteFunc(a.subs, func(s *eventSubscriber) bool { return s == sub })
}

// startFanOut runs once per App. It throttles the raw events channel and
// scatters every message to all currently-registered subscribers. Reliable
// subscribers queue every event; best-effort subscribers drop on overflow.
// Turn boundaries evict the oldest pending best-effort delivery to preserve
// turn accounting even when that subscriber falls behind.
func (a *App) startFanOut() {
	throttled := a.throttleEvents(a.ctx(), a.events)
	go func() {
		for msg := range throttled {
			generation := a.eventGeneration.Load()
			if stamped, ok := msg.(generationEvent); ok {
				generation = stamped.generation
				if stamped.generation != a.eventGeneration.Load() {
					continue
				}
				msg = stamped.inner
			}
			a.subsMu.Lock()
			subs := slices.Clone(a.subs)
			a.subsMu.Unlock()
			for _, sub := range subs {
				delivery := msg
				if sub.prepareGeneration != nil {
					delivery = sub.prepareGeneration(msg, generation)
					if delivery == nil {
						continue
					}
				}
				if sub.prepare != nil {
					delivery = sub.prepare(msg)
					if delivery == nil {
						continue
					}
				}
				if sub.queue != nil {
					sub.queue.pushGeneration(delivery, generation)
					continue
				}
				ch := sub.ch
				select {
				case ch <- msg:
				default:
					if !isTurnBoundaryEvent(msg) {
						slog.Warn("app: subscriber buffer full, dropping event")
						continue
					}
					// Evict the oldest pending message (racing the subscriber's
					// own receive is fine: either way a slot frees up), then
					// retry once. Still full means the subscriber is wedged;
					// drop as before rather than block the fan-out.
					select {
					case <-ch:
					default:
					}
					select {
					case ch <- msg:
					default:
						slog.Warn("app: subscriber buffer full, dropping turn-boundary event")
					}
				}
			}
		}
	}()
}

// isTurnBoundaryEvent reports whether msg is one of the events consumers use
// to track turn state (running/waiting/failed/paused) and identity (title).
// These are low-frequency and keep best-effort consumers' turn accounting
// usable on overflow. Content deltas are also irrecoverable; TUI consumers
// must use SubscribeReliable instead.
func isTurnBoundaryEvent(msg tea.Msg) bool {
	switch msg.(type) {
	case *runtime.StreamStartedEvent,
		*runtime.StreamStoppedEvent,
		*runtime.UserMessageEvent,
		*runtime.ErrorEvent,
		*runtime.PausedEvent,
		*runtime.SessionTitleEvent:
		return true
	default:
		return false
	}
}

// Resume resumes the runtime with the given confirmation request
func (a *App) Resume(req runtime.ResumeRequest) {
	a.runtime.Resume(a.ctx(), req)
}

// Steer queues a user message for mid-turn injection into the running agent.
func (a *App) Steer(ctx context.Context, msg runtime.QueuedMessage) error {
	return a.runtime.Steer(ctx, msg)
}

// FollowUp queues a user message for a separate turn after the current turn.
func (a *App) FollowUp(ctx context.Context, msg runtime.QueuedMessage) error {
	return a.runtime.FollowUp(ctx, msg)
}

// CancelPendingMessage withdraws a queued steer or follow-up before the runtime
// consumes it. Runtimes without queue cancellation support return false.
func (a *App) CancelPendingMessage(ctx context.Context, msg runtime.QueuedMessage, followUp bool) bool {
	canceler, ok := a.runtime.(runtime.PendingMessageCanceler)
	if !ok {
		return false
	}
	if followUp {
		return canceler.CancelFollowUp(ctx, msg.ID)
	}
	return canceler.CancelSteer(ctx, msg.ID)
}

// SteerMessage resolves attachments into message parts and queues the result
// for mid-turn injection into the running agent.
func (a *App) SteerMessage(ctx context.Context, content string, attachments []messages.Attachment) error {
	_, err := a.QueueSteerMessage(ctx, content, attachments)
	return err
}

// QueueSteerMessage is SteerMessage with the queue entry returned for cancellation.
func (a *App) QueueSteerMessage(ctx context.Context, content string, attachments []messages.Attachment) (runtime.QueuedMessage, error) {
	return a.QueueSteerMessageForSession(ctx, a.session, content, attachments)
}

// QueueSteerMessageForSession uses the caller's session snapshot during asynchronous attachment resolution.
func (a *App) QueueSteerMessageForSession(ctx context.Context, sess *session.Session, content string, attachments []messages.Attachment) (runtime.QueuedMessage, error) {
	msg, err := a.prepareQueuedMessage(ctx, sess, content, attachments)
	if err != nil {
		return msg, err
	}
	return msg, a.runtime.Steer(ctx, msg)
}

// FollowUpMessage resolves attachments and queues a message for a separate turn
// after the current agent turn finishes.
func (a *App) FollowUpMessage(ctx context.Context, content string, attachments []messages.Attachment) error {
	_, err := a.QueueFollowUpMessage(ctx, content, attachments)
	return err
}

// QueueFollowUpMessage is FollowUpMessage with the queue entry returned for cancellation.
func (a *App) QueueFollowUpMessage(ctx context.Context, content string, attachments []messages.Attachment) (runtime.QueuedMessage, error) {
	return a.QueueFollowUpMessageForSession(ctx, a.session, content, attachments)
}

// QueueFollowUpMessageForSession uses the caller's session snapshot during asynchronous attachment resolution.
func (a *App) QueueFollowUpMessageForSession(ctx context.Context, sess *session.Session, content string, attachments []messages.Attachment) (runtime.QueuedMessage, error) {
	msg, err := a.prepareQueuedMessage(ctx, sess, content, attachments)
	if err != nil {
		return msg, err
	}
	return msg, a.runtime.FollowUp(ctx, msg)
}

func (a *App) prepareQueuedMessage(ctx context.Context, sess *session.Session, content string, attachments []messages.Attachment) (runtime.QueuedMessage, error) {
	msg := runtime.QueuedMessage{ID: uuid.NewV4().String(), Content: content}
	if err := ctx.Err(); err != nil {
		return msg, err
	}
	if len(attachments) > 0 {
		msg.MultiContent = a.buildUserMultiContent(ctx, sess, content, attachments)
	}
	return msg, ctx.Err()
}

// TogglePause toggles whether the runtime loop is paused at iteration
// boundaries. The second return value is false if the underlying runtime
// doesn't support pausing (e.g. remote runtimes), in which case the first
// return value is meaningless.
func (a *App) TogglePause() (paused, supported bool) {
	p, err := a.runtime.TogglePause(a.ctx())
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

func (a *App) NewSession() {
	a.RetireEvents()
	if a.cancel != nil {
		a.cancel()
		a.cancel = nil
	}
	// Preserve user-controlled session flags
	// so they don't reset to default on /new
	var opts []session.Opt
	var priorPolicy session.SafetyPolicy
	if a.session != nil {
		// WithSafetyPolicy("") is a no-op, so a legacy session (no explicit
		// mode) keeps relying on the ToolsApproved flag alone; an explicit
		// strict/balanced choice — which leaves ToolsApproved=false — must be
		// carried over here or /new silently falls back to legacy behavior.
		opts = append(opts,
			session.WithToolsApproved(a.session.ToolsApproved),
			session.WithSafetyPolicy(a.session.GetSafetyPolicy()),
			session.WithHideToolResults(a.session.HideToolResults),
			session.WithWorkingDir(a.session.WorkingDir),
		)
		priorPolicy = a.session.GetPriorSafetyPolicy()
	}
	// There is no WithPriorSafetyPolicy option; writing the field before the
	// session is published via a.session keeps the write on an unshared
	// value, so it is safe. Preserving the toggle memory keeps an autonomous
	// escalation able to toggle back to its prior mode.
	sess := session.New(opts...)
	sess.PriorSafetyPolicy = priorPolicy
	a.session = sess
	a.setActiveTitleSession(sess)
	// Clear first message so it won't be re-sent on re-init
	a.firstMessage = nil
	a.firstMessageAttach = ""

	// Re-emit startup info so the sidebar shows agent/tools info in the new session
	a.reEmitStartupInfo(a.ctx())
}

// reEmitStartupInfo resets and re-emits startup info (agent, team, tools)
// through the events channel so the sidebar updates.
func (a *App) reEmitStartupInfo(ctx context.Context) {
	ctx = a.ensureEventContext(ctx)
	a.runtime.ResetStartupInfo()
	// Snapshot before handing off to the background goroutine so a later
	// ReplaceSession cannot race with this read.
	sess := a.session
	a.pumpToEvents(ctx, func(sink runtime.EventSink) {
		a.runtime.EmitStartupInfo(ctx, sess, sink)
	})
}

// pumpToEvents runs emit (which produces events into the supplied sink) in a
// background goroutine and forwards everything it emits to the app's events
// channel, without blocking the caller.
func (a *App) pumpToEvents(ctx context.Context, emit func(runtime.EventSink)) {
	go func() {
		ch := make(chan runtime.Event, 10)
		go func() {
			defer close(ch)
			emit(runtime.NewChannelSink(ch))
		}()
		for event := range ch {
			if ctx.Err() != nil {
				continue
			}
			select {
			case a.events <- a.stampEvent(ctx, event):
			case <-ctx.Done():
			case <-a.eventsDone:
			default:
			}
		}
	}()
}

func (a *App) Session() *session.Session {
	return a.session
}

// contextBreakdownProvider is an optional runtime capability: computing the
// estimated context-window composition for a session. Only the local runtime
// (which holds the agent and its tools) implements it; remote runtimes
// don't, so the /context dialog reports the feature as unavailable.
type contextBreakdownProvider interface {
	ContextBreakdown(ctx context.Context, sess *session.Session) (*runtime.ContextBreakdown, error)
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
	ctx = a.ensureEventContext(ctx)
	compactor, ok := a.runtime.(liveSessionCompactor)
	if !ok {
		return fmt.Errorf("targeted session compaction: %w", runtime.ErrUnsupported)
	}
	sink := runtime.EventSinkFunc(func(event runtime.Event) {
		a.sendEvent(ctx, event)
	})
	return compactor.CompactLiveSession(ctx, sessionID, additionalPrompt, sink)
}

// AttachedFiles returns the current session's attached file paths, the same
// inventory DropAttachedFile resolves against. Backs /drop argument
// completion; nil when there is no active session. Attachments are
// in-memory client-side session state, so this works on remote runtimes too.
func (a *App) AttachedFiles() []string {
	sess := a.Session()
	if sess == nil {
		return nil
	}
	return sess.AttachedFilesSnapshot()
}

// DropAttachedFile removes a file from the current session's attached files
// and returns the absolute path that was dropped. The path is resolved
// against the session's attachment list: exact match first, then the
// absolute form of a relative path, then a unique base-name match. Dropping
// stops the file from being propagated to future sub-agent delegations and
// skill prompts; content already inlined in past messages is unaffected.
//
// Attached files are in-memory session state (recording them never touches
// the store either), so the store sync afterwards is best-effort: it only
// refreshes stores that snapshot the attachment list and a failure does not
// undo the drop.
func (a *App) DropAttachedFile(ctx context.Context, path string) (string, error) {
	sess := a.Session()
	if sess == nil {
		return "", errors.New("no active session")
	}
	resolved, err := resolveAttachedFile(sess.AttachedFilesSnapshot(), path)
	if err != nil {
		return "", err
	}
	if !sess.RemoveAttachedFile(resolved) {
		return "", fmt.Errorf("file is not attached to this session: %s", resolved)
	}
	if store := a.runtime.SessionStore(); store != nil {
		if err := store.UpdateSession(ctx, sess); err != nil {
			slog.WarnContext(ctx, "Failed to sync session store after dropping attachment", "session_id", sess.ID, "path", resolved, "error", err)
		}
	}
	return resolved, nil
}

// resolveAttachedFile maps user input to one recorded attachment path.
func resolveAttachedFile(attached []string, path string) (string, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return "", errors.New("no file specified")
	}
	if len(attached) == 0 {
		return "", errors.New("no files are attached to this session")
	}
	if slices.Contains(attached, path) {
		return path, nil
	}
	if abs, err := filepath.Abs(path); err == nil && slices.Contains(attached, abs) {
		return abs, nil
	}
	var matches []string
	for _, candidate := range attached {
		if filepath.Base(candidate) == path {
			matches = append(matches, candidate)
		}
	}
	switch len(matches) {
	case 1:
		return matches[0], nil
	case 0:
		return "", fmt.Errorf("file is not attached to this session: %s", path)
	default:
		return "", fmt.Errorf("%q matches %d attached files, use the full path", path, len(matches))
	}
}

// PermissionsInfo returns combined permissions info from team and session.
// Returns nil if no permissions are configured at either level.
func (a *App) PermissionsInfo() *runtime.PermissionsInfo {
	// Get team-level permissions from runtime
	teamPerms := a.runtime.PermissionsInfo()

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

// SwitchAgent switches the currently active agent for subsequent user messages
func (a *App) SwitchAgent(agentName string) error {
	// Called from the Bubble Tea event loop, which has no context; this is
	// a TUI-root boundary.
	return a.runtime.SetCurrentAgent(a.ctx(), agentName)
}

// SetCurrentAgentModel sets the model for the current agent and persists
// the override in the session. Returns an error if model switching is not
// supported by the runtime (e.g., remote runtimes).
// Pass an empty modelRef to clear the override and use the agent's default model.
func (a *App) SetCurrentAgentModel(ctx context.Context, modelRef string) error {
	agentName := a.runtime.CurrentAgentName(ctx)

	// Set the model override on the runtime (empty modelRef clears the override)
	if err := a.runtime.SetAgentModel(ctx, agentName, modelRef); err != nil {
		if errors.Is(err, runtime.ErrUnsupported) {
			return errors.New("model switching not supported by this runtime")
		}
		return err
	}

	a.session.SetAgentModelOverride(agentName, modelRef)
	if modelRef == "" {
		slog.DebugContext(ctx, "Cleared model override from session", "session_id", a.session.ID, "agent", agentName)
	} else {
		slog.DebugContext(ctx, "Set model override in session", "session_id", a.session.ID, "agent", agentName, "model", modelRef)
	}

	// Persist the session
	if store := a.runtime.SessionStore(); store != nil {
		if err := store.UpdateSession(ctx, a.session); err != nil {
			return fmt.Errorf("failed to persist model override: %w", err)
		}
		overrides, _ := a.session.ModelStateSnapshot()
		slog.DebugContext(ctx, "Persisted session with model override", "session_id", a.session.ID, "overrides", overrides)
	}

	// Re-emit startup info so the sidebar updates with the new model
	a.reEmitStartupInfo(ctx)

	return nil
}

// CycleAgentThinkingLevel advances the current agent's thinking-effort level
// to the next value in its provider's cycle and returns the newly selected
// level. The change applies to the running session only (it is not persisted
// as a model override). Returns an error wrapping [runtime.ErrUnsupported]
// when the runtime or model cannot cycle thinking levels.
func (a *App) CycleAgentThinkingLevel(ctx context.Context) (effort.Level, error) {
	agentName := a.runtime.CurrentAgentName(ctx)
	level, err := a.runtime.CycleAgentThinkingLevel(ctx, agentName)
	if err != nil {
		return "", err
	}
	// Refresh only the agent/team info so the sidebar reflects the updated
	// thinking level. We intentionally avoid reEmitStartupInfo here: it would
	// re-run tool discovery and make the sidebar's tool count flicker.
	a.refreshAgentInfo(ctx)
	return level, nil
}

// SetAgentThinkingLevel sets the current agent's thinking-effort level to the
// requested value and returns the applied level. Like
// [App.CycleAgentThinkingLevel], the change applies to the running session
// only. Returns an error wrapping [runtime.ErrUnsupported] when the runtime
// or model cannot switch thinking levels.
func (a *App) SetAgentThinkingLevel(ctx context.Context, level effort.Level) (effort.Level, error) {
	agentName := a.runtime.CurrentAgentName(ctx)
	applied, err := a.runtime.SetAgentThinkingLevel(ctx, agentName, level)
	if err != nil {
		return "", err
	}
	a.refreshAgentInfo(ctx)
	return applied, nil
}

// refreshAgentInfo pushes fresh agent and team info through the events channel
// without re-running the heavier startup steps (tool discovery, token usage).
func (a *App) refreshAgentInfo(ctx context.Context) {
	a.pumpToEvents(ctx, func(sink runtime.EventSink) {
		a.runtime.EmitAgentInfo(ctx, sink)
	})
}

// RefreshModelsCatalog forces a refetch of the models.dev catalog that
// backs catalog-driven model discovery. Refreshing is an optional
// runtime capability: only the local runtime exposes it, so remote
// runtimes report [runtime.ErrUnsupported].
func (a *App) RefreshModelsCatalog(ctx context.Context) error {
	refresher, ok := a.runtime.(interface {
		RefreshModelsCatalog(ctx context.Context) error
	})
	if !ok {
		return runtime.ErrUnsupported
	}
	return refresher.RefreshModelsCatalog(ctx)
}

// AvailableModels returns the list of models available for selection.
// Returns nil if model switching is not supported.
func (a *App) AvailableModels(ctx context.Context) []modelcatalog.ModelChoice {
	start := time.Now()
	if !a.runtime.SupportsModelSwitching() {
		slog.DebugContext(ctx, "App available models skipped; model switching unsupported", "duration", time.Since(start))
		return nil
	}

	agentName := a.runtime.CurrentAgentName(ctx)
	currentRef := ""
	var customRefs []string
	if a.session != nil {
		var overrides map[string]string
		overrides, customRefs = a.session.ModelStateSnapshot()
		currentRef = overrides[agentName]
	}

	runtimeStart := time.Now()
	baseModels := a.runtime.AvailableModels(ctx)
	runtimeDuration := time.Since(runtimeStart)
	decorateStart := time.Now()
	models := modelcatalog.DecorateModelChoices(baseModels, currentRef, customRefs)
	slog.DebugContext(ctx, "App available models completed",
		"duration", time.Since(start),
		"runtime_duration", runtimeDuration,
		"decorate_duration", time.Since(decorateStart),
		"base_models", len(baseModels),
		"models", len(models),
		"custom_refs", len(customRefs),
		"agent", agentName,
	)
	return models
}

// SupportsModelSwitching returns true if the runtime supports model switching.
func (a *App) SupportsModelSwitching() bool {
	return a.runtime.SupportsModelSwitching()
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
		events := make(chan runtime.Event, 100)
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

func (a *App) PlainTextTranscript() string {
	return transcript.PlainText(a.session)
}

// SessionStore returns the session store for browsing/loading sessions.
// Returns nil if no session store is configured.
func (a *App) SessionStore() session.Store {
	return a.runtime.SessionStore()
}

// ReplaceSession replaces the current session with the given session.
// This is used when loading a past session. It also re-emits startup info
// so the sidebar displays the agent and tool information.
// If the session has stored model overrides, they are applied to the runtime.
func (a *App) ReplaceSession(ctx context.Context, sess *session.Session) {
	a.RetireEvents()
	if a.cancel != nil {
		a.cancel()
		a.cancel = nil
	}
	a.session = sess
	a.setActiveTitleSession(sess)
	// Clear first message so it won't be re-sent on re-init
	a.firstMessage = nil
	a.firstMessageAttach = ""

	// Apply any stored model overrides from the session
	a.applySessionModelOverrides(ctx, sess)

	// Reset and re-emit startup info so the sidebar shows agent/tools info
	a.reEmitStartupInfo(ctx)
}

// applySessionModelOverrides applies any stored model overrides from a loaded session.
func (a *App) applySessionModelOverrides(ctx context.Context, sess *session.Session) {
	overrides, _ := sess.ModelStateSnapshot()
	if len(overrides) == 0 {
		slog.DebugContext(ctx, "No model overrides to apply from session", "session_id", sess.ID)
		return
	}

	// Check if runtime supports model switching
	if !a.runtime.SupportsModelSwitching() {
		slog.DebugContext(ctx, "Runtime does not support model switching, skipping overrides")
		return
	}

	slog.DebugContext(ctx, "Applying model overrides from session", "session_id", sess.ID, "overrides", overrides)
	for agentName, modelRef := range overrides {
		if err := a.runtime.SetAgentModel(ctx, agentName, modelRef); err != nil {
			// Log but don't fail - the session can still be used with default models
			slog.WarnContext(ctx, "Failed to apply model override from session", "agent", agentName, "model", modelRef, "error", err)
			a.sendEvent(ctx, runtime.Warning(fmt.Sprintf("Failed to apply model override for agent %q: %v", agentName, err), agentName))
		} else {
			slog.InfoContext(ctx, "Applied model override from session", "agent", agentName, "model", modelRef)
		}
	}
}

// throttleEvents buffers and merges rapid events to prevent UI flooding
func (a *App) throttleEvents(ctx context.Context, in <-chan tea.Msg) <-chan tea.Msg {
	out := make(chan tea.Msg, 128)

	go func() {
		defer close(out)

		var buffer []tea.Msg
		var timerCh <-chan time.Time

		flush := func() {
			for _, msg := range a.mergeEvents(buffer) {
				select {
				case out <- msg:
				case <-ctx.Done():
					return
				case <-a.eventsDone:
					return
				}
			}
			buffer = buffer[:0]
			timerCh = nil
		}

		for {
			select {
			case <-ctx.Done():
				return
			case <-a.eventsDone:
				return

			case msg, ok := <-in:
				if !ok {
					return
				}

				buffer = append(buffer, msg)
				if a.shouldThrottle(msg) {
					if timerCh == nil {
						timerCh = time.After(a.throttleDuration)
					}
				} else {
					flush()
				}

			case <-timerCh:
				flush()
			}
		}
	}()

	return out
}

// shouldThrottle determines if an event should be buffered/throttled
func (a *App) shouldThrottle(msg tea.Msg) bool {
	if stamped, ok := msg.(generationEvent); ok {
		msg = stamped.inner
	}
	return eventmerge.Mergeable(msg)
}

// mergeEvents merges consecutive similar events to reduce UI updates. Events
// of different generations are never merged together.
func (a *App) mergeEvents(events []tea.Msg) []tea.Msg {
	result := make([]tea.Msg, 0, len(events))

	for i := 0; i < len(events); {
		first, ok := events[i].(generationEvent)
		n := i + 1
		if !ok {
			for n < len(events) {
				if _, stamped := events[n].(generationEvent); stamped {
					break
				}
				n++
			}
			result = append(result, eventmerge.Merge(events[i:n])...)
			i = n
			continue
		}

		run := []tea.Msg{first.inner}
		for ; n < len(events); n++ {
			next, ok := events[n].(generationEvent)
			if !ok || next.generation != first.generation {
				break
			}
			run = append(run, next.inner)
		}
		for _, merged := range eventmerge.Merge(run) {
			result = append(result, generationEvent{generation: first.generation, inner: merged})
		}
		i = n
	}

	return result
}

// ExportHTML exports the current session as a standalone HTML file.
// If filename is empty, a default name based on the session title and timestamp is used.
func (a *App) ExportHTML(ctx context.Context, filename string) (string, error) {
	agentInfo := a.runtime.CurrentAgentInfo(ctx)
	return export.SessionToFile(a.session, agentInfo.Description, filename)
}

// ErrTitleGenerating is returned when attempting to regenerate a title while generation is in progress.
var ErrTitleGenerating = errors.New("title generation in progress, please wait")

// UpdateSessionTitle updates the current session's title manually and persists it.
// Manual edits always win over in-flight automatic or manual title jobs, cancelling
// any background generation for this session and freezing the title against future
// automatic overwrites. It works with both local and remote runtimes.
func (a *App) UpdateSessionTitle(ctx context.Context, title string) error {
	if a.session == nil {
		return errors.New("no active session")
	}
	sess := a.session
	before := sess.TitleState()

	// Cancel and invalidate any in-flight title job for this session.
	a.cancelTitleJob(sess.ID)

	// Persist the title through the runtime (which marks it manual and bumps
	// its title version).
	if err := a.runtime.UpdateSessionTitle(ctx, sess, title); err != nil {
		return fmt.Errorf("failed to update session title: %w", err)
	}
	// Fallback only for bare runtimes/mocks that assign sess.Title without
	// advancing titleVersion; never overwrite a newer concurrent manual commit.
	after := sess.TitleState()
	if after.Version == before.Version && (after.Source != session.TitleSourceManual || after.Title != title) {
		sess.SetTitle(title)
		after = sess.TitleState()
	}

	// Emit a SessionTitleEvent ordered with any in-flight background commit.
	a.publishTitleEvent(ctx, sess, after.Version, after.Title, true)
	return nil
}

// IsTitleGenerating returns true if title generation is currently in progress.
func (a *App) IsTitleGenerating() bool {
	return a.titleGenerating.Load()
}

func (a *App) setActiveTitleSession(sess *session.Session) {
	a.titleMu.Lock()
	defer a.titleMu.Unlock()
	a.activeTitleSession = sess
	if sess == nil {
		a.activeTitleSessionID = ""
		a.titleGenerating.Store(false)
		return
	}
	a.activeTitleSessionID = sess.ID
	job := a.titleInFlight[sess.ID]
	a.titleGenerating.Store(job != nil && job.showSpinner)
}

func (a *App) currentTitleSession() *session.Session {
	a.titleMu.Lock()
	sess := a.activeTitleSession
	a.titleMu.Unlock()
	if sess != nil {
		return sess
	}
	return a.session
}

func (a *App) startTitleJob(parentCtx context.Context, sessionID string, showSpinner, cancelBackground bool) (context.Context, *titleJob, bool) {
	a.titleMu.Lock()
	var prevCancel context.CancelFunc
	if a.titleInFlight != nil {
		if existing := a.titleInFlight[sessionID]; existing != nil {
			if !cancelBackground || existing.showSpinner {
				a.titleMu.Unlock()
				return nil, nil, false
			}
			prevCancel = existing.cancel
			delete(a.titleInFlight, sessionID)
		}
	}
	isActive := a.activeTitleSessionID == sessionID || a.activeTitleSessionID == ""
	if showSpinner && isActive && a.titleGenerating.Load() {
		a.titleMu.Unlock()
		return nil, nil, false
	}
	if a.titleInFlight == nil {
		a.titleInFlight = make(map[string]*titleJob)
	}
	jobCtx, cancel := context.WithCancel(parentCtx)
	job := &titleJob{cancel: cancel, showSpinner: showSpinner}
	a.titleInFlight[sessionID] = job
	if showSpinner && isActive {
		a.titleGenerating.Store(true)
	}
	a.titleMu.Unlock()

	if prevCancel != nil {
		prevCancel()
	}
	return jobCtx, job, true
}

func (a *App) finishTitleJob(sessionID string, job *titleJob) {
	if job != nil && job.cancel != nil {
		job.cancel()
	}
	a.titleMu.Lock()
	defer a.titleMu.Unlock()
	if a.titleInFlight != nil && a.titleInFlight[sessionID] == job {
		delete(a.titleInFlight, sessionID)
		if a.activeTitleSessionID == sessionID || a.activeTitleSessionID == "" {
			a.titleGenerating.Store(false)
		}
	}
}

func (a *App) cancelTitleJob(sessionID string) {
	a.titleMu.Lock()
	var job *titleJob
	if a.titleInFlight != nil {
		job = a.titleInFlight[sessionID]
		delete(a.titleInFlight, sessionID)
	}
	if a.activeTitleSessionID == sessionID || a.activeTitleSessionID == "" {
		a.titleGenerating.Store(false)
	}
	a.titleMu.Unlock()

	if job != nil && job.cancel != nil {
		job.cancel()
	}
}

func (a *App) publishTitleEvent(ctx context.Context, sess *session.Session, expectedVersion int64, title string, isManual bool) {
	if !isManual && a.beforePublishTitleEvent != nil {
		a.beforePublishTitleEvent()
	}
	a.titleEventMu.Lock()
	defer a.titleEventMu.Unlock()
	source := session.TitleSourceAuto
	if !isManual {
		if ctx.Err() != nil {
			return
		}
		st := sess.TitleState()
		if st.Source == session.TitleSourceManual || st.Version != expectedVersion {
			return
		}
	} else {
		source = session.TitleSourceManual
		if st := sess.TitleState(); st.Version != expectedVersion {
			return
		}
	}
	a.sendEvent(ctx, runtime.SessionTitleVersioned(sess.ID, title, expectedVersion, source))
}

func (a *App) forwardBackgroundEvent(ctx context.Context, event runtime.Event) {
	if te, ok := event.(*runtime.SessionTitleEvent); ok && a.titleGen == nil {
		sess := a.currentTitleSession()
		if sess != nil && isRootSessionEvent(event, sess.ID) {
			a.titleGenerating.Store(false)
			a.forwardRemoteTitleEvent(ctx, sess, te)
			return
		}
	}
	a.sendEvent(ctx, event)
}

func (a *App) forwardRemoteTitleEvent(ctx context.Context, sess *session.Session, te *runtime.SessionTitleEvent) {
	a.titleEventMu.Lock()
	defer a.titleEventMu.Unlock()
	if !sess.SyncRemoteTitleEvent(te.Title, te.Version, te.Source) {
		return
	}
	a.sendEvent(ctx, te)
}

func (a *App) supportsTitleRefinement() bool {
	refiner, ok := a.titleGen.(titleRefiner)
	return ok && refiner.SupportsRefinement()
}

func (a *App) titleCandidateCount(source session.TitleSource) int {
	counter, ok := a.titleGen.(titleCandidateCounter)
	if !ok {
		return 1
	}
	if source == session.TitleSourceAuto {
		return max(1, counter.ModelCount())
	}
	return max(1, counter.CandidateCount())
}

func (a *App) claimAutoTitleAttempt(ctx context.Context, sess *session.Session, userTurns int, supportsRefinement bool, candidateCount int) (session.TitleAttemptClaim, bool) {
	if a.runtime != nil {
		if store := a.runtime.SessionStore(); store != nil {
			if tsStore, ok := store.(session.TitleStateStore); ok {
				claim, claimed, err := tsStore.ClaimAutoTitleAttempt(ctx, sess, userTurns, supportsRefinement, candidateCount)
				if err == nil {
					return claim, claimed
				}
				slog.DebugContext(ctx, "Failed to claim automatic title attempt", "session_id", sess.ID, "error", err)
				return session.TitleAttemptClaim{}, false
			}
		}
	}
	return sess.ClaimAutoTitleAttempt(userTurns, supportsRefinement, candidateCount)
}

func (a *App) settleAutoTitleAttempt(ctx context.Context, sess *session.Session, claim session.TitleAttemptClaim, actualModelCalls int) {
	settleCtx := context.WithoutCancel(ctx)
	if a.runtime != nil {
		if store := a.runtime.SessionStore(); store != nil {
			if tsStore, ok := store.(session.TitleStateStore); ok {
				err := tsStore.SettleAutoTitleAttempt(settleCtx, sess, claim, actualModelCalls)
				if err == nil {
					return
				}
				if claim.StoreClaimed {
					if !errors.Is(err, session.ErrNotFound) {
						slog.DebugContext(settleCtx, "Failed to settle automatic title model calls", "session_id", sess.ID, "model_calls", actualModelCalls, "error", err)
					}
					return
				}
				if !errors.Is(err, session.ErrNotFound) {
					slog.DebugContext(settleCtx, "Failed to settle automatic title model calls", "session_id", sess.ID, "model_calls", actualModelCalls, "error", err)
					sess.SettleAutoTitleAttempt(claim, actualModelCalls)
					return
				}
			}
		}
	}
	sess.SettleAutoTitleAttempt(claim, actualModelCalls)
}

func (a *App) commitAutoTitle(ctx context.Context, sess *session.Session, claim session.TitleAttemptClaim, title string, changed bool, modelCalls int) (session.TitleState, bool) {
	// If the job was canceled before commit (e.g. concurrent manual edit),
	// never apply the title, but still settle the completed model calls.
	if ctx.Err() != nil {
		a.settleAutoTitleAttempt(ctx, sess, claim, modelCalls)
		return sess.TitleState(), false
	}
	if a.runtime != nil {
		if store := a.runtime.SessionStore(); store != nil {
			if tsStore, ok := store.(session.TitleStateStore); ok {
				state, applied, err := tsStore.CommitAutoTitle(ctx, sess, claim, title, changed, modelCalls)
				if err == nil {
					return state, applied
				}
				if errors.Is(err, session.ErrNotFound) && claim.StoreClaimed {
					// Session was deleted after the durable claim; do not resurrect it.
					return sess.TitleState(), false
				}
				if !errors.Is(err, session.ErrNotFound) {
					slog.ErrorContext(ctx, "Failed to persist automatic session title", "session_id", sess.ID, "model_calls", modelCalls, "error", err)
					a.settleAutoTitleAttempt(ctx, sess, claim, modelCalls)
					return sess.TitleState(), false
				}
			}
		}
	}
	state, applied := sess.ApplyAutoTitle(claim, title, changed, modelCalls)
	if !applied {
		return state, false
	}
	if a.runtime != nil {
		if store := a.runtime.SessionStore(); store != nil {
			if err := store.UpdateSession(ctx, sess); err != nil {
				slog.ErrorContext(ctx, "Failed to persist automatic session title", "session_id", sess.ID, "model_calls", modelCalls, "error", err)
			}
		}
	}
	return state, true
}

func (a *App) commitManualRegeneratedTitle(ctx context.Context, sess *session.Session, expectedVersion int64, title string) (session.TitleState, bool) {
	if ctx.Err() != nil {
		return sess.TitleState(), false
	}
	if a.runtime != nil {
		if store := a.runtime.SessionStore(); store != nil {
			if tsStore, ok := store.(session.TitleStateStore); ok {
				state, applied, err := tsStore.CommitManualRegeneratedTitle(ctx, sess, expectedVersion, title)
				if err == nil {
					return state, applied
				}
				if !errors.Is(err, session.ErrNotFound) {
					slog.ErrorContext(ctx, "Failed to persist regenerated title", "session_id", sess.ID, "error", err)
					return sess.TitleState(), false
				}
			}
		}
	}
	state, applied := sess.ApplyManualRegeneratedTitle(expectedVersion, title)
	if !applied {
		return state, false
	}
	if a.runtime != nil {
		if store := a.runtime.SessionStore(); store != nil {
			if err := store.UpdateSession(ctx, sess); err != nil {
				slog.ErrorContext(ctx, "Failed to persist regenerated title", "session_id", sess.ID, "error", err)
			}
		}
	}
	return state, true
}

func (a *App) generateInitialTitle(ctx context.Context, sessionID string, userMessages []string, maxModelCalls int) (sessiontitle.GenerateResult, error) {
	if bounded, ok := a.titleGen.(boundedTitleGenerator); ok {
		return bounded.GenerateWithBudget(ctx, sessionID, userMessages, maxModelCalls)
	}
	title, err := a.titleGen.Generate(ctx, sessionID, userMessages)
	calls := 0
	if len(userMessages) > 0 {
		calls = 1
	}
	return sessiontitle.GenerateResult{Title: title, ModelCalls: calls}, err
}

// maybeStartAutoTitle triggers either initial automatic title generation or
// bounded automatic refinement for sess if eligible and no title job is already
// in flight for this session.
func (a *App) maybeStartAutoTitle(ctx context.Context, sess *session.Session) {
	if a.titleGen == nil || sess == nil {
		return
	}

	conversation, userTurns := sess.TitleConversationMessages()
	if userTurns == 0 {
		return
	}

	supportsRefinement := a.supportsTitleRefinement()
	state := sess.TitleState()
	if !state.CanStartAutoAttempt(userTurns, supportsRefinement) {
		return
	}

	showSpinner := state.Source == session.TitleSourceUnset
	jobCtx, job, ok := a.startTitleJob(ctx, sess.ID, showSpinner, false)
	if !ok {
		return
	}

	claim, claimed := a.claimAutoTitleAttempt(ctx, sess, userTurns, supportsRefinement, a.titleCandidateCount(state.Source))
	if !claimed {
		a.finishTitleJob(sess.ID, job)
		return
	}

	go a.runAutoTitleJob(jobCtx, sess, job, claim, conversation)
}

// runAutoTitleJob executes a claimed automatic initial or refinement job and
// commits the result conditionally so manual edits always win.
func (a *App) runAutoTitleJob(ctx context.Context, sess *session.Session, job *titleJob, claim session.TitleAttemptClaim, conversation []chat.Message) {
	defer a.finishTitleJob(sess.ID, job)

	switch claim.Kind {
	case session.TitleAttemptInitial:
		userMessages := sessiontitle.BuildInitialMessages(conversation)
		res, err := a.generateInitialTitle(ctx, sess.ID, userMessages, claim.MaxModelCalls)
		if err != nil {
			a.settleAutoTitleAttempt(ctx, sess, claim, res.ModelCalls)
			if !errors.Is(err, context.Canceled) {
				slog.ErrorContext(ctx, "Failed to generate session title", "session_id", sess.ID, "model_calls", res.ModelCalls, "error", err)
			}
			a.emitSpinnerClearIfUnchanged(ctx, sess, claim.ExpectedVersion)
			return
		}
		if res.Title == "" {
			a.settleAutoTitleAttempt(ctx, sess, claim, res.ModelCalls)
			a.emitSpinnerClearIfUnchanged(ctx, sess, claim.ExpectedVersion)
			return
		}
		state, applied := a.commitAutoTitle(ctx, sess, claim, res.Title, true, res.ModelCalls)
		if !applied {
			return
		}
		a.publishTitleEvent(ctx, sess, state.Version, res.Title, false)

	case session.TitleAttemptRefinement:
		refiner, ok := a.titleGen.(titleRefiner)
		if !ok || !refiner.SupportsRefinement() {
			a.settleAutoTitleAttempt(ctx, sess, claim, 0)
			return
		}
		req := sessiontitle.BuildRefineRequest(claim.CurrentTitle, conversation)
		req.MaxModelCalls = claim.MaxModelCalls
		res, err := refiner.Refine(ctx, sess.ID, req)
		if err != nil {
			a.settleAutoTitleAttempt(ctx, sess, claim, res.ModelCalls)
			if !errors.Is(err, context.Canceled) {
				slog.DebugContext(ctx, "Failed to refine session title", "session_id", sess.ID, "model_calls", res.ModelCalls, "error", err)
			}
			// Never emit an empty SessionTitleEvent for a failed refinement.
			return
		}
		state, applied := a.commitAutoTitle(ctx, sess, claim, res.Title, res.Changed, res.ModelCalls)
		if !applied {
			return
		}
		if res.Changed && res.Title != "" {
			a.publishTitleEvent(ctx, sess, state.Version, res.Title, false)
		}
	}
}

func (a *App) emitSpinnerClearIfUnchanged(ctx context.Context, sess *session.Session, expectedVersion int64) {
	state := sess.TitleState()
	if state.Source == session.TitleSourceManual || state.Version != expectedVersion {
		return
	}
	a.sendEvent(ctx, runtime.SessionTitle(sess.ID, ""))
}

// generateTitle runs an initial automatic title generation for sess using the
// provided user messages. Used directly by session-lifecycle tests.
func (a *App) generateTitle(ctx context.Context, sess *session.Session, userMessages []string) {
	if a.titleGen == nil || sess == nil {
		if sess != nil {
			a.sendEvent(ctx, runtime.SessionTitle(sess.ID, ""))
		}
		return
	}

	jobCtx, job, ok := a.startTitleJob(ctx, sess.ID, true, false)
	if !ok {
		return
	}
	claim, claimed := a.claimAutoTitleAttempt(ctx, sess, len(userMessages), a.supportsTitleRefinement(), a.titleCandidateCount(sess.TitleState().Source))
	if !claimed {
		a.finishTitleJob(sess.ID, job)
		return
	}

	conversation := make([]chat.Message, 0, len(userMessages))
	for _, msg := range userMessages {
		conversation = append(conversation, chat.Message{Role: chat.MessageRoleUser, Content: msg})
	}
	a.runAutoTitleJob(jobCtx, sess, job, claim, conversation)
}

// runManualRegenerateTitleJob handles explicit user-triggered /title
// regeneration. The resulting title is marked manual so later automatic
// refinement cannot overwrite it, and a concurrent manual edit supersedes it.
func (a *App) runManualRegenerateTitleJob(ctx context.Context, sess *session.Session, job *titleJob, expectedVersion int64, userMessages []string) {
	defer a.finishTitleJob(sess.ID, job)

	res, err := a.generateInitialTitle(ctx, sess.ID, userMessages, 0)
	if err != nil {
		if !errors.Is(err, context.Canceled) {
			slog.ErrorContext(ctx, "Failed to regenerate session title", "session_id", sess.ID, "model_calls", res.ModelCalls, "error", err)
		}
		if ctx.Err() == nil && sess.TitleState().Version == expectedVersion {
			a.sendEvent(ctx, runtime.SessionTitle(sess.ID, ""))
		}
		return
	}
	if res.Title == "" {
		if ctx.Err() == nil && sess.TitleState().Version == expectedVersion {
			a.sendEvent(ctx, runtime.SessionTitle(sess.ID, ""))
		}
		return
	}

	state, applied := a.commitManualRegeneratedTitle(ctx, sess, expectedVersion, res.Title)
	if !applied {
		// If rejected by an external store edit (not local cancellation),
		// send an empty completion so the sidebar clears its spinner without
		// changing the displayed title.
		if ctx.Err() == nil {
			a.sendEvent(ctx, runtime.SessionTitle(sess.ID, ""))
		}
		return
	}
	a.publishTitleEvent(ctx, sess, state.Version, res.Title, true)
}

// RegenerateSessionTitle triggers AI-based title regeneration for the current session.
// Returns ErrTitleGenerating if a visible title generation is already in progress;
// any silent background refinement is superseded by the explicit user request.
func (a *App) RegenerateSessionTitle(ctx context.Context) error {
	ctx = a.eventContext(ctx)
	if a.session == nil {
		return errors.New("no active session")
	}
	sess := a.session

	// Check if visible title generation is already in progress
	if a.IsTitleGenerating() {
		return ErrTitleGenerating
	}

	// For local runtime with title generator, use it directly
	if a.titleGen != nil {
		jobCtx, job, ok := a.startTitleJob(ctx, sess.ID, true, true)
		if !ok {
			return ErrTitleGenerating
		}

		expectedVersion := sess.TitleState().Version
		conversation, _ := sess.TitleConversationMessages()
		userMessages := sessiontitle.BuildInitialMessages(conversation)

		go a.runManualRegenerateTitleJob(jobCtx, sess, job, expectedVersion, userMessages)
		return nil
	}

	// For remote runtime, title regeneration is not yet supported
	// (the server would need to implement this)
	slog.DebugContext(ctx, "Title regeneration not available for remote runtime", "session_id", sess.ID)
	return errors.New("title regeneration not available")
}
