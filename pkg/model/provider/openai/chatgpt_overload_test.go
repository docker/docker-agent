package openai

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/chatgpt"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/environment"
	"github.com/docker/docker-agent/pkg/modelerrors"
)

// The ChatGPT backend reports an overloaded server as an in-band SSE error on
// an HTTP 200 response. The OpenAI SDK surfaces it as a *ssestream.StreamError,
// so it must still reach the retry loop as a structured 503 carrying the
// provider-supplied retry interval.
func TestChatGPTOverloadedStreamErrorIsStructured503(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("data: {\"type\":\"error\",\"error\":{\"message\":\"Our servers are currently overloaded. Please try again later.\",\"type\":\"service_unavailable_error\",\"param\":null,\"code\":\"server_is_overloaded\",\"headers\":{\"retry-after\":\"330\",\"retry-after-ms\":\"330000\"}}}\n\n"))
	}))
	t.Cleanup(server.Close)

	cfg := &latest.ModelConfig{
		Provider: "chatgpt",
		Model:    "gpt-5.2",
		BaseURL:  server.URL,
		TokenKey: chatgpt.TokenEnvVar,
	}
	env := environment.NewMapEnvProvider(map[string]string{chatgpt.TokenEnvVar: chatgptTestToken(t, "acc_123")})
	client, err := NewClient(t.Context(), cfg, env)
	require.NoError(t, err)

	stream, err := client.CreateChatCompletionStream(t.Context(), []chat.Message{{Role: chat.MessageRoleUser, Content: "hi"}}, nil)
	require.NoError(t, err)
	defer stream.Close()

	_, err = stream.Recv()
	require.Error(t, err)

	var statusErr *modelerrors.StatusError
	require.ErrorAs(t, err, &statusErr)
	assert.Equal(t, http.StatusServiceUnavailable, statusErr.StatusCode)
	assert.Equal(t, 330*time.Second, statusErr.RetryAfter)

	retryable, rateLimited, _ := modelerrors.ClassifyModelError(err)
	assert.True(t, retryable, "overloaded server errors must stay retryable")
	assert.False(t, rateLimited)
}
