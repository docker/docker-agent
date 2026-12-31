package app

import (
	"context"
	"uuid"

	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tui/messages"
)

// Steer queues a user message for mid-turn injection into the running agent.
func (a *App) Steer(ctx context.Context, msg runtime.QueuedMessage) error {
	msg.Recall = msg.Recall || runtime.IsRecall(ctx)
	return a.runtime.Steer(ctx, msg)
}

// FollowUp queues a user message for a separate turn after the current turn.
func (a *App) FollowUp(ctx context.Context, msg runtime.QueuedMessage) error {
	msg.Recall = msg.Recall || runtime.IsRecall(ctx)
	return a.runtime.FollowUp(ctx, msg)
}

// CancelPendingMessage withdraws a queued steer or follow-up before the runtime
// consumes it. Runtimes without queue cancellation support return false.
func (a *App) CancelPendingMessage(ctx context.Context, msg runtime.QueuedMessage, followUp bool) bool {
	canceler, ok := a.runtime.(runtime.PendingMessageCanceler)
	if !ok {
		return false
	}
	if followUp {
		return canceler.CancelFollowUp(ctx, msg.ID)
	}
	return canceler.CancelSteer(ctx, msg.ID)
}

// SteerMessage resolves attachments into message parts and queues the result
// for mid-turn injection into the running agent.
func (a *App) SteerMessage(ctx context.Context, content string, attachments []messages.Attachment) error {
	_, err := a.QueueSteerMessage(ctx, content, attachments)
	return err
}

// QueueSteerMessage is SteerMessage with the queue entry returned for cancellation.
func (a *App) QueueSteerMessage(ctx context.Context, content string, attachments []messages.Attachment) (runtime.QueuedMessage, error) {
	return a.QueueSteerMessageForSession(ctx, a.session, content, attachments)
}

// QueueSteerMessageForSession uses the caller's session snapshot during asynchronous attachment resolution.
func (a *App) QueueSteerMessageForSession(ctx context.Context, sess *session.Session, content string, attachments []messages.Attachment) (runtime.QueuedMessage, error) {
	msg, err := a.prepareQueuedMessage(ctx, sess, content, attachments)
	if err != nil {
		return msg, err
	}
	return msg, a.runtime.Steer(ctx, msg)
}

// FollowUpMessage resolves attachments and queues a message for a separate turn
// after the current agent turn finishes.
func (a *App) FollowUpMessage(ctx context.Context, content string, attachments []messages.Attachment) error {
	_, err := a.QueueFollowUpMessage(ctx, content, attachments)
	return err
}

// QueueFollowUpMessage is FollowUpMessage with the queue entry returned for cancellation.
func (a *App) QueueFollowUpMessage(ctx context.Context, content string, attachments []messages.Attachment) (runtime.QueuedMessage, error) {
	return a.QueueFollowUpMessageForSession(ctx, a.session, content, attachments)
}

// QueueFollowUpMessageForSession uses the caller's session snapshot during asynchronous attachment resolution.
func (a *App) QueueFollowUpMessageForSession(ctx context.Context, sess *session.Session, content string, attachments []messages.Attachment) (runtime.QueuedMessage, error) {
	msg, err := a.prepareQueuedMessage(ctx, sess, content, attachments)
	if err != nil {
		return msg, err
	}
	return msg, a.runtime.FollowUp(ctx, msg)
}

func (a *App) prepareQueuedMessage(ctx context.Context, sess *session.Session, content string, attachments []messages.Attachment) (runtime.QueuedMessage, error) {
	msg := runtime.QueuedMessage{ID: uuid.NewV4().String(), Content: content, Recall: runtime.IsRecall(ctx)}
	if err := ctx.Err(); err != nil {
		return msg, err
	}
	if len(attachments) > 0 {
		msg.MultiContent = a.buildUserMultiContent(ctx, sess, content, attachments)
	}
	return msg, ctx.Err()
}
