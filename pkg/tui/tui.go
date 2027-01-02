// Package tui provides the top-level TUI model with tab and session management.
package tui

import (
	"context"
	"image"
	"log/slog"
	"os"
	"os/exec"
	goruntime "runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"charm.land/bubbles/v2/help"
	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"

	"github.com/docker/docker-agent/pkg/app"
	"github.com/docker/docker-agent/pkg/history"
	"github.com/docker/docker-agent/pkg/markdowntransform"
	"github.com/docker/docker-agent/pkg/programstatus"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/tui/animation"
	"github.com/docker/docker-agent/pkg/tui/commands"
	commanddefaults "github.com/docker/docker-agent/pkg/tui/commands/defaults"
	"github.com/docker/docker-agent/pkg/tui/components/completion"
	"github.com/docker/docker-agent/pkg/tui/components/editor"
	"github.com/docker/docker-agent/pkg/tui/components/editor/completions"
	messagecomponents "github.com/docker/docker-agent/pkg/tui/components/messages"
	"github.com/docker/docker-agent/pkg/tui/components/notification"
	"github.com/docker/docker-agent/pkg/tui/components/scrollview"
	"github.com/docker/docker-agent/pkg/tui/components/spinner"
	"github.com/docker/docker-agent/pkg/tui/components/statusbar"
	"github.com/docker/docker-agent/pkg/tui/components/tabbar"
	"github.com/docker/docker-agent/pkg/tui/components/tool"
	tooldefaults "github.com/docker/docker-agent/pkg/tui/components/tool/defaults"
	"github.com/docker/docker-agent/pkg/tui/components/tour"
	"github.com/docker/docker-agent/pkg/tui/core"
	"github.com/docker/docker-agent/pkg/tui/core/input"
	"github.com/docker/docker-agent/pkg/tui/dialog"
	tuiimage "github.com/docker/docker-agent/pkg/tui/image"
	"github.com/docker/docker-agent/pkg/tui/internal/resizegrip"
	"github.com/docker/docker-agent/pkg/tui/internal/termfeatures"
	"github.com/docker/docker-agent/pkg/tui/messages"
	"github.com/docker/docker-agent/pkg/tui/page/chat"
	"github.com/docker/docker-agent/pkg/tui/service"
	"github.com/docker/docker-agent/pkg/tui/service/supervisor"
	"github.com/docker/docker-agent/pkg/tui/service/tuistate"
	"github.com/docker/docker-agent/pkg/userconfig"
	"github.com/docker/docker-agent/pkg/version"
)

// SessionSpawner creates new sessions with their own runtime.
// This is an alias to the supervisor package's SessionSpawner type.
type SessionSpawner = supervisor.SessionSpawner

// FocusedPanel represents which panel is currently focused
type FocusedPanel string

type terminalFocus uint8

const (
	terminalFocused terminalFocus = iota + 1
	terminalBlurred
)

const (
	PanelContent     FocusedPanel = "content"
	PanelEditor      FocusedPanel = "editor"
	PanelAttachments FocusedPanel = "attachments"
)

// Model is the top-level TUI model that wraps the chat page.
type appModel struct {
	toolRenderers         *tool.Registry
	ar                    *animation.Runtime
	shutdownDone          <-chan struct{}
	cleanupOnce           sync.Once
	explicitSession       bool
	isolateTabState       bool
	disableTabPersistence bool
	instanceTabs          []InstanceTab
	instanceActiveID      string
	resumeUpdate          func(ProgramResumeSnapshot)
	resumeClear           func()
	resumeContinued       func()

	// cleanupAllOnce guards the full cleanupAll shutdown sequence so repeat
	// invocations (ExitSessionMsg followed by ExitConfirmedMsg, …) are no-ops:
	// they must not stack goroutines behind a wedged cleanup or arm parallel
	// safety nets that would each call exit.
	cleanupAllOnce sync.Once

	// exitFunc and shutdownTimeout override the shutdown safety net's
	// behaviour. Both are zero by default and resolved through
	// exitFn()/shutdownTimeoutOrDefault(), which fall back to the package
	// defaults (os.Exit / 5s). Tests set them per-model so they can run in
	// parallel without mutating package globals.
	exitFunc        func(int)
	shutdownTimeout time.Duration
	safetyNetArmed  atomic.Bool

	supervisor *supervisor.Supervisor
	tabBar     *tabbar.TabBar
	tuiStore   *tuistate.Store

	plans planController

	// Tabs retain UI components and pending restore state across switches.
	tabs map[string]*tabModel

	// Keep the outgoing UI until activation completes, including a failed last-tab replacement.
	activeTab *tabModel
	// Kept separate: pending restore binds the incoming runtime before activeTab changes.
	application *app.App

	// ctx preserves values from the root TUI context (trace context,
	// baggage, log attrs) without inheriting cancellation. Bubble Tea
	// handlers have no ctx parameter and many calls are persistence/cleanup
	// work that must survive shutdown cancellation.
	ctx func() context.Context

	// Shared history for command history across all editors
	history *history.History

	// UI components
	notification         notification.Manager
	notificationOccupied []image.Rectangle
	notificationStopped  bool
	dialogMgr            dialog.Manager
	statusBar            statusbar.StatusBar
	completions          completion.Manager

	// Optional test seams for /login provider injection and dialog options.
	loginProvidersFn func() []dialog.LoginProvider
	loginDialogOpts  []dialog.LoginDialogOption

	// loginCtx inherits parent-context cancellation and is also cancelled on
	// managed shutdown, so active or starting /login flows release their
	// callback listener even when Bubble Tea exits without delivering messages.
	loginCtx     context.Context //nolint:containedctx // Owns /login cancellation across UI and external shutdown.
	cancelLogins context.CancelFunc

	// Lean-mode working indicator
	workingSpinner spinner.Spinner
	cassetteMode   bool

	view                   rootViewState
	layout                 viewportLayout
	terminalExecInProgress bool
	tmuxVisibilityProbe    func(context.Context) bool
	visibilityGeneration   uint64

	startupContextPage chat.Page

	// Focus state
	focusedPanel FocusedPanel

	// keyboardEnhancements stores the last keyboard enhancements message
	keyboardEnhancements *tea.KeyboardEnhancementsMsg

	// keyboardEnhancementsSupported tracks whether the terminal supports keyboard enhancements
	keyboardEnhancementsSupported bool

	// program holds a reference to the tea.Program so that we can
	// perform a full terminal release/restore cycle on focus events.
	program *tea.Program

	theme themeController

	// dockerDesktop enables terminal mode restoration after a focus change.
	dockerDesktop bool

	// Before the terminal reports focus, allow blinking but still handle
	// the first FocusMsg (Docker Desktop needs it to restore terminal modes).
	terminalFocus terminalFocus
	exposedInput  input.Cursor

	// markdown is shared by every tab so transformers run once per program.
	// stopMarkdown ends its worker and processes with the TUI, not the caller.
	markdown     *markdowntransform.Display
	stopMarkdown context.CancelFunc
	markdownDone <-chan struct{}

	programStatus            *programstatus.Reporter
	programStatusClosing     bool
	programStatusProbe       bool
	programStatusUnsupported bool

	// pendingActiveTab is the tab ID to switch to on Init(). Set when the
	// previously focused tab differs from the initial tab.
	pendingActiveTab string

	ready bool
	err   error

	// leanMode enables a simplified TUI with minimal chrome.
	leanMode bool

	// tour is the interactive getting-started overlay. Always non-nil;
	// inactive until started via an option, /getting-started, or the
	// first-run offer.
	tour *tour.Model

	// tourMode selects what happens at startup: nothing, offer the tour,
	// or start it immediately.
	tourMode tourMode

	// tourShowTelemetryNotice folds the telemetry notice into the tour
	// offer dialog when telemetry is enabled.
	tourShowTelemetryNotice bool

	// hideSidebar hides the sidebar and disables the ctrl+b toggle.
	hideSidebar bool

	// defaultNewSessionDir, when non-empty, is the directory generic
	// new-session actions (/new, Ctrl+T, the tab-bar and status-bar "+")
	// spawn in instead of opening the working-directory picker. Set only
	// when --working-dir was explicitly supplied on the CLI; a directory
	// carried by the spawn request still wins.
	defaultNewSessionDir string

	prefs uiPreferences

	// buildCommandCategories is a function that returns the list of command categories.
	buildCommandCategories func(context.Context, tea.Model) []commands.Category

	appName    string
	appVersion string

	// disabledCommands holds slash commands to hide and disable.
	// Normalized to start with "/".
	disabledCommands map[string]bool

	imageWriter *tuiimage.Writer
}

// Option configures the TUI.
type Option func(*appModel)

func withNoTabPersistence() Option {
	return func(m *appModel) {
		m.disableTabPersistence = true
	}
}

func withHistory(h *history.History) Option {
	return func(m *appModel) {
		m.history = h
	}
}

// WithExplicitSession gives a requested session precedence over saved tabs.
func WithExplicitSession() Option {
	return func(m *appModel) { m.explicitSession = true }
}

// WithInstanceTabs restores a per-process instance's ordered tabs and active tab
// without reading or mutating the shared restore_tabs state.
func WithInstanceTabs(extraTabs []InstanceTab, activeSessionID string) Option {
	return func(m *appModel) {
		m.instanceTabs = extraTabs
		m.instanceActiveID = activeSessionID
		m.isolateTabState = true
		m.explicitSession = true
	}
}

// WithProgramResume wires terminal resume reporting to the TUI tab lifecycle.
func WithProgramResume(update func(ProgramResumeSnapshot), clearReport, continued func()) Option {
	return func(m *appModel) { m.resumeUpdate, m.resumeClear, m.resumeContinued = update, clearReport, continued }
}

// WithStartupBannerAnimation enables the one-time startup animation.
func WithStartupBannerAnimation() Option {
	return func(m *appModel) { m.prefs.startupBannerAnimation = true }
}

// WithBannerSnow lets snow fall around the startup banner while it is shown.
func WithBannerSnow() Option {
	return func(m *appModel) { m.prefs.bannerSnow = true }
}

// WithProgramStatusProbe detects support through the running UI input parser.
func WithProgramStatusProbe(reporter *programstatus.Reporter) Option {
	return func(m *appModel) {
		m.programStatus = reporter
		m.programStatusProbe = true
	}
}

// WithLeanMode enables a simplified TUI with minimal chrome:
// no sidebar, no tab bar, no overlays, no resize handle.
func WithLeanMode() Option {
	return func(m *appModel) {
		m.leanMode = true
	}
}

// WithCassetteMode marks the TUI as running under session recording or
// cassette replay. Interactive credential flows such as /login are blocked
// with a notice so OAuth URLs never enter recorded frames and replays stay
// synchronized.
func WithCassetteMode() Option {
	return func(m *appModel) {
		m.cassetteMode = true
	}
}

// WithHideSidebar hides the chat sidebar. Unlike lean mode, the rest of
// the chrome (tab bar, status bar, dialogs) remains visible. The user
// cannot bring the sidebar back via the TUI.
func WithHideSidebar() Option {
	return func(m *appModel) {
		m.hideSidebar = true
	}
}

// WithImageWriter enables image overlays for Bubble Tea's cell-based renderer.
func WithImageWriter(writer *tuiimage.Writer) Option {
	return func(m *appModel) {
		m.imageWriter = writer
	}
}

// WithDefaultWorkingDir makes generic new-session actions (/new, Ctrl+T,
// the tab-bar and status-bar "+") spawn in dir instead of opening the
// working-directory picker. A directory carried by the spawn request still
// wins. Used when --working-dir was explicitly supplied on the CLI.
func WithDefaultWorkingDir(dir string) Option {
	return func(m *appModel) {
		m.defaultNewSessionDir = dir
	}
}

// tourMode selects the getting-started tour behavior at startup.
type tourMode int

const (
	tourModeNone tourMode = iota
	tourModeOffer
	tourModeStart
)

// WithTourStart starts the interactive getting-started tour as soon as the
// TUI launches. Ignored in lean mode, which has no overlay support.
func WithTourStart() Option {
	return func(m *appModel) {
		m.tourMode = tourModeStart
	}
}

// WithTourOffer shows the first-run dialog offering the getting-started
// tour when the TUI launches. showTelemetryNotice folds the telemetry
// notice into the offer so it never stacks with the stderr banner. Ignored
// in lean mode, which has no overlay support.
func WithTourOffer(showTelemetryNotice bool) Option {
	return func(m *appModel) {
		m.tourMode = tourModeOffer
		m.tourShowTelemetryNotice = showTelemetryNotice
	}
}

// WithAppName sets the application name.
//
// If not provided, defaults to "docker agent".
func WithAppName(name string) Option {
	return func(m *appModel) {
		m.appName = name
	}
}

// WithVersion sets the application version.
//
// If not provided, defaults to version.Version.
func WithVersion(v string) Option {
	return func(m *appModel) {
		m.appVersion = v
	}
}

// WithDisabledCommands hides and disables the given slash commands so they
// are stripped from the command palette, the slash-command parser, and
// completion. Each entry is normalized to start with "/" (so "cost" and
// "/cost" are equivalent) and lower-cased to match the registered slash
// command names (so "/Cost" and "/cost" are equivalent).
func WithDisabledCommands(slashCommands []string) Option {
	return func(m *appModel) {
		if len(slashCommands) == 0 {
			return
		}
		if m.disabledCommands == nil {
			m.disabledCommands = make(map[string]bool, len(slashCommands))
		}
		for _, c := range slashCommands {
			c = strings.ToLower(strings.TrimSpace(c))
			if c == "" {
				continue
			}
			if !strings.HasPrefix(c, "/") {
				c = "/" + c
			}
			m.disabledCommands[c] = true
		}
	}
}

// WithCommandBuilder builds the command categories shown in the command
// palette from the given function. It overrides the default command category
// builder. To include the default commands, the given function should call
// commanddefaults.BuildCommandCategories and merge the result with its own.
//
// The tea.Model passed to the builder function must not be accessed during
// the build call itself - it should only be captured for use within command
// Execute functions. There is no guarantee that the tea.Model holds all
// dependencies during the build phase, which may cause [core.Resolve] to panic.
func WithCommandBuilder(
	fn func(context.Context, tea.Model) []commands.Category,
) Option {
	return func(m *appModel) {
		m.buildCommandCategories = fn
	}
}

// WithToolRenderers registers custom tool-call renderers for this TUI, keyed by tool name
// (e.g. "add") or a "category:<name>" key (e.g. "category:compute"). Registered
// renderers take precedence over the built-in ones, letting an embedder customize
// how specific tools are displayed — e.g. typesetting a calculator's result as
// math instead of the generic view.
//
// See pkg/tui/components/tool for the Builder contract; a renderer is typically
// a thin wrapper around toolcommon.NewBase.
func WithToolRenderers(renderers map[string]tool.Builder) Option {
	return func(m *appModel) {
		for key, b := range renderers {
			m.toolRenderers.Register(key, b)
		}
	}
}

// New creates a new Model.
func New(ctx context.Context, spawner SessionSpawner, initialApp *app.App, initialWorkingDir string, cleanup func(), opts ...Option) tea.Model {
	tuiCtx := func() context.Context { return context.WithoutCancel(ctx) }
	loginCtx, cancelLogins := context.WithCancel(ctx)

	ar := animation.NewRuntime()

	// Initialize supervisor
	sv := supervisor.New(spawner)

	// Initialize tab bar with configurable title length from user settings
	userSettings := userconfig.Get()
	scrollview.SetEdgeFadeEnabled(userSettings.GetFadeScrollEdges())
	messagecomponents.SetStickyUserMessageEnabled(userSettings.GetStickyUserMessage())
	tb := tabbar.New(ar, userSettings.GetTabTitleMaxLength())
	tb.SetCanSpawn(spawner != nil)
	tb.SetHideSingle(userSettings.GetHideSingleTab())

	initialSessionState := service.NewSessionState(initialApp.Session())
	markdownCtx, stopMarkdown := context.WithCancel(ctx)
	sessID := initialApp.Session().ID
	initialTab := &tabModel{sessionState: initialSessionState}

	m := &appModel{
		ar: ar,
		layout: viewportLayout{
			showTopMargin: userSettings.GetTopMargin(),
			composerGrip:  resizegrip.NewReveal(ar),
		},
		shutdownDone:  ctx.Done(),
		loginCtx:      loginCtx,
		cancelLogins:  cancelLogins,
		toolRenderers: tooldefaults.NewRegistry(),
		buildCommandCategories: func(ctx context.Context, _ tea.Model) []commands.Category {
			return commanddefaults.BuildCommandCategories(ctx, initialApp)
		},
		supervisor:                    sv,
		tabBar:                        tb,
		tabs:                          map[string]*tabModel{sessID: initialTab},
		application:                   initialApp,
		ctx:                           tuiCtx,
		activeTab:                     initialTab,
		notification:                  notification.New(),
		dialogMgr:                     dialog.NewWithAnimation(ar),
		completions:                   completion.New(),
		tour:                          tour.New(),
		workingSpinner:                newWorkingSpinner(ar),
		focusedPanel:                  PanelEditor,
		prefs:                         uiPreferencesFromConfig(userSettings),
		keyboardEnhancementsSupported: termfeatures.SupportsModifiedEnter(os.Getenv),
		dockerDesktop:                 os.Getenv("TERM_PROGRAM") == "docker_desktop",
		markdown:                      markdowntransform.Start(markdownCtx, userSettings.MarkdownTransformers),
		stopMarkdown:                  stopMarkdown,
		markdownDone:                  markdownCtx.Done(),
		appName:                       "docker agent",
		appVersion:                    version.Version,
	}
	m.theme.init(ctx)

	// Apply options
	for _, opt := range opts {
		opt(m)
	}

	// Initialize shared command history unless provided by an option. Init reads
	// it in the background: a large history would otherwise delay the first frame.
	if m.history == nil {
		historyStore, err := history.New("")
		if err != nil {
			slog.WarnContext(ctx, "Failed to initialize command history", "error", err)
		}
		m.history = historyStore
	}

	// Initialize tab store unless disabled (e.g. parallel test harnesses).
	var ts *tuistate.Store
	if !m.disableTabPersistence {
		var tsErr error
		ts, tsErr = tuistate.New(tuiCtx())
		if tsErr != nil {
			slog.WarnContext(ctx, "Failed to open TUI state store, tabs won't persist", "error", tsErr)
		}
		m.tuiStore = ts
	}

	// Create initial editor (after options are applied so command builder is set)
	initialEditor := editor.New(m.history, m.editorOpts()...)
	initialTab.editor = initialEditor

	// Create initial chat page (after options are applied so leanMode is set)
	initialChatPage := chat.New(m.ar, m.ctx(), initialApp, initialSessionState, append(m.chatPageOpts(), m.runLifecycleOption(initialTab))...)
	initialChatPage.SetRoutingID(sessID)
	initialChatPage.SetCompactWorkLog(m.prefs.compactWorkLog)
	initialChatPage.SetVisibleReplies(m.prefs.visibleReplies)
	initialTab.chatPage = initialChatPage

	// Initialize status bar (pass m as help provider)
	m.statusBar = statusbar.New(m, statusbar.WithTitle(m.appName+" "+m.appVersion))

	// Add the initial session to the supervisor
	sv.AddSession(ctx, initialApp, initialApp.Session(), initialWorkingDir, cleanup)
	m.ensureTab(sessID)

	// Restore instance tabs or persisted restore_tabs state.
	if m.isolateTabState {
		m.restoreInstanceTabs(ctx, sv, sessID)
	} else {
		m.restoreTabs(ctx, ts, sv, spawner, initialApp, sessID, initialWorkingDir)
	}

	// Initialize tab bar with current tabs
	m.syncTabs()

	return m
}

// Resolve implements dependency resolution for the appModel.
// See core.Resolve for additional information.
func (m *appModel) Resolve(v any) any {
	switch v.(type) {
	case **app.App:
		return m.application
	case **service.SessionState:
		return m.activeTab.sessionState
	case *chat.Page:
		return m.activeTab.chatPage
	case *editor.Editor:
		return m.activeTab.editor
	}

	return nil
}

// SetProgram sets the tea.Program for the supervisor to send routed messages.
// It also starts watching the active theme.
func (m *appModel) SetProgram(p *tea.Program) {
	m.program = p
	m.supervisor.SetProgram(p)

	m.theme.startWatcher()
}

func (m *appModel) commandCategories() []commands.Category {
	categories := m.buildCommandCategories(m.ctx(), m)
	if len(m.disabledCommands) == 0 {
		return categories
	}
	filtered := make([]commands.Category, 0, len(categories))
	for _, cat := range categories {
		items := make([]commands.Item, 0, len(cat.Commands))
		for _, item := range cat.Commands {
			if m.disabledCommands[item.SlashCommand] {
				continue
			}
			items = append(items, item)
		}
		if len(items) == 0 {
			continue
		}
		cat.Commands = items
		filtered = append(filtered, cat)
	}
	return filtered
}

// chatPageOpts returns the chat.PageOption slice derived from the current
// appModel configuration (e.g. lean mode).
func (m *appModel) chatPageOpts() []chat.PageOption {
	opts := []chat.PageOption{
		chat.WithToolRenderers(m.toolRenderers),
		chat.WithCommandParser(commands.NewParser(m.commandCategories()...)),
		chat.WithLayoutSettings(m.prefs.layoutSettings),
		chat.WithSendMode(m.prefs.sendMode),
		chat.WithInterruptMode(m.prefs.interruptMode),
		chat.WithShowBanner(m.prefs.showBanner),
		chat.WithShowLinkURLs(m.prefs.showLinkURLs),
		chat.WithBannerInteraction(m.prefs.startupBannerAnimation),
		chat.WithBannerSnow(m.prefs.bannerSnow),
		chat.WithMarkdownDisplay(m.markdown),
	}

	if m.leanMode {
		opts = append(opts, chat.WithLeanMode())
	}
	if m.hideSidebar {
		opts = append(opts, chat.WithHideSidebar())
	}
	return opts
}

// editorOpts returns the editor.Option slice derived from the current appModel.
func (m *appModel) editorOpts() []editor.Option {
	opts := []editor.Option{
		editor.WithAnimationRuntime(m.ar),
		editor.WithCompletions(
			completions.NewCommandCompletion(m.commandCategories()),
			completions.NewFileCompletion(m.ctx()),
		),
	}
	if m.application.IsReadOnly() {
		opts = append(opts, editor.WithReadOnly())
	}
	return opts
}

// Init initializes the model.
func (m *appModel) Init() tea.Cmd {
	initCmd := m.init()
	m.updateProgramResume()
	return tea.Batch(initCmd, m.loadHistoryCmd(), m.waitForThemeChange(), m.tourStartupCmd(), m.autoThemeInitCmd(), m.refreshPlanSidebarCmd(), m.initTmuxVisibilityCmd(), m.refreshProgramStatus(), m.programStatusProbeCmd(), m.waitMarkdownTransform())
}

// loadHistoryCmd reads the command history off the UI goroutine, so the
// editor rarely has to wait for it on a first keystroke.
func (m *appModel) loadHistoryCmd() tea.Cmd {
	hist := m.history
	if hist == nil {
		return nil
	}
	ctx := m.ctx()
	return func() tea.Msg {
		if err := hist.Load(); err != nil {
			slog.WarnContext(ctx, "Failed to load command history", "error", err)
		}
		return nil
	}
}

// quitCmd returns tea.Quit, first resetting DEC mode 2031 when the auto
// theme enabled it, so the terminal stops sending color-scheme reports
// after exit.
func (m *appModel) quitCmd() tea.Cmd {
	m.notificationStopped = true
	m.notification.ResetAvoidance()
	statusCmd := m.retireProgramStatus()
	// Bubble Tea leaves the final frame in scrollback in lean mode.
	m.view.paneHidden = false
	m.view.invalidate()
	m.tmuxVisibilityProbe = nil
	m.visibilityGeneration++
	if resetCmd := m.theme.resetLightDarkModeCmd(); resetCmd != nil {
		return tea.Sequence(statusCmd, resetCmd, tea.Quit)
	}
	return tea.Sequence(statusCmd, tea.Quit)
}

// tourStartupCmd applies the configured startup tour mode: start the tour
// right away or open the first-run offer dialog. Lean mode has no overlay
// support, so the tour is disabled there.
func (m *appModel) tourStartupCmd() tea.Cmd {
	if m.leanMode {
		return nil
	}
	switch m.tourMode {
	case tourModeStart:
		return core.CmdHandler(messages.StartTourMsg{})
	case tourModeOffer:
		return core.CmdHandler(dialog.OpenDialogMsg{
			Model: dialog.NewTourOfferDialog(m.tourShowTelemetryNotice),
		})
	default:
		return nil
	}
}

func (m *appModel) init() tea.Cmd {
	prompt, attachment, queued := m.application.StartupInput()
	initCmd := m.initTabs()
	var first tea.Cmd
	// Only auth commands bypass agent command expansion and attachment preparation.
	if isStartupAuthCommand(prompt) {
		first = m.resolveStartupCommand(prompt, attachment, queued)
	} else {
		first = m.application.SendFirstMessage()
		if first != nil {
			chat.ReserveStartupPrompts(m.activeTab.chatPage, messages.StartupPromptsMsg{
				SessionID: m.application.Session().ID,
				Prompts:   append([]string{prompt}, queued...),
			})
		}
	}
	return tea.Batch(initCmd, first)
}

type terminalExecMsg struct{ exec tea.Msg }

func execTerminalProcess(cmd *exec.Cmd, callback tea.ExecCallback) tea.Cmd {
	process := tea.ExecProcess(cmd, callback)
	return func() tea.Msg { return terminalExecMsg{exec: process()} }
}

// FilterTerminalHandoff pauses animations before Bubble Tea relinquishes the
// terminal. Bubble Tea delivers the same suspend or exec message to Update
// after the handoff completes, even if it fails.
func FilterTerminalHandoff(model tea.Model, msg tea.Msg) tea.Msg {
	m, ok := model.(*appModel)
	if !ok {
		return msg
	}
	switch msg := msg.(type) {
	case terminalExecMsg:
		m.ar.Pause()
		m.terminalExecInProgress = true
		return msg.exec
	case tea.SuspendMsg:
		if goruntime.GOOS != "windows" {
			m.ar.Pause()
		}
	}
	return msg
}

// Update handles messages. It wraps update so the getting-started tour can
// observe every message that flows through the TUI (to detect completed
// steps) without ever consuming it.
func (m *appModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	if tick, ok := msg.(*input.BlinkMsg); ok {
		visible := m.exposedInput != nil && m.exposedInput.VirtualCursor()
		cmd := tick.Apply(m.exposedInput)
		if m.exposedInput != nil && visible != m.exposedInput.VirtualCursor() {
			m.view.invalidate()
		}
		return m, cmd
	}

	if m.application != nil && !m.application.IsCurrentOperation(msg) {
		return m, nil
	}
	var resume tea.Cmd
	if m.terminalExecInProgress {
		m.terminalExecInProgress = false
		if !m.view.paneHidden {
			resume = m.ar.Resume()
		}
	}
	m.acknowledgeProgramStatus(msg)
	msg = messages.LocalMouse(msg, 0, m.topMargin())
	previousPage := m.activeTab.chatPage
	pointerCmd := m.updateScrollbarPointer(msg)
	oldEditor := m.activeTab.editor
	stateCmd := m.applyTabEvent(m.activeTab, msg)
	wasContentFocused := m.focusedPanel == PanelContent
	model, cmd := m.update(msg)
	if _, ok := msg.(tea.ResumeMsg); ok && m.resumeContinued != nil {
		m.resumeContinued()
	}
	if shouldUpdateProgramResume(msg) {
		m.updateProgramResume()
	}
	if m.activeTab.editor != oldEditor {
		if bar := attachmentBarOf(oldEditor); bar != nil {
			bar.SetFocused(false)
			bar.ClearHover()
		}
		if m.focusedPanel == PanelAttachments {
			m.focusedPanel = PanelEditor
		}
	}
	if _, tick := msg.(animation.TickMsg); !tick && m.ready {
		cmd = tea.Batch(cmd, m.syncComposerContext())
	}
	if wasContentFocused != (m.focusedPanel == PanelContent) {
		cmd = tea.Batch(cmd, m.syncComposerHeightForFocus(true))
	}
	m.clearInactiveScrollbarPointer(previousPage)
	if isTabStateEvent(msg) && m.supervisor != nil {
		cmd = tea.Batch(cmd, stateCmd, m.replayPendingEvent(m.supervisor.ActiveID()))
	}
	if obs := m.tour.Observe(msg); obs != nil {
		cmd = tea.Batch(cmd, obs)
	}
	var cursorCmd tea.Cmd
	if _, tick := msg.(animation.TickMsg); !tick {
		cursorCmd = m.syncInputCursor()
	}
	cmd = tea.Batch(resume, cmd, pointerCmd, cursorCmd, m.syncNotificationAvoidance(), m.refreshProgramStatus(), m.syncBannerSnow(previousPage))
	return model, cmd
}

// syncBannerSnow lets only the on-screen page keep the snow ticking.
func (m *appModel) syncBannerSnow(previousPage chat.Page) tea.Cmd {
	if previousPage != m.activeTab.chatPage {
		chat.SyncBannerSnow(previousPage, false)
	}
	return chat.SyncBannerSnow(m.activeTab.chatPage, m.ready && !m.view.paneHidden && !m.leanMode && m.err == nil)
}

func tabVisualGeneration(tabBar *tabbar.TabBar) uint64 {
	if tabBar == nil {
		return 0
	}
	return tabBar.VisualGeneration()
}

func sidebarVisualGeneration(page chat.Page) uint64 {
	if page, ok := page.(interface{ SidebarVisualGeneration() uint64 }); ok {
		return page.SidebarVisualGeneration()
	}
	return 0
}

func (m *appModel) update(msg tea.Msg) (tea.Model, tea.Cmd) {
	if m.handleProgramStatusReply(msg) {
		return m, nil
	}
	// Unchanged visibility polls must not invalidate an idle frame.
	switch msg := msg.(type) {
	case tmuxVisibilityPollMsg:
		cmd := m.checkTmuxVisibilityCmd()
		return m, cmd
	case tmuxVisibilityMsg:
		cmd := m.handleTmuxVisibility(msg)
		return m, cmd
	}
	beforeVisual := m.activeTab.chatPage.VisualGeneration()
	beforeSidebarVisual := sidebarVisualGeneration(m.activeTab.chatPage)
	beforeTabVisual := tabVisualGeneration(m.tabBar)
	beforeResizeGrip := m.layout.composerGrip.Generation()
	beforeContentHeight := m.layout.contentHeight
	cached, wasCached := m.view.snapshot()
	canRestore := m.canRestorePointerCache(msg)
	defer func() {
		if canRestore && wasCached && m.activeTab.chatPage.VisualGeneration() == beforeVisual &&
			sidebarVisualGeneration(m.activeTab.chatPage) == beforeSidebarVisual &&
			tabVisualGeneration(m.tabBar) == beforeTabVisual &&
			m.layout.composerGrip.Generation() == beforeResizeGrip && m.layout.contentHeight == beforeContentHeight {
			m.view.restore(cached)
		}
	}()
	if _, isTick := msg.(animation.TickMsg); !isTick && !m.canReuseUsageView(msg) {
		m.view.invalidate()
	}
	// In lean mode, silently drop messages for features that don't exist.
	if m.leanMode {
		switch msg.(type) {
		case messages.SpawnSessionMsg, messages.SwitchTabMsg,
			messages.CloseTabMsg, messages.ReorderTabMsg,
			messages.ToggleSidebarMsg, messages.OpenSettingsDialogMsg,
			messages.ShowPlanBrowserMsg, messages.OpenLoginDialogMsg,
			messages.OpenLogoutDialogMsg:
			return m, nil
		}
	}
	if model, cmd, handled := m.routeRuntimeAndAnimationMsg(msg); handled {
		return model, cmd
	}
	if model, cmd, handled := m.routeTerminalAndInputMsg(msg); handled {
		return model, cmd
	}
	if model, cmd, handled := m.routeDialogAndOverlayMsg(msg); handled {
		return model, cmd
	}
	if model, cmd, handled := m.routeSessionAndTabMsg(msg); handled {
		return model, cmd
	}
	if model, cmd, handled := m.routeCommandAndPickerMsg(msg); handled {
		return model, cmd
	}

	if err, ok := msg.(error); ok {
		m.err = err
		return m, nil
	}

	// Handle runtime events for active session
	if event, isRuntimeEvent := msg.(runtime.Event); isRuntimeEvent {
		if agentName := event.GetAgentName(); agentName != "" {
			m.activeTab.sessionState.SetCurrentAgentName(agentName)
		}
		m.applyPauseEvent(m.activeTab.sessionState, msg)
		return m.forwardChat(msg)
	}

	// Forward to dialog if open (and to chat in parallel)
	if m.dialogMgr.Open() {
		return m, tea.Batch(m.updateDialogCmd(msg), m.updateChatCmd(msg))
	}

	// Forward to completion manager, editor, and chat page in parallel
	return m, tea.Batch(m.updateCompletionsCmd(msg), m.updateEditorCmd(msg), m.updateChatCmd(msg))
}

// Help returns help information for the status bar.
func (m *appModel) Help() help.KeyMap {
	return core.NewSimpleHelp(m.Bindings())
}

// Bindings returns the single shortcut advertised by the status bar.
func (m *appModel) Bindings() []key.Binding {
	keys := core.GetKeys()
	if m.leanMode {
		return []key.Binding{keys.Quit}
	}
	return []key.Binding{keys.Help}
}
