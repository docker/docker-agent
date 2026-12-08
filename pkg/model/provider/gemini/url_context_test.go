package gemini

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/environment"
	"github.com/docker/docker-agent/pkg/model/provider/options"
	"github.com/docker/docker-agent/pkg/testutil/geminiintegration"
	"github.com/docker/docker-agent/pkg/tools"
)

func TestURLContext(t *testing.T) {
	geminiintegration.Require(t)
	t.Parallel()
	for _, surface := range []string{apiSurfaceGeminiAPI, apiSurfaceGateway, apiSurfaceVertexAI} {
		for _, tc := range []struct {
			name       string
			opts       map[string]any
			custom     bool
			wantURL    bool
			wantSearch bool
		}{
			{name: "unset"},
			{name: "disabled", opts: map[string]any{"url_context": false}},
			{name: "string ignored", opts: map[string]any{"url_context": "true"}},
			{name: "null ignored", opts: map[string]any{"url_context": nil}},
			{name: "enabled", opts: map[string]any{"url_context": true}, wantURL: true},
			{name: "search and custom tools", opts: map[string]any{"url_context": true, "google_search": true}, custom: true, wantURL: true, wantSearch: true},
		} {
			t.Run(fmt.Sprintf("%s/%s", surface, tc.name), func(t *testing.T) {
				t.Parallel()
				server, captured := newBodyCapturingGeminiServer(t, writeGeminiSSEResponse)
				cfg := &latest.ModelConfig{Provider: "google", Model: "gemini-3.8-flash", BaseURL: server.URL, ProviderOpts: tc.opts}
				envMap := map[string]string{"GOOGLE_API_KEY": "test-key", environment.DockerDesktopTokenEnv: "test-dd-token"}
				var opts []options.Opt
				switch surface {
				case apiSurfaceGateway:
					cfg.BaseURL = ""
					opts = append(opts, options.WithGateway(server.URL))
				case apiSurfaceVertexAI:
					envMap["GOOGLE_GENAI_USE_VERTEXAI"] = "1"
					opts = append(opts, options.WithTokenSource(func(context.Context) (string, error) { return "test-token", nil }))
				}
				client, err := NewClient(t.Context(), cfg, environment.NewMapEnvProvider(envMap), opts...)
				require.NoError(t, err)
				assert.Equal(t, surface, client.apiSurface)
				var requestTools []tools.Tool
				if tc.custom {
					requestTools = []tools.Tool{{Name: "read_file", Description: "Read a local file", Parameters: map[string]any{"type": "object"}}}
				}
				stream, err := client.CreateChatCompletionStream(t.Context(), []chat.Message{{Role: chat.MessageRoleUser, Content: "Summarize https://docs.docker.com/"}}, requestTools)
				require.NoError(t, err)
				drainStream(t, stream)

				bodies := captured.all()
				require.Len(t, bodies, 1)
				req := decodeInteractionRequest(t, bodies[0])
				types := toolTypes(req)
				assert.Equal(t, tc.wantURL, slices.Contains(types, "url_context"))
				assert.Equal(t, tc.wantSearch, slices.Contains(types, "google_search"))
				assert.Equal(t, tc.custom, slices.Contains(types, "function"))
				assert.NotContains(t, req.GenerationConfig, "stream_function_call_arguments")
			})
		}
	}
}

func TestURLContextRejection(t *testing.T) {
	t.Parallel()
	for _, message := range []string{"url_context is not supported", "Unsupported urlContext tool"} {
		category, matched := classifyByMessage(message)
		assert.True(t, matched)
		assert.Equal(t, RejectionIncompatibleFunctionOrBuiltinTools, category)
	}
}
