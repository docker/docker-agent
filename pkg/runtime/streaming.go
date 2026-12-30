package runtime

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"time"
	"uuid"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/model/provider"
	"github.com/docker/docker-agent/pkg/modelerrors"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tools"
)

// streamIdleTimeoutFor resolves explicit target, entry and file settings in order.
func streamIdleTimeoutFor(p provider.Provider, stream chat.MessageStream, a *agent.Agent) time.Duration {
	cfg := p.BaseConfig().ModelConfig
	if target := dispatchedModelFrom(stream); target != nil && target.Config.ModelConfig.StreamIdleTimeout != nil {
		return target.Config.ModelConfig.StreamIdleTimeout.Duration
	}
	if cfg.StreamIdleTimeout != nil {
		return cfg.StreamIdleTimeout.Duration
	}
	if timeout := a.StreamIdleTimeout(); timeout != nil {
		return timeout.Duration
	}
	return latest.DisabledStreamIdleTimeout
}

// errStreamIdle is the sentinel error returned when the upstream model stream
// produces no SSE events for longer than the stream's idle timeout
// (streamIdleTimeoutFor). It does not wrap any standard context error so that
// the retry/fallback machinery treats it as a non-context-cancelled failure
// and surfaces a clear error message to the user. It is non-retryable except
// for the single pre-response retry granted to direct transfer_task children
// (see isRetryableIdleStream).
var errStreamIdle = errors.New("model stream stalled: no data received from upstream")

// streamResult holds the aggregated result of processing a single chat
// completion stream: the assistant's textual reply, any tool calls requested,
// and metadata such as token usage.
type streamResult struct {
	MessageID         string
	RetryOf           string
	Calls             []tools.ToolCall
	Content           string
	ReasoningContent  string
	ThinkingSignature string
	ThoughtSignature  []byte
	OpenAIResponse    *chat.OpenAIResponse
	// ProviderState is the provider's raw response, when it sent one on the
	// terminal chunk. See chat.ProviderState.
	ProviderState   *chat.ProviderState
	ResponseStarted bool
	// Media accumulates every [chat.MediaDelta] streamed during the turn
	// (e.g. generated images). Populated regardless of provider — see
	// chat.MessageDelta.Media.
	Media                []chat.MediaDelta
	Stopped              bool
	FinishReason         chat.FinishReason
	FinishReasonInferred bool
	Usage                *chat.Usage
	// UsageAttempts lists each model that ran when a server fallback spread
	// the response across models; Usage describes only the last one.
	UsageAttempts []chat.UsageAttempt
	Serving       *provider.ServingModel
	// Dispatched is the endpoint the request went to (e.g. a router's leaf),
	// before a server fallback handed it to another model.
	Dispatched *provider.ServingModel
}

// handleStream reads a chat.MessageStream to completion, emitting streaming
// events (content deltas, partial tool calls, reasoning tokens) and returning
// the aggregated streamResult. The caller is responsible for adding the
// resulting assistant message to the session.
//
// cancelStream, when non-nil, is called with errStreamIdle when the idle
// timeout fires. It must be the cancel function for the context that was
// passed to CreateChatCompletionStream so that Go's HTTP transport closes the
// underlying TCP connection and unblocks the stream reader goroutine.
//
// draft, when non-nil, stores the answer as it streams, so a reload shows what
// was shown; the caller stores the completed answer in its place.
//
// idleTimeout bounds the wait for the next SSE chunk; production callers pass
// streamIdleTimeoutFor, tests pass a short value.
//
// handleStream is a stream-aggregation routine: besides the draft it does not
// touch runtime state and can be unit-tested by feeding a mock
// chat.MessageStream.
// It is intentionally a free function rather than a method on *LocalRuntime
// so the dependency direction is explicit (the loop calls into the chunker,
// never the reverse).
func handleStream(ctx context.Context, cancelStream context.CancelCauseFunc, stream chat.MessageStream, a *agent.Agent, agentTools []tools.Tool, sess *session.Session, events EventSink, draft *answerDraft, idleTimeout time.Duration) (streamResult, error) {
	// done is closed when handleStream exits (for any reason) so the reader
	// goroutine below can detect it and stop trying to send on recvCh.
	done := make(chan struct{})
	defer close(done)
	defer stream.Close()

	type recvResult struct {
		response chat.MessageStreamResponse
		err      error
	}
	recvCh := make(chan recvResult, 1)

	// Read chunks in a dedicated goroutine so the main select below can
	// enforce both context cancellation and the idle timeout without
	// blocking on a potentially stalled network read.
	go func() {
		for {
			r, err := stream.Recv()
			select {
			case recvCh <- recvResult{r, err}:
				if err != nil {
					return
				}
			case <-done:
				return
			case <-ctx.Done():
				return
			}
		}
	}()

	var idleTimer *time.Timer
	var idleDeadline time.Time
	var idleC <-chan time.Time
	if idleTimeout != latest.DisabledStreamIdleTimeout {
		idleTimer = time.NewTimer(idleTimeout)
		idleC = idleTimer.C
		defer idleTimer.Stop()
	}

	messageID := uuid.NewV4().String()
	draft.begin(messageID)
	draft.startCheckpointing()
	defer draft.stopCheckpointing(ctx)
	var fullContent strings.Builder
	var fullReasoningContent strings.Builder
	var thinkingSignature string
	var thoughtSignature []byte
	var openAIResponse *chat.OpenAIResponse
	var providerState *chat.ProviderState
	var toolCalls []tools.ToolCall
	var media []chat.MediaDelta
	var messageUsage, startUsage *chat.Usage
	var usageAttempts []chat.UsageAttempt
	var providerFinishReason chat.FinishReason
	var responseStarted bool

	failedResult := func() streamResult {
		return streamResult{MessageID: messageID, Stopped: true, ResponseStarted: responseStarted, Usage: cmp.Or(messageUsage, startUsage), UsageAttempts: usageAttempts}
	}

	toolCallIndex := make(map[string]int)   // toolCallID -> index in toolCalls slice
	emittedPartial := make(map[string]bool) // toolCallID -> whether we've emitted a partial event

	// retractStreamed withdraws the calls a failed stream announced: a retry
	// or fallback model streams its own, and may reuse their IDs.
	retractStreamed := func() {
		var ids []string
		for _, tc := range toolCalls {
			if emittedPartial[tc.ID] {
				ids = append(ids, tc.ID)
			}
		}
		if len(ids) > 0 {
			events.Emit(ToolCallsRetracted(ids, a.Name()))
		}
	}
	toolDefMap := make(map[string]tools.Tool, len(agentTools))

	// xmlToolCallGate suppresses AgentChoice events once a <tool_call> tag is
	// seen, preventing raw XML from rendering in the TUI.
	xmlToolCallGate := false
	// serverHandoff records a server fallback: the text kept from the declined
	// model must not be mined for XML tool calls it was never allowed to make.
	serverHandoff := false
	for _, t := range agentTools {
		toolDefMap[t.Name] = t
	}

	// markerFilter strips [media-file: ...] naming markers from the assistant
	// text BEFORE it is emitted or accumulated, so markers never flash in the
	// TUI and never reach the persisted message. Provider-neutral: the strict
	// line grammar is a no-op on streams that never emit markers.
	var markerFilter mediaFileMarkerFilter

	// appendContent accumulates and emits assistant text that survived the
	// marker filter, keeping the live event text and fullContent identical
	// while gating raw <tool_call> XML out of the event stream and the draft.
	appendContent := func(content string) {
		if content == "" {
			return
		}
		fullContent.WriteString(content)
		if xmlToolCallGate {
			return
		}
		if tagIdx := strings.Index(content, "<tool_call>"); tagIdx >= 0 {
			xmlToolCallGate = true
			content = content[:tagIdx]
		}
		if content != "" {
			draft.addContent(ctx, content)
			events.Emit(AgentChoice(a.Name(), sess.ID, content, messageID))
		}
	}

	// finishAssistantText flushes the marker filter's withheld tail and pairs
	// the extracted requested paths onto the accumulated media. Called on
	// every successful completion path (terminal finish reason or bare EOF),
	// before any XML tool-call fallback parsing.
	finishAssistantText := func() {
		appendContent(markerFilter.Finish())
		applyMediaFileRequestedPaths(media, markerFilter.paths)
	}

	// applyXMLFallback extracts <tool_call> blocks from accumulated content when
	// no structured tool calls were received. Called from both the early-return
	// and EOF paths.
	applyXMLFallback := func() {
		if len(toolCalls) > 0 || serverHandoff {
			return
		}
		extracted, textBefore, found := extractXMLToolCalls(fullContent.String())
		if !found {
			return
		}
		slog.DebugContext(ctx, "XML tool call fallback triggered",
			"agent", a.Name(),
			"tool_calls", len(extracted),
		)
		toolCalls = extracted
		// The raw response has no tool_use blocks for these calls; never replay it.
		providerState = nil
		fullContent.Reset()
		fullContent.WriteString(textBefore)
		for _, tc := range toolCalls {
			tc.Function.Name = canonicalToolName(tc.Function.Name)
			events.Emit(PartialToolCall(tc, toolDefMap[tc.Function.Name], a.Name()))
		}
	}

	// recordUsage persists the final token counts once per stream.
	usageRecorded := false
	recordUsage := func() {
		if usageRecorded || messageUsage == nil {
			return
		}
		usageRecorded = true

		input := messageUsage.InputTokens + messageUsage.CachedInputTokens + messageUsage.CacheWriteTokens
		sess.SetUsage(input, messageUsage.OutputTokens)
	}

	failIdleStream := func() (streamResult, error) {
		slog.WarnContext(ctx, "Model stream stalled: no data received within idle timeout",
			"agent", a.Name(),
			"session_id", sess.ID,
			"idle_timeout", idleTimeout,
		)
		// Cancel the HTTP request context so Go's transport closes the
		// underlying TCP connection and unblocks the reader goroutine.
		if cancelStream != nil {
			cancelStream(errStreamIdle)
		}
		retractStreamed()
		return failedResult(), fmt.Errorf("model stream stalled after %s with no data: %w",
			idleTimeout, errStreamIdle)
	}

	resetIdle := true
mainLoop:
	for {
		// Bound each wait for the next chunk, not the time spent on the last
		// one: storing it is not the model stalling.
		if idleTimer != nil && resetIdle {
			idleDeadline = time.Now().Add(idleTimeout)
			idleTimer.Reset(idleTimeout)
		}
		select {
		case res := <-recvCh:
			resetIdle = true
			if errors.Is(res.err, io.EOF) {
				break mainLoop
			}
			if res.err != nil {
				retractStreamed()
				if errors.Is(res.err, modelerrors.ErrSchemaEnforcementFailed) {
					draft.discard(ctx)
				}
				return failedResult(), fmt.Errorf("error receiving from stream: %w", res.err)
			}

			response := res.response

			if response.Usage != nil {
				// Always keep the latest usage snapshot; some providers (e.g.
				// Gemini) emit updated usage on every chunk with cumulative
				// token counts, so the last value is the most accurate.
				messageUsage = response.Usage
			}
			if response.StartUsage != nil {
				startUsage = response.StartUsage
			}
			if len(response.UsageAttempts) > 0 {
				usageAttempts = response.UsageAttempts
			}

			if len(response.Choices) == 0 {
				continue
			}
			choice := response.Choices[0]

			if choice.Delta.OpenAIResponse != nil {
				openAIResponse = choice.Delta.OpenAIResponse
			}

			if len(choice.Delta.ThoughtSignature) > 0 {
				responseStarted = true
				thoughtSignature = choice.Delta.ThoughtSignature
			}

			if choice.Delta.ProviderState != nil {
				providerState = choice.Delta.ProviderState
			}

			// A server fallback supersedes the declined model's tool calls and
			// thinking: they must never run, and the next request drops them.
			// Its text stays, as the API keeps it.
			if fb := choice.Delta.ServerFallback; fb != nil {
				responseStarted = true
				if len(toolCalls) > 0 {
					slog.WarnContext(ctx, "Dropping tool calls superseded by a server fallback",
						"agent", a.Name(), "tool_calls", len(toolCalls), "from", fb.From, "to", fb.To)
					events.Emit(ToolCallsRetracted(toolCallIDs(toolCalls), a.Name()))
				}
				toolCalls = nil
				clear(toolCallIndex)
				clear(emittedPartial)
				draft.dropReasoning(ctx)
				if fullReasoningContent.Len() > 0 {
					events.Emit(AgentChoiceReasoningReset(a.Name(), sess.ID, messageID))
				}
				fullReasoningContent.Reset()
				thinkingSignature = ""
				serverHandoff = true
				xmlToolCallGate = false
				events.Emit(Warning(fmt.Sprintf("%s declined this turn; %s continues it.", fb.From, fb.To), a.Name()))
			}

			// A terminal chunk can also carry media; collect it before returning.
			if len(choice.Delta.Media) > 0 {
				responseStarted = true
				media = append(media, choice.Delta.Media...)
			}

			// Text in a terminal chunk belongs to the answer too: some
			// OpenAI-compatible providers send the last delta together with
			// finish_reason, so accumulate it before the early return below.
			if choice.Delta.ReasoningContent != "" {
				responseStarted = true
				draft.addReasoning(ctx, choice.Delta.ReasoningContent)
				events.Emit(AgentChoiceReasoning(a.Name(), sess.ID, choice.Delta.ReasoningContent, messageID))
				fullReasoningContent.WriteString(choice.Delta.ReasoningContent)
			}

			// Capture thinking signature for Anthropic extended thinking
			if choice.Delta.ThinkingSignature != "" {
				responseStarted = true
				thinkingSignature = choice.Delta.ThinkingSignature
			}

			if choice.Delta.Content != "" {
				responseStarted = true
				appendContent(markerFilter.Push(choice.Delta.Content))
			}

			// Accumulate tool call deltas from this chunk *before* evaluating the
			// finish reason below. Some OpenAI-compatible providers (e.g. LiteLLM
			// in front of Gemini) pack a complete tool call and a terminal
			// finish_reason ("stop") into the same chunk; handling the finish
			// reason first would drop the call and the turn would end with an
			// empty assistant message ("No response from agent").
			if len(choice.Delta.ToolCalls) > 0 {
				responseStarted = true
				// Process each tool call delta
				for _, delta := range choice.Delta.ToolCalls {
					idx, exists := toolCallIndex[delta.ID]
					if !exists {
						idx = len(toolCalls)
						toolCallIndex[delta.ID] = idx
						toolCalls = append(toolCalls, tools.ToolCall{
							ID:   delta.ID,
							Type: delta.Type,
						})
					}

					tc := &toolCalls[idx]

					// Track if we're learning the name for the first time
					learningName := delta.Function.Name != "" && tc.Function.Name == ""

					// Update fields from delta
					if delta.Type != "" {
						tc.Type = delta.Type
					}
					if delta.ProviderID != "" {
						tc.ProviderID = delta.ProviderID
					}
					if delta.Function.Name != "" {
						tc.Function.Name = delta.Function.Name
					}
					if delta.Function.Arguments != "" {
						tc.Function.Arguments += delta.Function.Arguments
					}

					// Emit PartialToolCall once we have a name, and on subsequent argument deltas.
					// Only the newly received argument bytes are sent, not the full
					// accumulated arguments, to avoid re-transmitting the entire payload
					// on every token.
					if tc.Function.Name != "" && (learningName || delta.Function.Arguments != "") {
						if !emittedPartial[delta.ID] || delta.Function.Arguments != "" {
							// Named as dispatch will name it: the definition says whether the call is the client's.
							name := canonicalToolName(tc.Function.Name)
							partial := tools.ToolCall{
								ID:   tc.ID,
								Type: tc.Type,
								Function: tools.FunctionCall{
									Name:      name,
									Arguments: delta.Function.Arguments,
								},
							}
							toolDef := tools.Tool{}
							if !emittedPartial[delta.ID] {
								toolDef = toolDefMap[name]
							}
							events.Emit(PartialToolCall(partial, toolDef, a.Name()))
							emittedPartial[delta.ID] = true
						}
					}
				}
			}

			if choice.FinishReason == chat.FinishReasonStop || choice.FinishReason == chat.FinishReasonLength || choice.FinishReason == chat.FinishReasonRefusal {
				finishAssistantText()
				recordUsage()
				finishReason := choice.FinishReason
				if finishReason == chat.FinishReasonRefusal || finishReason == chat.FinishReasonLength {
					// A refusal voids tool calls streamed before the safety
					// classifier ended the turn; a length turn was cut off by
					// the token limit, so a call streamed into it can carry half
					// an argument object. Executing either would perform an
					// action the model did not complete, and replaying their
					// tool_use blocks without results breaks the next request.
					// The raw response still holds those blocks, so it goes too.
					// Dropping them is also what lets the turn end as length:
					// that is what makes `run --exec` report truncation and ACP
					// return max_tokens, instead of a partial call hiding it.
					if len(toolCalls) > 0 {
						slog.WarnContext(ctx, "Dropping tool calls from refused or truncated turn",
							"agent", a.Name(), "finish_reason", finishReason, "tool_calls", len(toolCalls))
						events.Emit(ToolCallsRetracted(toolCallIDs(toolCalls), a.Name()))
						toolCalls = nil
						openAIResponse = nil
						// The raw response holds those blocks too, and the signature
						// kept here belongs to thinking the flattened text no longer
						// describes. Drop all three together: replaying them would
						// send tool_use blocks without results, or changed thinking
						// under a signature the provider did not issue for it.
						providerState = nil
						thinkingSignature = ""
						thoughtSignature = nil
					}
					if finishReason == chat.FinishReasonRefusal {
						// A refusal voids the turn's provider state even when it
						// carried no tool calls; a length turn keeps it unless the
						// calls above were retracted.
						providerState = nil
					}
				} else {
					applyXMLFallback()
					if finishReason == chat.FinishReasonStop && len(toolCalls) > 0 {
						finishReason = chat.FinishReasonToolCalls
					}
				}
				return streamResult{
					MessageID:         messageID,
					Calls:             toolCalls,
					Content:           fullContent.String(),
					ReasoningContent:  fullReasoningContent.String(),
					ThinkingSignature: thinkingSignature,
					ThoughtSignature:  thoughtSignature,
					OpenAIResponse:    openAIResponse,
					ProviderState:     providerState,
					Media:             media,
					Stopped:           len(toolCalls) == 0, // stop only when there are no tool calls to execute
					FinishReason:      finishReason,
					Usage:             messageUsage,
					UsageAttempts:     usageAttempts,
					ResponseStarted:   responseStarted,
				}, nil
			}

			// Track the provider's explicit finish reason (e.g. tool_calls) so we
			// can prefer it over inference after the loop.  stop/length/refusal are
			// already handled by the early return above.
			if choice.FinishReason != "" {
				providerFinishReason = choice.FinishReason
			}

		case <-draft.checkpointC():
			if idleTimer == nil {
				draft.flushCheckpoint(ctx)
			} else {
				// Preserve the remaining provider wait, excluding time in the store.
				remaining := time.Until(idleDeadline)
				if remaining <= 0 {
					// Both timers may be ready; do not revive an expired stream.
					return failIdleStream()
				}
				idleTimer.Stop()
				draft.flushCheckpoint(ctx)
				idleDeadline = time.Now().Add(remaining)
				idleTimer.Reset(remaining)
			}
			resetIdle = false

		case <-ctx.Done():
			// Context cancelled (SIGTERM, Ctrl+C, or the caller cancelling the
			// stream). Return promptly so graceful shutdown can proceed.
			return failedResult(), ctx.Err()

		case <-idleC:
			return failIdleStream()
		}
	}

	finishAssistantText()

	recordUsage()

	applyXMLFallback()

	// Invariant: a bare-EOF turn (no per-choice finish_reason) is terminal
	// whenever there are no tool calls — the outer loop has nothing to continue
	// on. Turns with tool calls keep Stopped=false so the loop executes them.
	// Media is irrelevant to this decision: with no tool calls pending, the turn
	// is over either way (media or not) — stopping is what ends it correctly.
	stoppedNoToolCalls := len(toolCalls) == 0

	// Prefer the provider's explicit finish reason when available (e.g.
	// tool_calls).  Only fall back to inference when no explicit reason was
	// received (stream ended with bare EOF):
	//   - tool calls present        → tool_calls  (model was requesting tools)
	//   - content but no tool calls → stop         (natural completion)
	//   - no output at all          → null          (unknown; likely token limit)
	finishReason := providerFinishReason
	finishReasonInferred := finishReason == ""
	if finishReasonInferred {
		switch {
		case len(toolCalls) > 0:
			finishReason = chat.FinishReasonToolCalls
		case fullContent.Len() > 0 || len(media) > 0:
			slog.WarnContext(ctx, "Model stream ended with EOF without explicit finish_reason; inferring stop",
				"agent", a.Name(),
				"session_id", sess.ID,
				"content_length", fullContent.Len(),
				"media_items", len(media),
			)
			finishReason = chat.FinishReasonStop
		default:
			finishReason = chat.FinishReasonNull
		}
	}
	// Ensure finish reason agrees with the actual stream output.
	switch {
	case finishReason == chat.FinishReasonToolCalls && len(toolCalls) == 0:
		finishReason = chat.FinishReasonNull
	case finishReason == chat.FinishReasonStop && len(toolCalls) > 0:
		finishReason = chat.FinishReasonToolCalls
	}

	return streamResult{
		MessageID:            messageID,
		Calls:                toolCalls,
		Content:              fullContent.String(),
		ReasoningContent:     fullReasoningContent.String(),
		ThinkingSignature:    thinkingSignature,
		ThoughtSignature:     thoughtSignature,
		OpenAIResponse:       openAIResponse,
		ProviderState:        providerState,
		Media:                media,
		Stopped:              stoppedNoToolCalls,
		FinishReason:         finishReason,
		FinishReasonInferred: finishReasonInferred,
		Usage:                messageUsage,
		UsageAttempts:        usageAttempts,
		ResponseStarted:      responseStarted,
	}, nil
}

func toolCallIDs(calls []tools.ToolCall) []string {
	ids := make([]string, len(calls))
	for i, tc := range calls {
		ids[i] = tc.ID
	}
	return ids
}
