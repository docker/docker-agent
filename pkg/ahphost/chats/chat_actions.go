package chats

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"math"
	"slices"
	"time"

	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"

	"github.com/docker/docker-agent/pkg/ahphost/protocol"
)

var errNoResultConfirmation = errors.New("this host does not hold tool results for confirmation")

func (cs *Chats) registerChatActions(s *protocol.Server) {
	protocol.OnAction(s, func(ctx context.Context, _ ahptypes.URI, a *ahptypes.ChatTurnStartedAction) protocol.Rule {
		// Built before the hub lock: chat attachments read other chats.
		prompt, promptErr := cs.prompt(a.Message)
		model := modelID(a.Message)
		var effectBytes int64
		if prompt != nil {
			effectBytes = promptBytes(prompt)
		}
		return protocol.Rule{
			Validate: func(ch protocol.Channel) error {
				c, ok := ch.(*chatChannel)
				if !ok {
					return errors.New("not a chat channel")
				}
				if promptErr != nil {
					return promptErr
				}
				if err := cs.checkModel(c.session.state.Provider, a.Message); err != nil {
					return err
				}
				// The reducer parses it when the turn ends.
				if _, err := time.Parse(time.RFC3339Nano, a.StartedAt); err != nil {
					return errors.New("startedAt is not an RFC 3339 timestamp")
				}
				switch {
				case c.session.state.Lifecycle != ahptypes.SessionLifecycleReady:
					return errors.New("the session is not ready")
				case c.state.ActiveTurn != nil:
					return errors.New("a turn is in progress")
				case a.TurnId == "" || hasTurn(c.state, a.TurnId):
					return errors.New("the turn needs a new turnId")
				case a.QueuedMessageId != nil:
					return errors.New("the host starts queued messages itself")
				}
				if c.runner != nil {
					return c.runner.start(ctx, a.TurnId, prompt, model, cs.now())
				}
				return nil
			},
			Effect:      func() {},
			EffectBytes: effectBytes,
		}
	})

	protocol.OnAction(s, func(_ context.Context, _ ahptypes.URI, a *ahptypes.ChatTurnCancelledAction) protocol.Rule {
		var runner *chatRunner
		var run *turnRun
		return protocol.Rule{
			Validate: func(ch protocol.Channel) error {
				c, ok := ch.(*chatChannel)
				if !ok {
					return errors.New("not a chat channel")
				}
				if c.state.ActiveTurn == nil || c.state.ActiveTurn.Id != a.TurnId {
					return errors.New("no such active turn")
				}
				// The reducer converts it to a time.Duration.
				if a.Duration < 0 || a.Duration > math.MaxInt64/int64(time.Millisecond) {
					return errors.New("invalid duration")
				}
				if c.runner != nil {
					runner = c.runner
					run = c.runner.markCancelled(a.TurnId)
				}
				return nil
			},
			Effect: func() {
				if runner != nil && run != nil {
					runner.cancelRun(run)
				}
			},
		}
	})

	protocol.OnAction(s, func(ctx context.Context, _ ahptypes.URI, a *ahptypes.ChatTurnResumeAction) protocol.Rule {
		return protocol.Rule{
			Validate: func(ch protocol.Channel) error {
				c, ok := ch.(*chatChannel)
				if !ok {
					return errors.New("not a chat channel")
				}
				if !resumable(c.state, a.TurnId) {
					return errors.New("the turn is not the latest resumable failed turn")
				}
				if c.runner != nil {
					return c.runner.resume(ctx, a.TurnId)
				}
				return nil
			},
		}
	})

	protocol.OnAction(s, func(_ context.Context, _ ahptypes.URI, a *ahptypes.ChatTruncatedAction) protocol.Rule {
		return protocol.Rule{
			Validate: func(ch protocol.Channel) error {
				c, ok := ch.(*chatChannel)
				if !ok {
					return errors.New("not a chat channel")
				}
				if a.TurnId != nil && !hasTurn(c.state, *a.TurnId) {
					return errors.New("no such completed turn")
				}
				if c.runner != nil {
					return c.runner.truncate(a.TurnId)
				}
				return nil
			},
		}
	})

	protocol.OnAction(s, func(ctx context.Context, channel ahptypes.URI, a *ahptypes.ChatToolCallConfirmedAction) protocol.Rule {
		caller := protocol.Caller(ctx)
		// A client denies a call of its own tool it will not run.
		declined := false
		return protocol.Rule{
			Validate: onChat(func(chat *ahptypes.ChatState, _ *ahptypes.SessionState) error {
				if a.EditedToolInput != nil {
					return errors.New("this host does not run edited tool input")
				}
				if call, err := clientToolCall(chat, a.TurnId, a.ToolCallId); err == nil && runBy(call, caller) && !a.Approved {
					declined = true
					return nil
				}
				if !awaitsConfirmation(chat, a.TurnId, a.ToolCallId) {
					return errors.New("the tool call is not pending confirmation")
				}
				return nil
			}),
			Effect: func() {
				r := cs.runner(channel)
				if declined {
					if r != nil {
						r.completeClientCall(a.ToolCallId, declinedResult(a))
					}
					return
				}
				if r == nil || !r.confirm(ctx, a) {
					slog.WarnContext(ctx, "AHP tool confirmation reached no waiting call", "chat", channel, "tool_call_id", a.ToolCallId)
				}
			},
		}
	})

	protocol.OnAction(s, func(ctx context.Context, channel ahptypes.URI, a *ahptypes.ChatToolCallCompleteAction) protocol.Rule {
		if a.RequiresResultConfirmation != nil && *a.RequiresResultConfirmation {
			return protocol.Reject(errNoResultConfirmation)
		}
		return protocol.Rule{
			Validate: onClientToolCall(protocol.Caller(ctx), a.TurnId, a.ToolCallId, "only the client that runs the tool completes it"),
			Effect:   cs.withRunner(channel, func(r *chatRunner) { r.completeClientCall(a.ToolCallId, toolResult(a.Result)) }),
		}
	})

	protocol.OnAction(s, func(ctx context.Context, _ ahptypes.URI, a *ahptypes.ChatToolCallContentChangedAction) protocol.Rule {
		return protocol.Rule{
			Validate: onClientToolCall(protocol.Caller(ctx), a.TurnId, a.ToolCallId, "only the client that runs the tool reports its output"),
		}
	})

	protocol.OnAction(s, func(context.Context, ahptypes.URI, *ahptypes.ChatToolCallResultConfirmedAction) protocol.Rule {
		return protocol.Rule{Validate: onChat(func(*ahptypes.ChatState, *ahptypes.SessionState) error {
			return errNoResultConfirmation
		})}
	})

	protocol.OnAction(s, func(ctx context.Context, channel ahptypes.URI, a *ahptypes.ChatPendingMessageSetAction) protocol.Rule {
		// Built before the hub lock, as a turn's: a message with attachments
		// the host cannot read is refused when sent.
		prompt, promptErr := cs.prompt(a.Message)
		var queued queuedPrompt
		if a.Kind == ahptypes.PendingMessageKindQueued && promptErr == nil {
			queued = queuedPrompt{message: prompt, bytes: promptBytes(prompt)}
		}
		var effect func()
		return protocol.Rule{
			Validate: func(ch protocol.Channel) error {
				c, ok := ch.(*chatChannel)
				if !ok {
					return errors.New("not a chat channel")
				}
				if promptErr != nil {
					return promptErr
				}
				if err := cs.checkModel(c.session.state.Provider, a.Message); err != nil {
					return err
				}
				if a.Id == "" {
					return errors.New("a pending message needs an id")
				}
				if a.Kind != ahptypes.PendingMessageKindQueued && a.Kind != ahptypes.PendingMessageKindSteering {
					return errors.New("unknown pending message kind")
				}
				if queued.bytes-c.queuedPrompts[a.Id].bytes > c.queuedBudget.limit-c.queuedBudget.used {
					return errQueuedPromptBudget
				}
				if a.Kind == ahptypes.PendingMessageKindQueued && !cs.runnerBudget.canEverFit(queuedStartOpBytes(modelID(a.Message), prompt)) {
					return errRunnerWorkBudget
				}
				runner := c.runner
				existing := pendingMessage(c.state, a.Id)
				wasSteering := existing != nil && pendingKind(*existing) == ahptypes.PendingMessageKindSteering
				switch a.Kind {
				case ahptypes.PendingMessageKindSteering:
					if wasSteering && equalWireMessage(existing.Message, a.Message) && (runner == nil || runner.sameSteer(a.Id, prompt)) {
						return nil
					}
					wasQueuedHead := existing != nil && !wasSteering && firstQueuedID(c.state) == a.Id
					if runner != nil {
						if err := runner.stageSteer(a.Id, prompt, wasSteering); err != nil {
							return err
						}
						effect = func() {
							runner.deliverSteers()
							if wasQueuedHead {
								cs.consumeQueued(ctx, channel)
							}
						}
					}
				case ahptypes.PendingMessageKindQueued:
					if wasSteering && runner != nil {
						if err := runner.withdrawSteer(a.Id); err != nil {
							return err
						}
					}
					// The effect only wakes the runner so it cannot retain a superseded prompt.
					if runner != nil {
						effect = func() { cs.consumeQueued(ctx, channel) }
					}
				}
				// The runner can go idle as soon as the accepted action is echoed.
				c.acceptPending(a.Id, queued)
				return nil
			},
			Effect: func() {
				if effect != nil {
					effect()
				}
			},
		}
	})

	protocol.OnAction(s, func(_ context.Context, _ ahptypes.URI, a *ahptypes.ChatPendingMessageRemovedAction) protocol.Rule {
		return protocol.Rule{Validate: func(ch protocol.Channel) error {
			c, ok := ch.(*chatChannel)
			if !ok {
				return errors.New("not a chat channel")
			}
			m := pendingMessage(c.state, a.Id)
			if m == nil || pendingKind(*m) != a.Kind {
				return errors.New("no such pending message")
			}
			if c.runner != nil && a.Kind == ahptypes.PendingMessageKindSteering {
				return c.runner.withdrawSteer(a.Id)
			}
			return nil
		}}
	})

	protocol.OnAction(s, func(_ context.Context, _ ahptypes.URI, a *ahptypes.ChatInputAnswerChangedAction) protocol.Rule {
		return protocol.Rule{Validate: onChat(func(chat *ahptypes.ChatState, _ *ahptypes.SessionState) error {
			if openInput(chat, a.RequestId) == nil {
				return errors.New("no such open input request")
			}
			return nil
		})}
	})

	protocol.OnAction(s, func(ctx context.Context, channel ahptypes.URI, a *ahptypes.ChatInputCompletedAction) protocol.Rule {
		runner := cs.runner(channel)
		var answers map[string]ahptypes.ChatInputAnswer
		return protocol.Rule{
			EffectSize: func(ch protocol.Channel) int64 {
				if a.Response != ahptypes.ChatInputResponseKindAccept {
					return 0
				}
				c, ok := ch.(*chatChannel)
				if !ok {
					return 0
				}
				request := openInput(c.state, a.RequestId)
				if request == nil {
					return 0
				}
				return mergedAnswersBytes(request.Answers, a.Answers)
			},
			Validate: onChat(func(chat *ahptypes.ChatState, _ *ahptypes.SessionState) error {
				request := openInput(chat, a.RequestId)
				if request == nil || runner == nil {
					return errors.New("no such open input request")
				}
				if a.Response == ahptypes.ChatInputResponseKindAccept {
					answers = mergeAnswers(request.Answers, a.Answers)
				}
				return runner.checkAnswer(a.RequestId, a.Response, answers)
			}),
			Effect: func() {
				if err := runner.answer(ctx, a.RequestId, a.Response, answers); err != nil {
					slog.WarnContext(ctx, "AHP answer reached no waiting question", "chat", channel, "request_id", a.RequestId, "error", err)
				}
			},
		}
	})

	chatAction[*ahptypes.ChatQueuedMessagesReorderedAction](s)
	chatAction[*ahptypes.ChatDraftChangedAction](s)
	chatAction[*ahptypes.ChatIsReadChangedAction](s)
	chatAction[*ahptypes.ChatIsArchivedChangedAction](s)
}

// chatAction accepts an action of type A on any chat.
func chatAction[A any](s *protocol.Server) {
	protocol.OnAction(s, func(context.Context, ahptypes.URI, A) protocol.Rule {
		return protocol.Rule{Validate: onChat(func(*ahptypes.ChatState, *ahptypes.SessionState) error { return nil })}
	})
}

// onClientToolCall accepts an action on a running call that clientID runs.
func onClientToolCall(clientID, turnID, toolCallID, refusal string) func(protocol.Channel) error {
	return onChat(func(chat *ahptypes.ChatState, _ *ahptypes.SessionState) error {
		call, err := clientToolCall(chat, turnID, toolCallID)
		if err != nil {
			return err
		}
		if !runBy(call, clientID) {
			return errors.New(refusal)
		}
		return nil
	})
}

// withRunner runs effect on the chat's runner, if it still has one.
func (cs *Chats) withRunner(chat ahptypes.URI, effect func(*chatRunner)) func() {
	return func() {
		if r := cs.runner(chat); r != nil {
			effect(r)
		}
	}
}

// resumable reports whether turnID is the latest turn, failed with an
// error part that may be resumed, and no turn runs.
func resumable(chat *ahptypes.ChatState, turnID string) bool {
	if chat.ActiveTurn != nil || len(chat.Turns) == 0 {
		return false
	}
	last := chat.Turns[len(chat.Turns)-1]
	if last.Id != turnID || last.State != ahptypes.TurnStateError {
		return false
	}
	for _, part := range slices.Backward(last.ResponseParts) {
		if e, ok := part.Value.(*ahptypes.ErrorResponsePart); ok {
			return e.Resumable != nil && *e.Resumable
		}
	}
	return false
}

func pendingMessage(chat *ahptypes.ChatState, id string) *ahptypes.PendingMessage {
	for i := range chat.QueuedMessages {
		if chat.QueuedMessages[i].Id == id {
			return &chat.QueuedMessages[i]
		}
	}
	return nil
}

// pendingKind is the kind of an entry: absent means queued.
func pendingKind(m ahptypes.PendingMessage) ahptypes.PendingMessageKind {
	if m.Kind == nil {
		return ahptypes.PendingMessageKindQueued
	}
	return *m.Kind
}

func firstQueuedID(chat *ahptypes.ChatState) string {
	for i := range chat.QueuedMessages {
		if pendingKind(chat.QueuedMessages[i]) == ahptypes.PendingMessageKindQueued {
			return chat.QueuedMessages[i].Id
		}
	}
	return ""
}

func openInput(chat *ahptypes.ChatState, requestID string) *ahptypes.ChatInputRequest {
	if chat.ActiveTurn == nil {
		return nil
	}
	for _, part := range chat.ActiveTurn.ResponseParts {
		if in, ok := part.Value.(*ahptypes.InputRequestResponsePart); ok && in.Response == nil && in.Request.Id == requestID {
			return &in.Request
		}
	}
	return nil
}

// mergeAnswers is what the reducer keeps: drafts, overridden by the final answers.
func mergeAnswers(drafts, final map[string]ahptypes.ChatInputAnswer) map[string]ahptypes.ChatInputAnswer {
	merged := make(map[string]ahptypes.ChatInputAnswer, len(drafts)+len(final))
	maps.Copy(merged, drafts)
	maps.Copy(merged, final)
	return merged
}

func mergedAnswersBytes(drafts, final map[string]ahptypes.ChatInputAnswer) int64 {
	const entryOverhead = 128
	var size int64
	add := func(k string, a ahptypes.ChatInputAnswer) {
		size += entryOverhead + int64(len(k)) + inputAnswerBytes(a)
	}
	for k, a := range final {
		add(k, a)
	}
	for k, a := range drafts {
		if _, ok := final[k]; !ok {
			add(k, a)
		}
	}
	return size
}

func inputAnswerBytes(a ahptypes.ChatInputAnswer) int64 {
	switch v := a.Value.(type) {
	case *ahptypes.ChatInputAnswered:
		return int64(len(v.State)) + inputAnswerValueBytes(v.Value)
	case *ahptypes.ChatInputSkipped:
		return int64(len(v.State)) + stringSliceBytes(v.FreeformValues)
	default:
		return 0
	}
}

func inputAnswerValueBytes(v ahptypes.ChatInputAnswerValue) int64 {
	switch x := v.Value.(type) {
	case *ahptypes.ChatInputTextAnswerValue:
		return int64(len(x.Value))
	case *ahptypes.ChatInputSelectedAnswerValue:
		return int64(len(x.Value)) + stringSliceBytes(x.FreeformValues)
	case *ahptypes.ChatInputSelectedManyAnswerValue:
		return stringSliceBytes(x.Value) + stringSliceBytes(x.FreeformValues)
	case *ahptypes.ChatInputAnswerValueUnknown:
		return int64(cap(x.Raw))
	default:
		return 0
	}
}

func stringSliceBytes(ss []string) int64 {
	const elemOverhead = 16
	size := int64(cap(ss)) * elemOverhead
	for _, s := range ss {
		size += int64(len(s))
	}
	return size
}

func hasTurn(chat *ahptypes.ChatState, id string) bool {
	for _, t := range chat.Turns {
		if t.Id == id {
			return true
		}
	}
	return false
}

func awaitsConfirmation(chat *ahptypes.ChatState, turnID, toolCallID string) bool {
	if chat.ActiveTurn == nil || chat.ActiveTurn.Id != turnID {
		return false
	}
	for _, part := range chat.ActiveTurn.ResponseParts {
		if tc, ok := part.Value.(*ahptypes.ToolCallResponsePart); ok {
			if s, ok := tc.ToolCall.Value.(*ahptypes.ToolCallPendingConfirmationState); ok && s.ToolCallId == toolCallID {
				return true
			}
		}
	}
	return false
}
