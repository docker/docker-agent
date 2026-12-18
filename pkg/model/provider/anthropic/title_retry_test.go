package anthropic

import (
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/environment"
	"github.com/docker/docker-agent/pkg/model/provider/options"
)

type titleRoundTripperFunc func(*http.Request) (*http.Response, error)

func (f titleRoundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestCreateChatCompletionStream_GeneratingTitleDisablesRetriesAndFallbacks(t *testing.T) {
	t.Parallel()

	var attempts atomic.Int32
	client, err := NewClient(
		t.Context(),
		&latest.ModelConfig{
			Provider:     "anthropic",
			Model:        "claude-sonnet-4-6",
			ProviderOpts: map[string]any{"fallbacks": []any{"claude-haiku-4-5"}},
		},
		environment.NewMapEnvProvider(map[string]string{"ANTHROPIC_API_KEY": "test"}),
		options.WithGeneratingTitle(),
		options.WithHTTPTransportWrapper(func(http.RoundTripper) http.RoundTripper {
			return titleRoundTripperFunc(func(r *http.Request) (*http.Response, error) {
				attempts.Add(1)
				assert.NotContains(t, r.Header.Values("anthropic-beta"), serverSideFallbackBeta)
				return &http.Response{
					StatusCode: http.StatusInternalServerError,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"type":"error","error":{"type":"api_error","message":"boom"}}`)),
					Request:    r,
				}, nil
			})
		}),
	)
	require.NoError(t, err)

	stream, err := client.CreateChatCompletionStream(t.Context(), []chat.Message{{Role: chat.MessageRoleUser, Content: "hi"}}, nil)
	if err == nil {
		defer stream.Close()
		_, err = stream.Recv()
	}
	require.Error(t, err)
	assert.Equal(t, int32(1), attempts.Load())
}
