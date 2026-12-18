package gemini

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"google.golang.org/genai"
	"google.golang.org/genai/interactions/models/interactions"
	"google.golang.org/genai/interactions/models/operations"
	"google.golang.org/genai/interactions/retry"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/environment"
	"github.com/docker/docker-agent/pkg/httpclient"
	"github.com/docker/docker-agent/pkg/model/provider/base"
	"github.com/docker/docker-agent/pkg/model/provider/catalog"
	"github.com/docker/docker-agent/pkg/model/provider/options"
	"github.com/docker/docker-agent/pkg/rag/prompts"
	"github.com/docker/docker-agent/pkg/rag/types"
	"github.com/docker/docker-agent/pkg/tools"
)

// geminiAPIVersion is the Gemini Developer API version. Streamed function call
// arguments are only available in v1beta; Vertex AI keeps the SDK default.
const geminiAPIVersion = "v1beta"

// Client represents a Gemini client wrapper
// It implements the provider.Provider interface
type Client struct {
	base.Config

	clientFn func(context.Context) (*genai.Client, error)

	// apiSurface classifies which backend/transport this client talks to
	// (see the apiSurface* constants in diagnostics.go), for safe
	// request-shape diagnostics. Never exposed to the model or logged
	// alongside anything provider-supplied.
	apiSurface string

	clampWarnOnce             sync.Once
	tokenBudgetWarnOnce       sync.Once
	unsupportedParamsWarnOnce sync.Once
}

// NewClient creates a new Gemini client from the provided configuration
func NewClient(ctx context.Context, cfg *latest.ModelConfig, env environment.Provider, opts ...options.Opt) (*Client, error) {
	if cfg == nil {
		return nil, errors.New("model configuration is required")
	}

	if cfg.Provider != "google" {
		return nil, errors.New("model type must be 'google'")
	}

	globalOptions := options.Apply(opts...)

	var clientFn func(context.Context) (*genai.Client, error)
	var apiSurface string
	if gateway := globalOptions.Gateway(); gateway == "" {
		var (
			httpClient *http.Client
			backend    genai.Backend
			apiKey     string
			project    string
			location   string
		)
		// Determine whether Vertex AI would normally be used, then check whether
		// an HTTP transport wrapper forces a fallback to BackendGeminiAPI.
		// The Vertex AI backend relies on ADC-managed HTTP clients that bypass
		// http.RoundTripper, so the wrapper cannot be applied there. With an
		// explicit token source we own the HTTP client and the wrapper applies.
		value, _ := env.Get(ctx, "GOOGLE_GENAI_USE_VERTEXAI")
		useVertexAIEnv, _ := strconv.ParseBool(value)
		wantVertexAI := cfg.ProviderOpts["project"] != nil || cfg.ProviderOpts["location"] != nil || useVertexAIEnv
		tokenSource := globalOptions.TokenSource()
		useVertexAI := wantVertexAI && (globalOptions.TransportWrapper() == nil || tokenSource != nil)

		if wantVertexAI && !useVertexAI {
			slog.DebugContext(ctx, "Vertex AI requested but HTTP transport wrapper is set, falling back to GeminiAPI backend")
		}

		switch {
		case useVertexAI && (cfg.ProviderOpts["project"] != nil || cfg.ProviderOpts["location"] != nil):
			var err error

			project, err = environment.Expand(ctx, providerOption(cfg, "project"), env)
			if err != nil {
				return nil, fmt.Errorf("expanding project: %w", err)
			}
			if project == "" {
				return nil, errors.New("project must be set")
			}

			location, err = environment.Expand(ctx, providerOption(cfg, "location"), env)
			if err != nil {
				return nil, fmt.Errorf("expanding location: %w", err)
			}
			if location == "" {
				return nil, errors.New("location must be set")
			}

			backend = genai.BackendVertexAI
		case useVertexAI:
			project, _ = env.Get(ctx, "GOOGLE_CLOUD_PROJECT")
			location, _ = env.Get(ctx, "GOOGLE_CLOUD_LOCATION")
			backend = genai.BackendVertexAI
		default:
			var err error
			apiKey, err = directAPIKey(ctx, cfg, env)
			if err != nil {
				return nil, err
			}

			backend = genai.BackendGeminiAPI
			httpClient = httpclient.NewHTTPClient(ctx)
		}

		if backend == genai.BackendVertexAI {
			apiSurface = apiSurfaceVertexAI
			// A nil httpClient means the SDK's ADC-managed client. With an explicit
			// token source we supply our own, authenticated per request below, so
			// no ADC lookup runs.
			switch {
			case tokenSource != nil:
				if _, err := tokenSource(ctx); err != nil {
					return nil, fmt.Errorf("resolving access token: %w", err)
				}
				httpClient = httpclient.NewHTTPClient(ctx)
			case !adcSupported:
				return nil, errors.New("vertex AI requires an explicit token source on this platform: application default credentials are unavailable")
			}
		} else {
			apiSurface = apiSurfaceGeminiAPI
		}

		globalOptions.WrapTransport(ctx, httpClient)
		base.WrapOpenCodeSession(cfg, httpClient)
		if backend == genai.BackendVertexAI && tokenSource != nil {
			// Outermost so the wrapper sees the same authenticated request the
			// other providers' SDK middlewares produce.
			httpClient.Transport = &bearerTokenTransport{source: tokenSource, base: httpClient.Transport}
		}

		httpOptions := genai.HTTPOptions{BaseURL: cfg.BaseURL}
		if backend == genai.BackendGeminiAPI {
			httpOptions.APIVersion = geminiAPIVersion
		}
		client, err := genai.NewClient(ctx, &genai.ClientConfig{
			APIKey:      apiKey,
			Project:     project,
			Location:    location,
			Backend:     backend,
			HTTPClient:  httpClient,
			HTTPOptions: httpOptions,
		})
		if err != nil {
			return nil, err
		}

		clientFn = func(context.Context) (*genai.Client, error) {
			return client, nil
		}
	} else {
		apiSurface = apiSurfaceGateway

		// When using a Gateway targeting a Docker domain, tokens are short-lived.
		// Only require and inject the Docker JWT if the gateway is a .docker.com URL.
		if err := base.VerifyDockerGatewayAuth(ctx, env, gateway); err != nil {
			slog.ErrorContext(ctx, "Gemini client creation failed", "error", "failed to get Docker Desktop's authentication token")
			return nil, err
		}

		// When using a Gateway, tokens are short-lived.
		clientFn = func(ctx context.Context) (*genai.Client, error) {
			// Only the gateway emits keepalive frames; drop them before the SDK parses the stream.
			connection, err := base.NewGatewayClient(ctx, env, gateway, "https://generativelanguage.googleapis.com/", "/", cfg, &globalOptions, httpclient.WithSSEKeepaliveFilter())
			if err != nil {
				return nil, err
			}

			httpOpts := genai.HTTPOptions{BaseURL: connection.BaseURL, APIVersion: geminiAPIVersion}
			if connection.AuthToken != "" {
				httpOpts.Headers = http.Header{
					"Authorization": []string{"Bearer " + connection.AuthToken},
				}
			}

			return genai.NewClient(ctx, &genai.ClientConfig{
				APIKey:      connection.AuthToken,
				Backend:     genai.BackendGeminiAPI,
				HTTPClient:  connection.HTTPClient,
				HTTPOptions: httpOpts,
			})
		}
	}

	slog.DebugContext(ctx, "Gemini client created successfully", "model", cfg.Model)

	return &Client{
		Config: base.Config{
			ModelConfig:  *cfg,
			ModelOptions: globalOptions,
			Env:          env,
		},
		clientFn:   clientFn,
		apiSurface: apiSurface,
	}, nil
}

// bearerTokenTransport resolves the bearer token on every request.
type bearerTokenTransport struct {
	source options.TokenSource
	base   http.RoundTripper
}

func (t *bearerTokenTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	token, err := t.source(req.Context())
	if err != nil {
		return nil, err
	}
	req = req.Clone(req.Context())
	req.Header.Set("Authorization", "Bearer "+token)
	return t.base.RoundTrip(req)
}

// directAPIKey resolves the Gemini API key for the direct path: the model's
// token_key when set, otherwise GOOGLE_API_KEY or GEMINI_API_KEY.
func directAPIKey(ctx context.Context, cfg *latest.ModelConfig, env environment.Provider) (string, error) {
	if cfg.TokenKey != "" {
		for _, key := range catalog.TokenKeys(cfg.Provider, cfg.TokenKey) {
			if apiKey, _ := env.Get(ctx, key); apiKey != "" {
				return apiKey, nil
			}
		}
		return "", fmt.Errorf("%s environment variable is required", strings.Join(catalog.TokenKeys(cfg.Provider, cfg.TokenKey), " or "))
	}
	var apiKey string
	if value, exist := env.Get(ctx, "GEMINI_API_KEY"); exist {
		apiKey = value
	}
	if value, exist := env.Get(ctx, "GOOGLE_API_KEY"); exist {
		apiKey = value
	}
	if apiKey == "" {
		return "", errors.New("GOOGLE_API_KEY or GEMINI_API_KEY environment variable is required")
	}
	return apiKey, nil
}

// CreateChatCompletionStream creates a streaming chat completion request.
func (c *Client) CreateChatCompletionStream(
	ctx context.Context,
	messages []chat.Message,
	requestTools []tools.Tool,
) (chat.MessageStream, error) {
	if len(messages) == 0 {
		return nil, errors.New("at least one message is required")
	}

	req, err := c.buildChatRequest(ctx, messages, requestTools)
	if err != nil {
		return nil, err
	}
	slog.DebugContext(ctx, "Gemini request shape", newRequestShape(c, req).LogAttrs()...)

	client, err := c.clientFn(ctx)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to create Gemini client", "error", err)
		return nil, err
	}

	open := func(ctx context.Context) (*eventStream, error) {
		res, err := c.createInteraction(ctx, client, req.body, operations.WithAcceptHeaderOverride(operations.AcceptHeaderEnumTextEventStream))
		if err != nil {
			return nil, err
		}
		if res.InteractionSSEStreamEvent == nil {
			return nil, errors.New("gemini: expected an event stream response")
		}
		return res.InteractionSSEStreamEvent, nil
	}
	return newStreamAdapter(ctx, open, c.ModelConfig.Model, c.TrackUsageEnabled()), nil
}

// createInteraction sends one request. SDK retries are disabled: the runtime
// owns retries and fallbacks.
func (c *Client) createInteraction(ctx context.Context, client *genai.Client, body interactions.CreateModelInteraction, opts ...operations.Option) (*operations.CreateInteractionResponse, error) {
	request := operations.CreateInteractionRequest{Body: operations.NewCreateInteractionRequestBody(body)}
	opts = append(opts, operations.WithRetries(retry.Config{Strategy: "none"}))
	return client.Interactions.Create(ctx, request, opts...)
}

// rerankSchema makes Gemini return one relevance score per document.
var rerankSchema = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"scores": map[string]any{
			"type":  "array",
			"items": map[string]any{"type": "number"},
		},
	},
	"required": []string{"scores"},
}

// Rerank scores documents by relevance to the query using structured output.
// It returns relevance scores in the same order as input documents.
func (c *Client) Rerank(ctx context.Context, query string, documents []types.Document, criteria string) ([]float64, error) {
	const logPrefix = "Gemini reranking request"

	if len(documents) == 0 {
		slog.DebugContext(ctx, logPrefix, "model", c.ModelConfig.Model, "num_documents", 0)
		return []float64{}, nil
	}

	slog.DebugContext(ctx, logPrefix,
		"model", c.ModelConfig.Model,
		"query_length", len(query),
		"num_documents", len(documents),
		"has_criteria", criteria != "")

	client, err := c.clientFn(ctx)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to create Gemini client for reranking", "error", err)
		return nil, err
	}

	res, err := c.createInteraction(ctx, client, c.buildRerankRequest(ctx, query, documents, criteria))
	if err != nil {
		slog.ErrorContext(ctx, "Gemini rerank request failed", "error", err)
		return nil, fmt.Errorf("gemini rerank request failed: %w", wrapGeminiError(err))
	}

	interaction := res.Interaction
	if interaction == nil {
		return nil, errors.New("gemini rerank response is empty")
	}
	if interaction.Status != interactions.InteractionStatusCompleted {
		return nil, interactionError(interaction.Status, "")
	}
	if interaction.OutputText == nil || *interaction.OutputText == "" {
		return nil, errors.New("no text output found in Gemini response for structured JSON")
	}

	scores, err := parseRerankScoresStrict(*interaction.OutputText, len(documents))
	if err != nil {
		slog.ErrorContext(ctx, "Failed to parse Gemini rerank scores", "error", err)
		return nil, err
	}

	slog.DebugContext(ctx, "Gemini reranking complete",
		"model", c.ModelConfig.Model,
		"num_scores", len(scores))

	return scores, nil
}

func (c *Client) buildRerankRequest(ctx context.Context, query string, documents []types.Document, criteria string) interactions.CreateModelInteraction {
	jsonFormatInstruction := `Return a JSON object with a "scores" array containing one number per document, in order.`
	conv := conversation{
		systemInstruction: prompts.BuildRerankSystemPrompt(documents, criteria, c.ModelConfig.ProviderOpts, jsonFormatInstruction),
		steps: []interactions.Step{interactions.NewStep(interactions.UserInputStep{
			Content: []interactions.Content{textContent(prompts.BuildRerankDocumentsPrompt(query, documents))},
		})},
	}

	config := c.generationConfig(ctx)
	if c.supportsThinking(ctx) {
		c.applyLowestThinking(config)
	}

	body := c.newInteraction(conv, config)
	body.ResponseFormat = new(interactions.NewCreateModelInteractionResponseFormat([]interactions.ResponseFormat{jsonResponseFormat(rerankSchema)}))
	return body
}

// parseRerankScoresStrict parses a JSON payload of the form {"scores":[...]}
// and validates length. Structured output guarantees valid JSON, so there is
// no fallback parsing.
func parseRerankScoresStrict(raw string, expected int) ([]float64, error) {
	type rerankResponse struct {
		Scores []float64 `json:"scores"`
	}

	var rr rerankResponse
	if err := json.Unmarshal([]byte(strings.TrimSpace(raw)), &rr); err != nil {
		return nil, fmt.Errorf("failed to parse rerank JSON: %w", err)
	}

	if len(rr.Scores) != expected {
		return nil, fmt.Errorf("expected %d scores, got %d", expected, len(rr.Scores))
	}

	return rr.Scores, nil
}

func providerOption(cfg *latest.ModelConfig, name string) string {
	v := cfg.ProviderOpts[name]
	if v, ok := v.(string); ok {
		return v
	}
	return ""
}
