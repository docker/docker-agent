package tui

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/docker/docker-agent/pkg/app"
	"github.com/docker/docker-agent/pkg/path"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tui/components/completion"
	"github.com/docker/docker-agent/pkg/tui/components/editor"
	"github.com/docker/docker-agent/pkg/tui/components/notification"
	"github.com/docker/docker-agent/pkg/tui/core"
	"github.com/docker/docker-agent/pkg/tui/dialog"
	"github.com/docker/docker-agent/pkg/tui/internal/editorname"
	"github.com/docker/docker-agent/pkg/tui/messages"
	"github.com/docker/docker-agent/pkg/tui/page/chat"
	"github.com/docker/docker-agent/pkg/tui/service"
)

const defaultShutdownTimeout = 5 * time.Second

// defaultExitFunc is the process-exit function used by the shutdown safety
// net when the graceful exit times out. It is a package var (not a const)
// only so the os.Exit indirection is testable at the package level; per-model
// overrides go through appModel.exitFunc.
var defaultExitFunc = os.Exit

// The popup is shared by all tabs. Dismiss it before replacing its editor.
func (m *appModel) dismissCompletions() {
	if m.activeTab != nil && m.activeTab.editor != nil {
		m.activeTab.editor.Update(completion.CloseMsg{})
	}
	if m.completions != nil {
		m.completions.Update(completion.CloseMsg{})
	}
}

// initSessionComponents creates a new chat page, session state, and editor for
// the given app, then activates the owning tab.
func (m *appModel) initSessionComponents(tabID string, a *app.App, sess *session.Session) {
	m.dismissCompletions()
	m.resetResizeGrips()
	m.cancelSidebarPlanEdit()
	tab := m.ensureTab(tabID)
	if tab.chatPage != nil {
		m.retireAttention(tab)
		tab.pendingStartup = nil
		chat.Cleanup(tab.chatPage)
	}
	ss := service.NewSessionState(sess)
	ss.SetCurrentAgentName(sess.AgentName)
	opts := append(m.chatPageOpts(), m.runLifecycleOption(tab))
	cp := chat.New(m.ar, m.ctx(), a, ss, opts...)
	cp.Update(m.plans.sidebarData)
	cp.SetRoutingID(tabID)
	cp.SetCompactWorkLog(m.prefs.compactWorkLog)
	cp.SetVisibleReplies(m.prefs.visibleReplies)
	ed := editor.New(m.history, m.editorOpts()...)

	tab.chatPage = cp
	tab.sessionState = ss
	tab.editor = ed
	m.resetComposerHeight()

	m.application = a
	m.activeTab = tab
}

// initAndFocusComponents returns a batch of commands that initializes and focuses
// the active chat page and editor, then resizes everything.
func (m *appModel) initAndFocusComponents() tea.Cmd {
	m.reapplyKeyboardEnhancements()
	return tea.Batch(
		m.activeTab.chatPage.Init(),
		chat.WatchGitBranch(m.activeTab.chatPage),
		m.activeTab.editor.Init(),
		m.activeTab.editor.Focus(),
		m.resizeAll(),
		m.refreshPlanSidebarCmd(),
	)
}

func (m *appModel) resetDialogManager() {
	// A queued close-all would target the replacement stack.
	m.dialogMgr.Update(dialog.CloseAllDialogsMsg{})
	m.dialogMgr = dialog.NewWithAnimation(m.ar)
}

// handleOpenSessionBrowser opens the session browser dialog.
func (m *appModel) handleOpenSessionBrowser() (tea.Model, tea.Cmd) {
	store := m.application.SessionStore()
	if store == nil {
		return m, notification.InfoCmd("No session store configured")
	}
	sessions, err := store.GetSessionSummaries(m.ctx())
	if err != nil {
		return m, notification.ErrorCmd(fmt.Sprintf("Failed to load sessions: %v", err))
	}
	if len(sessions) == 0 {
		return m, notification.InfoCmd("No previous sessions found")
	}

	// Resolve the active workspace so the browser can group sessions started
	// in the current directory. This mirrors where a restore would land: the
	// same WorkingDir field drives replaceActiveSession.
	var workspaceDir string
	if runner := m.supervisor.GetRunner(m.supervisor.ActiveID()); runner != nil {
		workspaceDir = runner.WorkingDir
	}
	if workspaceDir == "" {
		workspaceDir, _ = os.Getwd()
	}

	return m, core.CmdHandler(dialog.OpenDialogMsg{
		Model: dialog.NewSessionBrowserDialog(sessions, workspaceDir),
	})
}

// handleLoadSession loads a saved session into the current tab (if empty) or a new tab.
func (m *appModel) handleLoadSession(sessionID string) (tea.Model, tea.Cmd) {
	store := m.application.SessionStore()
	if store == nil {
		return m, notification.ErrorCmd("No session store configured")
	}
	sess, err := store.GetSession(m.ctx(), sessionID)
	if err != nil {
		return m, notification.ErrorCmd(fmt.Sprintf("Failed to load session: %v", err))
	}

	// Check if this session is already open in another tab — switch instead of duplicating.
	if tabID := m.findTabByPersistedID(sessionID); tabID != "" {
		return m.handleSwitchTab(tabID)
	}

	// Determine working directory from the loaded session.
	workingDir := sess.WorkingDir
	if workingDir == "" {
		workingDir = m.application.Session().WorkingDir
	}
	ctx := m.ctx()

	// If the current session is empty (no messages, no title — the default state
	// when opening the TUI or creating a new tab), replace it in-place instead of
	// spawning yet another tab.
	currentSess := m.application.Session()
	if len(currentSess.Messages) == 0 && currentSess.Title == "" {
		activeID := m.supervisor.ActiveID()
		oldPersistedID := m.persistedSessionID(activeID)

		model, cmd := m.replaceActiveSession(ctx, sess)
		if m.application.Session() != sess {
			return model, cmd
		}

		// Update tuistate: replace old persisted ID with the loaded session's ID
		if m.persistTabsEnabled() {
			if err := m.tuiStore.UpdateTabSessionID(ctx, oldPersistedID, sess.ID); err != nil {
				slog.WarnContext(ctx, "Failed to update tab session ID after in-place load", "error", err)
			}
			if sess.WorkingDir != "" {
				if err := m.tuiStore.UpdateTabWorkingDir(ctx, sess.ID, sess.WorkingDir); err != nil {
					slog.WarnContext(ctx, "Failed to update tab working dir after in-place load", "error", err)
				}
			}
		}
		m.persistActiveTab(sess.ID)
		return model, cmd
	}

	slog.DebugContext(ctx, "Loading session into new tab", "session_id", sessionID)

	// Spawn a new tab.
	newSessionID, err := m.supervisor.SpawnSession(ctx, workingDir)
	if err != nil {
		return m, notification.ErrorCmd("Failed to create tab: " + err.Error())
	}

	// Persist the new tab using the loaded session's persisted ID (not the ephemeral tab ID).
	if m.persistTabsEnabled() {
		if err := m.tuiStore.AddTab(ctx, sess.ID, workingDir); err != nil {
			slog.WarnContext(ctx, "Failed to persist loaded session tab", "error", err)
		}
	}

	// Switch to the new tab so m.application points to the new app.
	model, switchCmd := m.handleSwitchTab(newSessionID)

	// Replace the blank session with the loaded one and rebuild all components.
	m.preparePageReplacement(newSessionID)
	m.bindTabSession(newSessionID, sess.ID)
	m.application.ReplaceSession(ctx, sess)
	m.initSessionComponents(newSessionID, m.application, sess)

	if sess.Title != "" {
		m.supervisor.SetRunnerTitle(newSessionID, sess.Title)
	}

	m.persistActiveTab(sess.ID)

	return model, tea.Batch(
		switchCmd,
		m.initAndFocusComponents(),
	)
}

// replaceActiveSession replaces the current (empty) tab's session with a loaded one in-place.
// If the loaded session's working directory differs from the runner's current one,
// a fresh runtime is spawned via the supervisor so that tools operate in the correct directory.
func (m *appModel) replaceActiveSession(ctx context.Context, sess *session.Session) (tea.Model, tea.Cmd) {
	activeID := m.supervisor.ActiveID()
	runner := m.supervisor.GetRunner(activeID)
	sessWorkingDir := sess.WorkingDir
	if sessWorkingDir != "" && runner != nil && sessWorkingDir != runner.WorkingDir {
		spawner := m.supervisor.Spawner()
		if spawner == nil {
			return m, notification.ErrorCmd("Cannot restore session: workspace runtime is unavailable")
		}
		newApp, _, spawnCleanup, err := spawner(ctx, sessWorkingDir)
		if err != nil {
			return m, notification.ErrorCmd(fmt.Sprintf("Cannot restore session workspace: %v", err))
		}
		m.supervisor.ReplaceRunnerApp(ctx, activeID, newApp, sessWorkingDir, spawnCleanup)
		m.application = newApp
	}

	m.preparePageReplacement(activeID)
	m.bindTabSession(activeID, sess.ID)
	slog.DebugContext(ctx, "Replacing empty session in-place", "tab_id", activeID, "loaded_session", sess.ID)
	if tab := m.tabs[activeID]; tab != nil && tab.editor != nil {
		tab.editor.Cleanup()
	}

	// Replace the session in the app and rebuild all per-session components.
	m.application.ReplaceSession(ctx, sess)
	m.initSessionComponents(activeID, m.application, sess)
	if !m.ready {
		m.startupContextPage = m.activeTab.chatPage
	}

	if sess.Title != "" {
		m.supervisor.SetRunnerTitle(activeID, sess.Title)
	}

	cmd := m.initAndFocusComponents()
	return m, cmd
}

// handleClearSession resets the current tab by creating a fresh session
// in the same working directory.
func (m *appModel) handleClearSession() (tea.Model, tea.Cmd) {
	activeID := m.supervisor.ActiveID()
	oldPersistedID := m.persistedSessionID(activeID)

	// Cleanup old editor for the active session.
	if tab := m.tabs[activeID]; tab != nil && tab.editor != nil {
		tab.editor.Cleanup()
	}

	// Create a fresh session in the same app, preserving the working dir.
	m.preparePageReplacement(activeID)
	m.application.NewSession()
	newSess := m.application.Session()
	m.bindTabSession(activeID, newSess.ID)

	// Rebuild all per-session UI components.
	m.initSessionComponents(activeID, m.application, newSess)
	m.resetDialogManager()
	m.supervisor.SetRunnerTitle(activeID, "")
	m.activeTab.sessionState.SetSessionTitle("")
	m.activeTab.sessionState.SetPreviousMessage(nil)

	// Update persisted tab to point to the new session.
	if m.persistTabsEnabled() {
		ctx := m.ctx()
		if err := m.tuiStore.UpdateTabSessionID(ctx, oldPersistedID, newSess.ID); err != nil {
			slog.WarnContext(ctx, "Failed to update tab session ID after clear", "error", err)
		}
	}
	m.persistActiveTab(newSess.ID)

	m.reapplyKeyboardEnhancements()

	return m, tea.Batch(
		tea.Sequence(
			m.activeTab.chatPage.Init(),
			m.resizeAll(),
			m.activeTab.editor.Focus(),
		),
		chat.WatchGitBranch(m.activeTab.chatPage),
	)
}

// handleNewSession handles /new. Without a directory argument it keeps the
// generic behavior (configured default or picker); with one it resolves and
// validates the requested directory before spawning there, so an explicit
// argument wins over the configured default.
func (m *appModel) handleNewSession(msg messages.NewSessionMsg) (tea.Model, tea.Cmd) {
	requested := strings.TrimSpace(msg.WorkingDir)
	if requested == "" {
		return m.handleSpawnSession("")
	}
	workingDir, err := m.resolveNewSessionDir(requested)
	if err != nil {
		return m, notification.ErrorCmd("Cannot start a new session: " + err.Error())
	}
	return m.handleSpawnSession(workingDir)
}

// resolveNewSessionDir turns a user-supplied /new argument into an absolute,
// existing directory. ~ and environment variables are expanded; a relative
// path resolves against the active session's working directory rather than
// the process CWD.
func (m *appModel) resolveNewSessionDir(requested string) (string, error) {
	dir := path.ExpandPath(requested)
	if dir == "" {
		return "", fmt.Errorf("%q expands to an empty path", requested)
	}
	if !filepath.IsAbs(dir) {
		var base string
		if runner := m.supervisor.GetRunner(m.supervisor.ActiveID()); runner != nil {
			base = runner.WorkingDir
		}
		dir = filepath.Join(base, dir)
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(abs)
	switch {
	case os.IsNotExist(err):
		return "", fmt.Errorf("%s does not exist", abs)
	case err != nil:
		return "", err
	case !info.IsDir():
		return "", fmt.Errorf("%s is not a directory", abs)
	}
	return abs, nil
}

// handleSpawnSession spawns a new session.
func (m *appModel) handleSpawnSession(workingDir string) (tea.Model, tea.Cmd) {
	// A generic request (no directory) inherits the explicit --working-dir
	// default when one is configured; otherwise ask via the picker.
	if workingDir == "" {
		workingDir = m.defaultNewSessionDir
	}
	if workingDir == "" {
		return m.openWorkingDirPicker()
	}

	// Spawn the new session
	ctx := m.ctx()
	sessionID, err := m.supervisor.SpawnSession(ctx, workingDir)
	if err != nil {
		return m, notification.ErrorCmd("Failed to spawn session: " + err.Error())
	}

	// Persist the new tab (for new tabs, persisted ID == runtime tab ID).
	if m.persistTabsEnabled() {
		if err := m.tuiStore.AddTab(ctx, sessionID, workingDir); err != nil {
			slog.WarnContext(ctx, "Failed to persist new tab", "error", err)
		}
	}

	// Switch to the new session
	return m.handleSwitchTab(sessionID)
}

// openWorkingDirPicker opens the working directory picker dialog.
func (m *appModel) openWorkingDirPicker() (tea.Model, tea.Cmd) {
	var recentDirs, favoriteDirs []string
	if m.tuiStore != nil {
		recentDirs, _ = m.tuiStore.GetRecentDirs(m.ctx(), 10)
		favoriteDirs, _ = m.tuiStore.GetFavoriteDirs(m.ctx())
	}

	// Use the active session's working directory so the picker reflects it
	// instead of the process CWD.
	var sessionWorkingDir string
	if runner := m.supervisor.GetRunner(m.supervisor.ActiveID()); runner != nil {
		sessionWorkingDir = runner.WorkingDir
	}

	return m, core.CmdHandler(dialog.OpenDialogMsg{
		Model: dialog.NewWorkingDirPickerDialog(m.ctx(), recentDirs, favoriteDirs, m.tuiStore, sessionWorkingDir),
	})
}

func (m *appModel) contextShutdownCmd() tea.Cmd {
	return func() tea.Msg {
		go func() {
			<-m.shutdownDone
			m.cleanupManagedResources()
		}()
		return nil
	}
}

// exitFn returns the exit function for this model, falling back to the
// package default when unset.
func (m *appModel) exitFn() func(int) {
	if m.exitFunc != nil {
		return m.exitFunc
	}
	return defaultExitFunc
}

// shutdownTimeoutOrDefault returns the shutdown grace period for this model,
// falling back to the package default when unset.
func (m *appModel) shutdownTimeoutOrDefault() time.Duration {
	if m.shutdownTimeout > 0 {
		return m.shutdownTimeout
	}
	return defaultShutdownTimeout
}

// cleanupManagedResources shuts down resources owned by the top-level TUI
// lifecycle. It is safe to call from both the Bubble Tea event loop (normal
// exit) and the context watcher (external cancellation).
func (m *appModel) cleanupManagedResources() {
	m.cleanupOnce.Do(func() {
		if m.stopMarkdown != nil {
			m.stopMarkdown()
		}
		if m.cancelLogins != nil {
			m.cancelLogins()
		}
		m.theme.shutdown()
		if m.tuiStore != nil {
			_ = m.tuiStore.Close()
		}
		if m.supervisor != nil {
			m.supervisor.Shutdown()
		}
	})
}

// Shutdown releases the resources the TUI owns (theme watcher, tab-state
// store, session supervisor) and returns once they are closed. It is for
// callers that stop the program without going through the exit dialogs —
// notably the tuitest harness, which must have tui_state.db closed before
// t.TempDir removes it (Windows cannot delete an open file). The context
// watcher started by contextShutdownCmd performs the same once-guarded
// cleanup, so calling both is safe: whichever runs second either finds the
// work done or blocks until it is.
func (m *appModel) Shutdown() {
	m.cleanupManagedResources()
}

// cleanupAll cleans up all sessions, editors, and resources. It is invoked
// from several message handlers (ExitSessionMsg, ExitConfirmedMsg, …) and may
// be called more than once on the same model; the entire shutdown sequence is
// once-guarded so repeat calls are no-ops and cannot pile up goroutines on a
// wedged cleanup or arm parallel safety nets.
func (m *appModel) cleanupAll() {
	m.cleanupAllOnce.Do(func() {
		m.layout.composer.motion.Cancel()
		if m.dialogMgr != nil {
			_, _ = m.dialogMgr.Update(dialog.CloseAllDialogsMsg{})
		}
		for _, tab := range m.tabs {
			if tab.editor != nil {
				tab.editor.Cleanup()
			}
		}
		for _, tab := range m.tabs {
			if tab.chatPage != nil {
				chat.Cleanup(tab.chatPage)
			}
		}

		// Shut down managed resources (supervisor, TUI state store) in the
		// background: supervisor.Shutdown stops every session's toolsets, which
		// can block indefinitely (e.g. an MCP toolset wedged behind a broken
		// Docker daemon). Running it synchronously here would freeze the Update
		// loop before tea.Quit is ever returned, leaving the exit confirmation
		// apparently ignored.
		cleanupDone := make(chan struct{})
		go func() {
			defer close(cleanupDone)
			m.cleanupManagedResources()
		}()

		// Safety net: bubbletea's renderer can deadlock on shutdown if stdout
		// is wedged — the final flush re-acquires the mutex that the still
		// blocked previous flush is holding — and the resource cleanup above can
		// likewise stall forever. Race both against a deadline and force-exit if
		// shutdown stalls. Snapshot the program and package globals so they
		// can't race with t.Cleanup. Without a program (tests, exit before
		// SetProgram) there is no renderer to deadlock and no UI left to
		// unblock, so no safety net is armed; the background cleanup still runs.
		program := m.program
		if program == nil {
			return
		}
		m.program = nil
		timeout := m.shutdownTimeoutOrDefault()
		exit := m.exitFn()
		m.safetyNetArmed.Store(true)
		go func() {
			done := make(chan struct{})
			go func() {
				program.Wait()
				close(done)
			}()

			deadline := time.After(timeout)
			for _, ch := range []<-chan struct{}{done, cleanupDone} {
				select {
				case <-ch:
				case <-deadline:
					slog.Warn("Graceful shutdown timed out, forcing exit")
					// ReleaseTerminal grabs the same mutex that's stuck, so
					// fire-and-forget; exit either way.
					go func() { _ = program.ReleaseTerminal() }()
					exit(0)
					return
				}
			}
		}()
	})
}

// openExternalEditor opens the current editor content in an external editor.
func (m *appModel) openExternalEditor() (tea.Model, tea.Cmd) {
	content := m.activeTab.editor.Value()

	// Create a temporary file with the current content
	tmpFile, err := os.CreateTemp("", "cagent-*.md")
	if err != nil {
		return m, notification.ErrorCmd(fmt.Sprintf("Failed to create temp file: %v", err))
	}
	tmpPath := tmpFile.Name()

	if _, err := tmpFile.WriteString(content); err != nil {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath)
		return m, notification.ErrorCmd(fmt.Sprintf("Failed to write temp file: %v", err))
	}
	_ = tmpFile.Close()

	cmd := editorname.Command(tmpPath)

	ed := m.activeTab.editor
	return m, execTerminalProcess(cmd, externalEditorCallback(ed, tmpPath))
}

// externalEditorCallback builds the tea.ExecProcess callback that reads the
// edited temp file back into the editor once the external editor exits.
func externalEditorCallback(ed editor.Editor, tmpPath string) func(error) tea.Msg {
	return func(err error) tea.Msg {
		if err != nil {
			os.Remove(tmpPath)
			return notification.ShowMsg{Text: fmt.Sprintf("Editor error: %v", err), Type: notification.TypeError}
		}

		updatedContent, readErr := os.ReadFile(tmpPath)
		os.Remove(tmpPath)

		if readErr != nil {
			return notification.ShowMsg{Text: fmt.Sprintf("Failed to read edited file: %v", readErr), Type: notification.TypeError}
		}

		// Trim trailing newline that editors often add
		c := strings.TrimSuffix(string(updatedContent), "\n")

		if strings.TrimSpace(c) == "" {
			ed.SetValue("")
		} else {
			ed.SetValue(c)
		}

		// Ctrl+g works from any panel, so make sure the editor has focus:
		// otherwise Enter goes to the content panel and the edited text is
		// never sent (or queued while the agent is working).
		return messages.RequestFocusMsg{Target: messages.PanelEditor}
	}
}
