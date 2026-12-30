package tui

import (
	tea "charm.land/bubbletea/v2"

	"github.com/docker/docker-agent/pkg/tui/components/completion"
	"github.com/docker/docker-agent/pkg/tui/components/editor"
	"github.com/docker/docker-agent/pkg/tui/dialog"
)

// The Bubble Tea Update contract returns a tea.Model interface, which forces
// us to type-assert the result back to the concrete sub-model type before
// reassigning it. The helpers below centralise that boilerplate.
//
// Two flavours are provided:
//
//   - updateXCmd: forwards a message to a sub-model and returns the produced
//     tea.Cmd. Use this when several sub-models are updated within the same
//     handler so their commands can be batched.
//
//   - forwardX: same forwarding, but returns (m, cmd) so that handlers that
//     only update a single sub-model can simply `return m.forwardX(msg)`.
//     This avoids the gocritic evalOrder warning that fires on
//     `return m, m.updateX(msg)` because m is mutated by the call.

// updateAllChatsCmd forwards a message to every tab's chat page. Only the
// active page's visible effects are kept; hidden pages still update state.
func (m *appModel) updateAllChatsCmd(msg tea.Msg) tea.Cmd {
	var cmds []tea.Cmd
	activeUpdated := false
	for _, tab := range m.tabs {
		if tab.chatPage == nil {
			continue
		}
		updated, effects := tab.chatPage.UpdateEffects(msg)
		tab.chatPage = updated
		visible := tab == m.activeTab
		activeUpdated = activeUpdated || visible
		cmds = append(cmds, effects.Cmd(visible))
	}
	if !activeUpdated && m.activeTab != nil && m.activeTab.chatPage != nil {
		cmds = append(cmds, m.updateChatCmd(msg))
	}
	return tea.Batch(cmds...)
}

// updateChatCmd forwards a message to the chat page and returns its cmd.
func (m *appModel) updateChatCmd(msg tea.Msg) tea.Cmd {
	updated, effects := m.activeTab.chatPage.UpdateEffects(msg)
	m.activeTab.chatPage = updated
	if effects.Immediate != nil {
		// A command such as /clear can replace the editor before the next key.
		_, cmd := m.Update(effects.Immediate())
		effects.Immediate = nil
		return tea.Batch(cmd, effects.Cmd(true))
	}
	return effects.Cmd(true)
}

// updateEditorCmd forwards a message to the editor and returns its cmd.
func (m *appModel) updateEditorCmd(msg tea.Msg) tea.Cmd {
	ed := m.activeTab.editor
	before := ed.Value()
	wasSearching := ed.IsHistorySearchActive()
	banner := ed.BannerHeight()
	recall, ok := ed.(editor.HistoryRecall)
	historyArrow := ok && recall.IsHistoryRecall(msg)
	updated, submission, cmd := editor.UpdateWithSubmission(ed, msg)
	m.activeTab.editor = updated
	after := m.activeTab.editor.Value()
	searching := m.activeTab.editor.IsHistorySearchActive()
	if after != before {
		if historyArrow {
			m.layout.composer.historyValue = after
		}
		if after == "" && !wasSearching && !searching {
			m.layout.composer.manualRows = 0
		}
	}
	if after != before || searching != wasSearching || banner != m.activeTab.editor.BannerHeight() {
		cmd = tea.Batch(cmd, m.syncComposerHeight())
	}
	if submission != nil {
		_, send := m.Update(*submission)
		cmd = tea.Batch(cmd, send)
	}
	return cmd
}

// updateDialogCmd forwards a message to the dialog manager and returns its cmd.
func (m *appModel) updateDialogCmd(msg tea.Msg) tea.Cmd {
	if _, ok := msg.(dialog.OpenDialogMsg); ok {
		m.resetResizeGrips()
	}
	updated, cmd := m.dialogMgr.Update(msg)
	m.dialogMgr = updated.(dialog.Manager)
	if m.tabBar != nil && m.dialogMgr.Open() && !m.dialogMgr.TopIsBackground() {
		m.tabBar.ClearHover()
	}
	return cmd
}

// updateCompletionsCmd forwards a message to the completion manager and
// returns its cmd.
func (m *appModel) updateCompletionsCmd(msg tea.Msg) tea.Cmd {
	updated, cmd := m.completions.Update(msg)
	m.completions = updated.(completion.Manager)
	return cmd
}

// forwardChat is a convenience for handlers whose entire response is to
// forward the message to the chat page.
func (m *appModel) forwardChat(msg tea.Msg) (tea.Model, tea.Cmd) {
	cmd := m.updateChatCmd(msg)
	return m, cmd
}

// forwardEditor is a convenience for handlers whose entire response is to
// forward the message to the editor.
func (m *appModel) forwardEditor(msg tea.Msg) (tea.Model, tea.Cmd) {
	cmd := m.updateEditorCmd(msg)
	return m, cmd
}

// A paste belongs to the original editor even after a tab switch or dialog.
func (m *appModel) routeClipboard(msg editor.ClipboardMsg) (tea.Model, tea.Cmd) {
	target := msg.Target
	if target == nil {
		return m, nil
	}
	if m.activeTab != nil && m.activeTab.editor == target {
		return m.forwardEditor(msg)
	}
	for _, tab := range m.tabs {
		if tab != nil && tab.editor == target {
			_, cmd := target.Update(msg)
			return m, cmd
		}
	}
	return m, nil
}

// forwardDialog is a convenience for handlers whose entire response is to
// forward the message to the dialog manager.
func (m *appModel) forwardDialog(msg tea.Msg) (tea.Model, tea.Cmd) {
	cmd := m.updateDialogCmd(msg)
	return m, cmd
}

// forwardCompletions is a convenience for handlers whose entire response is
// to forward the message to the completion manager.
func (m *appModel) forwardCompletions(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	cmd := m.completions.HandleKey(msg, m.updateEditorCmd)
	return m, cmd
}
