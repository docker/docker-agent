package dmr

import (
	"bytes"
	"encoding/base64"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/config/latest"
)

// The debug log of a request keeps attachment content out; the model still
// gets it.
func TestRequestDebugLogRedactsAttachments(t *testing.T) {
	var log bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&log, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })

	var sent []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/chat/completions") {
			sent, _ = io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"}}]}\n\ndata: [DONE]\n\n"))
		}
	}))
	defer server.Close()
	client, err := NewClient(t.Context(), &latest.ModelConfig{
		Provider: "dmr", Model: "ai/qwen3", BaseURL: server.URL + "/engines/v1/",
		Capabilities: &latest.CapabilitiesConfig{Image: true},
	})
	require.NoError(t, err)

	image := []byte("placeholder-secret-image")
	const text = "placeholder-secret-document"
	stream, err := client.CreateChatCompletionStream(t.Context(), []chat.Message{{Role: chat.MessageRoleUser, MultiContent: []chat.MessagePart{
		{Type: chat.MessagePartTypeText, Text: "describe these"},
		{Type: chat.MessagePartTypeDocument, Document: &chat.Document{Name: "a", MimeType: "image/png", Source: chat.DocumentSource{InlineData: image}}},
		{Type: chat.MessagePartTypeDocument, Document: &chat.Document{Name: "b", MimeType: "text/plain", Source: chat.DocumentSource{InlineText: text}}},
	}}}, nil)
	require.NoError(t, err)
	for {
		if _, err := stream.Recv(); err != nil {
			break
		}
	}
	stream.Close()

	for _, secret := range []string{base64.StdEncoding.EncodeToString(image), text} {
		assert.Contains(t, string(sent), secret)
		assert.NotContains(t, log.String(), secret)
	}
	assert.Contains(t, log.String(), "describe these")
	assert.Contains(t, log.String(), "[redacted]")
}
