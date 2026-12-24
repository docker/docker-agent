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

	"github.com/gorilla/websocket"
	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/model/provider/base"
	"github.com/docker/docker-agent/pkg/model/provider/options"
	"github.com/docker/docker-agent/pkg/model/provider/providerutil"
)

func TestBudgetWarningResponsesWire(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, provider, model, endpoint string
		want, gateway, wrapped          bool
		transport                       string
	}{
		{"direct sol", "openai", "gpt-6.2-sol", "https://api.openai.com/v1", true, false, false, ""},
		{"direct astra", "openai", "gpt-6.2-astra", "https://api.openai.com/v1", true, false, false, ""},
		{"direct newer", "openai", "gpt-6.3-astra", "https://api.openai.com/v1/", true, false, false, ""},
		{"older", "openai", "gpt-6.1-sol", "https://api.openai.com/v1", false, false, false, ""},
		{"unknown", "openai", "gpt-6.9-unknown", "https://api.openai.com/v1", false, false, false, ""},
		{"custom endpoint", "openai", "gpt-6.2-sol", "https://example.org/v1", false, false, false, ""},
		{"unknown endpoint", "openai", "gpt-6.2-sol", "", false, false, false, ""},
		{"ChatGPT", "chatgpt", "gpt-6.2-sol", "https://chatgpt.com/backend-api/codex", false, false, false, ""},
		{"gateway model", "openrouter", "gpt-6.2-sol", "https://openrouter.ai/api/v1", false, false, false, ""},
		{"explicit gateway", "openai", "gpt-6.2-sol", "https://api.openai.com/v1", false, true, false, ""},
		{"unknown transport", "openai", "gpt-6.2-sol", "https://api.openai.com/v1", false, false, false, "other"},
		{"wrapped transport", "openai", "gpt-6.2-sol", "https://api.openai.com/v1", false, false, true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requests := make(chan map[string]json.RawMessage, 3)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request map[string]json.RawMessage
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					t.Error(err)
					return
				}
				requests <- request
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = fmt.Fprint(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp\",\"output\":[]}}\n\n")
			}))
			t.Cleanup(server.Close)
			sdk := openai.NewClient(option.WithBaseURL(server.URL), option.WithAPIKey("test"))
			client := &Client{Config: base.Config{
				ModelConfig: latest.ModelConfig{Provider: tc.provider, Model: tc.model, ProviderOpts: map[string]any{"api_type": "openai_responses"}},
				BaseURL:     tc.endpoint,
			}, clientFn: func(context.Context) (*openai.Client, error) { return &sdk, nil }}
			if tc.transport != "" {
				client.ModelConfig.ProviderOpts["transport"] = tc.transport
			}
			if tc.wrapped {
				client.ModelOptions = options.Apply(options.WithHTTPTransportWrapper(func(next http.RoundTripper) http.RoundTripper { return next }))
			}
			if tc.gateway {
				client.ModelOptions = options.Apply(options.WithGateway("https://gateway.example"))
			}
			messages := []chat.Message{
				{Role: chat.MessageRoleSystem, Content: "Stable instruction"},
				{Role: chat.MessageRoleUser, Content: "A normal request"},
			}

			request := func(ctx context.Context) map[string]json.RawMessage {
				t.Helper()
				stream, err := client.CreateChatCompletionStream(ctx, messages, nil)
				require.NoError(t, err)
				drainBudgetWarningStream(t, stream)
				stream.Close()
				return <-requests
			}
			first := request(t.Context())
			warned := request(providerutil.WithBudgetWarning(t.Context()))
			after := request(t.Context())
			assert.Equal(t, first, after, "the next ordinary request restores the exact initial shape")
			if tc.want {
				assert.Contains(t, string(warned["instructions"]), "remaining budget")
				delete(warned, "instructions")
			}
			assert.Equal(t, first, warned, "the warning request changes no other field")
			assert.NotContains(t, string(first["input"]), "budget")
		})
	}
}

func TestBudgetWarningResponsesWebSocket(t *testing.T) {
	t.Parallel()

	requests := make(chan map[string]json.RawMessage, 3)
	upgrader := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		for {
			var wire map[string]json.RawMessage
			if err := conn.ReadJSON(&wire); err != nil {
				return
			}
			requests <- wire
			if err := conn.WriteJSON(completedEvent("resp_budget")); err != nil {
				return
			}
		}
	}))
	defer srv.Close()
	pool := newWSPool("ws"+strings.TrimPrefix(srv.URL, "http"), func(context.Context) (http.Header, error) { return http.Header{}, nil })
	defer pool.Close()
	client := &Client{Config: base.Config{
		ModelConfig: latest.ModelConfig{Provider: "openai", Model: "gpt-6.2-sol", ProviderOpts: map[string]any{"transport": "websocket"}},
		BaseURL:     "https://api.openai.com/v1",
	}, wsPool: pool}
	messages := []chat.Message{{Role: chat.MessageRoleSystem, Content: "Stable instruction"}, {Role: chat.MessageRoleUser, Content: "A normal request"}}
	for _, ctx := range []context.Context{t.Context(), providerutil.WithBudgetWarning(t.Context()), t.Context()} {
		stream, err := client.CreateChatCompletionStream(ctx, messages, nil)
		require.NoError(t, err)
		drainBudgetWarningStream(t, stream)
		stream.Close()
	}
	require.Len(t, requests, 3)
	first, warned, after := <-requests, <-requests, <-requests
	assertPreviousResponseID(t, first, "")
	assertPreviousResponseID(t, warned, "resp_budget")
	assertPreviousResponseID(t, after, "resp_budget")
	assert.Contains(t, string(warned["instructions"]), "remaining budget")
	assert.NotContains(t, first, "instructions")
	assert.NotContains(t, after, "instructions")
	assert.Equal(t, first["input"], warned["input"])
	assert.Equal(t, first["input"], after["input"])
	delete(warned, "instructions")
	assert.Equal(t, after, warned)
}

func drainBudgetWarningStream(t *testing.T, stream chat.MessageStream) {
	t.Helper()
	for {
		_, err := stream.Recv()
		if err != nil {
			require.ErrorIs(t, err, io.EOF)
			return
		}
	}
}
