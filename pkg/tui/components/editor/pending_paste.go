package editor

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	"log/slog"
	"slices"
	"strings"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/tui/components/notification"
	"github.com/docker/docker-agent/pkg/tui/core/layout"
	"github.com/docker/docker-agent/pkg/tui/messages"
)

type pendingPaste struct {
	id         uint64
	start, end int
	original   string
	edited     bool
}

func (e *editor) restorePending(msg messages.RestorePendingMessagesMsg) {
	e.Cleanup()
	e.SetValue(msg.Content)
	value := e.Value()
	for _, att := range msg.Attachments {
		placeholder := att.Placeholder
		if placeholder == "" || !strings.Contains(value, placeholder) || e.hasAttachmentPlaceholder(placeholder) {
			continue
		}
		switch {
		case len(att.Data) > 0 && att.MimeType != "":
			e.addImage(att)
		case att.FilePath != "":
			if err := e.registerFile(placeholder, att.FilePath); err != nil {
				slog.Debug("failed to restore file attachment", "path", att.FilePath, "error", err)
			}
		}
	}
}

func exceedsInlinePasteLimits(content string) bool {
	return len(content) > maxInlinePasteChars || strings.Count(strings.TrimSuffix(content, "\n"), "\n") >= maxInlinePasteLines
}

func cursorByteOffset(value string, line, col int) int {
	for i, r := range value {
		if line == 0 {
			if col == 0 || r == '\n' {
				return i
			}
			col--
		} else if r == '\n' {
			line--
		}
	}
	return len(value)
}

func (e *editor) cursorByteOffset() int {
	return cursorByteOffset(e.textarea.Value(), e.textarea.Line(), e.textarea.Column())
}

func (e *editor) pasteRange() (int, int) {
	if a, b, ok := e.textarea.Selection(); ok {
		value := e.Value()
		return cursorByteOffset(value, a.Row, a.Col), cursorByteOffset(value, b.Row, b.Col)
	}
	cursor := e.cursorByteOffset()
	return cursor, cursor
}

func (e *editor) handleClipboardPaste(read clipboardTextReader) (layout.Model, tea.Cmd) {
	return e.startClipboardPaste(read, "")
}

func (e *editor) startClipboardPaste(read clipboardTextReader, fallback string) (layout.Model, tea.Cmd) {
	e.textarea.WakeCursor()
	start, end := e.pasteRange()
	var query tea.Cmd
	if fallback != "" && !exceedsInlinePasteLimits(fallback) {
		// Show the terminal's text immediately while resolving copied file URLs.
		e.replacePaste(pendingPaste{start: start, end: end}, fallback)
		end = e.cursorByteOffset()
		e.userTyped = true
		e.refreshSuggestion()
		query = e.updateCompletionQuery()
	}
	e.nextPasteID++
	id := e.nextPasteID
	e.pendingPastes = append(e.pendingPastes, pendingPaste{id: id, start: start, end: end, original: e.Value()[start:end]})
	files, readImage := e.readClipboardFiles, e.readClipboardImage
	cmd := func() tea.Msg {
		ctx, cancel := clipboardReadContext()
		defer cancel()
		result := ClipboardMsg{Target: e, id: id, text: fallback}
		result.read(ctx, read, files, readImage)
		return result
	}
	return e, tea.Batch(query, cmd)
}

func (e *editor) applyClipboard(msg ClipboardMsg) tea.Cmd {
	if msg.Target != e {
		return nil
	}
	i := slices.IndexFunc(e.pendingPastes, func(p pendingPaste) bool { return p.id == msg.id })
	if i < 0 {
		return nil
	}
	p := e.pendingPastes[i]
	e.pendingPastes = slices.Delete(e.pendingPastes, i, i+1)
	value := e.Value()
	if p.edited || p.end > len(value) || value[p.start:p.end] != p.original {
		return nil
	}
	return e.insertClipboard(p, msg)
}

func (e *editor) insertClipboard(p pendingPaste, msg ClipboardMsg) tea.Cmd {
	replacement, err := e.clipboardReplacement(msg, p.end)
	var notice tea.Cmd
	if err != nil {
		notice = notification.WarningCmd("Failed to paste from clipboard: " + err.Error())
	}
	if replacement == "" {
		return notice
	}
	e.replacePaste(p, replacement)
	e.userTyped = true
	e.textarea.WakeCursor()
	e.refreshSuggestion()
	return tea.Batch(notice, e.updateCompletionQuery())
}

func (e *editor) clipboardReplacement(msg ClipboardMsg, end int) (string, error) {
	if msg.err != nil {
		return e.pasteText(msg.text, msg.err)
	}
	if len(msg.data) > 0 {
		if len(msg.data) > chat.MaxInlineBinarySize {
			return "", errClipboardTooLarge
		}
		cfg, format, err := image.DecodeConfig(bytes.NewReader(msg.data))
		mime := "image/" + format
		if err != nil || !chat.IsImageMimeType(mime) {
			return "", errors.New("unsupported clipboard image")
		}
		if err := chat.ValidateImageDimensions(cfg); err != nil {
			return "", err
		}
		// Brackets keep pasted images distinct from @file references on recall.
		att := messages.Attachment{Data: msg.data, MimeType: mime}
		value := e.Value()
		for {
			e.imageCounter++
			att.Name = fmt.Sprintf("image-%d.%s", e.imageCounter, format)
			att.Placeholder = "[" + att.Name + "]"
			if !strings.Contains(value, att.Placeholder) {
				break
			}
		}
		e.addImage(att)
		return e.placeholderReplacement([]string{att.Placeholder}, end), nil
	}
	files := msg.files
	if len(files) == 0 && !looksLikeBareSupportedFilenames(msg.text) {
		files = ParsePastedFiles(msg.text)
	}
	if len(files) > 0 {
		placeholders, err := e.stageFileAttachments(files)
		if err == nil {
			return e.placeholderReplacement(placeholders, end), nil
		}
		if len(msg.files) > 0 {
			return e.pasteText(msg.text, err)
		}
	}
	return e.pasteText(msg.text, nil)
}

func (e *editor) pasteText(text string, lookupErr error) (string, error) {
	if !exceedsInlinePasteLimits(text) {
		return text, lookupErr
	}
	placeholder, err := e.bufferPaste(text)
	return placeholder, errors.Join(lookupErr, err)
}

// Use the textarea's selection and input sanitization. If the cursor moved,
// insert at the tracked range and restore it using the actual inserted length.
func (e *editor) replacePaste(p pendingPaste, text string) {
	start, end := e.pasteRange()
	here := start == p.start && end == p.end
	if !here && text == p.original {
		return
	}
	backward := start != end && e.cursorByteOffset() == start
	if here {
		e.textarea.DeleteSelection()
	} else {
		e.textarea.ClearSelection()
		if p.start != p.end {
			value := e.Value()
			e.textarea.SetValue(value[:p.start] + value[p.end:])
		}
		e.moveToByteOffset(p.start)
	}
	e.textarea.InsertString(text)
	inserted := e.cursorByteOffset() - p.start
	e.shiftPendingPastes(p.id, p.start, p.end, inserted)
	if here {
		return
	}
	shift := func(offset int) int {
		if offset < p.start {
			return offset
		}
		return p.start + inserted + max(0, offset-p.end)
	}
	if start == end || end > p.start {
		start, end = shift(start), shift(end)
	}
	if backward {
		start, end = end, start
	}
	e.moveToByteOffset(start)
	if start == end {
		return
	}
	// Shift+arrow uses rune positions, unlike mouse selection which can split
	// joined emoji. Set the anchor, then take the last step next to the head.
	if !e.textarea.Focused() {
		e.textarea.Focus()
		defer e.textarea.Blur()
	}
	key := tea.KeyPressMsg{Code: tea.KeyRight, Mod: tea.ModShift}
	if backward {
		key.Code = tea.KeyLeft
		_, size := utf8.DecodeRuneInString(e.Value()[end:])
		end += size
	} else {
		_, size := utf8.DecodeLastRuneInString(e.Value()[:end])
		end -= size
	}
	e.textarea, _ = e.textarea.Update(key)
	e.moveToByteOffset(end)
	e.textarea, _ = e.textarea.Update(key)
}

func (e *editor) moveToByteOffset(byteOffset int) {
	value := e.Value()
	prefix := value[:max(0, min(byteOffset, len(value)))]
	line := strings.Count(prefix, "\n")
	col := utf8.RuneCountInString(prefix[strings.LastIndexByte(prefix, '\n')+1:])
	e.textarea.MoveToBegin()
	for e.textarea.Line() < line {
		prevLine := e.textarea.Line()
		// Skip soft wraps to advance one logical line.
		e.textarea.CursorEnd()
		e.textarea.CursorDown()
		if e.textarea.Line() == prevLine {
			break
		}
	}
	e.textarea.SetCursorColumn(col)
}

// shiftPendingPastes updates tracked paste spans for a replacement of
// before[editStart:editEndBefore] with replacementLen bytes.
func (e *editor) shiftPendingPastes(sourceID uint64, editStart, editEndBefore, replacementLen int) {
	delta := replacementLen - (editEndBefore - editStart)
	for i := range e.pendingPastes {
		p := &e.pendingPastes[i]
		// At an empty anchor, typing follows the paste. Two pastes at
		// the same position keep their invocation order.
		switch {
		case sourceID != 0 && p.start == editStart && p.end == editEndBefore:
			// Pastes over the same selection replace it once, in invocation order.
			if sourceID < p.id {
				p.start += replacementLen
			}
			p.end, p.original = p.start, ""
		case editEndBefore < p.start || (editEndBefore == p.start && p.start != p.end):
			p.start += delta
			p.end += delta
		case editStart >= p.end:
			continue
		case p.start == p.end:
			p.start = editStart + replacementLen
			p.end = p.start
		default:
			p.edited = true
		}
	}
}

// A textarea edit leaves the cursor just after the inserted text. Use the
// untouched suffix to locate the old end, even when adjacent words repeat.
func (e *editor) trackPasteEdit() func() {
	before := e.Value()
	start, _ := e.pasteRange()
	return func() {
		after := e.Value()
		if before == after || len(e.pendingPastes) == 0 {
			return
		}
		cursor := e.cursorByteOffset()
		end := len(before) - (len(after) - cursor)
		start = min(start, end, cursor)
		if start < 0 || before[:start] != after[:start] || before[end:] != after[cursor:] {
			// A wholesale draft change invalidates all outstanding reads.
			e.pendingPastes = nil
			return
		}
		e.shiftPendingPastes(0, start, end, cursor-start)
	}
}

func (e *editor) placeholderReplacement(placeholders []string, endOffset int) string {
	joined := strings.Join(placeholders, " ")
	val := e.textarea.Value()
	if endOffset >= len(val) || val[endOffset] != ' ' {
		return joined + " "
	}
	return joined
}
