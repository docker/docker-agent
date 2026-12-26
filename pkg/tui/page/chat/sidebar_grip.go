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
	// dragThreshold is columns of movement needed to distinguish click from drag
	dragThreshold     = 3
	sidebarGripLength = 3
)

// sidebarResize owns sidebar resize-handle drag state and hover-reveal animation.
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

func (r *sidebarResize) isDragging() bool {
	return r.dragging
}

func (r *sidebarResize) clippedColumns() int {
	if !r.dragging {
		return 0
	}
	return max(0, r.width-r.startWidth)
}

func (r *sidebarResize) dragImageMask(sl sidebarLayout) image.Rectangle {
	clipped := r.clippedColumns()
	if clipped == 0 {
		return image.Rectangle{}
	}
	right := styles.AppPadding + sl.chatStartX + sl.chatWidth
	return image.Rect(right, 0, right+clipped, sl.chatHeight)
}

func (r *sidebarResize) start(x, startWidth int) {
	r.dragging = true
	r.startX = x
	r.startWidth = startWidth
	r.width = startWidth
	r.moved = false
}

func (r *sidebarResize) cancel() bool {
	if !r.dragging {
		return false
	}
	r.dragging = false
	return true
}

func (r *sidebarResize) reset() {
	r.dragging = false
	r.grip.Reset()
}

func (r *sidebarResize) dropWidth(x int, sl sidebarLayout, clamp func(int, int) int) int {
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

// dragMotion updates the live drag preview width and reports whether it changed.
func (r *sidebarResize) dragMotion(x int, sl sidebarLayout, clamp func(int, int) int) bool {
	delta := x - r.startX
	r.moved = r.moved || max(delta, -delta) >= dragThreshold
	width := max(sidebar.MinWidth, r.dropWidth(x, sl, clamp))
	if width == r.width {
		return false
	}
	r.width = width
	return true
}

// finish ends the drag and returns the final sidebar width and whether it changed.
func (r *sidebarResize) finish(x int, sl sidebarLayout, clamp func(int, int) int) (width int, changed bool) {
	width = r.dropWidth(x, sl, clamp)
	r.dragging = false
	return width, width != r.startWidth
}

func (r *sidebarResize) updateHover(x, y int, sl sidebarLayout) tea.Cmd {
	adjustedX := x - styles.AppPadding
	// Reveal one cell to either side, without taking pointer events from the
	// adjacent pane. Only the divider's painted segment gets direct hover.
	nearEdge := sl.mode == sidebarVertical && y >= 0 && y < sl.chatHeight &&
		adjustedX >= sl.handleX-1 && adjustedX <= sl.handleX+1
	start, end := sidebarGripRows(sl.chatHeight)
	onGrip := sl.isOnHandle(adjustedX) && y >= start && y < end
	return r.setGrip(nearEdge, onGrip)
}

func (r *sidebarResize) setGrip(edge, direct bool) tea.Cmd {
	return r.grip.Set(edge, direct, false)
}

func (r *sidebarResize) tick(msg animation.TickMsg) {
	r.grip.Tick(msg)
}

func (r *sidebarResize) generation() uint64 {
	return r.grip.Generation()
}

// renderHandle renders the toggle and compact grip in their shared column.
// Only the toggle glyph changes with the sidebar's position.
func (r *sidebarResize) renderHandle(height int, onLeft, collapsed bool, scrollbarOpacity float64) string {
	if height <= 0 {
		return ""
	}

	expandGlyph, collapseGlyph := "«", "»"
	if onLeft {
		expandGlyph, collapseGlyph = "»", "«"
	}
	glyph := collapseGlyph
	if collapsed {
		glyph = expandGlyph
	}

	start, end := sidebarGripRows(height)
	var opacity float64
	if !r.dragging {
		opacity = scrollbarOpacity
	}
	rule, grip := r.grip.RenderOnSeparator(opacity)
	rule = "\n" + rule
	return styles.MutedStyle.Render(glyph) + strings.Repeat(rule, start-1) +
		strings.Repeat("\n"+grip, end-start) +
		strings.Repeat(rule, height-end)
}

func sidebarGripRows(height int) (start, end int) {
	// Keep row zero exclusively for the existing sidebar toggle.
	start, end = resizegrip.Segment(height-1, sidebarGripLength)
	return 1 + start, 1 + end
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
	return p.sidebarResize.dragImageMask(p.layout.applied)
}

// ClearSidebarGripHover handles uncaptured motion outside chat.
func ClearSidebarGripHover(page Page) tea.Cmd {
	if p, ok := page.(*chatPage); ok {
		return p.sidebarResize.setGrip(false, false)
	}
	return nil
}

// ResetSidebarGrip clears the visual state and capture when the page loses pointer access.
func ResetSidebarGrip(page Page) {
	if p, ok := page.(*chatPage); ok {
		CancelSidebarDrag(p)
		p.sidebarResize.grip.Reset()
	}
}

func CancelSidebarDrag(page Page) tea.Cmd {
	if p, ok := page.(*chatPage); ok && p.sidebarResize.cancel() {
		return p.relayoutIfNeeded()
	}
	return nil
}

func (p *chatPage) finishSidebarDrag(x int) tea.Cmd {
	width, changed := p.sidebarResize.finish(x, p.layout.applied, p.sidebar.ClampWidth)
	if !changed {
		return p.relayoutIfNeeded()
	}
	p.sidebar.SetPreferredWidth(width)
	var toggle tea.Cmd
	if width == 0 {
		p.sidebar.SetCollapsed(true)
		toggle = core.CmdHandler(msgtypes.ToggleSidebarMsg{})
	}
	return tea.Batch(p.SetSize(p.layout.width, p.layout.height), toggle)
}

func (p *chatPage) updateSidebarGrip(x, y int) tea.Cmd {
	return p.sidebarResize.updateHover(x, y, p.computeSidebarLayout())
}

func (p *chatPage) renderSidebarHandle(height int) string {
	onLeft := p.layout.settings.SidebarPosition == msgtypes.SidebarLeft
	var opacity float64
	if onLeft {
		opacity = p.sidebar.ScrollbarOpacity()
	} else {
		opacity = p.messages.ScrollbarOpacity()
	}
	return p.sidebarResize.renderHandle(height, onLeft, p.sidebar.IsCollapsed(), opacity)
}
