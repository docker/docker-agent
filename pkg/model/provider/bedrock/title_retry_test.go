package bedrock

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

func TestTitleGenerationDisablesSDKRetries(t *testing.T) {
	t.Parallel()

	var hits atomic.Int32
	cfg := &latest.ModelConfig{
		Provider:     "amazon-bedrock",
		Model:        "anthropic.claude-3-5-sonnet-20241022-v2:0",
		ProviderOpts: map[string]any{"region": "us-east-1"},
	}
	env := environment.NewEnvListProvider([]string{"AWS_BEARER_TOKEN_BEDROCK=test-token"})
	client, err := NewClient(
		t.Context(),
		cfg,
		env,
		options.WithGeneratingTitle(),
		options.WithNoThinking(),
		options.WithHTTPTransportWrapper(func(http.RoundTripper) http.RoundTripper {
			return roundTripperFunc(func(*http.Request) (*http.Response, error) {
				hits.Add(1)
				return &http.Response{
					StatusCode: http.StatusInternalServerError,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"message":"transient 500"}`)),
				}, nil
			})
		}),
	)
	require.NoError(t, err)

	_, err = client.CreateChatCompletionStream(t.Context(), []chat.Message{{
		Role:    chat.MessageRoleUser,
		Content: "hello",
	}}, nil)
	require.Error(t, err)
	assert.Equal(t, int32(1), hits.Load(), "WithGeneratingTitle must disable Bedrock SDK retries so one call makes exactly one outbound HTTP request")
}
