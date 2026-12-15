package tui

import (
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/tui/components/completion"
)

func TestTabAcceptsPopupCompletion(t *testing.T) {
	m, _, _ := frozenClockRoot(t, 100, 32)
	_, cmd := m.Update(tea.KeyPressMsg{Code: '/', Text: "/"})
	open, ok := firstOfType[completion.OpenMsg](collectMsgs(cmd))
	require.True(t, ok)
	require.NotNil(t, open.Session)
	m.Update(open)
	require.True(t, m.completions.Open())

	_, cmd = m.Update(tea.KeyPressMsg{Code: tea.KeyTab})
	msgs := collectMsgs(cmd)
	selected, ok := firstOfType[completion.SelectedMsg](msgs)
	require.True(t, ok)
	require.NotEmpty(t, selected.Value)
	require.False(t, selected.AutoSubmit)
	for _, msg := range msgs {
		m.Update(msg)
	}
	require.Equal(t, selected.Value+" ", m.activeTab.editor.Value())
	require.False(t, m.completions.Open())
	require.Equal(t, PanelEditor, m.focusedPanel)
}
