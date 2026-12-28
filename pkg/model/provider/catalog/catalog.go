// Package catalog provides embedded metadata for built-in model providers,
// without linking their SDK implementations.
package catalog

import (
	"bytes"
	"cmp"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"path"
	"slices"
	"strings"

	"github.com/docker/docker-agent/pkg/modelsdev"
)

// DefaultPriority is used when a provider omits priority.
const DefaultPriority = 1000

// APIFlavor distinguishes first-party OpenAI endpoints from
// OpenAI-compatible providers and multi-vendor gateways.
type APIFlavor string

const (
	APIFlavorOpenAI           APIFlavor = "openai"
	APIFlavorOpenAICompatible APIFlavor = "openai-compatible"
	APIFlavorGateway          APIFlavor = "gateway"
)

// Provider describes a provider's API and transport defaults.
// Callers must treat maps and slices returned by this package as read-only.
type Provider struct {
	// Name is the canonical provider ID used in model references and catalog lookups.
	Name string `json:"name"`
	// DisplayName is the human-readable provider name used in generated docs.
	// Defaults to Name when omitted.
	DisplayName string `json:"display_name,omitempty"`
	// DocsSlug overrides the docs/providers/<slug>/ directory name when it differs from Name.
	DocsSlug string `json:"docs_slug,omitempty"`
	// DocsCredentials overrides the credentials text rendered in generated docs
	// when neither TokenEnvVars nor Hint describes the full authentication options.
	DocsCredentials string `json:"docs_credentials,omitempty"`
	// APIType selects the registered API implementation that serves this provider.
	APIType string `json:"api_type"`
	// APIFlavor classifies the provider's relationship to the OpenAI API.
	// Empty means the provider has not been classified yet.
	APIFlavor APIFlavor `json:"api_flavor,omitempty"`
	// BaseURL is the default endpoint; API implementations resolve dynamic endpoints themselves.
	// Environment references such as ${CLOUDFLARE_ACCOUNT_ID} expand at construction time.
	BaseURL string `json:"base_url,omitempty"`
	// TokenEnvVars lists token sources in priority order; explicit token_key overrides the list.
	TokenEnvVars []string `json:"token_env_vars,omitempty"`
	// DefaultModel is used when selecting this provider without an explicit model.
	// Providers without one are excluded from automatic selection.
	DefaultModel string `json:"default_model,omitempty"`
	// RequiresConfiguration excludes providers needing a user-supplied endpoint from catalog listings and automatic selection.
	RequiresConfiguration bool `json:"requires_configuration,omitempty"`
	// MergeConsecutiveMessages coalesces adjacent same-role Chat Completions messages
	// for servers whose chat templates reject multiple system messages.
	MergeConsecutiveMessages bool `json:"merge_consecutive_messages,omitempty"`
	// AutoResponses selects the Responses API for supported models unless api_type is explicit.
	AutoResponses bool `json:"auto_responses,omitempty"`
	// UnsupportedInputModalities lists models.dev input modalities that requests to this
	// provider cannot carry, such as video over Chat Completions; the model picker omits them.
	UnsupportedInputModalities []string `json:"unsupported_input_modalities,omitempty"`
	// ExcludedCatalogModels lists stale or invalid models.dev model IDs for this
	// provider that model discovery omits because the provider API rejects them.
	ExcludedCatalogModels []string `json:"excluded_catalog_models,omitempty"`
	// Headers supplies default HTTP headers; user http_headers override them case-insensitively.
	Headers map[string]string `json:"headers,omitempty"`
	// QueryParams maps string-valued provider_opts keys to URL query parameter names.
	QueryParams map[string]string `json:"query_params,omitempty"`
	// Hint describes credential setup in automatic-selection errors; defaults to the token variable names.
	Hint string `json:"hint,omitempty"`
	// Priority controls auto-selection order (lower wins; 0 or omitted defaults to DefaultPriority).
	Priority int `json:"priority,omitempty"`
	// DefaultMaxTokens overrides the default output token budget (32000).
	// A pointer to 0 explicitly omits max_tokens and leaves the limit to the provider API.
	DefaultMaxTokens *int64 `json:"default_max_tokens,omitempty"`
	// ModelsDevAbsent marks providers that are intentionally absent from models.dev.
	ModelsDevAbsent bool `json:"models_dev_absent,omitempty"`
}

//go:embed providers/*.json
var providerFiles embed.FS

var orderedProviders = loadProviders()

func effectivePriority(p Provider) int {
	if p.Priority == 0 {
		return DefaultPriority
	}
	return p.Priority
}

func loadProviders() []Provider {
	providers, err := loadProvidersFromFS(providerFiles)
	if err != nil {
		panic(fmt.Errorf("decode embedded providers: %w", err))
	}
	return providers
}

func loadProvidersFromFS(fsys fs.FS) ([]Provider, error) {
	entries, err := fs.ReadDir(fsys, "providers")
	if err != nil {
		return nil, fmt.Errorf("read providers dir: %w", err)
	}

	providers := make([]Provider, 0, len(entries))
	seen := make(map[string]string, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		data, err := fs.ReadFile(fsys, path.Join("providers", entry.Name()))
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", entry.Name(), err)
		}

		var p Provider
		dec := json.NewDecoder(bytes.NewReader(data))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&p); err != nil {
			return nil, fmt.Errorf("decode %s: %w", entry.Name(), err)
		}
		if err := dec.Decode(new(any)); !errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("decode %s: unexpected trailing content", entry.Name())
		}
		if p.Name == "" {
			return nil, fmt.Errorf("%s: missing provider name", entry.Name())
		}
		if prev, dup := seen[p.Name]; dup {
			return nil, fmt.Errorf("duplicate provider name %q in %s and %s", p.Name, prev, entry.Name())
		}
		if entry.Name() != p.Name+".json" {
			return nil, fmt.Errorf("provider file %s does not match name %q", entry.Name(), p.Name)
		}
		seen[p.Name] = entry.Name()
		providers = append(providers, p)
	}

	slices.SortFunc(providers, func(a, b Provider) int {
		return cmp.Or(
			cmp.Compare(effectivePriority(a), effectivePriority(b)),
			cmp.Compare(a.Name, b.Name),
		)
	})
	return providers, nil
}

// Providers indexes built-in providers by name. Callers must not modify it.
var Providers = func() map[string]Provider {
	providers := make(map[string]Provider, len(orderedProviders))
	for _, p := range orderedProviders {
		providers[p.Name] = p
	}
	return providers
}()

// Ordered returns providers in (priority, name) order, which determines selection priority.
func Ordered() []Provider {
	return orderedProviders
}

// DefaultModels returns the configured default models, keyed by provider name.
func DefaultModels() map[string]string {
	models := make(map[string]string)
	for name, p := range Providers {
		if p.DefaultModel != "" {
			models[name] = p.DefaultModel
		}
	}
	return models
}

// CredentialProviders returns providers with a default model and credential
// detection, in catalog order. Local providers are handled by discovery.
func CredentialProviders() []Provider {
	var providers []Provider
	for _, p := range Ordered() {
		if p.DefaultModel == "" || p.RequiresConfiguration {
			continue
		}
		if len(p.TokenEnvVars) == 0 {
			continue
		}
		if p.Hint == "" {
			p.Hint = p.TokenEnvVars[0]
			if len(p.TokenEnvVars) > 1 {
				p.Hint += " (or " + strings.Join(p.TokenEnvVars[1:], ", ") + ")"
			}
		}
		providers = append(providers, p)
	}
	return providers
}

// Lookup resolves canonical and legacy provider names. Unknown names return zero metadata.
func Lookup(name string) Provider {
	p, _ := Find(name)
	return p
}

// Find returns metadata and whether the provider is registered.
func Find(name string) (Provider, bool) {
	p, ok := Providers[modelsdev.CanonicalProviderID(name)]
	return p, ok
}

// IsDefaultEndpoint treats an omitted endpoint and the catalog endpoint equally.
func IsDefaultEndpoint(name, endpoint string) bool {
	return endpoint == "" || strings.TrimRight(endpoint, "/") == strings.TrimRight(Lookup(name).BaseURL, "/")
}

// IsChatGPTLoginEndpoint reports whether a resolved endpoint can use the stored login.
func IsChatGPTLoginEndpoint(endpoint string) bool {
	return IsDefaultEndpoint("chatgpt", endpoint) || IsDefaultEndpoint("openai", endpoint)
}

// TokenKeys returns credential sources in priority order. Alternatives only apply
// to the built-in token key, never to an explicitly overridden credential.
func TokenKeys(name, tokenKey string) []string {
	keys := []string{tokenKey}
	p := Lookup(name)
	if tokenKey != "" && len(p.TokenEnvVars) > 0 && tokenKey == p.TokenEnvVars[0] {
		keys = p.TokenEnvVars
	}
	return keys
}

// AllProviders returns all built-in provider names, sorted.
func AllProviders() []string {
	return slices.Sorted(maps.Keys(Providers))
}

// IsKnownProvider reports whether the name identifies a built-in provider.
func IsKnownProvider(name string) bool {
	_, exists := Find(strings.ToLower(name))
	return exists
}

// IsCatalogProvider reports whether a provider is usable without explicit endpoint configuration.
func IsCatalogProvider(name string) bool {
	p, exists := Find(name)
	return exists && !p.RequiresConfiguration
}

// IsCatalogModelExcluded reports whether modelID in models.dev is excluded
// from discovery listings for providerName.
func IsCatalogModelExcluded(providerName, modelID string) bool {
	return slices.Contains(Lookup(providerName).ExcludedCatalogModels, modelID)
}
