package dmr

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"
	"github.com/openai/openai-go/v3/shared"

	"github.com/docker/docker-agent/pkg/attachment"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/httpclient"
	"github.com/docker/docker-agent/pkg/model/provider/base"
	"github.com/docker/docker-agent/pkg/model/provider/catalog"
	"github.com/docker/docker-agent/pkg/model/provider/dmr/dmrmodels"
	"github.com/docker/docker-agent/pkg/model/provider/oaistream"
	"github.com/docker/docker-agent/pkg/model/provider/options"
	"github.com/docker/docker-agent/pkg/model/provider/providerutil"
	"github.com/docker/docker-agent/pkg/modelinfo"
	"github.com/docker/docker-agent/pkg/tools"
)

const (
	// configureTimeout is the timeout for the model configure HTTP request.
	// This is kept short to avoid stalling client creation.
	configureTimeout = 10 * time.Second
)

// ErrNotInstalled is returned when Docker Model Runner is not installed.
// It aliases [dmrmodels.ErrNotInstalled] so both packages' callers can
// match it with errors.Is.
var ErrNotInstalled = dmrmodels.ErrNotInstalled

// ErrEffortOverrideUnsupported is returned when --effort is used with a local
// DMR engine whose reasoning budget is configured model-wide (e.g. llama.cpp).
var ErrEffortOverrideUnsupported = errors.New("--effort is not supported for local DMR models with model-wide reasoning budgets")

// Client represents an DMR client wrapper
// It implements the provider.Provider interface
type Client struct {
	base.Config

	client     openai.Client
	httpClient *http.Client
	// engine is empty in gateway mode: engine-gated request shaping stays on defaults.
	engine string

	// attachmentCaps records the document MIME types this DMR-hosted model is
	// declared to accept natively, parsed from provider_opts.supports_images /
	// supports_pdf. models.dev has no "dmr" provider, so capabilities cannot be
	// detected there and must be declared explicitly; the zero value is
	// text-only, matching the previous conservative behavior.
	attachmentCaps modelinfo.ModelCapabilities
}

// NewClient creates a new DMR client from the provided configuration
func NewClient(ctx context.Context, cfg *latest.ModelConfig, opts ...options.Opt) (*Client, error) {
	if cfg == nil {
		slog.ErrorContext(ctx, "DMR client creation failed", "error", "model configuration is required")
		return nil, errors.New("model configuration is required")
	}

	if cfg.Provider != "dmr" {
		slog.ErrorContext(ctx, "DMR client creation failed", "error", "model type must be 'dmr'", "actual_type", cfg.Provider)
		return nil, errors.New("model type must be 'dmr'")
	}

	globalOptions := options.Apply(opts...)

	var endpoint, engine, baseURL string
	var httpClient *http.Client
	verifyViaAPI := false
	gateway := globalOptions.Gateway()
	if gateway != "" {
		// Skip local discovery: the gateway may be the only reachable path
		// (e.g. inside a sandbox).
		u, err := url.Parse(gateway)
		if err != nil {
			return nil, fmt.Errorf("invalid models gateway URL: %w", err)
		}
		baseURL = fmt.Sprintf("%s://%s%s/v1/", u.Scheme, u.Host, strings.TrimSuffix(u.Path, "/"))
		httpClient = httpclient.NewHTTPClient(ctx, base.GatewayHTTPOptions(u, dmrmodels.DefaultHostURL(), cfg, &globalOptions)...)
	} else {
		// Skip docker model status query when BaseURL is explicitly provided
		// or MODEL_RUNNER_HOST selects the endpoint. This avoids unnecessary
		// exec calls and speeds up tests/CI scenarios.
		if catalog.IsDefaultEndpoint(cfg.Provider, cfg.BaseURL) {
			if globalOptions.DisableAutoPull() {
				// Never download: verify availability through the read-only API below.
				verifyViaAPI = true
			}
			if os.Getenv("MODEL_RUNNER_HOST") == "" {
				var err error
				endpoint, engine, err = dmrmodels.DockerModelEndpointAndEngine(ctx)
				switch {
				case err == nil:
					if err := checkLocalEffortOverride(gateway, engine, cfg.Model, &globalOptions); err != nil {
						return nil, err
					}
					if !globalOptions.DisableAutoPull() {
						if err := pullDockerModelIfNeeded(ctx, cfg.Model); err != nil {
							slog.DebugContext(ctx, "docker model pull failed", "error", err)
							return nil, err
						}
					}
				case dmrmodels.IsNotInstalledError(err):
					slog.DebugContext(ctx, "docker model status query failed", "error", err)
					return nil, ErrNotInstalled
				case dmrmodels.HasDockerConnection(ctx):
					return nil, err
				default:
					// The `docker model` CLI is unusable (broken plugin, docker not on
					// PATH, ...) but the DMR endpoint may still be up: check model
					// availability through the HTTP API below so a missing model fails
					// here instead of as a raw HTTP 404 at message time.
					slog.ErrorContext(ctx, "docker model status query failed", "error", err)
					verifyViaAPI = true
				}
			}
		}

		baseURL, httpClient = dmrmodels.ResolveBaseURL(ctx, cfg, endpoint)
	}

	if err := checkLocalEffortOverride(gateway, engine, cfg.Model, &globalOptions); err != nil {
		return nil, err
	}

	// Ensure we always have a non-nil HTTP client for both OpenAI adapter and direct HTTP calls (rerank).
	if httpClient == nil {
		httpClient = &http.Client{} //rubocop:disable Lint/HTTPClientTransport // DMR local service; default transport is appropriate
	}
	// Check availability before installing the inference transport wrapper so
	// setup preflight cannot be rejected by an inference-only wrapper.
	if verifyViaAPI {
		if err := checkModelAvailable(ctx, httpClient, baseURL, cfg.Model); err != nil {
			return nil, err
		}
	}
	// A custom transport (e.g. the Docker Unix socket) must also be used by
	// the OpenAI adapter, not just the direct HTTP calls. Applying the wrapper
	// here also covers direct mode, where DMR builds its own client.
	globalOptions.WrapTransport(ctx, httpClient)
	clientOptions := []option.RequestOption{option.WithHTTPClient(httpClient)}

	clientOptions = append(clientOptions, option.WithBaseURL(baseURL), option.WithAPIKey("")) // DMR doesn't need auth

	parsed, err := parseDMRProviderOpts(engine, cfg)
	if err != nil {
		slog.ErrorContext(ctx, "DMR provider_opts invalid", "error", err, "model", cfg.Model)
		return nil, err
	}
	backendCfg := buildConfigureBackendConfig(parsed.contextSize, parsed.runtimeFlags, parsed.specOpts, parsed.llamaCpp, parsed.vllm, parsed.keepAlive)
	slog.DebugContext(ctx, "DMR provider_opts parsed",
		"model", cfg.Model,
		"engine", engine,
		"context_size", derefInt64(parsed.contextSize),
		"runtime_flags", parsed.runtimeFlags,
		"raw_runtime_flags", parsed.rawRuntimeFlags,
		"mode", derefString(parsed.mode),
		"keep_alive", derefString(parsed.keepAlive),
		"speculative_opts", parsed.specOpts,
		"llamacpp", parsed.llamaCpp,
		"vllm", parsed.vllm,
	)
	// Skip model configuration for title-generation and compaction clones to
	// avoid reconfiguring the model with different settings (e.g., smaller
	// max_tokens) that would affect the main agent. It is local-only, so
	// gateway mode skips it too.
	if gateway == "" && !globalOptions.GeneratingTitle() && !globalOptions.Compacting() {
		if err := configureModel(ctx, httpClient, baseURL, cfg.Model, backendCfg, parsed.mode, parsed.rawRuntimeFlags); err != nil {
			slog.DebugContext(ctx, "model configure via API skipped or failed", "error", err)
		}
	}

	slog.DebugContext(ctx, "DMR client created successfully", "model", cfg.Model, "base_url", baseURL)

	return &Client{
		Config: base.Config{
			ModelConfig:  *cfg,
			ModelOptions: globalOptions,
			BaseURL:      baseURL,
		},
		client:         openai.NewClient(clientOptions...),
		httpClient:     httpClient,
		engine:         engine,
		attachmentCaps: modelinfo.CapsWith(parsed.supportsImages, parsed.supportsPDF, false, false),
	}, nil
}

func checkLocalEffortOverride(gateway, engine, model string, globalOptions *options.ModelOptions) error {
	if gateway == "" && !globalOptions.GeneratingTitle() && !globalOptions.Compacting() &&
		options.EffortOverride(globalOptions) != "" && (engine == "" || engine == engineLlamaCpp) {
		return fmt.Errorf("%w: model %q on %s", ErrEffortOverrideUnsupported, model, cmp.Or(engine, engineLlamaCpp))
	}
	return nil
}

// convertMessages converts chat messages to OpenAI format and merges consecutive
// system/user messages, which is needed by some local models run by DMR.
//
// Attachment capabilities are injected explicitly from provider_opts rather than
// resolved from models.dev: DMR is not a models.dev provider, so a store lookup
// would always miss and silently drop image/PDF attachments.
func (c *Client) convertMessages(ctx context.Context, messages []chat.Message) []openai.ChatCompletionMessageParamUnion {
	// Attachment capabilities default to those declared in provider_opts; an
	// explicit config capabilities override, when present, takes precedence
	// (issue #2741).
	caps := c.attachmentCaps
	if override := c.CapsOverride(); override != nil {
		caps = modelinfo.CapsWith(override.Image, override.PDF, override.Audio, override.Video)
	}
	// Chat Completions reasoning replay defaults on;
	// provider_opts.replay_reasoning: false opts out.
	if !oaistream.ReplayReasoning(c.ModelConfig.ProviderOpts) {
		messages = oaistream.WithoutReplayedReasoning(messages)
	}
	openaiMessages := oaistream.ConvertMessagesWithCaps(ctx, messages, caps)
	return oaistream.MergeConsecutiveMessages(openaiMessages)
}

// CreateChatCompletionStream creates a streaming chat completion request
// It returns a stream that can be iterated over to get completion chunks
func (c *Client) CreateChatCompletionStream(ctx context.Context, messages []chat.Message, requestTools []tools.Tool) (chat.MessageStream, error) {
	slog.DebugContext(ctx, "Creating DMR chat completion stream",
		"model", c.ModelConfig.Model,
		"message_count", len(messages),
		"tool_count", len(requestTools),
		"base_url", c.BaseURL,
	)

	if len(messages) == 0 {
		slog.ErrorContext(ctx, "DMR stream creation failed", "error", "at least one message is required")
		return nil, errors.New("at least one message is required")
	}

	trackUsage := c.TrackUsageEnabled()

	params := openai.ChatCompletionNewParams{
		Model:    c.ModelConfig.Model,
		Messages: c.convertMessages(ctx, messages),
		StreamOptions: openai.ChatCompletionStreamOptionsParam{
			IncludeUsage: openai.Bool(trackUsage),
		},
	}

	if c.ModelConfig.Temperature != nil {
		params.Temperature = openai.Float(*c.ModelConfig.Temperature)
	}
	if c.ModelConfig.TopP != nil {
		params.TopP = openai.Float(*c.ModelConfig.TopP)
	}
	if c.ModelConfig.FrequencyPenalty != nil {
		params.FrequencyPenalty = openai.Float(*c.ModelConfig.FrequencyPenalty)
	}
	if c.ModelConfig.PresencePenalty != nil {
		params.PresencePenalty = openai.Float(*c.ModelConfig.PresencePenalty)
	}

	if c.ModelConfig.MaxTokens != nil {
		params.MaxTokens = openai.Int(*c.ModelConfig.MaxTokens)
		slog.DebugContext(ctx, "DMR request configured with max tokens", "max_tokens", *c.ModelConfig.MaxTokens)
	}

	if len(requestTools) > 0 {
		slog.DebugContext(ctx, "Adding tools to DMR request", "tool_count", len(requestTools))
		toolsParam := make([]openai.ChatCompletionToolUnionParam, len(requestTools))
		for i, tool := range requestTools {
			parameters, err := ConvertParametersToSchema(tool.Parameters)
			if err != nil {
				slog.ErrorContext(ctx, "Failed to convert tool parameters to DMR schema", "error", err, "tool", tool.Name)
				return nil, fmt.Errorf("failed to convert tool parameters to DMR schema for tool %s: %w", tool.Name, err)
			}

			paramsMap, ok := parameters.(map[string]any)
			if !ok {
				slog.ErrorContext(ctx, "Converted parameters is not a map", "tool", tool.Name)
				return nil, fmt.Errorf("converted parameters is not a map for tool %s", tool.Name)
			}

			// DMR requires the `description` key to be present; ensure a non-empty value
			// NOTE(krissetto): workaround, remove when fixed upstream, this shouldn't be necessary
			toolsParam[i] = openai.ChatCompletionFunctionTool(shared.FunctionDefinitionParam{
				Name:        tool.Name,
				Description: openai.String(cmp.Or(tool.Description, "Function "+tool.Name)),
				Parameters:  paramsMap,
			})
		}
		params.Tools = toolsParam

		// Only set ParallelToolCalls when tools are present; matches OpenAI provider behavior.
		if c.ModelConfig.ParallelToolCalls != nil {
			params.ParallelToolCalls = openai.Bool(*c.ModelConfig.ParallelToolCalls)
		}
	}

	// Collect per-request extra JSON fields. SetExtraFields replaces the map
	// wholesale, so merge all contributors before a single Set call.
	extraFields := map[string]any{}

	// NoThinking: disable reasoning at the chat-template level. llama.cpp and
	// vLLM both honor chat_template_kwargs.enable_thinking=false for Qwen3 /
	// Hermes / DeepSeek-R1 style templates; other engines ignore unknown keys.
	//
	// When the caller has also set a small MaxTokens (e.g. session title
	// generation sets max_tokens=20), raise it to noThinkingMinOutputTokens
	// so any residual reasoning tokens the engine/template still emits can't
	// starve the visible output. The nil-guard is intentional: if MaxTokens
	// is unset the caller has imposed no cap, so there is nothing to floor
	// and we leave max_tokens off the request (letting the engine use its
	// own output budget). Mirrors the OpenAI provider (see
	// pkg/model/provider/openai/client.go).
	if c.ModelOptions.NoThinking() {
		extraFields["chat_template_kwargs"] = map[string]any{"enable_thinking": false}
		if c.ModelConfig.MaxTokens != nil && *c.ModelConfig.MaxTokens < noThinkingMinOutputTokens {
			params.MaxTokens = openai.Int(noThinkingMinOutputTokens)
			slog.DebugContext(ctx, "DMR NoThinking: bumped max_tokens floor",
				"from", *c.ModelConfig.MaxTokens, "to", noThinkingMinOutputTokens)
		}
	}

	// vLLM-specific per-request fields (e.g. thinking_token_budget).
	if c.engine == engineVLLM {
		if fields := buildVLLMRequestFields(&c.ModelConfig); fields != nil {
			maps.Copy(extraFields, fields)
		}
	}

	if err := providerutil.MergeExtraBody(extraFields, c.ModelConfig.ProviderOpts); err != nil {
		return nil, err
	}
	if len(extraFields) > 0 {
		params.SetExtraFields(extraFields)
		slog.DebugContext(ctx, "DMR extra request fields applied", "fields", extraFields)
	}

	if slog.Default().Enabled(ctx, slog.LevelDebug) {
		if requestJSON, err := json.Marshal(params); err == nil {
			slog.DebugContext(ctx, "DMR chat completion request", "request", string(attachment.RedactRequest(ctx, requestJSON, messages)))
		} else {
			slog.ErrorContext(ctx, "Failed to marshal DMR request to JSON", "error", err)
		}
	}

	if structuredOutput := c.ModelOptions.StructuredOutput(); structuredOutput != nil {
		slog.DebugContext(ctx, "Adding structured output to DMR request", "name", structuredOutput.Name, "strict", structuredOutput.Strict)

		params.ResponseFormat.OfJSONSchema = &openai.ResponseFormatJSONSchemaParam{
			JSONSchema: openai.ResponseFormatJSONSchemaJSONSchemaParam{
				Name:        structuredOutput.Name,
				Description: openai.String(structuredOutput.Description),
				Schema:      jsonSchema(structuredOutput.Schema),
				Strict:      openai.Bool(structuredOutput.Strict),
			},
		}
	}

	var requestOpts []option.RequestOption
	if c.ModelOptions.GeneratingTitle() {
		// Disable SDK retries so one-shot title generation stays within its call budget.
		requestOpts = append(requestOpts, option.WithMaxRetries(0))
	}
	stream := c.client.Chat.Completions.NewStreaming(ctx, params, requestOpts...)

	slog.DebugContext(ctx, "DMR chat completion stream created successfully", "model", c.ModelConfig.Model, "base_url", c.BaseURL)
	return oaistream.NewStreamAdapter(stream, trackUsage), nil
}

// jsonSchema is a helper type that implements json.Marshaler for map[string]any
// This allows us to pass schema maps to the OpenAI library which expects json.Marshaler
type jsonSchema map[string]any

func (j jsonSchema) MarshalJSON() ([]byte, error) {
	return json.Marshal(map[string]any(j))
}
