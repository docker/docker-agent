package gemini

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/environment"
	"github.com/docker/docker-agent/pkg/model/provider/options"
	"github.com/docker/docker-agent/pkg/testutil/geminiintegration"
)

// TestCreateChatCompletionStream_GatewaySurvivesKeepaliveFrames replays what
// the Docker AI Gateway sends during a long image generation: keepalive
// frames interleaved with text and image deltas.
func TestCreateChatCompletionStream_GatewaySurvivesKeepaliveFrames(t *testing.T) {
	geminiintegration.Require(t)
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for _, event := range []sseEvent{
			stepStart(0, map[string]any{"type": "model_output"}),
			stepDelta(0, map[string]any{"type": "text", "text": "here it comes"}),
			stepDelta(0, map[string]any{"type": "image", "mime_type": "image/png", "data": "aGVsbG8="}),
			interactionCompleted("completed", nil),
		} {
			data, _ := json.Marshal(event)
			_, _ = fmt.Fprintf(w, "event: keepalive\ndata: {}\n\nevent: %s\ndata: %s\n\n", event["event_type"], data)
		}
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(server.Close)

	cfg := &latest.ModelConfig{Provider: "google", Model: "gemini-3-pro-image-preview"}
	env := environment.NewMapEnvProvider(map[string]string{
		environment.DockerDesktopTokenEnv: "test-dd-token",
	})
	client, err := NewClient(t.Context(), cfg, env, options.WithGateway(server.URL))
	require.NoError(t, err)

	stream, err := client.CreateChatCompletionStream(t.Context(), []chat.Message{
		{Role: chat.MessageRoleUser, Content: "generate an image of a red panda"},
	}, nil)
	require.NoError(t, err)

	responses := drainStream(t, stream)
	require.Len(t, responses, 3)
	assert.Equal(t, "here it comes", responses[0].Choices[0].Delta.Content)
	assert.Equal(t, []chat.MediaDelta{{Data: []byte("hello"), MimeType: "image/png", Size: 5}}, responses[1].Choices[0].Delta.Media)
	assert.Equal(t, chat.FinishReasonStop, lastFinish(responses))
}
