package messages

import (
	"strings"

	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/docker/docker-agent/pkg/tui/components/markdown"
	"github.com/docker/docker-agent/pkg/tui/components/message"
	"github.com/docker/docker-agent/pkg/tui/core"
	"github.com/docker/docker-agent/pkg/tui/core/layout"
	"github.com/docker/docker-agent/pkg/tui/messages"
	"github.com/docker/docker-agent/pkg/tui/types"
)

func (m *model) handleMouseClick(msg tea.MouseClickMsg) (model layout.Model, cmd tea.Cmd) {
	if msg.Button != tea.MouseLeft {
		return m, nil
	}

	var materializeCmd tea.Cmd
	defer func() { cmd = tea.Batch(materializeCmd, cmd) }()
	// Scrollbar hit-testing and thumb geometry must use the exact tail height.
	// Checking the column first avoids materializing for ordinary transcript
	// clicks that cannot reach the stale final item.
	if msg.X == m.scrollview.ScrollbarX() && msg.Y >= m.yPos && msg.Y < m.yPos+m.height {
		materializeCmd = m.materializeDeferredTailForInteraction()
	}
	if m.isMouseOnScrollbar(msg.X, msg.Y) {
		return m.handleScrollviewUpdate(msg)
	}

	m.updateScrollState()
	if m.jumpToStickyUserMessage(msg.X, msg.Y) {
		return m, nil
	}

	line, col := m.mouseToLineCol(msg.X, msg.Y)
	if line < 0 {
		if _, block, ok := m.stickyWorkAt(msg.X, msg.Y); ok {
			cmd := m.activateStickyWork(block)
			return m, cmd
		}
		return m, nil
	}

	row, inWork := m.compactWorkRowAt(line)
	if inWork {
		// A scrollable Work child takes the press before text selection.
		if handled, bodyCmd := row.block.MouseAt(row.local, col, msg); handled {
			if row.block.IsBodyDragging() {
				m.work.drag = row.block
			}
			m.renderDirty = true
			m.invalidateView()
			return m, bodyCmd
		}
		if cmd, handled := m.handleCompactWorkClick(row, col); handled {
			return m, cmd
		}
	}

	msgIdx, localLine, interactionCmd := m.globalLineToMessageLine(line)
	materializeCmd = tea.Batch(materializeCmd, interactionCmd)
	// Work clicks have already been routed to their owning block or child.
	if msgIdx >= 0 && !inWork {
		// Check for toggleable blocks (e.g. reasoning block, collapsed long messages)
		if t, ok := m.views[msgIdx].(toggleableView); ok {
			if t.IsToggleLine(localLine) {
				t.Toggle()
				m.slack.reset()
				m.invalidateItem(msgIdx)
				return m, nil
			}
		}

		if m.isEditLabelClick(msgIdx, localLine, col) {
			msg := m.messages[msgIdx]
			return m, core.CmdHandler(messages.EditUserMessageMsg{
				MsgIndex:        msgIdx,
				SessionPosition: *msg.SessionPosition,
				OriginalContent: msg.Content,
			})
		}

		if content, ok := m.codeBlockAt(msgIdx, localLine, col); ok {
			return m, tea.Batch(copyTextToClipboardSilent(content), m.flashCopiedLabel(msgIdx, localLine, true))
		}

		if m.isCopyLabelClick(msgIdx, localLine, col) {
			cmd := m.copyMessageToClipboard(msgIdx)
			if cmd == nil {
				return m, nil
			}
			return m, tea.Batch(cmd, m.flashCopiedLabel(msgIdx, localLine, false))
		}

		if m.isRetryLabelClick(msgIdx, localLine, col) {
			return m, core.CmdHandler(messages.RetryMsg{})
		}
	}

	if url := m.urlAt(line, col); url != "" {
		return m, core.CmdHandler(messages.OpenURLMsg{URL: url})
	}

	clickCount := m.selection.detectClickType(line, col)

	switch clickCount {
	case 3: // Triple-click: select line, drag extends it, copy on release/debounce
		if m.selectLineAt(line) {
			m.selection.mouseButtonDown = true
			m.selection.mouseY = msg.Y
			m.selection.anchorTo()
			cmd := m.scheduleDebouncedCopy()
			return m, cmd
		}
		// Blank line: fall back to a plain drag selection.
		m.selection.start(line, col)
		m.selection.mouseY = msg.Y
		return m, nil
	case 2: // Double-click: select word, drag extends it, copy on release/debounce
		if m.selectWordAt(line, col) {
			// Keep tracking the button so a double-click drag extends the
			// selection word-anchored instead of being ignored.
			m.selection.mouseButtonDown = true
			m.selection.mouseY = msg.Y
			m.selection.anchorTo()
			cmd := m.scheduleDebouncedCopy()
			return m, cmd
		}
		// Blank line: fall back to a plain drag selection.
		m.selection.start(line, col)
		m.selection.mouseY = msg.Y
		return m, nil
	default: // Single click: start drag selection
		m.selection.start(line, col)
		m.selection.mouseY = msg.Y
		return m, nil
	}
}

// globalLineToMessageLine maps a global line index to (message index, local line within message).
// Returns (-1, -1) if the line doesn't correspond to any message.
func (m *model) globalLineToMessageLine(globalLine int) (msgIdx, localLine int, cmd tea.Cmd) {
	cmd = m.materializeDeferredTailForRange(globalLine, globalLine+1)
	msgIdx, localLine = m.globalLineToMessageLineCached(globalLine)
	return msgIdx, localLine, cmd
}

// globalLineToMessageLineCached maps against the currently owned transcript
// geometry without reconciling a deferred streaming tail. Pointer hover is a
// visual-only operation: it may restyle an already materialized line, but it
// must not make offscreen content become geometry.
func (m *model) globalLineToMessageLineCached(globalLine int) (msgIdx, localLine int) {
	m.updateScrollState()

	if len(m.lineOffsets) == 0 || globalLine < 0 || globalLine >= m.totalHeight {
		return -1, -1
	}

	position := m.offsetUpperBound(globalLine) - 1
	if position < 0 {
		return -1, -1
	}
	i := m.displaySource(position)
	if m.hiddenWorkSource(i) {
		return -1, -1
	}
	start := m.lineOffsets[i]
	end := m.totalHeight
	if m.work.enabled {
		end = m.work.ends[i]
		if _, grouped := m.compactWorkAnchor(i); grouped {
			if row, ok := m.compactWorkRowAt(globalLine); ok && row.source >= 0 {
				return row.source, row.childLocal
			}
			return -1, -1
		}
	} else {
		if next := m.nextOrdinarySource(i); next < len(m.lineOffsets) {
			end = m.lineOffsets[next]
		}
		if m.needsSeparator(i) && end > start && end <= len(m.renderedLines) && m.renderedLines[end-1] == "" {
			end--
		}
	}
	local := globalLine - start
	if local >= 0 && globalLine < end {
		return i, local
	}

	// globalLine falls in a separator gap between messages
	return -1, -1
}

func (m *model) handleMouseMotion(msg tea.MouseMotionMsg) (layout.Model, tea.Cmd) {
	if m.work.drag != nil {
		if handled, cmd := m.routeCompactWorkDrag(msg); handled {
			return m, cmd
		}
	}
	if m.scrollview.IsDragging() {
		materializeCmd := m.materializeDeferredTailForInteraction()
		model, cmd := m.handleScrollviewUpdate(msg)
		return model, tea.Batch(materializeCmd, cmd)
	}

	if m.selection.mouseButtonDown && m.selection.active {
		line, col := m.selectionMouseToLineCol(msg.X, msg.Y)
		// Any real movement turns a multi-click into a drag: the copy now
		// belongs to the release handler, not the debounced word copy.
		if line != m.selection.lastClickLine || col != m.selection.lastClickCol {
			m.selection.dragged = true
			m.selection.pendingCopyID++
		}
		m.selection.update(line, col)
		m.selection.mouseY = msg.Y
		cmd := m.autoScroll()
		return m, cmd
	}

	// Track hovered message for showing the action labels (copy, edit)
	line, col := m.mouseToLineCol(msg.X, msg.Y)
	row, inWork := m.compactWorkRowAt(line)
	if anchor, block, ok := m.stickyWorkAt(msg.X, msg.Y); ok {
		row, inWork = compactWorkRow{block: block, anchor: anchor, source: -1}, true
		col = msg.X - m.xPos
	}
	newHovered := -1
	if msgIdx, _ := m.globalLineToMessageLineCached(line); !inWork && msgIdx >= 0 && msgIdx < len(m.messages) {
		switch m.messages[msgIdx].Type {
		case types.MessageTypeAssistant, types.MessageTypeUser:
			newHovered = msgIdx
		}
	}
	if newHovered != m.hoveredMessageIndex {
		oldHovered := m.hoveredMessageIndex
		m.hoveredMessageIndex = newHovered
		m.refreshHoverItems(oldHovered, newHovered)
		line, col = m.mouseToLineCol(msg.X, msg.Y)
		m.visualGeneration++
	}

	var hoverCmd tea.Cmd
	if m.work.enabled {
		hoverCmd = m.updateCompactWorkHover(row, col)
	}
	m.updateHoveredURL(line, col)
	return m, hoverCmd
}

func (m *model) handleMouseRelease(msg tea.MouseReleaseMsg) (model layout.Model, cmd tea.Cmd) {
	if m.work.drag != nil {
		if handled, cmd := m.routeCompactWorkDrag(msg); handled {
			return m, cmd
		}
	}
	// Unrelated releases must not restore scroll state from a deferred frame.
	if m.scrollview.IsDragging() {
		_, scrollbarCmd := m.handleScrollviewUpdate(msg)
		defer func() { cmd = tea.Batch(scrollbarCmd, cmd) }()
	}

	if msg.Button == tea.MouseLeft && m.selection.mouseButtonDown {
		if m.selection.active {
			line, col := m.selectionMouseToLineCol(msg.X, msg.Y)

			// If the mouse didn't move since the press, this wasn't a drag.
			if !m.selection.dragged && line == m.selection.lastClickLine && col == m.selection.lastClickCol {
				if m.selection.hasRange() {
					// Word/line selection from a multi-click: keep it, the
					// debounced copy fires.
					m.selection.end()
					return m, nil
				}
				// Plain click — open URL if any
				m.selection.clear()
				if url := m.urlAt(line, col); url != "" {
					return m, core.CmdHandler(messages.OpenURLMsg{URL: url})
				}
				return m, nil
			}

			m.selection.update(line, col)
			m.selection.end()
			m.selection.pendingCopyID++ // The drag copy supersedes any pending word copy
			// A completed drag is not part of a multi-click sequence: the next
			// press must start a fresh selection, not a word/line selection.
			m.selection.resetClickTracking()
			cmd := m.copySelectionToClipboard()
			return m, cmd
		}
		m.selection.end()
	}
	return m, nil
}

var messageKeys = struct {
	Escape, Up, Down, Copy, Edit, ToggleWork, PageUp, PageDown, Home, End key.Binding
}{
	key.NewBinding(key.WithKeys("esc")),
	key.NewBinding(key.WithKeys("up", "k")),
	key.NewBinding(key.WithKeys("down", "j")),
	key.NewBinding(key.WithKeys("c")),
	key.NewBinding(key.WithKeys("e")),
	key.NewBinding(key.WithKeys("enter"), key.WithHelp("enter", "toggle selected Work")),
	key.NewBinding(key.WithKeys("pgup")),
	key.NewBinding(key.WithKeys("pgdown")),
	key.NewBinding(key.WithKeys("home", "g")),
	key.NewBinding(key.WithKeys("end", "G")),
}

func (m *model) handleKeyPress(msg tea.KeyPressMsg) (layout.Model, tea.Cmd) {
	// Handle inline editing keys first
	if m.inlineEdit.active() {
		action, cmd := m.inlineEdit.updateKey(msg)
		switch action {
		case inlineEditKeyCommit:
			cmd = m.commitInlineEdit()
			return m, cmd
		case inlineEditKeyCancel:
			cmd = m.CancelInlineEdit()
			return m, cmd
		default:
			m.invalidateItem(m.inlineEdit.msgIndex)
			m.renderDirty = true
			return m, cmd
		}
	}

	switch {
	case key.Matches(msg, messageKeys.Escape):
		m.clearSelection()
		return m, nil
	case key.Matches(msg, messageKeys.Up):
		if m.focused {
			cmd := m.selectPreviousMessage()
			return m, cmd
		} else {
			m.scrollUp()
		}
		return m, nil
	case key.Matches(msg, messageKeys.Down):
		if m.focused {
			cmd := m.selectNextMessage()
			return m, cmd
		} else {
			cmd := m.scrollDown()
			return m, cmd
		}
	case key.Matches(msg, messageKeys.Copy):
		if m.focused && m.selectedMessageIndex >= 0 {
			cmd := m.copySelectedMessageToClipboard()
			return m, cmd
		}
		return m, nil
	case key.Matches(msg, messageKeys.Edit):
		if m.focused && m.selectedMessageIndex >= 0 {
			msg := m.messages[m.selectedMessageIndex]
			if msg.Type == types.MessageTypeUser && msg.SessionPosition != nil {
				return m, func() tea.Msg {
					return messages.EditUserMessageMsg{
						MsgIndex:        m.selectedMessageIndex,
						SessionPosition: *msg.SessionPosition,
						OriginalContent: msg.Content,
					}
				}
			}
		}
		return m, nil
	case key.Matches(msg, messageKeys.ToggleWork):
		if m.focused && m.work.enabled {
			m.updateScrollState()
			if owner, grouped := m.compactWorkAnchor(m.selectedMessageIndex); grouped {
				// Keep the focused header in view as the body reveals, rather
				// than following the tail below it.
				m.userHasScrolled = true
				m.scrollToSelectedMessage()
				cmd := m.handleCompactWorkToggle(m.work.blocks[owner])
				return m, cmd
			}
		}
		return m, nil
	case key.Matches(msg, messageKeys.PageUp):
		m.scrollPageUp()
		return m, nil
	case key.Matches(msg, messageKeys.PageDown):
		cmd := m.scrollPageDown()
		return m, cmd
	case key.Matches(msg, messageKeys.Home):
		m.scrollToTop()
		return m, nil
	case key.Matches(msg, messageKeys.End):
		cmd := m.scrollToBottom()
		return m, cmd
	}
	return m, nil
}

// labelHit reports whether a click at (localLine, col) lands on the given
// label within the rendered lines of message msgIdx. It matches the label
// text in the ANSI-stripped rendered line, so callers must gate on the state
// that makes the label visible (hover, selection, message type).
func (m *model) labelHit(msgIdx, localLine, col int, label string) bool {
	if msgIdx < 0 || msgIdx >= len(m.messages) || msgIdx >= len(m.views) {
		return false
	}

	item := m.renderItem(msgIdx, m.views[msgIdx])
	var lines []string
	if item.segments != nil {
		lines = append(lines, item.segments.Header...)
		lines = append(lines, item.segments.Stable...)
		lines = append(lines, item.segments.Tail...)
	} else {
		lines = item.lines
	}
	if localLine < 0 || localLine >= len(lines) {
		return false
	}

	plainLine := ansi.Strip(lines[localLine])
	before, _, ok := strings.Cut(plainLine, label)
	if !ok {
		return false
	}

	labelStart := ansi.StringWidth(before)
	return col >= labelStart && col < labelStart+ansi.StringWidth(label)
}

// isActionRowVisible reports whether the hover-action labels (edit, copy)
// are currently rendered for the message: under the mouse, or keyboard-selected.
func (m *model) isActionRowVisible(msgIdx int) bool {
	return msgIdx == m.hoveredMessageIndex || (m.focused && msgIdx == m.selectedMessageIndex)
}

// isEditLabelClick checks if the click is on the edit label of a user message.
// The label lives on the action row — the first line of the user bubble — so
// the hit test is pinned to localLine 0: message content that happens to
// contain the label text can never become a click target.
func (m *model) isEditLabelClick(msgIdx, localLine, col int) bool {
	if msgIdx < 0 || msgIdx >= len(m.messages) {
		return false
	}
	msg := m.messages[msgIdx]
	if msg.Type != types.MessageTypeUser || msg.SessionPosition == nil {
		return false
	}
	if localLine != 0 || !m.isActionRowVisible(msgIdx) {
		return false
	}
	return m.labelHit(msgIdx, localLine, col, types.UserMessageEditLabel)
}

// codeBlockAt returns the raw code of the fenced code block whose copy label
// is at the given click position, if any.
func (m *model) codeBlockAt(msgIdx, localLine, col int) (string, bool) {
	if msgIdx < 0 || msgIdx >= len(m.messages) {
		return "", false
	}
	if msgIdx >= len(m.views) {
		return "", false
	}
	mv, ok := m.views[msgIdx].(message.Model)
	if !ok {
		return "", false
	}
	if len(mv.CodeBlocks()) == 0 {
		return "", false
	}
	item := m.renderItem(msgIdx, m.views[msgIdx])
	lines := m.renderedItemLines(item)
	if localLine < 0 || localLine >= len(lines) {
		return "", false
	}
	return codeBlockCopyAt(mv.CodeBlocks(), localLine, col, lines[localLine])
}

func codeBlockCopyAt(blocks []markdown.CodeBlock, localLine, col int, renderedLine string) (string, bool) {
	for _, block := range blocks {
		if block.Line != localLine {
			continue
		}
		before, _, found := strings.Cut(ansi.Strip(renderedLine), markdown.CodeBlockCopyIcon)
		start := ansi.StringWidth(before)
		if found && col >= start && col < start+ansi.StringWidth(markdown.CodeBlockCopyIcon) {
			return block.Content, true
		}
		break
	}
	return "", false
}

// isCopyLabelClick checks if the click is on the copy label of a message.
func (m *model) isCopyLabelClick(msgIdx, localLine, col int) bool {
	if msgIdx < 0 || msgIdx >= len(m.messages) {
		return false
	}
	if !m.isActionRowVisible(msgIdx) {
		return false
	}
	switch m.messages[msgIdx].Type {
	case types.MessageTypeUser:
		// The action row is the first line of the user bubble; pinning the
		// hit test there rules out collisions with message content.
		if localLine != 0 {
			return false
		}
	case types.MessageTypeAssistant:
	default:
		return false
	}
	return m.labelHit(msgIdx, localLine, col, types.MessageCopyLabel)
}

// isRetryLabelClick checks if the click is on the retry label of an error message.
func (m *model) isRetryLabelClick(msgIdx, localLine, col int) bool {
	if msgIdx < 0 || msgIdx >= len(m.messages) || m.messages[msgIdx].Type != types.MessageTypeError {
		return false
	}
	return m.labelHit(msgIdx, localLine, col, types.ErrorRetryLabel)
}

// copyMessageToClipboard copies the content of a specific message to clipboard.
// Silent: the caller flashes an inline "copied" confirmation on the clicked label.
func (m *model) copyMessageToClipboard(msgIdx int) tea.Cmd {
	if msgIdx < 0 || msgIdx >= len(m.messages) {
		return nil
	}
	content := m.messages[msgIdx].Content
	if content == "" {
		return nil
	}
	return copyTextToClipboardSilent(content)
}

func (m *model) mouseToLineCol(x, y int) (line, col int) {
	m.updateScrollState()
	adjustedX := max(0, x-m.xPos)
	adjustedY := y - m.yPos
	inset := m.stickyWorkInset()
	if adjustedY >= 0 && adjustedY < inset && x >= m.xPos && x < m.xPos+m.contentWidth() {
		return -1, -1
	}
	line = m.scrollOffset + max(0, adjustedY-inset)
	if adjustedY >= inset && m.workPreviewGapReplyAt(line) >= 0 {
		return -1, -1
	}
	return line, adjustedX
}
