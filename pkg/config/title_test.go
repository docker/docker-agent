package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/environment"
)

func TestEffectiveTitleModelRef(t *testing.T) {
	t.Parallel()

	cfg := &latest.Config{
		Models: map[string]latest.ModelConfig{
			"plain":  {Provider: "anthropic", Model: "claude-sonnet-5-5"},
			"with":   {Provider: "anthropic", Model: "claude-sonnet-5-5", TitleModel: "title-two"},
			"second": {Provider: "anthropic", Model: "claude-sonnet-5-5", TitleModel: "title-three"},
		},
	}

	tests := []struct {
		name  string
		agent latest.AgentConfig
		want  string
	}{
		{name: "model-level title model", agent: latest.AgentConfig{Model: "with"}, want: "title-two"},
		{name: "first model with a value wins", agent: latest.AgentConfig{Model: "plain,with,second"}, want: "title-two"},
		{name: "later model when earlier has none", agent: latest.AgentConfig{Model: "plain,second"}, want: "title-three"},
		{name: "none set", agent: latest.AgentConfig{Model: "plain"}, want: ""},
		{name: "unknown model", agent: latest.AgentConfig{Model: "missing"}, want: ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, EffectiveTitleModelRef(cfg, &tt.agent))
		})
	}
}

// A first_available selector referenced only through a model-level title_model
// must still be resolved at load time.
func TestResolveFirstAvailableModels_TitleModel(t *testing.T) {
	t.Parallel()

	cfg := &latest.Config{
		Agents: []latest.AgentConfig{{Name: "root", Model: "primary"}},
		Models: map[string]latest.ModelConfig{
			"primary": {Provider: "openai", Model: "gpt-5", TitleModel: "fast"},
			"fast":    {FirstAvailable: []string{"anthropic/claude-haiku-4-5", "openai/gpt-4o-mini"}},
		},
	}

	env := environment.NewMapEnvProvider(map[string]string{"OPENAI_API_KEY": "test-key"})
	require.NoError(t, ResolveFirstAvailableModels(t.Context(), cfg, "", env))

	got := cfg.Models["fast"]
	assert.Equal(t, "openai", got.Provider)
	assert.Equal(t, "gpt-4o-mini", got.Model)
}

// Only the first configured model's title_model is used, matching
// getTitleModelForAgent; a selector referenced by a later model stays unused.
func TestResolveFirstAvailableModels_TitleModelPrecedence(t *testing.T) {
	t.Parallel()

	cfg := &latest.Config{
		Agents: []latest.AgentConfig{{Name: "root", Model: "first,second"}},
		Models: map[string]latest.ModelConfig{
			"first":        {Provider: "openai", Model: "gpt-5", TitleModel: "title-first"},
			"second":       {Provider: "openai", Model: "gpt-5", TitleModel: "title-second"},
			"title-first":  {FirstAvailable: []string{"openai/gpt-4o-mini"}},
			"title-second": {FirstAvailable: []string{"anthropic/claude-haiku-4-5"}},
		},
	}

	env := environment.NewMapEnvProvider(map[string]string{"OPENAI_API_KEY": "test-key"})
	require.NoError(t, ResolveFirstAvailableModels(t.Context(), cfg, "", env))

	assert.Equal(t, "openai", cfg.Models["title-first"].Provider)
	unused := cfg.Models["title-second"]
	assert.True(t, unused.IsFirstAvailable())
}

// A title_model selector with no candidate credentials reports the regular
// first_available credential error instead of an unresolved empty provider.
func TestResolveFirstAvailableModels_TitleModelWithoutCredentials(t *testing.T) {
	t.Parallel()

	cfg := &latest.Config{
		Agents: []latest.AgentConfig{{Name: "root", Model: "primary"}},
		Models: map[string]latest.ModelConfig{
			"primary": {Provider: "openai", Model: "gpt-5", TitleModel: "fast"},
			"fast":    {FirstAvailable: []string{"anthropic/claude-haiku-4-5"}},
		},
	}

	err := ResolveFirstAvailableModels(t.Context(), cfg, "", environment.NewMapEnvProvider(map[string]string{"OPENAI_API_KEY": "test-key"}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "No 'first_available' candidate has credentials configured")
}

// A title_model on the candidate selected by a primary selector becomes the
// effective title reference; a selector it names must still be resolved.
func TestResolveFirstAvailableModels_TitleModelFromSelectedCandidate(t *testing.T) {
	t.Parallel()

	cfg := &latest.Config{
		Agents: []latest.AgentConfig{{Name: "root", Model: "smart,second"}},
		Models: map[string]latest.ModelConfig{
			"smart":        {FirstAvailable: []string{"fast"}},
			"fast":         {Provider: "openai", Model: "gpt-4o-mini", TitleModel: "title-fast"},
			"second":       {Provider: "openai", Model: "gpt-4o", TitleModel: "title-second"},
			"title-fast":   {FirstAvailable: []string{"openai/gpt-4o-mini"}},
			"title-second": {FirstAvailable: []string{"anthropic/claude-haiku-4-5"}},
		},
	}

	env := environment.NewMapEnvProvider(map[string]string{"OPENAI_API_KEY": "test-key"})
	require.NoError(t, ResolveFirstAvailableModels(t.Context(), cfg, "", env))

	assert.Equal(t, "openai", cfg.Models["smart"].Provider)
	assert.Equal(t, "gpt-4o-mini", cfg.Models["smart"].Model)
	assert.Equal(t, "title-fast", cfg.Models["smart"].TitleModel)
	assert.Equal(t, "openai", cfg.Models["title-fast"].Provider)
	assert.Equal(t, "gpt-4o-mini", cfg.Models["title-fast"].Model)
	// The fallback model's title selector is not effective and must not be
	// resolved (it has no credentials here).
	unused := cfg.Models["title-second"]
	assert.True(t, unused.IsFirstAvailable())
}

// A fallback model's title_model selector must not be resolved (or fail the
// load) when the winning primary candidate brings its own inline title_model.
func TestResolveFirstAvailableModels_UnusedFallbackTitleModel(t *testing.T) {
	t.Parallel()

	cfg := &latest.Config{
		Agents: []latest.AgentConfig{{Name: "root", Model: "smart,second"}},
		Models: map[string]latest.ModelConfig{
			"smart":        {FirstAvailable: []string{"fast"}},
			"fast":         {Provider: "openai", Model: "gpt-4o-mini", TitleModel: "openai/gpt-4o-mini"},
			"second":       {Provider: "openai", Model: "gpt-4o", TitleModel: "title-second"},
			"title-second": {FirstAvailable: []string{"anthropic/claude-haiku-4-5"}},
		},
	}

	env := environment.NewMapEnvProvider(map[string]string{"OPENAI_API_KEY": "test-key"})
	require.NoError(t, ResolveFirstAvailableModels(t.Context(), cfg, "", env))

	assert.Equal(t, "openai", cfg.Models["smart"].Provider)
	assert.Equal(t, "openai/gpt-4o-mini", cfg.Models["smart"].TitleModel)
	unused := cfg.Models["title-second"]
	assert.True(t, unused.IsFirstAvailable())
}
