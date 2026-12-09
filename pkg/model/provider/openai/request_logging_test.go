package openai

import (
	"bytes"
	"encoding/base64"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/environment"
)

// The debug log of a request keeps attachment content out; the model still
// gets it.
func TestRequestDebugLogRedactsAttachments(t *testing.T) {
	var log bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&log, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })

	image := base64.StdEncoding.EncodeToString([]byte("placeholder-secret-image"))
	pdf := base64.StdEncoding.EncodeToString([]byte("placeholder-secret-pdf"))
	audio := base64.StdEncoding.EncodeToString([]byte("placeholder-secret-audio"))
	const text = "placeholder-secret-document"
	for api, path := range map[string]string{"openai_responses": "/responses", "openai_chatcompletions": "/chat/completions"} {
		log.Reset()
		var sent []byte
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, path, r.URL.Path)
			sent, _ = io.ReadAll(r.Body)
			if api == "openai_responses" {
				writeResponsesSSEResponse(w)
			} else {
				writeSSEResponse(w)
			}
		}))
		client, err := NewClient(t.Context(), &latest.ModelConfig{
			Provider: "openai", Model: "attachments-test", BaseURL: server.URL,
			ProviderOpts: map[string]any{"api_type": api, "transport": "sse"},
			Capabilities: &latest.CapabilitiesConfig{Image: true, PDF: true, Audio: true},
		}, environment.NewMapEnvProvider(map[string]string{"OPENAI_API_KEY": "test"}))
		require.NoError(t, err)

		document := func(mimeType string, source chat.DocumentSource) chat.MessagePart {
			return chat.MessagePart{Type: chat.MessagePartTypeDocument, Document: &chat.Document{Name: "a", MimeType: mimeType, Source: source}}
		}
		decoded := func(s string) []byte { b, _ := base64.StdEncoding.DecodeString(s); return b }
		parts := []chat.MessagePart{
			{Type: chat.MessagePartTypeText, Text: "describe these"},
			document("image/png", chat.DocumentSource{InlineData: decoded(image)}),
			document("application/pdf", chat.DocumentSource{InlineData: decoded(pdf)}),
			document("text/plain", chat.DocumentSource{InlineText: text}),
		}
		if api == "openai_chatcompletions" {
			parts = append(parts, document("audio/wav", chat.DocumentSource{InlineData: decoded(audio)}))
		}
		stream, err := client.CreateChatCompletionStream(t.Context(), []chat.Message{{Role: chat.MessageRoleUser, MultiContent: parts}}, nil)
		require.NoError(t, err)
		for {
			if _, err := stream.Recv(); err != nil {
				break
			}
		}
		stream.Close()
		client.Close()
		server.Close()

		for _, secret := range []string{image, pdf, text} {
			assert.Contains(t, string(sent), secret, api)
			assert.NotContains(t, log.String(), secret, api)
		}
		if api == "openai_chatcompletions" {
			assert.Contains(t, string(sent), audio, api)
			assert.NotContains(t, log.String(), audio, api)
		}
		assert.Contains(t, log.String(), "describe these", api)
		assert.Contains(t, log.String(), "[redacted]", api)
	}
}
