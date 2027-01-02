package tui

import (
	"fmt"
	"log/slog"
	"os"
	goruntime "runtime"
	"strings"

	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"

	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/tui/animation"
	"github.com/docker/docker-agent/pkg/tui/components/editor"
	"github.com/docker/docker-agent/pkg/tui/components/notification"
	"github.com/docker/docker-agent/pkg/tui/components/spinner"
	"github.com/docker/docker-agent/pkg/tui/core"
	"github.com/docker/docker-agent/pkg/tui/dialog"
	"github.com/docker/docker-agent/pkg/tui/internal/termfeatures"
	"github.com/docker/docker-agent/pkg/tui/messages"
	"github.com/docker/docker-agent/pkg/tui/page/chat"
	"github.com/docker/docker-agent/pkg/tui/service"
	"github.com/docker/docker-agent/pkg/tui/styles"
)

func (m *appModel) routeRuntimeAndAnimationMsg(msg tea.Msg) (tea.Model, tea.Cmd, bool) {
	switch msg := msg.(type) {
	case messages.RoutedMsg:
		model, cmd := m.handleRoutedMsg(msg)
		return model, cmd, true

	case chat.GlobalMsg:
		tab := m.tabs[msg.TabID]
		if tab == nil || tab.chatPage != msg.Origin {
			return m, nil, true
		}
		runner := m.supervisor.GetRunner(msg.TabID)
		if runner == nil || runner.App != msg.Application {
			return m, nil, true
		}
		model, cmd := m.Update(msg.Inner)
		return model, cmd, true

	case animation.TickMsg:
		model, cmd := m.handleAnimationTick(msg)
		return model, cmd, true

	case *runtime.TeamInfoEvent:
		m.activeTab.sessionState.SetAvailableAgents(msg.AvailableAgents)
		if msg.CurrentAgent != "" {
			m.activeTab.sessionState.SetCurrentAgentName(msg.CurrentAgent)
		}
		model, cmd := m.forwardChat(msg)
		return model, cmd, true

	case *runtime.AgentInfoEvent:
		m.activeTab.sessionState.SetCurrentAgentName(msg.AgentName)
		m.application.TrackCurrentAgentModel(msg.Model)
		model, cmd := m.forwardChat(msg)
		return model, cmd, true

	case *runtime.SessionTitleEvent:
		if msg.Title != "" && !m.activeTab.sessionState.ApplyTitleEvent(msg) {
			return m, nil, true
		}
		model, cmd := m.forwardChat(msg)
		return model, cmd, true

	case *runtime.PlanChangedEvent:
		model, cmd := m.handlePlanChangedEvent(msg)
		return model, cmd, true

	case *runtime.TokenUsageEvent, *runtime.EvaluationUsageEvent, *runtime.BackgroundAgentStatusEvent:
		model, cmd := m.forwardChat(msg)
		return model, cmd, true
	}

	return m, nil, false
}

func (m *appModel) handleAnimationTick(msg animation.TickMsg) (tea.Model, tea.Cmd) {
	accepted, ok := m.ar.Accept(msg)
	if !ok {
		return m, nil
	}
	msg = accepted
	m.layout.composerGrip.Tick(msg)
	if m.tabBar != nil {
		m.tabBar.TickHover(msg)
	}
	cmds := []tea.Cmd{m.updateChatCmd(msg), m.updateDialogCmd(msg), m.tickComposerHeight(msg)}
	if bar := m.attachmentBar(); bar != nil {
		bar.Tick(msg)
	}
	if m.layout.contextBar != nil {
		m.layout.contextBar.Update(msg)
	}
	// Update working spinner
	if m.leanMode && m.activeTab.chatPage.IsWorking() {
		model, cmd := m.workingSpinner.Update(msg)
		m.workingSpinner = model.(spinner.Spinner)
		cmds = append(cmds, cmd)
	}
	// Root-owned title and tab indicators are time-based rather than stateful
	// children, so include their rendered frame boundaries in the shared
	// dirty decision.
	before, after := msg.ElapsedBounds()
	if m.activeTab.chatPage.IsWorking() && animation.Chat.FrameIndexAt(before) != animation.Chat.FrameIndexAt(after) {
		msg.MarkDirty()
	}
	if m.supervisor != nil {
		if tabs, _ := m.supervisor.GetTabs(); anyRunningTab(tabs) && animation.TabBusy.FrameIndexAt(before) != animation.TabBusy.FrameIndexAt(after) {
			msg.MarkDirty()
		}
	}
	updated, notificationCmd := m.notification.Update(msg)
	m.notification = updated
	cmds = append(cmds, notificationCmd, m.ar.Continue())
	if msg.Dirty() {
		m.view.invalidate()
	}
	return m, tea.Batch(cmds...)
}

func (m *appModel) routeTerminalAndInputMsg(msg tea.Msg) (tea.Model, tea.Cmd, bool) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		if m.imageWriter != nil {
			m.imageWriter.Invalidate()
		}
		cmd := m.handleWindowResize(msg.Width, msg.Height)
		return m, cmd, true

	case terminalExecMsg:
		// Hosts without the handoff filter still run the original process.
		return m, func() tea.Msg { return msg.exec }, true

	case tea.SuspendMsg:
		if goruntime.GOOS == "windows" || m.view.paneHidden {
			return m, nil, true
		}
		cmd := m.ar.Resume()
		return m, cmd, true

	case tea.BlurMsg:
		m.resetResizeGrips()
		m.terminalFocus = terminalBlurred
		if m.tabBar != nil {
			m.tabBar.CancelHover()
		}
		return m, nil, true

	case tea.FocusMsg:
		// Focus proves visibility and supersedes any in-flight tmux snapshot.
		m.visibilityGeneration++
		resume := m.setPaneHidden(false)
		// Filter spurious FocusMsg: RestoreTerminal re-enables focus
		// reporting which delivers a FocusMsg even when we never blurred.
		if m.terminalFocus == terminalFocused {
			return m, resume, true
		}
		m.terminalFocus = terminalFocused

		cmds := []tea.Cmd{resume}
		if styles.AutoThemeEnabled() {
			// Terminals without mode 2031 can still flip their appearance
			// while we're in the background; re-query on focus so the auto
			// theme catches up.
			cmds = append(cmds, tea.RequestBackgroundColor)
		}
		if m.dockerDesktop && m.program != nil {
			// Docker Desktop: the terminal may have lost all mode state (alt
			// screen, mouse tracking, keyboard enhancements, background
			// color, etc.). A full release/restore cycle re-emits every mode
			// sequence and forces a complete repaint.
			cmds = append(cmds, func() tea.Msg {
				_ = m.program.ReleaseTerminal()
				_ = m.program.RestoreTerminal()
				return nil
			})
		}
		return m, tea.Batch(cmds...), true

	case tea.BackgroundColorMsg:
		model, cmd := m.handleColorSchemeChange(msg.IsDark())
		return model, cmd, true

	// DEC mode 2031 color-scheme reports. bubbletea passes these ultraviolet
	// events through untyped, so they are matched here directly.
	case uv.DarkColorSchemeEvent:
		model, cmd := m.handleColorSchemeChange(true)
		return model, cmd, true

	case uv.LightColorSchemeEvent:
		model, cmd := m.handleColorSchemeChange(false)
		return model, cmd, true

	case tea.KeyboardEnhancementsMsg:
		m.keyboardEnhancements = &msg
		m.keyboardEnhancementsSupported = msg.Flags != 0 || termfeatures.SupportsModifiedEnter(os.Getenv)
		m.statusBar.InvalidateCache()
		return m, tea.Batch(m.updateChatCmd(msg), m.updateEditorCmd(msg)), true

	case tea.KeyPressMsg:
		model, cmd := m.handleKeyPress(msg)
		return model, cmd, true

	case tea.PasteMsg:
		if m.dialogMgr.Open() {
			model, cmd := m.forwardDialog(msg)
			return model, cmd, true
		}
		// When inline editing a past message, forward paste to the chat page
		// so the messages component can insert content into the inline textarea.
		if m.activeTab.chatPage.IsInlineEditing() {
			model, cmd := m.forwardChat(msg)
			return model, cmd, true
		}
		// Forward paste to editor
		model, cmd := m.forwardEditor(msg)
		return model, cmd, true

	case editor.ClipboardMsg:
		model, cmd := m.routeClipboard(msg)
		return model, cmd, true

	case tea.MouseClickMsg:
		model, cmd := m.handleMouseClick(msg)
		return model, cmd, true

	case tea.MouseMotionMsg:
		model, cmd := m.handleMouseMotion(msg)
		return model, cmd, true

	case tea.MouseReleaseMsg:
		model, cmd := m.handleMouseRelease(msg)
		return model, cmd, true

	case messages.WheelCoalescedMsg:
		model, cmd := m.handleWheelCoalesced(msg)
		return model, cmd, true

	case messages.RequestFocusMsg:
		switch msg.Target {
		case messages.PanelMessages:
			focusCmd := m.setPanelFocus(PanelContent)
			if msg.ClickX != 0 || msg.ClickY != 0 {
				return m, tea.Batch(focusCmd, m.activeTab.chatPage.FocusMessageAt(msg.ClickX, msg.ClickY)), true
			}
			if focusCmd != nil {
				return m, focusCmd, true
			}
			cmd := m.activeTab.chatPage.FocusMessages()
			return m, cmd, true
		case messages.PanelSidebarTitle:
			m.setPanelFocus(PanelContent)
			m.activeTab.chatPage.BlurMessages()
			return m, nil, true
		case messages.PanelEditor:
			if m.focusedPanel != PanelEditor {
				cmd := m.setPanelFocus(PanelEditor)
				return m, cmd, true
			}
			cmd := m.syncComposerHeight()
			return m, cmd, true
		}
		return m, nil, true

	case messages.WorkingStateChangedMsg:
		model, cmd := m.handleWorkingStateChanged(msg)
		return model, cmd, true

	case messages.InvalidateStatusBarMsg:
		m.statusBar.InvalidateCache()
		return m, nil, true

	case messages.BellMsg:
		// Ring the terminal bell to alert the user that an inactive tab needs attention.
		// The BEL character (\a) is written to stderr which is typically the terminal.
		_, _ = fmt.Fprint(os.Stderr, "\a")
		return m, nil, true
	}

	return m, nil, false
}

func (m *appModel) routeDialogAndOverlayMsg(msg tea.Msg) (tea.Model, tea.Cmd, bool) {
	switch msg := msg.(type) {
	case dialog.OpenDialogMsg:
		if !m.leanMode && dialog.IsHelpDialog(msg.Model) && m.dialogMgr.HasDialog(dialog.IsHelpDialog) {
			return m, nil, true
		}
		if dialog.IsAuthDialog(msg.Model) {
			if cmd, blocked := m.rejectAuthDialogOpen(msg.Model); blocked {
				return m, cmd, true
			}
		}
		m.cancelSidebarPlanEdit()
		model, cmd := m.forwardDialog(msg)
		return model, cmd, true

	case dialog.CloseDialogMsg:
		if msg.ElicitationID != "" {
			prompt, ok := m.dialogMgr.TopBackgroundEvent().(*runtime.ElicitationRequestEvent)
			if !ok || prompt.ElicitationID != msg.ElicitationID {
				return m, nil, true
			}
		}
		if m.programStatus != nil {
			m.activeTab.programStatus.Resolve(m.dialogMgr.TopBackgroundEvent())
		}
		model, cmd := m.forwardDialog(msg)
		return model, cmd, true

	case dialog.ClosePlanDetailMsg,
		dialog.CloseLoginDialogMsg,
		dialog.CloseLogoutDialogMsg,
		dialog.PlanBrowserDataMsg,
		dialog.PlanDetailDataMsg:
		model, cmd := m.forwardDialog(msg)
		return model, cmd, true

	case dialog.ExitConfirmedMsg:
		m.clearProgramResume()
		m.cleanupAll()
		quit := m.quitCmd()
		return m, quit, true

	case dialog.RuntimeResumeMsg:
		m.application.Resume(msg.Request)
		return m, nil, true

	case dialog.MultiChoiceResultMsg:
		if msg.DialogID == dialog.ToolRejectionDialogID {
			if msg.Result.IsCancelled {
				return m, nil, true
			}
			resumeMsg := dialog.HandleToolRejectionResult(msg.Result)
			if resumeMsg != nil {
				return m, tea.Sequence(
					core.CmdHandler(dialog.CloseDialogMsg{}),
					core.CmdHandler(*resumeMsg),
				), true
			}
		}
		return m, nil, true

	case messages.StartTourMsg:
		model, cmd := m.handleStartTour()
		return model, cmd, true

	case messages.TourFinishedMsg:
		model, cmd := m.handleTourFinished(msg.Completed)
		return model, cmd, true

	case dialog.TourOfferResultMsg:
		model, cmd := m.handleTourOfferResult(msg.Choice)
		return model, cmd, true

	case notificationCopiedMsg:
		m.notification = m.notification.MarkCopied(msg.ID)
		return m, nil, true

	case notification.ShowMsg, notification.HideMsg, notification.DismissMsg, notification.AutoHideMsg:
		updated, cmd := m.notification.Update(msg)
		m.notification = updated
		return m, cmd, true
	}

	return m, nil, false
}

func (m *appModel) routeSessionAndTabMsg(msg tea.Msg) (tea.Model, tea.Cmd, bool) {
	switch msg := msg.(type) {
	case messages.TabsUpdatedMsg:
		// Subscription and lifecycle notifications may arrive out of order.
		cmd := m.refreshTabs()
		return m, cmd, true

	case messages.SpawnSessionMsg:
		model, cmd := m.handleSpawnSession(msg.WorkingDir)
		return model, cmd, true

	case messages.SwitchTabMsg:
		model, cmd := m.handleSwitchTab(msg.SessionID)
		return model, cmd, true

	case messages.CloseTabMsg:
		model, cmd := m.handleCloseTab(msg.SessionID)
		return model, cmd, true

	case messages.ReorderTabMsg:
		m.handleReorderTab(msg)
		return m, nil, true

	case messages.ToggleSidebarMsg:
		if m.hideSidebar {
			return m, nil, true
		}
		if m.persistTabsEnabled() {
			persistedID := m.persistedSessionID(m.supervisor.ActiveID())
			if err := m.tuiStore.ToggleSidebarCollapsed(m.ctx(), persistedID); err != nil {
				slog.Warn("Failed to persist sidebar collapsed state", "error", err)
			}
		}
		return m, nil, true

	case messages.NewSessionMsg:
		// /new spawns a new tab when a session spawner is configured.
		model, cmd := m.handleNewSession(msg)
		return model, cmd, true

	case messages.ClearSessionMsg:
		// /clear resets the current tab with a fresh session in the same working dir.
		model, cmd := m.handleClearSession()
		return model, cmd, true

	case messages.ExitSessionMsg:
		// If multiple tabs are open, close only the current tab instead of
		// quitting the entire application (see #2373).
		if m.supervisor != nil && m.supervisor.Count() > 1 {
			model, cmd := m.handleCloseTab(m.supervisor.ActiveID())
			return model, cmd, true
		}
		m.clearProgramResume()
		m.cleanupAll()
		quit := m.quitCmd()
		return m, quit, true

	case messages.ExitAfterFirstResponseMsg:
		m.cleanupAll()
		quit := m.quitCmd()
		return m, quit, true

	case messages.OpenSessionBrowserMsg:
		model, cmd := m.handleOpenSessionBrowser()
		return model, cmd, true

	case messages.LoadSessionMsg:
		model, cmd := m.handleLoadSession(msg.SessionID)
		return model, cmd, true

	case messages.BranchFromEditMsg:
		model, cmd := m.handleBranchFromEdit(msg)
		return model, cmd, true

	case messages.ForkSessionMsg:
		model, cmd := m.handleForkSession()
		return model, cmd, true

	case messages.AskSideQuestionMsg:
		model, cmd := m.handleAskSideQuestion(msg.Question)
		return model, cmd, true

	case messages.RestorePendingMessagesMsg:
		model, cmd := m.restorePendingDraft(m.activeTab, msg)
		return model, cmd, true

	case messages.StartupPromptsMsg:
		model, cmd := m.handleStartupPrompts(msg)
		return model, cmd, true

	case startupDialogMsg:
		if deferred, cmd := m.deferStartupAction(msg.sessionID, msg, msg.count); deferred {
			return m, cmd, true
		}
		model, cmd := m.Update(msg.open)
		return model, cmd, true

	case startupCommandMsg:
		model, cmd := m.handleStartupCommand(msg)
		return model, cmd, true

	case messages.SendMsg:
		// Forward send messages to the active content view
		if m.history != nil && !msg.BypassQueue {
			// Input history persists text only. Keep queued messages intact for Alt+Up.
			content := msg.Content
			for _, att := range msg.Attachments {
				if len(att.Data) > 0 && att.Placeholder != "" {
					content = strings.ReplaceAll(content, att.Placeholder, "["+att.Name+" unavailable, paste again]")
				}
			}
			_ = m.history.Add(content)
		}
		model, cmd := m.forwardChat(msg)
		return model, cmd, true

	case messages.InsertFileRefMsg:
		if err := m.activeTab.editor.AttachFile(msg.FilePath); err != nil {
			slog.Warn("failed to attach file", "path", msg.FilePath, "error", err)
			return m, nil, true
		}
		return m, tea.Batch(notification.SuccessCmd("File attached: "+msg.FilePath), m.syncComposerHeight()), true

	case messages.ClearQueueMsg:
		model, cmd := m.forwardChat(msg)
		return model, cmd, true

	case messages.CompactSessionMsg:
		model, cmd := m.handleCompactSession(msg)
		return model, cmd, true

	case messages.CopySessionToClipboardMsg:
		model, cmd := m.handleCopySessionToClipboard()
		return model, cmd, true

	case messages.CopyLastResponseToClipboardMsg:
		model, cmd := m.handleCopyLastResponseToClipboard()
		return model, cmd, true

	case messages.UndoSnapshotMsg:
		model, cmd := m.handleUndoSnapshot()
		return model, cmd, true

	case messages.ShowSnapshotsDialogMsg:
		model, cmd := m.handleShowSnapshotsDialog()
		return model, cmd, true

	case messages.ResetSnapshotMsg:
		model, cmd := m.handleResetSnapshot(msg.Keep)
		return model, cmd, true

	case messages.EvalSessionMsg:
		model, cmd := m.handleEvalSession(msg.Filename)
		return model, cmd, true

	case messages.ExportSessionMsg:
		model, cmd := m.handleExportSession(msg.Filename)
		return model, cmd, true

	case messages.ToggleSessionStarMsg:
		sessionID := msg.SessionID
		if sessionID == "" {
			if sess := m.application.Session(); sess != nil {
				sessionID = sess.ID
			} else {
				return m, nil, true
			}
		}
		model, cmd := m.handleToggleSessionStar(sessionID)
		return model, cmd, true

	case messages.DeleteSessionMsg:
		model, cmd := m.handleDeleteSession(msg.SessionID)
		return model, cmd, true

	case messages.SetSessionTitleMsg:
		model, cmd := m.handleSetSessionTitle(msg.Title)
		return model, cmd, true

	case messages.RegenerateTitleMsg:
		model, cmd := m.handleRegenerateTitle()
		return model, cmd, true
	}

	return m, nil, false
}

func (m *appModel) routeCommandAndPickerMsg(msg tea.Msg) (tea.Model, tea.Cmd, bool) {
	switch msg := msg.(type) {
	case messages.OpenLoginDialogMsg:
		model, cmd := m.handleOpenLoginDialog(msg.Provider)
		return model, cmd, true

	case messages.OpenLogoutDialogMsg:
		model, cmd := m.handleOpenLogoutDialog(msg.Provider, nil)
		return model, cmd, true

	case messages.SwitchAgentMsg:
		model, cmd := m.handleSwitchAgent(msg.AgentName)
		return model, cmd, true

	case messages.ShowAgentDetailsMsg:
		model, cmd := m.handleShowAgentDetails(msg.AgentName)
		return model, cmd, true

	case messages.ToggleYoloMsg:
		model, cmd := m.handleToggleYolo()
		return model, cmd, true

	case messages.TogglePauseMsg:
		model, cmd := m.handleTogglePause()
		return model, cmd, true

	case messages.ToggleHideToolResultsMsg:
		model, cmd := m.handleToggleHideToolResults()
		return model, cmd, true

	case messages.ToggleSplitDiffMsg:
		model, cmd := m.handleToggleSplitDiff()
		return model, cmd, true

	case messages.ShowCostDialogMsg:
		model, cmd := m.handleShowCostDialog()
		return model, cmd, true

	case messages.ShowContextDialogMsg:
		model, cmd := m.handleShowContextDialog()
		return model, cmd, true

	case messages.DropAttachedFileMsg:
		model, cmd := m.handleDropAttachedFile(msg.Path)
		return model, cmd, true

	case messages.ShowPermissionsDialogMsg:
		model, cmd := m.handleShowPermissionsDialog()
		return model, cmd, true

	case messages.ShowToolsDialogMsg:
		model, cmd := m.handleShowToolsDialog()
		return model, cmd, true

	case messages.ShowSkillsDialogMsg:
		model, cmd := m.handleShowSkillsDialog()
		return model, cmd, true

	case messages.RestartToolsetMsg:
		model, cmd := m.handleRestartToolset(msg.Name)
		return model, cmd, true

	case messages.AgentCommandMsg:
		model, cmd := m.handleAgentCommand(msg.Command)
		return model, cmd, true

	case messages.StartShellMsg:
		model, cmd := m.startShell()
		return model, cmd, true

	case messages.ShowMCPPromptInputMsg:
		model, cmd := m.handleShowMCPPromptInput(msg.PromptName, msg.PromptInfo)
		return model, cmd, true

	case messages.MCPPromptMsg:
		model, cmd := m.handleMCPPrompt(msg.PromptName, msg.Arguments)
		return model, cmd, true

	case messages.ShowPlanBrowserMsg:
		model, cmd := m.handleShowPlanBrowser()
		return model, cmd, true

	case messages.RefreshPlansMsg:
		model, cmd := m.handleRefreshPlans()
		return model, cmd, true

	case messages.OpenPlanDetailMsg:
		model, cmd := m.handleOpenPlanDetail(msg.Ref)
		return model, cmd, true

	case messages.ExportPlanMsg:
		model, cmd := m.handleExportPlan(msg.Ref)
		return model, cmd, true

	case messages.SetPlanStatusMsg:
		model, cmd := m.handleSetPlanStatus(msg)
		return model, cmd, true

	case messages.DeletePlanMsg:
		model, cmd := m.handleDeletePlan(msg)
		return model, cmd, true

	case messages.CreatePlanMsg:
		model, cmd := m.handleCreatePlan(msg.Name)
		return model, cmd, true

	case messages.EditPlanMsg:
		model, cmd := m.handleEditPlan(msg)
		return model, cmd, true

	case messages.EditSidebarPlanMsg:
		model, cmd := m.handleEditSidebarPlan(msg)
		return model, cmd, true

	case planEditorClosedMsg:
		model, cmd := m.handlePlanEditorClosed(msg)
		return model, cmd, true

	// Outcomes of the asynchronous plan persistence commands.
	case planStatusResultMsg:
		model, cmd := m.handlePlanStatusResult(msg)
		return model, cmd, true

	case planDeleteResultMsg:
		model, cmd := m.handlePlanDeleteResult(msg)
		return model, cmd, true

	case planWriteResultMsg:
		model, cmd := m.handlePlanWriteResult(msg)
		return model, cmd, true

	// Outcomes of the asynchronous plan read commands.
	case planBrowserLoadedMsg:
		model, cmd := m.handlePlanBrowserLoaded(msg)
		return model, cmd, true

	case planRefreshedMsg:
		model, cmd := m.handlePlanRefreshed(msg)
		return model, cmd, true

	case planDetailLoadedMsg:
		model, cmd := m.handlePlanDetailLoaded(msg)
		return model, cmd, true

	case planEditReadyMsg:
		model, cmd := m.handlePlanEditReady(msg)
		return model, cmd, true

	case planExportResultMsg:
		model, cmd := m.handlePlanExportResult(msg)
		return model, cmd, true

	case messages.OpenModelPickerMsg:
		model, cmd := m.handleOpenModelPicker()
		return model, cmd, true

	case messages.RefreshModelPickerMsg:
		if !dialog.MatchesModelPickerOrigin(m.dialogMgr.TopDialog(), msg.Origin) {
			return m, nil, true
		}
		_, closeCmd := m.dialogMgr.Update(dialog.CloseDialogMsg{})
		model, refreshCmd := m.handleRefreshModelPicker(msg.Query)
		return model, tea.Batch(closeCmd, refreshCmd), true

	case modelPickerRefreshResult:
		if m.tabs[msg.tabID] != m.activeTab || m.activeTab.chatPage != msg.origin || m.application != msg.application {
			return m, nil, true
		}
		model, cmd := m.handleModelPickerRefreshed(msg)
		return model, cmd, true

	case modelPickerRefreshEffect:
		if m.tabs[msg.tabID] != m.activeTab || m.activeTab.chatPage != msg.origin || m.application != msg.application {
			return m, nil, true
		}
		model, cmd := m.Update(msg.inner)
		return model, cmd, true

	case messages.ChangeModelMsg:
		model, cmd := m.handleChangeModel(msg.ModelRef)
		return model, cmd, true

	case messages.SetThinkingLevelMsg:
		model, cmd := m.handleSetThinkingLevel(msg.Level)
		return model, cmd, true

	case messages.OpenThemePickerMsg:
		model, cmd := m.handleOpenThemePicker()
		return model, cmd, true

	case messages.ChangeThemeMsg:
		model, cmd := m.handleChangeTheme(msg.ThemeRef)
		return model, cmd, true

	case messages.ThemePreviewMsg:
		model, cmd := m.handleThemePreview(msg.ThemeRef)
		return model, cmd, true

	case messages.ThemeCancelPreviewMsg:
		model, cmd := m.handleThemeCancelPreview(msg.OriginalRef)
		return model, cmd, true

	case messages.ThemeChangedMsg:
		model, cmd := m.applyThemeChanged()
		return model, cmd, true

	case messages.MarkdownTransformedMsg:
		model, cmd := m.handleMarkdownTransformed()
		return model, cmd, true

	case messages.ThemeFileChangedMsg:
		model, cmd := m.handleThemeFileChanged(msg.ThemeRef)
		return model, tea.Batch(cmd, m.waitForThemeChange()), true

	case messages.OpenSettingsDialogMsg:
		model, cmd := m.handleOpenSettingsDialog()
		return model, cmd, true

	case messages.PreviewLayoutMsg:
		model, cmd := m.applyLayoutSettings(msg.Layout)
		return model, cmd, true

	case messages.ApplySettingsMsg:
		model, cmd := m.handleApplySettings(msg)
		return model, cmd, true

	case messages.CancelLayoutPreviewMsg:
		m.applyVisibleReplies(msg.OriginalVisibleReplies)
		model, cmd := m.applyLayoutSettings(msg.Original)
		return model, cmd, true

	case messages.PreviewVisibleRepliesMsg:
		m.applyVisibleReplies(msg.Policy)
		return m, nil, true

	case messages.AttachFileMsg:
		model, cmd := m.handleAttachFile(msg.FilePath)
		return model, cmd, true

	case messages.SendAttachmentMsg:
		model, cmd := m.forwardChat(msg)
		return model, cmd, true

	case messages.OpenURLMsg:
		model, cmd := m.handleOpenURL(msg.URL)
		return model, cmd, true

	case messages.ElicitationResponseMsg:
		model, cmd := m.handleElicitationResponse(msg.Action, msg.Content, msg.ElicitationID)
		return model, cmd, true
	}

	return m, nil, false
}

func (m *appModel) restorePendingDraft(tab *tabModel, msg messages.RestorePendingMessagesMsg) (tea.Model, tea.Cmd) {
	if tab == nil || tab.editor == nil {
		return m, nil
	}
	_, _ = tab.editor.Update(msg)
	if tab != m.activeTab {
		return m, nil
	}
	return m, tea.Batch(m.setPanelFocus(PanelEditor), tab.editor.Focus(), m.syncComposerHeight())
}

// handleRoutedMsg processes messages routed to specific sessions.
func (m *appModel) handleRoutedMsg(msg messages.RoutedMsg) (tea.Model, tea.Cmd) {
	// A warning rejected by any routing guard remains pending at its owner.
	if warning, ok := msg.Inner.(*runtime.WarningEvent); ok {
		defer warning.RejectAppBudgetWarning()
	}
	if msg.Valid != nil && !msg.Valid() {
		return m, nil
	}
	runner := m.supervisor.GetRunner(msg.SessionID)
	if runner != nil && !runner.App.IsCurrentOperation(msg.Inner) {
		return m, nil
	}
	if msg.Scope != nil && (runner == nil || runner.Scope != msg.Scope) {
		return m, nil
	}
	activeID := m.supervisor.ActiveID()

	if warning, ok := msg.Inner.(*runtime.WarningEvent); ok && warning.IsBudgetWarning() {
		if msg.SessionID != activeID || runner == nil || runner.App == nil {
			// Hidden pages suppress visible notification commands. Leave this
			// warning pending for its owner instead of accepting a dropped toast.
			return m, nil
		}
		sess := runner.App.Session()
		if sess == nil || warning.BudgetWarningOwner() != sess.ID || !warning.AcknowledgeAppBudgetWarning() {
			return m, nil
		}
		text := warning.Message
		if warning.SessionID != "" && warning.SessionID != sess.ID {
			label := warning.AgentName
			if label == "" {
				label = "sub-agent"
			}
			text = label + ": " + text
		}
		// Set the visible notification synchronously after owner validation.
		// An asynchronous WarningCmd could run after another tab switch.
		updated, cmd := m.notification.Update(notification.ShowMsg{Text: text, Type: notification.TypeWarning})
		m.notification = updated
		return m, cmd
	}

	if msg.SessionID == activeID {
		// Active session: forward through Update for full processing (spinners, cmds, etc.)
		return m.Update(msg.Inner)
	}

	// Background session: update its chat page directly so streaming content accumulates.
	// Only tab-local work and global effects are dispatched for hidden pages.
	tab := m.tabs[msg.SessionID]
	if tab == nil && runner != nil {
		tab = m.ensureTab(msg.SessionID)
	}
	if restore, ok := msg.Inner.(messages.RestorePendingMessagesMsg); ok {
		return m.restorePendingDraft(tab, restore)
	}
	stateCmd := m.applyTabEvent(tab, msg.Inner)
	if tab == nil || tab.chatPage == nil {
		// A live tab may report usage before its first page is mounted. Cold
		// tabs instead get their own startup snapshot after loading.
		if tab != nil && runner != nil && runner.App != nil && runner.App.Session() != nil && tab.pendingRestore == nil {
			if usage, ok := msg.Inner.(*runtime.TokenUsageEvent); ok &&
				usage.SessionID != "" && usage.SessionID == runner.App.Session().ID &&
				usage.Usage != nil && (usage.Usage.ContextLength > 0 || usage.Usage.ContextLimit > 0) {
				tab.pendingUsage = usage
			}
		}
		return m, stateCmd
	}

	// Update session state for inactive sessions
	if event, isRuntimeEvent := msg.Inner.(runtime.Event); isRuntimeEvent {
		if sessionState := tab.sessionState; sessionState != nil {
			// Background lifecycle and usage do not change the selected agent.
			switch ev := msg.Inner.(type) {
			case *runtime.TokenUsageEvent, *runtime.EvaluationUsageEvent, *runtime.BackgroundAgentStatusEvent:
			case *runtime.TeamInfoEvent:
				sessionState.SetAvailableAgents(ev.AvailableAgents)
				if ev.CurrentAgent != "" {
					sessionState.SetCurrentAgentName(ev.CurrentAgent)
				}
			case *runtime.AgentInfoEvent:
				if ev.AgentName != "" {
					sessionState.SetCurrentAgentName(ev.AgentName)
				}
				if runner != nil && runner.App != nil {
					runner.App.TrackCurrentAgentModel(ev.Model)
				}
			default:
				if agentName := event.GetAgentName(); agentName != "" {
					sessionState.SetCurrentAgentName(agentName)
				}
			}
			m.applyPauseEvent(sessionState, msg.Inner)
		}
	}

	page, effects := tab.chatPage.UpdateEffects(msg.Inner)
	tab.chatPage = page

	// Shared plan mutations refresh visible sidebars and dialogs, regardless of origin.
	if _, isPlanChange := msg.Inner.(*runtime.PlanChangedEvent); isPlanChange && m.planDataVisible() {
		effects.Global = tea.Batch(effects.Global, m.planRefreshCmd(false))
	}
	return m, tea.Batch(stateCmd, effects.Cmd(false))
}

// applyPauseEvent advances a session's pause indicator in response to runtime
// events. The runtime emits a PausedEvent when the loop reaches an
// iteration boundary and blocks, which flips a pending "Pausing…" state to
// "Paused". A stream that stops while still "Pausing…" (e.g. the agent
// happened to finish its final turn before re-entering the loop) is likewise
// resolved to "Paused", since /pause stays armed for the next run. The arm/
// disarm transitions themselves are driven by handleTogglePause.
func (m *appModel) applyPauseEvent(ss *service.SessionState, msg tea.Msg) {
	if ss == nil {
		return
	}
	switch msg.(type) {
	case *runtime.PausedEvent:
		if ss.PauseState() != service.PauseNone {
			ss.SetPauseState(service.PausePaused)
		}
	case *runtime.StreamStoppedEvent:
		if ss.PauseState() == service.PausePausing {
			ss.SetPauseState(service.PausePaused)
		}
	}
}

// handleWorkingStateChanged updates the editor and lean-mode activity indicator.
func (m *appModel) handleWorkingStateChanged(msg messages.WorkingStateChangedMsg) (tea.Model, tea.Cmd) {
	var cmds []tea.Cmd

	// Update editor working state
	cmds = append(cmds, m.activeTab.editor.SetWorking(msg.Working), m.syncComposerHeight())

	// Start/stop working spinner
	if m.leanMode && msg.Working {
		cmds = append(cmds, m.workingSpinner.Init())
	} else {
		m.workingSpinner.Stop()
	}

	return m, tea.Batch(cmds...)
}
