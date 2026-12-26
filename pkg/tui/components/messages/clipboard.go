package messages

import (
	"slices"
	"strings"
	"sync"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/atotto/clipboard"
	"github.com/charmbracelet/x/ansi"

	"github.com/docker/docker-agent/pkg/tui/components/markdown"
	"github.com/docker/docker-agent/pkg/tui/components/notification"
	"github.com/docker/docker-agent/pkg/tui/types"
)

var (
	clipboardMu    sync.RWMutex
	writeClipboard = clipboard.WriteAll
)

// SetClipboardWriterForTest replaces the system clipboard writer and returns a
// restore function. It is intended for black-box TUI tests that need to assert
// copy behavior without touching the developer or CI machine's real clipboard.
func SetClipboardWriterForTest(fn func(string) error) func() {
	clipboardMu.Lock()
	defer clipboardMu.Unlock()
	prev := writeClipboard
	if fn == nil {
		writeClipboard = clipboard.WriteAll
	} else {
		writeClipboard = fn
	}

	return func() {
		clipboardMu.Lock()
		defer clipboardMu.Unlock()
		writeClipboard = prev
	}
}

func clipboardWriter() func(string) error {
	clipboardMu.RLock()
	defer clipboardMu.RUnlock()
	return writeClipboard
}

// boxDrawingChars contains Unicode box-drawing characters used by lipgloss borders.
// These need to be stripped when copying text to clipboard.
var boxDrawingChars = map[rune]bool{
	// Thick border characters
	'┃': true, '━': true, '┏': true, '┓': true, '┗': true, '┛': true,
	// Normal border characters
	'│': true, '─': true, '┌': true, '┐': true, '└': true, '┘': true,
	// Double border characters
	'║': true, '═': true, '╔': true, '╗': true, '╚': true, '╝': true,
	// Rounded border characters
	'╭': true, '╮': true, '╯': true, '╰': true,
	// Block border characters
	'█': true, '▀': true, '▄': true,
	// Additional box-drawing characters that might appear
	'┣': true, '┫': true, '┳': true, '┻': true, '╋': true,
	'├': true, '┤': true, '┬': true, '┴': true, '┼': true,
	'╠': true, '╣': true, '╦': true, '╩': true, '╬': true,
}

// stripBorderChars removes box-drawing characters from text.
// This is used when copying selected text to clipboard to avoid
// including visual border decorations in the copied content.
func stripBorderChars(s string) string {
	var result strings.Builder
	result.Grow(len(s))
	for _, r := range s {
		if !boxDrawingChars[r] {
			result.WriteRune(r)
		}
	}
	return result.String()
}

// uiAffordanceLines lists the purely decorative click affordances (copy,
// edit, retry labels, collapse indicator) that can appear on their own line
// in rendered messages. Built as a slice because some labels share the same
// text (message-level and code-block copy), which a switch would reject as
// duplicate cases.
//
// Matching is whole-line (after trimming): a drag that covers only part of an
// affordance row keeps the fragment, and a content line that exactly equals a
// label is dropped. Both are accepted trade-offs of text matching; a
// structural fix would record affordance line indices at render time.
var uiAffordanceLines = []string{
	types.MessageCopyLabel,
	markdown.CodeBlockCopyIcon,
	types.UserMessageEditLabel,
	// Editable user messages render both labels on one action row.
	types.UserMessageEditLabel + types.MessageActionSeparator + types.MessageCopyLabel,
	types.ErrorRetryLabel,
	"[-] collapse",
}

// isUIAffordanceLine reports whether a selected line, once trimmed, is one of
// the purely decorative click affordances. Those lines are UI chrome, not
// message content, so they are dropped from clipboard copies.
func isUIAffordanceLine(trimmed string) bool {
	if trimmed == "" {
		return false
	}
	if slices.Contains(uiAffordanceLines, trimmed) {
		return true
	}
	return strings.HasPrefix(trimmed, "[+] expand ") && strings.HasSuffix(trimmed, " more lines")
}

// extractSelectedText extracts the currently selected text from rendered content
func (m *model) extractSelectedText() string {
	if !m.selection.hasRange() {
		return ""
	}

	m.updateScrollState()
	startLine, startCol, endLine, endCol := m.selection.normalized()

	if startLine < 0 || startLine >= m.render.totalHeight {
		return ""
	}
	if endLine >= m.render.totalHeight {
		endLine = m.render.totalHeight - 1
	}

	var selected []string
	for i := startLine; i <= endLine && i < m.render.totalHeight; i++ {
		plainLine := ansi.Strip(m.renderedLine(i))
		from, to := 0, ansi.StringWidth(plainLine)
		if i == startLine {
			from = startCol
		}
		if i == endLine {
			to = endCol
		}

		var text strings.Builder
		for _, cluster := range lineGraphemes(plainLine) {
			if cluster.endCol > from && cluster.startCol < to {
				text.WriteString(cluster.text)
			}
		}
		lineText := stripBorderChars(text.String())

		// Keep leading whitespace (indentation) but drop the width padding
		// that rendered lines carry on the right.
		lineText = strings.TrimRight(lineText, " \t")
		if isUIAffordanceLine(strings.TrimSpace(lineText)) {
			continue
		}
		selected = append(selected, lineText)
	}

	return cleanSelectedLines(selected)
}

// cleanSelectedLines normalizes extracted selection lines for the clipboard:
// blank lines at both ends are dropped (message padding, separators) and the
// common leading whitespace shared by all non-blank lines is removed, so text
// loses the message envelope's padding but keeps its relative indentation
// (essential when copying code).
func cleanSelectedLines(lines []string) string {
	start, end := 0, len(lines)
	for start < end && lines[start] == "" {
		start++
	}
	for end > start && lines[end-1] == "" {
		end--
	}
	lines = lines[start:end]
	if len(lines) == 0 {
		return ""
	}

	indent := -1
	for _, line := range lines {
		if line == "" {
			continue
		}
		n := len(line) - len(strings.TrimLeft(line, " "))
		if indent < 0 || n < indent {
			indent = n
		}
	}
	if indent <= 0 {
		return strings.Join(lines, "\n")
	}

	out := make([]string, len(lines))
	for i, line := range lines {
		if line != "" {
			out[i] = line[indent:]
		}
	}
	return strings.Join(out, "\n")
}

// copySelectionToClipboard copies the currently selected text to clipboard
func (m *model) copySelectionToClipboard() tea.Cmd {
	if !m.selection.active {
		return nil
	}

	selectedText := m.extractSelectedText()
	if selectedText == "" {
		return nil
	}

	return CopyTextToClipboard(selectedText)
}

// copySelectedMessageToClipboard copies the content of the selected message to clipboard
func (m *model) copySelectedMessageToClipboard() tea.Cmd {
	if m.focus.selectedIndex < 0 || m.focus.selectedIndex >= len(m.messages) {
		return nil
	}

	msg := m.messages[m.focus.selectedIndex]
	content := msg.Content

	if content == "" {
		return nil
	}

	return CopyTextToClipboard(content)
}

// CopyTextToClipboard copies text to the system clipboard and confirms with
// a toast. Copy buttons that flash an inline "copied" label must use
// copyTextToClipboardSilent instead to avoid double feedback.
func CopyTextToClipboard(text string) tea.Cmd {
	return tea.Sequence(
		copyTextToClipboardSilent(text),
		notification.SuccessCmd("Text copied to clipboard."),
	)
}

// copyTextToClipboardSilent copies text to the system clipboard without a
// toast notification.
func copyTextToClipboardSilent(text string) tea.Cmd {
	return tea.Sequence(
		func() tea.Msg {
			_ = clipboardWriter()(text)
			return nil
		},
		tea.SetClipboard(text),
	)
}

// scheduleDebouncedCopy schedules a copy after a delay, allowing triple-click to cancel it.
func (m *model) scheduleDebouncedCopy() tea.Cmd {
	m.selection.pendingCopyID++
	copyID := m.selection.pendingCopyID
	return tea.Tick(400*time.Millisecond, func(time.Time) tea.Msg {
		return DebouncedCopyMsg{ClickID: copyID}
	})
}

// handleDebouncedCopy executes copy only if no subsequent click invalidated it.
func (m *model) handleDebouncedCopy(msg DebouncedCopyMsg) tea.Cmd {
	if msg.ClickID == m.selection.pendingCopyID {
		return m.copySelectionToClipboard()
	}
	return nil
}
