package tui

import (
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/docker/docker-agent/pkg/tui/components/contextbar"
	"github.com/docker/docker-agent/pkg/tui/internal/resizegrip"
	"github.com/docker/docker-agent/pkg/tui/page/chat"
	"github.com/docker/docker-agent/pkg/tui/styles"
)

const (
	// resizeHandleWidth is the width of the compact visual grip on the resize row
	resizeHandleWidth = 8
	// appPaddingHorizontal is total horizontal padding from AppStyle (left + right)
	appPaddingHorizontal = 2 * styles.AppPadding
)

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

// viewportLayout owns terminal viewport dimensions, top margin, content area
// sizing, and composer/resize-grip state for appModel.
type viewportLayout struct {
	width         int
	height        int
	topRow        string
	showTopMargin bool
	contentHeight int

	composer     composerHeight
	contextBar   *contextbar.Model
	isDragging   bool
	composerGrip resizegrip.Reveal
}

func (l *viewportLayout) topMargin() int { return min(1, len(l.topRow)) }

func (l *viewportLayout) topMarginForHeight(height int) int {
	if l.showTopMargin && height > 24 {
		return 1
	}
	return 0
}

func (l *viewportLayout) applyWindowSize(width, height int) int {
	margin := l.topMarginForHeight(height)
	l.topRow = ""
	if margin != 0 {
		l.topRow = strings.Repeat(" ", max(0, width)) + "\n"
	}
	height -= margin
	if !l.isDragging && (width != l.width || height != l.height) {
		l.composerGrip.Reset()
	}
	l.width = width
	l.height = height
	return margin
}

func (l *viewportLayout) renderResizeHandle(width int) string {
	innerWidth := width - appPaddingHorizontal
	if innerWidth <= 0 {
		return ""
	}

	left, end := resizegrip.Segment(innerWidth, resizeHandleWidth)
	line := strings.Repeat(" ", left) + l.composerGrip.Render("─", end-left) + strings.Repeat(" ", innerWidth-end)
	return lipgloss.NewStyle().Padding(0, styles.AppPadding).Render(line)
}

func (m *appModel) topMargin() int { return m.layout.topMargin() }

func (m *appModel) topMarginForHeight(height int) int {
	return m.layout.topMarginForHeight(height)
}

// handleWindowResize lays out the UI from the full terminal dimensions.
func (m *appModel) handleWindowResize(width, height int) tea.Cmd {
	margin := m.layout.applyWindowSize(width, height)
	if m.imageWriter != nil {
		m.imageWriter.SetRowOffset(margin)
	}
	// Old geometry can push stale lean-mode lines into scrollback.
	m.view.resetForResize()

	m.statusBar.SetWidth(width)

	firstSize := !m.ready
	m.ready = true
	resize := m.resizeAll()
	if firstSize && m.prefs.startupBannerAnimation && !m.view.paneHidden && !m.leanMode {
		return tea.Batch(resize, chat.StartStartupBanner(m.activeTab.chatPage))
	}
	return resize
}

// resizeAll recalculates all component sizes based on current window dimensions.
func (m *appModel) resizeAll() tea.Cmd {
	var cmds []tea.Cmd

	width, height := m.layout.width, m.layout.height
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
		if m.layout.composer.indicatorRows > 0 {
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
	rows := m.layout.composer.rows + (m.composerDock().separatorTop - y)
	rows = min(max(floor, rows), ceiling)
	if m.layout.composer.rows == rows {
		return nil
	}
	var focusCmd tea.Cmd
	if m.focusedPanel == PanelContent {
		focusCmd = m.setPanelFocus(PanelEditor)
	}
	m.layout.composer.motion.Cancel()
	m.layout.composer.manualRows = rows
	return tea.Batch(focusCmd, m.resizeComposer(chrome, extra, m.composerTextTarget(m.composerEditorWidth(), floor, ceiling), ceiling, false))
}

// renderResizeHandle renders the draggable separator between content and bottom panel.
func (m *appModel) renderResizeHandle(width int) string {
	return m.layout.renderResizeHandle(width)
}

func (m *appModel) composerResizeHit(x, y int) bool {
	if m.leanMode || m.dialogMgr.Open() || !m.ready || m.err != nil || m.layout.composer.separatorRows == 0 {
		return false
	}
	d := m.composerDock()
	return d.width > appPaddingHorizontal && d.containsX(x) && y == d.separatorTop && y < m.layout.height
}

func (m *appModel) updateComposerGrip(x, y int) tea.Cmd {
	onEdge := m.composerResizeHit(x, y) && !chat.IsResizingSidebar(m.activeTab.chatPage)
	onGrip := false
	if onEdge && !m.layout.isDragging {
		d := m.composerDock()
		left, end := resizegrip.Segment(d.width-appPaddingHorizontal, resizeHandleWidth)
		x -= styles.AppPadding
		onGrip = x >= left && x < end
	}
	return m.layout.composerGrip.Set(onEdge, onGrip, m.layout.isDragging)
}

func (m *appModel) resetResizeGrips() {
	m.layout.isDragging = false
	m.layout.composerGrip.Reset()
	m.view.invalidate()
	if m.activeTab != nil {
		chat.ResetSidebarGrip(m.activeTab.chatPage)
		chat.ResetBanner(m.activeTab.chatPage)
	}
}
