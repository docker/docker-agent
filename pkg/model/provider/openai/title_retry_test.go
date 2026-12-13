package openai

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/environment"
	"github.com/docker/docker-agent/pkg/model/provider/options"
)

func TestTitleGenerationDisablesSDKRetries(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name         string
		model        string
		providerOpts map[string]any
	}{
		{name: "chat_completions", model: "gpt-4o"},
		{name: "responses_api", model: "gpt-5", providerOpts: map[string]any{"transport": "websocket"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var hits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				hits.Add(1)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"error":{"message":"transient 500","type":"server_error"}}`))
			}))
			defer srv.Close()

			cfg := &latest.ModelConfig{
				Provider:     "openai",
				Model:        tc.model,
				BaseURL:      srv.URL,
				ProviderOpts: tc.providerOpts,
			}
			env := environment.NewEnvListProvider([]string{"OPENAI_API_KEY=test-key"})
			client, err := NewClient(t.Context(), cfg, env, options.WithGeneratingTitle(), options.WithNoThinking())
			require.NoError(t, err)

			stream, err := client.CreateChatCompletionStream(t.Context(), []chat.Message{{
				Role:    chat.MessageRoleUser,
				Content: "hello",
			}}, nil)
			if err == nil {
				defer stream.Close()
				_, err = stream.Recv()
			}
			require.Error(t, err)
			assert.Equal(t, int32(1), hits.Load(), "WithGeneratingTitle must disable OpenAI SDK retries so one call makes exactly one outbound HTTP request")
		})
	}
}
