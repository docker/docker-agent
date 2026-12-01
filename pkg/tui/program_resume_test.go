package tui

import (
	"context"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/app"
	"github.com/docker/docker-agent/pkg/paths"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tui/animation"
	"github.com/docker/docker-agent/pkg/tui/dialog"
	"github.com/docker/docker-agent/pkg/tui/messages"
	"github.com/docker/docker-agent/pkg/tui/service/tuistate"
)

func TestResumeClearOnlyOnIntentionalExit(t *testing.T) {
	for _, tc := range []struct {
		name     string
		msg      any
		canceled bool
		want     int
	}{
		{"confirmed", dialog.ExitConfirmedMsg{}, false, 1},
		{"slash exit", messages.ExitSessionMsg{}, false, 1},
		{"canceled", dialog.ExitConfirmedMsg{}, true, 0},
		{"automatic exit", messages.ExitAfterFirstResponseMsg{}, false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, _ := newTestModel(t)
			neutralizeExitFunc(t, m)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			m.shutdownDone = ctx.Done()
			if tc.canceled {
				cancel()
			}
			cleared := 0
			m.resumeClear = func() { cleared++ }
			m.Update(tc.msg)
			assert.Equal(t, tc.want, cleared)
		})
	}
}

func TestProgramResumeReportsAfterContinue(t *testing.T) {
	m := newTabLifecycleModel(t)
	continued, updates := 0, 0
	m.resumeContinued = func() { continued++ }
	m.resumeUpdate = func(_ ProgramResumeSnapshot) {
		assert.Equal(t, 1, continued)
		updates++
	}
	m.Update(tea.ResumeMsg{})
	assert.Equal(t, 1, updates)
}

func TestProgramResumeTracksMultiTabOrderActiveAndClear(t *testing.T) {
	m := newTabLifecycleModel(t)
	var snapshots []ProgramResumeSnapshot
	m.resumeUpdate = func(s ProgramResumeSnapshot) {
		snapshots = append(snapshots, s)
	}
	first := m.application.Session().ID
	secondDir := t.TempDir()
	m.Update(messages.SpawnSessionMsg{WorkingDir: secondDir})
	second := m.application.Session().ID
	require.NotEqual(t, first, second)
	require.NotEmpty(t, snapshots)
	last := snapshots[len(snapshots)-1]
	require.Len(t, last.Tabs, 2)
	assert.Equal(t, []string{first, second}, []string{last.Tabs[0].SessionID, last.Tabs[1].SessionID})
	assert.Equal(t, 1, last.ActiveIndex)

	// Reorder swaps tab positions while keeping active tab tracking accurate.
	m.Update(messages.ReorderTabMsg{FromIdx: 1, ToIdx: 0})
	last = snapshots[len(snapshots)-1]
	assert.Equal(t, []string{second, first}, []string{last.Tabs[0].SessionID, last.Tabs[1].SessionID})
	assert.Equal(t, 0, last.ActiveIndex)

	// Switching tabs updates ActiveIndex.
	m.Update(messages.SwitchTabMsg{SessionID: first})
	last = snapshots[len(snapshots)-1]
	assert.Equal(t, 1, last.ActiveIndex)
	assert.Equal(t, first, last.Tabs[last.ActiveIndex].SessionID)

	// /exit with multiple tabs closes only the active tab and does not clear resume.
	cleared := 0
	m.resumeClear = func() { cleared++ }
	m.Update(messages.ExitSessionMsg{})
	assert.Equal(t, 0, cleared)
	last = snapshots[len(snapshots)-1]
	require.Len(t, last.Tabs, 1)
	assert.Equal(t, second, last.Tabs[0].SessionID)
	assert.Equal(t, 0, last.ActiveIndex)

	// /clear replaces the active session ID.
	m.Update(messages.ClearSessionMsg{})
	last = snapshots[len(snapshots)-1]
	require.Len(t, last.Tabs, 1)
	assert.NotEqual(t, second, last.Tabs[0].SessionID)
}

func TestExplicitSessionDoesNotReplaceSavedTabs(t *testing.T) {
	old := paths.GetDataDir()
	paths.SetDataDir(t.TempDir())
	defer paths.SetDataDir(old)
	ts, err := tuistate.New(t.Context())
	require.NoError(t, err)
	defer ts.Close()
	dir := t.TempDir()
	require.NoError(t, ts.AddTab(t.Context(), "saved", dir))
	require.NoError(t, ts.SetActiveTab(t.Context(), "saved"))
	m := newTabLifecycleModel(t)
	m.explicitSession = true
	m.tuiStore = ts
	m.restoreTabs(t.Context(), ts, m.supervisor, nil, m.application, m.supervisor.ActiveID(), dir)

	// Opening, reordering, clearing, and closing tabs during an explicit --session
	// run must leave the saved restore_tabs layout untouched.
	m.Update(messages.SpawnSessionMsg{WorkingDir: t.TempDir()})
	m.Update(messages.ReorderTabMsg{FromIdx: 1, ToIdx: 0})
	m.Update(messages.ClearSessionMsg{})
	m.Update(messages.CloseTabMsg{SessionID: m.supervisor.ActiveID()})

	tabs, active, err := ts.GetTabs(t.Context())
	require.NoError(t, err)
	require.Len(t, tabs, 1)
	assert.Equal(t, "saved", tabs[0].SessionID)
	assert.Equal(t, "saved", active)
	assert.Nil(t, m.activeTab.pendingRestore)
}

func TestProgramResumeSkipsNoisyMessages(t *testing.T) {
	m := newTabLifecycleModel(t)
	updates := 0
	m.resumeUpdate = func(ProgramResumeSnapshot) { updates++ }

	for _, msg := range []tea.Msg{
		tea.KeyPressMsg{Code: 'a', Text: "a"},
		tea.MouseMotionMsg{},
		tea.MouseWheelMsg{},
		tea.WindowSizeMsg{Width: 100, Height: 40},
		animation.TickMsg{},
		runtime.AgentChoice("root", m.application.Session().ID, "chunk", "chunk"),
		&runtime.PartialToolCallEvent{},
		messages.RoutedMsg{Inner: runtime.AgentChoice("root", m.application.Session().ID, "bg", "bg")},
	} {
		m.Update(msg)
	}
	assert.Equal(t, 0, updates)

	m.Update(messages.ToggleYoloMsg{})
	assert.Equal(t, 1, updates)
	m.Update(dialog.CloseDialogMsg{})
	assert.Equal(t, 2, updates)
	m.Update(messages.ToggleSessionStarMsg{})
	assert.Equal(t, 3, updates)
	m.Update(runtime.StreamStopped(m.application.Session().ID, "root", "normal"))
	assert.Equal(t, 4, updates)
}

func TestInstanceTabsRestoreOrderActiveAndIsolateTUIState(t *testing.T) {
	paths.SetDataDir(t.TempDir())
	t.Cleanup(func() { paths.SetDataDir("") })
	ts, err := tuistate.New(t.Context())
	require.NoError(t, err)
	defer ts.Close()
	savedDir := t.TempDir()
	require.NoError(t, ts.AddTab(t.Context(), "shared-restore-tab", savedDir))
	require.NoError(t, ts.SetActiveTab(t.Context(), "shared-restore-tab"))

	dir1, dir2, dir3 := t.TempDir(), t.TempDir(), t.TempDir()
	store := session.NewInMemorySessionStore()
	defer store.Close()
	s1 := session.New(session.WithID("custom-tab-1"), session.WithWorkingDir(dir1), session.WithTitle("Tab One"))
	s2 := session.New(session.WithID("-1"), session.WithWorkingDir(dir2), session.WithTitle("Tab Two"))
	s3 := session.New(session.WithID("custom-tab-3"), session.WithWorkingDir(dir3), session.WithTitle("Tab Three"))
	a1 := app.New(t.Context(), storeRuntime{store: store}, s1)
	a2 := app.New(t.Context(), storeRuntime{store: store}, s2)
	a3 := app.New(t.Context(), storeRuntime{store: store}, s3)

	var reported ProgramResumeSnapshot
	model := New(
		t.Context(),
		nil,
		a1,
		dir1,
		nil,
		WithInstanceTabs([]InstanceTab{
			{App: a2, Session: s2, WorkingDir: dir2},
			{App: a3, Session: s3, WorkingDir: dir3},
		}, s2.ID),
		WithProgramResume(func(s ProgramResumeSnapshot) { reported = s }, nil, nil),
	).(*appModel)
	t.Cleanup(func() { model.cleanupAll() })

	// Init must switch to the restored active tab BEFORE reporting.
	model.Init()
	assert.Equal(t, s2.ID, model.supervisor.ActiveID())
	assert.Same(t, a2, model.application)
	require.Len(t, reported.Tabs, 3)
	assert.Equal(t, []string{s1.ID, s2.ID, s3.ID}, []string{reported.Tabs[0].SessionID, reported.Tabs[1].SessionID, reported.Tabs[2].SessionID})
	assert.Equal(t, 1, reported.ActiveIndex)
	for _, tab := range reported.Tabs {
		assert.False(t, tab.Pending)
	}

	// Mutating tabs (switch, reorder, close) must not contaminate shared tuistate.
	model.Update(messages.SwitchTabMsg{SessionID: s3.ID})
	model.Update(messages.ReorderTabMsg{FromIdx: 2, ToIdx: 0})
	model.Update(messages.CloseTabMsg{SessionID: s1.ID})

	tabs, active, err := ts.GetTabs(t.Context())
	require.NoError(t, err)
	require.Len(t, tabs, 1)
	assert.Equal(t, "shared-restore-tab", tabs[0].SessionID)
	assert.Equal(t, "shared-restore-tab", active)
}

func TestInstanceTabsRetainBackgroundStartupEvents(t *testing.T) {
	paths.SetDataDir(t.TempDir())
	t.Cleanup(func() { paths.SetDataDir("") })

	dir1, dir2 := t.TempDir(), t.TempDir()
	store := session.NewInMemorySessionStore()
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	s1 := session.New(session.WithID("tab-1"), session.WithWorkingDir(dir1))
	s2 := session.New(session.WithID("tab-2"), session.WithWorkingDir(dir2))
	a1 := app.New(t.Context(), storeRuntime{store: store}, s1)
	a2 := app.New(t.Context(), storeRuntime{store: store}, s2)

	model := New(
		t.Context(),
		nil,
		a1,
		dir1,
		nil,
		WithInstanceTabs([]InstanceTab{
			{App: a2, Session: s2, WorkingDir: dir2},
		}, s1.ID),
	).(*appModel)
	t.Cleanup(func() { model.cleanupAll() })

	// Background tab page must already be mounted so startup events delivered
	// before first activation are retained instead of dropped by handleRoutedMsg.
	bgTab := model.tabs[s2.ID]
	require.NotNil(t, bgTab)
	require.NotNil(t, bgTab.chatPage)
	require.NotNil(t, bgTab.editor)
	assert.True(t, bgTab.needsInit)

	model.Update(tea.WindowSizeMsg{Width: 140, Height: 40})
	model.Update(messages.RoutedMsg{
		SessionID: s2.ID,
		Inner: runtime.TeamInfo([]runtime.AgentDetails{
			{Name: "bg-agent", Provider: "openai", Model: "gpt-4o", Description: "Background helper"},
		}, "bg-agent"),
	})
	model.Update(messages.RoutedMsg{
		SessionID: s2.ID,
		Inner:     runtime.AgentInfo("bg-agent", "openai/gpt-5", "Background helper", "", 128000),
	})
	model.Update(messages.RoutedMsg{
		SessionID: s2.ID,
		Inner:     runtime.ToolsetInfo(7, false, "bg-agent"),
	})
	assert.Equal(t, "bg-agent", bgTab.sessionState.CurrentAgentName())
	require.Len(t, bgTab.sessionState.AvailableAgents(), 1)

	// Switching to the background tab preserves the pre-mounted chat page and
	// runs deferred Init once without losing its startup sidebar info.
	mountedPage := bgTab.chatPage
	model.Update(messages.SwitchTabMsg{SessionID: s2.ID})
	assert.Same(t, mountedPage, model.activeTab.chatPage)
	assert.False(t, bgTab.needsInit)
	view := model.View().Content
	assert.Contains(t, view, "bg-agent")
	assert.Contains(t, view, "gpt-5")
	assert.Contains(t, view, "7 tools")
}

func TestInstanceTabsInitializeFirstTabWhenSwitchingBack(t *testing.T) {
	paths.SetDataDir(t.TempDir())
	t.Cleanup(func() { paths.SetDataDir("") })

	dir1, dir2 := t.TempDir(), t.TempDir()
	store := session.NewInMemorySessionStore()
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	s1 := session.New(session.WithID("tab-1"), session.WithWorkingDir(dir1))
	s1.AddMessage(session.UserMessage("saved message in first tab"))
	s2 := session.New(session.WithID("tab-2"), session.WithWorkingDir(dir2))
	a1 := app.New(t.Context(), storeRuntime{store: store}, s1)
	a2 := app.New(t.Context(), storeRuntime{store: store}, s2)

	model := New(
		t.Context(),
		nil,
		a1,
		dir1,
		nil,
		WithInstanceTabs([]InstanceTab{
			{App: a2, Session: s2, WorkingDir: dir2},
		}, s2.ID),
	).(*appModel)
	t.Cleanup(func() { model.cleanupAll() })

	// Starting with tab-2 active skips tab-1's Init during startup, so tab-1 must
	// remain marked for deferred initialization until first activation.
	assert.True(t, model.tabs[s1.ID].needsInit)
	model.Init()
	assert.Equal(t, s2.ID, model.supervisor.ActiveID())
	assert.True(t, model.tabs[s1.ID].needsInit)

	model.Update(tea.WindowSizeMsg{Width: 140, Height: 40})
	_, cmd := model.Update(messages.SwitchTabMsg{SessionID: s1.ID})
	assert.Equal(t, s1.ID, model.supervisor.ActiveID())
	assert.False(t, model.tabs[s1.ID].needsInit)
	require.NotNil(t, cmd)
	assert.Contains(t, model.View().Content, "saved message in first tab")
}
