package catalog

import (
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestIsCatalogProvider(t *testing.T) {
	t.Parallel()

	for name, p := range Providers {
		assert.Equal(t, !p.RequiresConfiguration, IsCatalogProvider(name), name)
	}
	assert.False(t, IsCatalogProvider("unknown"))
}

func TestAllProviders(t *testing.T) {
	t.Parallel()

	assert.Equal(t, slices.Sorted(maps.Keys(Providers)), AllProviders())
}

func TestIsKnownProvider(t *testing.T) {
	t.Parallel()

	for name := range Providers {
		assert.True(t, IsKnownProvider(name), name)
		assert.True(t, IsKnownProvider(strings.ToUpper(name)), name)
	}
	assert.False(t, IsKnownProvider("unknown"))
	assert.False(t, IsKnownProvider(""))
}

// Nebius AI Studio became Token Factory; the alias must not drift back to the
// legacy api.studio.nebius.com host.
func TestNebiusUsesTokenFactoryEndpoint(t *testing.T) {
	t.Parallel()

	nebius := Lookup("nebius")
	assert.Equal(t, "openai", nebius.APIType)
	assert.Equal(t, "https://api.tokenfactory.nebius.com/v1", nebius.BaseURL)
	assert.Equal(t, []string{"NEBIUS_API_KEY"}, nebius.TokenEnvVars)
}

func TestIsCatalogModelExcluded(t *testing.T) {
	t.Parallel()

	for _, stale := range []string{
		"google/gemma-3",
		"meta/llama-3.2-1b-instruct",
		"meta/llama-3.2-3b-instruct",
	} {
		assert.True(t, IsCatalogModelExcluded("inference", stale), stale)
		assert.False(t, IsCatalogModelExcluded("openrouter", stale), stale)
	}
	assert.False(t, IsCatalogModelExcluded("inference", "glm-5.3"))
	assert.False(t, IsCatalogModelExcluded("unknown", "google/gemma-3"))
}

func TestSynap402Catalog(t *testing.T) {
	t.Parallel()

	synap := Lookup("synap402")
	assert.Equal(t, "openai", synap.APIType)
	assert.Equal(t, APIFlavorOpenAICompatible, synap.APIFlavor)
	assert.Equal(t, "https://synap402.com/v1", synap.BaseURL)
	assert.Equal(t, []string{"SYNAP_API_KEY"}, synap.TokenEnvVars)
	assert.Equal(t, "qwen3-coder-30b", DefaultModels()["synap402"])
	assert.False(t, synap.AutoResponses)
	assert.True(t, slices.ContainsFunc(CredentialProviders(), func(p Provider) bool {
		return p.Name == "synap402"
	}))
}

func TestMartLLMCatalog(t *testing.T) {
	t.Parallel()

	martllm := Lookup("martllm")
	assert.Equal(t, "openai", martllm.APIType)
	assert.Equal(t, APIFlavorOpenAICompatible, martllm.APIFlavor)
	assert.Equal(t, "https://api.martllm.com/v1", martllm.BaseURL)
	assert.Equal(t, []string{"MARTLLM_API_KEY"}, martllm.TokenEnvVars)
	assert.Equal(t, "deepseek/deepseek-v4-flash", DefaultModels()["martllm"])
	assert.False(t, martllm.AutoResponses)
	assert.True(t, slices.ContainsFunc(CredentialProviders(), func(p Provider) bool {
		return p.Name == "martllm"
	}))
}

func TestSparkRayCatalog(t *testing.T) {
	t.Parallel()

	p := Lookup("sparkray")
	assert.Equal(t, "openai", p.APIType)
	assert.Equal(t, APIFlavorGateway, p.APIFlavor)
	assert.Equal(t, "https://api.sparkray.ai/v1", p.BaseURL)
	assert.Equal(t, []string{"SPARKRAY_API_KEY"}, p.TokenEnvVars)
	assert.Equal(t, "deepseek/v4.1-flash/chat", DefaultModels()["sparkray"])
	assert.False(t, p.AutoResponses)
	assert.True(t, p.ModelsDevAbsent)
}
