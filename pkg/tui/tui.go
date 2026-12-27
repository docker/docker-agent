// Package tui provides the top-level TUI model with tab and session management.
package tui

import (
	"context"
	"fmt"
	"image"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"charm.land/bubbles/v2/help"
	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"

	"github.com/docker/docker-agent/pkg/app"
	"github.com/docker/docker-agent/pkg/history"
	"github.com/docker/docker-agent/pkg/markdowntransform"
	"github.com/docker/docker-agent/pkg/path"
	"github.com/docker/docker-agent/pkg/plans"
	"github.com/docker/docker-agent/pkg/programstatus"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tui/animation"
	"github.com/docker/docker-agent/pkg/tui/commands"
	commanddefaults "github.com/docker/docker-agent/pkg/tui/commands/defaults"
	"github.com/docker/docker-agent/pkg/tui/components/completion"
	"github.com/docker/docker-agent/pkg/tui/components/contextbar"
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
	"github.com/docker/docker-agent/pkg/tui/internal/editorname"
	"github.com/docker/docker-agent/pkg/tui/internal/resizegrip"
	"github.com/docker/docker-agent/pkg/tui/internal/termfeatures"
	"github.com/docker/docker-agent/pkg/tui/messages"
	"github.com/docker/docker-agent/pkg/tui/page/chat"
	"github.com/docker/docker-agent/pkg/tui/service"
	"github.com/docker/docker-agent/pkg/tui/service/supervisor"
	"github.com/docker/docker-agent/pkg/tui/service/tuistate"
	"github.com/docker/docker-agent/pkg/tui/styles"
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

	// resizeHandleWidth is the width of the compact visual grip on the resize row
	resizeHandleWidth = 8
	// appPaddingHorizontal is total horizontal padding from AppStyle (left + right)
	appPaddingHorizontal = 2 * styles.AppPadding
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

	// plansSvc is the host-facing plan service behind /plans. Built lazily
	// by plansService() so plan.SharedStorage() only resolves its directory
	// after path configuration; tests inject one via WithPlansService.
	plansSvc                  plans.Service
	planSidebarData           messages.PlanSidebarDataMsg
	sidebarPlanEditGeneration uint64
	sidebarPlanEditInFlight   bool

	// planMutationTimeout and planReadTimeout override the bounded timeouts
	// of plan persistence and plan read commands. Zero means the package
	// defaults (defaultPlanMutationTimeout / defaultPlanReadTimeout); tests
	// set them per-model so timeout scenarios stay fast and parallel-safe.
	planMutationTimeout time.Duration
	planReadTimeout     time.Duration

	// planRefreshInFlight coalesces plan-dialog refreshes: at most one read
	// command runs at a time, and requests arriving meanwhile only mark
	// planRefreshQueued (plus planRefreshQueuedWarnings when the request
	// wanted listing warnings notified) so a single follow-up reload is
	// launched when the in-flight result lands. All three fields are touched
	// exclusively from Update.
	planRefreshInFlight       bool
	planRefreshQueued         bool
	planRefreshQueuedWarnings bool

	// planBrowserLoadInFlight guards the /plans browser-opening read: a
	// repeated request while its List is in flight is dropped, so duplicate
	// browsers can never stack and no redundant read starts. Touched
	// exclusively from Update.
	planBrowserLoadInFlight bool

	// planDetailLoadsInFlight tracks the refs of running detail-opening
	// reads, so repeated open requests for the same plan cannot pile up
	// redundant Gets or stack duplicate detail dialogs. Refs are registered
	// in handleOpenPlanDetail and always cleared in handlePlanDetailLoaded;
	// the map is touched exclusively from Update.
	planDetailLoadsInFlight map[plans.Ref]struct{}

	// planExportsInFlight tracks the destination paths of running plan
	// export commands, so a duplicate export cannot race the no-overwrite
	// pre-check against the write. Keys are registered in handleExportPlan
	// and always cleared in handlePlanExportResult; the map is touched
	// exclusively from Update.
	planExportsInFlight map[string]struct{}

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

	// Exact root view cache. Unchanged accepted ticks return this complete value,
	// preserving metadata and function fields as well as content.
	viewCache              tea.View
	viewCacheValid         bool
	viewCacheInitialized   bool
	viewCacheSensitive     bool
	foreground             viewForeground
	paneHidden             bool
	terminalExecInProgress bool
	tmuxVisibilityProbe    func(context.Context) bool
	visibilityGeneration   uint64

	// Window state
	width, height int
	topRow        string
	showTopMargin bool

	// Content area height (height minus editor, tab bar, resize handle, status bar)
	contentHeight int

	// Editor resize state
	composer     composerHeight
	contextBar   *contextbar.Model
	isDragging   bool
	composerGrip resizegrip.Reveal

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

	// The lifetime context is immutable; themeMu guards run replacement and joining.
	themeMu        sync.Mutex
	themeCtx       context.Context //nolint:containedctx // Owns theme watching across UI and external shutdown.
	cancelThemes   context.CancelFunc
	themeWatcher   themeFileWatcher
	themeChanges   chan messages.ThemeFileChangedMsg
	cancelThemeRun context.CancelFunc
	themeRunDone   <-chan struct{}
	themeRunRef    string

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

	// lightDarkModeSet is true while DEC mode 2031 (terminal color-scheme
	// reports) is enabled. Set when the auto theme turns the mode on, so the
	// quit path knows to reset it and leave no stray reports in the shell.
	lightDarkModeSet bool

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

	// layoutSettings is the active TUI layout customization (sidebar position
	// and section visibility). Shared by every tab and managed via /settings.
	layoutSettings messages.LayoutSettings

	// sendMode is what happens to messages sent while the agent is working:
	// steer into the ongoing stream (default) or queue until the turn ends.
	// Shared by every tab and managed via /settings.
	sendMode messages.SendMode

	// interruptMode is how Esc interrupts a running stream (confirmation
	// dialog, double-tap, or immediate). Shared by every tab and managed
	// via /settings.
	interruptMode messages.InterruptMode

	// showBanner displays the ASCII-art startup banner on an empty
	// conversation. Shared by every tab and managed via /settings.
	showBanner             bool
	startupBannerAnimation bool
	bannerSnow             bool
	// compactWorkLog groups agent activity into Work blocks on new and existing tabs.
	compactWorkLog bool
	// visibleReplies is the prose-retention policy applied to every tab's transcript.
	visibleReplies messages.VisibleReplies

	// buildCommandCategories is a function that returns the list of command categories.
	buildCommandCategories func(context.Context, tea.Model) []commands.Category

	appName    string
	appVersion string

	// disabledCommands holds slash commands to hide and disable.
	// Normalized to start with "/".
	disabledCommands map[string]bool

	imageWriter *tuiimage.Writer
}

type themeFileWatcher interface {
	Run(ctx context.Context, themeRef string, ready func()) error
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
	return func(m *appModel) { m.startupBannerAnimation = true }
}

// WithBannerSnow lets snow fall around the startup banner while it is shown.
func WithBannerSnow() Option {
	return func(m *appModel) { m.bannerSnow = true }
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
	themeCtx, cancelThemes := context.WithCancel(ctx)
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
		ar:            ar,
		composerGrip:  resizegrip.NewReveal(ar),
		shutdownDone:  ctx.Done(),
		themeCtx:      themeCtx,
		cancelThemes:  cancelThemes,
		loginCtx:      loginCtx,
		cancelLogins:  cancelLogins,
		themeChanges:  make(chan messages.ThemeFileChangedMsg),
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
		layoutSettings:                layoutSettingsFromConfig(userSettings.GetLayout()),
		sendMode:                      messages.ParseSendMode(userSettings.GetBusySendMode()),
		interruptMode:                 messages.ParseInterruptMode(userSettings.GetInterruptConfirmation()),
		showBanner:                    userSettings.GetShowBanner(),
		showTopMargin:                 userSettings.GetTopMargin(),
		compactWorkLog:                userSettings.GetCompactWorkLog(),
		visibleReplies:                messages.ParseVisibleReplies(userSettings.GetVisibleReplies()),
		keyboardEnhancementsSupported: termfeatures.SupportsModifiedEnter(os.Getenv),
		dockerDesktop:                 os.Getenv("TERM_PROGRAM") == "docker_desktop",
		markdown:                      markdowntransform.Start(markdownCtx, userSettings.MarkdownTransformers),
		stopMarkdown:                  stopMarkdown,
		markdownDone:                  markdownCtx.Done(),
		appName:                       "docker agent",
		appVersion:                    version.Version,
	}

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
	initialChatPage.SetCompactWorkLog(m.compactWorkLog)
	initialChatPage.SetVisibleReplies(m.visibleReplies)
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

	m.themeWatcher = styles.NewThemeWatcher(m.sendThemeChange)
	m.watchCurrentTheme()
}

// watchCurrentTheme points the theme watcher at the currently applied theme
// so edits to its backing file hot-reload it. The watcher no-ops for themes
// without a user theme file (e.g. built-ins).
func (m *appModel) watchCurrentTheme() {
	m.themeMu.Lock()
	defer m.themeMu.Unlock()

	themeRef := styles.CurrentTheme().Ref
	if m.cancelThemeRun != nil {
		select {
		case <-m.themeRunDone:
		default:
			// Restarting would drop an edit still in the watcher's debounce window.
			if themeRef == m.themeRunRef {
				return
			}
		}
		m.cancelThemeRun()
		<-m.themeRunDone
	}
	if m.themeWatcher == nil || m.themeCtx.Err() != nil {
		return
	}
	if themeRef == "" {
		return
	}
	ctx, cancel := context.WithCancel(m.themeCtx)
	m.cancelThemeRun = cancel
	watcher := m.themeWatcher
	ready, done := make(chan struct{}), make(chan struct{})
	m.themeRunDone = done
	m.themeRunRef = themeRef
	go func() {
		defer close(done)
		defer cancel()
		if err := watcher.Run(ctx, themeRef, func() { close(ready) }); err != nil {
			slog.WarnContext(ctx, "Failed to watch theme file", "theme", themeRef, "error", err)
		}
	}()
	select {
	case <-ready:
	case <-done:
	}
}

// sendThemeChange never ties filesystem cleanup to the UI consuming a message.
func (m *appModel) sendThemeChange(ctx context.Context, themeRef string) {
	select {
	case m.themeChanges <- messages.ThemeFileChangedMsg{ThemeRef: themeRef}:
	case <-ctx.Done():
	}
}

func (m *appModel) waitForThemeChange() tea.Cmd {
	ctx, changes := m.themeCtx, m.themeChanges
	if changes == nil {
		return nil
	}
	return func() tea.Msg {
		select {
		case msg := <-changes:
			return msg
		case <-ctx.Done():
			return nil
		}
	}
}

// reapplyKeyboardEnhancements forwards the cached keyboard enhancements message
// to the active chat page and editor so new/replaced instances pick up the
// terminal's key disambiguation support.
func (m *appModel) reapplyKeyboardEnhancements() {
	if m.keyboardEnhancements == nil {
		return
	}
	_ = m.updateChatCmd(*m.keyboardEnhancements)
	_ = m.updateEditorCmd(*m.keyboardEnhancements)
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
		chat.WithLayoutSettings(m.layoutSettings),
		chat.WithSendMode(m.sendMode),
		chat.WithInterruptMode(m.interruptMode),
		chat.WithShowBanner(m.showBanner),
		chat.WithBannerInteraction(m.startupBannerAnimation),
		chat.WithBannerSnow(m.bannerSnow),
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

// The popup is shared by all tabs. Dismiss it before replacing its editor.
func (m *appModel) dismissCompletions() {
	if m.activeTab != nil && m.activeTab.editor != nil {
		m.activeTab.editor.Update(completion.CloseMsg{})
	}
	if m.completions != nil {
		m.completions.Update(completion.CloseMsg{})
	}
}

// initSessionComponents creates a new chat page, session state, and editor for
// the given app, then activates the owning tab.
func (m *appModel) initSessionComponents(tabID string, a *app.App, sess *session.Session) {
	m.dismissCompletions()
	m.resetResizeGrips()
	m.cancelSidebarPlanEdit()
	tab := m.ensureTab(tabID)
	if tab.chatPage != nil {
		m.retireAttention(tab)
		tab.pendingStartup = nil
		chat.Cleanup(tab.chatPage)
	}
	ss := service.NewSessionState(sess)
	ss.SetCurrentAgentName(sess.AgentName)
	opts := append(m.chatPageOpts(), m.runLifecycleOption(tab))
	cp := chat.New(m.ar, m.ctx(), a, ss, opts...)
	cp.Update(m.planSidebarData)
	cp.SetRoutingID(tabID)
	cp.SetCompactWorkLog(m.compactWorkLog)
	cp.SetVisibleReplies(m.visibleReplies)
	ed := editor.New(m.history, m.editorOpts()...)

	tab.chatPage = cp
	tab.sessionState = ss
	tab.editor = ed
	m.resetComposerHeight()

	m.application = a
	m.activeTab = tab
}

// initAndFocusComponents returns a batch of commands that initializes and focuses
// the active chat page and editor, then resizes everything.
func (m *appModel) initAndFocusComponents() tea.Cmd {
	m.reapplyKeyboardEnhancements()
	return tea.Batch(
		m.activeTab.chatPage.Init(),
		chat.WatchGitBranch(m.activeTab.chatPage),
		m.activeTab.editor.Init(),
		m.activeTab.editor.Focus(),
		m.resizeAll(),
		m.refreshPlanSidebarCmd(),
	)
}

func (m *appModel) contextShutdownCmd() tea.Cmd {
	return func() tea.Msg {
		go func() {
			<-m.shutdownDone
			m.cleanupManagedResources()
		}()
		return nil
	}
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

// autoThemeInitCmd enables DEC mode 2031 (terminal color-scheme reports) so
// terminals that support it push light/dark changes live while the auto
// theme is active. Terminals without the mode ignore the sequence. When the
// auto theme is off nothing is emitted, keeping default runs byte-identical.
func (m *appModel) autoThemeInitCmd() tea.Cmd {
	if !styles.AutoThemeEnabled() {
		return nil
	}
	m.lightDarkModeSet = true
	return tea.Raw(ansi.SetModeLightDark)
}

// quitCmd returns tea.Quit, first resetting DEC mode 2031 when the auto
// theme enabled it, so the terminal stops sending color-scheme reports
// after exit.
func (m *appModel) quitCmd() tea.Cmd {
	m.notificationStopped = true
	m.notification.ResetAvoidance()
	statusCmd := m.retireProgramStatus()
	// Bubble Tea leaves the final frame in scrollback in lean mode.
	m.paneHidden, m.viewCacheValid = false, false
	m.tmuxVisibilityProbe = nil
	m.visibilityGeneration++
	if !m.lightDarkModeSet {
		return tea.Sequence(statusCmd, tea.Quit)
	}
	m.lightDarkModeSet = false
	return tea.Sequence(statusCmd, tea.Raw(ansi.ResetModeLightDark), tea.Quit)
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

func (m *appModel) initTabs() tea.Cmd {
	shutdownCmd := m.contextShutdownCmd()
	// If a different tab should be active on startup, switch to it directly.
	// The initial tab's pending restore stays lazy — it will be loaded via
	// handleSwitchTab when the user eventually opens it, just like every
	// other non-active restored tab.
	if m.pendingActiveTab != "" {
		tabID := m.pendingActiveTab
		m.pendingActiveTab = ""
		_, switchCmd := m.handleSwitchTab(tabID)
		if m.supervisor.ActiveID() != tabID {
			return tea.Batch(m.initTabs(), switchCmd)
		}
		return tea.Batch(m.dialogMgr.Init(), switchCmd, m.syncInputCursor(), shutdownCmd)
	}

	// If the initial tab has a pending session restore, go through
	// replaceActiveSession — the same code path as the /sessions command.
	activeID := m.supervisor.ActiveID()
	var restoreFailure tea.Cmd
	if tab := m.tabs[activeID]; tab != nil && tab.pendingRestore != nil {
		oldSessionID := *tab.pendingRestore
		tab.pendingRestore = nil
		if store := m.application.SessionStore(); store != nil {
			if sess, err := store.GetSession(m.ctx(), oldSessionID); err == nil {
				_, cmd := m.replaceActiveSession(m.ctx(), sess)
				if m.application.Session() != sess {
					restoreFailure = cmd
					fallbackID := m.application.Session().ID
					m.clearFailedRestoreTab(activeID, oldSessionID, fallbackID)
					m.persistActiveTab(fallbackID)
				} else {
					if m.persistTabsEnabled() && sess.WorkingDir != "" {
						if err := m.tuiStore.UpdateTabWorkingDir(m.ctx(), oldSessionID, sess.WorkingDir); err != nil {
							slog.Warn("Failed to update persisted working dir", "error", err)
						}
					}

					cmd = tea.Batch(cmd, m.applySidebarCollapsed(activeID))
					m.persistActiveTab(sess.ID)

					return tea.Batch(m.dialogMgr.Init(), cmd, m.syncInputCursor(), shutdownCmd)
				}
			}
		}
	}

	return tea.Batch(
		restoreFailure,
		shutdownCmd,
		m.dialogMgr.Init(),
		m.activeTab.chatPage.Init(),
		chat.WatchGitBranch(m.activeTab.chatPage),
		m.activeTab.editor.Init(),
		m.activeTab.editor.Focus(),
		m.syncInputCursor(),
	)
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
			m.viewCacheValid = false
		}
		return m, cmd
	}

	if m.application != nil && !m.application.IsCurrentOperation(msg) {
		return m, nil
	}
	var resume tea.Cmd
	if m.terminalExecInProgress {
		m.terminalExecInProgress = false
		if !m.paneHidden {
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
	return chat.SyncBannerSnow(m.activeTab.chatPage, m.ready && !m.paneHidden && !m.leanMode && m.err == nil)
}

// syncInputCursor supplies the input with the app's visibility/focus decision.
// Timing and delivery to the individual input do not depend on screen updates.
func (m *appModel) syncInputCursor() tea.Cmd {
	var current input.Cursor
	if !m.paneHidden && m.terminalFocus != terminalBlurred {
		switch {
		case m.dialogMgr != nil && m.dialogMgr.Open():
			current = input.CursorOf(m.dialogMgr.TopDialog())
		case m.focusedPanel == PanelEditor:
			current = input.CursorOf(m.activeTab.editor)
		case m.focusedPanel == PanelContent:
			current = input.CursorOf(m.activeTab.chatPage)
		}
	}
	if current != nil && !current.Focused() {
		current = nil
	}
	cmd := input.Expose(m.exposedInput, current)
	if m.exposedInput != current {
		m.exposedInput = current
		m.viewCacheValid = false
	}
	return cmd
}

func tabVisualGeneration(tabBar *tabbar.TabBar) uint64 {
	if tabBar == nil {
		return 0
	}
	return tabBar.VisualGeneration()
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
	beforeResizeGrip := m.composerGrip.Generation()
	beforeContentHeight := m.contentHeight
	wasCached := m.viewCacheValid
	cached := m.viewCache
	canRestore := m.canRestorePointerCache(msg)
	defer func() {
		if canRestore && wasCached && m.activeTab.chatPage.VisualGeneration() == beforeVisual &&
			sidebarVisualGeneration(m.activeTab.chatPage) == beforeSidebarVisual &&
			tabVisualGeneration(m.tabBar) == beforeTabVisual &&
			m.composerGrip.Generation() == beforeResizeGrip && m.contentHeight == beforeContentHeight {
			m.viewCache, m.viewCacheValid = cached, true
		}
	}()
	if _, isTick := msg.(animation.TickMsg); !isTick && !m.canReuseUsageView(msg) {
		m.viewCacheValid = false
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

	switch msg := msg.(type) {
	// --- Routing & Animation ---

	case messages.RoutedMsg:
		return m.handleRoutedMsg(msg)

	case chat.GlobalMsg:
		tab := m.tabs[msg.TabID]
		if tab == nil || tab.chatPage != msg.Origin {
			return m, nil
		}
		runner := m.supervisor.GetRunner(msg.TabID)
		if runner == nil || runner.App != msg.Application {
			return m, nil
		}
		return m.Update(msg.Inner)

	case animation.TickMsg:
		accepted, ok := m.ar.Accept(msg)
		if !ok {
			return m, nil
		}
		msg = accepted
		m.composerGrip.Tick(msg)
		if m.tabBar != nil {
			m.tabBar.TickHover(msg)
		}
		cmds := []tea.Cmd{m.updateChatCmd(msg), m.updateDialogCmd(msg), m.tickComposerHeight(msg)}
		if bar := m.attachmentBar(); bar != nil {
			bar.Tick(msg)
		}
		if m.contextBar != nil {
			m.contextBar.Update(msg)
		}
		// Update working spinner
		if m.leanMode && m.activeTab.chatPage.IsWorking() {
			model, cmd := m.workingSpinner.Update(msg)
			m.workingSpinner = model.(spinner.Spinner)
			cmds = append(cmds, cmd)
		}
		// Root-owned title and tab indicators are time-based rather than stateful
		// children, so include their rendered frame boundaries in the shared
		// dirty decision.
		before, after := msg.ElapsedBounds()
		if m.activeTab.chatPage.IsWorking() && animation.Chat.FrameIndexAt(before) != animation.Chat.FrameIndexAt(after) {
			msg.MarkDirty()
		}
		if m.supervisor != nil {
			if tabs, _ := m.supervisor.GetTabs(); anyRunningTab(tabs) && animation.TabBusy.FrameIndexAt(before) != animation.TabBusy.FrameIndexAt(after) {
				msg.MarkDirty()
			}
		}
		updated, notificationCmd := m.notification.Update(msg)
		m.notification = updated
		cmds = append(cmds, notificationCmd, m.ar.Continue())
		if msg.Dirty() {
			m.viewCacheValid = false
		}
		return m, tea.Batch(cmds...)

	// --- Tab management ---

	case messages.TabsUpdatedMsg:
		// Subscription and lifecycle notifications may arrive out of order.
		cmd := m.refreshTabs()
		return m, cmd

	case messages.SpawnSessionMsg:
		return m.handleSpawnSession(msg.WorkingDir)

	case messages.SwitchTabMsg:
		return m.handleSwitchTab(msg.SessionID)

	case messages.CloseTabMsg:
		return m.handleCloseTab(msg.SessionID)

	case messages.ReorderTabMsg:
		m.handleReorderTab(msg)
		return m, nil

	case messages.ToggleSidebarMsg:
		if m.hideSidebar {
			return m, nil
		}
		if m.persistTabsEnabled() {
			persistedID := m.persistedSessionID(m.supervisor.ActiveID())
			if err := m.tuiStore.ToggleSidebarCollapsed(m.ctx(), persistedID); err != nil {
				slog.Warn("Failed to persist sidebar collapsed state", "error", err)
			}
		}
		return m, nil

	// --- Focus requests from content view ---

	case messages.RequestFocusMsg:
		switch msg.Target {
		case messages.PanelMessages:
			focusCmd := m.setPanelFocus(PanelContent)
			if msg.ClickX != 0 || msg.ClickY != 0 {
				return m, tea.Batch(focusCmd, m.activeTab.chatPage.FocusMessageAt(msg.ClickX, msg.ClickY))
			}
			if focusCmd != nil {
				return m, focusCmd
			}
			return m, m.activeTab.chatPage.FocusMessages()
		case messages.PanelSidebarTitle:
			m.setPanelFocus(PanelContent)
			m.activeTab.chatPage.BlurMessages()
			return m, nil
		case messages.PanelEditor:
			if m.focusedPanel != PanelEditor {
				cmd := m.setPanelFocus(PanelEditor)
				return m, cmd
			}
			cmd := m.syncComposerHeight()
			return m, cmd
		}
		return m, nil

	// --- Working state from content view ---

	case messages.WorkingStateChangedMsg:
		return m.handleWorkingStateChanged(msg)

	// --- Statusbar invalidation ---

	case messages.InvalidateStatusBarMsg:
		m.statusBar.InvalidateCache()
		return m, nil

	// --- Window / Terminal ---

	case tea.WindowSizeMsg:
		if m.imageWriter != nil {
			m.imageWriter.Invalidate()
		}
		cmd := m.handleWindowResize(msg.Width, msg.Height)
		return m, cmd

	case terminalExecMsg:
		// Hosts without the handoff filter still run the original process.
		return m, func() tea.Msg { return msg.exec }

	case tea.SuspendMsg:
		if goruntime.GOOS == "windows" || m.paneHidden {
			return m, nil
		}
		return m, m.ar.Resume()

	case tea.BlurMsg:
		m.resetResizeGrips()
		m.terminalFocus = terminalBlurred
		if m.tabBar != nil {
			m.tabBar.CancelHover()
		}
		return m, nil

	case tea.FocusMsg:
		// Focus proves visibility and supersedes any in-flight tmux snapshot.
		m.visibilityGeneration++
		resume := m.setPaneHidden(false)
		// Filter spurious FocusMsg: RestoreTerminal re-enables focus
		// reporting which delivers a FocusMsg even when we never blurred.
		if m.terminalFocus == terminalFocused {
			return m, resume
		}
		m.terminalFocus = terminalFocused

		cmds := []tea.Cmd{resume}
		if styles.AutoThemeEnabled() {
			// Terminals without mode 2031 can still flip their appearance
			// while we're in the background; re-query on focus so the auto
			// theme catches up.
			cmds = append(cmds, tea.RequestBackgroundColor)
		}
		if m.dockerDesktop && m.program != nil {
			// Docker Desktop: the terminal may have lost all mode state (alt
			// screen, mouse tracking, keyboard enhancements, background
			// color, etc.). A full release/restore cycle re-emits every mode
			// sequence and forces a complete repaint.
			cmds = append(cmds, func() tea.Msg {
				_ = m.program.ReleaseTerminal()
				_ = m.program.RestoreTerminal()
				return nil
			})
		}
		return m, tea.Batch(cmds...)

	case tea.BackgroundColorMsg:
		return m.handleColorSchemeChange(msg.IsDark())

	// DEC mode 2031 color-scheme reports. bubbletea passes these ultraviolet
	// events through untyped, so they are matched here directly.
	case uv.DarkColorSchemeEvent:
		return m.handleColorSchemeChange(true)

	case uv.LightColorSchemeEvent:
		return m.handleColorSchemeChange(false)

	case tea.KeyboardEnhancementsMsg:
		m.keyboardEnhancements = &msg
		m.keyboardEnhancementsSupported = msg.Flags != 0 || termfeatures.SupportsModifiedEnter(os.Getenv)
		m.statusBar.InvalidateCache()
		return m, tea.Batch(m.updateChatCmd(msg), m.updateEditorCmd(msg))

	// --- Keyboard input ---

	case tea.KeyPressMsg:
		return m.handleKeyPress(msg)

	case tea.PasteMsg:
		if m.dialogMgr.Open() {
			return m.forwardDialog(msg)
		}
		// When inline editing a past message, forward paste to the chat page
		// so the messages component can insert content into the inline textarea.
		if m.activeTab.chatPage.IsInlineEditing() {
			return m.forwardChat(msg)
		}
		// Forward paste to editor
		return m.forwardEditor(msg)

	case editor.ClipboardMsg:
		return m.routeClipboard(msg)

	// --- Mouse ---

	case tea.MouseClickMsg:
		return m.handleMouseClick(msg)

	case tea.MouseMotionMsg:
		return m.handleMouseMotion(msg)

	case tea.MouseReleaseMsg:
		return m.handleMouseRelease(msg)

	case messages.WheelCoalescedMsg:
		return m.handleWheelCoalesced(msg)

	// --- Dialog lifecycle ---

	case dialog.OpenDialogMsg:
		if !m.leanMode && dialog.IsHelpDialog(msg.Model) && m.dialogMgr.HasDialog(dialog.IsHelpDialog) {
			return m, nil
		}
		if dialog.IsAuthDialog(msg.Model) {
			if cmd, blocked := m.rejectAuthDialogOpen(msg.Model); blocked {
				return m, cmd
			}
		}
		m.cancelSidebarPlanEdit()
		return m.forwardDialog(msg)
	case dialog.CloseDialogMsg:
		if msg.ElicitationID != "" {
			prompt, ok := m.dialogMgr.TopBackgroundEvent().(*runtime.ElicitationRequestEvent)
			if !ok || prompt.ElicitationID != msg.ElicitationID {
				return m, nil
			}
		}
		if m.programStatus != nil {
			m.activeTab.programStatus.Resolve(m.dialogMgr.TopBackgroundEvent())
		}
		return m.forwardDialog(msg)
	case dialog.ClosePlanDetailMsg:
		return m.forwardDialog(msg)
	case dialog.CloseLoginDialogMsg:
		return m.forwardDialog(msg)
	case dialog.CloseLogoutDialogMsg:
		return m.forwardDialog(msg)

	case dialog.ExitConfirmedMsg:
		m.clearProgramResume()
		m.cleanupAll()
		quit := m.quitCmd()
		return m, quit

	case dialog.RuntimeResumeMsg:
		m.application.Resume(msg.Request)
		return m, nil

	case dialog.MultiChoiceResultMsg:
		if msg.DialogID == dialog.ToolRejectionDialogID {
			if msg.Result.IsCancelled {
				return m, nil
			}
			resumeMsg := dialog.HandleToolRejectionResult(msg.Result)
			if resumeMsg != nil {
				return m, tea.Sequence(
					core.CmdHandler(dialog.CloseDialogMsg{}),
					core.CmdHandler(*resumeMsg),
				)
			}
		}
		return m, nil

	// --- Getting-started tour ---

	case messages.StartTourMsg:
		return m.handleStartTour()

	case messages.TourFinishedMsg:
		return m.handleTourFinished(msg.Completed)

	case dialog.TourOfferResultMsg:
		return m.handleTourOfferResult(msg.Choice)

	// --- Terminal bell ---

	case messages.BellMsg:
		// Ring the terminal bell to alert the user that an inactive tab needs attention.
		// The BEL character (\a) is written to stderr which is typically the terminal.
		_, _ = fmt.Fprint(os.Stderr, "\a")
		return m, nil

	// --- Notifications ---

	case notificationCopiedMsg:
		m.notification = m.notification.MarkCopied(msg.ID)
		return m, nil

	case notification.ShowMsg, notification.HideMsg, notification.DismissMsg, notification.AutoHideMsg:
		updated, cmd := m.notification.Update(msg)
		m.notification = updated
		return m, cmd

	// --- Runtime event specializations ---

	case *runtime.TeamInfoEvent:
		m.activeTab.sessionState.SetAvailableAgents(msg.AvailableAgents)
		if msg.CurrentAgent != "" {
			m.activeTab.sessionState.SetCurrentAgentName(msg.CurrentAgent)
		}
		return m.forwardChat(msg)

	case *runtime.AgentInfoEvent:
		m.activeTab.sessionState.SetCurrentAgentName(msg.AgentName)
		m.application.TrackCurrentAgentModel(msg.Model)
		return m.forwardChat(msg)

	case *runtime.SessionTitleEvent:
		if msg.Title != "" && !m.activeTab.sessionState.ApplyTitleEvent(msg) {
			return m, nil
		}
		return m.forwardChat(msg)

	case *runtime.PlanChangedEvent:
		return m.handlePlanChangedEvent(msg)

	// --- New session (slash command /new) ---

	case messages.NewSessionMsg:
		// /new spawns a new tab when a session spawner is configured.
		return m.handleNewSession(msg)

	case messages.ClearSessionMsg:
		// /clear resets the current tab with a fresh session in the same working dir.
		return m.handleClearSession()

	// --- Exit ---

	case messages.ExitSessionMsg:
		// If multiple tabs are open, close only the current tab instead of
		// quitting the entire application (see #2373).
		if m.supervisor != nil && m.supervisor.Count() > 1 {
			return m.handleCloseTab(m.supervisor.ActiveID())
		}
		m.clearProgramResume()
		m.cleanupAll()
		quit := m.quitCmd()
		return m, quit

	case messages.ExitAfterFirstResponseMsg:
		m.cleanupAll()
		quit := m.quitCmd()
		return m, quit

	// --- SendMsg from editor ---

	case messages.RestorePendingMessagesMsg:
		return m.restorePendingDraft(m.activeTab, msg)

	case messages.StartupPromptsMsg:
		return m.handleStartupPrompts(msg)
	case startupDialogMsg:
		if deferred, cmd := m.deferStartupAction(msg.sessionID, msg, msg.count); deferred {
			return m, cmd
		}
		return m.Update(msg.open)
	case messages.SendMsg:
		// Forward send messages to the active content view
		if m.history != nil && !msg.BypassQueue {
			// Input history persists text only. Keep queued messages intact for Alt+Up.
			content := msg.Content
			for _, att := range msg.Attachments {
				if len(att.Data) > 0 && att.Placeholder != "" {
					content = strings.ReplaceAll(content, att.Placeholder, "["+att.Name+" unavailable, paste again]")
				}
			}
			_ = m.history.Add(content)
		}
		return m.forwardChat(msg)

	// --- File attachments (routed to editor) ---

	case messages.InsertFileRefMsg:
		if err := m.activeTab.editor.AttachFile(msg.FilePath); err != nil {
			slog.Warn("failed to attach file", "path", msg.FilePath, "error", err)
			return m, nil
		}
		return m, tea.Batch(notification.SuccessCmd("File attached: "+msg.FilePath), m.syncComposerHeight())

	// --- Agent management ---

	case messages.SwitchAgentMsg:
		return m.handleSwitchAgent(msg.AgentName)

	case messages.ShowAgentDetailsMsg:
		return m.handleShowAgentDetails(msg.AgentName)

	// --- Session browser ---

	case messages.OpenSessionBrowserMsg:
		return m.handleOpenSessionBrowser()

	case messages.LoadSessionMsg:
		return m.handleLoadSession(msg.SessionID)

	case messages.BranchFromEditMsg:
		return m.handleBranchFromEdit(msg)

	case messages.ForkSessionMsg:
		return m.handleForkSession()

	case messages.AskSideQuestionMsg:
		return m.handleAskSideQuestion(msg.Question)

	case startupCommandMsg:
		return m.handleStartupCommand(msg)
	case messages.OpenLoginDialogMsg:
		return m.handleOpenLoginDialog(msg.Provider)

	case messages.OpenLogoutDialogMsg:
		return m.handleOpenLogoutDialog(msg.Provider, nil)

	// --- Session commands (slash commands, command palette) ---

	case messages.ToggleYoloMsg:
		return m.handleToggleYolo()

	case messages.TogglePauseMsg:
		return m.handleTogglePause()

	case messages.ToggleHideToolResultsMsg:
		return m.handleToggleHideToolResults()

	case messages.ToggleSplitDiffMsg:
		return m.handleToggleSplitDiff()

	case messages.ClearQueueMsg:
		return m.forwardChat(msg)

	case messages.CompactSessionMsg:
		return m.handleCompactSession(msg)

	case messages.CopySessionToClipboardMsg:
		return m.handleCopySessionToClipboard()

	case messages.CopyLastResponseToClipboardMsg:
		return m.handleCopyLastResponseToClipboard()

	case messages.UndoSnapshotMsg:
		return m.handleUndoSnapshot()

	case messages.ShowSnapshotsDialogMsg:
		return m.handleShowSnapshotsDialog()

	case messages.ResetSnapshotMsg:
		return m.handleResetSnapshot(msg.Keep)

	case messages.EvalSessionMsg:
		return m.handleEvalSession(msg.Filename)

	case messages.ExportSessionMsg:
		return m.handleExportSession(msg.Filename)

	case messages.ToggleSessionStarMsg:
		sessionID := msg.SessionID
		if sessionID == "" {
			if sess := m.application.Session(); sess != nil {
				sessionID = sess.ID
			} else {
				return m, nil
			}
		}
		return m.handleToggleSessionStar(sessionID)

	case messages.DeleteSessionMsg:
		return m.handleDeleteSession(msg.SessionID)

	case messages.SetSessionTitleMsg:
		return m.handleSetSessionTitle(msg.Title)

	case messages.RegenerateTitleMsg:
		return m.handleRegenerateTitle()

	case messages.ShowCostDialogMsg:
		return m.handleShowCostDialog()

	case messages.ShowContextDialogMsg:
		return m.handleShowContextDialog()

	case messages.DropAttachedFileMsg:
		return m.handleDropAttachedFile(msg.Path)

	case messages.ShowPermissionsDialogMsg:
		return m.handleShowPermissionsDialog()

	case messages.ShowToolsDialogMsg:
		return m.handleShowToolsDialog()

	case messages.ShowSkillsDialogMsg:
		return m.handleShowSkillsDialog()

	// --- Plan browser (/plans) ---

	case messages.ShowPlanBrowserMsg:
		return m.handleShowPlanBrowser()

	case messages.RefreshPlansMsg:
		return m.handleRefreshPlans()

	case messages.OpenPlanDetailMsg:
		return m.handleOpenPlanDetail(msg.Ref)

	case messages.ExportPlanMsg:
		return m.handleExportPlan(msg.Ref)

	case messages.SetPlanStatusMsg:
		return m.handleSetPlanStatus(msg)

	case messages.DeletePlanMsg:
		return m.handleDeletePlan(msg)

	case messages.CreatePlanMsg:
		return m.handleCreatePlan(msg.Name)

	case messages.EditPlanMsg:
		return m.handleEditPlan(msg)
	case messages.EditSidebarPlanMsg:
		return m.handleEditSidebarPlan(msg)

	case planEditorClosedMsg:
		return m.handlePlanEditorClosed(msg)

	// Outcomes of the asynchronous plan persistence commands.
	case planStatusResultMsg:
		return m.handlePlanStatusResult(msg)

	case planDeleteResultMsg:
		return m.handlePlanDeleteResult(msg)

	case planWriteResultMsg:
		return m.handlePlanWriteResult(msg)

	// Outcomes of the asynchronous plan read commands.
	case planBrowserLoadedMsg:
		return m.handlePlanBrowserLoaded(msg)

	case planRefreshedMsg:
		return m.handlePlanRefreshed(msg)

	case planDetailLoadedMsg:
		return m.handlePlanDetailLoaded(msg)

	case planEditReadyMsg:
		return m.handlePlanEditReady(msg)

	case planExportResultMsg:
		return m.handlePlanExportResult(msg)

	case dialog.PlanBrowserDataMsg, dialog.PlanDetailDataMsg:
		return m.forwardDialog(msg)

	case messages.RestartToolsetMsg:
		return m.handleRestartToolset(msg.Name)

	case messages.AgentCommandMsg:
		return m.handleAgentCommand(msg.Command)

	case messages.StartShellMsg:
		return m.startShell()

	// --- Model picker ---

	case messages.OpenModelPickerMsg:
		return m.handleOpenModelPicker()

	case messages.RefreshModelPickerMsg:
		if !dialog.MatchesModelPickerOrigin(m.dialogMgr.TopDialog(), msg.Origin) {
			return m, nil
		}
		_, closeCmd := m.dialogMgr.Update(dialog.CloseDialogMsg{})
		model, refreshCmd := m.handleRefreshModelPicker(msg.Query)
		return model, tea.Batch(closeCmd, refreshCmd)

	case modelPickerRefreshResult:
		if m.tabs[msg.tabID] != m.activeTab || m.activeTab.chatPage != msg.origin || m.application != msg.application {
			return m, nil
		}
		return m.handleModelPickerRefreshed(msg)

	case modelPickerRefreshEffect:
		if m.tabs[msg.tabID] != m.activeTab || m.activeTab.chatPage != msg.origin || m.application != msg.application {
			return m, nil
		}
		return m.Update(msg.inner)

	case messages.ChangeModelMsg:
		return m.handleChangeModel(msg.ModelRef)

	case messages.SetThinkingLevelMsg:
		return m.handleSetThinkingLevel(msg.Level)

	// --- Theme picker ---

	case messages.OpenThemePickerMsg:
		return m.handleOpenThemePicker()

	case messages.ChangeThemeMsg:
		return m.handleChangeTheme(msg.ThemeRef)

	case messages.ThemePreviewMsg:
		return m.handleThemePreview(msg.ThemeRef)

	case messages.ThemeCancelPreviewMsg:
		return m.handleThemeCancelPreview(msg.OriginalRef)

	case messages.ThemeChangedMsg:
		return m.applyThemeChanged()

	case messages.MarkdownTransformedMsg:
		return m.handleMarkdownTransformed()

	case messages.ThemeFileChangedMsg:
		model, cmd := m.handleThemeFileChanged(msg.ThemeRef)
		return model, tea.Batch(cmd, m.waitForThemeChange())

	// --- Settings (/settings) ---

	case messages.OpenSettingsDialogMsg:
		return m.handleOpenSettingsDialog()

	case messages.PreviewLayoutMsg:
		return m.applyLayoutSettings(msg.Layout)

	case messages.ApplySettingsMsg:
		return m.handleApplySettings(msg)

	case messages.CancelLayoutPreviewMsg:
		m.applyVisibleReplies(msg.OriginalVisibleReplies)
		return m.applyLayoutSettings(msg.Original)

	case messages.PreviewVisibleRepliesMsg:
		m.applyVisibleReplies(msg.Policy)
		return m, nil

	// --- MCP prompts ---

	case messages.ShowMCPPromptInputMsg:
		return m.handleShowMCPPromptInput(msg.PromptName, msg.PromptInfo)

	case messages.MCPPromptMsg:
		return m.handleMCPPrompt(msg.PromptName, msg.Arguments)

	// --- File attachments ---

	case messages.AttachFileMsg:
		return m.handleAttachFile(msg.FilePath)

	case messages.SendAttachmentMsg:
		return m.forwardChat(msg)

	// --- URL opening ---

	case messages.OpenURLMsg:
		return m.handleOpenURL(msg.URL)

	// --- Elicitation ---

	case messages.ElicitationResponseMsg:
		return m.handleElicitationResponse(msg.Action, msg.Content, msg.ElicitationID)

	// --- Errors ---

	case error:
		m.err = msg
		return m, nil

	case *runtime.TokenUsageEvent, *runtime.EvaluationUsageEvent, *runtime.BackgroundAgentStatusEvent:
		return m.forwardChat(msg)

	default:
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
}

func (m *appModel) restorePendingDraft(tab *tabModel, msg messages.RestorePendingMessagesMsg) (tea.Model, tea.Cmd) {
	if tab == nil || tab.editor == nil {
		return m, nil
	}
	_, _ = tab.editor.Update(msg)
	if tab != m.activeTab {
		return m, nil
	}
	return m, tea.Batch(m.setPanelFocus(PanelEditor), tab.editor.Focus(), m.syncComposerHeight())
}

// handleRoutedMsg processes messages routed to specific sessions.
func (m *appModel) handleRoutedMsg(msg messages.RoutedMsg) (tea.Model, tea.Cmd) {
	if msg.Valid != nil && !msg.Valid() {
		return m, nil
	}
	runner := m.supervisor.GetRunner(msg.SessionID)
	if runner != nil && !runner.App.IsCurrentOperation(msg.Inner) {
		return m, nil
	}
	if msg.Scope != nil && (runner == nil || runner.Scope != msg.Scope) {
		return m, nil
	}
	activeID := m.supervisor.ActiveID()

	if msg.SessionID == activeID {
		// Active session: forward through Update for full processing (spinners, cmds, etc.)
		return m.Update(msg.Inner)
	}

	// Background session: update its chat page directly so streaming content accumulates.
	// Only tab-local work and global effects are dispatched for hidden pages.
	tab := m.tabs[msg.SessionID]
	if tab == nil && runner != nil {
		tab = m.ensureTab(msg.SessionID)
	}
	if restore, ok := msg.Inner.(messages.RestorePendingMessagesMsg); ok {
		return m.restorePendingDraft(tab, restore)
	}
	stateCmd := m.applyTabEvent(tab, msg.Inner)
	if tab == nil || tab.chatPage == nil {
		// A live tab may report usage before its first page is mounted. Cold
		// tabs instead get their own startup snapshot after loading.
		if tab != nil && runner != nil && runner.App != nil && runner.App.Session() != nil && tab.pendingRestore == nil {
			if usage, ok := msg.Inner.(*runtime.TokenUsageEvent); ok &&
				usage.SessionID != "" && usage.SessionID == runner.App.Session().ID &&
				usage.Usage != nil && (usage.Usage.ContextLength > 0 || usage.Usage.ContextLimit > 0) {
				tab.pendingUsage = usage
			}
		}
		return m, stateCmd
	}

	// Update session state for inactive sessions
	if event, isRuntimeEvent := msg.Inner.(runtime.Event); isRuntimeEvent {
		if sessionState := tab.sessionState; sessionState != nil {
			// Background lifecycle and usage do not change the selected agent.
			switch ev := msg.Inner.(type) {
			case *runtime.TokenUsageEvent, *runtime.EvaluationUsageEvent, *runtime.BackgroundAgentStatusEvent:
			case *runtime.TeamInfoEvent:
				sessionState.SetAvailableAgents(ev.AvailableAgents)
				if ev.CurrentAgent != "" {
					sessionState.SetCurrentAgentName(ev.CurrentAgent)
				}
			case *runtime.AgentInfoEvent:
				if ev.AgentName != "" {
					sessionState.SetCurrentAgentName(ev.AgentName)
				}
				if runner != nil && runner.App != nil {
					runner.App.TrackCurrentAgentModel(ev.Model)
				}
			default:
				if agentName := event.GetAgentName(); agentName != "" {
					sessionState.SetCurrentAgentName(agentName)
				}
			}
			m.applyPauseEvent(sessionState, msg.Inner)
		}
	}

	page, effects := tab.chatPage.UpdateEffects(msg.Inner)
	tab.chatPage = page

	// Shared plan mutations refresh visible sidebars and dialogs, regardless of origin.
	if _, isPlanChange := msg.Inner.(*runtime.PlanChangedEvent); isPlanChange && m.planDataVisible() {
		effects.Global = tea.Batch(effects.Global, m.planRefreshCmd(false))
	}
	return m, tea.Batch(stateCmd, effects.Cmd(false))
}

// applyPauseEvent advances a session's pause indicator in response to runtime
// events. The runtime emits a PausedEvent when the loop reaches an
// iteration boundary and blocks, which flips a pending "Pausing…" state to
// "Paused". A stream that stops while still "Pausing…" (e.g. the agent
// happened to finish its final turn before re-entering the loop) is likewise
// resolved to "Paused", since /pause stays armed for the next run. The arm/
// disarm transitions themselves are driven by handleTogglePause.
func (m *appModel) applyPauseEvent(ss *service.SessionState, msg tea.Msg) {
	if ss == nil {
		return
	}
	switch msg.(type) {
	case *runtime.PausedEvent:
		if ss.PauseState() != service.PauseNone {
			ss.SetPauseState(service.PausePaused)
		}
	case *runtime.StreamStoppedEvent:
		if ss.PauseState() == service.PausePausing {
			ss.SetPauseState(service.PausePaused)
		}
	}
}

// handleWorkingStateChanged updates the editor and lean-mode activity indicator.
func (m *appModel) handleWorkingStateChanged(msg messages.WorkingStateChangedMsg) (tea.Model, tea.Cmd) {
	var cmds []tea.Cmd

	// Update editor working state
	cmds = append(cmds, m.activeTab.editor.SetWorking(msg.Working), m.syncComposerHeight())

	// Start/stop working spinner
	if m.leanMode && msg.Working {
		cmds = append(cmds, m.workingSpinner.Init())
	} else {
		m.workingSpinner.Stop()
	}

	return m, tea.Batch(cmds...)
}

// handleOpenSessionBrowser opens the session browser dialog.
func (m *appModel) handleOpenSessionBrowser() (tea.Model, tea.Cmd) {
	store := m.application.SessionStore()
	if store == nil {
		return m, notification.InfoCmd("No session store configured")
	}
	sessions, err := store.GetSessionSummaries(m.ctx())
	if err != nil {
		return m, notification.ErrorCmd(fmt.Sprintf("Failed to load sessions: %v", err))
	}
	if len(sessions) == 0 {
		return m, notification.InfoCmd("No previous sessions found")
	}

	// Resolve the active workspace so the browser can group sessions started
	// in the current directory. This mirrors where a restore would land: the
	// same WorkingDir field drives replaceActiveSession.
	var workspaceDir string
	if runner := m.supervisor.GetRunner(m.supervisor.ActiveID()); runner != nil {
		workspaceDir = runner.WorkingDir
	}
	if workspaceDir == "" {
		workspaceDir, _ = os.Getwd()
	}

	return m, core.CmdHandler(dialog.OpenDialogMsg{
		Model: dialog.NewSessionBrowserDialog(sessions, workspaceDir),
	})
}

// handleLoadSession loads a saved session into the current tab (if empty) or a new tab.
func (m *appModel) handleLoadSession(sessionID string) (tea.Model, tea.Cmd) {
	store := m.application.SessionStore()
	if store == nil {
		return m, notification.ErrorCmd("No session store configured")
	}
	sess, err := store.GetSession(m.ctx(), sessionID)
	if err != nil {
		return m, notification.ErrorCmd(fmt.Sprintf("Failed to load session: %v", err))
	}

	// Check if this session is already open in another tab — switch instead of duplicating.
	if tabID := m.findTabByPersistedID(sessionID); tabID != "" {
		return m.handleSwitchTab(tabID)
	}

	// Determine working directory from the loaded session.
	workingDir := sess.WorkingDir
	if workingDir == "" {
		workingDir = m.application.Session().WorkingDir
	}
	ctx := m.ctx()

	// If the current session is empty (no messages, no title — the default state
	// when opening the TUI or creating a new tab), replace it in-place instead of
	// spawning yet another tab.
	currentSess := m.application.Session()
	if len(currentSess.Messages) == 0 && currentSess.Title == "" {
		activeID := m.supervisor.ActiveID()
		oldPersistedID := m.persistedSessionID(activeID)

		model, cmd := m.replaceActiveSession(ctx, sess)
		if m.application.Session() != sess {
			return model, cmd
		}

		// Update tuistate: replace old persisted ID with the loaded session's ID
		if m.persistTabsEnabled() {
			if err := m.tuiStore.UpdateTabSessionID(ctx, oldPersistedID, sess.ID); err != nil {
				slog.WarnContext(ctx, "Failed to update tab session ID after in-place load", "error", err)
			}
			if sess.WorkingDir != "" {
				if err := m.tuiStore.UpdateTabWorkingDir(ctx, sess.ID, sess.WorkingDir); err != nil {
					slog.WarnContext(ctx, "Failed to update tab working dir after in-place load", "error", err)
				}
			}
		}
		m.persistActiveTab(sess.ID)
		return model, cmd
	}

	slog.DebugContext(ctx, "Loading session into new tab", "session_id", sessionID)

	// Spawn a new tab.
	newSessionID, err := m.supervisor.SpawnSession(ctx, workingDir)
	if err != nil {
		return m, notification.ErrorCmd("Failed to create tab: " + err.Error())
	}

	// Persist the new tab using the loaded session's persisted ID (not the ephemeral tab ID).
	if m.persistTabsEnabled() {
		if err := m.tuiStore.AddTab(ctx, sess.ID, workingDir); err != nil {
			slog.WarnContext(ctx, "Failed to persist loaded session tab", "error", err)
		}
	}

	// Switch to the new tab so m.application points to the new app.
	model, switchCmd := m.handleSwitchTab(newSessionID)

	// Replace the blank session with the loaded one and rebuild all components.
	m.preparePageReplacement(newSessionID)
	m.bindTabSession(newSessionID, sess.ID)
	m.application.ReplaceSession(ctx, sess)
	m.initSessionComponents(newSessionID, m.application, sess)

	if sess.Title != "" {
		m.supervisor.SetRunnerTitle(newSessionID, sess.Title)
	}

	m.persistActiveTab(sess.ID)

	return model, tea.Batch(
		switchCmd,
		m.initAndFocusComponents(),
	)
}

// replaceActiveSession replaces the current (empty) tab's session with a loaded one in-place.
// If the loaded session's working directory differs from the runner's current one,
// a fresh runtime is spawned via the supervisor so that tools operate in the correct directory.
func (m *appModel) replaceActiveSession(ctx context.Context, sess *session.Session) (tea.Model, tea.Cmd) {
	activeID := m.supervisor.ActiveID()
	runner := m.supervisor.GetRunner(activeID)
	sessWorkingDir := sess.WorkingDir
	if sessWorkingDir != "" && runner != nil && sessWorkingDir != runner.WorkingDir {
		spawner := m.supervisor.Spawner()
		if spawner == nil {
			return m, notification.ErrorCmd("Cannot restore session: workspace runtime is unavailable")
		}
		newApp, _, spawnCleanup, err := spawner(ctx, sessWorkingDir)
		if err != nil {
			return m, notification.ErrorCmd(fmt.Sprintf("Cannot restore session workspace: %v", err))
		}
		m.supervisor.ReplaceRunnerApp(ctx, activeID, newApp, sessWorkingDir, spawnCleanup)
		m.application = newApp
	}

	m.preparePageReplacement(activeID)
	m.bindTabSession(activeID, sess.ID)
	slog.DebugContext(ctx, "Replacing empty session in-place", "tab_id", activeID, "loaded_session", sess.ID)
	if tab := m.tabs[activeID]; tab != nil && tab.editor != nil {
		tab.editor.Cleanup()
	}

	// Replace the session in the app and rebuild all per-session components.
	m.application.ReplaceSession(ctx, sess)
	m.initSessionComponents(activeID, m.application, sess)
	if !m.ready {
		m.startupContextPage = m.activeTab.chatPage
	}

	if sess.Title != "" {
		m.supervisor.SetRunnerTitle(activeID, sess.Title)
	}

	cmd := m.initAndFocusComponents()
	return m, cmd
}

func (m *appModel) resetDialogManager() {
	// A queued close-all would target the replacement stack.
	m.dialogMgr.Update(dialog.CloseAllDialogsMsg{})
	m.dialogMgr = dialog.NewWithAnimation(m.ar)
}

// handleClearSession resets the current tab by creating a fresh session
// in the same working directory.
func (m *appModel) handleClearSession() (tea.Model, tea.Cmd) {
	activeID := m.supervisor.ActiveID()
	oldPersistedID := m.persistedSessionID(activeID)

	// Cleanup old editor for the active session.
	if tab := m.tabs[activeID]; tab != nil && tab.editor != nil {
		tab.editor.Cleanup()
	}

	// Create a fresh session in the same app, preserving the working dir.
	m.preparePageReplacement(activeID)
	m.application.NewSession()
	newSess := m.application.Session()
	m.bindTabSession(activeID, newSess.ID)

	// Rebuild all per-session UI components.
	m.initSessionComponents(activeID, m.application, newSess)
	m.resetDialogManager()
	m.supervisor.SetRunnerTitle(activeID, "")
	m.activeTab.sessionState.SetSessionTitle("")
	m.activeTab.sessionState.SetPreviousMessage(nil)

	// Update persisted tab to point to the new session.
	if m.persistTabsEnabled() {
		ctx := m.ctx()
		if err := m.tuiStore.UpdateTabSessionID(ctx, oldPersistedID, newSess.ID); err != nil {
			slog.WarnContext(ctx, "Failed to update tab session ID after clear", "error", err)
		}
	}
	m.persistActiveTab(newSess.ID)

	m.reapplyKeyboardEnhancements()

	return m, tea.Batch(
		tea.Sequence(
			m.activeTab.chatPage.Init(),
			m.resizeAll(),
			m.activeTab.editor.Focus(),
		),
		chat.WatchGitBranch(m.activeTab.chatPage),
	)
}

// handleNewSession handles /new. Without a directory argument it keeps the
// generic behavior (configured default or picker); with one it resolves and
// validates the requested directory before spawning there, so an explicit
// argument wins over the configured default.
func (m *appModel) handleNewSession(msg messages.NewSessionMsg) (tea.Model, tea.Cmd) {
	requested := strings.TrimSpace(msg.WorkingDir)
	if requested == "" {
		return m.handleSpawnSession("")
	}
	workingDir, err := m.resolveNewSessionDir(requested)
	if err != nil {
		return m, notification.ErrorCmd("Cannot start a new session: " + err.Error())
	}
	return m.handleSpawnSession(workingDir)
}

// resolveNewSessionDir turns a user-supplied /new argument into an absolute,
// existing directory. ~ and environment variables are expanded; a relative
// path resolves against the active session's working directory rather than
// the process CWD.
func (m *appModel) resolveNewSessionDir(requested string) (string, error) {
	dir := path.ExpandPath(requested)
	if dir == "" {
		return "", fmt.Errorf("%q expands to an empty path", requested)
	}
	if !filepath.IsAbs(dir) {
		var base string
		if runner := m.supervisor.GetRunner(m.supervisor.ActiveID()); runner != nil {
			base = runner.WorkingDir
		}
		dir = filepath.Join(base, dir)
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(abs)
	switch {
	case os.IsNotExist(err):
		return "", fmt.Errorf("%s does not exist", abs)
	case err != nil:
		return "", err
	case !info.IsDir():
		return "", fmt.Errorf("%s is not a directory", abs)
	}
	return abs, nil
}

// handleSpawnSession spawns a new session.
func (m *appModel) handleSpawnSession(workingDir string) (tea.Model, tea.Cmd) {
	// A generic request (no directory) inherits the explicit --working-dir
	// default when one is configured; otherwise ask via the picker.
	if workingDir == "" {
		workingDir = m.defaultNewSessionDir
	}
	if workingDir == "" {
		return m.openWorkingDirPicker()
	}

	// Spawn the new session
	ctx := m.ctx()
	sessionID, err := m.supervisor.SpawnSession(ctx, workingDir)
	if err != nil {
		return m, notification.ErrorCmd("Failed to spawn session: " + err.Error())
	}

	// Persist the new tab (for new tabs, persisted ID == runtime tab ID).
	if m.persistTabsEnabled() {
		if err := m.tuiStore.AddTab(ctx, sessionID, workingDir); err != nil {
			slog.WarnContext(ctx, "Failed to persist new tab", "error", err)
		}
	}

	// Switch to the new session
	return m.handleSwitchTab(sessionID)
}

// openWorkingDirPicker opens the working directory picker dialog.
func (m *appModel) openWorkingDirPicker() (tea.Model, tea.Cmd) {
	var recentDirs, favoriteDirs []string
	if m.tuiStore != nil {
		recentDirs, _ = m.tuiStore.GetRecentDirs(m.ctx(), 10)
		favoriteDirs, _ = m.tuiStore.GetFavoriteDirs(m.ctx())
	}

	// Use the active session's working directory so the picker reflects it
	// instead of the process CWD.
	var sessionWorkingDir string
	if runner := m.supervisor.GetRunner(m.supervisor.ActiveID()); runner != nil {
		sessionWorkingDir = runner.WorkingDir
	}

	return m, core.CmdHandler(dialog.OpenDialogMsg{
		Model: dialog.NewWorkingDirPickerDialog(m.ctx(), recentDirs, favoriteDirs, m.tuiStore, sessionWorkingDir),
	})
}

// handleSwitchTab switches to a different session.
// Existing chat pages and editors are preserved (not recreated) so that in-flight streaming
// content and draft text are retained when switching back to a tab.
func (m *appModel) handleSwitchTab(sessionID string) (tea.Model, tea.Cmd) {
	outgoing := m.activeTab
	outgoingID := m.supervisor.ActiveID()
	runner := m.supervisor.SwitchTo(sessionID)
	if runner == nil {
		return m, notification.ErrorCmd("Session not found")
	}
	m.syncTabs()
	m.cancelSidebarPlanEdit()
	if outgoing != m.tabs[sessionID] {
		m.resetResizeGrips()
		m.resetComposerHeight()
		chat.CancelStartupBanner(outgoing.chatPage)
		m.parkAttention(outgoing)
	}

	// Blur current editor and clear attachment banner focus before switching
	if bar := m.attachmentBar(); bar != nil {
		bar.SetFocused(false)
	}
	if m.focusedPanel == PanelAttachments {
		m.focusedPanel = PanelEditor
		m.statusBar.InvalidateCache()
	}
	m.activeTab.editor.Blur()

	// If this tab has a pending session restore, load it through
	// replaceActiveSession — the same code path as the /sessions command.
	tab := m.ensureTab(sessionID)
	if tab.pendingRestore != nil {
		oldSessionID := *tab.pendingRestore
		tab.pendingRestore = nil
		m.application = runner.App
		if store := runner.App.SessionStore(); store != nil {
			if sess, err := store.GetSession(m.ctx(), oldSessionID); err == nil {
				model, cmd := m.replaceActiveSession(m.ctx(), sess)
				if m.application.Session() != sess {
					m.clearFailedRestoreTab(sessionID, oldSessionID, runner.App.Session().ID)
					if previous := m.supervisor.SwitchTo(outgoingID); previous != nil {
						m.application = previous.App
					}
					m.syncTabs()
					return m, tea.Batch(cmd, outgoing.editor.Focus(), m.replayPendingEvent(outgoingID))
				}
				m.persistActiveTab(sess.ID)

				if m.persistTabsEnabled() && sess.WorkingDir != "" {
					if err := m.tuiStore.UpdateTabWorkingDir(m.ctx(), oldSessionID, sess.WorkingDir); err != nil {
						slog.Warn("Failed to update persisted working dir", "error", err)
					}
				}

				cmd = tea.Batch(cmd, m.applySidebarCollapsed(sessionID))
				return model, cmd
			}
		}
		// Fall through to normal tab switch if session couldn't be loaded.
	}

	// Get or create per-session components.
	pageExists := tab.chatPage != nil
	editorExists := tab.editor != nil

	if !pageExists || !editorExists {
		// Create all missing components at once.
		m.initSessionComponents(sessionID, runner.App, runner.App.Session())
		if !m.ready {
			m.startupContextPage = m.activeTab.chatPage
		}
		m.applySidebarCollapsed(sessionID)
	} else {
		if m.activeTab != tab {
			m.dismissCompletions()
		}
		m.application = runner.App
		m.activeTab = tab
		if !m.ready {
			m.startupContextPage = m.activeTab.chatPage
		}
	}

	m.reapplyKeyboardEnhancements()
	m.persistActiveTab(m.persistedSessionID(sessionID))

	// Sync editor working state and reset working spinner.
	m.activeTab.editor.SetWorking(m.activeTab.chatPage.IsWorking())
	m.workingSpinner.Stop()
	m.workingSpinner = newWorkingSpinner(m.ar)

	var cmds []tea.Cmd

	if !pageExists || !editorExists {
		if !pageExists {
			cmds = append(cmds, m.activeTab.chatPage.Init(), chat.WatchGitBranch(m.activeTab.chatPage))
			if tab.pendingUsage != nil {
				cmds = append(cmds, m.updateChatCmd(tab.pendingUsage))
				tab.pendingUsage = nil
			}
		}
		if !editorExists {
			cmds = append(cmds, m.activeTab.editor.Init())
		}
		cmds = append(cmds, m.activeTab.editor.Focus(), m.resizeAll())
	} else {
		if tab.needsInit {
			tab.needsInit = false
			cmds = append(cmds, m.activeTab.chatPage.Init(), chat.WatchGitBranch(m.activeTab.chatPage), m.activeTab.editor.Init())
		}
		cmds = append(cmds, m.resizeAll(), m.activeTab.chatPage.ScrollToBottom(), m.activeTab.editor.Focus())
	}

	if m.leanMode && m.activeTab.chatPage.IsWorking() {
		cmds = append(cmds, m.workingSpinner.Init())
	}
	if pendingCmd := m.replayPendingEvent(sessionID); pendingCmd != nil {
		cmds = append(cmds, pendingCmd)
	}
	if tab.pendingStartup != nil {
		cmds = append(cmds, core.CmdHandler(tab.pendingStartup))
		tab.pendingStartup = nil
	}
	cmds = append(cmds, m.refreshPlanSidebarCmd())

	return m, tea.Batch(cmds...)
}

// applySidebarCollapsed applies and consumes the persisted sidebar collapsed state
// for the given tab ID. Returns a resize command if the state was applied, nil otherwise.
func (m *appModel) applySidebarCollapsed(sessionID string) tea.Cmd {
	tab := m.tabs[sessionID]
	if tab == nil || tab.pendingSidebarCollapsed == nil {
		return nil
	}
	m.activeTab.chatPage.SetSidebarSettings(chat.SidebarSettings{Collapsed: *tab.pendingSidebarCollapsed})
	tab.pendingSidebarCollapsed = nil
	return m.resizeAll()
}

// handleReorderTab moves a tab from one position to another.
func (m *appModel) handleReorderTab(msg messages.ReorderTabMsg) {
	m.supervisor.ReorderTab(msg.FromIdx, msg.ToIdx)

	if m.persistTabsEnabled() {
		tabs, _ := m.supervisor.GetTabs()
		ids := make([]string, len(tabs))
		for i, tab := range tabs {
			ids[i] = m.persistedSessionID(tab.SessionID)
		}
		if err := m.tuiStore.ReorderTab(m.ctx(), ids); err != nil {
			slog.Warn("Failed to persist tab reorder", "error", err)
		}
	}
}

// handleCloseTab closes a session tab.
func (m *appModel) handleCloseTab(sessionID string) (tea.Model, tea.Cmd) {
	// Closing the last remaining tab requires spawning a replacement first so
	// a missing spawner or spawn error never leaves the TUI with zero tabs.
	var replacementID string
	if m.supervisor.Count() <= 1 {
		if m.supervisor.Spawner() == nil {
			return m, nil
		}
		var closedWorkingDir string
		if runner := m.supervisor.GetRunner(sessionID); runner != nil {
			closedWorkingDir = runner.WorkingDir
		}
		workingDir := closedWorkingDir
		if workingDir == "" {
			workingDir, _ = os.Getwd()
		}
		if workingDir == "" {
			workingDir = "."
		}
		ctx := m.ctx()
		newID, err := m.supervisor.SpawnSession(ctx, workingDir)
		if err != nil {
			return m, notification.ErrorCmd("Failed to spawn session: " + err.Error())
		}
		if m.persistTabsEnabled() {
			if err := m.tuiStore.AddTab(ctx, newID, workingDir); err != nil {
				slog.WarnContext(ctx, "Failed to persist new tab", "error", err)
			}
		}
		replacementID = newID
	}

	wasActive := sessionID == m.supervisor.ActiveID()
	if wasActive {
		m.cancelSidebarPlanEdit()
	}

	// Compute persisted session-store ID *before* closing (runner goes away).
	persistedID := m.persistedSessionID(sessionID)

	if wasActive {
		m.retireAttention(m.activeTab)
	}
	nextActiveID := m.supervisor.CloseSession(sessionID)
	if replacementID != "" {
		nextActiveID = replacementID
	}

	// Clean up per-session state
	if tab := m.tabs[sessionID]; tab != nil {
		if tab.chatPage != nil {
			chat.Cleanup(tab.chatPage)
		}
		if tab.editor != nil {
			tab.editor.Cleanup()
		}
	}
	delete(m.tabs, sessionID)

	var cmds []tea.Cmd
	// Remove from persistent store using the persisted session-store ID.
	if m.persistTabsEnabled() {
		ctx, cancel := context.WithTimeout(m.ctx(), 1*time.Second)
		defer cancel()
		if err := m.tuiStore.RemoveTab(ctx, persistedID); err != nil {
			slog.ErrorContext(ctx, "Failed to remove tab from store", "error", err)
			cmds = append(cmds, notification.ErrorCmd(fmt.Sprintf("Failed to remove tab from tui state db: %v", err)))
		}
	}

	// If the closed tab was active (or replaced), switch to the next one
	if (wasActive || replacementID != "") && nextActiveID != "" {
		model, switchCmd := m.handleSwitchTab(nextActiveID)
		if len(cmds) > 0 {
			return model, tea.Batch(append(cmds, switchCmd)...)
		}
		return model, switchCmd
	}

	return m, tea.Batch(append(cmds, m.refreshTabs())...)
}

func (m *appModel) topMargin() int { return min(1, len(m.topRow)) }

func (m *appModel) topMarginForHeight(height int) int {
	if m.showTopMargin && height > 24 {
		return 1
	}
	return 0
}

// handleWindowResize lays out the UI from the full terminal dimensions.
func (m *appModel) handleWindowResize(width, height int) tea.Cmd {
	margin := m.topMarginForHeight(height)
	m.topRow = ""
	if margin != 0 {
		m.topRow = strings.Repeat(" ", max(0, width)) + "\n"
	}
	height -= margin
	if m.imageWriter != nil {
		m.imageWriter.SetRowOffset(margin)
	}
	// Old geometry can push stale lean-mode lines into scrollback.
	m.viewCacheInitialized = false
	m.viewCacheSensitive = false
	m.viewCacheValid = false
	if !m.isDragging && (width != m.width || height != m.height) {
		m.composerGrip.Reset()
	}

	m.statusBar.SetWidth(width)

	m.width = width
	m.height = height

	firstSize := !m.ready
	m.ready = true
	resize := m.resizeAll()
	if firstSize && m.startupBannerAnimation && !m.paneHidden && !m.leanMode {
		return tea.Batch(resize, chat.StartStartupBanner(m.activeTab.chatPage))
	}
	return resize
}

// resizeAll recalculates all component sizes based on current window dimensions.
func (m *appModel) resizeAll() tea.Cmd {
	var cmds []tea.Cmd

	width, height := m.width, m.height
	chrome, extra := m.composerChromeRows(), m.composerExtraRows()
	m.prepareComposerBanner(chrome)
	floor, ceiling := m.composerRowLimits(chrome, extra)
	target := m.composerTextTarget(m.composerEditorWidth(), floor, ceiling)
	// Overlay coordinates share the viewport in full and lean modes.
	cmds = append(cmds, m.resizeComposer(chrome, extra, target, ceiling, false), m.updateDialogCmd(tea.WindowSizeMsg{Width: width, Height: height}))

	m.completions.Update(tea.WindowSizeMsg{Width: width, Height: height})

	m.notification.SetSize(width, height)

	return tea.Batch(cmds...)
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

var sidebarPlanCancelKey = key.NewBinding(key.WithKeys("esc"))

// handleKeyPress handles all keyboard input with proper priority routing.
func (m *appModel) handleKeyPress(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	if msg.Key().Code == tea.KeyEscape && (m.isDragging || chat.IsResizingSidebar(m.activeTab.chatPage)) {
		m.isDragging = false
		m.composerGrip.Reset()
		return m, chat.CancelSidebarDrag(m.activeTab.chatPage)
	}
	if key.Matches(msg, sidebarPlanCancelKey) && m.sidebarPlanEditInFlight {
		m.cancelSidebarPlanEdit()
		return m, nil
	}

	keys := core.GetKeys()

	// The quit key is intercepted before any dialog handling so that every
	// dialog reacts to it consistently:
	//   - With no dialog open: open the exit confirmation dialog.
	//   - With any other dialog open: stack the exit confirmation on top so
	//     that the user can confirm exit (a second quit key or Y exits) or
	//     cancel it (N/Esc) and return to the original dialog.
	//   - With the exit confirmation already on top: forward the key so it
	//     can exit the program via its own Yes binding.
	if key.Matches(msg, keys.Quit) {
		if m.dialogMgr.TopIsExitConfirmation() {
			return m.forwardDialog(msg)
		}
		return m, core.CmdHandler(dialog.OpenDialogMsg{
			Model: dialog.NewExitConfirmationDialog(),
		})
	}

	// Dialog gets priority when open, EXCEPT for background dialogs (e.g.
	// pending elicitations) which let tab-navigation keys keep working so
	// the user can switch to another conversation while the prompt waits.
	if m.dialogMgr.Open() {
		// Only F1 is intercepted in modals: Ctrl+H is also a text-editing key.
		if !m.leanMode && msg.String() == "f1" {
			return m.openHelp()
		}
		if m.dialogMgr.TopIsBackground() && !m.leanMode && !m.activeTab.editor.IsHistorySearchActive() {
			if cmd := m.tabBar.Update(msg); cmd != nil {
				return m, cmd
			}
		}
		return m.forwardDialog(msg)
	}

	// Tab bar keys (Ctrl+t, Ctrl+p, Ctrl+n, Ctrl+w) are suppressed during
	// history search so that ctrl+n/ctrl+p cycle through matches instead.
	if !m.leanMode && !m.activeTab.editor.IsHistorySearchActive() &&
		(m.focusedPanel != PanelEditor || !key.Matches(msg, keys.CloseTab)) {
		if cmd := m.tabBar.Update(msg); cmd != nil {
			return m, cmd
		}
	}

	// Help is also available without dismissing the completion popup.
	if m.completions.Open() {
		if !m.leanMode && key.Matches(msg, keys.Help) {
			return m.openHelp()
		}
		if core.IsNavigationKey(msg) {
			return m.forwardCompletions(msg)
		}
		// For all other keys (typing), send to both completion (for filtering) and editor
		return m, tea.Batch(m.updateCompletionsCmd(msg), m.updateEditorCmd(msg))
	}

	// Global keyboard shortcuts (active even during history search)
	switch {
	case key.Matches(msg, keys.Suspend):
		return m, tea.Suspend

	case key.Matches(msg, keys.Commands):
		return m, core.CmdHandler(dialog.OpenDialogMsg{
			Model: dialog.NewCommandPaletteDialog(m.commandCategories()),
		})

	case key.Matches(msg, keys.ToggleYolo):
		return m, core.CmdHandler(messages.ToggleYoloMsg{})

	case key.Matches(msg, keys.ToggleHideToolResults):
		return m, core.CmdHandler(messages.ToggleHideToolResultsMsg{})

	case key.Matches(msg, keys.CycleAgent):
		return m.handleCycleAgent()

	case key.Matches(msg, keys.ModelPicker):
		return m.handleOpenModelPicker()

	case key.Matches(msg, keys.ClearQueue):
		return m.forwardChat(messages.ClearQueueMsg{})

	case key.Matches(msg, keys.Help):
		return m.openHelp()
	}

	// History search is a modal state — capture all remaining keys before normal routing
	if m.focusedPanel == PanelEditor && m.activeTab.editor.IsHistorySearchActive() {
		return m.forwardEditor(msg)
	}

	// Getting-started tour controls (Esc to quit, Enter on an empty editor
	// to advance) sit below dialogs and completions but above normal routing.
	if cmd, handled := m.handleTourKey(msg); handled {
		return m, cmd
	}

	switch {
	case key.Matches(msg, keys.EditExternal):
		return m.openExternalEditor()

	case key.Matches(msg, keys.HistorySearch):
		if m.focusedPanel == PanelEditor {
			model, cmd := m.activeTab.editor.EnterHistorySearch()
			m.activeTab.editor = model.(editor.Editor)
			return m, tea.Batch(cmd, m.syncComposerHeight())
		}

	// Toggle sidebar (propagates to content view regardless of focus)
	case key.Matches(msg, keys.ToggleSidebar):
		if m.leanMode || m.hideSidebar {
			return m, nil
		}
		model, cmd := m.forwardChat(msg)
		return model, tea.Batch(cmd, m.syncComposerHeight())

	// Shift+Tab cycles the current model's thinking-effort level
	case key.Matches(msg, key.NewBinding(key.WithKeys("shift+tab"))):
		return m.handleCycleThinkingLevel()

	// Focus switching: Tab key toggles between content and editor
	case key.Matches(msg, keys.SwitchFocus):
		return m.switchFocus()

	// Esc: exit attachment focus or cancel stream
	case key.Matches(msg, key.NewBinding(key.WithKeys("esc"))):
		if m.focusedPanel == PanelAttachments {
			cmd := m.setPanelFocus(PanelEditor)
			return m, cmd
		}
		// Forward to content view for stream cancellation
		return m.forwardChat(msg)

	default:
		// Handle ctrl+1 through ctrl+9 for quick agent switching
		if index := parseCtrlNumberKey(msg); index >= 0 {
			return m.handleSwitchToAgentByIndex(index)
		}
	}

	// Focus-based routing
	switch m.focusedPanel {
	case PanelEditor:
		return m.forwardEditor(msg)
	case PanelContent:
		return m.forwardChat(msg)
	case PanelAttachments:
		if bar := m.attachmentBar(); bar != nil && key.Matches(msg, core.GetKeys().EditorSend) {
			bar.Toggle()
			cmd := m.syncComposerHeight()
			return m, cmd
		}
	}

	return m, nil
}

// lockModifiers are the keyboard lock states (Caps/Num/Scroll Lock). They ride
// along in a key event's modifier set under the Kitty protocol but must be
// ignored when matching shortcuts, since whether Caps Lock is on has no bearing
// on whether the user pressed ctrl+1.
const lockModifiers = tea.ModCapsLock | tea.ModNumLock | tea.ModScrollLock

// parseCtrlNumberKey checks if msg is ctrl+1 through ctrl+9 and returns the index (0-8), or -1 if not matched.
//
// It inspects the key's modifiers and code directly rather than msg.String():
// terminals with keyboard enhancements (e.g. the Kitty protocol) populate the
// key's Text field, which makes String() return the bare digit ("1") instead of
// "ctrl+1", silently breaking string-based matching.
func parseCtrlNumberKey(msg tea.KeyPressMsg) int {
	// Require Ctrl and no other active modifier. Lock states (Caps/Num/Scroll)
	// are masked out first so the shortcut still fires when, e.g., Caps Lock is on.
	if msg.Mod&^lockModifiers != tea.ModCtrl {
		return -1
	}
	// Prefer BaseCode (the PC-101 layout key) when present so the shortcut
	// works on international keyboards; fall back to Code otherwise.
	code := msg.Code
	if msg.BaseCode != 0 {
		code = msg.BaseCode
	}
	if code >= '1' && code <= '9' {
		return int(code - '1')
	}
	return -1
}

// switchFocus toggles between content and editor panels.
func (m *appModel) switchFocus() (tea.Model, tea.Cmd) {
	switch m.focusedPanel {
	case PanelEditor:
		// Tab-triggered argument completion (e.g. "/toolset-restart ") takes
		// priority over both suggestion-acceptance and switching focus; it's a
		// no-op when not applicable. Checked first so a stale ghost suggestion
		// left over from history (e.g. a previous "/toolset-restart <toolset>")
		// never gets silently accepted in place of opening a fresh, current
		// candidate popup - see regression test for the bug this guards against.
		if cmd := m.activeTab.editor.TryStartArgumentCompletion(); cmd != nil {
			return m, cmd
		}
		// Otherwise, accept a pending suggestion if there is one.
		if suggestionCmd := m.activeTab.editor.AcceptSuggestion(); suggestionCmd != nil {
			return m, tea.Batch(suggestionCmd, m.syncComposerHeight())
		}
		if bar := m.attachmentBar(); bar != nil && bar.CanExpand() {
			cmd := m.setPanelFocus(PanelAttachments)
			return m, cmd
		}
		cmd := m.setPanelFocus(PanelContent)
		return m, cmd
	case PanelAttachments:
		cmd := m.setPanelFocus(PanelContent)
		return m, cmd
	case PanelContent:
		cmd := m.setPanelFocus(PanelEditor)
		return m, cmd
	}
	return m, nil
}

func (m *appModel) canReuseUsageView(msg tea.Msg) bool {
	// Usage only changes accounting and sidebar state; dialogs may show live costs.
	if (!m.leanMode && !m.hideSidebar) || m.dialogMgr.Open() {
		return false
	}
	if routed, ok := msg.(messages.RoutedMsg); ok {
		msg = routed.Inner
	}
	usage, ok := msg.(*runtime.TokenUsageEvent)
	return ok && (m.leanMode || usage.Usage == nil || usage.Usage.ContextLimit == 0)
}

func sidebarVisualGeneration(page chat.Page) uint64 {
	if page, ok := page.(interface{ SidebarVisualGeneration() uint64 }); ok {
		return page.SidebarVisualGeneration()
	}
	return 0
}

func (m *appModel) canRestorePointerCache(msg tea.Msg) bool {
	if !m.viewCacheValid || m.activeTab.chatPage == nil {
		return false
	}
	// A changed composer divider invalidates via contentHeight.
	if motion, ok := msg.(tea.MouseMotionMsg); ok && motion.Button == tea.MouseLeft &&
		m.isDragging {
		return true
	}
	if m.tabBar == nil || m.dialogMgr == nil || m.dialogMgr.Open() || m.activeTab.chatPage.IsSelecting() || m.notification.Open() {
		return false
	}
	var x, y int
	switch msg := msg.(type) {
	case tea.MouseMotionMsg:
		if chat.IsResizingSidebar(m.activeTab.chatPage) || (msg.Button == tea.MouseLeft && !m.tabBar.IsDragging()) {
			return false
		}
		x, y = msg.X, msg.Y
	case messages.WheelCoalescedMsg:
		x, y = msg.X, msg.Y
	case *runtime.AgentChoiceEvent:
		return true
	case messages.RoutedMsg:
		_, ok := msg.Inner.(*runtime.AgentChoiceEvent)
		return ok
	default:
		return false
	}
	if m.hitTestRegion(y) != regionContent {
		switch msg.(type) {
		case tea.MouseMotionMsg:
			return true
		case messages.WheelCoalescedMsg:
			return true
		}
		return false
	}
	_, motion := msg.(tea.MouseMotionMsg)
	if motion {
		return true
	}
	if _, wheel := msg.(messages.WheelCoalescedMsg); wheel {
		return true
	}
	page, ok := m.activeTab.chatPage.(interface{ PointerTargetsMessages(x, y int) bool })
	return ok && page.PointerTargetsMessages(x, y)
}

// helpCovers uses the painted bounds, including any dialog drag offset.
func (m *appModel) helpCovers(x, y int) bool {
	return !m.leanMode && m.ready && m.err == nil &&
		dialog.IsHelpDialog(m.dialogMgr.TopDialog()) && image.Pt(x, y).In(m.foreground.helpBounds)
}

// handleMouseClick routes mouse clicks to the appropriate component based on Y coordinate.
func (m *appModel) handleMouseClick(msg tea.MouseClickMsg) (model tea.Model, cmd tea.Cmd) {
	var bannerCmd tea.Cmd
	if msg.Button == tea.MouseLeft && msg.Mod == 0 {
		bannerCmd = m.pointBanner(msg.X, msg.Y, true)
	}
	defer func() { cmd = tea.Batch(bannerCmd, cmd) }()
	if m.helpCovers(msg.X, msg.Y) {
		return m.forwardDialog(msg)
	}
	if !m.leanMode && m.ready && m.err == nil {
		if cmd := m.notification.HandleClick(msg.X, msg.Y); cmd != nil {
			return m, cmd
		}
		if id, text, ok := m.notification.CopyHit(msg.X, msg.Y); ok {
			return m, copyNotificationToClipboard(id, text)
		}
		// An unhovered body does not copy, but still covers controls behind it.
		if _, _, hit := m.notification.BodyHit(msg.X, msg.Y); hit && msg.Button == tea.MouseLeft {
			return m, nil
		}
	}

	d := m.composerDock()
	// Dialogs use full-window coordinates (they're positioned over the entire screen)
	if m.dialogMgr.Open() {
		// Background dialogs (e.g. pending elicitations) let tab-bar clicks
		// pass through so the user can keep navigating between tabs.
		if m.dialogMgr.TopIsBackground() && m.hitTestRegion(msg.Y) == regionTabBar && d.containsTabX(msg.X) && !m.dialogMgr.ContainsTop(msg.X, msg.Y) {
			adjustedMsg := msg
			adjustedMsg.X -= d.tabOrigin()
			adjustedMsg.Y -= d.tabsTop
			if cmd := m.tabBar.Update(adjustedMsg); cmd != nil {
				return m, cmd
			}
			return m, nil
		}
		return m.forwardDialog(msg)
	}

	switch m.hitTestRegion(msg.Y) {
	case regionContent:
		return m.forwardChat(msg)
	case regionAttachments:
		if bar := m.attachmentBar(); bar != nil && d.containsX(msg.X) && msg.Button == tea.MouseLeft {
			x, y := msg.X, msg.Y-d.bannerTop
			if preview, ok := bar.AttachmentAtPosition(x, y); ok && !m.leanMode {
				return m.forwardDialog(dialog.OpenDialogMsg{Model: dialog.NewAttachmentPreviewDialog(preview, m.imageWriter != nil && m.imageWriter.RenderingEnabled())})
			}
			if bar.ToggleAt(x, y) {
				wasContent := m.focusedPanel == PanelContent
				cmd := m.setPanelFocus(PanelAttachments)
				bar.Toggle()
				return m, tea.Batch(cmd, m.syncComposerHeightForFocus(wasContent))
			}
		}
	case regionResizeHandle:
		if msg.Button == tea.MouseLeft && m.composerResizeHit(msg.X, msg.Y) && !m.activeTab.chatPage.IsSelecting() &&
			!m.tabBar.IsDragging() && !chat.IsResizingSidebar(m.activeTab.chatPage) {
			m.isDragging = true
			cmd := m.updateComposerGrip(msg.X, msg.Y)
			return m, cmd
		}
	case regionTabBar:
		if d.containsTabX(msg.X) {
			adjustedMsg := msg
			adjustedMsg.X -= d.tabOrigin()
			adjustedMsg.Y -= d.tabsTop
			return m, m.tabBar.Update(adjustedMsg)
		}
	case regionEditor:
		if d.containsX(msg.X) {
			cmd := m.setPanelFocus(PanelEditor)
			adjustedMsg := msg
			adjustedMsg.X, adjustedMsg.Y = m.editorMouse(msg.X, msg.Y)
			return m, tea.Batch(cmd, m.updateEditorCmd(adjustedMsg))
		}
	case regionComposerStrip:
		if !m.leanMode && d.containsX(msg.X) {
			_, limit, _ := m.activeTab.chatPage.ActiveContextUsage()
			if msg.Button == tea.MouseLeft && limit > 0 {
				return m.handleShowContextDialog()
			}
		}
	case regionStatusBar:
		if m.ready && m.err == nil && m.composer.footerRows > 0 && msg.Y == d.footerTop &&
			msg.Button == tea.MouseLeft && m.statusBar.ClickedNewTab(msg.X) {
			return m.handleSpawnSession("")
		}
	}
	return m, nil
}

func (m *appModel) updateTabHover(d composerDock, region layoutRegion, x int) tea.Cmd {
	if region == regionTabBar && d.containsTabX(x) && !m.isDragging && !m.activeTab.chatPage.IsSelecting() &&
		(!m.dialogMgr.Open() || (m.dialogMgr.TopIsBackground() && !m.dialogMgr.ContainsTop(x, d.tabsTop))) {
		return m.tabBar.UpdateHover(x - d.tabOrigin())
	}
	return m.tabBar.UpdateHover(-1)
}

// handleMouseMotion routes mouse motion events with adjusted coordinates.
func (m *appModel) handleMouseMotion(msg tea.MouseMotionMsg) (model tea.Model, cmd tea.Cmd) {
	var bannerCmd tea.Cmd
	if msg.Button == tea.MouseNone {
		bannerCmd = m.pointBanner(msg.X, msg.Y, false)
	} else {
		bannerCmd = chat.LeaveBanner(m.activeTab.chatPage)
	}
	defer func() { cmd = tea.Batch(bannerCmd, cmd) }()
	if m.isDragging {
		switch msg.Button {
		case tea.MouseLeft:
			cmd := m.handleEditorResize(msg.Y)
			return m, cmd
		case tea.MouseNone:
			m.resetResizeGrips()
		default:
			return m, nil
		}
	}
	if chat.IsResizingSidebar(m.activeTab.chatPage) {
		return m.forwardChat(msg)
	}

	var cmds []tea.Cmd
	batchWith := func(cmd tea.Cmd) tea.Cmd {
		if cmd != nil {
			cmds = append(cmds, cmd)
		}
		return tea.Batch(cmds...)
	}

	if !m.leanMode {
		x, y := msg.X, msg.Y
		covered := m.helpCovers(x, y)
		if covered {
			// Moving from a visible toast into Help is a hover leave.
			x, y = -1, -1
		}
		updated, cmd := m.notification.HandleMouseMotion(x, y)
		m.notification = updated
		if cmd != nil {
			cmds = append(cmds, cmd)
		}
		if covered {
			model, cmd := m.forwardDialog(msg)
			return model, batchWith(cmd)
		}
	}

	d := m.composerDock()
	region := m.hitTestRegion(msg.Y)
	cmds = append(cmds, m.updateTabHover(d, region, msg.X))
	if bar := m.attachmentBar(); bar != nil {
		x, y := -1, -1
		if !m.dialogMgr.Open() {
			x, y = msg.X, msg.Y-d.bannerTop
		}
		cmds = append(cmds, bar.Hover(x, y))
	}

	// Forward drag motion to tab bar when a tab drag is active.
	if m.tabBar.IsDragging() {
		cmds = append(cmds, m.composerGrip.Set(false, false, false), chat.ClearSidebarGripHover(m.activeTab.chatPage))
		adjustedMsg := msg
		adjustedMsg.X -= d.tabOrigin()
		if cmd := m.tabBar.Update(adjustedMsg); cmd != nil {
			return m, batchWith(cmd)
		}
		return m, tea.Batch(cmds...)
	}

	if m.dialogMgr.Open() {
		model, cmd := m.forwardDialog(msg)
		return model, batchWith(cmd)
	}

	// A captured thumb and a text selection both keep receiving motion
	// outside the chat region.
	if chatScrollbarDragging(m.activeTab.chatPage) {
		cmds = append(cmds, m.composerGrip.Set(false, false, false))
		model, cmd := m.forwardChat(msg)
		return model, batchWith(cmd)
	}

	// A text-selection drag must keep receiving motion wherever the cursor
	// goes (editor, tab bar, status bar), otherwise the selection freezes
	// and the release-copy pair is lost.
	if m.activeTab.chatPage.IsSelecting() {
		cmds = append(cmds, m.composerGrip.Set(false, false, false))
		model, cmd := m.forwardChat(msg)
		return model, batchWith(cmd)
	}

	// The sidebar does not receive pointer motion routed to the bottom panel.
	cmds = append(cmds, m.updateComposerGrip(msg.X, msg.Y))
	if region != regionContent || msg.Y < 0 {
		cmds = append(cmds, chat.ClearSidebarGripHover(m.activeTab.chatPage))
	}
	switch region {
	case regionContent:
		model, cmd := m.forwardChat(msg)
		return model, batchWith(cmd)
	case regionEditor:
		// bubbles/textarea has no motion behavior; clicks, releases, wheel and
		// keyboard input still take their normal routed paths.
		return m, tea.Batch(cmds...)
	}

	return m, tea.Batch(cmds...)
}

// handleMouseRelease routes mouse release events with adjusted coordinates.
func (m *appModel) handleMouseRelease(msg tea.MouseReleaseMsg) (tea.Model, tea.Cmd) {
	if m.isDragging {
		if msg.Button != tea.MouseLeft && msg.Button != tea.MouseNone {
			return m, nil
		}
		m.isDragging = false
		cmd := m.updateComposerGrip(msg.X, msg.Y)
		return m, cmd
	}
	if chat.IsResizingSidebar(m.activeTab.chatPage) {
		return m.forwardChat(msg)
	}

	// Forward release to tab bar when a tab drag is active.
	if m.tabBar.IsDragging() {
		adjustedMsg := msg
		adjustedMsg.X = msg.X - m.composerDock().tabOrigin()
		if cmd := m.tabBar.Update(adjustedMsg); cmd != nil {
			return m, cmd
		}
		return m, nil
	}

	d := m.composerDock()
	region := m.hitTestRegion(msg.Y)
	hoverCmd := m.updateTabHover(d, region, msg.X)
	if m.dialogMgr.Open() {
		model, cmd := m.forwardDialog(msg)
		return model, tea.Batch(hoverCmd, cmd)
	}

	// Finish text selection or scrollbar capture even outside chat.
	if m.activeTab.chatPage.IsSelecting() || chatScrollbarDragging(m.activeTab.chatPage) {
		return m, tea.Batch(hoverCmd, m.updateChatCmd(msg))
	}

	switch region {
	case regionContent:
		return m, tea.Batch(hoverCmd, m.updateChatCmd(msg))
	case regionEditor:
		adjustedMsg := msg
		adjustedMsg.X, adjustedMsg.Y = m.editorMouse(msg.X, msg.Y)
		return m, tea.Batch(hoverCmd, m.updateEditorCmd(adjustedMsg))
	}

	return m, hoverCmd
}

// handleWheelCoalesced routes coalesced wheel events with adjusted coordinates.
func (m *appModel) handleWheelCoalesced(msg messages.WheelCoalescedMsg) (tea.Model, tea.Cmd) {
	if msg.Delta == 0 {
		return m, nil
	}

	if m.dialogMgr.Open() {
		return m.forwardDialog(msg)
	}

	region := m.hitTestRegion(msg.Y)
	switch region {
	case regionContent:
		return m.forwardChat(msg)
	case regionEditor:
		if m.composerDock().containsX(msg.X) {
			m.activeTab.editor.ScrollByWheel(msg.Delta)
		}
		return m, nil
	}

	return m, nil
}

// layoutRegion represents a vertical region in the TUI layout.
type layoutRegion int

const (
	regionContent layoutRegion = iota
	regionAttachments
	regionResizeHandle
	regionTabBar
	regionEditor
	regionStatusBar
	regionOutside
	regionComposerStrip
)

// hitTestRegion determines which layout region a Y coordinate falls in.
func (m *appModel) hitTestRegion(y int) layoutRegion {
	if y < 0 {
		return regionOutside
	}
	d := m.composerDock()
	switch {
	case y < d.bannerTop:
		return regionContent
	case y < d.separatorTop:
		return regionAttachments
	case y < d.tabsTop:
		return regionResizeHandle
	case y < d.editorTop:
		if m.composer.indicatorRows > 0 {
			return regionComposerStrip
		}
		return regionTabBar
	case y < d.stripTop:
		return regionEditor
	case y < d.footerTop:
		return regionComposerStrip
	default:
		return regionStatusBar
	}
}

// handleEditorResize adjusts editor height based on drag position.
func (m *appModel) handleEditorResize(y int) tea.Cmd {
	chrome, extra := m.composerChromeRows(), m.composerExtraRows()
	floor, ceiling := m.composerRowLimits(chrome, extra)
	// Move by the delta from the painted separator, which can sit below
	// the attachment banner rather than directly below the transcript.
	rows := m.composer.rows + (m.composerDock().separatorTop - y)
	rows = min(max(floor, rows), ceiling)
	if m.composer.rows == rows {
		return nil
	}
	var focusCmd tea.Cmd
	if m.focusedPanel == PanelContent {
		focusCmd = m.setPanelFocus(PanelEditor)
	}
	m.composer.motion.Cancel()
	m.composer.manualRows = rows
	return tea.Batch(focusCmd, m.resizeComposer(chrome, extra, m.composerTextTarget(m.composerEditorWidth(), floor, ceiling), ceiling, false))
}

func newWorkingSpinner(ar *animation.Runtime) spinner.Spinner {
	return spinner.NewThemed(ar, spinner.ModeSpinnerOnly, func() lipgloss.Style { return styles.SpinnerDotsHighlightStyle })
}

// renderLeanWorkingIndicator renders a single-line working/pause indicator for
// lean mode.
func (m *appModel) renderLeanWorkingIndicator() string {
	innerWidth := m.width - appPaddingHorizontal
	var line string
	switch m.activeTab.sessionState.PauseState() {
	case service.PausePaused:
		line = styles.WarningStyle.Render("⏸ Paused") + " " + styles.MutedStyle.Render("(/pause to resume)")
	case service.PausePausing:
		line = m.workingSpinner.View() + " " + styles.WarningStyle.Render("Pausing… (finishing current request)")
	default:
		workingText := "Working\u2026"
		if queueLen := m.activeTab.chatPage.QueueLength(); queueLen > 0 {
			workingText = fmt.Sprintf("Working\u2026 (%d queued)", queueLen)
		}
		line = m.workingSpinner.View() + " " + styles.SpinnerDotsHighlightStyle.Render(workingText)
	}
	return lipgloss.NewStyle().Padding(0, styles.AppPadding).Width(innerWidth + appPaddingHorizontal).Render(line)
}

// renderResizeHandle renders the draggable separator between content and bottom panel.
func (m *appModel) renderResizeHandle(width int) string {
	innerWidth := width - appPaddingHorizontal
	if innerWidth <= 0 {
		return ""
	}

	left, end := resizegrip.Segment(innerWidth, resizeHandleWidth)
	line := strings.Repeat(" ", left) + m.composerGrip.Render("─", end-left) + strings.Repeat(" ", innerWidth-end)
	return lipgloss.NewStyle().Padding(0, styles.AppPadding).Render(line)
}

func (m *appModel) composerResizeHit(x, y int) bool {
	if m.leanMode || m.dialogMgr.Open() || !m.ready || m.err != nil || m.composer.separatorRows == 0 {
		return false
	}
	d := m.composerDock()
	return d.width > appPaddingHorizontal && d.containsX(x) && y == d.separatorTop && y < m.height
}

func (m *appModel) updateComposerGrip(x, y int) tea.Cmd {
	onEdge := m.composerResizeHit(x, y) && !chat.IsResizingSidebar(m.activeTab.chatPage)
	onGrip := false
	if onEdge && !m.isDragging {
		d := m.composerDock()
		left, end := resizegrip.Segment(d.width-appPaddingHorizontal, resizeHandleWidth)
		x -= styles.AppPadding
		onGrip = x >= left && x < end
	}
	return m.composerGrip.Set(onEdge, onGrip, m.isDragging)
}

func (m *appModel) resetResizeGrips() {
	m.isDragging = false
	m.composerGrip.Reset()
	m.viewCacheValid = false
	if m.activeTab != nil {
		chat.ResetSidebarGrip(m.activeTab.chatPage)
		chat.ResetBanner(m.activeTab.chatPage)
	}
}

func anyRunningTab(tabs []messages.TabInfo) bool {
	for _, tab := range tabs {
		if tab.IsRunning {
			return true
		}
	}
	return false
}

// View renders the model.
func (m *appModel) View() tea.View {
	if m.viewCacheValid {
		return m.viewCache
	}
	if m.paneHidden && m.viewCacheInitialized && m.err == nil {
		// An invalidated auth frame can contain details from a dialog that
		// was dismissed or replaced while the pane was hidden.
		if m.viewCacheSensitive {
			m.viewCache = tea.View{}
			m.viewCacheInitialized = false
			m.viewCacheSensitive = false
		} else {
			// Keep completion signals live without composing the hidden transcript.
			view := m.viewCache
			view.WindowTitle = m.windowTitle()
			view.ProgressBar = nil
			if m.activeTab.chatPage.IsWorking() {
				view.ProgressBar = tea.NewProgressBar(tea.ProgressBarIndeterminate, 0)
			}
			return view
		}
	}
	view := m.composeView()
	view.Content = m.topRow + view.Content
	if m.ready && m.err == nil && !m.leanMode && !m.paneHidden {
		masks := foregroundBounds(m.foreground.layers)
		for i := range masks {
			masks[i] = masks[i].Add(image.Pt(0, m.topMargin()))
		}
		view.Content = chat.CompositeBanner(m.activeTab.chatPage, view.Content, m.width, m.height+m.topMargin(), m.topMargin(), masks)
	}
	m.viewCache = view
	m.viewCacheValid = true
	m.viewCacheInitialized = true
	m.viewCacheSensitive = m.dialogMgr != nil && m.dialogMgr.HasDialog(dialog.IsAuthDialog)
	return view
}

func (m *appModel) composeView() tea.View {
	m.foreground = viewForeground{}
	windowTitle := m.windowTitle()

	if (m.err != nil || !m.ready) && m.imageWriter != nil {
		// The standalone frame replaces the chat, including its Kitty placements.
		m.imageWriter.SetContent("")
	}
	if m.err != nil {
		return toFullscreenView(styles.ErrorStyle.Render(m.err.Error()), windowTitle, false, m.leanMode)
	}

	if !m.ready {
		return toFullscreenView(
			styles.CenterStyle.
				Width(m.width).
				Height(m.height).
				Render(styles.MutedStyle.Render("Loading…")),
			windowTitle,
			false,
			m.leanMode,
		)
	}

	// Content area (messages + sidebar) -- swaps per tab
	contentView := m.activeTab.chatPage.View()

	// Lean transcripts still bottom-align, so the same dock coordinates work
	// for pointer input in both modes.
	if m.leanMode && m.contentHeight > 0 {
		contentView = lipgloss.PlaceVertical(m.contentHeight, lipgloss.Bottom, contentView)
	}
	var viewParts []string
	if m.contentHeight > 0 {
		viewParts = append(viewParts, composerRows(contentView, 0, m.width, m.contentHeight))
	}
	if m.height == 0 {
		viewParts = append(viewParts, contentView)
	}
	viewParts = append(viewParts, m.composerView())
	if m.composer.footerRows > 0 {
		// Keep persistent pause state in the footer, not in the resize grip.
		var pauseStatus string
		switch m.activeTab.sessionState.PauseState() {
		case service.PausePausing:
			pauseStatus = styles.WarningStyle.Render("Pausing…") + " " + styles.MutedStyle.Render("(/pause to cancel)")
		case service.PausePaused:
			pauseStatus = styles.WarningStyle.Render("⏸ Paused") + " " + styles.MutedStyle.Render("(/pause to resume)")
		}
		m.statusBar.SetStatus(pauseStatus)
		viewParts = append(viewParts, m.statusBar.View())
	}
	baseView := lipgloss.JoinVertical(lipgloss.Top, viewParts...)

	// Handle overlays
	hasOverlays := !m.leanMode && (m.dialogMgr.Open() || m.notification.Open() || m.completions.Open() || m.tour.Active())

	plainCopy := m.dialogMgr != nil && dialog.UsesNativeTextSelection(m.dialogMgr.TopDialog())
	if hasOverlays {
		var layers []*lipgloss.Layer

		// The tour card sits above the base UI but below dialogs, so the
		// step it teaches (palette, tool approval…) is never hidden by it.
		if tourLayer := m.tour.Layer(); tourLayer != nil {
			layers = append(layers, tourLayer)
		}

		dialogLayers := m.dialogMgr.GetLayers()
		var helpLayer *lipgloss.Layer
		if dialog.IsHelpDialog(m.dialogMgr.TopDialog()) {
			helpLayer = dialogLayers[len(dialogLayers)-1]
			dialogLayers = dialogLayers[:len(dialogLayers)-1]
		}
		var completionLayers []*lipgloss.Layer
		hasHelp := helpLayer != nil || m.dialogMgr.HasDialog(dialog.IsHelpDialog)
		if m.completions.Open() && (!m.dialogMgr.Open() || hasHelp) {
			completionLayers = m.completions.GetLayers()
			// Keep completion below Help even when another dialog is stacked above it.
			if helpLayer == nil && hasHelp {
				layers = append(layers, completionLayers...)
				completionLayers = nil
			}
		}
		if plainCopy {
			// Paint the borderless copy surface above notifications so runtime
			// toasts cannot overwrite URL segments or the copy-view help line.
			layers = append(layers, m.notification.GetLayers()...)
			layers = append(layers, dialogLayers...)
		} else {
			layers = append(layers, dialogLayers...)
			layers = append(layers, m.notification.GetLayers()...)
		}
		layers = append(layers, completionLayers...)

		// Help covers the completion it describes, without changing its state.
		if helpLayer != nil {
			layers = append(layers, helpLayer)
			m.foreground.helpBounds = foregroundLayerBounds(helpLayer)
		}
		m.foreground.layers = layers
	}

	if m.imageWriter != nil {
		// Extract markers before the compositor consumes their APC sequences.
		layers := imageLayers(m.foreground.layers)
		if mask := chat.SidebarDragImageMask(m.activeTab.chatPage); !mask.Empty() {
			layers = append(layers, tuiimage.ForegroundLayer{Bounds: mask})
		}
		baseView = m.imageWriter.SetContent(baseView, layers...)
	}
	if len(m.foreground.layers) > 0 {
		baseView = m.foreground.compose(baseView)
	}
	view := toFullscreenView(baseView, windowTitle, m.activeTab.chatPage.IsWorking(), m.leanMode)
	if plainCopy {
		// Disable terminal mouse reporting so ordinary drag-to-select copies
		// the borderless authorization URL natively.
		view.MouseMode = tea.MouseModeNone
	}
	return view
}

// windowTitle returns the terminal window title for the current model state.
// When the agent is working, a rotating spinner character is prepended so that
// terminal multiplexers (tmux) can detect activity in the pane.
func (m *appModel) windowTitle() string {
	return formatWindowTitle(m.ar.Now(), m.appName, m.activeTab.sessionState.SessionTitle(), m.activeTab.chatPage.IsWorking())
}

// formatWindowTitle assembles the terminal window title string from the
// individual inputs that contribute to it. Pure function — extracted from the
// windowTitle method so that it can be unit-tested without constructing a
// full appModel.
func formatWindowTitle(elapsed time.Duration, appName, sessionTitle string, working bool) string {
	title := appName
	if sessionTitle != "" {
		title = sessionTitle + " - " + appName
	}
	if working {
		title = animation.Chat.FrameAt(elapsed) + " " + title
	}
	return title
}

// defaultExitFunc is the process-exit function used by the shutdown safety
// net when the graceful exit times out. It is a package var (not a const)
// only so the os.Exit indirection is testable at the package level; per-model
// overrides go through appModel.exitFunc.
var defaultExitFunc = os.Exit

const defaultShutdownTimeout = 5 * time.Second

// exitFn returns the exit function for this model, falling back to the
// package default when unset.
func (m *appModel) exitFn() func(int) {
	if m.exitFunc != nil {
		return m.exitFunc
	}
	return defaultExitFunc
}

// shutdownTimeoutOrDefault returns the shutdown grace period for this model,
// falling back to the package default when unset.
func (m *appModel) shutdownTimeoutOrDefault() time.Duration {
	if m.shutdownTimeout > 0 {
		return m.shutdownTimeout
	}
	return defaultShutdownTimeout
}

// cleanupManagedResources shuts down resources owned by the top-level TUI
// lifecycle. It is safe to call from both the Bubble Tea event loop (normal
// exit) and the context watcher (external cancellation).
func (m *appModel) cleanupManagedResources() {
	m.cleanupOnce.Do(func() {
		if m.stopMarkdown != nil {
			m.stopMarkdown()
		}
		if m.cancelLogins != nil {
			m.cancelLogins()
		}
		if m.cancelThemes != nil {
			m.cancelThemes()
		}
		m.themeMu.Lock()
		if m.themeRunDone != nil {
			<-m.themeRunDone
		}
		m.themeMu.Unlock()
		if m.tuiStore != nil {
			_ = m.tuiStore.Close()
		}
		if m.supervisor != nil {
			m.supervisor.Shutdown()
		}
	})
}

// Shutdown releases the resources the TUI owns (theme watcher, tab-state
// store, session supervisor) and returns once they are closed. It is for
// callers that stop the program without going through the exit dialogs —
// notably the tuitest harness, which must have tui_state.db closed before
// t.TempDir removes it (Windows cannot delete an open file). The context
// watcher started by contextShutdownCmd performs the same once-guarded
// cleanup, so calling both is safe: whichever runs second either finds the
// work done or blocks until it is.
func (m *appModel) Shutdown() {
	m.cleanupManagedResources()
}

// cleanupAll cleans up all sessions, editors, and resources. It is invoked
// from several message handlers (ExitSessionMsg, ExitConfirmedMsg, …) and may
// be called more than once on the same model; the entire shutdown sequence is
// once-guarded so repeat calls are no-ops and cannot pile up goroutines on a
// wedged cleanup or arm parallel safety nets.
func (m *appModel) cleanupAll() {
	m.cleanupAllOnce.Do(func() {
		m.composer.motion.Cancel()
		if m.dialogMgr != nil {
			_, _ = m.dialogMgr.Update(dialog.CloseAllDialogsMsg{})
		}
		for _, tab := range m.tabs {
			if tab.editor != nil {
				tab.editor.Cleanup()
			}
		}
		for _, tab := range m.tabs {
			if tab.chatPage != nil {
				chat.Cleanup(tab.chatPage)
			}
		}

		// Shut down managed resources (supervisor, TUI state store) in the
		// background: supervisor.Shutdown stops every session's toolsets, which
		// can block indefinitely (e.g. an MCP toolset wedged behind a broken
		// Docker daemon). Running it synchronously here would freeze the Update
		// loop before tea.Quit is ever returned, leaving the exit confirmation
		// apparently ignored.
		cleanupDone := make(chan struct{})
		go func() {
			defer close(cleanupDone)
			m.cleanupManagedResources()
		}()

		// Safety net: bubbletea's renderer can deadlock on shutdown if stdout
		// is wedged — the final flush re-acquires the mutex that the still
		// blocked previous flush is holding — and the resource cleanup above can
		// likewise stall forever. Race both against a deadline and force-exit if
		// shutdown stalls. Snapshot the program and package globals so they
		// can't race with t.Cleanup. Without a program (tests, exit before
		// SetProgram) there is no renderer to deadlock and no UI left to
		// unblock, so no safety net is armed; the background cleanup still runs.
		program := m.program
		if program == nil {
			return
		}
		m.program = nil
		timeout := m.shutdownTimeoutOrDefault()
		exit := m.exitFn()
		m.safetyNetArmed.Store(true)
		go func() {
			done := make(chan struct{})
			go func() {
				program.Wait()
				close(done)
			}()

			deadline := time.After(timeout)
			for _, ch := range []<-chan struct{}{done, cleanupDone} {
				select {
				case <-ch:
				case <-deadline:
					slog.Warn("Graceful shutdown timed out, forcing exit")
					// ReleaseTerminal grabs the same mutex that's stuck, so
					// fire-and-forget; exit either way.
					go func() { _ = program.ReleaseTerminal() }()
					exit(0)
					return
				}
			}
		}()
	})
}

// openExternalEditor opens the current editor content in an external editor.
func (m *appModel) openExternalEditor() (tea.Model, tea.Cmd) {
	content := m.activeTab.editor.Value()

	// Create a temporary file with the current content
	tmpFile, err := os.CreateTemp("", "cagent-*.md")
	if err != nil {
		return m, notification.ErrorCmd(fmt.Sprintf("Failed to create temp file: %v", err))
	}
	tmpPath := tmpFile.Name()

	if _, err := tmpFile.WriteString(content); err != nil {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath)
		return m, notification.ErrorCmd(fmt.Sprintf("Failed to write temp file: %v", err))
	}
	_ = tmpFile.Close()

	cmd := editorname.Command(tmpPath)

	ed := m.activeTab.editor
	return m, execTerminalProcess(cmd, externalEditorCallback(ed, tmpPath))
}

// externalEditorCallback builds the tea.ExecProcess callback that reads the
// edited temp file back into the editor once the external editor exits.
func externalEditorCallback(ed editor.Editor, tmpPath string) func(error) tea.Msg {
	return func(err error) tea.Msg {
		if err != nil {
			os.Remove(tmpPath)
			return notification.ShowMsg{Text: fmt.Sprintf("Editor error: %v", err), Type: notification.TypeError}
		}

		updatedContent, readErr := os.ReadFile(tmpPath)
		os.Remove(tmpPath)

		if readErr != nil {
			return notification.ShowMsg{Text: fmt.Sprintf("Failed to read edited file: %v", readErr), Type: notification.TypeError}
		}

		// Trim trailing newline that editors often add
		c := strings.TrimSuffix(string(updatedContent), "\n")

		if strings.TrimSpace(c) == "" {
			ed.SetValue("")
		} else {
			ed.SetValue(c)
		}

		// Ctrl+g works from any panel, so make sure the editor has focus:
		// otherwise Enter goes to the content panel and the edited text is
		// never sent (or queued while the agent is working).
		return messages.RequestFocusMsg{Target: messages.PanelEditor}
	}
}

func toFullscreenView(content, windowTitle string, working, leanMode bool) tea.View {
	view := tea.NewView(content)
	view.AltScreen = !leanMode
	view.MouseMode = tea.MouseModeAllMotion
	view.BackgroundColor = styles.Background
	view.WindowTitle = windowTitle
	view.ReportFocus = true
	if working {
		view.ProgressBar = tea.NewProgressBar(tea.ProgressBarIndeterminate, 0)
	}
	return view
}

func (m *appModel) pointBanner(x, y int, click bool) tea.Cmd {
	if m.leanMode || m.paneHidden || !m.ready || m.err != nil || m.dialogMgr.Open() || m.completions.Open() || m.notification.Open() || m.tour.Active() || m.isDragging || chat.IsResizingSidebar(m.activeTab.chatPage) || m.activeTab.chatPage.IsSelecting() {
		return chat.LeaveBanner(m.activeTab.chatPage)
	}
	return chat.PointBanner(m.activeTab.chatPage, x, y, click)
}
