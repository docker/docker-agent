package messages

import (
	"slices"
	"strings"

	"charm.land/bubbles/v2/key"
	"charm.land/bubbles/v2/textarea"
	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/docker/docker-agent/pkg/tui/core"
	"github.com/docker/docker-agent/pkg/tui/core/input"
	"github.com/docker/docker-agent/pkg/tui/messages"
	"github.com/docker/docker-agent/pkg/tui/styles"
	"github.com/docker/docker-agent/pkg/tui/types"
)

// InlineEditCancelledMsg is sent when inline editing is cancelled.
type InlineEditCancelledMsg struct {
	WasInSelectionMode bool // True if we were in keyboard selection mode before editing
}

// InlineEditCommittedMsg is sent when inline editing is committed.
type InlineEditCommittedMsg struct {
	SessionPosition int
	Content         string
}

type inlineEditKeyAction int

const (
	inlineEditKeyHandled inlineEditKeyAction = iota
	inlineEditKeyCommit
	inlineEditKeyCancel
)

// inlineEditState owns the active inline-editing session for a user message.
type inlineEditState struct {
	msgIndex      int         // Index of message being edited (-1 = not editing)
	sessionPos    int         // Session position for branching
	textarea      *input.Area // Textarea for inline editing
	prevSelection int         // Previous selection index before entering inline edit (-1 = was not in selection mode)
	blinkDirty    bool
	blinkLines    []string // Caret-only overlay, sharing the cached edit's geometry.
}

func newInlineEditState() inlineEditState {
	return inlineEditState{
		msgIndex:      -1,
		sessionPos:    -1,
		prevSelection: -1,
	}
}

func (e *inlineEditState) active() bool {
	return e.msgIndex >= 0
}

func (e *inlineEditState) isEditing(index int) bool {
	return e.msgIndex >= 0 && e.msgIndex == index
}

func (e *inlineEditState) start(msgIndex, sessionPos, prevSelection, contentWidth, viewportHeight int, content string, onCursorChange func()) {
	e.prevSelection = prevSelection
	e.msgIndex = msgIndex
	e.sessionPos = sessionPos
	e.clearBlink()

	ta := input.NewArea()
	ta.SetValue(content)

	innerWidth := contentWidth - styles.UserMessageStyle.GetHorizontalFrameSize()
	if innerWidth > 0 {
		ta.SetWidth(innerWidth)
	}

	// Generous height prevents internal viewport scrolling and cursor bugs with
	// multi-line content; render trims trailing end-of-buffer padding lines.
	ta.SetHeight(max(1, viewportHeight))

	ta.Prompt = ""
	ta.ShowLineNumbers = false
	ta.CharLimit = 0

	ta.SetStyles(inlineEditTextareaStyles())

	// Mirror the composer's configurable newline keys (ctrl+j by default),
	// always offering shift+enter for terminals with keyboard enhancements.
	// Clone so the keymap never aliases the cached KeyMap slice.
	newlineKeys := slices.Clone(core.GetKeys().EditorNewline.Keys())
	if !slices.Contains(newlineKeys, "shift+enter") {
		newlineKeys = append([]string{"shift+enter"}, newlineKeys...)
	}
	ta.KeyMap.InsertNewline.SetKeys(newlineKeys...)
	ta.KeyMap.InsertNewline.SetEnabled(true)

	ta.Focus()
	taPtr := &ta
	ta.OnCursorChange(func() {
		if e.textarea == taPtr {
			e.blinkDirty = true
			if onCursorChange != nil {
				onCursorChange()
			}
		}
	})
	e.textarea = taPtr
}

func (e *inlineEditState) cancel() (msgIndex, prevSelection int, ok bool) {
	if !e.active() {
		return -1, -1, false
	}
	msgIndex = e.msgIndex
	prevSelection = e.prevSelection
	e.msgIndex = -1
	e.sessionPos = -1
	e.textarea = nil
	e.prevSelection = -1
	e.clearBlink()
	return msgIndex, prevSelection, true
}

func (e *inlineEditState) commit() (sessionPos int, content string, ok bool) {
	if !e.active() {
		return -1, "", false
	}
	content = strings.TrimSpace(e.textarea.Value())
	sessionPos = e.sessionPos
	e.msgIndex = -1
	e.sessionPos = -1
	e.textarea = nil
	e.prevSelection = -1
	e.clearBlink()
	return sessionPos, content, true
}

func (e *inlineEditState) clearBlink() {
	e.blinkDirty = false
	e.blinkLines = nil
}

func (e *inlineEditState) blinkLine(lineOffsets []int, global int) (string, bool) {
	if len(e.blinkLines) == 0 || e.msgIndex < 0 || e.msgIndex >= len(lineOffsets) {
		return "", false
	}
	local := global - lineOffsets[e.msgIndex]
	if local >= 0 && local < len(e.blinkLines) {
		return e.blinkLines[local], true
	}
	return "", false
}

func (e *inlineEditState) applyTheme() {
	if e.active() && e.textarea != nil {
		e.textarea.SetStyles(inlineEditTextareaStyles())
	}
}

func (e *inlineEditState) insertPaste(content string) bool {
	if !e.active() || e.textarea == nil {
		return false
	}
	e.textarea.InsertString(content)
	return true
}

func (e *inlineEditState) updateKey(msg tea.KeyPressMsg) (inlineEditKeyAction, tea.Cmd) {
	if key.Matches(msg, e.textarea.KeyMap.InsertNewline) {
		var cmd tea.Cmd
		*e.textarea, cmd = e.textarea.Update(msg)
		return inlineEditKeyHandled, cmd
	}
	// The configured send key commits the edit (Enter by default), mirroring
	// the composer so a remapped editor_send works here too.
	if key.Matches(msg, core.GetKeys().EditorSend) {
		return inlineEditKeyCommit, nil
	}
	if msg.Key().Code == tea.KeyEscape {
		return inlineEditKeyCancel, nil
	}
	var cmd tea.Cmd
	*e.textarea, cmd = e.textarea.Update(msg)
	return inlineEditKeyHandled, cmd
}

func (e *inlineEditState) render(contentWidth int) string {
	editStyle := styles.UserMessageStyle.
		BorderForeground(styles.Accent)

	innerWidth := contentWidth - editStyle.GetHorizontalFrameSize()
	if innerWidth > 0 {
		e.textarea.SetWidth(innerWidth)
	}

	view := trimEndOfBufferLines(e.textarea.View())
	editHint := styles.MutedStyle.Render("[editing]")
	content := view + "\n\n" + editHint
	return editStyle.Width(contentWidth).Render(content)
}

func (e *inlineEditState) bindings() []key.Binding {
	send := core.GetKeys().EditorSend
	send.SetHelp(send.Help().Key, "save")
	newline := e.textarea.KeyMap.InsertNewline
	send.SetKeys(slices.DeleteFunc(slices.Clone(send.Keys()), func(k string) bool {
		return slices.Contains(newline.Keys(), k)
	})...)
	newline.SetHelp(newline.Help().Key, "newline")
	return []key.Binding{
		send,
		key.NewBinding(key.WithKeys("esc"), key.WithHelp("Esc", "cancel")),
		newline,
	}
}

func (e *inlineEditState) cursor() input.Cursor {
	if e.active() {
		return e.textarea
	}
	return nil
}

func inlineEditTextareaStyles() textarea.Styles {
	return textarea.Styles{
		Focused: textarea.StyleState{
			Base:        styles.BaseStyle.Background(styles.BackgroundAlt),
			Placeholder: styles.BaseStyle.Background(styles.BackgroundAlt).Foreground(styles.PlaceholderColor),
		},
		Blurred: textarea.StyleState{
			Base:        styles.BaseStyle.Background(styles.BackgroundAlt),
			Placeholder: styles.BaseStyle.Background(styles.BackgroundAlt).Foreground(styles.PlaceholderColor),
		},
		Cursor: textarea.CursorStyle{
			Color: styles.Accent,
		},
	}
}

// trimEndOfBufferLines removes trailing end-of-buffer padding lines from a
// textarea's rendered View output.
func trimEndOfBufferLines(view string) string {
	for {
		before, last, found := strings.CutLast(view, "\n")
		// Keep the first line even when it is visually empty.
		if !found || strings.TrimSpace(ansi.Strip(last)) != "" {
			return view
		}
		view = before
	}
}

// StartInlineEdit begins inline editing for the specified message.
func (m *model) StartInlineEdit(msgIndex, sessionPosition int, content string) tea.Cmd {
	if msgIndex < 0 || msgIndex >= len(m.messages) {
		return nil
	}

	msg := m.messages[msgIndex]
	if msg.Type != types.MessageTypeUser {
		return nil
	}

	prevSelection := m.selectedMessageIndex
	m.focused = true
	m.selectedMessageIndex = -1

	m.inlineEdit.start(msgIndex, sessionPosition, prevSelection, m.contentWidth(), m.height, content, m.invalidateView)
	m.invalidateItem(msgIndex)
	m.renderDirty = true

	return core.CmdHandler(messages.InvalidateStatusBarMsg{})
}

// CancelInlineEdit cancels the current inline edit and restores the original content.
func (m *model) CancelInlineEdit() tea.Cmd {
	msgIndex, prevSelection, ok := m.inlineEdit.cancel()
	if !ok {
		return nil
	}

	if prevSelection >= 0 {
		m.selectedMessageIndex = prevSelection
		m.focused = true
	} else {
		m.focused = false
		m.selectedMessageIndex = -1
	}

	m.invalidateItem(msgIndex)
	m.invalidateAllItems() // Invalidate all to update selection highlight
	m.renderDirty = true

	return tea.Batch(
		core.CmdHandler(InlineEditCancelledMsg{WasInSelectionMode: prevSelection >= 0}),
		core.CmdHandler(messages.InvalidateStatusBarMsg{}),
	)
}

func (m *model) CursorInput() input.Cursor {
	return m.inlineEdit.cursor()
}

// IsInlineEditing returns true if inline editing is currently active.
func (m *model) IsInlineEditing() bool {
	return m.inlineEdit.active()
}

// InlineEditBindings returns key bindings for inline edit mode.
func (m *model) InlineEditBindings() []key.Binding {
	return m.inlineEdit.bindings()
}

func (m *model) commitInlineEdit() tea.Cmd {
	sessionPos, content, ok := m.inlineEdit.commit()
	if !ok {
		return nil
	}

	m.invalidateAllItems()
	invalidateCmd := core.CmdHandler(messages.InvalidateStatusBarMsg{})

	if content == "" {
		return tea.Batch(
			core.CmdHandler(InlineEditCancelledMsg{}),
			invalidateCmd,
		)
	}

	return tea.Batch(
		core.CmdHandler(InlineEditCommittedMsg{
			SessionPosition: sessionPos,
			Content:         content,
		}),
		invalidateCmd,
	)
}
