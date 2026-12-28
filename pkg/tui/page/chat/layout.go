package chat

import (
	tea "charm.land/bubbletea/v2"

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

// SidebarSettings holds the sidebar display settings that should persist across session changes.
type SidebarSettings struct {
	Collapsed      bool
	PreferredWidth int
}

// sidebarMetrics is the subset of sidebar.Model needed to compute layout geometry.
type sidebarMetrics interface {
	IsCollapsed() bool
	GetPreferredWidth() int
	ClampWidth(width, windowInnerWidth int) int
	CollapsedHeight(contentWidth int) int
}

// layoutState tracks viewport dimensions, layout flags and settings, and the
// geometry last pushed to child components. Its zero value is ready for use.
type layoutState struct {
	width       int
	height      int
	leanMode    bool
	hideSidebar bool
	settings    msgtypes.LayoutSettings
	// applied is the layout geometry last pushed to child components by
	// setSize. Update compares it against the live layout to catch silent
	// shifts (e.g. the collapsed sidebar band growing when async startup info
	// arrives) that would otherwise leave mouse hit-testing offset.
	applied sidebarLayout
}

func (l *layoutState) sidebarHidden() bool {
	return l.leanMode || l.hideSidebar
}

func (l *layoutState) hasSize() bool {
	return l.width > 0 && l.height > 0
}

func (l *layoutState) size() (int, int) {
	return l.width, l.height
}

func (l *layoutState) compute(sb sidebarMetrics, previewWidth func(int) int) sidebarLayout {
	innerWidth := l.width - appPaddingHorizontal

	// No sidebar at all (lean mode or hideSidebar): chat fills the area.
	if l.sidebarHidden() {
		return sidebarLayout{
			mode:       sidebarCollapsedNarrow,
			innerWidth: innerWidth,
			chatWidth:  innerWidth,
			chatHeight: max(1, l.height),
		}
	}

	position := l.settings.SidebarPosition
	sideBySide := position == msgtypes.SidebarLeft || position == "" || position == msgtypes.SidebarRight

	var mode sidebarLayoutMode
	switch {
	case sideBySide && l.width >= minWindowWidth && !sb.IsCollapsed():
		mode = sidebarVertical
	case sideBySide && l.width >= minWindowWidth:
		mode = sidebarCollapsed
	default:
		mode = sidebarCollapsedNarrow
	}

	sl := sidebarLayout{
		mode:          mode,
		innerWidth:    innerWidth,
		sidebarOnLeft: position == msgtypes.SidebarLeft,
		bandAtBottom:  position == msgtypes.SidebarBottom,
	}

	switch mode {
	case sidebarVertical:
		width := sb.GetPreferredWidth()
		if previewWidth != nil {
			width = previewWidth(width)
		}
		sl.sidebarWidth = sb.ClampWidth(width, innerWidth)
		sl.chatWidth = max(1, innerWidth-sl.sidebarWidth)
		sl.handleX = sl.dividerX(sl.sidebarWidth)
		if sl.sidebarOnLeft {
			sl.sidebarStartX = 0
			sl.chatStartX = sl.sidebarWidth
		} else {
			sl.sidebarStartX = sl.chatWidth + toggleColumnWidth
		}
		sl.chatHeight = max(1, l.height)
		sl.sidebarHeight = sl.chatHeight

	case sidebarCollapsed:
		sl.sidebarWidth = innerWidth - toggleColumnWidth
		sl.chatWidth = innerWidth
		sl.sidebarHeight = sb.CollapsedHeight(sl.sidebarWidth)
		sl.chatHeight = max(1, l.height-sl.sidebarHeight)

	case sidebarCollapsedNarrow:
		sl.sidebarWidth = innerWidth
		sl.chatWidth = innerWidth
		sl.sidebarHeight = sb.CollapsedHeight(sl.sidebarWidth)
		sl.chatHeight = max(1, l.height-sl.sidebarHeight)
	}

	return sl
}

func (l *layoutState) needsRelayout(sb sidebarMetrics, previewWidth func(int) int) bool {
	if !l.hasSize() {
		return false
	}
	return l.compute(sb, previewWidth) != l.applied
}

func (l *layoutState) shouldResetResize(next sidebarLayout, fromSidebarDrag, dragging bool) bool {
	if fromSidebarDrag || next == l.applied {
		return false
	}
	return next.mode != sidebarVertical || next.chatHeight != l.applied.chatHeight ||
		dragging || (next.sidebarOnLeft == l.applied.sidebarOnLeft && next.handleX != l.applied.handleX)
}

func (l *layoutState) applySettings(settings msgtypes.LayoutSettings, sb sidebar.Model) {
	l.settings = settings
	if sb == nil {
		return
	}
	sb.SetSectionVisibility(sectionVisibility(settings))
	sb.SetSectionGap(settings.SectionSpacing.BlankLines())
	sb.SetAgentInfoMode(agentInfoMode(settings.SidebarInfoMode))
	sb.SetActiveAgentsOnly(settings.ActiveAgentsOnly)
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

// sidebarHidden reports whether the sidebar should be omitted entirely from
// layout and rendering (lean mode or explicit --sidebar=false).
func (p *chatPage) sidebarHidden() bool {
	return p.layout.sidebarHidden()
}

// computeSidebarLayout calculates the layout based on current state.
func (p *chatPage) computeSidebarLayout() sidebarLayout {
	return p.layout.compute(p.sidebar, p.sidebarResize.previewWidth)
}

// relayoutIfNeeded reapplies the current geometry when the computed layout no
// longer matches the one last pushed to child components.
func (p *chatPage) relayoutIfNeeded() tea.Cmd {
	if !p.layout.needsRelayout(p.sidebar, p.sidebarResize.previewWidth) {
		return nil
	}
	return p.SetSize(p.layout.width, p.layout.height)
}

func (p *chatPage) SetSize(width, height int) tea.Cmd {
	return p.setSize(width, height, false)
}

func (p *chatPage) setSize(width, height int, fromSidebarDrag bool) tea.Cmd {
	p.layout.width = width
	p.layout.height = height

	var cmds []tea.Cmd

	// Compute layout once and use it for all sizing
	sl := p.computeSidebarLayout()
	if sl != p.layout.applied {
		ResetBanner(p)
	}
	if p.layout.shouldResetResize(sl, fromSidebarDrag, p.sidebarResize.isDragging()) {
		p.sidebarResize.cancel()
		p.sidebarResize.resetGrip()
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
	if (p.bannerTransition.Running() || p.bannerFlock.Displaced()) && !p.bannerVisible(sl) {
		p.cancelBanner()
	}

	return tea.Batch(cmds...)
}

// GetSize returns the current dimensions
func (p *chatPage) GetSize() (width, height int) {
	return p.layout.size()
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
	p.layout.applySettings(settings, p.sidebar)
	if !p.layout.hasSize() {
		return nil
	}
	return p.SetSize(p.layout.width, p.layout.height)
}
