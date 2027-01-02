package tui

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/docker/docker-agent/pkg/app"
	"github.com/docker/docker-agent/pkg/programstatus"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/tui/components/editor"
	"github.com/docker/docker-agent/pkg/tui/components/notification"
	"github.com/docker/docker-agent/pkg/tui/core"
	"github.com/docker/docker-agent/pkg/tui/dialog"
	"github.com/docker/docker-agent/pkg/tui/messages"
	"github.com/docker/docker-agent/pkg/tui/page/chat"
	"github.com/docker/docker-agent/pkg/tui/service"
	"github.com/docker/docker-agent/pkg/tui/service/supervisor"
	"github.com/docker/docker-agent/pkg/tui/service/tabstate"
	"github.com/docker/docker-agent/pkg/tui/service/tuistate"
	"github.com/docker/docker-agent/pkg/userconfig"
)

// tabModel owns the UI state keyed by a runtime tab ID, not the session-store ID.
// A restored tab can exist before its editor and chat page are initialized.
type tabModel struct {
	programStatus programstatus.Session
	state         *tabstate.State
	chatPage      chat.Page
	editor        editor.Editor
	sessionState  *service.SessionState

	// Non-nil until the saved conversation is loaded on first activation.
	pendingRestore          *string
	pendingUsage            *runtime.TokenUsageEvent
	pendingStartup          tea.Msg
	pendingSidebarCollapsed *bool
	needsInit               bool
	// Keys are runtime event pointers; retain every prompt's unfinished input.
	attentionDialogs map[tea.Msg]dialog.Dialog
}

func (m *appModel) ensureTab(tabID string) *tabModel {
	tab := m.tabs[tabID]
	if tab == nil {
		tab = &tabModel{}
		m.tabs[tabID] = tab
	}
	if tab.state == nil && m.supervisor != nil {
		if runner := m.supervisor.GetRunner(tabID); runner != nil {
			tab.state = runner.State
		}
	}
	return tab
}

// persistTabsEnabled reports whether tab layout mutations should be persisted
// to the shared tuistate database. Resumed instances and explicit --session
// runs leave the shared restore_tabs layout untouched.
func (m *appModel) persistTabsEnabled() bool {
	return m.tuiStore != nil && !m.isolateTabState && !m.explicitSession
}

// persistActiveTab writes the active tab ID to the tuistate store.
func (m *appModel) persistActiveTab(persistedID string) {
	if !m.persistTabsEnabled() {
		return
	}
	if err := m.tuiStore.SetActiveTab(m.ctx(), persistedID); err != nil {
		slog.Warn("Failed to set active tab", "error", err)
	}
}

// persistFreshTab clears the tab store and writes a single initial tab.
func (m *appModel) persistFreshTab(ctx context.Context, sessionID, workingDir string) {
	if !m.persistTabsEnabled() {
		return
	}
	if err := m.tuiStore.ClearTabs(ctx); err != nil {
		slog.WarnContext(ctx, "Failed to clear tabs", "error", err)
	}
	if err := m.tuiStore.AddTab(ctx, sessionID, workingDir); err != nil {
		slog.WarnContext(ctx, "Failed to persist initial tab", "error", err)
	}
	if err := m.tuiStore.SetActiveTab(ctx, sessionID); err != nil {
		slog.WarnContext(ctx, "Failed to set active tab", "error", err)
	}
}

func (m *appModel) clearFailedRestoreTab(tabID, oldSessionID, fallbackID string) {
	m.supervisor.SetRunnerTitle(tabID, "")
	if m.persistTabsEnabled() {
		if err := m.tuiStore.UpdateTabSessionID(m.ctx(), oldSessionID, fallbackID); err != nil {
			slog.Warn("Failed to update fallback tab session ID", "error", err)
		}
	}
}

// restoreInstanceTabs mounts and attaches the already-loaded tabs of a resumed
// instance in their saved order before event delivery starts so background tabs
// retain startup agent, team, and toolset events without touching shared tuistate.
func (m *appModel) restoreInstanceTabs(ctx context.Context, sv *supervisor.Supervisor, initialTabID string) {
	for _, tab := range m.instanceTabs {
		if tab.App == nil || tab.Session == nil {
			continue
		}
		tm := m.ensureTab(tab.Session.ID)
		ss := service.NewSessionState(tab.Session)
		ss.SetCurrentAgentName(tab.Session.AgentName)
		cp := chat.New(m.ar, m.ctx(), tab.App, ss, append(m.chatPageOpts(), m.runLifecycleOption(tm))...)
		cp.SetRoutingID(tab.Session.ID)
		tm.sessionState = ss
		tm.chatPage = cp
		tm.editor = editor.New(m.history, m.editorOpts()...)
		tm.needsInit = true

		id := sv.AddSession(ctx, tab.App, tab.Session, tab.WorkingDir, tab.Cleanup)
		m.ensureTab(id)
	}
	if m.instanceActiveID != "" && m.instanceActiveID != initialTabID {
		m.ensureTab(initialTabID).needsInit = true
		m.pendingActiveTab = m.instanceActiveID
	}
}

// restoreTabs restores previously persisted tabs (if enabled) or persists the
// initial session as the sole tab. The tuistate DB always stores persisted
// session-store IDs. Each tab retains its pending persisted ID until first load.
func (m *appModel) restoreTabs(
	ctx context.Context,
	ts *tuistate.Store,
	sv *supervisor.Supervisor,
	spawner SessionSpawner,
	initialApp *app.App,
	initialTabID, initialWorkingDir string,
) {
	if ts == nil || m.explicitSession || m.isolateTabState {
		return
	}

	var savedTabs []tuistate.TabEntry
	var savedActiveID string
	if userconfig.Get().GetRestoreTabs() {
		savedTabs, savedActiveID, _ = ts.GetTabs(ctx)
	}

	if len(savedTabs) == 0 {
		m.persistFreshTab(ctx, initialTabID, initialWorkingDir)
		return
	}

	sessionStore := initialApp.SessionStore()
	restoredFirst := false

	for _, saved := range savedTabs {
		// Validate the saved session still exists.
		if sessionStore != nil && saved.SessionID != "" {
			if _, err := sessionStore.GetSession(ctx, saved.SessionID); err != nil {
				slog.WarnContext(ctx, "Saved session no longer exists, removing stale tab",
					"session_id", saved.SessionID, "error", err)
				_ = ts.RemoveTab(ctx, saved.SessionID)
				continue
			}
		}

		// Determine the runtime tab ID to use.
		var runtimeID string
		if !restoredFirst {
			restoredFirst = true
			runtimeID = initialTabID
		} else {
			a, newSess, spawnCleanup, err := spawner(ctx, saved.WorkingDir)
			if err != nil {
				slog.WarnContext(ctx, "Failed to restore tab", "working_dir", saved.WorkingDir, "error", err)
				_ = ts.RemoveTab(ctx, saved.SessionID)
				continue
			}
			runtimeID = sv.AddSession(ctx, a, newSess, saved.WorkingDir, spawnCleanup)
		}

		// Stash persisted session ID for lazy loading on first switch.
		tab := m.ensureTab(runtimeID)
		tab.pendingRestore = new(saved.SessionID)
		if saved.SidebarCollapsed {
			tab.pendingSidebarCollapsed = new(true)
		}

		// If this was the active tab, queue a switch on Init().
		if saved.SessionID == savedActiveID {
			if restoredFirst && runtimeID == initialTabID {
				_ = ts.SetActiveTab(ctx, saved.SessionID)
			} else {
				m.pendingActiveTab = runtimeID
			}
		}

		// Peek at the session title so the tab bar shows a name before lazy load.
		if sessionStore != nil && saved.SessionID != "" {
			if oldSess, err := sessionStore.GetSession(ctx, saved.SessionID); err == nil && oldSess.Title != "" {
				sv.SetRunnerTitle(runtimeID, oldSess.Title)
			}
		}
	}

	// If all saved tabs were stale, persist the initial session.
	if !restoredFirst {
		m.persistFreshTab(ctx, initialTabID, initialWorkingDir)
	}
}

// persistedSessionID returns the session-store ID that should be used for
// tuistate persistence for the given runtime tab ID.
//
// If the tab has a pending restore (session not yet lazily loaded), the
// pending persisted ID is returned — this is the original
// session-store ID that was saved across restarts. Otherwise the live
// session ID from the app is used.
func (m *appModel) persistedSessionID(tabID string) string {
	if tab := m.tabs[tabID]; tab != nil && tab.pendingRestore != nil {
		return *tab.pendingRestore
	}
	if runner := m.supervisor.GetRunner(tabID); runner != nil {
		return runner.App.Session().ID
	}
	return tabID
}

// findTabByPersistedID scans all open tabs and returns the runtime tab ID
// whose persisted session-store ID matches the given ID. Returns "" if not found.
func (m *appModel) findTabByPersistedID(persistedID string) string {
	// Check pending restores first (tabs not yet lazily loaded).
	for tabID, tab := range m.tabs {
		if tab.pendingRestore != nil && *tab.pendingRestore == persistedID {
			return tabID
		}
	}
	// Check live sessions.
	tabs, _ := m.supervisor.GetTabs()
	for _, tab := range tabs {
		if runner := m.supervisor.GetRunner(tab.SessionID); runner != nil {
			if runner.App.Session().ID == persistedID {
				return tab.SessionID
			}
		}
	}
	return ""
}

// bindTabSession keeps subscription status aligned with the conversation loaded in the tab.
func (m *appModel) bindTabSession(tabID, sessionID string) {
	tab := m.ensureTab(tabID)
	if tab.state != nil && tab.state.SessionID() != sessionID {
		tab.state.ReplaceSession(sessionID)
		tab.attentionDialogs = nil
	}
}

func (m *appModel) initTabs() tea.Cmd {
	shutdownCmd := m.contextShutdownCmd()
	// If a different tab should be active on startup, switch to it directly.
	// The initial tab's pending restore stays lazy — it will be loaded via
	// handleSwitchTab when the user eventually opens it, just like every
	// other non-active restored tab.
	if m.pendingActiveTab != "" {
		tabID := m.pendingActiveTab
		m.pendingActiveTab = ""
		_, switchCmd := m.handleSwitchTab(tabID)
		if m.supervisor.ActiveID() != tabID {
			return tea.Batch(m.initTabs(), switchCmd)
		}
		return tea.Batch(m.dialogMgr.Init(), switchCmd, m.syncInputCursor(), shutdownCmd)
	}

	// If the initial tab has a pending session restore, go through
	// replaceActiveSession — the same code path as the /sessions command.
	activeID := m.supervisor.ActiveID()
	var restoreFailure tea.Cmd
	if tab := m.tabs[activeID]; tab != nil && tab.pendingRestore != nil {
		oldSessionID := *tab.pendingRestore
		tab.pendingRestore = nil
		if store := m.application.SessionStore(); store != nil {
			if sess, err := store.GetSession(m.ctx(), oldSessionID); err == nil {
				_, cmd := m.replaceActiveSession(m.ctx(), sess)
				if m.application.Session() != sess {
					restoreFailure = cmd
					fallbackID := m.application.Session().ID
					m.clearFailedRestoreTab(activeID, oldSessionID, fallbackID)
					m.persistActiveTab(fallbackID)
				} else {
					if m.persistTabsEnabled() && sess.WorkingDir != "" {
						if err := m.tuiStore.UpdateTabWorkingDir(m.ctx(), oldSessionID, sess.WorkingDir); err != nil {
							slog.Warn("Failed to update persisted working dir", "error", err)
						}
					}

					cmd = tea.Batch(cmd, m.applySidebarCollapsed(activeID))
					m.persistActiveTab(sess.ID)

					return tea.Batch(m.dialogMgr.Init(), cmd, m.syncInputCursor(), shutdownCmd)
				}
			}
		}
	}

	return tea.Batch(
		restoreFailure,
		shutdownCmd,
		m.dialogMgr.Init(),
		m.activeTab.chatPage.Init(),
		chat.WatchGitBranch(m.activeTab.chatPage),
		m.activeTab.editor.Init(),
		m.activeTab.editor.Focus(),
		m.syncInputCursor(),
	)
}

// handleSwitchTab switches to a different session.
// Existing chat pages and editors are preserved (not recreated) so that in-flight streaming
// content and draft text are retained when switching back to a tab.
func (m *appModel) handleSwitchTab(sessionID string) (tea.Model, tea.Cmd) {
	outgoing := m.activeTab
	outgoingID := m.supervisor.ActiveID()
	runner := m.supervisor.SwitchTo(sessionID)
	if runner == nil {
		return m, notification.ErrorCmd("Session not found")
	}
	m.syncTabs()
	m.cancelSidebarPlanEdit()
	if outgoing != m.tabs[sessionID] {
		m.resetResizeGrips()
		m.resetComposerHeight()
		chat.CancelStartupBanner(outgoing.chatPage)
		m.parkAttention(outgoing)
	}

	// Blur current editor and clear attachment banner focus before switching
	if bar := m.attachmentBar(); bar != nil {
		bar.SetFocused(false)
	}
	if m.focusedPanel == PanelAttachments {
		m.focusedPanel = PanelEditor
		m.statusBar.InvalidateCache()
	}
	m.activeTab.editor.Blur()

	// If this tab has a pending session restore, load it through
	// replaceActiveSession — the same code path as the /sessions command.
	tab := m.ensureTab(sessionID)
	if tab.pendingRestore != nil {
		oldSessionID := *tab.pendingRestore
		tab.pendingRestore = nil
		m.application = runner.App
		if store := runner.App.SessionStore(); store != nil {
			if sess, err := store.GetSession(m.ctx(), oldSessionID); err == nil {
				model, cmd := m.replaceActiveSession(m.ctx(), sess)
				if m.application.Session() != sess {
					m.clearFailedRestoreTab(sessionID, oldSessionID, runner.App.Session().ID)
					if previous := m.supervisor.SwitchTo(outgoingID); previous != nil {
						m.application = previous.App
					}
					m.syncTabs()
					return m, tea.Batch(cmd, outgoing.editor.Focus(), m.replayPendingEvent(outgoingID))
				}
				m.persistActiveTab(sess.ID)

				if m.persistTabsEnabled() && sess.WorkingDir != "" {
					if err := m.tuiStore.UpdateTabWorkingDir(m.ctx(), oldSessionID, sess.WorkingDir); err != nil {
						slog.Warn("Failed to update persisted working dir", "error", err)
					}
				}

				cmd = tea.Batch(cmd, m.applySidebarCollapsed(sessionID))
				return model, cmd
			}
		}
		// Fall through to normal tab switch if session couldn't be loaded.
	}

	// Get or create per-session components.
	pageExists := tab.chatPage != nil
	editorExists := tab.editor != nil

	if !pageExists || !editorExists {
		// Create all missing components at once.
		m.initSessionComponents(sessionID, runner.App, runner.App.Session())
		if !m.ready {
			m.startupContextPage = m.activeTab.chatPage
		}
		m.applySidebarCollapsed(sessionID)
	} else {
		if m.activeTab != tab {
			m.dismissCompletions()
		}
		m.application = runner.App
		m.activeTab = tab
		if !m.ready {
			m.startupContextPage = m.activeTab.chatPage
		}
	}

	m.reapplyKeyboardEnhancements()
	m.persistActiveTab(m.persistedSessionID(sessionID))

	// Sync editor working state and reset working spinner.
	m.activeTab.editor.SetWorking(m.activeTab.chatPage.IsWorking())
	m.workingSpinner.Stop()
	m.workingSpinner = newWorkingSpinner(m.ar)

	var cmds []tea.Cmd

	if !pageExists || !editorExists {
		if !pageExists {
			cmds = append(cmds, m.activeTab.chatPage.Init(), chat.WatchGitBranch(m.activeTab.chatPage))
			if tab.pendingUsage != nil {
				cmds = append(cmds, m.updateChatCmd(tab.pendingUsage))
				tab.pendingUsage = nil
			}
		}
		if !editorExists {
			cmds = append(cmds, m.activeTab.editor.Init())
		}
		cmds = append(cmds, m.activeTab.editor.Focus(), m.resizeAll())
	} else {
		if tab.needsInit {
			tab.needsInit = false
			cmds = append(cmds, m.activeTab.chatPage.Init(), chat.WatchGitBranch(m.activeTab.chatPage), m.activeTab.editor.Init())
		}
		cmds = append(cmds, m.resizeAll(), m.activeTab.chatPage.ScrollToBottom(), m.activeTab.editor.Focus())
	}

	if m.leanMode && m.activeTab.chatPage.IsWorking() {
		cmds = append(cmds, m.workingSpinner.Init())
	}
	if pendingCmd := m.replayPendingEvent(sessionID); pendingCmd != nil {
		cmds = append(cmds, pendingCmd)
	}
	if tab.pendingStartup != nil {
		cmds = append(cmds, core.CmdHandler(tab.pendingStartup))
		tab.pendingStartup = nil
	}
	cmds = append(cmds, m.refreshPlanSidebarCmd())
	if runner.App != nil {
		runner.App.RetryPendingBudgetWarnings()
	}

	return m, tea.Batch(cmds...)
}

// applySidebarCollapsed applies and consumes the persisted sidebar collapsed state
// for the given tab ID. Returns a resize command if the state was applied, nil otherwise.
func (m *appModel) applySidebarCollapsed(sessionID string) tea.Cmd {
	tab := m.tabs[sessionID]
	if tab == nil || tab.pendingSidebarCollapsed == nil {
		return nil
	}
	m.activeTab.chatPage.SetSidebarSettings(chat.SidebarSettings{Collapsed: *tab.pendingSidebarCollapsed})
	tab.pendingSidebarCollapsed = nil
	return m.resizeAll()
}

// handleReorderTab moves a tab from one position to another.
func (m *appModel) handleReorderTab(msg messages.ReorderTabMsg) {
	m.supervisor.ReorderTab(msg.FromIdx, msg.ToIdx)

	if m.persistTabsEnabled() {
		tabs, _ := m.supervisor.GetTabs()
		ids := make([]string, len(tabs))
		for i, tab := range tabs {
			ids[i] = m.persistedSessionID(tab.SessionID)
		}
		if err := m.tuiStore.ReorderTab(m.ctx(), ids); err != nil {
			slog.Warn("Failed to persist tab reorder", "error", err)
		}
	}
}

// handleCloseTab closes a session tab.
func (m *appModel) handleCloseTab(sessionID string) (tea.Model, tea.Cmd) {
	// Closing the last remaining tab requires spawning a replacement first so
	// a missing spawner or spawn error never leaves the TUI with zero tabs.
	var replacementID string
	if m.supervisor.Count() <= 1 {
		if m.supervisor.Spawner() == nil {
			return m, nil
		}
		var closedWorkingDir string
		if runner := m.supervisor.GetRunner(sessionID); runner != nil {
			closedWorkingDir = runner.WorkingDir
		}
		workingDir := closedWorkingDir
		if workingDir == "" {
			workingDir, _ = os.Getwd()
		}
		if workingDir == "" {
			workingDir = "."
		}
		ctx := m.ctx()
		newID, err := m.supervisor.SpawnSession(ctx, workingDir)
		if err != nil {
			return m, notification.ErrorCmd("Failed to spawn session: " + err.Error())
		}
		if m.persistTabsEnabled() {
			if err := m.tuiStore.AddTab(ctx, newID, workingDir); err != nil {
				slog.WarnContext(ctx, "Failed to persist new tab", "error", err)
			}
		}
		replacementID = newID
	}

	wasActive := sessionID == m.supervisor.ActiveID()
	if wasActive {
		m.cancelSidebarPlanEdit()
	}

	// Compute persisted session-store ID *before* closing (runner goes away).
	persistedID := m.persistedSessionID(sessionID)

	if wasActive {
		m.retireAttention(m.activeTab)
	}
	nextActiveID := m.supervisor.CloseSession(sessionID)
	if replacementID != "" {
		nextActiveID = replacementID
	}

	// Clean up per-session state
	if tab := m.tabs[sessionID]; tab != nil {
		if tab.chatPage != nil {
			chat.Cleanup(tab.chatPage)
		}
		if tab.editor != nil {
			tab.editor.Cleanup()
		}
	}
	delete(m.tabs, sessionID)

	var cmds []tea.Cmd
	// Remove from persistent store using the persisted session-store ID.
	if m.persistTabsEnabled() {
		ctx, cancel := context.WithTimeout(m.ctx(), 1*time.Second)
		defer cancel()
		if err := m.tuiStore.RemoveTab(ctx, persistedID); err != nil {
			slog.ErrorContext(ctx, "Failed to remove tab from store", "error", err)
			cmds = append(cmds, notification.ErrorCmd(fmt.Sprintf("Failed to remove tab from tui state db: %v", err)))
		}
	}

	// If the closed tab was active (or replaced), switch to the next one
	if (wasActive || replacementID != "") && nextActiveID != "" {
		model, switchCmd := m.handleSwitchTab(nextActiveID)
		if len(cmds) > 0 {
			return model, tea.Batch(append(cmds, switchCmd)...)
		}
		return model, switchCmd
	}

	return m, tea.Batch(append(cmds, m.refreshTabs())...)
}

func anyRunningTab(tabs []messages.TabInfo) bool {
	for _, tab := range tabs {
		if tab.IsRunning {
			return true
		}
	}
	return false
}
