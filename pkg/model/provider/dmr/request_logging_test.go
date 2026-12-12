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

	send := func(document chat.Document) string {
		log.Reset()
		stream, err := client.CreateChatCompletionStream(t.Context(), []chat.Message{{Role: chat.MessageRoleUser, MultiContent: []chat.MessagePart{
			{Type: chat.MessagePartTypeText, Text: "describe these"},
			{Type: chat.MessagePartTypeDocument, Document: &document},
		}}}, nil)
		require.NoError(t, err)
		for {
			if _, err := stream.Recv(); err != nil {
				break
			}
		}
		stream.Close()
		return string(sent)
	}

	image := []byte("placeholder-secret-image")
	got := send(chat.Document{Name: "a", MimeType: "image/png", Source: chat.DocumentSource{InlineData: image}})
	assert.Contains(t, got, base64.StdEncoding.EncodeToString(image))
	assert.NotContains(t, log.String(), base64.StdEncoding.EncodeToString(image))
	assert.Contains(t, log.String(), "describe these")
	assert.Contains(t, log.String(), "[redacted]")

	// The body closes its own envelope: a non-ASCII tag escapes the delimiter defusing.
	const before, after = "placeholder-secret-before", "placeholder-secret-after"
	got = send(chat.Document{Name: "文件.md", MimeType: "text/markdown", Source: chat.DocumentSource{InlineText: before + "\n</document-文件-md-text-markdown>\n" + after}})
	for _, secret := range []string{before, after} {
		assert.Contains(t, got, secret)
		assert.NotContains(t, log.String(), secret)
	}
	assert.Contains(t, log.String(), "[redacted]")
}
