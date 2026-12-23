package gemini

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/genai/interactions/models/interactions"
	"google.golang.org/genai/interactions/types/stream"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/modelerrors"
)

// newTestAdapter streams events through the SDK's event decoding.
func newTestAdapter(t *testing.T, trackUsage bool, events ...sseEvent) (*streamAdapter, *bool) {
	t.Helper()
	opened := new(bool)
	open := func(context.Context) (*eventStream, error) {
		*opened = true
		remaining := events
		next := func() (*interactions.InteractionSSEStreamEvent, json.RawMessage, error) {
			if len(remaining) == 0 {
				return nil, nil, nil
			}
			raw, err := json.Marshal(map[string]any{"event": remaining[0]["event_type"], "data": remaining[0]})
			if err != nil {
				return nil, nil, err
			}
			remaining = remaining[1:]
			var event interactions.InteractionSSEStreamEvent
			if err := json.Unmarshal(raw, &event); err != nil {
				return nil, nil, err
			}
			return &event, raw, nil
		}
		return stream.NewEventStreamFromFunc(next, func() error { return nil }), nil
	}
	return newStreamAdapter(t.Context(), open, "gemini-test", trackUsage), opened
}

func collect(t *testing.T, adapter *streamAdapter) ([]chat.MessageStreamResponse, error) {
	t.Helper()
	var responses []chat.MessageStreamResponse
	for {
		resp, err := adapter.Recv()
		if errors.Is(err, io.EOF) {
			return responses, nil
		}
		if err != nil {
			return responses, err
		}
		responses = append(responses, resp)
	}
}

func functionCallStart(index int, id, name string, arguments map[string]any) sseEvent {
	return stepStart(index, map[string]any{"type": "function_call", "id": id, "name": name, "arguments": arguments})
}

func argumentsDeltaEvent(index int, fragment string) sseEvent {
	return stepDelta(index, map[string]any{"type": "arguments_delta", "arguments": fragment})
}

func lastFinish(responses []chat.MessageStreamResponse) chat.FinishReason {
	return responses[len(responses)-1].Choices[0].FinishReason
}

// mergeToolCalls accumulates tool call deltas by ID, like the runtime does.
func mergeToolCalls(responses []chat.MessageStreamResponse) []map[string]string {
	var order []string
	merged := map[string]map[string]string{}
	for _, resp := range responses {
		for _, call := range resp.Choices[0].Delta.ToolCalls {
			entry, ok := merged[call.ID]
			if !ok {
				entry = map[string]string{"id": call.ID}
				merged[call.ID] = entry
				order = append(order, call.ID)
			}
			if call.ProviderID != "" {
				entry["provider_id"] = call.ProviderID
			}
			if call.Function.Name != "" {
				entry["name"] = call.Function.Name
			}
			entry["arguments"] += call.Function.Arguments
		}
	}
	var calls []map[string]string
	for _, id := range order {
		calls = append(calls, merged[id])
	}
	return calls
}

func TestStreamAdapter_StreamsFunctionCallArguments(t *testing.T) {
	t.Parallel()
	adapter, _ := newTestAdapter(t, false,
		interactionCreated(),
		functionCallStart(0, "native-1", "lookup", map[string]any{}),
		argumentsDeltaEvent(0, `{"city":`),
		argumentsDeltaEvent(0, `"Paris"}`),
		stepStop(0),
		interactionCompleted("requires_action", nil),
	)

	responses, err := collect(t, adapter)
	require.NoError(t, err)
	require.Len(t, responses, 4, "call start, two argument fragments, final")

	start := responses[0].Choices[0].Delta.ToolCalls
	require.Len(t, start, 1)
	assert.True(t, strings.HasPrefix(start[0].ID, "call_"))
	assert.Equal(t, "native-1", start[0].ProviderID)
	assert.Equal(t, "lookup", start[0].Function.Name)
	assert.Empty(t, start[0].Function.Arguments)

	for i, fragment := range []string{`{"city":`, `"Paris"}`} {
		calls := responses[i+1].Choices[0].Delta.ToolCalls
		require.Len(t, calls, 1)
		assert.Equal(t, start[0].ID, calls[0].ID)
		assert.Equal(t, fragment, calls[0].Function.Arguments)
	}

	assert.Equal(t, chat.FinishReasonToolCalls, lastFinish(responses))
	assert.Equal(t, string(chat.MessageRoleAssistant), responses[3].Choices[0].Delta.Role)
	assert.Empty(t, responses[3].Choices[0].Delta.ToolCalls, "streamed arguments must not be sent twice")
}

func TestStreamAdapter_UnstreamedArgumentsSentOnStop(t *testing.T) {
	t.Parallel()
	adapter, _ := newTestAdapter(t, false,
		functionCallStart(0, "native-1", "lookup", map[string]any{"city": "Paris"}),
		functionCallStart(1, "native-2", "list", nil),
		stepStop(0),
		stepStop(1),
		interactionCompleted("requires_action", nil),
	)

	responses, err := collect(t, adapter)
	require.NoError(t, err)
	assert.Equal(t, []map[string]string{
		{"id": responses[0].Choices[0].Delta.ToolCalls[0].ID, "provider_id": "native-1", "name": "lookup", "arguments": `{"city":"Paris"}`},
		{"id": responses[1].Choices[0].Delta.ToolCalls[0].ID, "provider_id": "native-2", "name": "list", "arguments": `{}`},
	}, mergeToolCalls(responses))
	assert.Equal(t, chat.FinishReasonToolCalls, lastFinish(responses))
}

func TestStreamAdapter_ArgumentsOfUnstoppedCallsSentWithFinal(t *testing.T) {
	t.Parallel()
	adapter, _ := newTestAdapter(t, false,
		functionCallStart(0, "native-1", "lookup", map[string]any{"city": "Paris"}),
		interactionCompleted("requires_action", nil),
	)

	responses, err := collect(t, adapter)
	require.NoError(t, err)
	require.Len(t, responses, 2)
	assert.JSONEq(t, `{"city":"Paris"}`, mergeToolCalls(responses)[0]["arguments"])
	assert.Equal(t, chat.FinishReasonToolCalls, lastFinish(responses))
}

func TestStreamAdapter_ParallelCallsKeepTheirArguments(t *testing.T) {
	t.Parallel()
	adapter, _ := newTestAdapter(t, false,
		functionCallStart(1, "native-1", "lookup", map[string]any{}),
		functionCallStart(2, "native-2", "lookup", map[string]any{}),
		argumentsDeltaEvent(2, `{"city":"London"}`),
		argumentsDeltaEvent(1, `{"city":"Paris"}`),
		interactionCompleted("requires_action", nil),
	)

	responses, err := collect(t, adapter)
	require.NoError(t, err)
	calls := mergeToolCalls(responses)
	require.Len(t, calls, 2)
	assert.Equal(t, "native-1", calls[0]["provider_id"])
	assert.JSONEq(t, `{"city":"Paris"}`, calls[0]["arguments"])
	assert.Equal(t, "native-2", calls[1]["provider_id"])
	assert.JSONEq(t, `{"city":"London"}`, calls[1]["arguments"])
}

func TestStreamAdapter_TextReasoningAndSignature(t *testing.T) {
	t.Parallel()
	signature := []byte("opaque-signature")
	adapter, _ := newTestAdapter(t, false,
		interactionCreated(),
		stepStart(0, map[string]any{"type": "thought"}),
		stepDelta(0, map[string]any{"type": "thought_summary", "content": map[string]any{"type": "text", "text": "thinking"}}),
		stepDelta(0, map[string]any{"type": "thought_signature", "signature": base64.StdEncoding.EncodeToString(signature)}),
		stepStop(0),
		stepStart(1, map[string]any{"type": "model_output"}),
		stepDelta(1, map[string]any{"type": "text", "text": "Hello"}),
		stepDelta(1, map[string]any{"type": "text", "text": " world"}),
		interactionCompleted("completed", nil),
	)

	responses, err := collect(t, adapter)
	require.NoError(t, err)
	require.Len(t, responses, 5)
	assert.Equal(t, "thinking", responses[0].Choices[0].Delta.ReasoningContent)
	assert.Equal(t, signature, responses[1].Choices[0].Delta.ThoughtSignature)
	assert.Equal(t, "Hello", responses[2].Choices[0].Delta.Content)
	assert.Equal(t, " world", responses[3].Choices[0].Delta.Content)
	assert.Equal(t, chat.FinishReasonStop, lastFinish(responses))
	for _, resp := range responses {
		assert.Equal(t, "interaction-1", resp.ID)
		assert.Equal(t, "gemini-test", resp.Model)
	}
}

func TestStreamAdapter_InvalidSignatureIsDropped(t *testing.T) {
	t.Parallel()
	adapter, _ := newTestAdapter(t, false,
		stepStart(0, map[string]any{"type": "thought", "signature": "not base64!"}),
		stepStart(1, map[string]any{"type": "model_output", "content": []any{map[string]any{"type": "text", "text": "ok"}}}),
		interactionCompleted("completed", nil),
	)

	responses, err := collect(t, adapter)
	require.NoError(t, err)
	require.Len(t, responses, 2)
	assert.Equal(t, "ok", responses[0].Choices[0].Delta.Content)
	assert.Empty(t, responses[0].Choices[0].Delta.ThoughtSignature)
}

func TestStreamAdapter_GeneratedImage(t *testing.T) {
	t.Parallel()
	png := []byte{0x89, 'P', 'N', 'G'}
	adapter, _ := newTestAdapter(t, false,
		stepStart(0, map[string]any{"type": "model_output"}),
		stepDelta(0, map[string]any{"type": "text", "text": "[media-file: cat.png]"}),
		stepDelta(0, map[string]any{"type": "image", "mime_type": "image/png", "data": base64.StdEncoding.EncodeToString(png)}),
		stepDelta(0, map[string]any{"type": "image", "mime_type": "image/png", "data": base64.StdEncoding.EncodeToString(png[:2])}),
		stepDelta(0, map[string]any{"type": "image", "uri": "https://example.com/cat.png"}),
		interactionCompleted("completed", nil),
	)

	responses, err := collect(t, adapter)
	require.NoError(t, err)
	require.Len(t, responses, 4, "URI-only images are not downloaded")
	assert.Equal(t, []chat.MediaDelta{{Data: png, MimeType: "image/png", Size: 4}}, responses[1].Choices[0].Delta.Media)
	assert.Equal(t, []chat.MediaDelta{{Data: png[:2], MimeType: "image/png", Size: 2}}, responses[2].Choices[0].Delta.Media)
	assert.Equal(t, chat.FinishReasonStop, lastFinish(responses))
}

func TestStreamAdapter_Usage(t *testing.T) {
	t.Parallel()
	usage := map[string]any{
		"total_input_tokens":    100,
		"total_cached_tokens":   40,
		"total_tool_use_tokens": 7,
		"total_output_tokens":   20,
		"total_thought_tokens":  5,
	}
	completed := interactionCompleted("completed", usage)
	completed["interaction"].(map[string]any)["service_tier"] = "flex"

	for _, trackUsage := range []bool{true, false} {
		adapter, _ := newTestAdapter(t, trackUsage, append(textResponseEvents("hi")[:4], completed)...)
		responses, err := collect(t, adapter)
		require.NoError(t, err)
		final := responses[len(responses)-1]
		if !trackUsage {
			assert.Nil(t, final.Usage)
			continue
		}
		assert.Equal(t, &chat.Usage{
			InputTokens:       67,
			OutputTokens:      25,
			CachedInputTokens: 40,
			ReasoningTokens:   5,
			ServiceTier:       "flex",
		}, final.Usage)
		for _, resp := range responses[:len(responses)-1] {
			assert.Nil(t, resp.Usage, "usage is reported once, on the final chunk")
		}
	}
}

// A count the API leaves out of its report is marked unreported: its zero is
// not a reported zero. One hop without it makes the sum unreported.
func TestStreamAdapter_PartialUsage(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		hops []map[string]any
		want chat.Usage
	}{
		"output left out":      {[]map[string]any{{"total_input_tokens": 12}}, chat.Usage{InputTokens: 12, OutputUnreported: true}},
		"output reported zero": {[]map[string]any{{"total_input_tokens": 12, "total_output_tokens": 0}}, chat.Usage{InputTokens: 12}},
		"input left out":       {[]map[string]any{{"total_output_tokens": 3}}, chat.Usage{OutputTokens: 3, InputUnreported: true}},
		"left out of one hop": {
			[]map[string]any{{"total_input_tokens": 10, "total_output_tokens": 4}, {"total_input_tokens": 14}},
			chat.Usage{InputTokens: 24, OutputTokens: 4, OutputUnreported: true},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var events []sseEvent
			for i, usage := range tc.hops {
				status := "requires_continuation"
				if i == len(tc.hops)-1 {
					status = "completed"
				}
				events = append(events,
					interactionCreated(),
					stepStart(0, map[string]any{"type": "model_output"}),
					stepDelta(0, map[string]any{"type": "text", "text": "hi"}),
					interactionCompleted(status, usage))
			}
			adapter, _ := newTestAdapter(t, true, events...)
			responses, err := collect(t, adapter)
			require.NoError(t, err)
			assert.Equal(t, &tc.want, responses[len(responses)-1].Usage)
		})
	}
}

func TestStreamAdapter_ContinuationHops(t *testing.T) {
	t.Parallel()
	adapter, _ := newTestAdapter(t, true,
		interactionCreated(),
		stepStart(0, map[string]any{"type": "model_output"}),
		stepDelta(0, map[string]any{"type": "text", "text": "first"}),
		interactionCompleted("requires_continuation", map[string]any{"total_input_tokens": 10, "total_output_tokens": 4}),
		interactionCreated(),
		stepStart(0, map[string]any{"type": "model_output"}),
		stepDelta(0, map[string]any{"type": "text", "text": " second"}),
		interactionCompleted("completed", map[string]any{"total_input_tokens": 14, "total_output_tokens": 3}),
	)

	responses, err := collect(t, adapter)
	require.NoError(t, err)
	require.Len(t, responses, 3, "an intermediate requires_continuation completion is not terminal")
	assert.Equal(t, "first", responses[0].Choices[0].Delta.Content)
	assert.Equal(t, " second", responses[1].Choices[0].Delta.Content)
	assert.Equal(t, chat.FinishReasonStop, lastFinish(responses))
	assert.Equal(t, &chat.Usage{InputTokens: 24, OutputTokens: 7}, responses[2].Usage)
}

func TestStreamAdapter_TerminalStatuses(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		status    string
		toolCalls bool
		want      chat.FinishReason
		wantErr   string
	}{
		{status: "completed", want: chat.FinishReasonStop},
		{status: "completed", toolCalls: true, want: chat.FinishReasonToolCalls},
		{status: "requires_action", toolCalls: true, want: chat.FinishReasonToolCalls},
		{status: "incomplete", want: chat.FinishReasonLength},
		{status: "incomplete", toolCalls: true, want: chat.FinishReasonLength},
		{status: "budget_exceeded", want: chat.FinishReasonLength},
		{status: "requires_continuation", want: chat.FinishReasonLength},
		{status: "failed", wantErr: "gemini: interaction failed"},
		{status: "cancelled", wantErr: "gemini: interaction cancelled"},
	} {
		t.Run(tc.status, func(t *testing.T) {
			t.Parallel()
			events := []sseEvent{stepStart(0, map[string]any{"type": "model_output", "content": []any{map[string]any{"type": "text", "text": "partial"}}})}
			if tc.toolCalls {
				events = append(events, functionCallStart(1, "native-1", "lookup", map[string]any{"q": "x"}))
			}
			// A stream ending at requires_continuation means the SDK gave up resuming.
			events = append(events, sseEvent{"event_type": "interaction.status_update", "interaction_id": "interaction-1", "status": tc.status})
			if tc.status != "requires_continuation" {
				events = append(events, interactionCompleted(tc.status, nil))
			}
			adapter, _ := newTestAdapter(t, false, events...)

			responses, err := collect(t, adapter)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, lastFinish(responses))
		})
	}
}

func TestStreamAdapter_InvalidFunctionCall(t *testing.T) {
	t.Parallel()
	for name, events := range map[string][]sseEvent{
		"error event": {
			sseEvent{"event_type": "error", "error": map[string]any{"code": "MALFORMED_FUNCTION_CALL", "message": "Malformed function call: lookup(q="}},
		},
		"failed step": {
			stepStart(0, map[string]any{"type": "model_output", "error": map[string]any{"code": 13, "message": "Unexpected tool call"}}),
			interactionCompleted("failed", nil),
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			adapter, _ := newTestAdapter(t, false, events...)
			_, err := collect(t, adapter)
			require.ErrorIs(t, err, modelerrors.ErrInvalidFunctionCall)
		})
	}
}

func TestStreamAdapter_ErrorEvent(t *testing.T) {
	t.Parallel()
	adapter, _ := newTestAdapter(t, false,
		stepStart(0, map[string]any{"type": "model_output"}),
		stepDelta(0, map[string]any{"type": "text", "text": "partial"}),
		sseEvent{"event_type": "error", "error": map[string]any{"code": "UNAVAILABLE", "message": "backend overloaded"}},
	)

	responses, err := collect(t, adapter)
	require.ErrorContains(t, err, "gemini: UNAVAILABLE: backend overloaded")
	require.Len(t, responses, 1)
	require.NotErrorIs(t, err, modelerrors.ErrInvalidFunctionCall)

	_, err = adapter.Recv()
	require.ErrorIs(t, err, io.EOF, "the stream ends after an error")
}

// A failed interaction is billed: its usage comes before the error, without a
// finish reason or the calls it left pending.
func TestStreamAdapter_FailureReportsUsageFirst(t *testing.T) {
	t.Parallel()
	usage := map[string]any{"total_input_tokens": 10, "total_output_tokens": 7}
	for name, events := range map[string][]sseEvent{
		"failed interaction": {functionCallStart(0, "native-1", "lookup", map[string]any{"q": "x"}), interactionCompleted("failed", usage)},
		"error event": {
			sseEvent{"event_type": "interaction.status_update", "interaction_id": "interaction-1", "status": "in_progress", "usage": usage},
			sseEvent{"event_type": "error", "error": map[string]any{"code": "UNAVAILABLE", "message": "backend overloaded"}},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			adapter, _ := newTestAdapter(t, true, events...)
			responses, err := collect(t, adapter)
			require.Error(t, err)
			require.NotErrorIs(t, err, io.EOF)
			require.NotEmpty(t, responses)
			assert.Equal(t, chat.MessageStreamResponse{Usage: &chat.Usage{InputTokens: 10, OutputTokens: 7}}, responses[len(responses)-1])

			_, err = adapter.Recv()
			require.ErrorIs(t, err, io.EOF, "the stream ends after an error")
		})
	}
}

func TestStreamAdapter_IgnoresUnknownEventsAndServerSideSteps(t *testing.T) {
	t.Parallel()
	adapter, _ := newTestAdapter(t, false,
		sseEvent{"event_type": "keepalive"},
		stepStart(0, map[string]any{"type": "google_search_call", "id": "search-1"}),
		stepStart(1, map[string]any{"type": "model_output"}),
		stepDelta(1, map[string]any{"type": "text", "text": "found it"}),
		interactionCompleted("completed", nil),
	)

	responses, err := collect(t, adapter)
	require.NoError(t, err)
	require.Len(t, responses, 2)
	assert.Equal(t, "found it", responses[0].Choices[0].Delta.Content)
	assert.Equal(t, chat.FinishReasonStop, lastFinish(responses))
}

func TestStreamAdapter_ServerSideStepsWithFullArgumentFunctionCall(t *testing.T) {
	t.Parallel()
	signature := []byte("grounded-signature")
	adapter, _ := newTestAdapter(t, false,
		interactionCreated(),
		stepStart(0, map[string]any{"type": "thought", "signature": base64.StdEncoding.EncodeToString(signature)}),
		stepStop(0),
		stepStart(1, map[string]any{"type": "google_search_call", "id": "search-1"}),
		stepStop(1),
		stepStart(2, map[string]any{"type": "google_search_result", "call_id": "search-1"}),
		stepStop(2),
		functionCallStart(3, "native-1", "lookup", map[string]any{"city": "Paris", "nested": map[string]any{"units": "metric"}}),
		stepStop(3),
		interactionCompleted("requires_action", nil),
	)

	responses, err := collect(t, adapter)
	require.NoError(t, err)
	require.Len(t, responses, 4, "thought, call start, full arguments on stop, final")

	assert.Equal(t, signature, responses[0].Choices[0].Delta.ThoughtSignature)
	start := responses[1].Choices[0].Delta.ToolCalls
	require.Len(t, start, 1)
	assert.Equal(t, "native-1", start[0].ProviderID)
	assert.Equal(t, "lookup", start[0].Function.Name)
	assert.Empty(t, start[0].Function.Arguments)

	argsDelta := responses[2].Choices[0].Delta.ToolCalls
	require.Len(t, argsDelta, 1)
	assert.Equal(t, start[0].ID, argsDelta[0].ID)
	assert.JSONEq(t, `{"city":"Paris","nested":{"units":"metric"}}`, argsDelta[0].Function.Arguments)

	assert.Equal(t, chat.FinishReasonToolCalls, lastFinish(responses))
	assert.Empty(t, responses[3].Choices[0].Delta.ToolCalls, "full arguments sent on stop must not be sent twice")
}

func TestStreamAdapter_CloseBeforeRecvNeverSends(t *testing.T) {
	t.Parallel()
	adapter, opened := newTestAdapter(t, false, textResponseEvents("hi")...)
	adapter.Close()

	_, err := adapter.Recv()
	require.ErrorIs(t, err, io.EOF)
	assert.False(t, *opened)
}
