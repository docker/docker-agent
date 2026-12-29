package catalog

import (
	"bytes"
	"cmp"
	"encoding/json"
	"io"
	"io/fs"
	"net/http"
	"path"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEmbeddedProviders(t *testing.T) {
	t.Parallel()

	providers, err := loadProvidersFromFS(providerFiles)
	require.NoError(t, err)
	require.NotEmpty(t, providers)
	assert.Equal(t, Ordered(), providers)
	assert.Len(t, Providers, len(providers))

	assert.True(t, slices.IsSortedFunc(providers, func(a, b Provider) int {
		return cmp.Or(
			cmp.Compare(effectivePriority(a), effectivePriority(b)),
			cmp.Compare(a.Name, b.Name),
		)
	}), "Ordered() must be sorted by (priority, name)")

	entries, err := fs.ReadDir(providerFiles, "providers")
	require.NoError(t, err)
	assert.Len(t, entries, len(providers))
	for _, entry := range entries {
		require.False(t, entry.IsDir())
		require.True(t, strings.HasSuffix(entry.Name(), ".json"), "unexpected file %s", entry.Name())
		data, err := fs.ReadFile(providerFiles, path.Join("providers", entry.Name()))
		require.NoError(t, err)
		var p Provider
		decoder := json.NewDecoder(bytes.NewReader(data))
		decoder.DisallowUnknownFields()
		require.NoError(t, decoder.Decode(&p), entry.Name())
		require.ErrorIs(t, decoder.Decode(new(any)), io.EOF, entry.Name())
		assert.Equal(t, p.Name+".json", entry.Name())
	}

	for name, alias := range Providers {
		assert.NotEmpty(t, name)
		assert.Equal(t, strings.ToLower(name), name)
		assert.GreaterOrEqual(t, alias.Priority, 0)
		if alias.DefaultMaxTokens != nil {
			assert.GreaterOrEqual(t, *alias.DefaultMaxTokens, int64(0))
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, alias, Lookup(name))
			if alias.DocsSlug != "" {
				assert.NotContains(t, alias.DocsSlug, "/")
				assert.NotContains(t, alias.DocsSlug, "..")
			}
			for header, value := range alias.Headers {
				assert.NotEmpty(t, header)
				assert.Equal(t, http.CanonicalHeaderKey(header), header)
				assert.NotContains(t, value, "\r")
				assert.NotContains(t, value, "\n")
			}
			assert.Len(t, slices.Compact(slices.Clone(alias.TokenEnvVars)), len(alias.TokenEnvVars))
			for _, key := range alias.TokenEnvVars {
				assert.NotEmpty(t, key)
			}
			for key, param := range alias.QueryParams {
				assert.NotEmpty(t, key)
				assert.NotEmpty(t, param)
			}
			assert.Len(t, slices.Compact(slices.Sorted(slices.Values(alias.UnsupportedInputModalities))), len(alias.UnsupportedInputModalities))
			for _, modality := range alias.UnsupportedInputModalities {
				switch modality {
				case "image", "pdf", "audio", "video":
				default:
					t.Errorf("unknown unsupported_input_modalities entry %q", modality)
				}
			}
			assert.Len(t, slices.Compact(slices.Sorted(slices.Values(alias.ExcludedCatalogModels))), len(alias.ExcludedCatalogModels))
			for _, modelID := range alias.ExcludedCatalogModels {
				assert.NotEmpty(t, modelID)
			}
			switch alias.APIFlavor {
			case "", APIFlavorOpenAI, APIFlavorOpenAICompatible, APIFlavorGateway:
			default:
				t.Errorf("unknown api_flavor %q", alias.APIFlavor)
			}
		})
	}
}

func TestProviderAPIFlavor(t *testing.T) {
	t.Parallel()

	tests := []struct {
		provider string
		want     APIFlavor
	}{
		{"openai", APIFlavorOpenAI},
		{"chatgpt", APIFlavorOpenAI},
		{"azure", APIFlavorOpenAI},
		{"mistral", APIFlavorOpenAICompatible},
		{"openrouter", APIFlavorGateway},
	}

	for _, tt := range tests {
		t.Run(tt.provider, func(t *testing.T) {
			t.Parallel()

			provider, ok := Find(tt.provider)
			require.True(t, ok)
			assert.Equal(t, tt.want, provider.APIFlavor)
		})
	}
}

func TestLoadProvidersFromFSValidation(t *testing.T) {
	t.Parallel()

	t.Run("rejects unknown JSON fields", func(t *testing.T) {
		t.Parallel()
		fsys := fstest.MapFS{
			"providers/acme.json": {Data: []byte(`{"name":"acme","api_type":"openai","unknown_field":true}`)},
		}
		_, err := loadProvidersFromFS(fsys)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unknown field")
	})

	t.Run("rejects filename mismatch", func(t *testing.T) {
		t.Parallel()
		fsys := fstest.MapFS{
			"providers/foo.json": {Data: []byte(`{"name":"bar","api_type":"openai"}`)},
		}
		_, err := loadProvidersFromFS(fsys)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "does not match name")
	})

	t.Run("rejects duplicate names", func(t *testing.T) {
		t.Parallel()
		fsys := fstest.MapFS{
			"providers/acme.json":   {Data: []byte(`{"name":"acme","api_type":"openai"}`)},
			"providers/z-acme.json": {Data: []byte(`{"name":"acme","api_type":"openai"}`)},
		}
		_, err := loadProvidersFromFS(fsys)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "duplicate provider name")
	})

	t.Run("sorts by priority then name with default priority", func(t *testing.T) {
		t.Parallel()
		fsys := fstest.MapFS{
			"providers/zeta.json":  {Data: []byte(`{"name":"zeta","api_type":"openai"}`)},
			"providers/alpha.json": {Data: []byte(`{"name":"alpha","api_type":"openai"}`)},
			"providers/top.json":   {Data: []byte(`{"name":"top","api_type":"openai","priority":10}`)},
			"providers/mid.json":   {Data: []byte(`{"name":"mid","api_type":"openai","priority":20}`)},
			"providers/low.json":   {Data: []byte(`{"name":"low","api_type":"openai","priority":2000}`)},
		}
		got, err := loadProvidersFromFS(fsys)
		require.NoError(t, err)
		names := make([]string, len(got))
		for i, p := range got {
			names[i] = p.Name
		}
		assert.Equal(t, []string{"top", "mid", "alpha", "zeta", "low"}, names)
	})
}

func TestCredentialProviders(t *testing.T) {
	t.Parallel()

	providers := CredentialProviders()
	require.NotEmpty(t, providers)
	seen := make(map[string]bool)
	lastIndex := -1
	for _, p := range providers {
		index := slices.IndexFunc(Ordered(), func(entry Provider) bool { return entry.Name == p.Name })
		assert.Greater(t, index, lastIndex, "selection must follow catalog priority order")
		lastIndex = index
		assert.False(t, seen[p.Name], "duplicate auto provider %q", p.Name)
		seen[p.Name] = true
		assert.NotEmpty(t, Providers[p.Name].APIType, "unknown provider %q", p.Name)
		assert.NotEmpty(t, DefaultModels()[p.Name], "auto provider %q needs a default model", p.Name)
		assert.NotEmpty(t, p.TokenEnvVars)
		assert.NotEmpty(t, p.Hint)
	}
	for name, model := range DefaultModels() {
		assert.NotEmpty(t, model)
		assert.NotEmpty(t, Providers[name].APIType, "unknown default model provider %q", name)
	}
}

func TestTokenKeys(t *testing.T) {
	t.Parallel()

	for name, alias := range Providers {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if len(alias.TokenEnvVars) > 0 {
				assert.Equal(t, alias.TokenEnvVars, TokenKeys(name, alias.TokenEnvVars[0]))
			}
			assert.Equal(t, []string{"CUSTOM_TOKEN"}, TokenKeys(name, "CUSTOM_TOKEN"))
			assert.Equal(t, []string{""}, TokenKeys(name, ""))
		})
	}
	assert.Equal(t, Provider{}, Lookup("unknown"))
	assert.Equal(t, []string{"CUSTOM_TOKEN"}, TokenKeys("unknown", "CUSTOM_TOKEN"))
}
