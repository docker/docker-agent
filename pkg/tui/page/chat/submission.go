package chat

import (
	"context"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/tui/components/messages"
	"github.com/docker/docker-agent/pkg/tui/components/notification"
	"github.com/docker/docker-agent/pkg/tui/core"
	"github.com/docker/docker-agent/pkg/tui/core/layout"
	"github.com/docker/docker-agent/pkg/tui/dialog"
	msgtypes "github.com/docker/docker-agent/pkg/tui/messages"
)

const interruptDoubleTapWindow = time.Second

type interruptDecision int

const (
	interruptIgnore interruptDecision = iota
	interruptCancel
	interruptConfirm
)

// inlineEditState tracks an in-progress inline edit of a past user message.
// Its zero value is ready for use.
type inlineEditState struct {
	active           bool
	branchAtPosition int
	attachments      []msgtypes.Attachment
}

func (s *inlineEditState) begin(position int, attachments []msgtypes.Attachment) {
	s.active = true
	s.branchAtPosition = position
	s.attachments = attachments
}

func (s *inlineEditState) commit() (position int, attachments []msgtypes.Attachment, ok bool) {
	if !s.active {
		return 0, nil, false
	}
	position, attachments = s.branchAtPosition, s.attachments
	s.cancel()
	return position, attachments, true
}

func (s *inlineEditState) cancel() {
	s.active = false
	s.branchAtPosition = 0
	s.attachments = nil
}

// interruptGuard decides how an Esc key press interrupts a running stream.
// Its zero value defaults to requiring confirmation.
type interruptGuard struct {
	mode    msgtypes.InterruptMode
	lastTap time.Time
}

func (g *interruptGuard) setMode(mode msgtypes.InterruptMode) {
	if g.mode == mode {
		return
	}
	g.mode = mode
	g.lastTap = time.Time{}
}

func (g *interruptGuard) onPress(now time.Time) interruptDecision {
	switch g.mode {
	case msgtypes.InterruptModeDoubleTap:
		if !g.lastTap.IsZero() && now.Sub(g.lastTap) <= interruptDoubleTapWindow {
			g.lastTap = time.Time{}
			return interruptCancel
		}
		g.lastTap = now
		return interruptIgnore
	case msgtypes.InterruptModeNone:
		return interruptCancel
	default:
		return interruptConfirm
	}
}

// cancelStream cancels the current stream and cleans up associated state
func (p *chatPage) cancelStream(showCancelMessage bool) tea.Cmd {
	if !p.run.cancel() {
		return nil
	}

	p.stream.markCancelled()
	p.setPendingResponse(false)
	// Send StreamCancelledMsg to all components to handle cleanup
	return tea.Batch(
		core.CmdHandler(msgtypes.StreamCancelledMsg{ShowMessage: showCancelMessage}),
		p.finishWorkTurn(),
	)
}

func isBangCommand(content string) bool {
	return strings.HasPrefix(content, "!")
}

// handleInterrupt processes an Esc key press during a running stream.
func (p *chatPage) handleInterrupt() tea.Cmd {
	switch p.interrupt.onPress(time.Now()) {
	case interruptCancel:
		return p.cancelStream(true)
	case interruptConfirm:
		return func() tea.Msg {
			return dialog.OpenDialogMsg{Model: dialog.NewInterruptConfirmationDialog()}
		}
	default:
		return nil
	}
}

func (p *chatPage) parseImmediateCommand(content string) (tea.Cmd, bool) {
	if p.commandParser == nil {
		return nil, false
	}
	return p.commandParser.Resolve(content)
}

func (p *chatPage) immediate(action tea.Msg) (layout.Model, tea.Cmd) {
	cmd := core.CmdHandler(action)
	if p.effects == nil {
		return p, cmd
	}
	p.effects.Immediate = cmd
	return p, nil
}

// handleSendMsg handles incoming messages from the editor. Depending on
// state they are processed immediately, steered into the ongoing stream, or
// queued until the current turn ends.
func (p *chatPage) handleSendMsg(msg msgtypes.SendMsg) (layout.Model, tea.Cmd) {
	// Immediate UI slash commands (e.g. /exit, /compact) run even in read-only
	// mode. A BypassQueue message has already been resolved (e.g. an agent
	// command or fork-mode skill re-dispatching itself) and must skip parsing:
	// re-parsing would match the same command again and loop forever.
	if !msg.BypassQueue {
		switch strings.TrimSpace(msg.Content) {
		case "exit", "quit", ":q":
			if msg.ReleaseRecall != nil {
				msg.ReleaseRecall()
			}
			return p.immediate(msgtypes.ExitSessionMsg{})
		}

		if cmd, messageOnly := p.parseImmediateCommand(msg.Content); cmd != nil {
			if !messageOnly || p.effects == nil {
				if msg.ReleaseRecall != nil {
					msg.ReleaseRecall()
				}
				return p, cmd
			}
			action := cmd()
			// Skills submit to this page even when its tab is hidden.
			if resolved, ok := action.(msgtypes.SendMsg); ok && resolved.BypassQueue {
				if resolved.ReleaseRecall == nil {
					resolved.ReleaseRecall = msg.ReleaseRecall
				}
				return p.handleSendMsg(resolved)
			}
			if msg.ReleaseRecall != nil {
				msg.ReleaseRecall()
			}
			return p.immediate(action)
		}
	}

	// Everything below hands work to the model, which read-only sessions must
	// reject: normal input, bang commands, and resolved agent/skill commands
	// flagged BypassQueue.
	if p.app != nil && p.app.IsReadOnly() {
		if msg.ReleaseRecall != nil {
			msg.ReleaseRecall()
		}
		return p, notification.WarningCmd("Session is read-only. No new messages can be sent.")
	}

	// A shell command or a pending dialog can hold the startup queue while idle.
	if !msg.BypassQueue && p.queue.hasStartupPending() {
		cmd := p.enqueueMessage(msg)
		return p, cmd
	}
	// A budget/iteration/elicitation stop clears working before StreamStopped
	// arrives. Queue recalls while the page still owns an unfinished stream so
	// they do not cancel and replace the stream before its completion runs.
	if !msg.BypassQueue && msg.Recall && !p.run.isWorking() && (p.run.hasCancel() || p.stream.isActive()) {
		cmd := p.enqueueMessage(msg)
		return p, cmd
	}
	if msg.BypassQueue || isBangCommand(msg.Content) || !p.run.isWorking() {
		cmd := p.processMessage(msg)
		return p, cmd
	}

	// Alt+Enter explicitly requests a separate end-of-turn follow-up. When the
	// agent is idle there is no active turn to follow, so process it normally.
	if msg.FollowUp && p.run.isWorking() && p.app != nil {
		cmd := p.tabLocal(p.followUpMessage(msg))
		return p, cmd
	}

	// The runtime steers a recall itself while its loop runs, so one that gets
	// here found the loop over, even if StreamStopped is still on its way to
	// this page. Steering it now could leave it stranded (e.g. if queued
	// prompts are served from the response cache or run in a fork), so always
	// queue it for a root turn even when the user queue cap is reached.
	if msg.Recall {
		cmd := p.enqueueMessage(msg)
		return p, cmd
	}

	// While the agent is working, the configured send mode decides the
	// default: steer injects the message into the ongoing stream so the
	// agent picks it up mid-turn without breaking the stream (issue #3547);
	// queue holds it until the turn ends. Queue-flagged messages (internal
	// fallbacks) always queue, and so do fork-mode skills — they spawn
	// their own stream, which cannot attach to the running one.
	if msg.Queue || p.app == nil || p.sendMode == msgtypes.SendModeQueue || p.isForkSkillCommand(msg.Content) {
		cmd := p.enqueueMessage(msg)
		return p, cmd
	}

	cmd := p.tabLocal(p.steerMessage(msg))
	return p, cmd
}

// isForkSkillCommand reports whether content invokes a fork-mode skill.
func (p *chatPage) isForkSkillCommand(content string) bool {
	_, _, ok := p.app.SkillCommandFork(p.ctx(), content)
	return ok
}

func (p *chatPage) handleEditUserMessage(msg msgtypes.EditUserMessageMsg) (layout.Model, tea.Cmd) {
	if msg.SessionPosition < 0 || msg.MsgIndex < 0 {
		return p, nil
	}

	p.inlineEdit.begin(msg.SessionPosition, p.extractAttachmentsFromSession(msg.SessionPosition))

	// Start inline editing in the messages component.
	// Request focus switch to messages panel so the parent blurs the editor.
	editCmd := p.messages.StartInlineEdit(msg.MsgIndex, msg.SessionPosition, msg.OriginalContent)
	focusCmd := core.CmdHandler(msgtypes.RequestFocusMsg{Target: msgtypes.PanelMessages})

	return p, tea.Batch(editCmd, focusCmd)
}

// handleInlineEditCommitted handles the commit of an inline edit, triggering a branch.
func (p *chatPage) handleInlineEditCommitted(msg messages.InlineEditCommittedMsg) (layout.Model, tea.Cmd) {
	branchPosition, attachments, ok := p.inlineEdit.commit()
	if !ok {
		return p, nil
	}

	var cancelCmd tea.Cmd
	if p.run.hasCancel() {
		cancelCmd = p.cancelStream(false)
	}

	p.resetQueue()

	parentID := ""
	if sess := p.app.Session(); sess != nil {
		parentID = sess.ID
	}

	branchCmd := core.CmdHandler(msgtypes.BranchFromEditMsg{
		ParentSessionID:  parentID,
		BranchAtPosition: branchPosition,
		Content:          msg.Content,
		Attachments:      attachments,
	})

	return p, tea.Batch(cancelCmd, branchCmd)
}

// handleInlineEditCancelled handles cancellation of an inline edit.
func (p *chatPage) handleInlineEditCancelled(msg messages.InlineEditCancelledMsg) (layout.Model, tea.Cmd) {
	p.inlineEdit.cancel()

	if msg.WasInSelectionMode {
		// We were in keyboard selection mode before editing, stay in the messages panel.
		// The messages component already restored its selection state.
		return p, core.CmdHandler(msgtypes.RequestFocusMsg{Target: msgtypes.PanelMessages})
	}
	// We weren't in selection mode, return focus to the editor.
	return p, core.CmdHandler(msgtypes.RequestFocusMsg{Target: msgtypes.PanelEditor})
}

// extractAttachmentsFromSession extracts attachments from a session message at the given position.
// Legacy attachments are stored as text parts in MultiContent with format "Contents of <filename>: <dataURL>".
// New attachments are stored as Document parts.
func (p *chatPage) extractAttachmentsFromSession(position int) []msgtypes.Attachment {
	sess := p.app.Session()
	if sess == nil || position < 0 || position >= len(sess.Messages) {
		return nil
	}

	item := sess.Messages[position]
	if !item.IsMessage() || item.Message == nil {
		return nil
	}

	msg := item.Message.Message
	if len(msg.MultiContent) <= 1 {
		// No attachments - only the main text content or nothing
		return nil
	}

	var attachments []msgtypes.Attachment
	const legacyPrefix = "Contents of "

	// Skip the first part (main text content), look for attachment parts
	for i := 1; i < len(msg.MultiContent); i++ {
		part := msg.MultiContent[i]

		if part.Type == chat.MessagePartTypeDocument && part.Document != nil {
			content := part.Document.Source.InlineText
			data := part.Document.Source.InlineData
			mimeType := part.Document.MimeType

			if content != "" || len(data) > 0 {
				attachments = append(attachments, msgtypes.Attachment{
					Name:     part.Document.Name,
					Content:  content,
					MimeType: mimeType,
					Data:     data,
				})
			}
			continue
		}

		if part.Type != chat.MessagePartTypeText {
			continue
		}
		text := part.Text
		rest, found := strings.CutPrefix(text, legacyPrefix)
		if !found {
			continue
		}
		// Parse "Contents of <filename>: <dataURL>"
		before, after, ok := strings.Cut(rest, ": ")
		if !ok {
			continue
		}
		filename := before
		content := after
		if filename != "" && content != "" {
			attachments = append(attachments, msgtypes.Attachment{
				Name:    filename,
				Content: content,
			})
		}
	}

	return attachments
}

// processMessage processes a message with the runtime
func (p *chatPage) processMessage(msg msgtypes.SendMsg) tea.Cmd {
	if msg.ReleaseRecall != nil {
		defer msg.ReleaseRecall()
	}
	// Handle slash commands (e.g., /eval, /compact, /exit) BEFORE cancelling any ongoing stream.
	// These are UI commands that shouldn't interrupt the running agent.
	if !msg.BypassQueue {
		if cmd, _ := p.parseImmediateCommand(msg.Content); cmd != nil {
			return cmd
		}
	}

	if isBangCommand(msg.Content) {
		p.run.startShellCommand(p.app.RunBangCommand(p.ctx(), msg.Content[1:]))
		return p.messages.ScrollToBottom()
	}

	p.run.cancelDetached()

	p.stream.reset()
	p.sidebar.ResetStreamTracking()

	ctx, cancel := context.WithCancel(p.ctx())
	ctx = runtime.WithRecall(p.app.BeginOperation(ctx), msg.Recall)

	// Start working state immediately to show the user something is happening.
	// This provides visual feedback while the runtime loads tools and prepares the stream.
	p.run.begin(cancel, time.Now())
	spinnerCmd := p.setWorking(true)
	// Check if this is an agent command that needs resolution
	// If so, show a loading message with the command description
	var loadingCmd tea.Cmd
	if command, ok := strings.CutPrefix(msg.Content, "/"); ok {
		cmdName, _, _ := strings.Cut(command, " ")
		if cmd, found := p.app.CurrentAgentCommands(ctx)[cmdName]; found {
			loadingCmd = p.messages.AddLoadingMessage(cmd.DisplayText())
		}
	}

	// Run command resolution and agent execution in a goroutine
	// so the UI stays responsive while skill/agent commands are resolved.
	go func() {
		if skillName, task, ok := p.app.SkillCommandFork(ctx, msg.Content); ok {
			// Fork-mode skill: run in an isolated sub-session.
			p.app.RunSkillFork(ctx, cancel, skillName, task, msg.Attachments)
			return
		}
		p.app.Run(ctx, cancel, p.app.ResolveInput(ctx, msg.Content), msg.Attachments)
	}()

	return tea.Batch(p.messages.ScrollToBottom(), spinnerCmd, loadingCmd)
}

// handleRetry re-runs the agent turn after an error, resuming the conversation
// from the current session state without adding a new user message.
func (p *chatPage) handleRetry() (layout.Model, tea.Cmd) {
	if p.app == nil || p.app.IsReadOnly() {
		return p, notification.WarningCmd("Session is read-only. No new messages can be sent.")
	}

	// Ignore retry requests while a turn is already in flight.
	if p.run.isWorking() {
		return p, nil
	}

	p.run.cancelDetached()

	p.stream.reset()
	p.sidebar.ResetStreamTracking()

	ctx, cancel := context.WithCancel(p.ctx())
	ctx = p.app.BeginOperation(ctx)

	p.run.begin(cancel, time.Now())
	spinnerCmd := p.setWorking(true)
	p.app.Retry(ctx, cancel)

	return p, tea.Batch(p.messages.ScrollToBottom(), spinnerCmd)
}

// CompactSession generates a summary and compacts the session history
func (p *chatPage) CompactSession(additionalPrompt string) tea.Cmd {
	// Cancel any active stream without showing cancellation message
	cancelCmd := p.cancelStream(false)

	ctx, cancel := context.WithCancel(p.ctx())
	ctx = p.app.BeginOperation(ctx)
	p.run.begin(cancel, time.Now())
	p.app.CompactSession(ctx, cancel, additionalPrompt)

	return tea.Batch(
		cancelCmd,
		p.setWorking(true),
		p.setPendingResponse(true),
		p.messages.ScrollToBottom(),
	)
}
