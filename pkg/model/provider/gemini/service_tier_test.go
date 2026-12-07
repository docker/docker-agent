package gemini

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/environment"
	"github.com/docker/docker-agent/pkg/model/provider/options"
	"github.com/docker/docker-agent/pkg/rag/types"
	"github.com/docker/docker-agent/pkg/testutil/geminiintegration"
)

func TestNewInteraction_ServiceTier(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		opts map[string]any
		want string
	}{
		{name: "omitted"},
		{name: "empty", opts: map[string]any{"service_tier": ""}},
		{name: "flex", opts: map[string]any{"service_tier": "flex"}, want: "flex"},
		{name: "standard", opts: map[string]any{"service_tier": "standard"}, want: "standard"},
		{name: "priority", opts: map[string]any{"service_tier": "priority"}, want: "priority"},
		{name: "future tier passes through", opts: map[string]any{"service_tier": "turbo"}, want: "turbo"},
		{name: "int ignored", opts: map[string]any{"service_tier": 1}},
		{name: "bool ignored", opts: map[string]any{"service_tier": true}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			client := newTestClient(latest.ModelConfig{Model: "gemini-4-neon", ProviderOpts: tt.opts})
			assert.Equal(t, tt.want, wireRequest(t, client.newInteraction(conversation{}, nil)).ServiceTier)
		})
	}
}

// Title generation sets the lowest thinking level and bumps tiny max output
// tokens; the service tier must still be preserved.
func TestBuildChatRequest_ServiceTierOnTitle(t *testing.T) {
	t.Parallel()
	client := newTestClient(
		latest.ModelConfig{Model: "gemini-4-neon", MaxTokens: new(int64(128)), ProviderOpts: map[string]any{"service_tier": "flex"}},
		options.WithGeneratingTitle(), options.WithNoThinking(),
	)

	req, err := client.buildChatRequest(t.Context(), []chat.Message{{Role: chat.MessageRoleUser, Content: "hi"}}, nil)
	require.NoError(t, err)
	wire := wireRequest(t, req.body)
	assert.Equal(t, "flex", wire.ServiceTier)
	assert.Equal(t, "low", wire.GenerationConfig["thinking_level"])
	assert.InDelta(t, 512, wire.GenerationConfig["max_output_tokens"], 0)
}

// serviceTierInBody returns the top-level service_tier of a create-interaction
// request body, which must not be nested under generation_config.
func serviceTierInBody(t *testing.T, body []byte) (string, bool) {
	t.Helper()

	var req map[string]any
	require.NoError(t, json.Unmarshal(body, &req))
	if config, ok := req["generation_config"].(map[string]any); ok {
		assert.NotContains(t, config, "service_tier", "service_tier must not be nested under generation_config")
	}
	tier, ok := req["service_tier"].(string)
	return tier, ok
}

// geminiSurface describes one Google API surface pointed at a test server.
// The wire shape is pinned on all three. An explicit Vertex AI token source avoids ADC discovery,
// including on WASM.
type geminiSurface struct {
	name       string
	apiSurface string
	env        map[string]string
	gateway    bool
}

func (s geminiSurface) newClient(t *testing.T, serverURL string, providerOpts map[string]any) *Client {
	t.Helper()
	cfg := &latest.ModelConfig{Provider: "google", Model: "gemini-4-neon", ProviderOpts: providerOpts}
	var opts []options.Opt
	if s.gateway {
		opts = append(opts, options.WithGateway(serverURL))
	} else {
		cfg.BaseURL = serverURL
	}
	if s.apiSurface == apiSurfaceVertexAI {
		opts = append(opts, options.WithTokenSource(func(context.Context) (string, error) { return "test-token", nil }))
	}
	client, err := NewClient(t.Context(), cfg, environment.NewMapEnvProvider(s.env), opts...)
	require.NoError(t, err)
	require.Equal(t, s.apiSurface, client.apiSurface)
	return client
}

var geminiSurfaces = []geminiSurface{
	{name: "direct Gemini API", apiSurface: apiSurfaceGeminiAPI, env: map[string]string{"GOOGLE_API_KEY": "test-key"}},
	{name: "gateway", apiSurface: apiSurfaceGateway, env: map[string]string{environment.DockerDesktopTokenEnv: "test-dd-token"}, gateway: true},
	{name: "Vertex AI", apiSurface: apiSurfaceVertexAI, env: map[string]string{"GOOGLE_GENAI_USE_VERTEXAI": "1"}},
}

func TestCreateChatCompletionStream_ServiceTierOnWire(t *testing.T) {
	geminiintegration.Require(t)
	t.Parallel()

	tiers := []struct {
		name string
		opts map[string]any
		want string
	}{
		{name: "omitted"},
		{name: "empty", opts: map[string]any{"service_tier": ""}},
		{name: "flex", opts: map[string]any{"service_tier": "flex"}, want: "flex"},
		{name: "priority", opts: map[string]any{"service_tier": "priority"}, want: "priority"},
		{name: "future tier", opts: map[string]any{"service_tier": "turbo"}, want: "turbo"},
		{name: "malformed", opts: map[string]any{"service_tier": 42}},
	}

	for _, surface := range geminiSurfaces {
		for _, tier := range tiers {
			t.Run(surface.name+"/"+tier.name, func(t *testing.T) {
				t.Parallel()
				server, captured := newBodyCapturingGeminiServer(t, writeGeminiSSEResponse)
				client := surface.newClient(t, server.URL, tier.opts)

				stream, err := client.CreateChatCompletionStream(t.Context(), []chat.Message{{Role: chat.MessageRoleUser, Content: "hello"}}, nil)
				require.NoError(t, err)
				drainStream(t, stream)

				bodies := captured.all()
				require.Len(t, bodies, 1)
				got, present := serviceTierInBody(t, bodies[0])
				assert.Equal(t, tier.want != "", present, "service_tier presence")
				assert.Equal(t, tier.want, got)
			})
		}
	}
}

func TestRerank_ServiceTierOnWire(t *testing.T) {
	geminiintegration.Require(t)
	t.Parallel()

	for _, surface := range geminiSurfaces {
		t.Run(surface.name, func(t *testing.T) {
			t.Parallel()
			server, captured := newBodyCapturingGeminiServer(t, func(w http.ResponseWriter) {
				writeInteractionJSONResponse(w, `{"scores":[1]}`)
			})
			client := surface.newClient(t, server.URL, map[string]any{"service_tier": "flex"})

			scores, err := client.Rerank(t.Context(), "query", []types.Document{{Content: "doc1"}}, "")
			require.NoError(t, err)
			require.Len(t, scores, 1)

			bodies := captured.all()
			require.Len(t, bodies, 1)
			got, _ := serviceTierInBody(t, bodies[0])
			assert.Equal(t, "flex", got)
		})
	}
}
