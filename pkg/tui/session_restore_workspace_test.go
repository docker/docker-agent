package tui

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/app"
	"github.com/docker/docker-agent/pkg/paths"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tui/components/notification"
	"github.com/docker/docker-agent/pkg/tui/dialog"
	"github.com/docker/docker-agent/pkg/tui/service/supervisor"
	"github.com/docker/docker-agent/pkg/tui/service/tuistate"
)

func TestRestoreSessionDoesNotUseWrongWorkspaceOnSpawnFailure(t *testing.T) {
	for _, unavailable := range []bool{false, true} {
		t.Run(map[bool]string{false: "spawn fails", true: "no spawner"}[unavailable], func(t *testing.T) {
			m := newTabLifecycleModel(t)
			oldApp := m.application
			oldSession := oldApp.Session()
			oldPage, oldEditor := m.activeTab.chatPage, m.activeTab.editor
			var spawner supervisor.SessionSpawner
			if !unavailable {
				spawner = func(context.Context, string) (*app.App, *session.Session, func(), error) {
					return nil, nil, nil, errors.New("workspace unavailable")
				}
			}
			m.supervisor = supervisor.New(spawner)
			origDir, diffDir := t.TempDir(), t.TempDir()
			m.supervisor.AddSession(t.Context(), oldApp, oldSession, origDir, nil)
			saved := session.New(session.WithWorkingDir(diffDir))

			_, cmd := m.replaceActiveSession(t.Context(), saved)

			assert.Same(t, oldApp, m.application)
			assert.Same(t, oldSession, m.application.Session())
			assert.Same(t, oldPage, m.activeTab.chatPage)
			assert.Same(t, oldEditor, m.activeTab.editor)
			assert.Equal(t, origDir, m.supervisor.GetRunner(oldSession.ID).WorkingDir)
			assert.True(t, hasMsg[notification.ShowMsg](collectMsgs(cmd)))
		})
	}
}

func TestLoadSessionWorkspaceFailureKeepsSavedTabState(t *testing.T) {
	oldDataDir := paths.GetDataDir()
	paths.SetDataDir(t.TempDir())
	t.Cleanup(func() { paths.SetDataDir(oldDataDir) })
	m := newTabLifecycleModel(t)
	store := session.NewInMemorySessionStore()
	defer store.Close()
	origDir, diffDir := t.TempDir(), t.TempDir()
	saved := session.New(session.WithWorkingDir(diffDir))
	require.NoError(t, store.AddSession(t.Context(), saved))
	oldSession := session.New(session.WithWorkingDir(origDir))
	oldApp := app.New(t.Context(), storeRuntime{store: store}, oldSession)
	sv := supervisor.New(func(context.Context, string) (*app.App, *session.Session, func(), error) {
		return nil, nil, nil, errors.New("workspace unavailable")
	})
	sv.AddSession(t.Context(), oldApp, oldSession, origDir, nil)
	m.supervisor, m.application = sv, oldApp
	m.initSessionComponents(oldSession.ID, oldApp, oldSession)
	ts, err := tuistate.New(t.Context())
	require.NoError(t, err)
	defer ts.Close()
	m.tuiStore = ts
	require.NoError(t, ts.ClearTabs(t.Context()))
	require.NoError(t, ts.AddTab(t.Context(), oldSession.ID, origDir))
	require.NoError(t, ts.SetActiveTab(t.Context(), oldSession.ID))

	_, cmd := m.handleLoadSession(saved.ID)

	assert.Same(t, oldSession, m.application.Session())
	tabs, active, err := ts.GetTabs(t.Context())
	require.NoError(t, err)
	require.Len(t, tabs, 1)
	assert.Equal(t, oldSession.ID, tabs[0].SessionID)
	assert.Equal(t, oldSession.ID, active)
	assert.True(t, hasMsg[notification.ShowMsg](collectMsgs(cmd)))
}

func TestPendingTabWorkspaceFailureRetainsPreviousTab(t *testing.T) {
	m := newTabLifecycleModel(t)
	oldApp := m.application
	oldTab := m.activeTab
	oldID := m.supervisor.ActiveID()
	store := session.NewInMemorySessionStore()
	defer store.Close()
	initDir, wrongDir, diffDir := t.TempDir(), t.TempDir(), t.TempDir()
	saved := session.New(session.WithWorkingDir(diffDir))
	require.NoError(t, store.AddSession(t.Context(), saved))
	placeholder := session.New(session.WithWorkingDir(wrongDir))
	otherApp := app.New(t.Context(), storeRuntime{store: store}, placeholder)
	otherID := m.supervisor.AddSession(t.Context(), otherApp, placeholder, wrongDir, nil)
	m.ensureTab(otherID).pendingRestore = new(saved.ID)
	sv := supervisor.New(func(context.Context, string) (*app.App, *session.Session, func(), error) {
		return nil, nil, nil, errors.New("workspace unavailable")
	})
	sv.AddSession(t.Context(), oldApp, oldApp.Session(), initDir, nil)
	sv.AddSession(t.Context(), otherApp, placeholder, wrongDir, nil)
	m.supervisor = sv

	m.pendingActiveTab = otherID
	cmd := m.init()

	assert.Equal(t, oldID, m.supervisor.ActiveID())
	assert.Same(t, oldApp, m.application)
	assert.Same(t, oldTab, m.activeTab)
	assert.Nil(t, m.tabs[otherID].pendingRestore, "failed restore must clear pendingRestore so later switches use a fresh session")
	assert.Same(t, placeholder, otherApp.Session())
	assert.True(t, hasMsg[notification.ShowMsg](collectMsgs(cmd)))

	// Switching to that tab again must open its fresh placeholder session cleanly
	// instead of bouncing back in a failure loop.
	_, _ = m.handleSwitchTab(otherID)
	assert.Equal(t, otherID, m.supervisor.ActiveID())
	assert.Same(t, otherApp, m.application)
	assert.Same(t, placeholder, m.application.Session())
}

func TestPendingTabWorkspaceFailureReplaysAttentionAndSyncsTabBar(t *testing.T) {
	m := newTabLifecycleModel(t)
	oldApp := m.application
	oldTab := m.activeTab
	oldID := m.supervisor.ActiveID()
	store := session.NewInMemorySessionStore()
	defer store.Close()

	initDir, wrongDir, diffDir := t.TempDir(), t.TempDir(), t.TempDir()
	saved := session.New(session.WithWorkingDir(diffDir))
	require.NoError(t, store.AddSession(t.Context(), saved))
	placeholder := session.New(session.WithWorkingDir(wrongDir))
	otherApp := app.New(t.Context(), storeRuntime{store: store}, placeholder)

	sv := supervisor.New(func(context.Context, string) (*app.App, *session.Session, func(), error) {
		return nil, nil, nil, errors.New("workspace unavailable")
	})
	sv.AddSession(t.Context(), oldApp, oldApp.Session(), initDir, nil)
	otherID := sv.AddSession(t.Context(), otherApp, placeholder, wrongDir, nil)
	m.supervisor = sv
	m.ensureTab(otherID).pendingRestore = new(saved.ID)
	m.tabBar.SetWidth(120)
	m.syncTabs()
	beforeTabBarView := m.tabBar.View()

	ev := &runtime.ElicitationRequestEvent{ElicitationID: "keep-me"}
	dlg := &stubDialog{id: "pending-attention"}
	_, _ = m.dialogMgr.Update(dialog.OpenDialogMsg{Model: dlg, OriginatingEvent: ev})
	require.True(t, m.dialogMgr.Open())

	_, cmd := m.handleSwitchTab(otherID)

	assert.Equal(t, oldID, m.supervisor.ActiveID())
	assert.Same(t, oldApp, m.application)
	assert.Same(t, oldTab, m.activeTab)
	assert.Equal(t, beforeTabBarView, m.tabBar.View())
	assert.True(t, m.dialogMgr.Open(), "parked attention dialog must be replayed on rollback")
	assert.Same(t, ev, m.dialogMgr.TopBackgroundEvent())
	assert.Same(t, dlg, m.dialogMgr.TopDialog())
	assert.Nil(t, oldTab.attentionDialogs)
	assert.True(t, hasMsg[notification.ShowMsg](collectMsgs(cmd)))
}
