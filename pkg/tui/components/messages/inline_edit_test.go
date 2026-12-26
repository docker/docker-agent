package messages

import (
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestInlineEditStateLifecycle(t *testing.T) {
	t.Parallel()

	s := newInlineEditState()
	assert.False(t, s.active())
	assert.False(t, s.isEditing(0))
	assert.Nil(t, s.cursor())
	assert.False(t, s.insertPaste("ignored"))

	_, _, ok := s.cancel()
	assert.False(t, ok)
	_, _, ok = s.commit()
	assert.False(t, ok)

	s.start(2, 5, 1, 80, 20, "hello", nil)
	assert.True(t, s.active())
	assert.True(t, s.isEditing(2))
	assert.False(t, s.isEditing(1))
	assert.NotNil(t, s.cursor())

	assert.True(t, s.insertPaste(" world"))
	assert.Equal(t, "hello world", s.textarea.Value())

	msgIdx, prevSel, ok := s.cancel()
	require.True(t, ok)
	assert.Equal(t, 2, msgIdx)
	assert.Equal(t, 1, prevSel)
	assert.False(t, s.active())
	assert.Nil(t, s.cursor())
}

func TestInlineEditStateCommit(t *testing.T) {
	t.Parallel()

	s := newInlineEditState()
	s.start(0, 7, -1, 80, 20, "  edited message \n", nil)

	sessionPos, content, ok := s.commit()
	require.True(t, ok)
	assert.Equal(t, 7, sessionPos)
	assert.Equal(t, "edited message", content)
	assert.False(t, s.active())

	// Whitespace-only content commits as empty string.
	s.start(0, 9, -1, 80, 20, "   \t\n  ", nil)
	sessionPos, content, ok = s.commit()
	require.True(t, ok)
	assert.Equal(t, 9, sessionPos)
	assert.Empty(t, content)
}

func TestInlineEditStateUpdateKey(t *testing.T) {
	t.Parallel()

	s := newInlineEditState()
	s.start(0, 1, -1, 80, 20, "abc", nil)

	action, _ := s.updateKey(tea.KeyPressMsg{Code: 'd', Text: "d"})
	assert.Equal(t, inlineEditKeyHandled, action)
	assert.Equal(t, "abcd", s.textarea.Value())

	action, _ = s.updateKey(tea.KeyPressMsg{Code: tea.KeyEnter, Mod: tea.ModShift})
	assert.Equal(t, inlineEditKeyHandled, action)
	assert.Equal(t, "abcd\n", s.textarea.Value())

	action, _ = s.updateKey(tea.KeyPressMsg{Code: tea.KeyEnter})
	assert.Equal(t, inlineEditKeyCommit, action)

	action, _ = s.updateKey(tea.KeyPressMsg{Code: tea.KeyEscape})
	assert.Equal(t, inlineEditKeyCancel, action)
}

func TestInlineEditStateBlinkOverlayAndStaleCallbackGuard(t *testing.T) {
	t.Parallel()

	s := newInlineEditState()
	cursorChanges := 0
	s.start(1, 0, -1, 80, 20, "line", func() {
		cursorChanges++
	})
	firstTA := s.textarea

	s.blinkLines = []string{"b0", "b1"}
	line, ok := s.blinkLine(10, 11)
	assert.True(t, ok)
	assert.Equal(t, "b1", line)

	_, ok = s.blinkLine(10, 9)
	assert.False(t, ok)
	_, ok = s.blinkLine(10, 12)
	assert.False(t, ok)

	s.clearBlink()
	_, ok = s.blinkLine(10, 10)
	assert.False(t, ok)

	// Cancel and start a new edit; cursor changes on the stale textarea must not dirty the new session.
	_, _, cancelled := s.cancel()
	require.True(t, cancelled)
	s.start(2, 1, -1, 80, 20, "new", func() {
		cursorChanges++
	})
	s.blinkDirty = false
	before := cursorChanges
	firstTA.Blur()
	assert.False(t, s.blinkDirty)
	assert.Equal(t, before, cursorChanges)
}
