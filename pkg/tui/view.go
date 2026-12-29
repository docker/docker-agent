package tui

import (
	"fmt"
	"image"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/tui/animation"
	"github.com/docker/docker-agent/pkg/tui/components/spinner"
	"github.com/docker/docker-agent/pkg/tui/dialog"
	tuiimage "github.com/docker/docker-agent/pkg/tui/image"
	"github.com/docker/docker-agent/pkg/tui/messages"
	"github.com/docker/docker-agent/pkg/tui/page/chat"
	"github.com/docker/docker-agent/pkg/tui/service"
	"github.com/docker/docker-agent/pkg/tui/styles"
)

// rootViewState holds the exact root view cache, foreground overlay geometry,
// and pane visibility state for appModel. Unchanged accepted ticks return the
// cached tea.View value directly, preserving metadata and function fields as
// well as content.
type rootViewState struct {
	cache       tea.View
	valid       bool
	initialized bool
	sensitive   bool
	foreground  viewForeground
	paneHidden  bool
}

func (v *rootViewState) invalidate() {
	v.valid = false
}

func (v *rootViewState) resetForResize() {
	v.initialized = false
	v.sensitive = false
	v.valid = false
}

func (v *rootViewState) store(view tea.View, sensitive bool) {
	v.cache = view
	v.valid = true
	v.initialized = true
	v.sensitive = sensitive
}

func (v *rootViewState) snapshot() (tea.View, bool) {
	return v.cache, v.valid
}

func (v *rootViewState) restore(cached tea.View) {
	v.cache = cached
	v.valid = true
}

// cachedWhileHidden returns a refreshed copy of the last rendered frame while
// the pane is hidden, or purges a sensitive frame so dismissed auth details
// are never retained.
func (v *rootViewState) cachedWhileHidden(windowTitle func() string, working func() bool) (tea.View, bool) {
	if !v.paneHidden || !v.initialized {
		return tea.View{}, false
	}
	// An invalidated auth frame can contain details from a dialog that
	// was dismissed or replaced while the pane was hidden.
	if v.sensitive {
		v.cache = tea.View{}
		v.initialized = false
		v.sensitive = false
		return tea.View{}, false
	}
	// Keep completion signals live without composing the hidden transcript.
	view := v.cache
	view.WindowTitle = windowTitle()
	view.ProgressBar = nil
	if working() {
		view.ProgressBar = tea.NewProgressBar(tea.ProgressBarIndeterminate, 0)
	}
	return view, true
}

func newWorkingSpinner(ar *animation.Runtime) spinner.Spinner {
	return spinner.NewThemed(ar, spinner.ModeSpinnerOnly, func() lipgloss.Style { return styles.SpinnerDotsHighlightStyle })
}

// renderLeanWorkingIndicator renders a single-line working/pause indicator for
// lean mode.
func (m *appModel) renderLeanWorkingIndicator() string {
	innerWidth := m.layout.width - appPaddingHorizontal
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

func (m *appModel) canRestorePointerCache(msg tea.Msg) bool {
	if !m.view.valid || m.activeTab.chatPage == nil {
		return false
	}
	// A changed composer divider invalidates via contentHeight.
	if motion, ok := msg.(tea.MouseMotionMsg); ok && motion.Button == tea.MouseLeft &&
		m.layout.isDragging {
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

// View renders the model.
func (m *appModel) View() tea.View {
	if m.view.valid {
		return m.view.cache
	}
	if m.err == nil {
		if view, ok := m.view.cachedWhileHidden(m.windowTitle, m.activeTab.chatPage.IsWorking); ok {
			return view
		}
	}
	view := m.composeView()
	view.Content = m.layout.topRow + view.Content
	if m.ready && m.err == nil && !m.leanMode && !m.view.paneHidden {
		masks := foregroundBounds(m.view.foreground.layers)
		for i := range masks {
			masks[i] = masks[i].Add(image.Pt(0, m.topMargin()))
		}
		view.Content = chat.CompositeBanner(m.activeTab.chatPage, view.Content, m.layout.width, m.layout.height+m.topMargin(), m.topMargin(), masks)
	}
	m.view.store(view, m.dialogMgr != nil && m.dialogMgr.HasDialog(dialog.IsAuthDialog))
	return view
}

func (m *appModel) composeView() tea.View {
	m.view.foreground = viewForeground{}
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
				Width(m.layout.width).
				Height(m.layout.height).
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
	if m.leanMode && m.layout.contentHeight > 0 {
		contentView = lipgloss.PlaceVertical(m.layout.contentHeight, lipgloss.Bottom, contentView)
	}
	var viewParts []string
	if m.layout.contentHeight > 0 {
		viewParts = append(viewParts, composerRows(contentView, 0, m.layout.width, m.layout.contentHeight))
	}
	if m.layout.height == 0 {
		viewParts = append(viewParts, contentView)
	}
	viewParts = append(viewParts, m.composerView())
	if m.layout.composer.footerRows > 0 {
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
			m.view.foreground.helpBounds = foregroundLayerBounds(helpLayer)
		}
		m.view.foreground.layers = layers
	}

	if m.imageWriter != nil {
		// Extract markers before the compositor consumes their APC sequences.
		layers := imageLayers(m.view.foreground.layers)
		if mask := chat.SidebarDragImageMask(m.activeTab.chatPage); !mask.Empty() {
			layers = append(layers, tuiimage.ForegroundLayer{Bounds: mask})
		}
		baseView = m.imageWriter.SetContent(baseView, layers...)
	}
	if len(m.view.foreground.layers) > 0 {
		baseView = m.view.foreground.compose(baseView)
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
