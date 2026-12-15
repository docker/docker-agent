package editor

import (
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/history"
	"github.com/docker/docker-agent/pkg/tui/components/completion"
	"github.com/docker/docker-agent/pkg/tui/components/editor/completions"
)

func TestCloseCancelsPendingFileOpen(t *testing.T) {
	t.Parallel()
	for _, action := range []string{"delete trigger", "space", "history"} {
		t.Run(action, func(t *testing.T) {
			t.Parallel()
			e := New(nil).(*editor)
			open := e.startCompletion(completions.NewFileCompletionAt(t.Context(), t.TempDir()))
			require.NotNil(t, e.popup)
			switch action {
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
