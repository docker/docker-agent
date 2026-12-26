package chat

import (
	"image"
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/docker/docker-agent/pkg/tui/components/messages"
	"github.com/docker/docker-agent/pkg/tui/components/sidebar"
	msgtypes "github.com/docker/docker-agent/pkg/tui/messages"
	"github.com/docker/docker-agent/pkg/tui/styles"
)

const (
	// minWindowWidth is the threshold below which sidebar switches to horizontal mode
	minWindowWidth = 120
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

// layoutState owns window dimensions, sidebar visibility/position settings,
// and the last layout geometry pushed to child components.
type layoutState struct {
	width       int
	height      int
	leanMode    bool
	hideSidebar bool
	settings    msgtypes.LayoutSettings
	applied     sidebarLayout
}

// sidebarHidden reports whether the sidebar should be omitted entirely from
// layout and rendering (lean mode or explicit --sidebar=false).
func (ls *layoutState) sidebarHidden() bool {
	return ls.leanMode || ls.hideSidebar
}

func (ls *layoutState) compute(
	sidebarCollapsedState bool,
	preferredWidth int,
	dragging bool,
	dragWidth int,
	clamp func(int, int) int,
	collapsedHeight func(int) int,
) sidebarLayout {
	innerWidth := ls.width - appPaddingHorizontal

	// No sidebar at all (lean mode or hideSidebar): chat fills the area.
	if ls.sidebarHidden() {
		return sidebarLayout{
			mode:       sidebarCollapsedNarrow,
			innerWidth: innerWidth,
			chatWidth:  innerWidth,
			chatHeight: max(1, ls.height),
		}
	}

	position := ls.settings.SidebarPosition
	sideBySide := position == msgtypes.SidebarLeft || position == "" || position == msgtypes.SidebarRight

	var mode sidebarLayoutMode
	switch {
	case sideBySide && ls.width >= minWindowWidth && !sidebarCollapsedState:
		mode = sidebarVertical
	case sideBySide && ls.width >= minWindowWidth:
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
		width := preferredWidth
		if dragging {
			width = dragWidth
		}
		l.sidebarWidth = clamp(width, innerWidth)
		l.chatWidth = max(1, innerWidth-l.sidebarWidth)
		l.handleX = l.dividerX(l.sidebarWidth)
		if l.sidebarOnLeft {
			l.sidebarStartX = 0
			l.chatStartX = l.sidebarWidth
		} else {
			l.sidebarStartX = l.chatWidth + toggleColumnWidth
		}
		l.chatHeight = max(1, ls.height)
		l.sidebarHeight = l.chatHeight

	case sidebarCollapsed:
		l.sidebarWidth = innerWidth - toggleColumnWidth
		l.chatWidth = innerWidth
		l.sidebarHeight = collapsedHeight(l.sidebarWidth)
		l.chatHeight = max(1, ls.height-l.sidebarHeight)

	case sidebarCollapsedNarrow:
		l.sidebarWidth = innerWidth
		l.chatWidth = innerWidth
		l.sidebarHeight = collapsedHeight(l.sidebarWidth)
		l.chatHeight = max(1, ls.height-l.sidebarHeight)
	}

	return l
}

func (ls *layoutState) chatOrigin(sl sidebarLayout) image.Point {
	chatY := 0
	if sl.mode != sidebarVertical && !sl.bandAtBottom && !ls.sidebarHidden() {
		chatY = sl.sidebarHeight
	}
	return image.Pt(styles.AppPadding+sl.chatStartX, chatY)
}

func (ls *layoutState) hasSize() bool {
	return ls.width > 0 && ls.height > 0
}

// SidebarSettings holds the sidebar display settings that should persist across session changes.
type SidebarSettings struct {
	Collapsed      bool
	PreferredWidth int
}

type scrollbarPointer interface {
	SetScrollbarPointer(x, y int) tea.Cmd
	ClearScrollbarPointer()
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

// computeSidebarLayout calculates the layout based on current state.
func (p *chatPage) computeSidebarLayout() sidebarLayout {
	if p.layout.sidebarHidden() {
		return p.layout.compute(false, 0, false, 0, nil, nil)
	}
	return p.layout.compute(
		p.sidebar.IsCollapsed(),
		p.sidebar.GetPreferredWidth(),
		p.sidebarResize.isDragging(),
		p.sidebarResize.width,
		p.sidebar.ClampWidth,
		p.sidebar.CollapsedHeight,
	)
}

// relayoutIfNeeded reapplies the current geometry when the computed layout no
// longer matches the one last pushed to child components.
func (p *chatPage) relayoutIfNeeded() tea.Cmd {
	if !p.layout.hasSize() {
		return nil
	}
	if p.computeSidebarLayout() == p.layout.applied {
		return nil
	}
	return p.SetSize(p.layout.width, p.layout.height)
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
	if messagesView != "" {
		return messagesView
	}
	return p.banner.render(sl)
}

// View renders the chat page (messages + sidebar only, no editor or resize handle)
func (p *chatPage) View() string {
	sl := p.computeSidebarLayout()

	messagesView := p.messagesView(sl)

	var bodyContent string

	switch sl.mode {
	case sidebarVertical:
		if p.sidebarResize.clippedColumns() > 0 {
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
		case p.layout.leanMode:
			// Lean mode: no sidebar header, no fixed height
			bodyContent = styles.ChatStyle.
				Width(sl.innerWidth).
				Render(messagesView)
		case p.layout.hideSidebar:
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
	if !p.layout.leanMode {
		appStyle = appStyle.Height(p.layout.height)
	}
	return appStyle.Render(bodyContent)
}

func (p *chatPage) SetSize(width, height int) tea.Cmd {
	return p.setSize(width, height, false)
}

func (p *chatPage) SetScrollbarPointer(x, y int) tea.Cmd {
	var cmds []tea.Cmd
	if owner, ok := p.messages.(scrollbarPointer); ok && !p.sidebarResize.isDragging() {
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
	p.layout.width = width
	p.layout.height = height

	var cmds []tea.Cmd

	// Compute layout once and use it for all sizing
	sl := p.computeSidebarLayout()
	old := p.layout.applied
	if sl != old {
		p.banner.reset()
	}
	if !fromSidebarDrag && sl != old && (sl.mode != sidebarVertical || sl.chatHeight != old.chatHeight ||
		p.sidebarResize.isDragging() || (sl.sidebarOnLeft == old.sidebarOnLeft && sl.handleX != old.handleX)) {
		p.sidebarResize.reset()
		sl = p.computeSidebarLayout()
	}
	p.layout.applied = sl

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

	if !p.sidebarResize.isDragging() {
		cmds = append(cmds, p.messages.SetSize(sl.chatWidth, sl.chatHeight))
	}
	p.banner.cancelIfHidden(sl, p.messagesViewEmpty)

	return tea.Batch(cmds...)
}

// GetSize returns the current dimensions
func (p *chatPage) GetSize() (width, height int) {
	return p.layout.width, p.layout.height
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
	p.layout.settings = settings
	p.sidebar.SetSectionVisibility(sectionVisibility(settings))
	p.sidebar.SetSectionGap(settings.SectionSpacing.BlankLines())
	p.sidebar.SetAgentInfoMode(agentInfoMode(settings.SidebarInfoMode))
	p.sidebar.SetActiveAgentsOnly(settings.ActiveAgentsOnly)
	if !p.layout.hasSize() {
		return nil
	}
	return p.SetSize(p.layout.width, p.layout.height)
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
