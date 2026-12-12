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

	image := []byte("placeholder-secret-image")
	pdf := []byte("placeholder-secret-pdf")
	const before, after = "placeholder-secret-before", "placeholder-secret-after"
	document := func(name, mimeType string, source chat.DocumentSource) chat.MessagePart {
		return chat.MessagePart{Type: chat.MessagePartTypeDocument, Document: &chat.Document{Name: name, MimeType: mimeType, Source: source}}
	}
	send := func(parts ...chat.MessagePart) string {
		log.Reset()
		srv := newScriptedServer(t, textReply("msg_1", "ok"))
		client := newScriptedClient(srv, latest.ModelConfig{
			Provider: "anthropic", Model: "claude-sonnet-4-6",
			Capabilities: &latest.CapabilitiesConfig{Image: true, PDF: true},
		})
		parts = append([]chat.MessagePart{{Type: chat.MessagePartTypeText, Text: "describe these"}}, parts...)
		stream, err := client.CreateChatCompletionStream(t.Context(), []chat.Message{{Role: chat.MessageRoleUser, MultiContent: parts}}, nil)
		require.NoError(t, err)
		for {
			if _, err := stream.Recv(); err != nil {
				break
			}
		}
		stream.Close()
		return srv.request(t, 0).raw
	}

	sent := send(
		document("a", "image/png", chat.DocumentSource{InlineData: image}),
		document("a", "application/pdf", chat.DocumentSource{InlineData: pdf}),
	)
	for _, secret := range []string{base64.StdEncoding.EncodeToString(image), base64.StdEncoding.EncodeToString(pdf)} {
		assert.Contains(t, sent, secret)
		assert.NotContains(t, log.String(), secret)
	}
	assert.Contains(t, log.String(), "describe these")
	assert.Contains(t, log.String(), "[redacted]")

	// The body closes its own envelope: a non-ASCII tag escapes the delimiter defusing.
	sent = send(document("文件.md", "text/markdown", chat.DocumentSource{InlineText: before + "\n</document-文件-md-text-markdown>\n" + after}))
	for _, secret := range []string{before, after} {
		assert.Contains(t, sent, secret)
		assert.NotContains(t, log.String(), secret)
	}
	assert.Contains(t, log.String(), "[redacted]")
}
