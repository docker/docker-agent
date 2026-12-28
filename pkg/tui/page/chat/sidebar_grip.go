package chat

import (
	"image"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/docker/docker-agent/pkg/tui/animation"
	"github.com/docker/docker-agent/pkg/tui/components/sidebar"
	"github.com/docker/docker-agent/pkg/tui/core"
	"github.com/docker/docker-agent/pkg/tui/internal/resizegrip"
	msgtypes "github.com/docker/docker-agent/pkg/tui/messages"
	"github.com/docker/docker-agent/pkg/tui/styles"
)

const (
	sidebarGripLength = 3
	// dragThreshold is columns of movement needed to distinguish click from drag
	dragThreshold = 3
)

// sidebarResize tracks sidebar resize-handle reveal and drag state.
// Its zero value is ready for use.
type sidebarResize struct {
	grip       resizegrip.Reveal
	dragging   bool
	startX     int
	width      int
	startWidth int
	moved      bool
}

func newSidebarResize(ar *animation.Runtime) sidebarResize {
	return sidebarResize{grip: resizegrip.NewReveal(ar)}
}

func (r *sidebarResize) isDragging() bool { return r.dragging }

func (r *sidebarResize) generation() uint64 { return r.grip.Generation() }

func (r *sidebarResize) tick(msg animation.TickMsg) { r.grip.Tick(msg) }

func (r *sidebarResize) setGrip(edge, direct bool) tea.Cmd {
	return r.grip.Set(edge, direct, false)
}

func (r *sidebarResize) resetGrip() { r.grip.Reset() }

func (r *sidebarResize) renderOnSeparator(opacity float64) (string, string) {
	return r.grip.RenderOnSeparator(opacity)
}

func (r *sidebarResize) start(x, currentWidth int) {
	r.dragging = true
	r.startX = x
	r.startWidth = currentWidth
	r.width = currentWidth
	r.moved = false
}

func (r *sidebarResize) cancel() bool {
	if !r.dragging {
		return false
	}
	r.dragging = false
	return true
}

func (r *sidebarResize) clippedChatColumns() int {
	if !r.dragging {
		return 0
	}
	return max(0, r.width-r.startWidth)
}

func (r *sidebarResize) previewWidth(preferred int) int {
	if r.dragging {
		return r.width
	}
	return preferred
}

func (r *sidebarResize) dropWidth(x int, sl sidebarLayout, clamp func(width, innerWidth int) int) int {
	delta := x - r.startX
	if !r.moved && max(delta, -delta) < dragThreshold {
		return r.startWidth
	}
	if !sl.sidebarOnLeft {
		delta = -delta
	}
	width := r.startWidth + delta
	if width < sidebar.MinWidth {
		return 0
	}
	return clamp(width, sl.innerWidth)
}

func (r *sidebarResize) dragMotion(x int, sl sidebarLayout, clamp func(width, innerWidth int) int) bool {
	delta := x - r.startX
	r.moved = r.moved || max(delta, -delta) >= dragThreshold
	width := max(sidebar.MinWidth, r.dropWidth(x, sl, clamp))
	if width == r.width {
		return false
	}
	r.width = width
	return true
}

func (r *sidebarResize) finish(dropWidth int) bool {
	r.dragging = false
	return dropWidth != r.startWidth
}

// IsResizingSidebar reports whether the sidebar captured a resize press, so a
// motion and release over the bottom panel still go to the sidebar.
func IsResizingSidebar(page Page) bool {
	p, ok := page.(*chatPage)
	return ok && p.sidebarResize.isDragging()
}

// SidebarDragImageMask covers the part of the original transcript width clipped during a drag.
func SidebarDragImageMask(page Page) image.Rectangle {
	p, ok := page.(*chatPage)
	if !ok {
		return image.Rectangle{}
	}
	clipped := p.sidebarResize.clippedChatColumns()
	if clipped == 0 {
		return image.Rectangle{}
	}
	sl := p.layout.applied
	right := styles.AppPadding + sl.chatStartX + sl.chatWidth
	return image.Rect(right, 0, right+clipped, sl.chatHeight)
}

// ClearSidebarGripHover handles uncaptured motion outside chat.
func ClearSidebarGripHover(page Page) tea.Cmd {
	if p, ok := page.(*chatPage); ok {
		return p.setSidebarGrip(false, false)
	}
	return nil
}

// ResetSidebarGrip clears the visual state and capture when the page loses pointer access.
func ResetSidebarGrip(page Page) {
	if p, ok := page.(*chatPage); ok {
		CancelSidebarDrag(p)
		p.sidebarResize.resetGrip()
	}
}

func CancelSidebarDrag(page Page) tea.Cmd {
	if p, ok := page.(*chatPage); ok && p.sidebarResize.cancel() {
		return p.relayoutIfNeeded()
	}
	return nil
}

func (p *chatPage) startSidebarDrag(x int) {
	p.sidebarResize.start(x, p.layout.applied.sidebarWidth)
}

func (p *chatPage) sidebarDropWidth(x int, sl sidebarLayout) int {
	return p.sidebarResize.dropWidth(x, sl, p.sidebar.ClampWidth)
}

func (p *chatPage) finishSidebarDrag(width int) tea.Cmd {
	if !p.sidebarResize.finish(width) {
		return p.relayoutIfNeeded()
	}
	var toggle tea.Cmd
	p.sidebar.SetPreferredWidth(width)
	if width == 0 {
		p.sidebar.SetCollapsed(true)
		toggle = core.CmdHandler(msgtypes.ToggleSidebarMsg{})
	}
	return tea.Batch(p.SetSize(p.layout.width, p.layout.height), toggle)
}

func (p *chatPage) updateSidebarGrip(x, y int) tea.Cmd {
	sl := p.computeSidebarLayout()
	adjustedX := x - styles.AppPadding
	// Reveal one cell to either side, without taking pointer events from the
	// adjacent pane. Only the divider's painted segment gets direct hover.
	nearEdge := sl.mode == sidebarVertical && y >= 0 && y < sl.chatHeight &&
		adjustedX >= sl.handleX-1 && adjustedX <= sl.handleX+1
	start, end := sidebarGripRows(sl.chatHeight)
	onGrip := sl.isOnHandle(adjustedX) && y >= start && y < end
	return p.setSidebarGrip(nearEdge, onGrip)
}

func (p *chatPage) setSidebarGrip(edge, direct bool) tea.Cmd {
	return p.sidebarResize.setGrip(edge, direct)
}

func sidebarGripRows(height int) (start, end int) {
	// Keep row zero exclusively for the existing sidebar toggle.
	start, end = resizegrip.Segment(height-1, sidebarGripLength)
	return 1 + start, 1 + end
}

// renderSidebarHandle renders the toggle and compact grip in their shared
// column. Only the toggle glyph changes with the sidebar's position.
func (p *chatPage) renderSidebarHandle(height int) string {
	if height <= 0 {
		return ""
	}

	expandGlyph, collapseGlyph := "«", "»"
	if p.layout.settings.SidebarPosition == msgtypes.SidebarLeft {
		expandGlyph, collapseGlyph = "»", "«"
	}
	glyph := collapseGlyph
	if p.sidebar.IsCollapsed() {
		glyph = expandGlyph
	}

	start, end := sidebarGripRows(height)
	var opacity float64
	if !p.sidebarResize.isDragging() {
		if p.layout.settings.SidebarPosition == msgtypes.SidebarLeft {
			opacity = p.sidebar.ScrollbarOpacity()
		} else {
			opacity = p.messages.ScrollbarOpacity()
		}
	}
	rule, grip := p.sidebarResize.renderOnSeparator(opacity)
	rule = "\n" + rule
	return styles.MutedStyle.Render(glyph) + strings.Repeat(rule, start-1) +
		strings.Repeat("\n"+grip, end-start) +
		strings.Repeat(rule, height-end)
}
