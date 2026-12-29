package chat

import (
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	tuibanner "github.com/docker/docker-agent/pkg/tui/banner"
	"github.com/docker/docker-agent/pkg/tui/components/messages"
	"github.com/docker/docker-agent/pkg/tui/components/sidebar"
	"github.com/docker/docker-agent/pkg/tui/styles"
)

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
		if p.sidebarResize.clippedChatColumns() > 0 {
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

type scrollbarPointer interface {
	SetScrollbarPointer(x, y int) tea.Cmd
	ClearScrollbarPointer()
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
