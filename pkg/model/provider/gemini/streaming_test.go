package gemini

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/environment"
	"github.com/docker/docker-agent/pkg/model/provider/options"
	"github.com/docker/docker-agent/pkg/modelerrors"
	"github.com/docker/docker-agent/pkg/testutil/geminiintegration"
	"github.com/docker/docker-agent/pkg/tools"
)

func newStreamingTestClient(t *testing.T, serverURL string, gateway bool) *Client {
	t.Helper()
	cfg := &latest.ModelConfig{Provider: "google", Model: "gemini-3.8-flash", BaseURL: serverURL}
	var opts []options.Opt
	if gateway {
		cfg.BaseURL = ""
		opts = append(opts, options.WithGateway(serverURL))
	}
	client, err := NewClient(t.Context(), cfg, environment.NewMapEnvProvider(map[string]string{
		"GOOGLE_API_KEY":                  "test-key",
		environment.DockerDesktopTokenEnv: "test-dd-token",
	}), opts...)
	require.NoError(t, err)
	return client
}

func TestCreateChatCompletionStream_Keepalive(t *testing.T) {
	geminiintegration.Require(t)
	t.Parallel()

	keepalive := "event: keepalive\ndata: {}\n\n"
	for _, gateway := range []bool{false, true} {
		t.Run(fmt.Sprintf("gateway=%t", gateway), func(t *testing.T) {
			t.Parallel()

			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				events := []sseEvent{
					stepStart(0, map[string]any{"type": "model_output"}),
					stepDelta(0, map[string]any{"type": "text", "text": "hello"}),
					stepDelta(0, map[string]any{"type": "text", "text": " world"}),
					interactionCompleted("completed", map[string]any{"total_input_tokens": 2, "total_output_tokens": 3}),
				}
				for _, event := range events {
					_, _ = io.WriteString(w, keepalive)
					data, _ := json.Marshal(event)
					_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event["event_type"], data)
					w.(http.Flusher).Flush()
				}
				_, _ = io.WriteString(w, keepalive+"data: [DONE]\n\n")
			}))
			t.Cleanup(server.Close)

			stream, err := newStreamingTestClient(t, server.URL, gateway).CreateChatCompletionStream(t.Context(), []chat.Message{
				{Role: chat.MessageRoleUser, Content: "hello"},
			}, nil)
			require.NoError(t, err)
			t.Cleanup(stream.Close)

			// Keepalive frames are dropped by the gateway filter, or ignored as
			// unknown events on the direct path.
			for _, text := range []string{"hello", " world"} {
				response, err := stream.Recv()
				require.NoError(t, err)
				require.Len(t, response.Choices, 1)
				assert.Equal(t, text, response.Choices[0].Delta.Content)
				assert.Empty(t, response.Choices[0].FinishReason)
			}

			response, err := stream.Recv()
			require.NoError(t, err)
			require.Len(t, response.Choices, 1)
			assert.Equal(t, chat.FinishReasonStop, response.Choices[0].FinishReason)
			require.NotNil(t, response.Usage)
			assert.Equal(t, int64(2), response.Usage.InputTokens)
			assert.Equal(t, int64(3), response.Usage.OutputTokens)

			_, err = stream.Recv()
			require.ErrorIs(t, err, io.EOF)
		})
	}
}

// TestCreateChatCompletionStream_ToolCallReplay streams two function calls
// with incremental arguments, then replays them after a session JSON round
// trip with out-of-order tool results.
func TestCreateChatCompletionStream_ToolCallReplay(t *testing.T) {
	geminiintegration.Require(t)
	t.Parallel()

	for _, gateway := range []bool{false, true} {
		t.Run(fmt.Sprintf("gateway=%t", gateway), func(t *testing.T) {
			t.Parallel()

			signature := []byte("tool-call-signature")
			requests := make(chan interactionRequest, 2)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				req := decodeInteractionRequest(t, body)
				requests <- req
				if len(req.Input) > 1 {
					writeInteractionEvents(w, textResponseEvents("done")...)
					return
				}
				writeInteractionEvents(w,
					interactionCreated(),
					stepStart(0, map[string]any{"type": "thought", "signature": base64.StdEncoding.EncodeToString(signature)}),
					stepStop(0),
					stepStart(1, map[string]any{"type": "model_output"}),
					stepDelta(1, map[string]any{"type": "text", "text": "Looking up both cities."}),
					stepStop(1),
					functionCallStart(2, "provider-1", "lookup", map[string]any{}),
					argumentsDeltaEvent(2, `{"city":`),
					argumentsDeltaEvent(2, `"Paris"}`),
					stepStop(2),
					functionCallStart(3, "provider-2", "lookup", map[string]any{}),
					argumentsDeltaEvent(3, `{"city":"London"}`),
					stepStop(3),
					interactionCompleted("requires_action", nil),
				)
			}))
			t.Cleanup(server.Close)
			client := newStreamingTestClient(t, server.URL, gateway)
			lookup := tools.Tool{Name: "lookup", Parameters: map[string]any{"type": "object", "properties": map[string]any{"city": map[string]any{"type": "string"}}}}

			messages := []chat.Message{{Role: chat.MessageRoleUser, Content: "Look up Paris and London"}}
			stream, err := client.CreateChatCompletionStream(t.Context(), messages, []tools.Tool{lookup})
			require.NoError(t, err)
			responses := drainStream(t, stream)
			first := <-requests
			assert.Equal(t, true, first.GenerationConfig["stream_function_call_arguments"])

			var assistant chat.Message
			assistant.Role = chat.MessageRoleAssistant
			for _, resp := range responses {
				delta := resp.Choices[0].Delta
				assistant.Content += delta.Content
				if len(delta.ThoughtSignature) > 0 {
					assistant.ThoughtSignature = delta.ThoughtSignature
				}
			}
			calls := mergeToolCalls(responses)
			require.Len(t, calls, 2)
			for i, call := range calls {
				assert.Equal(t, fmt.Sprintf("provider-%d", i+1), call["provider_id"])
				assistant.ToolCalls = append(assistant.ToolCalls, tools.ToolCall{
					ID: call["id"], ProviderID: call["provider_id"], Type: "function",
					Function: tools.FunctionCall{Name: call["name"], Arguments: call["arguments"]},
				})
			}
			assert.JSONEq(t, `{"city":"Paris"}`, calls[0]["arguments"])
			assert.JSONEq(t, `{"city":"London"}`, calls[1]["arguments"])
			assert.Equal(t, chat.FinishReasonToolCalls, lastFinish(responses))

			messages = append(messages, assistant,
				chat.Message{Role: chat.MessageRoleTool, ToolCallID: assistant.ToolCalls[1].ID, Content: "London result"},
				chat.Message{Role: chat.MessageRoleTool, ToolCallID: assistant.ToolCalls[0].ID, Content: "Paris result"},
			)
			data, err := json.Marshal(messages)
			require.NoError(t, err)
			messages = nil
			require.NoError(t, json.Unmarshal(data, &messages))

			stream, err = client.CreateChatCompletionStream(t.Context(), messages, []tools.Tool{lookup})
			require.NoError(t, err)
			drainStream(t, stream)

			replayed := <-requests
			assert.Equal(t, []map[string]any{
				{"type": "user_input", "content": []any{map[string]any{"type": "text", "text": "Look up Paris and London"}}},
				{"type": "thought", "signature": base64.StdEncoding.EncodeToString(signature)},
				{"type": "model_output", "content": []any{map[string]any{"type": "text", "text": "Looking up both cities."}}},
				{"type": "function_call", "id": "provider-1", "name": "lookup", "arguments": map[string]any{"city": "Paris"}},
				{"type": "function_call", "id": "provider-2", "name": "lookup", "arguments": map[string]any{"city": "London"}},
				{"type": "function_result", "call_id": "provider-1", "name": "lookup", "result": "Paris result"},
				{"type": "function_result", "call_id": "provider-2", "name": "lookup", "result": "London result"},
			}, replayed.Input)
		})
	}
}

func TestCreateChatCompletionStream_HTTPErrorIsClassified(t *testing.T) {
	geminiintegration.Require(t)
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Retry-After", "7")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"error":{"code":"RESOURCE_EXHAUSTED","message":"quota exceeded"}}`)
	}))
	t.Cleanup(server.Close)

	stream, err := newStreamingTestClient(t, server.URL, false).CreateChatCompletionStream(t.Context(), []chat.Message{
		{Role: chat.MessageRoleUser, Content: "hello"},
	}, nil)
	require.NoError(t, err, "the request is sent on the first Recv")
	defer stream.Close()

	_, err = stream.Recv()
	var statusErr *modelerrors.StatusError
	require.ErrorAs(t, err, &statusErr)
	assert.Equal(t, http.StatusTooManyRequests, statusErr.StatusCode)
	assert.Equal(t, 7*time.Second, statusErr.RetryAfter)
	assert.Contains(t, err.Error(), "quota exceeded")
}

// Streamed function call arguments are only accepted by the v1beta Gemini
// Developer API; Vertex AI keeps its own version.
func TestCreateChatCompletionStream_APIVersion(t *testing.T) {
	geminiintegration.Require(t)
	t.Parallel()

	for _, surface := range geminiSurfaces {
		t.Run(surface.name, func(t *testing.T) {
			t.Parallel()
			paths := make(chan string, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				paths <- r.URL.Path
				writeGeminiSSEResponse(w)
			}))
			t.Cleanup(server.Close)

			client := surface.newClient(t, server.URL, nil)
			stream, err := client.CreateChatCompletionStream(t.Context(), []chat.Message{{Role: chat.MessageRoleUser, Content: "hi"}}, nil)
			require.NoError(t, err)
			drainStream(t, stream)

			want := "/v1beta/interactions"
			if surface.apiSurface == apiSurfaceVertexAI {
				want = "/v1beta1/interactions"
			}
			assert.Equal(t, want, <-paths)
		})
	}
}
