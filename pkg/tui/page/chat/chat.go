package chat

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"charm.land/bubbles/v2/help"
	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/docker/docker-agent/pkg/app"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/markdowntransform"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/tui/animation"
	tuibanner "github.com/docker/docker-agent/pkg/tui/banner"
	"github.com/docker/docker-agent/pkg/tui/commands"
	"github.com/docker/docker-agent/pkg/tui/components/messages"
	"github.com/docker/docker-agent/pkg/tui/components/notification"
	"github.com/docker/docker-agent/pkg/tui/components/sidebar"
	"github.com/docker/docker-agent/pkg/tui/components/tool"
	tooldefaults "github.com/docker/docker-agent/pkg/tui/components/tool/defaults"
	"github.com/docker/docker-agent/pkg/tui/core"
	"github.com/docker/docker-agent/pkg/tui/core/input"
	"github.com/docker/docker-agent/pkg/tui/core/layout"
	"github.com/docker/docker-agent/pkg/tui/dialog"
	"github.com/docker/docker-agent/pkg/tui/internal/resizegrip"
	msgtypes "github.com/docker/docker-agent/pkg/tui/messages"
	"github.com/docker/docker-agent/pkg/tui/service"
	"github.com/docker/docker-agent/pkg/tui/streamcontent"
	"github.com/docker/docker-agent/pkg/tui/styles"
)

const (
	// minWindowWidth is the threshold below which sidebar switches to horizontal mode
	minWindowWidth = 120
	// dragThreshold is columns of movement needed to distinguish click from drag
	dragThreshold = 3
	// toggleColumnWidth is the width of the sidebar toggle/resize handle column
	toggleColumnWidth = 1
	// appPaddingHorizontal is total horizontal padding from AppStyle (left + right)
	appPaddingHorizontal = 2 * styles.AppPadding
)

// sidebarLayoutMode represents how the sidebar is displayed
type sidebarLayoutMode int

const (
	// sidebarVertical: wide window, sidebar beside the chat (left or right)
	sidebarVertical sidebarLayoutMode = iota
	// sidebarCollapsed: wide window but user collapsed sidebar, shown at top with toggle
	sidebarCollapsed
	// sidebarCollapsedNarrow: narrow window or forced band position, shown without toggle
	sidebarCollapsedNarrow
)

// sidebarLayout holds computed layout values for the current frame.
// Computing this once per update avoids repeating calculations across View, SetSize, and input handlers.
type sidebarLayout struct {
	mode          sidebarLayoutMode
	sidebarOnLeft bool // vertical mode: sidebar sits left of the chat
	bandAtBottom  bool // collapsed modes: band sits below the chat instead of above
	innerWidth    int  // window width minus app padding
	chatWidth     int  // width available for chat/messages
	chatStartX    int  // X coordinate where the chat area starts (relative to innerWidth)
	sidebarWidth  int  // actual sidebar width (varies by mode)
	sidebarStartX int  // X coordinate where sidebar content starts (relative to innerWidth)
	handleX       int  // X coordinate of resize handle column (only valid in vertical mode)
	chatHeight    int  // height available for chat area
	sidebarHeight int  // height of sidebar
}

// dividerX uses the same column for layout and resize previews. A zero
// width has no vertical divider, so preview collapse at the nearest edge.
func (l sidebarLayout) dividerX(width int) int {
	if l.sidebarOnLeft {
		return max(0, width-toggleColumnWidth)
	}
	return min(l.innerWidth-1, l.innerWidth-width)
}

// isOnHandle returns true if adjustedX (already adjusted for app padding) is on the resize handle.
func (l sidebarLayout) isOnHandle(adjustedX int) bool {
	return l.mode == sidebarVertical && adjustedX == l.handleX
}

// isInSidebar returns true if adjustedX is within the sidebar area.
func (l sidebarLayout) isInSidebar(adjustedX int) bool {
	if l.mode != sidebarVertical {
		return false
	}
	if l.sidebarOnLeft {
		return adjustedX < l.handleX
	}
	return adjustedX >= l.sidebarStartX
}

// bandY returns the Y coordinate where the collapsed band starts.
func (l sidebarLayout) bandY() int {
	if l.bandAtBottom {
		return l.chatHeight
	}
	return 0
}

// isInBand returns true if y falls within the collapsed sidebar band.
func (l sidebarLayout) isInBand(y int) bool {
	if l.mode == sidebarVertical {
		return false
	}
	return y >= l.bandY() && y < l.bandY()+l.sidebarHeight
}

// bandContentY converts a screen Y coordinate to a Y coordinate relative to
// the band content. A bottom band renders its divider on the first line, so
// the content starts one line lower.
func (l sidebarLayout) bandContentY(y int) int {
	contentY := y - l.bandY()
	if l.bandAtBottom {
		contentY--
	}
	return contentY
}

// showToggle returns true if a toggle glyph should be shown.
func (l sidebarLayout) showToggle() bool {
	return l.mode == sidebarVertical || l.mode == sidebarCollapsed
}

// SidebarSettings holds the sidebar display settings that should persist across session changes.
type SidebarSettings struct {
	Collapsed      bool
	PreferredWidth int
}

// Page represents the main chat content area (messages + sidebar).
// The editor and resize handle are owned by the parent (tui.Model).
type Page interface {
	layout.Model
	layout.Sizeable
	layout.Help
	CompactSession(additionalPrompt string) tea.Cmd
	// SetSessionStarred updates the sidebar star indicator
	SetSessionStarred(starred bool)
	// SetTitleRegenerating sets the title regenerating state on the sidebar
	SetTitleRegenerating(regenerating bool) tea.Cmd
	// ScrollToBottom scrolls the messages viewport to the bottom if auto-scroll is active.
	ScrollToBottom() tea.Cmd
	// IsWorking returns whether the agent is currently working
	IsWorking() bool
	// IsInlineEditing returns true if a past user message is being edited inline
	IsInlineEditing() bool
	// IsSelecting returns true while a text-selection drag is active in the messages panel
	IsSelecting() bool
	// QueueLength returns the number of queued messages
	QueueLength() int
	// FocusMessages gives focus to the messages panel for keyboard scrolling
	FocusMessages() tea.Cmd
	// FocusMessageAt gives focus and selects the message at the given screen coordinates
	FocusMessageAt(x, y int) tea.Cmd
	// BlurMessages removes focus from the messages panel
	BlurMessages()
	// GetSidebarSettings returns the current sidebar display settings
	GetSidebarSettings() SidebarSettings
	// SetSidebarSettings applies sidebar display settings
	SetSidebarSettings(settings SidebarSettings)
	// SetLayoutSettings applies layout customization (sidebar position,
	// section spacing, section visibility, and agent info mode) and
	// relayouts the page.
	SetLayoutSettings(settings msgtypes.LayoutSettings) tea.Cmd
	// SetSendMode sets what happens to messages sent while the agent is
	// working: steer into the ongoing stream or queue until the turn ends.
	SetSendMode(mode msgtypes.SendMode)
	// SetInterruptMode sets how Esc interrupts a running stream.
	SetInterruptMode(mode msgtypes.InterruptMode)
	// SetShowBanner controls whether the ASCII-art startup banner is drawn
	// on an empty conversation.
	SetShowBanner(show bool)
	// SetCompactWorkLog groups agent activity into compact Work blocks.
	SetCompactWorkLog(enabled bool) tea.Cmd
	// SetVisibleReplies sets how many prose answers per exchange stay visible.
	SetVisibleReplies(policy msgtypes.VisibleReplies)
	// SetRoutingID records the tab identity used to address this page's
	// one-shot UI timers back to it (messages.RoutedMsg.SessionID). The
	// appModel keys its chat pages — and the supervisor its event routing —
	// by this ID, which is the tab's initial session ID and may diverge from
	// the current app.Session().ID after a session restore or in-place
	// replace.
	SetRoutingID(id string)
	// UpdateEffects exposes command ownership to the tab host. Update is the
	// standalone adapter, which dispatches all effects as visible.
	UpdateEffects(msg tea.Msg) (Page, Effects)
	VisualGeneration() uint64
	ActiveContextUsage() (used, limit int64, known bool)
}

func (p *chatPage) ActiveContextUsage() (used, limit int64, known bool) {
	return p.sidebar.ActiveContextUsage()
}

func (p *chatPage) VisualGeneration() uint64 { return p.messages.VisualGeneration() }
func (p *chatPage) SidebarVisualGeneration() uint64 {
	return p.sidebar.VisualGeneration() + p.sidebarGrip.Generation()
}

type queuedMessage struct {
	id             string
	content        string
	runtimeContent string
	attachments    []msgtypes.Attachment
	followUp       bool
	recall         bool
	order          uint64
}

// maxQueuedMessages is the maximum number of messages that can be queued
const maxQueuedMessages = 5

// chatPage implements Page
//
//nolint:gocritic // Kept near its supporting queued-message declarations.
type chatPage struct {
	onRunStart    func()
	onRunCancel   func()
	onRunFinish   func(string)
	toolRenderers *tool.Registry
	ar            *animation.Runtime
	width, height int

	// Components
	sidebar  sidebar.Model
	messages messages.Model

	chatPaneCache chatPaneCache

	sessionState *service.SessionState

	// State
	working bool
	// workStartedAt is when the current turn began; it feeds the Work header duration.
	workStartedAt  time.Time
	leanMode       bool
	hideSidebar    bool
	layoutSettings msgtypes.LayoutSettings
	sendMode       msgtypes.SendMode

	msgCancel       context.CancelFunc
	cancel          context.CancelFunc
	streamCancelled bool
	// streamDepth is the nesting depth of active streams (StreamStarted++,
	// StreamStopped--). >0 during a root compaction marks it as automatic
	// (nested mid-run); standalone /compact emits no StreamStarted.
	streamDepth      int
	agentStack       []string // agent per active stream level; len(agentStack)==streamDepth
	streamStartTime  time.Time
	contentSessionID string
	contentIdentity  streamcontent.Tracker
	sessionStreams   streamcontent.Streams // active streams per session, for reply completion
	mediaKeys        map[string]uint64

	// routingID is the tab identity this page's routed UI timers are
	// addressed to; empty for standalone pages (timers then fire unrouted,
	// which is correct when this is the only page).
	routingID  string
	inputScope *inputScope
	// Non-nil only while collecting the current update result.
	effects *Effects

	// Track whether we've received content from an assistant response
	// Used by --exit-after-response to ensure we don't exit before receiving content
	hasReceivedAssistantContent bool
	showStartupBanner           bool
	// hideBanner mirrors the user's show_banner setting; the zero value
	// keeps the banner so page literals stay banner-enabled.
	hideBanner        bool
	bannerTransition  animation.Transition
	bannerInteractive bool
	bannerFlock       tuibanner.Flock
	bannerMotion      animation.Subscription
	bannerSnowEnabled bool
	bannerSnow        tuibanner.Snow
	bannerSnowMotion  animation.Subscription

	// Message queue for enqueuing messages while agent is working
	startupPrompts     msgtypes.StartupPromptsMsg
	startupOrder       uint64
	startupDispatching bool
	startupCancelled   bool
	shellCommands      map[string]bool
	messageQueue       []queuedMessage
	pendingMessages    []queuedMessage
	pendingSequence    uint64

	// Editing state for branching sessions
	editing          bool
	branchAtPosition int
	editAttachments  []msgtypes.Attachment // Preserved attachments from original message

	// Key map
	keyMap KeyMap

	// interruptMode controls how Esc interrupts a running stream.
	interruptMode msgtypes.InterruptMode
	// lastInterruptTime tracks when the last Esc was pressed for double-tap mode.
	lastInterruptTime time.Time

	ctx func() context.Context

	app *app.App

	// Command parser for handling slash commands in the editor
	commandParser *commands.Parser

	// Sidebar drag state
	sidebarGrip           resizegrip.Reveal
	isDraggingSidebar     bool // True while dragging the sidebar resize handle
	sidebarDragStartX     int  // X position when drag started
	sidebarDragWidth      int
	sidebarDragStartWidth int
	sidebarDragMoved      bool // True if mouse moved beyond threshold during drag

	// appliedLayout is the layout geometry last pushed to child components by
	// SetSize. Update compares it against the live layout to catch silent
	// shifts (e.g. the collapsed sidebar band growing when async startup info
	// arrives) that would otherwise leave mouse hit-testing offset.
	appliedLayout sidebarLayout
}

// sidebarHidden reports whether the sidebar should be omitted entirely from
// layout and rendering (lean mode or explicit --sidebar=false).
func (p *chatPage) sidebarHidden() bool {
	return p.leanMode || p.hideSidebar
}

// computeSidebarLayout calculates the layout based on current state.
func (p *chatPage) computeSidebarLayout() sidebarLayout {
	innerWidth := p.width - appPaddingHorizontal

	// No sidebar at all (lean mode or hideSidebar): chat fills the area.
	if p.sidebarHidden() {
		return sidebarLayout{
			mode:       sidebarCollapsedNarrow,
			innerWidth: innerWidth,
			chatWidth:  innerWidth,
			chatHeight: max(1, p.height),
		}
	}

	position := p.layoutSettings.SidebarPosition
	sideBySide := position == msgtypes.SidebarLeft || position == "" || position == msgtypes.SidebarRight

	var mode sidebarLayoutMode
	switch {
	case sideBySide && p.width >= minWindowWidth && !p.sidebar.IsCollapsed():
		mode = sidebarVertical
	case sideBySide && p.width >= minWindowWidth:
		mode = sidebarCollapsed
	default:
		mode = sidebarCollapsedNarrow
	}

	l := sidebarLayout{
		mode:          mode,
		innerWidth:    innerWidth,
		sidebarOnLeft: position == msgtypes.SidebarLeft,
		bandAtBottom:  position == msgtypes.SidebarBottom,
	}

	switch mode {
	case sidebarVertical:
		width := p.sidebar.GetPreferredWidth()
		if p.isDraggingSidebar {
			width = p.sidebarDragWidth
		}
		l.sidebarWidth = p.sidebar.ClampWidth(width, innerWidth)
		l.chatWidth = max(1, innerWidth-l.sidebarWidth)
		l.handleX = l.dividerX(l.sidebarWidth)
		if l.sidebarOnLeft {
			l.sidebarStartX = 0
			l.chatStartX = l.sidebarWidth
		} else {
			l.sidebarStartX = l.chatWidth + toggleColumnWidth
		}
		l.chatHeight = max(1, p.height)
		l.sidebarHeight = l.chatHeight

	case sidebarCollapsed:
		l.sidebarWidth = innerWidth - toggleColumnWidth
		l.chatWidth = innerWidth
		l.sidebarHeight = p.sidebar.CollapsedHeight(l.sidebarWidth)
		l.chatHeight = max(1, p.height-l.sidebarHeight)

	case sidebarCollapsedNarrow:
		l.sidebarWidth = innerWidth
		l.chatWidth = innerWidth
		l.sidebarHeight = p.sidebar.CollapsedHeight(l.sidebarWidth)
		l.chatHeight = max(1, p.height-l.sidebarHeight)
	}

	return l
}

// KeyMap defines key bindings for the chat page
type KeyMap struct {
	Cancel          key.Binding
	ToggleSplitDiff key.Binding
	ToggleSidebar   key.Binding
}

// defaultKeyMap returns the default key bindings.
// ctrl+t is reserved for "new tab" in the tab bar,
// so ToggleSplitDiff is disabled (available via /split-diff command instead).
func defaultKeyMap() KeyMap {
	splitDiff := key.NewBinding(
		key.WithKeys("ctrl+t"),
		key.WithHelp("Ctrl+t", "toggle split diff"),
	)
	splitDiff.SetEnabled(false)

	return KeyMap{
		Cancel: key.NewBinding(
			key.WithKeys("esc"),
			key.WithHelp("Esc", "interrupt"),
		),
		ToggleSplitDiff: splitDiff,
		ToggleSidebar:   core.GetKeys().ToggleSidebar,
	}
}

// New creates a new chat page
func New(ar *animation.Runtime, ctx context.Context, a *app.App, sessionState *service.SessionState, opts ...PageOption) Page {
	pageCtx, cancel := context.WithCancel(ctx)
	registry := tooldefaults.NewRegistry()
	p := &chatPage{
		toolRenderers:     registry,
		ar:                ar,
		cancel:            cancel,
		ctx:               func() context.Context { return context.WithoutCancel(ctx) },
		inputScope:        newInputScope(context.WithoutCancel(ctx), a),
		sidebar:           sidebar.New(ar, pageCtx, sessionState),
		messages:          messages.New(ar, sessionState, messages.WithToolRenderers(registry)),
		app:               a,
		keyMap:            defaultKeyMap(),
		commandParser:     commands.NewParser(),
		sessionState:      sessionState,
		showStartupBanner: true,
		bannerTransition:  ar.Transition(),
		bannerMotion:      ar.Subscribe(),
		bannerSnowMotion:  ar.Subscribe(),
		sidebarGrip:       resizegrip.NewReveal(ar),
	}

	for _, opt := range opts {
		opt(p)
	}

	return p
}

// PageOption configures a chat page.
type PageOption func(*chatPage)

func WithToolRenderers(registry *tool.Registry) PageOption {
	return func(p *chatPage) {
		if registry != nil {
			p.toolRenderers = registry
			p.messages.SetToolRenderers(registry)
		}
	}
}

// WithMarkdownDisplay rewrites assistant Markdown before rendering. The
// display is shared by every page so transformers run once per program.
func WithMarkdownDisplay(display *markdowntransform.Display) PageOption {
	return func(p *chatPage) { p.messages.SetMarkdownDisplay(display) }
}

// WithRunLifecycle observes accepted foreground work on the UI loop.
func WithRunLifecycle(start, cancel func(), finish func(string)) PageOption {
	return func(p *chatPage) { p.onRunStart, p.onRunCancel, p.onRunFinish = start, cancel, finish }
}

func (p *chatPage) startedRun() {
	p.workStartedAt = time.Now()
	if p.onRunStart != nil {
		p.onRunStart()
	}
}

// WithLeanMode creates a lean chat page with no sidebar.
func WithLeanMode() PageOption {
	return func(p *chatPage) {
		p.leanMode = true
	}
}

// WithHideSidebar hides the sidebar without enabling lean mode.
// The sidebar cannot be re-shown via the TUI.
func WithHideSidebar() PageOption {
	return func(p *chatPage) {
		p.hideSidebar = true
		p.keyMap.ToggleSidebar.SetEnabled(false)
	}
}

// WithBannerInteraction enables pointer-driven motion on the startup wordmark.
func WithBannerInteraction(enabled bool) PageOption {
	return func(p *chatPage) { p.bannerInteractive = enabled }
}

// WithBannerSnow lets snow fall around the startup wordmark.
func WithBannerSnow(enabled bool) PageOption {
	return func(p *chatPage) { p.bannerSnowEnabled = enabled }
}

// WithShowBanner controls whether the ASCII-art startup banner is drawn on
// an empty conversation.
func WithShowBanner(show bool) PageOption {
	return func(p *chatPage) {
		p.hideBanner = !show
	}
}

// WithCommandParser injects a command parser for handling slash commands in the editor.
func WithCommandParser(p *commands.Parser) PageOption {
	return func(cp *chatPage) {
		cp.commandParser = p
	}
}

// WithLayoutSettings applies initial layout customization (sidebar position,
// section spacing, section visibility, agent info mode, and agent filtering).
func WithLayoutSettings(settings msgtypes.LayoutSettings) PageOption {
	return func(p *chatPage) {
		p.layoutSettings = settings
		p.sidebar.SetSectionVisibility(sectionVisibility(settings))
		p.sidebar.SetSectionGap(settings.SectionSpacing.BlankLines())
		p.sidebar.SetAgentInfoMode(agentInfoMode(settings.SidebarInfoMode))
		p.sidebar.SetActiveAgentsOnly(settings.ActiveAgentsOnly)
	}
}

// WithSendMode sets the initial behavior of messages sent while the agent
// is working: steer into the ongoing stream or queue until the turn ends.
func WithSendMode(mode msgtypes.SendMode) PageOption {
	return func(p *chatPage) {
		p.sendMode = mode
	}
}

func WithInterruptMode(mode msgtypes.InterruptMode) PageOption {
	return func(p *chatPage) {
		p.interruptMode = mode
	}
}

// sectionVisibility maps layout settings to the sidebar's visibility config.
func sectionVisibility(settings msgtypes.LayoutSettings) sidebar.SectionVisibility {
	return sidebar.SectionVisibility{
		ShowPlans:       settings.ShowPlans,
		HideSessionPath: settings.HideSessionPath,
		HideUsage:       settings.HideUsage,
		HideAgents:      settings.HideAgents,
		HideTools:       settings.HideTools,
		HideTodos:       settings.HideTodos,
	}
}

// agentInfoMode maps the layout's sidebar info mode to the sidebar's
// agent-roster renderer selection; empty/unknown values fall back to compact.
func agentInfoMode(mode msgtypes.SidebarInfoMode) sidebar.AgentInfoMode {
	if msgtypes.ParseSidebarInfoMode(string(mode)) == msgtypes.InfoModeDetailed {
		return sidebar.AgentInfoDetailed
	}
	return sidebar.AgentInfoCompact
}

// Init initializes the chat page
func (p *chatPage) Init() tea.Cmd {
	p.contentSessionID = ""
	var cmds []tea.Cmd

	cmds = append(cmds, p.messages.Init())

	// Load state from existing session (for session restore and branching)
	if sess := p.app.Session(); sess != nil {
		p.sidebar.LoadFromSession(sess)
		if len(sess.Messages) > 0 {
			restoredMedia, mediaRequests := p.collectRestoredGeneratedMedia(sess)
			cmds = append(cmds, p.messages.LoadFromSession(sess, restoredMedia))
			if resolve := p.resolveGeneratedMediaCmd(mediaRequests); resolve != nil {
				cmds = append(cmds, resolve)
			}
		}
	}

	return tea.Batch(cmds...)
}

func WatchGitBranch(page Page) tea.Cmd {
	if p, ok := page.(*chatPage); ok {
		return p.sidebar.Init()
	}
	return nil
}

func Cleanup(page Page) {
	if p, ok := page.(*chatPage); ok {
		p.ClearScrollbarPointer()
		ResetSidebarGrip(p)
		p.cancelBanner()
		if p.messages != nil {
			p.messages.StopAnimations()
		}
		if p.inputScope != nil {
			p.inputScope.close()
		}
		// Cancel detached foreground work without advancing the UI message queue.
		if p.msgCancel != nil {
			p.msgCancel()
			p.msgCancel = nil
		}
		p.cancel()
	}
}

// Update handles messages and updates the page state
func (p *chatPage) Update(msg tea.Msg) (layout.Model, tea.Cmd) {
	page, effects := p.UpdateEffects(msg)
	return page, effects.Cmd(true)
}

func (p *chatPage) UpdateEffects(msg tea.Msg) (Page, Effects) {
	var effects Effects
	p.effects = &effects
	defer func() { p.effects = nil }()
	model, cmd := p.update(msg)
	if (p.bannerTransition.Running() || p.bannerFlock.Displaced()) && !p.bannerVisible(p.computeSidebarLayout()) {
		p.cancelBanner()
	}
	// State changes (async sidebar updates, streaming indicators) can move
	// child components without any resize. Child positions are only applied
	// in SetSize, so reapply the geometry when the live layout drifted from
	// the last applied one; otherwise mouse hit-testing stays offset until
	// the next window resize.
	if relayout := p.relayoutIfNeeded(); relayout != nil {
		cmd = tea.Batch(cmd, relayout)
	}
	effects.Visible = cmd
	return model.(Page), effects
}

// relayoutIfNeeded reapplies the current geometry when the computed layout no
// longer matches the one last pushed to child components.
func (p *chatPage) relayoutIfNeeded() tea.Cmd {
	if p.width <= 0 || p.height <= 0 {
		return nil
	}
	if p.computeSidebarLayout() == p.appliedLayout {
		return nil
	}
	return p.SetSize(p.width, p.height)
}

func (p *chatPage) update(msg tea.Msg) (layout.Model, tea.Cmd) {
	if result, ok := msg.(interface{ inputOrigin() *inputScope }); ok {
		if result.inputOrigin() != p.inputScope || p.inputScope == nil || p.inputScope.ctx.Err() != nil {
			return p, nil
		}
	}

	switch msg := msg.(type) {
	case titlePersistFailedMsg:
		p.sidebar.RollbackTitleEdit(msg.editID)
		if errors.Is(msg.err, app.ErrTitleGenerating) {
			return p, notification.WarningCmd("Title is being generated, please wait")
		}
		slog.Warn("Failed to persist session title", "title", msg.failedTitle, "error", msg.err)
		return p, notification.ErrorCmd(fmt.Sprintf("Failed to set session title: %v", msg.err))
	case animation.TickMsg:
		before, after := msg.ElapsedBounds()
		if p.bannerSnowMotion.IsActive() {
			p.advanceSnow(after - before)
			msg.MarkDirty()
		}
		if p.bannerMotion.IsActive() {
			active, changed := p.bannerFlock.Step(after-before, p.bannerProgress(), p.computeSidebarLayout().chatWidth)
			if !active && !p.bannerTransition.Running() {
				p.bannerMotion.Stop()
			}
			if changed {
				msg.MarkDirty()
			}
		}
		p.sidebarGrip.Tick(msg)
		if p.bannerTransition.Running() {
			p.bannerTransition.Tick()
			msg.MarkDirty()
		}
	case msgtypes.PlanSidebarDataMsg:
		updated, cmd := p.sidebar.Update(msg)
		p.sidebar = updated.(sidebar.Model)
		return p, cmd
	case tea.WindowSizeMsg:
		cmd := p.SetSize(msg.Width, msg.Height)
		return p, cmd

	case tea.BlurMsg:
		cmd := p.leaveBanner()
		ResetSidebarGrip(p)
		return p, cmd

	case tea.KeyPressMsg:
		return p.handleKeyPress(msg)

	case tea.MouseClickMsg:
		return p.handleMouseClick(msg)

	case tea.MouseMotionMsg:
		return p.handleMouseMotion(msg)

	case tea.MouseReleaseMsg:
		return p.handleMouseRelease(msg)

	case msgtypes.WheelCoalescedMsg:
		return p.handleWheelCoalesced(msg)

	case msgtypes.MarkdownTransformedMsg:
		cmd := p.refreshMarkdown()
		return p, cmd

	case msgtypes.StreamCancelledMsg:
		model, cmd := p.messages.Update(msg)
		p.messages = model.(messages.Model)

		// Forward to sidebar to stop its spinners
		sidebarModel, sidebarCmd := p.sidebar.Update(msg)
		p.sidebar = sidebarModel.(sidebar.Model)

		var cmds []tea.Cmd
		cmds = append(cmds, cmd, sidebarCmd)

		if msg.ShowMessage {
			cmds = append(cmds, p.messages.AddCancelledMessage())
		}
		cmds = append(cmds, p.messages.ScrollToBottom())

		// Process next queued message after cancel (queue is preserved)
		if queueCmd := p.processNextQueuedMessage(); queueCmd != nil {
			cmds = append(cmds, queueCmd)
		}

		return p, tea.Batch(cmds...)

	case msgtypes.EditUserMessageMsg:
		return p.handleEditUserMessage(msg)

	case messages.InlineEditCommittedMsg:
		return p.handleInlineEditCommitted(msg)

	case messages.InlineEditCancelledMsg:
		return p.handleInlineEditCancelled(msg)

	case msgtypes.SendAttachmentMsg:
		if p.app.IsReadOnly() {
			return p, notification.WarningCmd("Session is read-only. No new messages can be sent.")
		}
		ctx, cancel := context.WithCancel(p.ctx())
		p.msgCancel = cancel
		p.startedRun()
		working := p.setWorking(true)
		p.app.RunWithMessage(ctx, cancel, msg.Content)
		return p, working

	case msgtypes.SendMsg:
		slog.Debug(msg.Content)
		return p.handleSendMsg(msg)

	case steerSentMsg:
		p.inputScope.complete(msg.pending.id)
		p.addPendingMessage(msg.pending)
		return p, notification.InfoCmd("Message sent to the working agent · /settings to queue instead")

	case steerFailedMsg:
		// The steer queue rejected the message (full, or the stream just
		// stopped). Fall back to the explicit queue path, which also runs
		// the message immediately when the agent is no longer working.
		msg.original.Queue = true
		model, cmd := p.handleSendMsg(msg.original)
		return model, tea.Batch(
			notification.WarningCmd("Could not attach the message to the running stream"),
			cmd,
		)

	case followUpSentMsg:
		p.inputScope.complete(msg.pending.id)
		p.addPendingMessage(msg.pending)
		return p, notification.InfoCmd("Follow-up queued for the next turn")

	case followUpFailedMsg:
		msg.original.FollowUp = false
		msg.original.Queue = true
		model, cmd := p.handleSendMsg(msg.original)
		return model, tea.Batch(
			notification.WarningCmd("Could not enqueue the follow-up"),
			cmd,
		)

	case msgtypes.RetryMsg:
		return p.handleRetry()

	case msgtypes.ToggleHideToolResultsMsg:
		// Forward to messages component to invalidate cache and trigger redraw
		model, cmd := p.messages.Update(messages.ToggleHideToolResultsMsg{})
		p.messages = model.(messages.Model)
		return p, cmd

	case msgtypes.ClearQueueMsg:
		return p.handleClearQueue()

	case msgtypes.RestorePendingMessagesMsg:
		return p, nil

	case generatedMediaResolvedMsg:
		return p, p.messages.UpdateAssistantMedia(msg.media)

	case msgtypes.ImageRenderingChangedMsg:
		p.chatPaneCache = chatPaneCache{}
		model, cmd := p.messages.Update(msg)
		p.messages = model.(messages.Model)
		return p, cmd

	case msgtypes.ThemeChangedMsg:
		p.chatPaneCache = chatPaneCache{}
		// Theme changed - forward to all child components to invalidate caches
		var cmds []tea.Cmd

		model, cmd := p.messages.Update(msg)
		p.messages = model.(messages.Model)
		cmds = append(cmds, cmd)

		// Forward to sidebar to ensure it picks up new theme colors
		sidebarModel, sidebarCmd := p.sidebar.Update(msg)
		p.sidebar = sidebarModel.(sidebar.Model)
		cmds = append(cmds, sidebarCmd)

		return p, tea.Batch(cmds...)

	case dialog.InterruptConfirmedMsg:
		cmd := p.cancelStream(true)
		return p, cmd

	default:
		// Try to handle as a runtime event
		if handled, cmd := p.handleRuntimeEvent(msg); handled {
			return p, cmd
		}
	}

	sidebarModel, sidebarCmd := p.sidebar.Update(msg)
	p.sidebar = sidebarModel.(sidebar.Model)

	chatModel, chatCmd := p.messages.Update(msg)
	p.messages = chatModel.(messages.Model)

	return p, tea.Batch(sidebarCmd, chatCmd)
}

func (p *chatPage) setWorking(working bool) tea.Cmd {
	if working && p.workStartedAt.IsZero() {
		p.workStartedAt = time.Now()
	}
	return p.updateWorkingStatus(working, 0)
}

// finishWorkTurn settles elapsed wall time at the turn boundary, even when
// working is already false because the user was answering an attention prompt.
func (p *chatPage) finishWorkTurn() tea.Cmd {
	var elapsed time.Duration
	if !p.workStartedAt.IsZero() {
		elapsed = time.Since(p.workStartedAt)
		p.workStartedAt = time.Time{}
	}
	return p.updateWorkingStatus(false, elapsed)
}

func (p *chatPage) updateWorkingStatus(working bool, elapsed time.Duration) tea.Cmd {
	if working == p.working {
		if elapsed > 0 {
			return p.messages.SetWorkStatus(working, elapsed)
		}
		return nil
	}
	p.working = working
	return tea.Batch(p.messages.SetWorkStatus(working, elapsed), core.CmdHandler(msgtypes.WorkingStateChangedMsg{
		Working:     working,
		QueueLength: p.QueueLength(),
	}))
}

// setPendingResponse adds or removes the pending-response spinner message
// inside the messages component. When starting, it adds a spinner message to
// the scrollable list; when stopping, it explicitly removes any lingering spinner.
func (p *chatPage) setPendingResponse(pending bool) tea.Cmd {
	if pending {
		sender, label := p.pendingSpinnerContext()
		return p.messages.AddAssistantMessage(sender, label)
	}
	p.messages.RemoveSpinner()
	return nil
}

// pendingSpinnerContext labels the waiting spinner during delegation only.
// Depth < 2 → empty (default playful spinner); nested → child + "parent → child".
func (p *chatPage) pendingSpinnerContext() (sender, label string) {
	n := len(p.agentStack)
	if n < 2 {
		return "", ""
	}
	child := p.agentStack[n-1]
	return child, p.agentStack[n-2] + " → " + child
}

// renderCollapsedSidebar renders the sidebar in collapsed/band mode.
// A top band carries its divider on the last line; a bottom band on the first.
func (p *chatPage) renderCollapsedSidebar(sl sidebarLayout) string {
	// Guard against unset/invalid layout (can happen before WindowSizeMsg is received).
	width := max(0, sl.innerWidth)
	height := max(0, sl.sidebarHeight)
	if width == 0 || height == 0 {
		return ""
	}

	sidebarView := p.sidebar.View()
	sidebarLines := strings.Split(sidebarView, "\n")

	// Place toggle glyph at the far right of the first line
	if sl.showToggle() && sl.mode != sidebarVertical && len(sidebarLines) > 0 {
		toggleGlyph := styles.MutedStyle.Render("«")
		glyphW := lipgloss.Width(toggleGlyph)
		padded := lipgloss.NewStyle().Width(width - glyphW).Render(sidebarLines[0])
		sidebarLines[0] = padded + toggleGlyph
	}

	// Keep the separator row for layout and pointer coordinates, not decoration.
	divider := strings.Repeat(" ", width)
	switch {
	case sl.bandAtBottom:
		sidebarLines = append([]string{divider}, sidebarLines...)
		if len(sidebarLines) > height {
			sidebarLines = sidebarLines[:height]
		}
	case len(sidebarLines) >= height:
		sidebarLines[height-1] = divider
	default:
		sidebarLines = append(sidebarLines, divider)
	}

	sidebarWithDivider := strings.Join(sidebarLines, "\n")

	return lipgloss.NewStyle().
		Width(width).
		Height(height).
		Align(lipgloss.Left, lipgloss.Top).
		Render(sidebarWithDivider)
}

func (p *chatPage) messagesView(sl sidebarLayout) string {
	messagesView := p.messages.View()
	if messagesView != "" || !p.showStartupBanner || p.hideBanner {
		return messagesView
	}
	if sl.chatWidth < tuibanner.Width || sl.chatHeight < tuibanner.Height {
		return ""
	}

	lines := tuibanner.Render()
	if p.bannerFlock.Displaced() {
		return ""
	} else if p.bannerTransition.Running() {
		lines = tuibanner.RenderFrame(p.bannerTransition.Progress(), sl.chatWidth)
	}
	banner := strings.Join(lines, "\n")
	return lipgloss.Place(
		sl.chatWidth,
		sl.chatHeight,
		lipgloss.Center,
		lipgloss.Center,
		banner,
	)
}

// View renders the chat page (messages + sidebar only, no editor or resize handle)
func (p *chatPage) View() string {
	sl := p.computeSidebarLayout()

	messagesView := p.messagesView(sl)

	var bodyContent string

	switch sl.mode {
	case sidebarVertical:
		if p.clippedChatColumns() > 0 {
			// Crop the visible rows; the transcript rewraps once, on release.
			lines := strings.Split(messagesView, "\n")
			for i, line := range lines {
				lines[i] = ansi.Truncate(line, sl.chatWidth, "")
			}
			messagesView = strings.Join(lines, "\n")
		}
		chatView := p.renderChatPane(messagesView, sl.chatWidth, sl.chatHeight)

		sidebarView := lipgloss.NewStyle().
			Width(sl.sidebarWidth-toggleColumnWidth).
			Height(sl.chatHeight).
			Align(lipgloss.Left, lipgloss.Top).
			Render(p.sidebar.View())
		toggleCol := p.renderSidebarHandle(sl.chatHeight)

		if sl.sidebarOnLeft {
			bodyContent = lipgloss.JoinHorizontal(lipgloss.Left, sidebarView, toggleCol, chatView)
		} else {
			bodyContent = lipgloss.JoinHorizontal(lipgloss.Left, chatView, toggleCol, sidebarView)
		}

	case sidebarCollapsed, sidebarCollapsedNarrow:
		switch {
		case p.leanMode:
			// Lean mode: no sidebar header, no fixed height
			bodyContent = styles.ChatStyle.
				Width(sl.innerWidth).
				Render(messagesView)
		case p.hideSidebar:
			// Sidebar hidden: chat fills the full height, no sidebar header.
			bodyContent = styles.ChatStyle.
				Height(sl.chatHeight).
				Width(sl.innerWidth).
				Render(messagesView)
		default:
			sidebarRendered := p.renderCollapsedSidebar(sl)
			chatView := styles.ChatStyle.
				Height(sl.chatHeight).
				Width(sl.innerWidth).
				Render(messagesView)
			if sl.bandAtBottom {
				bodyContent = lipgloss.JoinVertical(lipgloss.Top, chatView, sidebarRendered)
			} else {
				bodyContent = lipgloss.JoinVertical(lipgloss.Top, sidebarRendered, chatView)
			}
		}
	}

	appStyle := styles.AppStyle
	if !p.leanMode {
		appStyle = appStyle.Height(p.height)
	}
	return appStyle.Render(bodyContent)
}

func (p *chatPage) SetSize(width, height int) tea.Cmd {
	return p.setSize(width, height, false)
}

type scrollbarPointer interface {
	SetScrollbarPointer(x, y int) tea.Cmd
	ClearScrollbarPointer()
}

func (p *chatPage) SetScrollbarPointer(x, y int) tea.Cmd {
	var cmds []tea.Cmd
	if owner, ok := p.messages.(scrollbarPointer); ok && !p.isDraggingSidebar {
		cmds = append(cmds, owner.SetScrollbarPointer(x, y))
	}
	if owner, ok := p.sidebar.(scrollbarPointer); ok {
		cmds = append(cmds, owner.SetScrollbarPointer(x, y))
	}
	return tea.Batch(cmds...)
}

func (p *chatPage) ClearScrollbarPointer() {
	if owner, ok := p.messages.(scrollbarPointer); ok {
		owner.ClearScrollbarPointer()
	}
	if owner, ok := p.sidebar.(scrollbarPointer); ok {
		owner.ClearScrollbarPointer()
	}
}

func (p *chatPage) setSize(width, height int, fromSidebarDrag bool) tea.Cmd {
	p.width = width
	p.height = height

	var cmds []tea.Cmd

	// Compute layout once and use it for all sizing
	sl := p.computeSidebarLayout()
	old := p.appliedLayout
	if sl != old {
		ResetBanner(p)
	}
	if !fromSidebarDrag && sl != old && (sl.mode != sidebarVertical || sl.chatHeight != old.chatHeight ||
		p.isDraggingSidebar || (sl.sidebarOnLeft == old.sidebarOnLeft && sl.handleX != old.handleX)) {
		p.isDraggingSidebar = false
		p.sidebarGrip.Reset()
		sl = p.computeSidebarLayout()
	}
	p.appliedLayout = sl

	switch sl.mode {
	case sidebarVertical:
		p.sidebar.SetMode(sidebar.ModeVertical)
		p.sidebar.SetMirroredPadding(sl.sidebarOnLeft)
		cmds = append(cmds,
			p.sidebar.SetSize(sl.sidebarWidth-toggleColumnWidth, sl.chatHeight),
			p.sidebar.SetPosition(styles.AppPadding+sl.sidebarStartX, 0),
			p.messages.SetPosition(styles.AppPadding+sl.chatStartX, 0),
		)
	case sidebarCollapsed, sidebarCollapsedNarrow:
		p.sidebar.SetMode(sidebar.ModeCollapsed)
		p.sidebar.SetMirroredPadding(false)
		messagesY := sl.sidebarHeight
		if sl.bandAtBottom {
			messagesY = 0
		}
		cmds = append(cmds,
			p.sidebar.SetSize(sl.sidebarWidth, sl.sidebarHeight),
			p.sidebar.SetPosition(styles.AppPadding, sl.bandY()),
			p.messages.SetPosition(styles.AppPadding, messagesY),
		)
	}

	if !p.isDraggingSidebar {
		cmds = append(cmds, p.messages.SetSize(sl.chatWidth, sl.chatHeight))
	}
	if (p.bannerTransition.Running() || p.bannerFlock.Displaced()) && !p.bannerVisible(sl) {
		p.cancelBanner()
	}

	return tea.Batch(cmds...)
}

// GetSize returns the current dimensions
func (p *chatPage) GetSize() (width, height int) {
	return p.width, p.height
}

// Bindings returns key bindings for the chat page
func (p *chatPage) Bindings() []key.Binding {
	return p.messages.Bindings()
}

// Help returns help information
func (p *chatPage) Help() help.KeyMap {
	return core.NewSimpleHelp(p.Bindings())
}

// cancelStream cancels the current stream and cleans up associated state
func (p *chatPage) cancelStream(showCancelMessage bool) tea.Cmd {
	if p.msgCancel == nil {
		return nil
	}

	p.msgCancel()
	if p.onRunCancel != nil {
		p.onRunCancel()
	}
	p.msgCancel = nil
	p.streamCancelled = true
	p.streamDepth = 0
	p.agentStack = nil
	p.sessionStreams.Reset()
	p.contentIdentity.Reset()
	p.setPendingResponse(false)
	// Send StreamCancelledMsg to all components to handle cleanup
	return tea.Batch(
		core.CmdHandler(msgtypes.StreamCancelledMsg{ShowMessage: showCancelMessage}),
		p.finishWorkTurn(),
	)
}

func isBangCommand(content string) bool {
	return strings.HasPrefix(content, "!")
}

// handleInterrupt processes an Esc key press during a running stream.
// The behavior depends on interruptMode:
//   - "always": opens a confirmation dialog
//   - "double-tap": requires two Esc presses within 500ms
//   - "none": cancels immediately
func (p *chatPage) handleInterrupt() tea.Cmd {
	switch p.interruptMode {
	case "double-tap":
		now := time.Now()
		if !p.lastInterruptTime.IsZero() && now.Sub(p.lastInterruptTime) <= time.Second {
			p.lastInterruptTime = time.Time{}
			return p.cancelStream(true)
		}
		p.lastInterruptTime = now
		return nil
	case "none":
		return p.cancelStream(true)
	default:
		return func() tea.Msg {
			return dialog.OpenDialogMsg{Model: dialog.NewInterruptConfirmationDialog()}
		}
	}
}

func (p *chatPage) parseImmediateCommand(content string) (tea.Cmd, bool) {
	if p.commandParser == nil {
		return nil, false
	}
	return p.commandParser.Resolve(content)
}

func (p *chatPage) immediate(action tea.Msg) (layout.Model, tea.Cmd) {
	cmd := core.CmdHandler(action)
	if p.effects == nil {
		return p, cmd
	}
	p.effects.Immediate = cmd
	return p, nil
}

// handleSendMsg handles incoming messages from the editor. Depending on
// state they are processed immediately, steered into the ongoing stream, or
// queued until the current turn ends.
func (p *chatPage) handleSendMsg(msg msgtypes.SendMsg) (layout.Model, tea.Cmd) {
	// Immediate UI slash commands (e.g. /exit, /compact) run even in read-only
	// mode. A BypassQueue message has already been resolved (e.g. an agent
	// command or fork-mode skill re-dispatching itself) and must skip parsing:
	// re-parsing would match the same command again and loop forever.
	if !msg.BypassQueue {
		switch strings.TrimSpace(msg.Content) {
		case "exit", "quit", ":q":
			return p.immediate(msgtypes.ExitSessionMsg{})
		}

		if cmd, messageOnly := p.parseImmediateCommand(msg.Content); cmd != nil {
			if !messageOnly || p.effects == nil {
				return p, cmd
			}
			action := cmd()
			// Skills submit to this page even when its tab is hidden.
			if resolved, ok := action.(msgtypes.SendMsg); ok && resolved.BypassQueue {
				return p.handleSendMsg(resolved)
			}
			return p.immediate(action)
		}
	}

	// Everything below hands work to the model, which read-only sessions must
	// reject: normal input, bang commands, and resolved agent/skill commands
	// flagged BypassQueue.
	if p.app != nil && p.app.IsReadOnly() {
		return p, notification.WarningCmd("Session is read-only. No new messages can be sent.")
	}

	// A shell command or a pending dialog can hold the startup queue while idle.
	if !msg.BypassQueue && (p.startupDispatching || len(p.startupPrompts.Prompts) != 0) {
		cmd := p.enqueueMessage(msg)
		return p, cmd
	}
	if msg.BypassQueue || isBangCommand(msg.Content) || !p.working {
		cmd := p.processMessage(msg)
		return p, cmd
	}

	// Alt+Enter explicitly requests a separate end-of-turn follow-up. When the
	// agent is idle there is no active turn to follow, so process it normally.
	if msg.FollowUp && p.working && p.app != nil {
		cmd := p.tabLocal(p.followUpMessage(msg))
		return p, cmd
	}

	// The runtime steers a recall itself while its loop runs, so one that gets
	// here found the loop over, even if StreamStopped is still on its way to
	// this page. Steering it now would leave it waiting for some later run:
	// queue it as the next turn. When the queue is full a next turn is already
	// due, and it picks up a steered recall; if that steer is rejected, the
	// fallback sets Queue=true and keeps the recall pending in the local queue
	// rather than retrying steering.
	if msg.Recall && !msg.Queue && p.app != nil {
		if len(p.messageQueue) >= maxQueuedMessages {
			cmd := p.tabLocal(p.steerMessage(msg))
			return p, cmd
		}
		cmd := p.enqueueMessage(msg)
		return p, cmd
	}

	// While the agent is working, the configured send mode decides the
	// default: steer injects the message into the ongoing stream so the
	// agent picks it up mid-turn without breaking the stream (issue #3547);
	// queue holds it until the turn ends. Queue-flagged messages (internal
	// fallbacks) always queue, and so do fork-mode skills — they spawn
	// their own stream, which cannot attach to the running one.
	if msg.Queue || p.app == nil || p.sendMode == msgtypes.SendModeQueue || p.isForkSkillCommand(msg.Content) {
		cmd := p.enqueueMessage(msg)
		return p, cmd
	}

	cmd := p.tabLocal(p.steerMessage(msg))
	return p, cmd
}

// isForkSkillCommand reports whether content invokes a fork-mode skill.
func (p *chatPage) isForkSkillCommand(content string) bool {
	_, _, ok := p.app.SkillCommandFork(p.ctx(), content)
	return ok
}

// enqueueMessage appends the message to the local queue consumed when the
// current stream stops, and reports the result to the user.
func (p *chatPage) enqueueMessage(msg msgtypes.SendMsg) tea.Cmd {
	// If queue is full, reject user messages; a recall falling back from a
	// rejected steer stays pending until a slot opens.
	if len(p.messageQueue) >= maxQueuedMessages && !msg.Recall {
		return notification.WarningCmd(fmt.Sprintf("Queue full (max %d messages). Please wait.", maxQueuedMessages))
	}

	// Add to queue
	p.pendingSequence++
	p.messageQueue = append(p.messageQueue, queuedMessage{
		content:     msg.Content,
		attachments: msg.Attachments,
		recall:      msg.Recall,
		order:       p.pendingSequence,
	})
	p.syncQueueToSidebar()

	queueLen := p.QueueLength()
	notifyMsg := fmt.Sprintf("Message queued (%d waiting) · Ctrl+X to clear", queueLen)

	return notification.InfoCmd(notifyMsg)
}

// steerSentMsg reports that a message was handed to the runtime's steer
// queue; steerFailedMsg carries the message back for local queueing when
// steering was rejected (e.g. steer queue full).
type (
	steerSentMsg struct {
		inputResult

		pending queuedMessage
	}
	steerFailedMsg struct {
		inputResult

		original msgtypes.SendMsg
	}
	followUpSentMsg struct {
		inputResult

		pending queuedMessage
	}
	followUpFailedMsg struct {
		inputResult

		original msgtypes.SendMsg
	}
)

// steerMessage injects the message into the ongoing stream via the runtime's
// steer queue. Command resolution runs inside the command goroutine so slow
// skill/agent command expansion never blocks the UI. The transcript bubble is
// added when the runtime drains the message and emits its UserMessageEvent,
// which is the moment the agent actually sees it.
func (p *chatPage) steerMessage(msg msgtypes.SendMsg) tea.Cmd {
	scope, application, sess, routingID := p.inputScope, p.app, p.app.Session(), p.routingID
	ctx := runtime.WithRecall(scope.ctx, msg.Recall)
	p.pendingSequence++
	order := p.pendingSequence
	return func() tea.Msg {
		if ctx.Err() != nil {
			return nil
		}
		content := application.ResolveInputForSession(ctx, sess, msg.Content)
		queued, err := application.QueueSteerMessageForSession(ctx, sess, content, msg.Attachments)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			slog.Warn("Failed to steer message; falling back to queue", "error", err)
			return routeInputResult(routingID, steerFailedMsg{inputResult: inputResult{scope}, original: msg})
		}
		if !scope.track(queued, false) {
			return nil
		}
		return routeInputResult(routingID, steerSentMsg{inputResult: inputResult{scope}, pending: queuedMessage{id: queued.ID, content: msg.Content, runtimeContent: content, attachments: msg.Attachments, order: order}})
	}
}

func (p *chatPage) followUpMessage(msg msgtypes.SendMsg) tea.Cmd {
	scope, application, sess, routingID := p.inputScope, p.app, p.app.Session(), p.routingID
	ctx := runtime.WithRecall(scope.ctx, msg.Recall)
	p.pendingSequence++
	order := p.pendingSequence
	return func() tea.Msg {
		if ctx.Err() != nil {
			return nil
		}
		content := application.ResolveInputForSession(ctx, sess, msg.Content)
		queued, err := application.QueueFollowUpMessageForSession(ctx, sess, content, msg.Attachments)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			slog.Warn("Failed to enqueue follow-up; falling back to local queue", "error", err)
			return routeInputResult(routingID, followUpFailedMsg{inputResult: inputResult{scope}, original: msg})
		}
		if !scope.track(queued, true) {
			return nil
		}
		return routeInputResult(routingID, followUpSentMsg{inputResult: inputResult{scope}, pending: queuedMessage{id: queued.ID, content: msg.Content, runtimeContent: content, attachments: msg.Attachments, followUp: true, order: order}})
	}
}

func (p *chatPage) handleEditUserMessage(msg msgtypes.EditUserMessageMsg) (layout.Model, tea.Cmd) {
	if msg.SessionPosition < 0 || msg.MsgIndex < 0 {
		return p, nil
	}

	p.editing = true
	p.branchAtPosition = msg.SessionPosition

	// Extract any attachments from the original session message
	p.editAttachments = p.extractAttachmentsFromSession(msg.SessionPosition)

	// Start inline editing in the messages component.
	// Request focus switch to messages panel so the parent blurs the editor.
	editCmd := p.messages.StartInlineEdit(msg.MsgIndex, msg.SessionPosition, msg.OriginalContent)
	focusCmd := core.CmdHandler(msgtypes.RequestFocusMsg{Target: msgtypes.PanelMessages})

	return p, tea.Batch(editCmd, focusCmd)
}

// handleInlineEditCommitted handles the commit of an inline edit, triggering a branch.
func (p *chatPage) handleInlineEditCommitted(msg messages.InlineEditCommittedMsg) (layout.Model, tea.Cmd) {
	if !p.editing {
		return p, nil
	}

	p.editing = false
	branchPosition := p.branchAtPosition
	p.branchAtPosition = 0
	attachments := p.editAttachments
	p.editAttachments = nil

	var cancelCmd tea.Cmd
	if p.msgCancel != nil {
		cancelCmd = p.cancelStream(false)
	}

	p.resetQueue()

	parentID := ""
	if sess := p.app.Session(); sess != nil {
		parentID = sess.ID
	}

	branchCmd := core.CmdHandler(msgtypes.BranchFromEditMsg{
		ParentSessionID:  parentID,
		BranchAtPosition: branchPosition,
		Content:          msg.Content,
		Attachments:      attachments,
	})

	return p, tea.Batch(cancelCmd, branchCmd)
}

// handleInlineEditCancelled handles cancellation of an inline edit.
func (p *chatPage) handleInlineEditCancelled(msg messages.InlineEditCancelledMsg) (layout.Model, tea.Cmd) {
	p.editing = false
	p.branchAtPosition = 0
	p.editAttachments = nil

	if msg.WasInSelectionMode {
		// We were in keyboard selection mode before editing, stay in the messages panel.
		// The messages component already restored its selection state.
		return p, core.CmdHandler(msgtypes.RequestFocusMsg{Target: msgtypes.PanelMessages})
	}
	// We weren't in selection mode, return focus to the editor.
	return p, core.CmdHandler(msgtypes.RequestFocusMsg{Target: msgtypes.PanelEditor})
}

// extractAttachmentsFromSession extracts attachments from a session message at the given position.
// Legacy attachments are stored as text parts in MultiContent with format "Contents of <filename>: <dataURL>".
// New attachments are stored as Document parts.
func (p *chatPage) extractAttachmentsFromSession(position int) []msgtypes.Attachment {
	sess := p.app.Session()
	if sess == nil || position < 0 || position >= len(sess.Messages) {
		return nil
	}

	item := sess.Messages[position]
	if !item.IsMessage() || item.Message == nil {
		return nil
	}

	msg := item.Message.Message
	if len(msg.MultiContent) <= 1 {
		// No attachments - only the main text content or nothing
		return nil
	}

	var attachments []msgtypes.Attachment
	const legacyPrefix = "Contents of "

	// Skip the first part (main text content), look for attachment parts
	for i := 1; i < len(msg.MultiContent); i++ {
		part := msg.MultiContent[i]

		if part.Type == chat.MessagePartTypeDocument && part.Document != nil {
			content := part.Document.Source.InlineText
			data := part.Document.Source.InlineData
			mimeType := part.Document.MimeType

			if content != "" || len(data) > 0 {
				attachments = append(attachments, msgtypes.Attachment{
					Name:     part.Document.Name,
					Content:  content,
					MimeType: mimeType,
					Data:     data,
				})
			}
			continue
		}

		if part.Type != chat.MessagePartTypeText {
			continue
		}
		text := part.Text
		rest, found := strings.CutPrefix(text, legacyPrefix)
		if !found {
			continue
		}
		// Parse "Contents of <filename>: <dataURL>"
		before, after, ok := strings.Cut(rest, ": ")
		if !ok {
			continue
		}
		filename := before
		content := after
		if filename != "" && content != "" {
			attachments = append(attachments, msgtypes.Attachment{
				Name:    filename,
				Content: content,
			})
		}
	}

	return attachments
}

func (p *chatPage) addPendingMessage(msg queuedMessage) {
	if msg.order == 0 {
		p.pendingSequence++
		msg.order = p.pendingSequence
	}
	p.pendingMessages = append(p.pendingMessages, msg)
}

func (p *chatPage) consumePendingMessage(content string) {
	for i, msg := range p.pendingMessages {
		if msg.runtimeContent != content && msg.runtimeContent != strings.TrimSuffix(content, "\n") {
			continue
		}
		p.pendingMessages = append(p.pendingMessages[:i], p.pendingMessages[i+1:]...)
		return
	}
}

func (p *chatPage) restorePendingMessages() tea.Cmd {
	pending := slices.Concat(p.pendingMessages, p.messageQueue)
	for _, prompt := range p.startupPrompts.Prompts {
		pending = append(pending, queuedMessage{content: prompt, order: p.startupOrder})
	}
	if len(pending) == 0 {
		return notification.InfoCmd("No pending messages")
	}
	slices.SortStableFunc(pending, func(a, b queuedMessage) int { return cmp.Compare(a.order, b.order) })

	restored := make([]string, 0, len(pending))
	var restoredAttachments []msgtypes.Attachment
	remaining := make([]queuedMessage, 0, len(p.pendingMessages))
	for _, msg := range pending {
		if msg.id != "" && !p.app.CancelPendingMessage(p.ctx(), runtime.QueuedMessage{ID: msg.id}, msg.followUp) {
			remaining = append(remaining, msg)
			continue
		}
		restored = append(restored, msg.content)
		restoredAttachments = append(restoredAttachments, msg.attachments...)
	}
	if len(restored) == 0 {
		return notification.InfoCmd("No pending messages")
	}

	p.pendingMessages = remaining
	p.resetQueue()
	restore := msgtypes.RestorePendingMessagesMsg{Content: strings.Join(restored, "\n"), Attachments: restoredAttachments}
	if p.routingID == "" {
		return core.CmdHandler(restore)
	}
	scope := p.inputScope
	return core.CmdHandler(msgtypes.RoutedMsg{
		SessionID: p.routingID, Inner: restore,
		Valid: func() bool { return scope.ctx.Err() == nil },
	})
}

func (p *chatPage) reserveStartupOrder() {
	// All remaining arguments keep the batch's place across turns and dialogs.
	if p.startupOrder == 0 {
		p.pendingSequence++
		p.startupOrder = p.pendingSequence
	}
}

// StartupCancelled reports whether the page's single CLI batch was cleared during dispatch.
func StartupCancelled(page Page) bool {
	p, ok := page.(*chatPage)
	return ok && p.startupCancelled
}

// ReserveStartupPrompts keeps editor sends behind a pending UI action.
func ReserveStartupPrompts(page Page, msg msgtypes.StartupPromptsMsg) {
	if p, ok := page.(*chatPage); ok {
		p.reserveStartupOrder()
		p.startupPrompts = msg
		p.startupDispatching = true
		p.syncQueueToSidebar()
	}
}

// ReleaseStartupPrompts lets the dispatched command start its turn.
func ReleaseStartupPrompts(page Page) {
	if p, ok := page.(*chatPage); ok {
		p.startupPrompts = msgtypes.StartupPromptsMsg{}
		p.startupDispatching = false
		p.syncQueueToSidebar()
	}
}

// DeferStartupPrompts holds the remaining arguments outside the bounded editor
// queue. A paused stream can still own the turn while a dialog waits for input.
func DeferStartupPrompts(page Page, msg msgtypes.StartupPromptsMsg) bool {
	p, ok := page.(*chatPage)
	if !ok {
		return false
	}
	p.reserveStartupOrder()
	if p.readyForNextTurn() && p.startupFirst() {
		ReleaseStartupPrompts(page)
		return false
	}
	p.startupDispatching = false
	p.startupPrompts = msg
	p.syncQueueToSidebar()
	return true
}

func (p *chatPage) startupFirst() bool {
	return len(p.messageQueue) == 0 || p.startupOrder < p.messageQueue[0].order
}

func (p *chatPage) readyForNextTurn() bool {
	return !p.working && p.msgCancel == nil && p.streamDepth == 0 && len(p.shellCommands) == 0
}

// FinishStartupPrompts resumes editor input when the final argument was a UI
// command or authentication dialog and no stream completion event will follow.
func FinishStartupPrompts(page Page) tea.Cmd {
	p, ok := page.(*chatPage)
	if !ok {
		return nil
	}
	p.startupOrder = 0
	ReleaseStartupPrompts(page)
	if !p.readyForNextTurn() {
		return nil
	}
	return p.processNextQueuedMessage()
}

// processNextQueuedMessage pops the next message from the queue and processes it.
// Returns nil if the queue is empty.
func (p *chatPage) processNextQueuedMessage() tea.Cmd {
	if p.startupDispatching {
		return nil
	}
	if len(p.startupPrompts.Prompts) > 0 && p.startupFirst() {
		if !p.readyForNextTurn() {
			return nil
		}
		p.startupDispatching = true
		return p.global(core.CmdHandler(p.startupPrompts))
	}
	if len(p.messageQueue) == 0 {
		return nil
	}

	// Pop the first message from the queue
	queued := p.messageQueue[0]
	p.messageQueue[0] = queuedMessage{} // zero out to allow GC
	p.messageQueue = p.messageQueue[1:]
	p.syncQueueToSidebar()

	msg := msgtypes.SendMsg{
		Content:     queued.content,
		Attachments: queued.attachments,
		Recall:      queued.recall,
	}

	return p.processMessage(msg)
}

func (p *chatPage) resetQueue() {
	if p.startupOrder != 0 {
		p.startupCancelled = true
	}
	p.messageQueue = nil
	p.startupPrompts = msgtypes.StartupPromptsMsg{}
	p.startupOrder = 0
	p.startupDispatching = false
	p.syncQueueToSidebar()
}

// handleClearQueue clears all queued messages and shows a notification.
func (p *chatPage) handleClearQueue() (layout.Model, tea.Cmd) {
	count := p.QueueLength()
	if count == 0 {
		return p, notification.InfoCmd("No messages queued")
	}

	p.resetQueue()

	var msg string
	if count == 1 {
		msg = "Cleared 1 queued message"
	} else {
		msg = fmt.Sprintf("Cleared %d queued messages", count)
	}
	return p, notification.SuccessCmd(msg)
}

// syncQueueToSidebar updates the sidebar with truncated previews of queued messages.
func (p *chatPage) syncQueueToSidebar() {
	previews := make([]string, 0, len(p.messageQueue)+1)
	var startup string
	if n := len(p.startupPrompts.Prompts); n > 0 {
		startup = fmt.Sprintf("%d startup prompt(s)", n)
	}
	for _, qm := range p.messageQueue {
		if startup != "" && p.startupOrder < qm.order {
			previews = append(previews, startup)
			startup = ""
		}
		// Take first line and limit length for preview
		content := strings.TrimSpace(qm.content)
		if idx := strings.IndexAny(content, "\n\r"); idx != -1 {
			content = content[:idx]
		}
		previews = append(previews, content)
	}
	if startup != "" {
		previews = append(previews, startup)
	}
	p.sidebar.SetQueuedMessages(previews...)
}

// processMessage processes a message with the runtime
func (p *chatPage) processMessage(msg msgtypes.SendMsg) tea.Cmd {
	// Handle slash commands (e.g., /eval, /compact, /exit) BEFORE cancelling any ongoing stream.
	// These are UI commands that shouldn't interrupt the running agent.
	if !msg.BypassQueue {
		if cmd, _ := p.parseImmediateCommand(msg.Content); cmd != nil {
			return cmd
		}
	}

	if isBangCommand(msg.Content) {
		if id := p.app.RunBangCommand(p.ctx(), msg.Content[1:]); id != "" {
			if p.shellCommands == nil {
				p.shellCommands = make(map[string]bool)
			}
			p.shellCommands[id] = true
		}
		return p.messages.ScrollToBottom()
	}

	if p.msgCancel != nil {
		p.msgCancel()
	}

	p.streamDepth = 0
	p.agentStack = nil
	p.sessionStreams.Reset()
	p.contentIdentity.Reset()
	p.sidebar.ResetStreamTracking()

	ctx, cancel := context.WithCancel(p.ctx())
	ctx = runtime.WithRecall(p.app.BeginOperation(ctx), msg.Recall)
	p.msgCancel = cancel

	// Start working state immediately to show the user something is happening.
	// This provides visual feedback while the runtime loads tools and prepares the stream.
	p.startedRun()
	spinnerCmd := p.setWorking(true)
	// Check if this is an agent command that needs resolution
	// If so, show a loading message with the command description
	var loadingCmd tea.Cmd
	if command, ok := strings.CutPrefix(msg.Content, "/"); ok {
		cmdName, _, _ := strings.Cut(command, " ")
		if cmd, found := p.app.CurrentAgentCommands(ctx)[cmdName]; found {
			loadingCmd = p.messages.AddLoadingMessage(cmd.DisplayText())
		}
	}

	// Run command resolution and agent execution in a goroutine
	// so the UI stays responsive while skill/agent commands are resolved.
	go func() {
		if skillName, task, ok := p.app.SkillCommandFork(ctx, msg.Content); ok {
			// Fork-mode skill: run in an isolated sub-session.
			p.app.RunSkillFork(ctx, cancel, skillName, task, msg.Attachments)
			return
		}
		p.app.Run(ctx, cancel, p.app.ResolveInput(ctx, msg.Content), msg.Attachments)
	}()

	return tea.Batch(p.messages.ScrollToBottom(), spinnerCmd, loadingCmd)
}

// handleRetry re-runs the agent turn after an error, resuming the conversation
// from the current session state without adding a new user message.
func (p *chatPage) handleRetry() (layout.Model, tea.Cmd) {
	if p.app == nil || p.app.IsReadOnly() {
		return p, notification.WarningCmd("Session is read-only. No new messages can be sent.")
	}

	// Ignore retry requests while a turn is already in flight.
	if p.working {
		return p, nil
	}

	if p.msgCancel != nil {
		p.msgCancel()
	}

	p.streamDepth = 0
	p.agentStack = nil
	p.sessionStreams.Reset()
	p.contentIdentity.Reset()
	p.sidebar.ResetStreamTracking()

	var ctx context.Context
	ctx, p.msgCancel = context.WithCancel(p.ctx())
	ctx = p.app.BeginOperation(ctx)

	p.startedRun()
	spinnerCmd := p.setWorking(true)
	p.app.Retry(ctx, p.msgCancel)

	return p, tea.Batch(p.messages.ScrollToBottom(), spinnerCmd)
}

// CompactSession generates a summary and compacts the session history
func (p *chatPage) CompactSession(additionalPrompt string) tea.Cmd {
	// Cancel any active stream without showing cancellation message
	cancelCmd := p.cancelStream(false)

	var ctx context.Context
	ctx, p.msgCancel = context.WithCancel(p.ctx())
	ctx = p.app.BeginOperation(ctx)
	p.startedRun()
	p.app.CompactSession(ctx, p.msgCancel, additionalPrompt)

	return tea.Batch(
		cancelCmd,
		p.setWorking(true),
		p.setPendingResponse(true),
		p.messages.ScrollToBottom(),
	)
}

// SetSessionStarred updates the sidebar star indicator
func (p *chatPage) SetSessionStarred(starred bool) {
	p.sidebar.SetSessionStarred(starred)
}

func (p *chatPage) SetTitleRegenerating(regenerating bool) tea.Cmd {
	return p.sidebar.SetTitleRegenerating(regenerating)
}

// GetSidebarSettings returns the current sidebar display settings.
func (p *chatPage) GetSidebarSettings() SidebarSettings {
	return SidebarSettings{
		Collapsed:      p.sidebar.IsCollapsed(),
		PreferredWidth: p.sidebar.GetPreferredWidth(),
	}
}

// SetSidebarSettings applies sidebar display settings.
func (p *chatPage) SetSidebarSettings(settings SidebarSettings) {
	p.sidebar.SetCollapsed(settings.Collapsed)
	p.sidebar.SetPreferredWidth(settings.PreferredWidth)
}

// SetLayoutSettings applies layout customization and relayouts the page.
func (p *chatPage) SetLayoutSettings(settings msgtypes.LayoutSettings) tea.Cmd {
	p.layoutSettings = settings
	p.sidebar.SetSectionVisibility(sectionVisibility(settings))
	p.sidebar.SetSectionGap(settings.SectionSpacing.BlankLines())
	p.sidebar.SetAgentInfoMode(agentInfoMode(settings.SidebarInfoMode))
	p.sidebar.SetActiveAgentsOnly(settings.ActiveAgentsOnly)
	if p.width <= 0 || p.height <= 0 {
		return nil
	}
	return p.SetSize(p.width, p.height)
}

// SetSendMode sets the behavior of messages sent while the agent is working.
func (p *chatPage) SetSendMode(mode msgtypes.SendMode) {
	p.sendMode = mode
}

func (p *chatPage) SetInterruptMode(mode msgtypes.InterruptMode) {
	p.interruptMode = mode
}

func (p *chatPage) SetShowBanner(show bool) {
	p.hideBanner = !show
	if !show {
		p.cancelBanner()
	}
}

func (p *chatPage) bannerVisible(sl sidebarLayout) bool {
	return p.showStartupBanner && !p.hideBanner && sl.chatWidth >= tuibanner.Width && sl.chatHeight >= tuibanner.Height && p.messages.View() == ""
}

// StartStartupBanner animates only the first visible startup banner.
func StartStartupBanner(page Page) tea.Cmd {
	if p, ok := page.(*chatPage); ok && p.bannerVisible(p.computeSidebarLayout()) {
		return p.bannerTransition.Start(2*time.Second, animation.Linear)
	}
	return nil
}

// CancelStartupBanner stops the animation without affecting the static banner.
func CancelStartupBanner(page Page) {
	if p, ok := page.(*chatPage); ok {
		p.cancelBanner()
	}
}

// SetCompactWorkLog groups this tab's agent activity into Work blocks, or restores
// the ungrouped transcript.
func (p *chatPage) SetCompactWorkLog(enabled bool) tea.Cmd {
	return p.messages.SetCompactWorkLog(enabled)
}

// SetVisibleReplies applies the visible-replies policy to this tab's transcript.
func (p *chatPage) SetVisibleReplies(policy msgtypes.VisibleReplies) {
	_ = p.messages.SetVisibleReplies(policy)
}

// refreshMarkdown applies completed display transforms. Image loads are
// tab-local, so a hidden tab still receives the images its transforms added.
func (p *chatPage) refreshMarkdown() tea.Cmd {
	loads := p.messages.RefreshMarkdown()
	routingID := p.routingID
	for i, load := range loads {
		loads[i] = func() tea.Msg { return routeInputResult(routingID, load()) }
	}
	return p.tabLocal(tea.Batch(loads...))
}

// SetRoutingID records the tab identity this page's routed UI timers are
// addressed to. See Page.SetRoutingID.
func (p *chatPage) SetRoutingID(id string) {
	p.routingID = id
}

// scheduleTransferTimers keeps presentation deadlines running on their owner.
func (p *chatPage) scheduleTransferTimers(timers []sidebar.TransferTimer) tea.Cmd {
	if len(timers) == 0 {
		return nil
	}
	cmds := make([]tea.Cmd, 0, len(timers))
	for _, timer := range timers {
		cmds = append(cmds, p.routedTimerCmd(timer))
	}
	cmd := tea.Batch(cmds...)
	return p.tabLocal(cmd)
}

// routedTimerCmd schedules one timer, wrapping its payload in the page's
// routing envelope. The routing ID is captured by value: the command runs on
// a background goroutine and must not read page state later.
func (p *chatPage) routedTimerCmd(timer sidebar.TransferTimer) tea.Cmd {
	routingID := p.routingID
	if routingID == "" {
		return timer.Cmd()
	}
	return tea.Tick(timer.Duration, func(time.Time) tea.Msg {
		return msgtypes.RoutedMsg{SessionID: routingID, Inner: timer.Msg}
	})
}

func (p *chatPage) PointerTargetsMessages(x, _ int) bool {
	sl := p.computeSidebarLayout()
	return sl.mode != sidebarVertical || p.sidebar.IsCollapsed() || !sl.isInSidebar(x-styles.AppPadding)
}

// handleSidebarClickType checks what was clicked in the sidebar area.
// Returns the click type and, for ClickAgent, the agent name.
func (p *chatPage) handleSidebarClickType(x, y int) (sidebar.ClickResult, string) {
	adjustedX := x - styles.AppPadding
	sl := p.computeSidebarLayout()

	switch sl.mode {
	case sidebarCollapsedNarrow, sidebarCollapsed:
		return p.sidebar.HandleClickType(adjustedX, sl.bandContentY(y))
	case sidebarVertical:
		if sl.isInSidebar(adjustedX) {
			return p.sidebar.HandleClickType(adjustedX-sl.sidebarStartX, y)
		}
	}

	return sidebar.ClickNone, ""
}

// routeMouseEvent routes mouse events to the appropriate component based on coordinates.
func (p *chatPage) routeMouseEvent(msg tea.Msg, _ int) tea.Cmd {
	sl := p.computeSidebarLayout()

	if sl.mode == sidebarVertical && !p.sidebar.IsCollapsed() {
		var x int
		switch m := msg.(type) {
		case tea.MouseClickMsg:
			x = m.X
		case tea.MouseMotionMsg:
			x = m.X
		case tea.MouseReleaseMsg:
			x = m.X
		}

		adjustedX := x - styles.AppPadding
		if sl.isInSidebar(adjustedX) {
			model, cmd := p.sidebar.Update(msg)
			p.sidebar = model.(sidebar.Model)
			return cmd
		}
	}

	model, cmd := p.messages.Update(msg)
	p.messages = model.(messages.Model)
	return cmd
}

// IsWorking returns whether the agent is currently working
func (p *chatPage) IsWorking() bool {
	return p.working
}

// IsTitleEditing reports whether the page is editing its sidebar session title.
func IsTitleEditing(page Page) bool {
	p, ok := page.(*chatPage)
	return ok && p.sidebar.IsEditingTitle()
}

// IsInlineEditing returns true if a past user message is being edited inline.
func (p *chatPage) IsInlineEditing() bool {
	return p.messages.IsInlineEditing()
}

// IsSelecting returns true while a text-selection drag is active in the
// messages panel.
func (p *chatPage) IsSelecting() bool {
	return p.messages.IsSelecting()
}

// QueueLength returns the number of queued messages
func (p *chatPage) QueueLength() int {
	return len(p.messageQueue) + len(p.startupPrompts.Prompts)
}

// FocusMessages gives focus to the messages panel
func (p *chatPage) FocusMessages() tea.Cmd {
	return p.messages.Focus()
}

// FocusMessageAt gives focus and selects the message at the given screen coordinates.
func (p *chatPage) FocusMessageAt(x, y int) tea.Cmd {
	return p.messages.FocusAt(x, y)
}

// BlurMessages removes focus from the messages panel
func (p *chatPage) BlurMessages() {
	p.messages.Blur()
}

func (p *chatPage) CursorInput() input.Cursor {
	if p.sidebar.IsEditingTitle() {
		return input.CursorOf(p.sidebar)
	}
	return input.CursorOf(p.messages)
}

// ScrollToBottom scrolls the messages viewport to the bottom if auto-scroll is active.
func (p *chatPage) ScrollToBottom() tea.Cmd {
	return p.messages.ScrollToBottom()
}
