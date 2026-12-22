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

func TestTitleGeneration_DisablesSDKRetriesAndWebSocket(t *testing.T) {
	t.Parallel()

	for _, apiType := range []string{"openai_chatcompletions", "openai_responses"} {
		t.Run(apiType, func(t *testing.T) {
			t.Parallel()

			var attempts atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				attempts.Add(1)
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"error":{"message":"boom","type":"server_error"}}`))
			}))
			t.Cleanup(srv.Close)

			cfg := &latest.ModelConfig{
				Provider: "openai",
				Model:    "gpt-4o-mini",
				BaseURL:  srv.URL,
				ProviderOpts: map[string]any{
					"api_type":  apiType,
					"transport": "websocket",
				},
			}
			opts := options.Apply(options.WithGeneratingTitle())
			assert.False(t, webSocketEnabled(cfg, &opts))

			client, err := NewClient(
				t.Context(),
				cfg,
				environment.NewMapEnvProvider(map[string]string{"OPENAI_API_KEY": "test"}),
				options.WithGeneratingTitle(),
			)
			require.NoError(t, err)

			stream, err := client.CreateChatCompletionStream(t.Context(), []chat.Message{{Role: chat.MessageRoleUser, Content: "hi"}}, nil)
			if err == nil {
				defer stream.Close()
				_, err = stream.Recv()
			}
			require.Error(t, err)
			assert.Equal(t, int32(1), attempts.Load())
		})
	}
}
