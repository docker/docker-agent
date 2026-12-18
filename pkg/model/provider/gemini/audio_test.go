package gemini

import (
	"encoding/base64"
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/environment"
	"github.com/docker/docker-agent/pkg/testutil/geminiintegration"
)

func TestAudioInlineDataWire(t *testing.T) {
	geminiintegration.Require(t)
	t.Parallel()
	for _, mime := range []string{"audio/wav", "audio/mpeg", "audio/ogg", "audio/pcm; rate=24000"} {
		t.Run(mime, func(t *testing.T) {
			t.Parallel()
			server, captured := newBodyCapturingGeminiServer(t, writeGeminiSSEResponse)
			c, err := NewClient(t.Context(), &latest.ModelConfig{Provider: "google", Model: "gemini-audio-test", BaseURL: server.URL, Capabilities: &latest.CapabilitiesConfig{Audio: true}}, environment.NewMapEnvProvider(map[string]string{"GOOGLE_API_KEY": "test"}))
			require.NoError(t, err)
			data := []byte{0, 1, 255, 254}
			doc := &chat.Document{Name: "audio", MimeType: mime, Source: chat.DocumentSource{InlineData: data}}
			messages := []chat.Message{{Role: chat.MessageRoleUser, MultiContent: []chat.MessagePart{{Type: chat.MessagePartTypeText, Text: "before"}, {Type: chat.MessagePartTypeDocument, Document: doc}, {Type: chat.MessagePartTypeText, Text: "audio note"}, {Type: chat.MessagePartTypeDocument, Document: doc}}}}
			stream, err := c.CreateChatCompletionStream(t.Context(), messages, nil)
			require.NoError(t, err)
			for {
				if _, err := stream.Recv(); err != nil {
					require.ErrorIs(t, err, io.EOF)
					break
				}
			}
			stream.Close()
			bodies := captured.all()
			require.Len(t, bodies, 1)
			input := decodeInteractionRequest(t, bodies[0]).Input
			require.Len(t, input, 1)
			audio := map[string]any{"type": "audio", "mime_type": mime, "data": base64.StdEncoding.EncodeToString(data)}
			assert.Equal(t, []any{
				map[string]any{"type": "text", "text": "before"},
				audio,
				map[string]any{"type": "text", "text": "audio note"},
				audio,
			}, input[0]["content"])
		})
	}
}
