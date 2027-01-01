package chat

import (
	"cmp"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/docker/docker-agent/pkg/app"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/tui/components/notification"
	"github.com/docker/docker-agent/pkg/tui/core"
	"github.com/docker/docker-agent/pkg/tui/core/layout"
	msgtypes "github.com/docker/docker-agent/pkg/tui/messages"
)

// maxQueuedMessages is the maximum number of messages that can be queued
const maxQueuedMessages = 5

// maxQueuedRecalls bounds the number of tool-produced recalls held in the
// local queue when draining is blocked (e.g. by a startup dialog or slow hook).
const maxQueuedRecalls = app.MaxQueuedRecalls

type queuedMessage struct {
	id             string
	content        string
	runtimeContent string
	attachments    []msgtypes.Attachment
	followUp       bool
	recall         bool
	releaseRecall  func()
	order          uint64
}

// steerSentMsg reports that a message was handed to the runtime's steer
// queue; steerFailedMsg carries the message back for local queueing when
// steering was rejected (e.g. steer queue full).
type (
	steerSentMsg struct {
		inputResult

		pending queuedMessage
	}
	steerFailedMsg struct {
		inputResult

		original msgtypes.SendMsg
	}
	followUpSentMsg struct {
		inputResult

		pending queuedMessage
	}
	followUpFailedMsg struct {
		inputResult

		original msgtypes.SendMsg
	}
)

// messageQueue tracks local queued messages, in-flight steer/follow-up drafts,
// and startup prompt ordering. Its zero value is ready for use.
type messageQueue struct {
	queued             []queuedMessage
	pending            []queuedMessage
	sequence           uint64
	startupPrompts     msgtypes.StartupPromptsMsg
	startupOrder       uint64
	startupDispatching bool
	startupCancelled   bool
}

func (q *messageQueue) len() int {
	return len(q.queued) + len(q.startupPrompts.Prompts)
}

func (q *messageQueue) nextOrder() uint64 {
	q.sequence++
	return q.sequence
}

func (q *messageQueue) queuedRecalls() int {
	n := 0
	for _, m := range q.queued {
		if m.recall {
			n++
		}
	}
	return n
}

func (q *messageQueue) enqueue(msg msgtypes.SendMsg) (int, bool) {
	// If queue is full, reject user messages; recalls get their own bounded
	// reserve so they can still queue behind a full user queue without allowing
	// unbounded in-memory growth when draining is blocked.
	if msg.Recall {
		if q.queuedRecalls() >= maxQueuedRecalls {
			return q.len(), false
		}
	} else if len(q.queued) >= maxQueuedMessages {
		return q.len(), false
	}
	q.queued = append(q.queued, queuedMessage{
		content:       msg.Content,
		attachments:   msg.Attachments,
		recall:        msg.Recall,
		releaseRecall: msg.ReleaseRecall,
		order:         q.nextOrder(),
	})
	return q.len(), true
}

func (q *messageQueue) hasStartupPending() bool {
	return q.startupDispatching || len(q.startupPrompts.Prompts) != 0
}

func (q *messageQueue) addPending(msg queuedMessage) {
	if msg.order == 0 {
		msg.order = q.nextOrder()
	}
	q.pending = append(q.pending, msg)
}

func (q *messageQueue) consumePending(content string) bool {
	for i, msg := range q.pending {
		if msg.runtimeContent != content && msg.runtimeContent != strings.TrimSuffix(content, "\n") {
			continue
		}
		q.pending = append(q.pending[:i], q.pending[i+1:]...)
		return true
	}
	return false
}

func (q *messageQueue) orderedPending() []queuedMessage {
	pending := slices.Concat(q.pending, q.queued)
	for _, prompt := range q.startupPrompts.Prompts {
		pending = append(pending, queuedMessage{content: prompt, order: q.startupOrder})
	}
	if len(pending) == 0 {
		return nil
	}
	slices.SortStableFunc(pending, func(a, b queuedMessage) int { return cmp.Compare(a.order, b.order) })
	return pending
}

func (q *messageQueue) applyRestore(remaining []queuedMessage) {
	q.pending = remaining
	q.reset()
}

func (q *messageQueue) reserveStartupOrder() {
	// All remaining arguments keep the batch's place across turns and dialogs.
	if q.startupOrder == 0 {
		q.startupOrder = q.nextOrder()
	}
}

func (q *messageQueue) reserveStartup(msg msgtypes.StartupPromptsMsg) {
	q.reserveStartupOrder()
	q.startupPrompts = msg
	q.startupDispatching = true
}

func (q *messageQueue) releaseStartup() {
	q.startupPrompts = msgtypes.StartupPromptsMsg{}
	q.startupDispatching = false
}

func (q *messageQueue) deferStartup(msg msgtypes.StartupPromptsMsg, ready bool) bool {
	q.reserveStartupOrder()
	if ready && q.startupFirst() {
		q.releaseStartup()
		return false
	}
	q.startupDispatching = false
	q.startupPrompts = msg
	return true
}

func (q *messageQueue) finishStartup() {
	q.startupOrder = 0
	q.releaseStartup()
}

func (q *messageQueue) startupFirst() bool {
	return len(q.queued) == 0 || q.startupOrder < q.queued[0].order
}

func (q *messageQueue) popNext(readyForNextTurn bool) (*msgtypes.StartupPromptsMsg, *queuedMessage) {
	if q.startupDispatching {
		return nil, nil
	}
	if len(q.startupPrompts.Prompts) > 0 && q.startupFirst() {
		if !readyForNextTurn {
			return nil, nil
		}
		q.startupDispatching = true
		return new(q.startupPrompts), nil
	}
	if len(q.queued) == 0 {
		return nil, nil
	}

	queued := q.queued[0]
	q.queued[0] = queuedMessage{} // zero out to allow GC
	q.queued = q.queued[1:]
	return nil, &queued
}

func (q *messageQueue) reset() {
	if q.startupOrder != 0 {
		q.startupCancelled = true
	}
	for _, m := range q.queued {
		if m.releaseRecall != nil {
			m.releaseRecall()
		}
	}
	q.queued = nil
	q.startupPrompts = msgtypes.StartupPromptsMsg{}
	q.startupOrder = 0
	q.startupDispatching = false
}

func (q *messageQueue) previews() []string {
	previews := make([]string, 0, len(q.queued)+1)
	var startup string
	if n := len(q.startupPrompts.Prompts); n > 0 {
		startup = fmt.Sprintf("%d startup prompt(s)", n)
	}
	for _, qm := range q.queued {
		if startup != "" && q.startupOrder < qm.order {
			previews = append(previews, startup)
			startup = ""
		}
		// Take first line and limit length for preview
		content := strings.TrimSpace(qm.content)
		if idx := strings.IndexAny(content, "\n\r"); idx != -1 {
			content = content[:idx]
		}
		previews = append(previews, content)
	}
	if startup != "" {
		previews = append(previews, startup)
	}
	return previews
}

// QueueLength returns the number of queued messages
func (p *chatPage) QueueLength() int {
	return p.queue.len()
}

// enqueueMessage appends the message to the local queue consumed when the
// current stream stops, and reports the result to the user.
func (p *chatPage) enqueueMessage(msg msgtypes.SendMsg) tea.Cmd {
	queueLen, ok := p.queue.enqueue(msg)
	if !ok {
		if msg.ReleaseRecall != nil {
			msg.ReleaseRecall()
		}
		if msg.Recall {
			slog.Warn("Recall queue full; dropping excess recall", "max", maxQueuedRecalls)
			return notification.WarningCmd(fmt.Sprintf("Recall queue full (max %d recalls). Please wait.", maxQueuedRecalls))
		}
		return notification.WarningCmd(fmt.Sprintf("Queue full (max %d messages). Please wait.", maxQueuedMessages))
	}
	p.syncQueueToSidebar()

	notifyMsg := fmt.Sprintf("Message queued (%d waiting) · Ctrl+X to clear", queueLen)
	return notification.InfoCmd(notifyMsg)
}

// steerMessage injects the message into the ongoing stream via the runtime's
// steer queue. Command resolution runs inside the command goroutine so slow
// skill/agent command expansion never blocks the UI. The transcript bubble is
// added when the runtime drains the message and emits its UserMessageEvent,
// which is the moment the agent actually sees it.
func (p *chatPage) steerMessage(msg msgtypes.SendMsg) tea.Cmd {
	scope, application, sess, routingID := p.inputScope, p.app, p.app.Session(), p.routingID
	ctx := runtime.WithRecall(scope.ctx, msg.Recall)
	order := p.queue.nextOrder()
	return func() tea.Msg {
		if ctx.Err() != nil {
			return nil
		}
		content := application.ResolveInputForSession(ctx, sess, msg.Content)
		queued, err := application.QueueSteerMessageForSession(ctx, sess, content, msg.Attachments)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			slog.Warn("Failed to steer message; falling back to queue", "error", err)
			return routeInputResult(routingID, steerFailedMsg{inputResult: inputResult{scope}, original: msg})
		}
		if !scope.track(queued, false) {
			return nil
		}
		return routeInputResult(routingID, steerSentMsg{inputResult: inputResult{scope}, pending: queuedMessage{id: queued.ID, content: msg.Content, runtimeContent: content, attachments: msg.Attachments, order: order}})
	}
}

func (p *chatPage) followUpMessage(msg msgtypes.SendMsg) tea.Cmd {
	scope, application, sess, routingID := p.inputScope, p.app, p.app.Session(), p.routingID
	ctx := runtime.WithRecall(scope.ctx, msg.Recall)
	order := p.queue.nextOrder()
	return func() tea.Msg {
		if ctx.Err() != nil {
			return nil
		}
		content := application.ResolveInputForSession(ctx, sess, msg.Content)
		queued, err := application.QueueFollowUpMessageForSession(ctx, sess, content, msg.Attachments)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			slog.Warn("Failed to enqueue follow-up; falling back to local queue", "error", err)
			return routeInputResult(routingID, followUpFailedMsg{inputResult: inputResult{scope}, original: msg})
		}
		if !scope.track(queued, true) {
			return nil
		}
		return routeInputResult(routingID, followUpSentMsg{inputResult: inputResult{scope}, pending: queuedMessage{id: queued.ID, content: msg.Content, runtimeContent: content, attachments: msg.Attachments, followUp: true, order: order}})
	}
}

func (p *chatPage) addPendingMessage(msg queuedMessage) {
	p.queue.addPending(msg)
}

func (p *chatPage) consumePendingMessage(content string) {
	p.queue.consumePending(content)
}

func (p *chatPage) restorePendingMessages() tea.Cmd {
	pending := p.queue.orderedPending()
	if len(pending) == 0 {
		return notification.InfoCmd("No pending messages")
	}

	restored := make([]string, 0, len(pending))
	var restoredAttachments []msgtypes.Attachment
	remaining := make([]queuedMessage, 0, len(p.queue.pending))
	for _, msg := range pending {
		if msg.id != "" && !p.app.CancelPendingMessage(p.ctx(), runtime.QueuedMessage{ID: msg.id}, msg.followUp) {
			remaining = append(remaining, msg)
			continue
		}
		restored = append(restored, msg.content)
		restoredAttachments = append(restoredAttachments, msg.attachments...)
	}
	if len(restored) == 0 {
		return notification.InfoCmd("No pending messages")
	}

	p.queue.applyRestore(remaining)
	p.syncQueueToSidebar()
	restore := msgtypes.RestorePendingMessagesMsg{Content: strings.Join(restored, "\n"), Attachments: restoredAttachments}
	if p.routingID == "" {
		return core.CmdHandler(restore)
	}
	scope := p.inputScope
	return core.CmdHandler(msgtypes.RoutedMsg{
		SessionID: p.routingID, Inner: restore,
		Valid: func() bool { return scope.ctx.Err() == nil },
	})
}

// StartupCancelled reports whether the page's single CLI batch was cleared during dispatch.
func StartupCancelled(page Page) bool {
	p, ok := page.(*chatPage)
	return ok && p.queue.startupCancelled
}

// ReserveStartupPrompts keeps editor sends behind a pending UI action.
func ReserveStartupPrompts(page Page, msg msgtypes.StartupPromptsMsg) {
	if p, ok := page.(*chatPage); ok {
		p.queue.reserveStartup(msg)
		p.syncQueueToSidebar()
	}
}

// ReleaseStartupPrompts lets the dispatched command start its turn.
func ReleaseStartupPrompts(page Page) {
	if p, ok := page.(*chatPage); ok {
		p.queue.releaseStartup()
		p.syncQueueToSidebar()
	}
}

// DeferStartupPrompts holds the remaining arguments outside the bounded editor
// queue. A paused stream can still own the turn while a dialog waits for input.
func DeferStartupPrompts(page Page, msg msgtypes.StartupPromptsMsg) bool {
	p, ok := page.(*chatPage)
	if !ok {
		return false
	}
	deferred := p.queue.deferStartup(msg, p.readyForNextTurn())
	p.syncQueueToSidebar()
	return deferred
}

func (p *chatPage) readyForNextTurn() bool {
	return p.run.isIdle() && !p.stream.isActive()
}

// FinishStartupPrompts resumes editor input when the final argument was a UI
// command or authentication dialog and no stream completion event will follow.
func FinishStartupPrompts(page Page) tea.Cmd {
	p, ok := page.(*chatPage)
	if !ok {
		return nil
	}
	p.queue.finishStartup()
	p.syncQueueToSidebar()
	if !p.readyForNextTurn() {
		return nil
	}
	return p.processNextQueuedMessage()
}

// processNextQueuedMessage pops the next message from the queue and processes it.
// Returns nil if the queue is empty.
func (p *chatPage) processNextQueuedMessage() tea.Cmd {
	startup, queued := p.queue.popNext(p.readyForNextTurn())
	if startup != nil {
		return p.global(core.CmdHandler(*startup))
	}
	if queued == nil {
		return nil
	}
	p.syncQueueToSidebar()

	msg := msgtypes.SendMsg{
		Content:       queued.content,
		Attachments:   queued.attachments,
		Recall:        queued.recall,
		ReleaseRecall: queued.releaseRecall,
	}

	return p.processMessage(msg)
}

func (p *chatPage) resetQueue() {
	p.queue.reset()
	p.syncQueueToSidebar()
}

// handleClearQueue clears all queued messages and shows a notification.
func (p *chatPage) handleClearQueue() (layout.Model, tea.Cmd) {
	count := p.QueueLength()
	if count == 0 {
		return p, notification.InfoCmd("No messages queued")
	}

	p.resetQueue()

	var msg string
	if count == 1 {
		msg = "Cleared 1 queued message"
	} else {
		msg = fmt.Sprintf("Cleared %d queued messages", count)
	}
	return p, notification.SuccessCmd(msg)
}

// syncQueueToSidebar updates the sidebar with truncated previews of queued messages.
func (p *chatPage) syncQueueToSidebar() {
	p.sidebar.SetQueuedMessages(p.queue.previews()...)
}
