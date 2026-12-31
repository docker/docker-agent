//go:build !js && !docker_agent_no_openai

package provider

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/environment"
	"github.com/docker/docker-agent/pkg/model/provider/options"
)

type aiapiNetworkRoundTripper func(*http.Request) (*http.Response, error)

func (f aiapiNetworkRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

// The shared alias tests skip providers without a default model, so the
// built-in URL, credential and streaming are covered here, in-process.
func TestAIAPINetworkRequest(t *testing.T) {
	t.Parallel()

	var url, auth, model string
	transport := aiapiNetworkRoundTripper(func(req *http.Request) (*http.Response, error) {
		var body struct {
			Model string `json:"model"`
		}
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			return nil, err
		}
		url, auth, model = req.URL.String(), req.Header.Get("Authorization"), body.Model
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"text/event-stream"}},
			Body: io.NopCloser(strings.NewReader(
				`data: {"id":"1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"Hello "}}]}` + "\n\n" +
					`data: {"id":"1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"there"},"finish_reason":"stop"}]}` + "\n\n" +
					"data: [DONE]\n\n")),
			Request: req,
		}, nil
	})

	p, err := fullTestRegistry().New(t.Context(),
		&latest.ModelConfig{Provider: "aiapi-network", Model: "deepseek-v4.1-flash"},
		environment.NewMapEnvProvider(map[string]string{"AI_API_KEY": "test-key"}),
		options.WithHTTPTransportWrapper(func(http.RoundTripper) http.RoundTripper { return transport }))
	require.NoError(t, err)

	stream, err := p.CreateChatCompletionStream(t.Context(),
		[]chat.Message{{Role: chat.MessageRoleUser, Content: "hi"}}, nil)
	require.NoError(t, err)
	defer stream.Close()

	assert.Equal(t, "Hello there", collectStreamContent(t, stream))
	assert.Equal(t, "https://api.aiapi.network/v1/chat/completions", url)
	assert.Equal(t, "Bearer test-key", auth)
	assert.Equal(t, "deepseek-v4.1-flash", model)
}
