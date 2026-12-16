package tui

import (
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/tui/components/completion"
	"github.com/docker/docker-agent/pkg/tui/messages"
)

func openCommandPopup(t *testing.T) *appModel {
	t.Helper()
	m, _, _ := frozenClockRoot(t, 100, 32)
	_, cmd := m.Update(tea.KeyPressMsg{Code: '/', Text: "/"})
	open, ok := firstOfType[completion.OpenMsg](collectMsgs(cmd))
	require.True(t, ok)
	require.NotNil(t, open.Session)
	open.Items = []completion.Item{{Label: "help", Value: "/help"}}
	m.Update(open)
	require.True(t, m.completions.Open())
	return m
}

func TestTabAcceptsPopupCompletion(t *testing.T) {
	m := openCommandPopup(t)
	_, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyTab})
	require.Equal(t, "/help ", m.activeTab.editor.Value())
	require.False(t, m.completions.Open())
	require.Equal(t, PanelEditor, m.focusedPanel)
	m.Update(tea.KeyPressMsg{Code: 'x', Text: "x"})
	require.False(t, hasMsg[messages.SendMsg](collectMsgs(cmd)))
	require.Equal(t, "/help x", m.activeTab.editor.Value())
}

func TestEnterSubmitsBeforeNextKeystroke(t *testing.T) {
	m := openCommandPopup(t)
	_, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m.Update(tea.KeyPressMsg{Code: 'x', Text: "x"})
	sent, ok := firstOfType[messages.SendMsg](collectMsgs(cmd))
	require.True(t, ok)
	require.Equal(t, "/help", sent.Content)
	require.Equal(t, "x", m.activeTab.editor.Value())
}
