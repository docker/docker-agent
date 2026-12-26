package messages

import (
	"sort"
	"strings"
	"sync/atomic"

	"github.com/charmbracelet/x/ansi"

	"github.com/docker/docker-agent/pkg/tui/styles"
	"github.com/docker/docker-agent/pkg/tui/types"
)

const (
	stickyMarker   = " ↑ "
	stickyEllipsis = "…"
)

var stickyUserMessageDisabled atomic.Bool

// SetStickyUserMessageEnabled controls the pinned user-message header for
// existing and future message lists.
func SetStickyUserMessageEnabled(enabled bool) { stickyUserMessageDisabled.Store(!enabled) }

// stickyUserMessageRow returns the floating header row for the user message
// that started the turn on screen, or "" when none should be shown. The row
// is exactly contentWidth columns wide.
func (m *model) stickyUserMessageRow(startLine int) string {
	idx := m.stickyUserMessageIndex(startLine)
	if idx < 0 {
		return ""
	}
	text := firstNonEmptyLine(m.messages[idx].Content)
	if text == "" {
		return ""
	}

	width := m.contentWidth()
	markerWidth := ansi.StringWidth(stickyMarker)
	if width <= markerWidth+1 {
		return ""
	}
	text = ansi.Truncate(text, width-markerWidth, stickyEllipsis)
	padding := strings.Repeat(" ", max(0, width-markerWidth-ansi.StringWidth(text)))
	return styles.StickyUserMessageMarkerStyle.Render(stickyMarker) +
		styles.StickyUserMessageStyle.Render(text+padding)
}

// stickyUserMessageIndex returns the last user message that has fully
// scrolled above startLine, or -1. It yields to the next user message once
// that one reaches the top, so two headers never compete for the same row.
func (m *model) stickyUserMessageIndex(startLine int) int {
	if stickyUserMessageDisabled.Load() || startLine <= 0 || m.height < 2 {
		return -1
	}
	if len(m.render.lineOffsets) == 0 || len(m.messages) != len(m.render.lineOffsets) {
		return -1
	}
	// Keep the Work disclosure visible and clickable when it occupies the top row.
	if _, _, rows := m.stickyWorkAtOffset(startLine); rows.inset > 0 {
		return -1
	}
	if item, ok := m.compactWorkRangeAt(startLine); ok && item.start == startLine {
		return -1
	}
	offsets := m.displayOffsets()
	firstBelow := sort.SearchInts(offsets, startLine)

	idx := -1
	for pos := firstBelow - 1; pos >= 0; pos-- {
		i := m.displaySource(pos)
		if m.messages[i].Type == types.MessageTypeUser {
			idx = i
			break
		}
	}
	if idx < 0 || m.compactWorkSourceEnd(idx) > startLine {
		return -1
	}

	for pos := firstBelow; pos < len(m.messages); pos++ {
		i := m.displaySource(pos)
		if m.messages[i].Type == types.MessageTypeUser {
			if m.render.lineOffsets[i] <= startLine+1 {
				return -1
			}
			break
		}
	}
	return idx
}

func firstNonEmptyLine(s string) string {
	for line := range strings.SplitSeq(s, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			return line
		}
	}
	return ""
}

// jumpToStickyUserMessage scrolls the pinned user message into view when the
// click lands on the pinned row, reporting whether the click was consumed.
func (m *model) jumpToStickyUserMessage(x, y int) bool {
	if y != m.yPos || x < m.xPos || x >= m.xPos+m.contentWidth() {
		return false
	}
	idx := m.stickyUserMessageIndex(m.viewport.scrollOffset)
	if idx < 0 || m.stickyUserMessageRow(m.viewport.scrollOffset) == "" {
		return false
	}
	m.viewport.userHasScrolled = true
	m.viewport.slack.clear()
	m.setScrollOffset(m.render.lineOffsets[idx])
	return true
}
