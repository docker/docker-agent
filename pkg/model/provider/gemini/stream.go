package gemini

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"uuid"

	"google.golang.org/genai/interactions/models/interactions"
	"google.golang.org/genai/interactions/types/stream"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/tools"
)

type eventStream = stream.EventStream[interactions.InteractionSSEStreamEvent]

// streamAdapter adapts an Interactions event stream to chat.MessageStream.
// The request is sent on the first Recv, so the runtime's idle timeout also
// covers the wait for the first byte.
type streamAdapter struct {
	cancel     context.CancelFunc
	open       func() (*eventStream, error)
	model      string
	trackUsage bool

	mu     sync.Mutex
	events *eventStream
	closed bool

	turn     turn
	finished bool
	// failure, when set, is returned once before the stream ends.
	failure error
}

// newStreamAdapter sends the request with a child of ctx that Close cancels,
// so closing also aborts a request still waiting for its response.
func newStreamAdapter(ctx context.Context, open func(context.Context) (*eventStream, error), model string, trackUsage bool) *streamAdapter {
	ctx, cancel := context.WithCancel(ctx)
	return &streamAdapter{
		cancel:     cancel,
		open:       func() (*eventStream, error) { return open(ctx) },
		model:      model,
		trackUsage: trackUsage,
		turn:       newTurn(),
	}
}

func (a *streamAdapter) Recv() (chat.MessageStreamResponse, error) {
	if a.isClosed() {
		return chat.MessageStreamResponse{}, io.EOF
	}
	if err := a.failure; err != nil {
		a.failure = nil
		return chat.MessageStreamResponse{}, err
	}
	if a.finished {
		return chat.MessageStreamResponse{}, io.EOF
	}
	events, err := a.eventStream()
	if err != nil {
		a.finished = true
		return chat.MessageStreamResponse{}, err
	}

	for events.Next() {
		delta, done, err := a.turn.handle(events.Value().Data)
		if err != nil {
			return a.fail(err)
		}
		if done {
			return a.finish()
		}
		if delta != nil {
			return a.response(*delta), nil
		}
	}

	a.finished = true
	if a.isClosed() {
		return chat.MessageStreamResponse{}, io.EOF
	}
	if err := events.Err(); err != nil {
		return a.fail(wrapGeminiError(err))
	}
	if !a.turn.ended() {
		// Finishing here would run tool calls whose arguments never arrived.
		return a.fail(fmt.Errorf("gemini: stream ended before the interaction finished: %w", io.ErrUnexpectedEOF))
	}
	return a.finish()
}

func (a *streamAdapter) Close() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.closed = true
	a.cancel()
	if a.events != nil {
		_ = a.events.Close()
	}
}

func (a *streamAdapter) eventStream() (*eventStream, error) {
	a.mu.Lock()
	events, closed := a.events, a.closed
	a.mu.Unlock()
	if closed {
		return nil, io.EOF
	}
	if events != nil {
		return events, nil
	}

	events, err := a.open()
	if err != nil {
		if a.isClosed() {
			return nil, io.EOF
		}
		return nil, wrapGeminiError(err)
	}

	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		_ = events.Close()
		return nil, io.EOF
	}
	a.events = events
	return events, nil
}

func (a *streamAdapter) isClosed() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.closed
}

func (a *streamAdapter) finish() (chat.MessageStreamResponse, error) {
	a.finished = true
	delta, reason, err := a.turn.finish()
	if err != nil {
		return a.fail(err)
	}
	delta.Role = string(chat.MessageRoleAssistant)
	resp := a.response(delta)
	resp.Choices[0].FinishReason = reason
	if a.trackUsage {
		resp.Usage = a.turn.finalUsage()
	}
	return resp, nil
}

// fail ends the stream with err. The failed interaction is billed, so the usage
// it reported, if any, comes first.
func (a *streamAdapter) fail(err error) (chat.MessageStreamResponse, error) {
	a.finished = true
	if a.trackUsage {
		if usage := a.turn.finalUsage(); usage != nil {
			a.failure = err
			return chat.MessageStreamResponse{Usage: usage}, nil
		}
	}
	return chat.MessageStreamResponse{}, err
}

func (a *streamAdapter) response(delta chat.MessageDelta) chat.MessageStreamResponse {
	return chat.MessageStreamResponse{
		ID:      a.turn.interactionID,
		Model:   a.model,
		Choices: []chat.MessageStreamChoice{{Delta: delta}},
	}
}

// turn accumulates the state of one model turn across stream events and the
// SDK's automatic continuation hops.
type turn struct {
	interactionID string
	status        interactions.InteractionStatus
	toolCalls     bool
	// stepError is the error a model output step reported, if any.
	stepError string

	// calls are this hop's function call steps, by step index.
	calls map[int]*functionCall
	// pending are calls whose arguments were not streamed yet.
	pending []*functionCall

	usage       usageTracker
	serviceTier string
}

type functionCall struct {
	id         string
	providerID string
	// arguments is the full argument object from step.start, used when the
	// arguments are not streamed.
	arguments string
	streamed  bool
}

func newTurn() turn {
	return turn{calls: map[int]*functionCall{}}
}

// handle applies one event and returns the delta to forward, if any, and
// whether the turn is over.
func (t *turn) handle(event interactions.InteractionSSEEvent) (*chat.MessageDelta, bool, error) {
	switch event.Type {
	case interactions.InteractionSSEEventTypeInteractionCreated:
		t.startHop(event.InteractionCreatedEvent.Interaction.ID)
	case interactions.InteractionSSEEventTypeInteractionStatusUpdate:
		update := event.InteractionStatusUpdate
		t.status = interactions.InteractionStatus(update.Status)
		t.usage.set(update.Usage)
	case interactions.InteractionSSEEventTypeStepStart:
		return t.startStep(event.StepStart.Index, event.StepStart.Step), false, nil
	case interactions.InteractionSSEEventTypeStepDelta:
		if metadata := event.StepDelta.Metadata; metadata != nil {
			t.usage.set(metadata.TotalUsage)
		}
		return t.applyDelta(event.StepDelta.Index, event.StepDelta.Delta), false, nil
	case interactions.InteractionSSEEventTypeStepStop:
		t.usage.set(event.StepStop.Usage)
		return t.stopStep(event.StepStop.Index), false, nil
	case interactions.InteractionSSEEventTypeInteractionCompleted:
		interaction := event.InteractionCompletedEvent.Interaction
		t.interactionID = interaction.ID
		t.status = interactions.InteractionStatus(interaction.Status)
		t.usage.set(interaction.Usage)
		if interaction.ServiceTier != nil {
			t.serviceTier = string(*interaction.ServiceTier)
		}
		// The SDK resumes a hop that stopped at the per-request decode limit.
		return nil, t.status != interactions.InteractionStatusRequiresContinuation, nil
	case interactions.InteractionSSEEventTypeError:
		return nil, false, streamEventError(event.ErrorEvent.Error)
	default:
		slog.Debug("Gemini: ignoring unknown interaction event")
	}
	return nil, false, nil
}

// startHop resets per-hop state: status, step indexes and usage restart with
// every continuation hop.
func (t *turn) startHop(id string) {
	t.interactionID = id
	t.status = interactions.InteractionStatusInProgress
	t.usage.nextHop()
	clear(t.calls)
}

func (t *turn) startStep(index int, step interactions.Step) *chat.MessageDelta {
	switch step.Type {
	case interactions.StepTypeFunctionCall:
		return t.startFunctionCall(index, step.FunctionCallStep)
	case interactions.StepTypeThought:
		thought := step.ThoughtStep
		delta := &chat.MessageDelta{ThoughtSignature: decodeThoughtSignature(thought.Signature)}
		for _, summary := range thought.Summary {
			if summary.TextContent != nil {
				delta.ReasoningContent += summary.TextContent.Text
			}
		}
		return nonEmpty(delta)
	case interactions.StepTypeModelOutput:
		output := step.ModelOutputStep
		if output.Error != nil && output.Error.Message != nil {
			t.stepError = *output.Error.Message
		}
		delta := &chat.MessageDelta{}
		for _, content := range output.Content {
			switch {
			case content.TextContent != nil:
				delta.Content += content.TextContent.Text
			case content.ImageContent != nil:
				if media, ok := decodeMedia(content.ImageContent.Data, (*string)(content.ImageContent.MimeType)); ok {
					delta.Media = append(delta.Media, media)
				}
			}
		}
		return nonEmpty(delta)
	default:
		slog.Debug("Gemini: ignoring server-side step", "type", step.Type)
		return nil
	}
}

func (t *turn) startFunctionCall(index int, step *interactions.FunctionCallStep) *chat.MessageDelta {
	arguments := "{}"
	if len(step.Arguments) > 0 {
		if data, err := json.Marshal(step.Arguments); err == nil {
			arguments = string(data)
		}
	}
	call := &functionCall{id: "call_" + uuid.NewV4().String(), providerID: step.ID, arguments: arguments}
	t.calls[index] = call
	t.pending = append(t.pending, call)
	t.toolCalls = true
	slog.Debug("Gemini: function call", "name", step.Name, "id", call.id, "provider_id", call.providerID)
	return &chat.MessageDelta{ToolCalls: []tools.ToolCall{{
		ID:         call.id,
		ProviderID: call.providerID,
		Type:       "function",
		Function:   tools.FunctionCall{Name: step.Name},
	}}}
}

func (t *turn) applyDelta(index int, data interactions.StepDeltaData) *chat.MessageDelta {
	switch data.Type {
	case interactions.StepDeltaDataTypeArgumentsDelta:
		call, ok := t.calls[index]
		if !ok || data.ArgumentsDelta.Arguments == nil {
			slog.Debug("Gemini: ignoring arguments delta without a function call step", "index", index)
			return nil
		}
		call.streamed = true
		return argumentsDelta(call, *data.ArgumentsDelta.Arguments)
	case interactions.StepDeltaDataTypeText:
		return nonEmpty(&chat.MessageDelta{Content: data.TextDelta.Text})
	case interactions.StepDeltaDataTypeThoughtSummary:
		if content := data.ThoughtSummaryDelta.Content; content != nil && content.TextContent != nil {
			return nonEmpty(&chat.MessageDelta{ReasoningContent: content.TextContent.Text})
		}
	case interactions.StepDeltaDataTypeThoughtSignature:
		return nonEmpty(&chat.MessageDelta{ThoughtSignature: decodeThoughtSignature(data.ThoughtSignatureDelta.Signature)})
	case interactions.StepDeltaDataTypeImage:
		image := data.ImageDelta
		if media, ok := decodeMedia(image.Data, (*string)(image.MimeType)); ok {
			return &chat.MessageDelta{Media: []chat.MediaDelta{media}}
		}
	default:
		slog.Debug("Gemini: ignoring step delta", "type", data.Type)
	}
	return nil
}

func (t *turn) stopStep(index int) *chat.MessageDelta {
	call, ok := t.calls[index]
	if !ok || call.streamed {
		return nil
	}
	call.streamed = true
	return argumentsDelta(call, call.arguments)
}

// ended reports whether the interaction reported a final status.
func (t *turn) ended() bool {
	switch t.status {
	case "", interactions.InteractionStatusInProgress, interactions.InteractionStatusQueued:
		return false
	default:
		return true
	}
}

// finish returns the closing delta and finish reason, or the error the
// interaction ended with.
func (t *turn) finish() (chat.MessageDelta, chat.FinishReason, error) {
	var delta chat.MessageDelta
	for _, call := range t.pending {
		if !call.streamed {
			call.streamed = true
			delta.ToolCalls = append(delta.ToolCalls, argumentsDelta(call, call.arguments).ToolCalls...)
		}
	}

	switch t.status {
	case interactions.InteractionStatusFailed, interactions.InteractionStatusCancelled:
		return delta, "", interactionError(t.status, t.stepError)
	case interactions.InteractionStatusIncomplete, interactions.InteractionStatusBudgetExceeded, interactions.InteractionStatusRequiresContinuation:
		return delta, chat.FinishReasonLength, nil
	}
	if t.toolCalls {
		return delta, chat.FinishReasonToolCalls, nil
	}
	return delta, chat.FinishReasonStop, nil
}

// finalUsage is the usage of all hops, or nil when none was reported.
func (t *turn) finalUsage() *chat.Usage {
	usage := t.usage.total()
	if usage != nil {
		usage.ServiceTier = t.serviceTier
	}
	return usage
}

// usageTracker sums usage across continuation hops; within a hop, every
// report is cumulative.
type usageTracker struct {
	prior chat.Usage
	hop   *interactions.Usage
	seen  bool
}

func (u *usageTracker) set(usage *interactions.Usage) {
	if usage != nil {
		u.hop = usage
		u.seen = true
	}
}

func (u *usageTracker) nextHop() {
	if u.hop != nil {
		u.prior = addUsage(u.prior, convertUsage(u.hop))
		u.hop = nil
	}
}

func (u *usageTracker) total() *chat.Usage {
	if !u.seen {
		return nil
	}
	total := u.prior
	if u.hop != nil {
		total = addUsage(total, convertUsage(u.hop))
	}
	return &total
}

func argumentsDelta(call *functionCall, arguments string) *chat.MessageDelta {
	return &chat.MessageDelta{ToolCalls: []tools.ToolCall{{
		ID:       call.id,
		Type:     "function",
		Function: tools.FunctionCall{Arguments: arguments},
	}}}
}

func nonEmpty(delta *chat.MessageDelta) *chat.MessageDelta {
	if delta.Content == "" && delta.ReasoningContent == "" && len(delta.ThoughtSignature) == 0 && len(delta.Media) == 0 {
		return nil
	}
	return delta
}

// convertUsage maps Interactions usage. Server-side tool results are
// additional, uncached input tokens.
func convertUsage(u *interactions.Usage) chat.Usage {
	value := func(n *int) int64 {
		if n == nil {
			return 0
		}
		return int64(*n)
	}
	return chat.Usage{
		InputTokens:       value(u.TotalInputTokens) - value(u.TotalCachedTokens) + value(u.TotalToolUseTokens),
		OutputTokens:      value(u.TotalOutputTokens) + value(u.TotalThoughtTokens),
		CachedInputTokens: value(u.TotalCachedTokens),
		ReasoningTokens:   value(u.TotalThoughtTokens),
		InputUnreported:   u.TotalInputTokens == nil,
		OutputUnreported:  u.TotalOutputTokens == nil,
	}
}

func addUsage(a, b chat.Usage) chat.Usage {
	return chat.Usage{
		InputTokens:       a.InputTokens + b.InputTokens,
		OutputTokens:      a.OutputTokens + b.OutputTokens,
		CachedInputTokens: a.CachedInputTokens + b.CachedInputTokens,
		ReasoningTokens:   a.ReasoningTokens + b.ReasoningTokens,
		InputUnreported:   a.InputUnreported || b.InputUnreported,
		OutputUnreported:  a.OutputUnreported || b.OutputUnreported,
	}
}

func decodeThoughtSignature(signature *string) []byte {
	if signature == nil || *signature == "" {
		return nil
	}
	decoded, err := base64.StdEncoding.DecodeString(*signature)
	if err != nil {
		// Replay falls back to the skip-validation sentinel.
		slog.Warn("Gemini: dropping thought signature that is not valid base64", "error", err)
		return nil
	}
	return decoded
}

func decodeMedia(data, mimeType *string) (chat.MediaDelta, bool) {
	if data == nil || *data == "" {
		return chat.MediaDelta{}, false
	}
	decoded, err := base64.StdEncoding.DecodeString(*data)
	if err != nil {
		slog.Warn("Gemini: dropping generated media that is not valid base64", "error", err)
		return chat.MediaDelta{}, false
	}
	media := chat.MediaDelta{Data: decoded, Size: int64(len(decoded))}
	if mimeType != nil {
		media.MimeType = *mimeType
	}
	return media, true
}
