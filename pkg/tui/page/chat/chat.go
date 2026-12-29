package chat

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"charm.land/bubbles/v2/help"
	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"

	"github.com/docker/docker-agent/pkg/app"
	"github.com/docker/docker-agent/pkg/markdowntransform"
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
	msgtypes "github.com/docker/docker-agent/pkg/tui/messages"
	"github.com/docker/docker-agent/pkg/tui/service"
	"github.com/docker/docker-agent/pkg/tui/streamcontent"
)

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

// chatPage implements Page
type chatPage struct {
	onRunStart    func()
	onRunCancel   func()
	onRunFinish   func(string)
	toolRenderers *tool.Registry
	ar            *animation.Runtime

	// Components
	sidebar  sidebar.Model
	messages messages.Model

	chatPaneCache chatPaneCache

	sessionState *service.SessionState

	// State
	working bool
	// workStartedAt is when the current turn began; it feeds the Work header duration.
	workStartedAt time.Time
	sendMode      msgtypes.SendMode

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
	queue         messageQueue
	shellCommands map[string]bool

	inlineEdit inlineEditState

	// Key map
	keyMap KeyMap

	interrupt interruptGuard

	ctx func() context.Context

	app *app.App

	// Command parser for handling slash commands in the editor
	commandParser *commands.Parser

	sidebarResize sidebarResize
	layout        layoutState
}

func (p *chatPage) ActiveContextUsage() (used, limit int64, known bool) {
	return p.sidebar.ActiveContextUsage()
}

func (p *chatPage) VisualGeneration() uint64 { return p.messages.VisualGeneration() }
func (p *chatPage) SidebarVisualGeneration() uint64 {
	return p.sidebar.VisualGeneration() + p.sidebarResize.generation()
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
		sidebarResize:     newSidebarResize(ar),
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
		p.layout.leanMode = true
	}
}

// WithHideSidebar hides the sidebar without enabling lean mode.
// The sidebar cannot be re-shown via the TUI.
func WithHideSidebar() PageOption {
	return func(p *chatPage) {
		p.layout.hideSidebar = true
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
		p.layout.applySettings(settings, p.sidebar)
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
		p.interrupt.setMode(mode)
	}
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
		p.sidebarResize.tick(msg)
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

// Bindings returns key bindings for the chat page
func (p *chatPage) Bindings() []key.Binding {
	return p.messages.Bindings()
}

// Help returns help information
func (p *chatPage) Help() help.KeyMap {
	return core.NewSimpleHelp(p.Bindings())
}

// SetSessionStarred updates the sidebar star indicator
func (p *chatPage) SetSessionStarred(starred bool) {
	p.sidebar.SetSessionStarred(starred)
}

func (p *chatPage) SetTitleRegenerating(regenerating bool) tea.Cmd {
	return p.sidebar.SetTitleRegenerating(regenerating)
}

// SetSendMode sets the behavior of messages sent while the agent is working.
func (p *chatPage) SetSendMode(mode msgtypes.SendMode) {
	p.sendMode = mode
}

func (p *chatPage) SetInterruptMode(mode msgtypes.InterruptMode) {
	p.interrupt.setMode(mode)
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
