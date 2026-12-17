package tui

import (
	"fmt"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/docker/docker-agent/pkg/tui/commands"
	"github.com/docker/docker-agent/pkg/tui/components/notification"
	"github.com/docker/docker-agent/pkg/tui/core"
	"github.com/docker/docker-agent/pkg/tui/dialog"
	"github.com/docker/docker-agent/pkg/tui/messages"
	"github.com/docker/docker-agent/pkg/tui/page/chat"
)

type startupCommandMsg struct {
	sessionID string
	command   tea.Msg
	prompts   []string
}

func isStartupAuthCommand(input string) bool {
	name, _, _ := strings.Cut(strings.TrimSpace(input), " ")
	return name == "/login" || name == "/logout"
}

func (m *appModel) resolveStartupCommand(input, attachment string, queued []string) tea.Cmd {
	input = strings.TrimSpace(input)
	if !strings.HasPrefix(input, "/") {
		return nil
	}
	name, _, _ := strings.Cut(input, " ")
	auth := isStartupAuthCommand(input)
	if attachment != "" {
		if !auth {
			return nil
		}
		return startupError("--attach cannot be used when the first argument is "+name+". Run "+name+" separately before sending a prompt with an attachment.", len(queued))
	}
	item, arg := commands.NewParser(m.commandCategories()...).Lookup(input)
	// /clear replaces the session that owns the rest of the batch.
	if !auth && (item == nil || (item.MessageOnly && name != "/clear")) {
		return nil
	}
	sessionID := m.application.Session().ID
	chat.ReserveStartupPrompts(m.activeTab.chatPage, messages.StartupPromptsMsg{SessionID: sessionID, Prompts: queued})
	var cmd tea.Cmd
	if item != nil && (!auth || !m.leanMode) {
		cmd = item.Execute(arg)
	}
	if cmd == nil {
		if auth {
			notice := notification.InfoCmd(name + " is unavailable in this session.")
			return startupDialogCommand(notice, sessionID, len(queued))
		}
		return core.CmdHandler(messages.StartupPromptsMsg{SessionID: sessionID, Prompts: queued})
	}
	return func() tea.Msg {
		return startupCommandMsg{sessionID: sessionID, command: cmd(), prompts: queued}
	}
}

func (m *appModel) handleStartupCommand(msg startupCommandMsg) (tea.Model, tea.Cmd) {
	if deferred, cmd := m.deferStartupAction(msg.sessionID, msg, len(msg.prompts)); deferred {
		return m, cmd
	}
	next := messages.StartupPromptsMsg{SessionID: msg.sessionID, Prompts: msg.prompts}
	afterSuccess := core.CmdHandler(next)
	var model tea.Model
	var cmd tea.Cmd
	switch command := msg.command.(type) {
	case messages.ClearSessionMsg:
		model, cmd = m.handleClearSession()
		next.SessionID = m.application.Session().ID
		_, resume := m.handleStartupPrompts(next)
		return model, tea.Batch(cmd, resume)
	case messages.OpenLoginDialogMsg:
		model, cmd = m.handleOpenLoginDialog(command.Provider, dialog.WithLoginSuccessCommand(afterSuccess))
	case messages.OpenLogoutDialogMsg:
		model, cmd = m.handleOpenLogoutDialog(command.Provider, afterSuccess)
	case messages.SendMsg, messages.MCPPromptMsg:
		chat.ReleaseStartupPrompts(m.activeTab.chatPage)
		_, send := m.Update(command)
		_, resume := m.handleStartupPrompts(next)
		return m, tea.Batch(send, resume)
	default:
		// Let Bubble Tea deliver nested batches and sequences before continuing.
		chat.ReleaseStartupPrompts(m.activeTab.chatPage)
		return m, tea.Sequence(core.CmdHandler(command), afterSuccess)
	}
	return model, startupDialogCommand(cmd, msg.sessionID, len(msg.prompts))
}

type startupDialogMsg struct {
	sessionID string
	count     int
	open      dialog.OpenDialogMsg
}

func (m *appModel) startupOwner(sessionID string) (string, *tabModel) {
	if m.application.Session().ID == sessionID {
		return m.supervisor.ActiveID(), m.activeTab
	}
	id := m.findTabByPersistedID(sessionID)
	tab := m.tabs[id]
	if tab == nil || tab.pendingRestore != nil || tab.chatPage == nil {
		return "", nil
	}
	return id, tab
}

// UI actions wait for their own tab. Ordinary prompts can run in the background.
func (m *appModel) deferStartupAction(sessionID string, action tea.Msg, count int) (bool, tea.Cmd) {
	_, owner := m.startupOwner(sessionID)
	if owner == nil {
		return true, skippedStartupPrompts(count)
	}
	if chat.StartupCancelled(owner.chatPage) {
		return true, nil
	}
	if owner != m.activeTab {
		owner.pendingStartup = action
		return true, nil
	}
	return false, nil
}

func startupError(reason string, skipped int) tea.Cmd {
	if skipped > 0 {
		reason += " " + skippedStartupText(skipped)
	}
	return notification.ErrorCmd(reason)
}

func (m *appModel) handleStartupPrompts(msg messages.StartupPromptsMsg) (tea.Model, tea.Cmd) {
	id, owner := m.startupOwner(msg.SessionID)
	if owner == nil {
		return m, skippedStartupPrompts(len(msg.Prompts))
	}
	if chat.StartupCancelled(owner.chatPage) {
		return m, nil
	}
	if msg.Err != nil {
		notice := startupError(fmt.Sprintf("Could not prepare the first prompt: %q.", msg.Err), len(msg.Prompts))
		return m, tea.Batch(notice, chat.FinishStartupPrompts(owner.chatPage))
	}
	if len(msg.Prompts) == 0 {
		return m, chat.FinishStartupPrompts(owner.chatPage)
	}
	if chat.DeferStartupPrompts(owner.chatPage, msg) {
		return m, nil
	}
	input := msg.Prompts[0]
	if owner != m.activeTab && msg.FirstAttachment == nil && strings.HasPrefix(strings.TrimSpace(input), "/") {
		chat.ReserveStartupPrompts(owner.chatPage, msg)
		owner.pendingStartup = msg
		return m, nil
	}
	msg.Prompts = msg.Prompts[1:]
	var send tea.Msg
	if msg.FirstAttachment != nil {
		send = messages.SendAttachmentMsg{Content: msg.FirstAttachment}
		msg.FirstAttachment = nil
	} else if local := m.resolveStartupCommand(input, "", msg.Prompts); local != nil {
		return m, local
	} else {
		send = messages.SendMsg{Content: input, Queue: true}
	}
	model, cmd := m.handleRoutedMsg(messages.RoutedMsg{SessionID: id, Inner: send})
	if len(msg.Prompts) == 0 {
		return model, tea.Batch(cmd, chat.FinishStartupPrompts(owner.chatPage))
	}
	if chat.DeferStartupPrompts(owner.chatPage, msg) {
		return model, cmd
	}
	// Immediate UI commands do not produce a stream completion event.
	chat.ReserveStartupPrompts(owner.chatPage, msg)
	return model, tea.Batch(cmd, core.CmdHandler(msg))
}
