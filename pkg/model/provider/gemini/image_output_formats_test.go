package gemini

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/environment"
	"github.com/docker/docker-agent/pkg/model/provider/base"
	"github.com/docker/docker-agent/pkg/model/provider/options"
	"github.com/docker/docker-agent/pkg/modelsdev"
	"github.com/docker/docker-agent/pkg/rag/types"
	"github.com/docker/docker-agent/pkg/testutil/geminiintegration"
	"github.com/docker/docker-agent/pkg/tools"
)

func TestWantsImageOutput(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		enabled bool
		opts    []options.Opt
		want    bool
	}{
		{name: "enabled", enabled: true, want: true},
		{name: "disabled"},
		{name: "generating title", enabled: true, opts: []options.Opt{options.WithGeneratingTitle()}},
		{name: "compacting", enabled: true, opts: []options.Opt{options.WithCompacting()}},
		{name: "text only", enabled: true, opts: []options.Opt{options.WithTextOnly()}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			client := &Client{Config: base.Config{ModelOptions: options.Apply(tt.opts...)}}
			assert.Equal(t, tt.want, client.wantsImageOutput(tt.enabled))
		})
	}
}

func responseFormatsInBody(t *testing.T, body []byte) []string {
	t.Helper()
	return responseFormatTypes(decodeInteractionRequest(t, body))
}

// TestCreateChatCompletionStream_ImageOutputFormats_PositiveRoutes pins
// that supported Gemini surfaces request text and image output, in that order.
func TestCreateChatCompletionStream_ImageOutputFormats_PositiveRoutes(t *testing.T) {
	geminiintegration.Require(t)
	t.Parallel()

	tests := []struct {
		name    string
		cfg     func(serverURL string) *latest.ModelConfig
		env     map[string]string
		gateway bool
	}{
		{
			name: "gateway",
			cfg: func(string) *latest.ModelConfig {
				return &latest.ModelConfig{Provider: "google", Model: "gemini-3.1-flash-image", OutputCapabilities: &latest.OutputCapabilitiesConfig{Image: new(true)}}
			},
			env:     map[string]string{environment.DockerDesktopTokenEnv: "test-dd-token"},
			gateway: true,
		},
		{
			name: "direct Gemini API",
			cfg: func(serverURL string) *latest.ModelConfig {
				return &latest.ModelConfig{Provider: "google", Model: "gemini-3.1-flash-image", BaseURL: serverURL, OutputCapabilities: &latest.OutputCapabilitiesConfig{Image: new(true)}}
			},
			env: map[string]string{"GOOGLE_API_KEY": "test-key"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			server, captured := newBodyCapturingGeminiServer(t, writeGeminiSSEResponse)
			var opts []options.Opt
			if tt.gateway {
				opts = append(opts, options.WithGateway(server.URL))
			}
			client, err := NewClient(t.Context(), tt.cfg(server.URL), environment.NewMapEnvProvider(tt.env), opts...)
			require.NoError(t, err)

			stream, err := client.CreateChatCompletionStream(t.Context(), []chat.Message{{Role: chat.MessageRoleUser, Content: "generate an image of a red panda"}}, nil)
			require.NoError(t, err)
			drainStream(t, stream)

			bodies := captured.all()
			require.Len(t, bodies, 1)
			assert.Equal(t, []string{"text", "image"}, responseFormatsInBody(t, bodies[0]))
		})
	}
}

func TestCreateChatCompletionStream_ImageOutputFormats_GoogleSurfaces(t *testing.T) {
	geminiintegration.Require(t)
	t.Parallel()

	store := modelsdev.NewDatabaseStore(&modelsdev.Database{Providers: map[string]modelsdev.Provider{
		"google": {Models: map[string]modelsdev.Model{
			"image-model": {Modalities: modelsdev.Modalities{Output: []string{"text", "image"}}},
		}},
	}})
	tests := []struct {
		name     string
		model    string
		declared *latest.OutputCapabilitiesConfig
		opts     []options.Opt
		want     []string
	}{
		{name: "catalogue enables omitted declaration", model: "image-model", want: []string{"text", "image"}},
		{name: "catalogue enables empty block", model: "image-model", declared: &latest.OutputCapabilitiesConfig{}, want: []string{"text", "image"}},
		{name: "explicit false beats catalogue", model: "image-model", declared: &latest.OutputCapabilitiesConfig{Image: new(false)}},
		{name: "unknown model stays off", model: "unknown-image-model"},
		{name: "explicit true enables unknown model", model: "unknown-image-model", declared: &latest.OutputCapabilitiesConfig{Image: new(true)}, want: []string{"text", "image"}},
		{name: "catalogue enabled title omits image output", model: "image-model", opts: []options.Opt{options.WithGeneratingTitle()}},
		{name: "catalogue enabled compaction omits image output", model: "image-model", opts: []options.Opt{options.WithCompacting()}},
	}
	for _, gateway := range []bool{false, true} {
		for _, tt := range tests {
			t.Run(fmt.Sprintf("gateway=%t/%s", gateway, tt.name), func(t *testing.T) {
				t.Parallel()
				server, captured := newBodyCapturingGeminiServer(t, writeGeminiSSEResponse)
				cfg := &latest.ModelConfig{Provider: "google", Model: tt.model, BaseURL: server.URL, OutputCapabilities: tt.declared}
				env := map[string]string{"GOOGLE_API_KEY": "test-key"}
				opts := append([]options.Opt{options.WithModelsDevStore(store)}, tt.opts...)
				if gateway {
					cfg.BaseURL = ""
					env = map[string]string{environment.DockerDesktopTokenEnv: "test-dd-token"}
					opts = append(opts, options.WithGateway(server.URL))
				}
				client, err := NewClient(t.Context(), cfg, environment.NewMapEnvProvider(env), opts...)
				require.NoError(t, err)
				stream, err := client.CreateChatCompletionStream(t.Context(), []chat.Message{{Role: chat.MessageRoleUser, Content: "hello"}}, nil)
				require.NoError(t, err)
				drainStream(t, stream)
				bodies := captured.all()
				require.Len(t, bodies, 1)
				assert.Equal(t, tt.want, responseFormatsInBody(t, bodies[0]))
			})
		}
	}
}

// TestRerank_NeverRequestsImageOutput pins that Rerank keeps its
// structured-output-only response format, even on a model explicitly declared
// image-output-capable.
func TestRerank_NeverRequestsImageOutput(t *testing.T) {
	geminiintegration.Require(t)
	t.Parallel()

	server, captured := newBodyCapturingGeminiServer(t, func(w http.ResponseWriter) {
		writeInteractionJSONResponse(w, `{"scores":[1]}`)
	})

	cfg := &latest.ModelConfig{
		Provider:           "google",
		Model:              "gemini-3.1-flash-image",
		OutputCapabilities: &latest.OutputCapabilitiesConfig{Image: new(true)},
	}
	env := environment.NewMapEnvProvider(map[string]string{
		environment.DockerDesktopTokenEnv: "test-dd-token",
	})
	client, err := NewClient(t.Context(), cfg, env, options.WithGateway(server.URL))
	require.NoError(t, err)

	scores, err := client.Rerank(t.Context(), "query", []types.Document{{Content: "doc1"}}, "")
	require.NoError(t, err)
	require.Len(t, scores, 1)

	bodies := captured.all()
	require.Len(t, bodies, 1)
	assert.Equal(t, []string{"text"}, responseFormatsInBody(t, bodies[0]), "Rerank must only request JSON text")
}

// TestCreateChatCompletionStream_ImageOutputFormats_GuardRejectedRoutesNeverDispatch
// preserves guard precedence: on every declared-image route, a request shape
// the guard rejects (custom function tools or structured output) must still
// make zero provider calls, so nothing — including output formats — is
// ever serialized onto the wire. Server-side built-ins remain dispatchable.
func TestCreateChatCompletionStream_ImageOutputFormats_GuardRejectedRoutesNeverDispatch(t *testing.T) {
	geminiintegration.Require(t)
	t.Parallel()

	newRejectedClient := func(t *testing.T, serverURL string, extraOpts ...options.Opt) *Client {
		t.Helper()
		cfg := &latest.ModelConfig{
			Provider:           "google",
			Model:              "gemini-3.1-flash-image",
			OutputCapabilities: &latest.OutputCapabilitiesConfig{Image: new(true)},
		}
		env := environment.NewMapEnvProvider(map[string]string{
			environment.DockerDesktopTokenEnv: "test-dd-token",
		})
		opts := append([]options.Opt{options.WithGateway(serverURL)}, extraOpts...)
		client, err := NewClient(t.Context(), cfg, env, opts...)
		require.NoError(t, err)
		return client
	}

	assertRejectedWithNoDispatch := func(t *testing.T, err error, stream chat.MessageStream, captured *capturedRequests) {
		t.Helper()
		require.Nil(t, stream)
		var incompatible *ImageOutputRequestIncompatibleError
		require.ErrorAs(t, err, &incompatible)
		assert.Empty(t, captured.all(), "guard rejection must dispatch nothing, so no output formats are ever serialized")
	}

	t.Run("custom function tools rejected", func(t *testing.T) {
		t.Parallel()
		server, captured := newBodyCapturingGeminiServer(t, writeGeminiSSEResponse)
		client := newRejectedClient(t, server.URL)

		stream, err := client.CreateChatCompletionStream(t.Context(), []chat.Message{
			{Role: chat.MessageRoleUser, Content: "hello"},
		}, []tools.Tool{{Name: "read_file", Description: "reads a file", Parameters: map[string]any{"type": "object"}}})

		assertRejectedWithNoDispatch(t, err, stream, captured)
	})

	t.Run("built-in tool dispatches", func(t *testing.T) {
		t.Parallel()
		server, captured := newBodyCapturingGeminiServer(t, writeGeminiSSEResponse)
		client := newRejectedClient(t, server.URL)
		client.ModelConfig.ProviderOpts = map[string]any{"google_search": true}

		stream, err := client.CreateChatCompletionStream(t.Context(), []chat.Message{
			{Role: chat.MessageRoleUser, Content: "hello"},
		}, nil)

		require.NoError(t, err)
		for {
			if _, err := stream.Recv(); err != nil {
				break
			}
		}
		require.Len(t, captured.all(), 1)
		assert.Equal(t, []string{"text", "image"}, responseFormatsInBody(t, captured.all()[0]))
	})

	t.Run("structured output rejected", func(t *testing.T) {
		t.Parallel()
		server, captured := newBodyCapturingGeminiServer(t, writeGeminiSSEResponse)
		client := newRejectedClient(t, server.URL, options.WithStructuredOutput(&latest.StructuredOutput{Schema: map[string]any{"type": "object"}}))

		stream, err := client.CreateChatCompletionStream(t.Context(), []chat.Message{
			{Role: chat.MessageRoleUser, Content: "hello"},
		}, nil)

		assertRejectedWithNoDispatch(t, err, stream, captured)
	})
}
