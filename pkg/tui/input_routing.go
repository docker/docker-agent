package tui

import (
	"image"

	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"

	"github.com/docker/docker-agent/pkg/tui/components/editor"
	"github.com/docker/docker-agent/pkg/tui/core"
	"github.com/docker/docker-agent/pkg/tui/core/input"
	"github.com/docker/docker-agent/pkg/tui/dialog"
	"github.com/docker/docker-agent/pkg/tui/messages"
	"github.com/docker/docker-agent/pkg/tui/page/chat"
)

var sidebarPlanCancelKey = key.NewBinding(key.WithKeys("esc"))

// lockModifiers are the keyboard lock states (Caps/Num/Scroll Lock). They ride
// along in a key event's modifier set under the Kitty protocol but must be
// ignored when matching shortcuts, since whether Caps Lock is on has no bearing
// on whether the user pressed ctrl+1.
const lockModifiers = tea.ModCapsLock | tea.ModNumLock | tea.ModScrollLock

// reapplyKeyboardEnhancements forwards the cached keyboard enhancements message
// to the active chat page and editor so new/replaced instances pick up the
// terminal's key disambiguation support.
func (m *appModel) reapplyKeyboardEnhancements() {
	if m.keyboardEnhancements == nil {
		return
	}
	_ = m.updateChatCmd(*m.keyboardEnhancements)
	_ = m.updateEditorCmd(*m.keyboardEnhancements)
}

// syncInputCursor supplies the input with the app's visibility/focus decision.
// Timing and delivery to the individual input do not depend on screen updates.
func (m *appModel) syncInputCursor() tea.Cmd {
	var current input.Cursor
	if !m.view.paneHidden && m.terminalFocus != terminalBlurred {
		switch {
		case m.dialogMgr != nil && m.dialogMgr.Open():
			current = input.CursorOf(m.dialogMgr.TopDialog())
		case m.focusedPanel == PanelEditor:
			current = input.CursorOf(m.activeTab.editor)
		case m.focusedPanel == PanelContent:
			current = input.CursorOf(m.activeTab.chatPage)
		}
	}
	if current != nil && !current.Focused() {
		current = nil
	}
	cmd := input.Expose(m.exposedInput, current)
	if m.exposedInput != current {
		m.exposedInput = current
		m.view.invalidate()
	}
	return cmd
}

// handleKeyPress handles all keyboard input with proper priority routing.
func (m *appModel) handleKeyPress(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	if msg.Key().Code == tea.KeyEscape && (m.layout.isDragging || chat.IsResizingSidebar(m.activeTab.chatPage)) {
		m.layout.isDragging = false
		m.layout.composerGrip.Reset()
		return m, chat.CancelSidebarDrag(m.activeTab.chatPage)
	}
	if key.Matches(msg, sidebarPlanCancelKey) && m.plans.sidebarEditInFlight {
		m.cancelSidebarPlanEdit()
		return m, nil
	}

	keys := core.GetKeys()

	// The quit key is intercepted before any dialog handling so that every
	// dialog reacts to it consistently:
	//   - With no dialog open: open the exit confirmation dialog.
	//   - With any other dialog open: stack the exit confirmation on top so
	//     that the user can confirm exit (a second quit key or Y exits) or
	//     cancel it (N/Esc) and return to the original dialog.
	//   - With the exit confirmation already on top: forward the key so it
	//     can exit the program via its own Yes binding.
	if key.Matches(msg, keys.Quit) {
		if m.dialogMgr.TopIsExitConfirmation() {
			return m.forwardDialog(msg)
		}
		return m, core.CmdHandler(dialog.OpenDialogMsg{
			Model: dialog.NewExitConfirmationDialog(),
		})
	}

	// Dialog gets priority when open, EXCEPT for background dialogs (e.g.
	// pending elicitations) which let tab-navigation keys keep working so
	// the user can switch to another conversation while the prompt waits.
	if m.dialogMgr.Open() {
		// Only F1 is intercepted in modals: Ctrl+H is also a text-editing key.
		if !m.leanMode && msg.String() == "f1" {
			return m.openHelp()
		}
		if m.dialogMgr.TopIsBackground() && !m.leanMode && !m.activeTab.editor.IsHistorySearchActive() {
			if cmd := m.tabBar.Update(msg); cmd != nil {
				return m, cmd
			}
		}
		return m.forwardDialog(msg)
	}

	// Tab bar keys (Ctrl+t, Ctrl+p, Ctrl+n, Ctrl+w) are suppressed during
	// history search so that ctrl+n/ctrl+p cycle through matches instead.
	if !m.leanMode && !m.activeTab.editor.IsHistorySearchActive() &&
		(m.focusedPanel != PanelEditor || !key.Matches(msg, keys.CloseTab)) {
		if cmd := m.tabBar.Update(msg); cmd != nil {
			return m, cmd
		}
	}

	// Help is also available without dismissing the completion popup.
	if m.completions.Open() {
		if !m.leanMode && key.Matches(msg, keys.Help) {
			return m.openHelp()
		}
		if core.IsNavigationKey(msg) {
			return m.forwardCompletions(msg)
		}
		// For all other keys (typing), send to both completion (for filtering) and editor
		return m, tea.Batch(m.updateCompletionsCmd(msg), m.updateEditorCmd(msg))
	}

	// Global keyboard shortcuts (active even during history search)
	switch {
	case key.Matches(msg, keys.Suspend):
		return m, tea.Suspend

	case key.Matches(msg, keys.Commands):
		return m, core.CmdHandler(dialog.OpenDialogMsg{
			Model: dialog.NewCommandPaletteDialog(m.commandCategories()),
		})

	case key.Matches(msg, keys.ToggleYolo):
		return m, core.CmdHandler(messages.ToggleYoloMsg{})

	case key.Matches(msg, keys.ToggleHideToolResults):
		return m, core.CmdHandler(messages.ToggleHideToolResultsMsg{})

	case key.Matches(msg, keys.CycleAgent):
		return m.handleCycleAgent()

	case key.Matches(msg, keys.ModelPicker):
		return m.handleOpenModelPicker()

	case key.Matches(msg, keys.ClearQueue):
		return m.forwardChat(messages.ClearQueueMsg{})

	case key.Matches(msg, keys.Help):
		return m.openHelp()
	}

	// History search is a modal state — capture all remaining keys before normal routing
	if m.focusedPanel == PanelEditor && m.activeTab.editor.IsHistorySearchActive() {
		return m.forwardEditor(msg)
	}

	// Getting-started tour controls (Esc to quit, Enter on an empty editor
	// to advance) sit below dialogs and completions but above normal routing.
	if cmd, handled := m.handleTourKey(msg); handled {
		return m, cmd
	}

	switch {
	case key.Matches(msg, keys.EditExternal):
		return m.openExternalEditor()

	case key.Matches(msg, keys.HistorySearch):
		if m.focusedPanel == PanelEditor {
			model, cmd := m.activeTab.editor.EnterHistorySearch()
			m.activeTab.editor = model.(editor.Editor)
			return m, tea.Batch(cmd, m.syncComposerHeight())
		}

	// Toggle sidebar (propagates to content view regardless of focus)
	case key.Matches(msg, keys.ToggleSidebar):
		if m.leanMode || m.hideSidebar {
			return m, nil
		}
		model, cmd := m.forwardChat(msg)
		return model, tea.Batch(cmd, m.syncComposerHeight())

	// Shift+Tab cycles the current model's thinking-effort level
	case key.Matches(msg, key.NewBinding(key.WithKeys("shift+tab"))):
		return m.handleCycleThinkingLevel()

	// Focus switching: Tab key toggles between content and editor
	case key.Matches(msg, keys.SwitchFocus):
		return m.switchFocus()

	// Esc: exit attachment focus or cancel stream
	case key.Matches(msg, key.NewBinding(key.WithKeys("esc"))):
		if m.focusedPanel == PanelAttachments {
			cmd := m.setPanelFocus(PanelEditor)
			return m, cmd
		}
		// Forward to content view for stream cancellation
		return m.forwardChat(msg)

	default:
		// Handle ctrl+1 through ctrl+9 for quick agent switching
		if index := parseCtrlNumberKey(msg); index >= 0 {
			return m.handleSwitchToAgentByIndex(index)
		}
	}

	// Focus-based routing
	switch m.focusedPanel {
	case PanelEditor:
		return m.forwardEditor(msg)
	case PanelContent:
		return m.forwardChat(msg)
	case PanelAttachments:
		if bar := m.attachmentBar(); bar != nil && key.Matches(msg, core.GetKeys().EditorSend) {
			bar.Toggle()
			cmd := m.syncComposerHeight()
			return m, cmd
		}
	}

	return m, nil
}

// parseCtrlNumberKey checks if msg is ctrl+1 through ctrl+9 and returns the index (0-8), or -1 if not matched.
//
// It inspects the key's modifiers and code directly rather than msg.String():
// terminals with keyboard enhancements (e.g. the Kitty protocol) populate the
// key's Text field, which makes String() return the bare digit ("1") instead of
// "ctrl+1", silently breaking string-based matching.
func parseCtrlNumberKey(msg tea.KeyPressMsg) int {
	// Require Ctrl and no other active modifier. Lock states (Caps/Num/Scroll)
	// are masked out first so the shortcut still fires when, e.g., Caps Lock is on.
	if msg.Mod&^lockModifiers != tea.ModCtrl {
		return -1
	}
	// Prefer BaseCode (the PC-101 layout key) when present so the shortcut
	// works on international keyboards; fall back to Code otherwise.
	code := msg.Code
	if msg.BaseCode != 0 {
		code = msg.BaseCode
	}
	if code >= '1' && code <= '9' {
		return int(code - '1')
	}
	return -1
}

// switchFocus toggles between content and editor panels.
func (m *appModel) switchFocus() (tea.Model, tea.Cmd) {
	switch m.focusedPanel {
	case PanelEditor:
		// Tab-triggered argument completion (e.g. "/toolset-restart ") takes
		// priority over both suggestion-acceptance and switching focus; it's a
		// no-op when not applicable. Checked first so a stale ghost suggestion
		// left over from history (e.g. a previous "/toolset-restart <toolset>")
		// never gets silently accepted in place of opening a fresh, current
		// candidate popup - see regression test for the bug this guards against.
		if cmd := m.activeTab.editor.TryStartArgumentCompletion(); cmd != nil {
			return m, cmd
		}
		// Otherwise, accept a pending suggestion if there is one.
		if suggestionCmd := m.activeTab.editor.AcceptSuggestion(); suggestionCmd != nil {
			return m, tea.Batch(suggestionCmd, m.syncComposerHeight())
		}
		if bar := m.attachmentBar(); bar != nil && bar.CanExpand() {
			cmd := m.setPanelFocus(PanelAttachments)
			return m, cmd
		}
		cmd := m.setPanelFocus(PanelContent)
		return m, cmd
	case PanelAttachments:
		cmd := m.setPanelFocus(PanelContent)
		return m, cmd
	case PanelContent:
		cmd := m.setPanelFocus(PanelEditor)
		return m, cmd
	}
	return m, nil
}

// helpCovers uses the painted bounds, including any dialog drag offset.
func (m *appModel) helpCovers(x, y int) bool {
	return !m.leanMode && m.ready && m.err == nil &&
		dialog.IsHelpDialog(m.dialogMgr.TopDialog()) && image.Pt(x, y).In(m.view.foreground.helpBounds)
}

// handleMouseClick routes mouse clicks to the appropriate component based on Y coordinate.
func (m *appModel) handleMouseClick(msg tea.MouseClickMsg) (model tea.Model, cmd tea.Cmd) {
	var bannerCmd tea.Cmd
	if msg.Button == tea.MouseLeft && msg.Mod == 0 {
		bannerCmd = m.pointBanner(msg.X, msg.Y, true)
	}
	defer func() { cmd = tea.Batch(bannerCmd, cmd) }()
	if m.helpCovers(msg.X, msg.Y) {
		return m.forwardDialog(msg)
	}
	if !m.leanMode && m.ready && m.err == nil {
		if cmd := m.notification.HandleClick(msg.X, msg.Y); cmd != nil {
			return m, cmd
		}
		if id, text, ok := m.notification.CopyHit(msg.X, msg.Y); ok {
			return m, copyNotificationToClipboard(id, text)
		}
		// An unhovered body does not copy, but still covers controls behind it.
		if _, _, hit := m.notification.BodyHit(msg.X, msg.Y); hit && msg.Button == tea.MouseLeft {
			return m, nil
		}
	}

	d := m.composerDock()
	// Dialogs use full-window coordinates (they're positioned over the entire screen)
	if m.dialogMgr.Open() {
		// Background dialogs (e.g. pending elicitations) let tab-bar clicks
		// pass through so the user can keep navigating between tabs.
		if m.dialogMgr.TopIsBackground() && m.hitTestRegion(msg.Y) == regionTabBar && d.containsTabX(msg.X) && !m.dialogMgr.ContainsTop(msg.X, msg.Y) {
			adjustedMsg := msg
			adjustedMsg.X -= d.tabOrigin()
			adjustedMsg.Y -= d.tabsTop
			if cmd := m.tabBar.Update(adjustedMsg); cmd != nil {
				return m, cmd
			}
			return m, nil
		}
		return m.forwardDialog(msg)
	}

	switch m.hitTestRegion(msg.Y) {
	case regionContent:
		return m.forwardChat(msg)
	case regionAttachments:
		if bar := m.attachmentBar(); bar != nil && d.containsX(msg.X) && msg.Button == tea.MouseLeft {
			x, y := msg.X, msg.Y-d.bannerTop
			if preview, ok := bar.AttachmentAtPosition(x, y); ok && !m.leanMode {
				return m.forwardDialog(dialog.OpenDialogMsg{Model: dialog.NewAttachmentPreviewDialog(preview, m.imageWriter != nil && m.imageWriter.RenderingEnabled())})
			}
			if bar.ToggleAt(x, y) {
				wasContent := m.focusedPanel == PanelContent
				cmd := m.setPanelFocus(PanelAttachments)
				bar.Toggle()
				return m, tea.Batch(cmd, m.syncComposerHeightForFocus(wasContent))
			}
		}
	case regionResizeHandle:
		if msg.Button == tea.MouseLeft && m.composerResizeHit(msg.X, msg.Y) && !m.activeTab.chatPage.IsSelecting() &&
			!m.tabBar.IsDragging() && !chat.IsResizingSidebar(m.activeTab.chatPage) {
			m.layout.isDragging = true
			cmd := m.updateComposerGrip(msg.X, msg.Y)
			return m, cmd
		}
	case regionTabBar:
		if d.containsTabX(msg.X) {
			adjustedMsg := msg
			adjustedMsg.X -= d.tabOrigin()
			adjustedMsg.Y -= d.tabsTop
			return m, m.tabBar.Update(adjustedMsg)
		}
	case regionEditor:
		if d.containsX(msg.X) {
			cmd := m.setPanelFocus(PanelEditor)
			adjustedMsg := msg
			adjustedMsg.X, adjustedMsg.Y = m.editorMouse(msg.X, msg.Y)
			return m, tea.Batch(cmd, m.updateEditorCmd(adjustedMsg))
		}
	case regionComposerStrip:
		if !m.leanMode && d.containsX(msg.X) {
			_, limit, _ := m.activeTab.chatPage.ActiveContextUsage()
			if msg.Button == tea.MouseLeft && limit > 0 {
				return m.handleShowContextDialog()
			}
		}
	case regionStatusBar:
		if m.ready && m.err == nil && m.layout.composer.footerRows > 0 && msg.Y == d.footerTop &&
			msg.Button == tea.MouseLeft && m.statusBar.ClickedNewTab(msg.X) {
			return m.handleSpawnSession("")
		}
	}
	return m, nil
}

func (m *appModel) updateTabHover(d composerDock, region layoutRegion, x int) tea.Cmd {
	if region == regionTabBar && d.containsTabX(x) && !m.layout.isDragging && !m.activeTab.chatPage.IsSelecting() &&
		(!m.dialogMgr.Open() || (m.dialogMgr.TopIsBackground() && !m.dialogMgr.ContainsTop(x, d.tabsTop))) {
		return m.tabBar.UpdateHover(x - d.tabOrigin())
	}
	return m.tabBar.UpdateHover(-1)
}

// handleMouseMotion routes mouse motion events with adjusted coordinates.
func (m *appModel) handleMouseMotion(msg tea.MouseMotionMsg) (model tea.Model, cmd tea.Cmd) {
	var bannerCmd tea.Cmd
	if msg.Button == tea.MouseNone {
		bannerCmd = m.pointBanner(msg.X, msg.Y, false)
	} else {
		bannerCmd = chat.LeaveBanner(m.activeTab.chatPage)
	}
	defer func() { cmd = tea.Batch(bannerCmd, cmd) }()
	if m.layout.isDragging {
		switch msg.Button {
		case tea.MouseLeft:
			cmd := m.handleEditorResize(msg.Y)
			return m, cmd
		case tea.MouseNone:
			m.resetResizeGrips()
		default:
			return m, nil
		}
	}
	if chat.IsResizingSidebar(m.activeTab.chatPage) {
		return m.forwardChat(msg)
	}

	var cmds []tea.Cmd
	batchWith := func(cmd tea.Cmd) tea.Cmd {
		if cmd != nil {
			cmds = append(cmds, cmd)
		}
		return tea.Batch(cmds...)
	}

	if !m.leanMode {
		x, y := msg.X, msg.Y
		covered := m.helpCovers(x, y)
		if covered {
			// Moving from a visible toast into Help is a hover leave.
			x, y = -1, -1
		}
		updated, cmd := m.notification.HandleMouseMotion(x, y)
		m.notification = updated
		if cmd != nil {
			cmds = append(cmds, cmd)
		}
		if covered {
			model, cmd := m.forwardDialog(msg)
			return model, batchWith(cmd)
		}
	}

	d := m.composerDock()
	region := m.hitTestRegion(msg.Y)
	cmds = append(cmds, m.updateTabHover(d, region, msg.X))
	if bar := m.attachmentBar(); bar != nil {
		x, y := -1, -1
		if !m.dialogMgr.Open() {
			x, y = msg.X, msg.Y-d.bannerTop
		}
		cmds = append(cmds, bar.Hover(x, y))
	}

	// Forward drag motion to tab bar when a tab drag is active.
	if m.tabBar.IsDragging() {
		cmds = append(cmds, m.layout.composerGrip.Set(false, false, false), chat.ClearSidebarGripHover(m.activeTab.chatPage))
		adjustedMsg := msg
		adjustedMsg.X -= d.tabOrigin()
		if cmd := m.tabBar.Update(adjustedMsg); cmd != nil {
			return m, batchWith(cmd)
		}
		return m, tea.Batch(cmds...)
	}

	if m.dialogMgr.Open() {
		model, cmd := m.forwardDialog(msg)
		return model, batchWith(cmd)
	}

	// A captured thumb and a text selection both keep receiving motion
	// outside the chat region.
	if chatScrollbarDragging(m.activeTab.chatPage) {
		cmds = append(cmds, m.layout.composerGrip.Set(false, false, false))
		model, cmd := m.forwardChat(msg)
		return model, batchWith(cmd)
	}

	// A text-selection drag must keep receiving motion wherever the cursor
	// goes (editor, tab bar, status bar), otherwise the selection freezes
	// and the release-copy pair is lost.
	if m.activeTab.chatPage.IsSelecting() {
		cmds = append(cmds, m.layout.composerGrip.Set(false, false, false))
		model, cmd := m.forwardChat(msg)
		return model, batchWith(cmd)
	}

	// The sidebar does not receive pointer motion routed to the bottom panel.
	cmds = append(cmds, m.updateComposerGrip(msg.X, msg.Y))
	if region != regionContent || msg.Y < 0 {
		cmds = append(cmds, chat.ClearSidebarGripHover(m.activeTab.chatPage))
	}
	switch region {
	case regionContent:
		model, cmd := m.forwardChat(msg)
		return model, batchWith(cmd)
	case regionEditor:
		// bubbles/textarea has no motion behavior; clicks, releases, wheel and
		// keyboard input still take their normal routed paths.
		return m, tea.Batch(cmds...)
	}

	return m, tea.Batch(cmds...)
}

// handleMouseRelease routes mouse release events with adjusted coordinates.
func (m *appModel) handleMouseRelease(msg tea.MouseReleaseMsg) (tea.Model, tea.Cmd) {
	if m.layout.isDragging {
		if msg.Button != tea.MouseLeft && msg.Button != tea.MouseNone {
			return m, nil
		}
		m.layout.isDragging = false
		cmd := m.updateComposerGrip(msg.X, msg.Y)
		return m, cmd
	}
	if chat.IsResizingSidebar(m.activeTab.chatPage) {
		return m.forwardChat(msg)
	}

	// Forward release to tab bar when a tab drag is active.
	if m.tabBar.IsDragging() {
		adjustedMsg := msg
		adjustedMsg.X = msg.X - m.composerDock().tabOrigin()
		if cmd := m.tabBar.Update(adjustedMsg); cmd != nil {
			return m, cmd
		}
		return m, nil
	}

	d := m.composerDock()
	region := m.hitTestRegion(msg.Y)
	hoverCmd := m.updateTabHover(d, region, msg.X)
	if m.dialogMgr.Open() {
		model, cmd := m.forwardDialog(msg)
		return model, tea.Batch(hoverCmd, cmd)
	}

	// Finish text selection or scrollbar capture even outside chat.
	if m.activeTab.chatPage.IsSelecting() || chatScrollbarDragging(m.activeTab.chatPage) {
		return m, tea.Batch(hoverCmd, m.updateChatCmd(msg))
	}

	switch region {
	case regionContent:
		return m, tea.Batch(hoverCmd, m.updateChatCmd(msg))
	case regionEditor:
		adjustedMsg := msg
		adjustedMsg.X, adjustedMsg.Y = m.editorMouse(msg.X, msg.Y)
		return m, tea.Batch(hoverCmd, m.updateEditorCmd(adjustedMsg))
	}

	return m, hoverCmd
}

// handleWheelCoalesced routes coalesced wheel events with adjusted coordinates.
func (m *appModel) handleWheelCoalesced(msg messages.WheelCoalescedMsg) (tea.Model, tea.Cmd) {
	if msg.Delta == 0 {
		return m, nil
	}

	if m.dialogMgr.Open() {
		return m.forwardDialog(msg)
	}

	region := m.hitTestRegion(msg.Y)
	switch region {
	case regionContent:
		return m.forwardChat(msg)
	case regionEditor:
		if m.composerDock().containsX(msg.X) {
			m.activeTab.editor.ScrollByWheel(msg.Delta)
		}
		return m, nil
	}

	return m, nil
}

func (m *appModel) pointBanner(x, y int, click bool) tea.Cmd {
	if m.leanMode || m.view.paneHidden || !m.ready || m.err != nil || m.dialogMgr.Open() || m.completions.Open() || m.notification.Open() || m.tour.Active() || m.layout.isDragging || chat.IsResizingSidebar(m.activeTab.chatPage) || m.activeTab.chatPage.IsSelecting() {
		return chat.LeaveBanner(m.activeTab.chatPage)
	}
	return chat.PointBanner(m.activeTab.chatPage, x, y, click)
}
