package editor

import (
	"context"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/history"
	"github.com/docker/docker-agent/pkg/tui/components/completion"
	"github.com/docker/docker-agent/pkg/tui/components/editor/completions"
	"github.com/docker/docker-agent/pkg/tui/messages"
)

func TestCloseCancelsPendingFileOpen(t *testing.T) {
	t.Parallel()
	for _, action := range []string{"delete trigger", "space", "history", "replace"} {
		t.Run(action, func(t *testing.T) {
			t.Parallel()
			e := New(nil).(*editor)
			open := e.startCompletion(completions.NewFileCompletionAt(t.Context(), t.TempDir()))
			require.NotNil(t, e.popup)
			switch action {
			case "replace":
				e.SetValue("restored draft")
			case "history":
				e.EnterHistorySearch()
			case "space":
				e.textarea.SetValue("@file ")
				e.textarea.MoveToEnd()
				e.updateCompletionQuery()
			default:
				e.updateCompletionQuery()
			}
			assert.Nil(t, e.popup)
			popup := completion.New()
			popup.Update(open())
			assert.False(t, popup.Open())
		})
	}
}

func TestDelayedCloseDoesNotCancelNewCompletion(t *testing.T) {
	t.Parallel()
	e := New(nil).(*editor)
	require.Nil(t, e.updateCompletionQuery())
	popup := completion.New()
	slash := &mockCompletion{trigger: "/", items: []completion.Item{{Label: "help"}}}
	popup.Update(e.startCompletion(slash)())
	closeOld := e.closeCompletion()
	open := e.startCompletion(completions.NewFileCompletionAt(t.Context(), t.TempDir()))
	defer e.popup.Close()
	old := closeOld()
	e.Update(old)
	popup.Update(open())
	popup.Update(old)
	require.NotNil(t, e.popup)
	assert.True(t, popup.Open())
}

func TestTypingWithoutPopupKeepsHistorySuggestion(t *testing.T) {
	t.Parallel()
	h, err := history.New(t.TempDir())
	require.NoError(t, err)
	require.NoError(t, h.Add("hello"))
	e := New(h).(*editor)
	e.textarea.SetWidth(80)
	e.Focus()
	for _, r := range "he" {
		_, cmd := e.Update(tea.KeyPressMsg{Code: r, Text: string(r)})
		assert.False(t, hasCloseMsg(cmd))
	}
	assert.Equal(t, "llo", e.suggestion)
	e.handleGraphemeBackspace()
	assert.Equal(t, "ello", e.suggestion)
	e.EnterHistorySearch()
	e.handleHistorySearchKey(tea.KeyPressMsg{Code: tea.KeyEscape})
	assert.Equal(t, "ello", e.suggestion)
}

func TestTypingBeforeClosedMessageDiscardsOldSelection(t *testing.T) {
	t.Parallel()
	e := New(nil).(*editor)
	e.Focus()
	e.textarea.SetValue("/")
	e.textarea.MoveToEnd()
	e.startCompletion(&mockCompletion{trigger: "/"})
	old := e.popup
	old.Close()
	e.Update(tea.KeyPressMsg{Code: 'x', Text: "x"})
	e.Update(completion.SelectedMsg{Session: old, Value: "/exit"})
	e.Update(completion.ClosedMsg{Session: old})
	assert.Equal(t, "/x", e.Value())
	assert.Nil(t, e.currentCompletion)
}

func TestPasteUpdatesPopupBeforeTab(t *testing.T) {
	t.Parallel()
	for _, source := range []string{"bracketed", "clipboard"} {
		t.Run(source, func(t *testing.T) {
			t.Parallel()
			e := newTestEditor("/", "")
			popup := completion.New()
			popup.Update(completion.OpenMsg{Session: e.popup, Items: e.currentCompletion.Items()})
			var cmd tea.Cmd
			if source == "clipboard" {
				_, cmd = e.handleClipboardPaste(func(context.Context) (string, error) { return "exit", nil })
				require.NotNil(t, cmd)
				_, cmd = e.Update(cmd())
			} else {
				_, cmd = e.Update(tea.PasteMsg{Content: "exit"})
			}
			query, ok := findQueryMsg(cmd)
			require.True(t, ok)
			require.Equal(t, "exit", query.Query)
			// Press Tab before the query message reaches the popup.
			_, accept := popup.Update(tea.KeyPressMsg{Code: tea.KeyTab})
			for _, msg := range collectMsgs(accept) {
				e.Update(msg)
			}
			require.Equal(t, "/exit ", e.Value())
			popup.Update(query)
			require.False(t, popup.Open())
		})
	}
}

func TestEscapeBeforeTabDiscardsPopupSuggestion(t *testing.T) {
	t.Parallel()
	e := newTestEditor("/", "")
	popup := completion.New()
	_, open := popup.Update(completion.OpenMsg{Session: e.popup, Items: e.currentCompletion.Items()})
	for _, msg := range collectMsgs(open) {
		e.Update(msg)
	}
	require.True(t, e.hasSuggestion)
	_, closePopup := popup.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	require.Nil(t, e.AcceptSuggestion())
	require.Equal(t, "/", e.Value())
	require.False(t, e.hasSuggestion)
	e.Update(closePopup())
	require.Nil(t, e.popup)
}

func TestSubmitCancelsCompletion(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"pending open", "follow-up with popup"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newTestEditor("/", "")
			popup := completion.New()
			open := completion.OpenMsg{Session: e.popup, Items: e.currentCompletion.Items()}
			enter := tea.KeyPressMsg{Code: tea.KeyEnter}
			if name == "follow-up with popup" {
				popup.Update(open)
				require.True(t, popup.Open())
				enter.Mod = tea.ModAlt
			}

			_, cmd := e.Update(enter)
			require.NotNil(t, cmd)
			sent := cmd().(messages.SendMsg)
			require.Equal(t, "/", sent.Content)
			require.Equal(t, enter.Mod == tea.ModAlt, sent.FollowUp)
			require.Nil(t, e.popup)
			popup.Update(open)
			require.False(t, popup.Open())
			_, stale := e.Update(completion.SelectedMsg{Session: open.Session, Value: "/exit", AutoSubmit: true})
			require.Nil(t, stale)
		})
	}
}

func TestDelayedPreviewAfterArrowKey(t *testing.T) {
	t.Parallel()
	e := newTestEditor("/", "")
	popup := completion.New()
	_, open := popup.Update(completion.OpenMsg{Session: e.popup, Items: e.currentCompletion.Items()})
	_, next := popup.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	e.Update(next())
	require.Equal(t, "exit", e.suggestion)

	// The initial preview has the same query but an older selection.
	for _, msg := range collectMsgs(open) {
		e.Update(msg)
	}
	require.Equal(t, "exit", e.suggestion)
}

func TestCompleteAttachedFilePreservesDraft(t *testing.T) {
	t.Parallel()
	e := newTestEditor("explain @report.pdf @rep", "rep")
	e.currentCompletion = &mockCompletion{trigger: "@"}
	e.attachments = []attachment{{placeholder: "@report.pdf"}}
	_, send, _ := UpdateWithSubmission(e, completion.SelectedMsg{Value: "@report.pdf", AutoSubmit: true})
	require.Nil(t, send)
	require.Equal(t, "explain @report.pdf @report.pdf ", e.Value())
	require.Len(t, e.attachments, 1)
}
