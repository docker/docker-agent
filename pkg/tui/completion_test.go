package tui

import (
	"context"
	"testing"
	"testing/synctest"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/app"
	"github.com/docker/docker-agent/pkg/config/types"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tui/components/completion"
	"github.com/docker/docker-agent/pkg/tui/messages"
)

func openCommandPopup(t *testing.T, name string) *appModel {
	t.Helper()
	m, _, _ := frozenClockRoot(t, 100, 32)
	m.initSessionComponents(m.supervisor.ActiveID(), m.application, m.application.Session())
	_, cmd := m.Update(tea.KeyPressMsg{Code: '/', Text: "/"})
	open, ok := firstOfType[completion.OpenMsg](collectMsgs(cmd))
	require.True(t, ok)
	require.NotNil(t, open.Session)
	open.Items = []completion.Item{{Label: name, Value: "/" + name}}
	m.Update(open)
	require.True(t, m.completions.Open())
	return m
}

func TestTabAcceptsPopupCompletion(t *testing.T) {
	m := openCommandPopup(t, "help")
	_, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyTab})
	require.Equal(t, "/help ", m.activeTab.editor.Value())
	require.False(t, m.completions.Open())
	require.Equal(t, PanelEditor, m.focusedPanel)
	m.Update(tea.KeyPressMsg{Code: 'x', Text: "x"})
	require.False(t, hasMsg[messages.SendMsg](collectMsgs(cmd)))
	require.Equal(t, "/help x", m.activeTab.editor.Value())
}

func TestEnterSubmitsBeforeNextKeystroke(t *testing.T) {
	m := openCommandPopup(t, "clear")
	before := m.application.Session().ID
	m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m.Update(tea.KeyPressMsg{Code: 'x', Text: "x"})
	require.NotEqual(t, before, m.application.Session().ID)
	require.Equal(t, "x", m.activeTab.editor.Value())
}

func TestCompletionRunsInOriginalTab(t *testing.T) {
	m := openCommandPopup(t, "yolo")
	origin := m.application.Session()
	other := session.New()
	id := m.supervisor.AddSession(t.Context(), app.New(t.Context(), stubRuntime{}, other), other, "", nil)

	_, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m.handleSwitchTab(id)
	require.Same(t, other, m.application.Session())
	for _, msg := range collectMsgs(cmd) {
		m.Update(msg)
	}
	require.True(t, origin.IsToolsApproved())
	require.False(t, other.IsToolsApproved())
}

func TestCommandResultFollowsOriginPage(t *testing.T) {
	t.Parallel()
	m := newTabLifecycleModel(t)
	id := m.supervisor.ActiveID()
	origin := m.activeTab
	origin.chatPage.Update(runtime.StreamStarted(m.application.Session().ID, "root"))
	cmd := m.sendCommandResult(messages.SendMsg{Content: "resolved", Queue: true})

	m.handleSpawnSession("/other")
	require.NotSame(t, origin, m.activeTab)
	m.Update(cmd())
	require.Equal(t, 1, origin.chatPage.QueueLength())
	require.Zero(t, m.activeTab.chatPage.QueueLength())

	m.handleSwitchTab(id)
	retired := m.sendCommandResult(messages.SendMsg{Content: "retired", Queue: true})
	m.preparePageReplacement(id)
	m.Update(retired())
	require.Equal(t, 1, origin.chatPage.QueueLength())

	late := m.sendCommandResult(messages.SendMsg{Content: "late"})
	m.handleClearSession()
	m.Update(late())
	require.False(t, m.activeTab.chatPage.IsWorking())
}

func TestExitBeforeTabSwitch(t *testing.T) {
	t.Parallel()
	for _, word := range []string{"exit", "quit", ":q"} {
		t.Run(word, func(t *testing.T) {
			t.Parallel()
			m := newTabLifecycleModel(t)
			first := m.supervisor.ActiveID()
			m.handleSpawnSession("/other")
			second := m.supervisor.ActiveID()
			m.focusedPanel = PanelEditor
			m.activeTab.editor.SetValue(word)
			m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
			require.Equal(t, first, m.supervisor.ActiveID())
			require.Nil(t, m.supervisor.GetRunner(second))
		})
	}
}

type completionCommandRuntime struct{ stubRuntime }

func (completionCommandRuntime) CurrentAgentInfo(context.Context) runtime.CurrentAgentInfo {
	// A resolved instruction is model input even when it matches an exit keyword.
	return runtime.CurrentAgentInfo{Commands: types.Commands{"example": {Instruction: "exit"}}}
}

func TestAgentCommandStartsBeforeNextInput(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		m := newTabLifecycleModel(t)
		id := m.supervisor.ActiveID()
		a := app.New(t.Context(), completionCommandRuntime{}, m.application.Session())
		m.supervisor.ReplaceRunnerApp(t.Context(), id, a, "/initial", nil)
		m.initSessionComponents(id, a, a.Session())
		m.Update(messages.AgentCommandMsg{Command: "/example"})
		require.True(t, m.activeTab.chatPage.IsWorking())
		m.Update(messages.SendMsg{Content: "second", Queue: true})
		require.Equal(t, 1, m.activeTab.chatPage.QueueLength())
		synctest.Wait()
	})
}
