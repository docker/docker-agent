package options

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"

	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/model/provider/internal/deepcopy"
	"github.com/docker/docker-agent/pkg/modelsdev"
)

// TokenSource returns the bearer token for each provider request.
type TokenSource func(context.Context) (string, error)

type ModelOptions struct {
	gateway              string
	gatewaySet           bool
	structuredOutputSet  bool
	encryptedConfig      string
	structuredOutput     *latest.StructuredOutput
	generatingTitle      bool
	compacting           bool
	textOnly             bool
	noThinking           bool
	auxiliaryNoThinking  bool
	effortOverride       effortOverrideField
	disableAutoPull      bool
	maxTokens            int64
	maxTokensInheritable bool
	providers            map[string]latest.ProviderConfig
	modelsDevStore       *modelsdev.Store
	transportWrapper     func(http.RoundTripper) http.RoundTripper
	tokenSource          TokenSource
	openAIVendor         bool
	deferChatGPTAuth     bool
}

func (c *ModelOptions) DeferChatGPTAuth() bool { return c.deferChatGPTAuth }

// WithDeferredChatGPTAuth lets interactive clients construct models before the
// user signs in. Requests still require a usable ChatGPT credential.
func WithDeferredChatGPTAuth() Opt {
	return func(cfg *ModelOptions) {
		cfg.deferChatGPTAuth = true
	}
}

func (c *ModelOptions) Gateway() string {
	return c.gateway
}

// EncryptedConfig returns the opaque encrypted agent YAML to forward to a
// trusted Docker models gateway, or "" when none was set.
func (c *ModelOptions) EncryptedConfig() string {
	return c.encryptedConfig
}

func (c *ModelOptions) StructuredOutput() *latest.StructuredOutput {
	return c.structuredOutput
}

func (c *ModelOptions) GeneratingTitle() bool {
	return c.generatingTitle
}

func (c *ModelOptions) TextOnly() bool { return c.textOnly }

// WithTextOnly requests a text-only response, suppressing provider-side
// image-output modalities for one-shot auxiliary requests (e.g. /btw) that
// have no use for generated media.
func WithTextOnly() Opt {
	return func(cfg *ModelOptions) { cfg.textOnly = true }
}

func (c *ModelOptions) Compacting() bool {
	return c.compacting
}

func (c *ModelOptions) MaxTokens() int64 {
	return c.maxTokens
}

// MaxTokensInheritable reports whether an auxiliary cap applies to routed children.
func (c *ModelOptions) MaxTokensInheritable() bool {
	return c.maxTokensInheritable
}

func (c *ModelOptions) NoThinking() bool {
	return c.noThinking
}

// AuxiliaryNoThinking reports whether a clone turned thinking off for a
// one-shot request, unlike a configured thinking_budget none.
func (c *ModelOptions) AuxiliaryNoThinking() bool {
	return c.auxiliaryNoThinking
}

// DisableAutoPull reports whether providers must not download missing models
// during client construction. DMR honors it by checking availability through
// the read-only models API instead of running `docker model pull`.
func (c *ModelOptions) DisableAutoPull() bool {
	return c.disableAutoPull
}

func (c *ModelOptions) Providers() map[string]latest.ProviderConfig {
	return c.providers
}

func (c *ModelOptions) ModelsDevStore() *modelsdev.Store {
	return c.modelsDevStore
}

// OpenAIVendor reports whether the model this ModelOptions was built for is a
// genuine OpenAI vendor endpoint (as opposed to a third-party provider that
// merely speaks the OpenAI-compatible wire protocol, e.g. xai/mistral). It is
// set exclusively by [WithOpenAIVendor], which pkg/model/provider's factory
// calls after applyProviderDefaults has resolved custom providers and
// built-in aliases — never by user-controllable config (YAML/provider_opts
// cannot reach this field). The OpenAI client trusts it for gating
// OpenAI-only wire behavior (e.g. gpt-5.6's real "none" reasoning effort)
// that must not leak onto an OpenAI-compatible alias for a different vendor.
func (c *ModelOptions) OpenAIVendor() bool {
	return c.openAIVendor
}

func (c *ModelOptions) TokenSource() TokenSource {
	return c.tokenSource
}

// TransportWrapper returns the HTTP transport wrapper function registered via
// WithHTTPTransportWrapper, or nil if none was set.
func (c *ModelOptions) TransportWrapper() func(http.RoundTripper) http.RoundTripper {
	return c.transportWrapper
}

// WrapTransport applies the registered transport wrapper (if any) to client's
// transport in place. A wrapper that returns nil is treated as a no-op and the
// original transport is kept (with a warning). No-op when client is nil or no
// wrapper is registered.
func (c *ModelOptions) WrapTransport(ctx context.Context, client *http.Client) {
	w := c.transportWrapper
	if w == nil || client == nil {
		return
	}
	base := client.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	if wrapped := w(base); wrapped != nil {
		client.Transport = wrapped
	} else {
		slog.WarnContext(ctx, "HTTP transport wrapper returned nil; using original transport")
	}
}

type Opt func(*ModelOptions)

// Apply builds a ModelOptions from a list of Opts, skipping nil entries.
// It centralises the accumulation loop that every provider constructor
// otherwise repeats.
func Apply(opts ...Opt) ModelOptions {
	var m ModelOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&m)
		}
	}
	return m
}

// ForEvaluator applies connection overrides and the evaluator's explicit bypass.
func ForEvaluator(cfg latest.EvaluatorConfig, opts ...Opt) ModelOptions {
	m := Apply(opts...)
	if cfg.BypassModelsGateway {
		WithGateway("")(&m)
	}
	return m
}

func WithGateway(gateway string) Opt {
	return func(cfg *ModelOptions) {
		cfg.gateway = gateway
		cfg.gatewaySet = true
	}
}

// WithEncryptedConfig records the opaque encrypted agent YAML to forward to a
// trusted Docker models gateway. An empty value is a no-op.
func WithEncryptedConfig(encryptedConfig string) Opt {
	return func(cfg *ModelOptions) {
		cfg.encryptedConfig = encryptedConfig
	}
}

// WithStructuredOutput sets the native structured-output configuration
// forwarded to providers. Tool-mode structured output
// (structured_output.mode: tool) is enforced by the runtime through an
// internal tool, so it is deliberately dropped here: no provider must
// constrain the response natively in that mode.
func WithStructuredOutput(structuredOutput *latest.StructuredOutput) Opt {
	return func(cfg *ModelOptions) {
		cfg.structuredOutputSet = true
		if structuredOutput == nil || structuredOutput.ToolMode() {
			cfg.structuredOutput = nil
			return
		}
		cfg.structuredOutput = structuredOutput
	}
}

func WithGeneratingTitle() Opt {
	return func(cfg *ModelOptions) {
		cfg.generatingTitle = true
	}
}

func WithCompacting() Opt {
	return func(cfg *ModelOptions) {
		cfg.compacting = true
	}
}

func WithMaxTokens(maxTokens int64) Opt {
	return func(cfg *ModelOptions) {
		cfg.maxTokens = maxTokens
		cfg.maxTokensInheritable = false
	}
}

// WithAuxiliaryMaxTokens imposes a cap on both direct and routed providers.
func WithAuxiliaryMaxTokens(maxTokens int64) Opt {
	return func(cfg *ModelOptions) {
		cfg.maxTokens = maxTokens
		cfg.maxTokensInheritable = true
	}
}

func WithNoThinking() Opt {
	return func(cfg *ModelOptions) {
		cfg.noThinking = true
	}
}

// WithAuxiliaryNoThinking turns thinking off for a clone's one-shot request.
func WithAuxiliaryNoThinking() Opt {
	return func(cfg *ModelOptions) {
		cfg.noThinking = true
		cfg.auxiliaryNoThinking = true
	}
}

// WithDisableAutoPull prevents providers from downloading missing models
// during client construction.
func WithDisableAutoPull() Opt {
	return func(cfg *ModelOptions) {
		cfg.disableAutoPull = true
	}
}

func WithProviders(providers map[string]latest.ProviderConfig) Opt {
	return func(cfg *ModelOptions) {
		cfg.providers = providers
	}
}

func WithModelsDevStore(store *modelsdev.Store) Opt {
	return func(cfg *ModelOptions) {
		cfg.modelsDevStore = store
	}
}

// WithOpenAIVendor records the trusted, internally-resolved "genuine OpenAI
// vendor" bit (see [ModelOptions.OpenAIVendor]). It is meant to be called
// exactly once, by pkg/model/provider's Registry after applyProviderDefaults
// has resolved custom providers and built-in aliases — not from user config,
// since no YAML/provider_opts key can invoke a Go option constructor.
func WithOpenAIVendor(v bool) Opt {
	return func(cfg *ModelOptions) {
		cfg.openAIVendor = v
	}
}

// WithTokenSource configures request-time bearer-token resolution. OpenAI
// direct clients use it before token_key; Gemini Vertex clients use it instead
// of ADC. Gateway and ChatGPT auth stay separate.
func WithTokenSource(source TokenSource) Opt {
	return func(cfg *ModelOptions) {
		cfg.tokenSource = source
	}
}

// WithHTTPTransportWrapper registers a function that wraps the HTTP transport
// used by provider clients (Anthropic, OpenAI, and Gemini). The function receives the transport that docker-agent built
// (including OTel instrumentation, SSE decompression fix, and Desktop proxy
// support) and must return a new RoundTripper that delegates to it. The wrapper
// is applied in both direct mode and gateway/proxy mode.
//
// Call-frequency note: in direct mode the wrapper is invoked once at client
// construction time; in gateway mode it is invoked on every LLM request
// (because gateway clients are rebuilt on each call to refresh short-lived
// auth tokens). Wrappers with per-call side effects (metrics, token rotation)
// will therefore be called more frequently in gateway mode.
//
// Limitations:
//   - OpenAI clients configured with transport=websocket bypass the HTTP
//     transport layer entirely; the wrapper is not applied in that mode.
//   - Gemini clients using the Vertex AI backend (project/location config or
//     GOOGLE_GENAI_USE_VERTEXAI) use ADC unless WithTokenSource is supplied.
//     With a token source the wrapper applies; otherwise setting a wrapper
//     selects the Gemini API backend instead.
//
// The wrapper function must return a non-nil RoundTripper; returning nil is a
// no-op (a warning is logged and the original transport is kept).
//
// Example — inject a bearer token on every outbound LLM request:
//
//	options.WithHTTPTransportWrapper(func(base http.RoundTripper) http.RoundTripper {
//	    return &bearerTransport{token: myToken, base: base}
//	})
func WithHTTPTransportWrapper(fn func(base http.RoundTripper) http.RoundTripper) Opt {
	return func(cfg *ModelOptions) {
		cfg.transportWrapper = fn
	}
}

// FromModelOptions converts a concrete ModelOptions value into a slice of
// Opt configuration functions. Later Opts override earlier ones when applied.
func FromModelOptions(m ModelOptions) []Opt {
	var out []Opt
	if m.gatewaySet {
		out = append(out, WithGateway(m.gateway))
	}
	if m.encryptedConfig != "" {
		out = append(out, WithEncryptedConfig(m.encryptedConfig))
	}
	if m.structuredOutputSet {
		out = append(out, WithStructuredOutput(m.structuredOutput))
	}
	if m.generatingTitle {
		out = append(out, WithGeneratingTitle())
	}
	if m.textOnly {
		out = append(out, WithTextOnly())
	}
	if m.compacting {
		out = append(out, WithCompacting())
	}
	if m.noThinking {
		if m.auxiliaryNoThinking {
			out = append(out, WithAuxiliaryNoThinking())
		} else {
			out = append(out, WithNoThinking())
		}
	}
	if EffortOverrideEnabled {
		out = appendEffortOverrideOption(out, m)
	}
	if m.disableAutoPull {
		out = append(out, WithDisableAutoPull())
	}
	if m.maxTokens != 0 {
		if m.maxTokensInheritable {
			out = append(out, WithAuxiliaryMaxTokens(m.maxTokens))
		} else {
			out = append(out, WithMaxTokens(m.maxTokens))
		}
	}
	if len(m.providers) > 0 {
		out = append(out, WithProviders(m.providers))
	}
	if m.modelsDevStore != nil {
		out = append(out, WithModelsDevStore(m.modelsDevStore))
	}
	if m.transportWrapper != nil {
		out = append(out, WithHTTPTransportWrapper(m.transportWrapper))
	}
	if m.tokenSource != nil {
		out = append(out, WithTokenSource(m.tokenSource))
	}
	if m.deferChatGPTAuth {
		out = append(out, WithDeferredChatGPTAuth())
	}
	if m.openAIVendor {
		out = append(out, WithOpenAIVendor(true))
	}
	return out
}

// Clone copies mutable option state while preserving shared services and callbacks.
func (c *ModelOptions) Clone() (ModelOptions, error) {
	cloned := *c
	var err error
	cloned.structuredOutput, err = deepcopy.Value(c.structuredOutput)
	if err != nil {
		return ModelOptions{}, fmt.Errorf("copying structured_output: %w", err)
	}
	cloned.providers, err = deepcopy.Value(c.providers)
	if err != nil {
		return ModelOptions{}, fmt.Errorf("copying providers: %w", err)
	}
	return cloned, nil
}
