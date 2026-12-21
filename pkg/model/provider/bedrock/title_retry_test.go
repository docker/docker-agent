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

func TestCreateChatCompletionStream_GeneratingTitleDisablesSDKRetries(t *testing.T) {
	t.Parallel()

	var attempts atomic.Int32
	client, err := NewClient(
		t.Context(),
		&latest.ModelConfig{
			Provider: "amazon-bedrock",
			Model:    "anthropic.claude-sonnet-4-6-v1:0",
		},
		environment.NewMapEnvProvider(map[string]string{"AWS_BEARER_TOKEN_BEDROCK": "test", "AWS_REGION": "us-east-1"}),
		options.WithGeneratingTitle(),
		options.WithHTTPTransportWrapper(func(http.RoundTripper) http.RoundTripper {
			return roundTripperFunc(func(r *http.Request) (*http.Response, error) {
				attempts.Add(1)
				return &http.Response{
					StatusCode: http.StatusInternalServerError,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"message":"boom"}`)),
					Request:    r,
				}, nil
			})
		}),
	)
	require.NoError(t, err)

	_, err = client.CreateChatCompletionStream(t.Context(), []chat.Message{{Role: chat.MessageRoleUser, Content: "hi"}}, nil)
	require.Error(t, err)
	assert.Equal(t, int32(1), attempts.Load())
}
