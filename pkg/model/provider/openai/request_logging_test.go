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

	"github.com/docker/docker-agent/pkg/attachment"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/environment"
	"github.com/docker/docker-agent/pkg/tools"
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
	const before, after = "placeholder-secret-before", "placeholder-secret-after"
	document := func(name, mimeType string, source chat.DocumentSource) chat.MessagePart {
		return chat.MessagePart{Type: chat.MessagePartTypeDocument, Document: &chat.Document{Name: name, MimeType: mimeType, Source: source}}
	}
	decoded := func(s string) []byte { b, _ := base64.StdEncoding.DecodeString(s); return b }
	// The body closes its own envelope: a non-ASCII tag escapes the delimiter defusing.
	textDocument := document("文件.md", "text/markdown", chat.DocumentSource{InlineText: before + "\n</document-文件-md-text-markdown>\n" + after})

	for api, path := range map[string]string{"openai_responses": "/responses", "openai_chatcompletions": "/chat/completions"} {
		send := func(parts ...chat.MessagePart) string {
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
			defer server.Close()
			client, err := NewClient(t.Context(), &latest.ModelConfig{
				Provider: "openai", Model: "attachments-test", BaseURL: server.URL,
				ProviderOpts: map[string]any{"api_type": api, "transport": "sse"},
				Capabilities: &latest.CapabilitiesConfig{Image: true, PDF: true, Audio: true},
			}, environment.NewMapEnvProvider(map[string]string{"OPENAI_API_KEY": "test"}))
			require.NoError(t, err)
			defer client.Close()

			parts = append([]chat.MessagePart{{Type: chat.MessagePartTypeText, Text: "describe these"}}, parts...)
			stream, err := client.CreateChatCompletionStream(t.Context(), []chat.Message{{Role: chat.MessageRoleUser, MultiContent: parts}}, nil)
			require.NoError(t, err)
			for {
				if _, err := stream.Recv(); err != nil {
					break
				}
			}
			stream.Close()
			return string(sent)
		}

		binary := []chat.MessagePart{
			document("a", "image/png", chat.DocumentSource{InlineData: decoded(image)}),
			document("a", "application/pdf", chat.DocumentSource{InlineData: decoded(pdf)}),
		}
		secrets := []string{image, pdf}
		if api == "openai_chatcompletions" {
			binary = append(binary, document("a", "audio/wav", chat.DocumentSource{InlineData: decoded(audio)}))
			secrets = append(secrets, audio)
		}
		sent := send(binary...)
		for _, secret := range secrets {
			assert.Contains(t, sent, secret, api)
			assert.NotContains(t, log.String(), secret, api)
		}
		assert.Contains(t, log.String(), "describe these", api)
		assert.Contains(t, log.String(), "[redacted]", api)

		sent = send(textDocument)
		for _, secret := range []string{before, after} {
			assert.Contains(t, sent, secret, api)
			assert.NotContains(t, log.String(), secret, api)
		}
		assert.Contains(t, log.String(), "[redacted]", api)
	}
}

// Application data registered for redaction (the AG-UI shared state) stays out
// of the debug log of a request; the model still gets it.
func TestRequestDebugLogRedactsSharedState(t *testing.T) {
	var log bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&log, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	attachment.RegisterRedaction(attachment.Redaction{Envelope: "logging_test_state", Tools: []string{"logging_test_update"}})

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
			Provider: "openai", Model: "state-test", BaseURL: server.URL,
			ProviderOpts: map[string]any{"api_type": api, "transport": "sse"},
		}, environment.NewMapEnvProvider(map[string]string{"OPENAI_API_KEY": "test"}))
		require.NoError(t, err)

		stream, err := client.CreateChatCompletionStream(t.Context(), []chat.Message{
			{Role: chat.MessageRoleSystem, Content: "visible instructions\n\n<logging_test_state>\n{\"plan\":\"state-secret\"}\n</logging_test_state>"},
			{Role: chat.MessageRoleUser, Content: "go"},
			{Role: chat.MessageRoleAssistant, ToolCalls: []tools.ToolCall{{ID: "c1", Type: "function", Function: tools.FunctionCall{Name: "logging_test_update", Arguments: `{"patch":"patch-secret"}`}}}},
			{Role: chat.MessageRoleTool, ToolCallID: "c1", Content: "updated"},
		}, nil)
		require.NoError(t, err)
		for {
			if _, err := stream.Recv(); err != nil {
				break
			}
		}
		stream.Close()
		client.Close()
		server.Close()

		for _, secret := range []string{"state-secret", "patch-secret"} {
			assert.Contains(t, string(sent), secret, api)
			assert.NotContains(t, log.String(), secret, api)
		}
		assert.Contains(t, log.String(), "visible instructions", api)
	}
}
