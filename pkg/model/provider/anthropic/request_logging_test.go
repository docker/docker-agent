package anthropic

import (
	"bytes"
	"encoding/base64"
	"log/slog"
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

	srv := newScriptedServer(t, textReply("msg_1", "ok"))
	client := newScriptedClient(srv, latest.ModelConfig{
		Provider: "anthropic", Model: "claude-sonnet-4-6",
		Capabilities: &latest.CapabilitiesConfig{Image: true, PDF: true},
	})
	image := []byte("placeholder-secret-image")
	pdf := []byte("placeholder-secret-pdf")
	const text = "placeholder-secret-document"
	document := func(mimeType string, source chat.DocumentSource) chat.MessagePart {
		return chat.MessagePart{Type: chat.MessagePartTypeDocument, Document: &chat.Document{Name: "a", MimeType: mimeType, Source: source}}
	}
	stream, err := client.CreateChatCompletionStream(t.Context(), []chat.Message{{Role: chat.MessageRoleUser, MultiContent: []chat.MessagePart{
		{Type: chat.MessagePartTypeText, Text: "describe these"},
		document("image/png", chat.DocumentSource{InlineData: image}),
		document("application/pdf", chat.DocumentSource{InlineData: pdf}),
		document("text/plain", chat.DocumentSource{InlineText: text}),
	}}}, nil)
	require.NoError(t, err)
	for {
		if _, err := stream.Recv(); err != nil {
			break
		}
	}
	stream.Close()

	sent := srv.request(t, 0).raw
	for _, secret := range []string{base64.StdEncoding.EncodeToString(image), base64.StdEncoding.EncodeToString(pdf), text} {
		assert.Contains(t, sent, secret)
		assert.NotContains(t, log.String(), secret)
	}
	assert.Contains(t, log.String(), "describe these")
	assert.Contains(t, log.String(), "[redacted]")
}
