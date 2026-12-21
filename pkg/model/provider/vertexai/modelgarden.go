// Package vertexai provides support for non-Gemini models hosted on
// Google Cloud's Vertex AI Model Garden.
//
// Vertex AI Model Garden hosts models from various publishers (Anthropic,
// Meta, Mistral, etc.) and exposes them through two different APIs:
//
//   - Anthropic Claude models: the Anthropic-native `:rawPredict` /
//     `:streamRawPredict` endpoints. Claude models do not support the
//     OpenAI-compatible path.
//   - Other publishers: Vertex AI's OpenAI-compatible `/chat/completions`
//     endpoint.
//
// Authentication uses Google Cloud Application Default Credentials, or the
// token source given to NewClientWithTokenSource.
//
// Usage in agent config:
//
//	models:
//	  claude-on-vertex:
//	    provider: google
//	    model: claude-sonnet-4-20250514
//	    provider_opts:
//	      project: my-gcp-project
//	      location: us-east5
//	      publisher: anthropic
package vertexai

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"regexp"
	"strings"

	"golang.org/x/oauth2/google"

	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/environment"
	"github.com/docker/docker-agent/pkg/model/provider/anthropic/vertex"
	"github.com/docker/docker-agent/pkg/model/provider/contracts"
	"github.com/docker/docker-agent/pkg/model/provider/internal/deepcopy"
	"github.com/docker/docker-agent/pkg/model/provider/openai"
	"github.com/docker/docker-agent/pkg/model/provider/options"
	"github.com/docker/docker-agent/pkg/modelinfo"
)

// cloudPlatformScope is the OAuth2 scope required for Vertex AI API access.
const cloudPlatformScope = "https://www.googleapis.com/auth/cloud-platform"

// validGCPIdentifier matches GCP project IDs and location names.
// Project IDs: 6-30 chars, lowercase letters, digits, hyphens.
// Locations: lowercase letters, digits, hyphens (e.g. us-central1).
var validGCPIdentifier = regexp.MustCompile(`^[a-z][a-z0-9-]{1,29}$`)

// Client is the canonical provider contract returned by NewClient. Both
// anthropic.Client and openai.Client satisfy it.
type Client = contracts.Provider

// IsModelGardenConfig returns true when the ModelConfig describes a
// non-Gemini model on Vertex AI (i.e. the "publisher" provider_opt is set
// to something other than "google").
func IsModelGardenConfig(cfg *latest.ModelConfig) bool {
	p := publisher(cfg)
	return p != "" && !strings.EqualFold(p, "google")
}

// NewClient creates a client for a non-Gemini model on Vertex AI Model Garden,
// choosing the right endpoint based on the publisher:
//
//   - publisher: anthropic → Anthropic-native `:streamRawPredict` endpoint.
//   - other publishers → Vertex AI's OpenAI-compatible `/chat/completions`.
//
// The underlying client is constructed with a Provider field rewritten so
// that downstream capability lookups against models.dev resolve correctly.
// Without this rewrite, attachments and other capability-gated features are
// silently dropped because `<provider>/<model>` IDs like
// `google/claude-sonnet-4-20250514` do not exist in the models.dev database.
// See modelsDevProvider for the exact mapping. A stored token-source option
// replaces ADC and survives reconstruction.
func NewClient(ctx context.Context, cfg *latest.ModelConfig, env environment.Provider, opts ...options.Opt) (Client, error) {
	o := options.Apply(opts...)
	opts = options.FromModelOptions(o)
	if o.TokenSource() != nil {
		return NewClientWithTokenSource(ctx, cfg, env, o.TokenSource(), opts...)
	}
	project, location, err := resolveProjectLocation(ctx, cfg, env)
	if err != nil {
		return nil, err
	}
	rewritten, err := withModelsDevProvider(cfg)
	if err != nil {
		return nil, err
	}
	var client Client
	if strings.EqualFold(publisher(cfg), "anthropic") {
		client, err = vertex.NewClient(ctx, rewritten, env, project, location, opts...)
	} else {
		client, err = newOpenAIClient(ctx, rewritten, env, project, location, opts...)
	}
	return withDispatchConfig(client, cfg, err)
}

// NewClientWithTokenSource is NewClient authenticated with source instead of
// Application Default Credentials, which are never looked up. The token is
// resolved with each request's context. The explicit source overrides any
// token-source option and is retained for subsequent clones.
func NewClientWithTokenSource(ctx context.Context, cfg *latest.ModelConfig, env environment.Provider, source options.TokenSource, opts ...options.Opt) (Client, error) {
	if source == nil {
		return nil, errors.New("token source is required")
	}
	project, location, err := resolveProjectLocation(ctx, cfg, env)
	if err != nil {
		return nil, err
	}
	opts = append(opts, options.WithTokenSource(source))
	rewritten, err := withModelsDevProvider(cfg)
	if err != nil {
		return nil, err
	}
	var client Client
	if strings.EqualFold(publisher(cfg), "anthropic") {
		client, err = vertex.NewClientWithTokenSource(ctx, rewritten, env, project, location, source, opts...)
	} else {
		client, err = newOpenAIClientWithTokenSource(ctx, rewritten, env, project, location, source, opts...)
	}
	return withDispatchConfig(client, cfg, err)
}

func withDispatchConfig(client Client, cfg *latest.ModelConfig, err error) (Client, error) {
	if err != nil {
		return nil, err
	}
	if setter, ok := client.(interface{ SetDispatchConfig(cfg *latest.ModelConfig) }); ok {
		copied, err := deepcopy.Value(cfg)
		if err != nil {
			return nil, fmt.Errorf("vertex ai: copying dispatch configuration: %w", err)
		}
		setter.SetDispatchConfig(copied)
	}
	return client, nil
}

// withModelsDevProvider returns a deep copy of cfg with its Provider field
// rewritten so that `Provider + "/" + Model` becomes a valid models.dev key.
// The original cfg is never mutated so callers — and the wider runtime —
// keep their "google" provider view.
func withModelsDevProvider(cfg *latest.ModelConfig) (*latest.ModelConfig, error) {
	out, err := deepcopy.Value(cfg)
	if err != nil {
		return nil, fmt.Errorf("vertex ai: copying model configuration: %w", err)
	}
	if p := modelsDevProvider(cfg); p != "" {
		out.Provider = p
	}
	return out, nil
}

// modelsDevProvider returns the models.dev provider key that hosts the model
// described by cfg, or "" if the publisher is unset.
//
// On Vertex AI Model Garden the model-name format depends on the publisher:
//
//   - Anthropic Claude is referenced by a bare model name (no prefix), e.g.
//     `claude-sonnet-4-20250514`. models.dev keys these under the top-level
//     `anthropic` provider.
//   - Other publishers are referenced via Vertex AI's OpenAI-compatible API
//     with a `<publisher>/<model>` prefix, e.g.
//     `meta/llama-4-maverick-17b-128e-instruct-maas`. models.dev keys these
//     under `google-vertex` with the publisher prefix kept in the model name.
//
// Returning the publisher name unchanged for non-Anthropic models would
// produce double-prefixed IDs like `meta/meta/llama-4-...` that do not exist
// in models.dev.
func modelsDevProvider(cfg *latest.ModelConfig) string {
	return modelinfo.VertexModelsDevProvider(publisher(cfg))
}

// publisher returns the provider_opts.publisher string, or "" if unset.
func publisher(cfg *latest.ModelConfig) string {
	if cfg == nil || cfg.ProviderOpts == nil {
		return ""
	}
	p, _ := cfg.ProviderOpts["publisher"].(string)
	return p
}

// resolveProjectLocation reads project and location from provider_opts, falls
// back to GOOGLE_CLOUD_PROJECT / GOOGLE_CLOUD_LOCATION, expands env var
// references, and validates the resulting values.
func resolveProjectLocation(ctx context.Context, cfg *latest.ModelConfig, env environment.Provider) (project, location string, err error) {
	if cfg == nil {
		return "", "", errors.New("model configuration is required")
	}

	project, _ = cfg.ProviderOpts["project"].(string)
	location, _ = cfg.ProviderOpts["location"].(string)

	if project, err = environment.Expand(ctx, project, env); err != nil {
		return "", "", fmt.Errorf("expanding project: %w", err)
	}
	if location, err = environment.Expand(ctx, location, env); err != nil {
		return "", "", fmt.Errorf("expanding location: %w", err)
	}

	if project == "" {
		project, _ = env.Get(ctx, "GOOGLE_CLOUD_PROJECT")
	}
	if location == "" {
		location, _ = env.Get(ctx, "GOOGLE_CLOUD_LOCATION")
	}

	if project == "" {
		return "", "", errors.New("vertex AI Model Garden requires a GCP project (set provider_opts.project or GOOGLE_CLOUD_PROJECT)")
	}
	if location == "" {
		return "", "", errors.New("vertex AI Model Garden requires a GCP location (set provider_opts.location or GOOGLE_CLOUD_LOCATION)")
	}

	// Validate to prevent URL path manipulation.
	if !validGCPIdentifier.MatchString(project) {
		return "", "", fmt.Errorf("invalid GCP project ID: %q", project)
	}
	if !validGCPIdentifier.MatchString(location) {
		return "", "", fmt.Errorf("invalid GCP location: %q", location)
	}

	return project, location, nil
}

// newOpenAIClient creates a client pointing at Vertex AI's OpenAI-compatible
// endpoint. It uses Google Application Default Credentials for authentication.
func newOpenAIClient(ctx context.Context, cfg *latest.ModelConfig, env environment.Provider, project, location string, opts ...options.Opt) (*openai.Client, error) {
	slog.DebugContext(ctx, "Creating Vertex AI Model Garden client",
		"publisher", publisher(cfg),
		"project", project,
		"location", location,
		"model", cfg.Model,
		"base_url", openAIBaseURL(project, location),
	)

	tokenSource, err := google.DefaultTokenSource(ctx, cloudPlatformScope)
	if err != nil {
		return nil, fmt.Errorf("failed to obtain GCP credentials for Vertex AI: %w (run 'gcloud auth application-default login')", err)
	}
	return newOpenAIClientWithTokenSource(ctx, cfg, env, project, location, func(context.Context) (string, error) {
		token, err := tokenSource.Token()
		if err != nil {
			return "", err
		}
		return token.AccessToken, nil
	}, opts...)
}

// openAIBaseURL is Vertex AI's OpenAI-compatible endpoint for a project.
// https://cloud.google.com/vertex-ai/generative-ai/docs/partner-models/use-partner-models#openai_sdk
func openAIBaseURL(project, location string) string {
	host := location + "-aiplatform.googleapis.com"
	switch location {
	case "global":
		host = "aiplatform.googleapis.com"
	case "us", "eu":
		host = "aiplatform." + location + ".rep.googleapis.com"
	}
	return "https://" + host + "/v1beta1/projects/" +
		url.PathEscape(project) + "/locations/" + url.PathEscape(location) + "/endpoints/openapi"
}

func newOpenAIClientWithTokenSource(ctx context.Context, cfg *latest.ModelConfig, env environment.Provider, project, location string, tokenSource options.TokenSource, opts ...options.Opt) (*openai.Client, error) {
	oaiCfg, err := deepcopy.Value(cfg)
	if err != nil {
		return nil, fmt.Errorf("vertex ai: copying OpenAI configuration: %w", err)
	}
	oaiCfg.BaseURL = openAIBaseURL(project, location)
	oaiCfg.TokenKey = ""

	// Strip Vertex-specific provider_opts before handing off to the OpenAI
	// provider, and force the chat-completions API type.
	if oaiCfg.ProviderOpts == nil {
		oaiCfg.ProviderOpts = map[string]any{}
	}
	delete(oaiCfg.ProviderOpts, "project")
	delete(oaiCfg.ProviderOpts, "location")
	delete(oaiCfg.ProviderOpts, "publisher")
	oaiCfg.ProviderOpts["api_type"] = "openai_chatcompletions"

	return openai.NewClient(ctx, oaiCfg, env, append(opts, options.WithTokenSource(tokenSource))...)
}
