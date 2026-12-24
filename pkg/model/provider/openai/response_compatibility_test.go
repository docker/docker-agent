package openai

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"
	"github.com/openai/openai-go/v3/packages/param"
	"github.com/openai/openai-go/v3/responses"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/environment"
	"github.com/docker/docker-agent/pkg/httpclient"
	"github.com/docker/docker-agent/pkg/model/provider/options"
)

func TestResponseFeatureOptions(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name             string
		opts             map[string]any
		metadata, output bool
	}{
		{name: "defaults", metadata: true, output: true},
		{name: "websocket defaults", opts: map[string]any{"transport": "websocket"}},
		{name: "explicitly disabled", opts: map[string]any{"preserve_reasoning": false, "native_tool_search": false, "cache_diagnostics": false}},
		{name: "invalid values", opts: map[string]any{"preserve_reasoning": "true", "native_tool_search": "true", "cache_diagnostics": "true"}, metadata: true, output: true},
		{name: "cache diagnostics only", opts: map[string]any{"cache_diagnostics": true, "preserve_reasoning": false}, metadata: true},
		{name: "preserve reasoning", opts: map[string]any{"preserve_reasoning": true}, metadata: true, output: true},
		{name: "native search", opts: map[string]any{"native_tool_search": true}, metadata: true, output: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client := responseStateClient()
			client.ModelConfig.ProviderOpts = tc.opts
			var params responses.ResponseNewParams
			ctx := httpclient.ContextWithSessionID(t.Context(), "session_1")
			client.configureResponseState(ctx, &params, []chat.Message{responseStateMessage()})
			assert.Equal(t, tc.output, len(params.Include) > 0)
			assert.True(t, param.IsOmitted(params.PreviousResponseID), "SSE parameters must not acquire state chaining")
			assert.Equal(t, tc.output, len(client.replayResponse(responseStateMessage())) > 0)
			events := decodeEvents(t, []map[string]any{{"type": "response.completed", "response": map[string]any{"id": "resp_2", "output": responseStateOutput()}}})
			adapter := client.responseAdapter(ctx, &fakeEventStream{events: events})
			result, err := adapter.Recv()
			require.NoError(t, err)
			state := result.Choices[0].Delta.OpenAIResponse
			if !tc.metadata {
				assert.Nil(t, state)
				return
			}
			require.NotNil(t, state)
			assert.Equal(t, "resp_2", state.ID)
			assert.Equal(t, tc.output, len(state.Output) > 0, "diagnostics alone must not store output or change token estimates")
		})
	}
}

func TestResponsesWireIgnoresStoredReplayMetadataWhenDisabled(t *testing.T) {
	t.Parallel()
	requests := make(chan map[string]json.RawMessage, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
			return
		}
		requests <- body
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_new\",\"output\":[]}}\n\n")
	}))
	t.Cleanup(server.Close)
	sdk := openai.NewClient(option.WithBaseURL(server.URL), option.WithAPIKey("test"))
	client := responseStateClient()
	client.ModelConfig.ProviderOpts = map[string]any{"preserve_reasoning": false}
	client.clientFn = func(context.Context) (*openai.Client, error) { return &sdk, nil }
	stream, err := client.CreateResponseStream(t.Context(), []chat.Message{responseStateMessage(), {Role: chat.MessageRoleTool, ToolCallID: "call_1", Content: "ok"}}, nil)
	require.NoError(t, err)
	defer stream.Close()
	drainReasoningTestStream(t, stream)
	body := <-requests
	assert.NotContains(t, body, "include")
	assert.NotContains(t, body, "prompt_cache_options")
	assert.NotContains(t, body, "previous_response_id")
	assert.JSONEq(t, `[{"role":"assistant","content":"Checking."},{"type":"function_call","call_id":"call_1","name":"read","arguments":"{}"},{"type":"function_call_output","call_id":"call_1","output":"ok"}]`, string(body["input"]))
}

func TestRedactedResponseLoggingPreservesDiagnostics(t *testing.T) {
	t.Parallel()
	original := []byte(`{"model":"gpt-5.6","max_output_tokens":9007199254740993,"input":[{"type":"reasoning","encrypted_content":"opaque-secret","summary":[]},{"role":"user","content":"debug this"}],"tools":[{"name":"read","parameters":{"type":"object"}}],"nested":{"encrypted_content":"another-secret"}}`)
	got := redactEncryptedContent(original)
	assert.NotContains(t, got, "opaque-secret")
	assert.NotContains(t, got, "another-secret")
	assert.Contains(t, got, `"max_output_tokens":9007199254740993`)
	assert.Contains(t, got, `"parameters":{"type":"object"}`)
	assert.Contains(t, got, "debug this")
	assert.Contains(t, string(original), "opaque-secret", "logging must not mutate the request")
	const plain = `{"input":"hello","model":"gpt-5"}`
	assert.JSONEq(t, plain, redactEncryptedContent([]byte(plain)), "unchanged logging for legacy requests")
	assert.Equal(t, "<invalid JSON>", redactEncryptedContent([]byte(`{"encrypted_content":"do not leak"`)))
}

func TestIncompleteResponseRetainsLegacyFinishReason(t *testing.T) {
	t.Parallel()
	for _, enabled := range []bool{false, true} {
		t.Run(fmt.Sprintf("preserve=%t", enabled), func(t *testing.T) {
			t.Parallel()
			client := responseStateClient()
			client.ModelConfig.ProviderOpts = map[string]any{"preserve_reasoning": enabled}
			events := decodeEvents(t, []map[string]any{{"type": "response.incomplete", "response": map[string]any{"id": "partial", "incomplete_details": map[string]any{"reason": "max_output_tokens"}, "output": []any{map[string]any{"type": "message", "id": "msg_1", "role": "assistant", "status": "in_progress", "phase": "final_answer", "content": []any{map[string]any{"type": "output_text", "text": "Partial", "annotations": []any{}}}}}}}})
			result, err := client.responseAdapter(t.Context(), &fakeEventStream{events: events}).Recv()
			require.NoError(t, err)
			assert.Equal(t, chat.FinishReasonLength, result.Choices[0].FinishReason)
			if !enabled {
				assert.Nil(t, result.Choices[0].Delta.OpenAIResponse)
				return
			}
			state := result.Choices[0].Delta.OpenAIResponse
			require.NotNil(t, state)
			message := chat.Message{Role: chat.MessageRoleAssistant, Content: "Partial", OpenAIResponse: state}
			replay := client.replayResponse(message)
			require.Len(t, replay, 1)
			assert.Equal(t, responses.ResponseOutputMessageStatusInProgress, replay[0].OfOutputMessage.Status)
		})
	}
}

func TestDefaultWebSocketContinuationIsUnchanged(t *testing.T) {
	t.Parallel()
	server, captured := testWSServerCapture(t, []map[string]any{completedEvent("resp_previous")})
	defer server.Close()
	client := responseStateClient()
	client.ModelConfig.ProviderOpts = map[string]any{"transport": "websocket"}
	client.wsPool = newWSPool(httpToWSURL(server.URL), func(context.Context) (http.Header, error) { return http.Header{}, nil })
	defer client.Close()
	for range 2 {
		stream, err := client.createWebSocketStream(t.Context(), defaultTestParams())
		require.NoError(t, err)
		drainStream(t, stream)
	}
	require.Len(t, *captured, 2)
	assertPreviousResponseID(t, (*captured)[0], "")
	assertPreviousResponseID(t, (*captured)[1], "resp_previous")

	client.ModelConfig.ProviderOpts = map[string]any{"transport": "websocket", "preserve_reasoning": true}
	stream, err := client.createWebSocketStream(t.Context(), defaultTestParams())
	require.NoError(t, err)
	drainStream(t, stream)
	require.Len(t, *captured, 3)
	assert.JSONEq(t, `null`, string((*captured)[2]["previous_response_id"]))
}

func TestPreserveReasoningDefault(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, provider, model, baseURL, gateway string
		want                                    bool
	}{
		{name: "gpt-6", provider: "openai", model: "gpt-6.2-sol", want: true},
		{name: "o-series", provider: "openai", model: "o3", want: true},
		{name: "no reasoning", provider: "openai", model: "gpt-4.1"},
		{name: "custom endpoint", provider: "openai", model: "gpt-6.2-sol", baseURL: "https://example.com/v1"},
		{name: "chatgpt", provider: "chatgpt", model: "gpt-6.2-sol"},
		{name: "azure", provider: "azure", model: "gpt-6.2-sol"},
		{name: "docker gateway", provider: "openai", model: "gpt-6.2-sol", gateway: "https://models.docker.com", want: true},
		{name: "third-party gateway", provider: "openai", model: "gpt-6.2-sol", gateway: "https://gateway.example.com"},
		{name: "docker lookalike gateway", provider: "openai", model: "gpt-6.2-sol", gateway: "https://docker.com.example.com"},
		{name: "loopback gateway", provider: "openai", model: "gpt-6.2-sol", gateway: "http://127.0.0.1:4000"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client := responseStateClient()
			client.ModelConfig = latest.ModelConfig{Provider: tc.provider, Model: tc.model, BaseURL: tc.baseURL}
			client.ModelOptions = options.Apply(options.WithGateway(tc.gateway))
			assert.Equal(t, tc.want, client.preservesResponseState())
		})
	}
}

func TestThirdPartyGatewayGetsReasoningOnlyWhenAsked(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		opts map[string]any
		want bool
	}{
		{name: "default"},
		{name: "opted in", opts: map[string]any{"preserve_reasoning": true}, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			requests := make(chan string, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
				}
				requests <- string(body)
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = fmt.Fprint(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_new\",\"output\":[]}}\n\n")
			}))
			t.Cleanup(server.Close)
			client, err := NewClient(t.Context(), &latest.ModelConfig{Provider: "openai", Model: "gpt-5.6", ProviderOpts: tc.opts},
				environment.NewMapEnvProvider(map[string]string{environment.DockerDesktopTokenEnv: "test"}), options.WithGateway(server.URL))
			require.NoError(t, err)

			// The stored message comes from a session that talked to OpenAI directly.
			stream, err := client.CreateResponseStream(t.Context(), []chat.Message{
				responseStateMessage(), {Role: chat.MessageRoleTool, ToolCallID: "call_1", Content: "ok"},
			}, nil)
			require.NoError(t, err)
			defer stream.Close()
			drainReasoningTestStream(t, stream)

			body := <-requests
			assert.Equal(t, tc.want, strings.Contains(body, `"reasoning.encrypted_content"`), "asks for encrypted reasoning")
			assert.Equal(t, tc.want, strings.Contains(body, `"encrypted_content":"opaque"`), "replays stored reasoning")
		})
	}
}
