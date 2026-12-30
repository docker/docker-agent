package runtime

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/effort"
	"github.com/docker/docker-agent/pkg/environment"
	"github.com/docker/docker-agent/pkg/harness"
	"github.com/docker/docker-agent/pkg/model/provider"
	"github.com/docker/docker-agent/pkg/model/provider/base"
	"github.com/docker/docker-agent/pkg/model/provider/options"
	"github.com/docker/docker-agent/pkg/modelsdev"
	"github.com/docker/docker-agent/pkg/runtime/modelcatalog"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/team"
	"github.com/docker/docker-agent/pkg/tools"
)

// mockCatalogStore implements ModelStore for testing
type mockCatalogStore struct {
	ModelStore

	db *modelsdev.Database
}

func (m *mockCatalogStore) GetDatabase(_ context.Context) (*modelsdev.Database, error) {
	return m.db, nil
}

// configProvider is a provider.Provider whose BaseConfig is fully controlled
// by the test, used to drive thinking-level cycling without a real client.
type configProvider struct {
	base.Config
}

func (configProvider) CreateChatCompletionStream(context.Context, []chat.Message, []tools.Tool) (chat.MessageStream, error) {
	return nil, errors.New("not implemented")
}

func newConfigProvider(cfg latest.ModelConfig) *configProvider {
	return &configProvider{Config: base.Config{ModelConfig: cfg}}
}

func testProviderRegistry() *provider.Registry {
	factory := func(_ context.Context, cfg *latest.ModelConfig, _ environment.Provider, _ ...options.Opt) (provider.Provider, error) {
		return newConfigProvider(*cfg), nil
	}
	return provider.NewRegistry(map[string]provider.Factory{
		"openai":                 factory,
		"openai_chatcompletions": factory,
		"openai_responses":       factory,
		"anthropic":              factory,
		"google":                 factory,
		"amazon-bedrock":         factory,
	})
}

func TestCurrentThinkingLevel(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		budget *latest.ThinkingBudget
		want   effort.Level
	}{
		{"nil budget", nil, effort.None},
		{"disabled none", &latest.ThinkingBudget{Effort: "none"}, effort.None},
		{"disabled zero tokens", &latest.ThinkingBudget{Tokens: 0}, effort.None},
		{"effort high", &latest.ThinkingBudget{Effort: "high"}, effort.High},
		{"effort medium", &latest.ThinkingBudget{Effort: "medium"}, effort.Medium},
		{"token budget treated as none", &latest.ThinkingBudget{Tokens: 4096}, effort.None},
		{"adaptive treated as none", &latest.ThinkingBudget{Effort: "adaptive"}, effort.None},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg := &latest.ModelConfig{ThinkingBudget: tt.budget}
			assert.Equal(t, tt.want, currentThinkingLevel(cfg))
		})
	}
}

func TestModelSupportsThinking(t *testing.T) {
	t.Parallel()

	r := &LocalRuntime{} // nil modelsStore: rely on name heuristics only.

	tests := []struct {
		name string
		cfg  latest.ModelConfig
		want bool
	}{
		{"openai reasoning gpt-5", latest.ModelConfig{Provider: "openai", Model: "gpt-5"}, true},
		{"openai o3", latest.ModelConfig{Provider: "openai", Model: "o3"}, true},
		{"openai non-reasoning gpt-4o", latest.ModelConfig{Provider: "openai", Model: "gpt-4o"}, false},
		{"openai gpt-5-chat is non-reasoning", latest.ModelConfig{Provider: "openai", Model: "gpt-5-chat"}, false},
		{"anthropic claude", latest.ModelConfig{Provider: "anthropic", Model: "claude-sonnet-5-5"}, true},
		{"bedrock claude", latest.ModelConfig{Provider: "amazon-bedrock", Model: "us.anthropic.claude-sonnet-5-5"}, true},
		{"gemini 4 hydrogen", latest.ModelConfig{Provider: "google", Model: "gemini-4-hydrogen"}, true},
		{"gemini 4 neon", latest.ModelConfig{Provider: "google", Model: "gemini-4-neon"}, true},
		{"gemini 4 carbon", latest.ModelConfig{Provider: "google", Model: "gemini-4-carbon"}, true},
		{"gemini 4 argon", latest.ModelConfig{Provider: "google", Model: "gemini-4-argon"}, true},
		{"gemini 3", latest.ModelConfig{Provider: "google", Model: "gemini-3-pro"}, true},
		{"gemini 2.5 is no longer supported", latest.ModelConfig{Provider: "google", Model: "gemini-2.5-pro"}, false},
		{"explicit thinking budget overrides heuristic", latest.ModelConfig{Provider: "dmr", Model: "deepseek-r1", ThinkingBudget: &latest.ThinkingBudget{Effort: "medium"}}, true},
		{"disabled thinking budget does not count", latest.ModelConfig{Provider: "dmr", Model: "llama3", ThinkingBudget: &latest.ThinkingBudget{Effort: "none"}}, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg := tt.cfg
			assert.Equal(t, tt.want, r.models.modelSupportsThinking(t.Context(), &cfg))
		})
	}
}

func TestCycleAgentThinkingLevel_Errors(t *testing.T) {
	t.Parallel()

	t.Run("nil modelSwitcherCfg is unsupported", func(t *testing.T) {
		t.Parallel()
		root := agent.New("root", "test")
		r := &LocalRuntime{team: team.New(team.WithAgents(root))}

		_, err := r.CycleAgentThinkingLevel(t.Context(), "root")
		require.ErrorIs(t, err, ErrUnsupported)
	})

	t.Run("agent not found", func(t *testing.T) {
		t.Parallel()
		root := agent.New("root", "test")
		r := &LocalRuntime{
			team:   team.New(team.WithAgents(root)),
			models: modelSwitcher{cfg: &modelcatalog.Config{}},
		}
		r.models.init(r.modelSwitcherDeps())

		_, err := r.CycleAgentThinkingLevel(t.Context(), "missing")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "agent not found")
	})

	t.Run("non-reasoning model is unsupported", func(t *testing.T) {
		t.Parallel()
		model := newConfigProvider(latest.ModelConfig{Provider: "openai", Model: "gpt-4o"})
		root := agent.New("root", "test", agent.WithModel(model))
		r := &LocalRuntime{
			team:   team.New(team.WithAgents(root)),
			models: modelSwitcher{cfg: &modelcatalog.Config{}},
		}
		r.models.init(r.modelSwitcherDeps())

		_, err := r.CycleAgentThinkingLevel(t.Context(), "root")
		require.ErrorIs(t, err, ErrUnsupported)
		assert.False(t, root.HasModelOverride(), "no override should be set when cycling is unsupported")
	})
}

func TestAgentThinkingLabel(t *testing.T) {
	t.Parallel()

	r := &LocalRuntime{} // nil modelsStore: name heuristics only.

	tests := []struct {
		name string
		cfg  latest.ModelConfig
		want string
	}{
		{"reasoning model, no budget shows off", latest.ModelConfig{Provider: "openai", Model: "gpt-5"}, "off"},
		{"reasoning model with effort", latest.ModelConfig{Provider: "openai", Model: "gpt-5", ThinkingBudget: &latest.ThinkingBudget{Effort: "high"}}, "high"},
		{"reasoning model disabled shows off", latest.ModelConfig{Provider: "openai", Model: "gpt-5", ThinkingBudget: &latest.ThinkingBudget{Effort: "none"}}, "off"},
		{"adaptive budget shows adaptive", latest.ModelConfig{Provider: "anthropic", Model: "claude-opus-4-7", ThinkingBudget: &latest.ThinkingBudget{Effort: "adaptive"}}, "adaptive"},
		{"token budget shows token count", latest.ModelConfig{Provider: "anthropic", Model: "claude-sonnet-4-6", ThinkingBudget: &latest.ThinkingBudget{Tokens: 4096}}, "4096"},
		{"non-reasoning model hides line", latest.ModelConfig{Provider: "openai", Model: "gpt-4o"}, ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			a := agent.New("root", "test", agent.WithModel(newConfigProvider(tt.cfg)))
			assert.Equal(t, tt.want, r.models.agentThinkingLabel(t.Context(), a))
		})
	}
}

func TestCycleAgentThinkingLevel_AdvancesAndOverrides(t *testing.T) {
	t.Parallel()

	model := newConfigProvider(latest.ModelConfig{Provider: "openai", Model: "gpt-5"})
	root := agent.New("root", "test", agent.WithModel(model))
	r := &LocalRuntime{
		team: team.New(team.WithAgents(root)),
		models: modelSwitcher{cfg: &modelcatalog.Config{
			ProviderRegistry: testProviderRegistry(),
			EnvProvider:      environment.NewMapEnvProvider(map[string]string{"OPENAI_API_KEY": "sk-test"}),
		}},
	}
	r.models.init(r.modelSwitcherDeps())

	// gpt-5 has no thinking budget configured → current is None, so the first
	// cycle step lands on Minimal (the OpenAI cycle is none→minimal→…).
	level, err := r.CycleAgentThinkingLevel(t.Context(), "root")
	require.NoError(t, err)
	assert.Equal(t, effort.Minimal, level)
	require.True(t, root.HasModelOverride(), "cycling must install a runtime override")

	override := root.Model(t.Context())
	require.NotNil(t, override)
	budget := override.BaseConfig().ModelConfig.ThinkingBudget
	require.NotNil(t, budget)
	assert.Equal(t, "minimal", budget.Effort)

	// Next step: minimal → low.
	level, err = r.CycleAgentThinkingLevel(t.Context(), "root")
	require.NoError(t, err)
	assert.Equal(t, effort.Low, level)
}

func TestSetAgentThinkingLevel(t *testing.T) {
	t.Parallel()

	newThinkingRuntime := func(cfg latest.ModelConfig, env map[string]string) (*LocalRuntime, *agent.Agent) {
		root := agent.New("root", "test", agent.WithModel(newConfigProvider(cfg)))
		r := &LocalRuntime{
			team: team.New(team.WithAgents(root)),
			models: modelSwitcher{cfg: &modelcatalog.Config{
				ProviderRegistry: testProviderRegistry(),
				EnvProvider:      environment.NewMapEnvProvider(env),
			}},
		}
		r.models.init(r.modelSwitcherDeps())
		return r, root
	}

	t.Run("supported level installs override", func(t *testing.T) {
		t.Parallel()
		r, root := newThinkingRuntime(
			latest.ModelConfig{Provider: "openai", Model: "gpt-5"},
			map[string]string{"OPENAI_API_KEY": "sk-test"},
		)

		level, err := r.SetAgentThinkingLevel(t.Context(), "root", effort.High)
		require.NoError(t, err)
		assert.Equal(t, effort.High, level)
		require.True(t, root.HasModelOverride(), "setting a level must install a runtime override")

		override := root.Model(t.Context())
		require.NotNil(t, override)
		budget := override.BaseConfig().ModelConfig.ThinkingBudget
		require.NotNil(t, budget)
		assert.Equal(t, "high", budget.Effort)
	})

	t.Run("unsupported level errors and lists supported levels", func(t *testing.T) {
		t.Parallel()
		r, root := newThinkingRuntime(
			latest.ModelConfig{Provider: "openai", Model: "gpt-5"},
			map[string]string{"OPENAI_API_KEY": "sk-test"},
		)

		// gpt-5 tops out at high: max must be rejected, not clamped.
		_, err := r.SetAgentThinkingLevel(t.Context(), "root", effort.Max)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not supported")
		assert.Contains(t, err.Error(), "high")
		assert.False(t, root.HasModelOverride(), "no override should be set on rejection")
	})

	t.Run("non-reasoning model is unsupported", func(t *testing.T) {
		t.Parallel()
		r, root := newThinkingRuntime(
			latest.ModelConfig{Provider: "openai", Model: "gpt-4o"},
			map[string]string{"OPENAI_API_KEY": "sk-test"},
		)

		_, err := r.SetAgentThinkingLevel(t.Context(), "root", effort.High)
		require.ErrorIs(t, err, ErrUnsupported)
		assert.False(t, root.HasModelOverride())
	})

	t.Run("nil modelSwitcherCfg is unsupported", func(t *testing.T) {
		t.Parallel()
		root := agent.New("root", "test")
		r := &LocalRuntime{team: team.New(team.WithAgents(root))}

		_, err := r.SetAgentThinkingLevel(t.Context(), "root", effort.High)
		require.ErrorIs(t, err, ErrUnsupported)
	})

	t.Run("model-specific top tier is accepted", func(t *testing.T) {
		t.Parallel()
		r, _ := newThinkingRuntime(
			latest.ModelConfig{Provider: "anthropic", Model: "claude-opus-4-7"},
			map[string]string{"ANTHROPIC_API_KEY": "sk-test"},
		)

		level, err := r.SetAgentThinkingLevel(t.Context(), "root", effort.Max)
		require.NoError(t, err)
		assert.Equal(t, effort.Max, level)
	})
}

// TestSetAgentThinkingLevel_ConcurrentOverrideBetweenResolutionAndApply is
// the regression test for the single-snapshot fix: applyAgentThinkingLevel
// must resolve capabilities and re-create providers from the SAME
// EffectiveModels snapshot. A second, later snapshot would let a
// concurrent /model change or scoped override land between resolution and
// application, validating the effort against one model but applying it to
// another (see #3731 follow-up).
func TestSetAgentThinkingLevel_ConcurrentOverrideBetweenResolutionAndApply(t *testing.T) {
	t.Parallel()

	t.Run("override swapped mid-flight does not leak into the applied provider", func(t *testing.T) {
		t.Parallel()

		// gpt-5 tops out at high; opus 4.7 accepts max. If applyAgentThinkingLevel
		// re-read EffectiveModels after pick ran, it would recreate the override
		// from opus instead of gpt-5, silently applying "high" to a model that was
		// never validated against it.
		modelA := newConfigProvider(latest.ModelConfig{Provider: "openai", Model: "gpt-5"})
		modelB := newConfigProvider(latest.ModelConfig{Provider: "anthropic", Model: "claude-opus-4-7"})

		root := agent.New("root", "test", agent.WithModel(modelA))
		r := &LocalRuntime{
			team: team.New(team.WithAgents(root)),
			models: modelSwitcher{cfg: &modelcatalog.Config{
				ProviderRegistry: testProviderRegistry(),
				EnvProvider: environment.NewMapEnvProvider(map[string]string{
					"OPENAI_API_KEY":    "sk-test",
					"ANTHROPIC_API_KEY": "sk-test",
				}),
			}},
		}
		r.models.init(r.modelSwitcherDeps())

		// pick runs after the snapshot is resolved but before providers are
		// re-created; a concurrent /model change landing here is exactly the
		// race the bug exposed.
		level, err := r.models.applyAgentThinkingLevel(t.Context(), "root", func(supported []effort.Level, _ effort.Level) (effort.Level, error) {
			require.NotContains(t, supported, effort.Max, "resolution must see model A (gpt-5), which tops out at high")
			root.SetModelOverride(modelB)
			return effort.High, nil
		})
		require.NoError(t, err)
		assert.Equal(t, effort.High, level)

		override := root.Model(t.Context())
		require.NotNil(t, override)
		assert.Equal(t, "openai", override.BaseConfig().ModelConfig.Provider,
			"the applied provider must be re-created from the model validated against (A), not the one swapped in mid-flight (B)")
		budget := override.BaseConfig().ModelConfig.ThinkingBudget
		require.NotNil(t, budget)
		assert.Equal(t, "high", budget.Effort)
	})

	t.Run("override cleared mid-flight does not install an empty override", func(t *testing.T) {
		t.Parallel()

		// No configured models: the agent's only model comes from the runtime
		// override, so clearing it mid-flight reproduces the empty second-snapshot
		// case the bug allowed through.
		modelA := newConfigProvider(latest.ModelConfig{Provider: "openai", Model: "gpt-5"})
		root := agent.New("root", "test")
		root.SetModelOverride(modelA)

		r := &LocalRuntime{
			team: team.New(team.WithAgents(root)),
			models: modelSwitcher{cfg: &modelcatalog.Config{
				ProviderRegistry: testProviderRegistry(),
				EnvProvider:      environment.NewMapEnvProvider(map[string]string{"OPENAI_API_KEY": "sk-test"}),
			}},
		}
		r.models.init(r.modelSwitcherDeps())

		level, err := r.models.applyAgentThinkingLevel(t.Context(), "root", func(_ []effort.Level, _ effort.Level) (effort.Level, error) {
			// Simulate a concurrent override reset (e.g. /model default) landing
			// between resolution and provider recreation.
			root.SetModelOverride()
			return effort.High, nil
		})
		require.NoError(t, err)
		assert.Equal(t, effort.High, level)

		override := root.Model(t.Context())
		require.NotNil(t, override, "must not silently install an empty override while reporting success")
		assert.Equal(t, "openai", override.BaseConfig().ModelConfig.Provider)
	})
}

func TestCurrentAgentThinkingLevels(t *testing.T) {
	t.Parallel()

	newThinkingRuntimeWithRouter := func(cfg latest.ModelConfig, env map[string]string) *LocalRuntime {
		root := agent.New("root", "test", agent.WithModel(newConfigProvider(cfg)))
		tm := team.New(team.WithAgents(root))
		r := &LocalRuntime{
			team:   tm,
			agents: newAgentRouter(tm, "root"),
			models: modelSwitcher{cfg: &modelcatalog.Config{
				ProviderRegistry: testProviderRegistry(),
				EnvProvider:      environment.NewMapEnvProvider(env),
			}},
		}
		r.models.init(r.modelSwitcherDeps())
		return r
	}

	t.Run("reasoning model returns its supported levels", func(t *testing.T) {
		t.Parallel()
		r := newThinkingRuntimeWithRouter(
			latest.ModelConfig{Provider: "openai", Model: "gpt-5"},
			map[string]string{"OPENAI_API_KEY": "sk-test"},
		)

		levels := r.CurrentAgentThinkingLevels(t.Context())
		assert.NotEmpty(t, levels)
		assert.Contains(t, levels, effort.High)
		assert.NotContains(t, levels, effort.Max, "gpt-5 tops out below max")
	})

	t.Run("non-reasoning model is nil", func(t *testing.T) {
		t.Parallel()
		r := newThinkingRuntimeWithRouter(
			latest.ModelConfig{Provider: "openai", Model: "gpt-4o"},
			map[string]string{"OPENAI_API_KEY": "sk-test"},
		)

		assert.Nil(t, r.CurrentAgentThinkingLevels(t.Context()))
	})

	t.Run("nil modelSwitcherCfg is nil", func(t *testing.T) {
		t.Parallel()
		root := agent.New("root", "test")
		tm := team.New(team.WithAgents(root))
		r := &LocalRuntime{team: tm, agents: newAgentRouter(tm, "root")}

		assert.Nil(t, r.CurrentAgentThinkingLevels(t.Context()))
	})

	t.Run("matches the levels SetAgentThinkingLevel validates against", func(t *testing.T) {
		t.Parallel()
		r := newThinkingRuntimeWithRouter(
			latest.ModelConfig{Provider: "anthropic", Model: "claude-opus-4-7"},
			map[string]string{"ANTHROPIC_API_KEY": "sk-test"},
		)

		levels := r.CurrentAgentThinkingLevels(t.Context())
		require.Contains(t, levels, effort.Max, "opus 4.7 top tier")

		// Every level CurrentAgentThinkingLevels reports must be one
		// SetAgentThinkingLevel actually accepts -- the single-source-of-truth
		// guarantee #3731 depends on.
		for _, level := range levels {
			_, err := r.SetAgentThinkingLevel(t.Context(), "root", level)
			assert.NoError(t, err, "level %q reported as supported but rejected", level)
		}
	})
}

func newHarnessThinkingRuntime(cfg *latest.HarnessConfig) (*LocalRuntime, *agent.Agent) {
	root := agent.New("root", "test", agent.WithHarness(cfg))
	tm := team.New(team.WithAgents(root))
	r := &LocalRuntime{team: tm, agents: newAgentRouter(tm, "root"), models: modelSwitcher{cfg: &modelcatalog.Config{}}}
	r.models.init(r.modelSwitcherDeps())
	return r, root
}

// A Claude Code harness agent has no models, but its effort reaches the CLI's
// --effort flag: /effort and Shift+Tab switch it like a model's level.
func TestHarnessAgentThinkingLevels(t *testing.T) {
	t.Parallel()

	allEfforts := []effort.Level{effort.Low, effort.Medium, effort.High, effort.XHigh, effort.Max}

	t.Run("unset effort shows adaptive and cycling starts at low", func(t *testing.T) {
		t.Parallel()
		r, root := newHarnessThinkingRuntime(&latest.HarnessConfig{Type: "claude-code"})

		// Read-only thinking labels do not require WithModelSwitcherConfig.
		noSwitcherAgent := agent.New("a", "", agent.WithHarness(&latest.HarnessConfig{Type: "claude-code", Effort: "high"}))
		noSwitcher := &LocalRuntime{team: team.New(team.WithAgents(noSwitcherAgent))}
		noSwitcher.models.init(noSwitcher.modelSwitcherDeps())
		assert.Equal(t, "high", noSwitcher.models.agentThinkingLabel(t.Context(), noSwitcherAgent))

		assert.Equal(t, allEfforts, r.CurrentAgentThinkingLevels(t.Context()))
		assert.Equal(t, "adaptive", r.models.agentThinkingLabel(t.Context(), root))

		level, err := r.CycleAgentThinkingLevel(t.Context(), "root")
		require.NoError(t, err)
		assert.Equal(t, effort.Low, level)
		level, err = r.CycleAgentThinkingLevel(t.Context(), "root")
		require.NoError(t, err)
		assert.Equal(t, effort.Medium, level)
		assert.Equal(t, "medium", root.Harness().Effort)
		assert.Equal(t, "medium", r.models.agentThinkingLabel(t.Context(), root))
	})

	t.Run("configured effort cycles from its level and wraps", func(t *testing.T) {
		t.Parallel()
		r, root := newHarnessThinkingRuntime(&latest.HarnessConfig{Type: "command-code", Effort: "max"})
		assert.Equal(t, "max", r.models.agentThinkingLabel(t.Context(), root))

		level, err := r.CycleAgentThinkingLevel(t.Context(), "root")
		require.NoError(t, err)
		assert.Equal(t, effort.Low, level)
	})

	t.Run("set accepts the CLI efforts only", func(t *testing.T) {
		t.Parallel()
		r, root := newHarnessThinkingRuntime(&latest.HarnessConfig{Type: "claude-code", Model: "opus", Effort: "low"})

		level, err := r.SetAgentThinkingLevel(t.Context(), "root", effort.XHigh)
		require.NoError(t, err)
		assert.Equal(t, effort.XHigh, level)
		assert.Equal(t, latest.HarnessConfig{Type: "claude-code", Model: "opus", Effort: "xhigh"}, *root.Harness())

		_, err = r.SetAgentThinkingLevel(t.Context(), "root", effort.None)
		require.ErrorContains(t, err, "not supported")
		assert.Equal(t, "xhigh", root.Harness().Effort)
	})

	t.Run("antigravity uses EffortResolver capabilities", func(t *testing.T) {
		t.Parallel()
		root := agent.New("root", "test", agent.WithHarness(&latest.HarnessConfig{Type: "antigravity", Model: "gemini-4-hydrogen-high"}))
		tm := team.New(team.WithAgents(root))
		factory := harness.Factory(func(cfg *latest.HarnessConfig) (harness.Provider, error) {
			cur := effort.Level(cfg.Effort)
			if cur == "" && cfg.Model == "gemini-4-hydrogen-high" {
				cur = effort.High
			}
			return stubEffortHarnessProvider{
				caps: harness.EffortCapabilities{
					Levels:  []effort.Level{effort.Low, effort.Medium, effort.High},
					Current: cur,
				},
			}, nil
		})
		r, err := NewLocalRuntime(
			t.Context(),
			tm,
			WithSessionCompaction(false),
			WithModelStore(mockModelStore{}),
			WithModelSwitcherConfig(&modelcatalog.Config{}),
			WithHarnessFactory(factory),
		)
		require.NoError(t, err)

		assert.Equal(t, "high", r.models.agentThinkingLabel(t.Context(), root))
		assert.Equal(t, []effort.Level{effort.Low, effort.Medium, effort.High}, r.CurrentAgentThinkingLevels(t.Context()))

		level, err := r.CycleAgentThinkingLevel(t.Context(), "root")
		require.NoError(t, err)
		assert.Equal(t, effort.Low, level)

		_, err = r.SetAgentThinkingLevel(t.Context(), "root", effort.XHigh)
		require.ErrorContains(t, err, "not supported")
	})

	t.Run("antigravity fails closed when resolver errors, returns empty, or is absent", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name string
			p    harness.Provider
		}{
			{name: "no resolver", p: stubPlainHarnessProvider{}},
			{name: "empty levels", p: stubEffortHarnessProvider{}},
			{name: "error", p: stubEffortHarnessProvider{err: errors.New("agy failed")}},
		} {
			root := agent.New("root", "test", agent.WithHarness(&latest.HarnessConfig{Type: "antigravity", Model: "gemini-4-hydrogen"}))
			tm := team.New(team.WithAgents(root))
			factory := harness.Factory(func(*latest.HarnessConfig) (harness.Provider, error) { return tc.p, nil })
			r := &LocalRuntime{
				team:           tm,
				agents:         newAgentRouter(tm, "root"),
				models:         modelSwitcher{cfg: &modelcatalog.Config{}},
				harnessFactory: &factory,
			}
			r.models.init(r.modelSwitcherDeps())

			_, err := r.CycleAgentThinkingLevel(t.Context(), "root")
			require.ErrorIs(t, err, ErrUnsupported, tc.name)
			assert.Empty(t, r.models.agentThinkingLabel(t.Context(), root), tc.name)
		}
	})

	t.Run("antigravity non-blocking label and startup TeamInfo refresh", func(t *testing.T) {
		t.Parallel()
		root := agent.New("root", "test", agent.WithHarness(&latest.HarnessConfig{Type: "antigravity", Model: "gemini-4-hydrogen-high"}))
		tm := team.New(team.WithAgents(root))
		var warmed atomic.Bool
		factory := harness.Factory(func(cfg *latest.HarnessConfig) (harness.Provider, error) {
			return stubEffortHarnessProvider{
				resolve: func(ctx context.Context) (harness.EffortCapabilities, error) {
					if harness.NonBlockingDiscovery(ctx) && !warmed.Load() {
						return harness.EffortCapabilities{}, harness.ErrDiscoveryPending
					}
					warmed.Store(true)
					return harness.EffortCapabilities{
						Levels:  []effort.Level{effort.Low, effort.Medium, effort.High},
						Current: effort.High,
					}, nil
				},
			}, nil
		})
		r, err := NewLocalRuntime(
			t.Context(),
			tm,
			WithSessionCompaction(false),
			WithModelStore(mockModelStore{}),
			WithModelSwitcherConfig(&modelcatalog.Config{}),
			WithHarnessFactory(factory),
		)
		require.NoError(t, err)

		assert.Empty(t, r.models.harnessThinkingLabel(t.Context(), root.Harness()))

		var emitted []Event
		r.EmitStartupInfo(t.Context(), session.New(), funcSink(func(ev Event) { emitted = append(emitted, ev) }))
		var teamEvents []*TeamInfoEvent
		for _, ev := range emitted {
			if te, ok := ev.(*TeamInfoEvent); ok {
				teamEvents = append(teamEvents, te)
			}
		}
		require.Len(t, teamEvents, 2)
		assert.Equal(t, "root", teamEvents[0].CurrentAgent)
		assert.Empty(t, teamEvents[0].AvailableAgents[0].Thinking)
		assert.Empty(t, teamEvents[1].CurrentAgent)
		assert.Equal(t, "high", teamEvents[1].AvailableAgents[0].Thinking)
	})

	t.Run("startup TeamInfo refreshes when discovery completes right after initial snapshot", func(t *testing.T) {
		t.Parallel()
		root := agent.New("root", "test", agent.WithHarness(&latest.HarnessConfig{Type: "antigravity", Model: "gemini-4-hydrogen-high"}))
		tm := team.New(team.WithAgents(root))
		var calls atomic.Int32
		var seenBlockingForCurrent atomic.Bool
		factory := harness.Factory(func(cfg *latest.HarnessConfig) (harness.Provider, error) {
			return stubEffortHarnessProvider{
				resolve: func(ctx context.Context) (harness.EffortCapabilities, error) {
					if calls.Add(1) == 1 && harness.NonBlockingDiscovery(ctx) {
						return harness.EffortCapabilities{}, harness.ErrDiscoveryPending
					}
					if !harness.NonBlockingDiscovery(ctx) {
						seenBlockingForCurrent.Store(true)
					}
					return harness.EffortCapabilities{
						Levels:  []effort.Level{effort.Low, effort.Medium, effort.High},
						Current: effort.High,
					}, nil
				},
			}, nil
		})
		r, err := NewLocalRuntime(
			t.Context(),
			tm,
			WithSessionCompaction(false),
			WithModelStore(mockModelStore{}),
			WithModelSwitcherConfig(&modelcatalog.Config{}),
			WithHarnessFactory(factory),
		)
		require.NoError(t, err)

		var emitted []Event
		r.EmitStartupInfo(t.Context(), session.New(), funcSink(func(ev Event) { emitted = append(emitted, ev) }))
		var teamEvents []*TeamInfoEvent
		for _, ev := range emitted {
			if te, ok := ev.(*TeamInfoEvent); ok {
				teamEvents = append(teamEvents, te)
			}
		}
		require.Len(t, teamEvents, 2)
		assert.Empty(t, teamEvents[0].AvailableAgents[0].Thinking)
		assert.Empty(t, teamEvents[1].CurrentAgent)
		assert.Equal(t, "high", teamEvents[1].AvailableAgents[0].Thinking)

		// CurrentAgentThinkingLevels always uses non-blocking discovery even with a plain context.
		seenBlockingForCurrent.Store(false)
		assert.Equal(t, []effort.Level{effort.Low, effort.Medium, effort.High}, r.CurrentAgentThinkingLevels(t.Context()))
		assert.False(t, seenBlockingForCurrent.Load())
	})

	t.Run("EmitAgentInfo and RunStream refresh TeamInfo when discovery was pending", func(t *testing.T) {
		t.Parallel()
		var resolved atomic.Bool
		var runCalls atomic.Int32
		root := agent.New("root", "test", agent.WithHarness(&latest.HarnessConfig{Type: "antigravity", Model: "gemini-4-hydrogen-high"}))
		tm := team.New(team.WithAgents(root))
		factory := harness.Factory(func(cfg *latest.HarnessConfig) (harness.Provider, error) {
			return stubEffortHarnessProvider{
				resolve: func(ctx context.Context) (harness.EffortCapabilities, error) {
					if harness.NonBlockingDiscovery(ctx) && !resolved.Load() {
						return harness.EffortCapabilities{}, harness.ErrDiscoveryPending
					}
					resolved.Store(true)
					return harness.EffortCapabilities{
						Levels:  []effort.Level{effort.Low, effort.Medium, effort.High},
						Current: effort.High,
					}, nil
				},
				onRun: func() {
					if runCalls.Add(1) == 1 {
						// Simulate post-invalidation discovery becoming ready after the turn starts.
						resolved.Store(true)
					}
				},
			}, nil
		})
		r, err := NewLocalRuntime(
			t.Context(),
			tm,
			WithSessionCompaction(false),
			WithModelStore(mockModelStore{}),
			WithModelSwitcherConfig(&modelcatalog.Config{}),
			WithHarnessFactory(factory),
		)
		require.NoError(t, err)

		var emitted []Event
		// Even when caller passes a non-blocking context (e.g. App.refreshAgentInfo after
		// an effort change), EmitAgentInfo clears the marker for its background follow-up.
		r.EmitAgentInfo(harness.WithNonBlockingDiscovery(t.Context()), funcSink(func(ev Event) { emitted = append(emitted, ev) }))
		var teamEvents []*TeamInfoEvent
		for _, ev := range emitted {
			if te, ok := ev.(*TeamInfoEvent); ok {
				teamEvents = append(teamEvents, te)
			}
		}
		require.Len(t, teamEvents, 2)
		assert.Empty(t, teamEvents[0].AvailableAgents[0].Thinking)
		assert.Empty(t, teamEvents[1].CurrentAgent)
		assert.Equal(t, "high", teamEvents[1].AvailableAgents[0].Thinking)

		// Reset discovery to pending and run a turn; RunStream must also emit a refreshed TeamInfo.
		resolved.Store(false)
		teamEvents = nil
		for ev := range r.RunStream(t.Context(), session.New(session.WithUserMessage("hi"))) {
			if te, ok := ev.(*TeamInfoEvent); ok {
				teamEvents = append(teamEvents, te)
			}
		}
		require.Len(t, teamEvents, 2)
		assert.Empty(t, teamEvents[0].AvailableAgents[0].Thinking)
		assert.Empty(t, teamEvents[1].CurrentAgent)
		assert.Equal(t, "high", teamEvents[1].AvailableAgents[0].Thinking)
	})

	t.Run("refreshPendingHarnesses awaits replacement discovery after cache invalidation", func(t *testing.T) {
		t.Parallel()
		root := agent.New("root", "test", agent.WithHarness(&latest.HarnessConfig{Type: "antigravity", Model: "gemini-4-hydrogen-high"}))
		tm := team.New(team.WithAgents(root))
		var blockingCalls atomic.Int32
		var replacementCached atomic.Bool
		factory := harness.Factory(func(cfg *latest.HarnessConfig) (harness.Provider, error) {
			return stubEffortHarnessProvider{
				resolve: func(ctx context.Context) (harness.EffortCapabilities, error) {
					caps := harness.EffortCapabilities{
						Levels:  []effort.Level{effort.Low, effort.Medium, effort.High},
						Current: effort.High,
					}
					if harness.NonBlockingDiscovery(ctx) {
						if !replacementCached.Load() {
							return harness.EffortCapabilities{}, harness.ErrDiscoveryPending
						}
						return caps, nil
					}
					if blockingCalls.Add(1) == 2 {
						replacementCached.Store(true)
					}
					return caps, nil
				},
			}, nil
		})
		r, err := NewLocalRuntime(
			t.Context(),
			tm,
			WithSessionCompaction(false),
			WithModelStore(mockModelStore{}),
			WithModelSwitcherConfig(&modelcatalog.Config{}),
			WithHarnessFactory(factory),
		)
		require.NoError(t, err)

		var emitted []Event
		r.EmitStartupInfo(t.Context(), session.New(), funcSink(func(ev Event) { emitted = append(emitted, ev) }))
		var teamEvents []*TeamInfoEvent
		for _, ev := range emitted {
			if te, ok := ev.(*TeamInfoEvent); ok {
				teamEvents = append(teamEvents, te)
			}
		}
		require.Len(t, teamEvents, 2)
		assert.Empty(t, teamEvents[0].AvailableAgents[0].Thinking)
		assert.Empty(t, teamEvents[1].CurrentAgent)
		assert.Equal(t, "high", teamEvents[1].AvailableAgents[0].Thinking)
		assert.Equal(t, int32(2), blockingCalls.Load())
	})

	t.Run("refreshPendingHarnesses rebuilds fresh snapshot when replacement discovery fails", func(t *testing.T) {
		t.Parallel()
		root := agent.New("root", "test", agent.WithHarness(&latest.HarnessConfig{Type: "antigravity", Model: "gemini-4-hydrogen-high"}))
		helper := agent.New("helper", "helper", agent.WithHarness(&latest.HarnessConfig{Type: "codex", Effort: "low"}))
		tm := team.New(team.WithAgents(root, helper))
		var blockingCalls atomic.Int32
		factory := harness.Factory(func(cfg *latest.HarnessConfig) (harness.Provider, error) {
			if cfg.Type == "codex" {
				return stubEffortHarnessProvider{
					caps: harness.EffortCapabilities{
						Levels:  []effort.Level{effort.Low, effort.Medium, effort.High, effort.XHigh},
						Current: effort.Level(cfg.Effort),
					},
				}, nil
			}
			return stubEffortHarnessProvider{
				resolve: func(ctx context.Context) (harness.EffortCapabilities, error) {
					if harness.NonBlockingDiscovery(ctx) {
						return harness.EffortCapabilities{}, harness.ErrDiscoveryPending
					}
					if blockingCalls.Add(1) == 1 {
						return harness.EffortCapabilities{
							Levels:  []effort.Level{effort.Low, effort.Medium, effort.High},
							Current: effort.High,
						}, nil
					}
					helper.SetHarnessEffort("xhigh")
					return harness.EffortCapabilities{}, errors.New("replacement discovery failed")
				},
			}, nil
		})
		r, err := NewLocalRuntime(
			t.Context(),
			tm,
			WithSessionCompaction(false),
			WithModelStore(mockModelStore{}),
			WithModelSwitcherConfig(&modelcatalog.Config{}),
			WithHarnessFactory(factory),
		)
		require.NoError(t, err)

		var emitted []Event
		r.EmitStartupInfo(t.Context(), session.New(), funcSink(func(ev Event) { emitted = append(emitted, ev) }))
		var teamEvents []*TeamInfoEvent
		for _, ev := range emitted {
			if te, ok := ev.(*TeamInfoEvent); ok {
				teamEvents = append(teamEvents, te)
			}
		}
		require.Len(t, teamEvents, 2)
		require.Len(t, teamEvents[0].AvailableAgents, 2)
		assert.Empty(t, teamEvents[0].AvailableAgents[0].Thinking)
		assert.Equal(t, "low", teamEvents[0].AvailableAgents[1].Thinking)
		require.Len(t, teamEvents[1].AvailableAgents, 2)
		assert.Empty(t, teamEvents[1].CurrentAgent)
		assert.Empty(t, teamEvents[1].AvailableAgents[0].Thinking)
		assert.Equal(t, "xhigh", teamEvents[1].AvailableAgents[1].Thinking)
	})

	t.Run("runStreamLoop bounds pending harness refresh delivery when consumer abandons channel", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			var resolved atomic.Bool
			var blockingOnce sync.Once
			var runOnce sync.Once
			blockingStarted := make(chan struct{})
			releaseDiscovery := make(chan struct{})
			turnRan := make(chan struct{})

			root := agent.New("root", "test", agent.WithHarness(&latest.HarnessConfig{Type: "antigravity", Model: "gemini-4-hydrogen-high"}))
			tm := team.New(team.WithAgents(root))
			factory := harness.Factory(func(cfg *latest.HarnessConfig) (harness.Provider, error) {
				return stubEffortHarnessProvider{
					resolve: func(ctx context.Context) (harness.EffortCapabilities, error) {
						if harness.NonBlockingDiscovery(ctx) && !resolved.Load() {
							return harness.EffortCapabilities{}, harness.ErrDiscoveryPending
						}
						if !harness.NonBlockingDiscovery(ctx) {
							blockingOnce.Do(func() { close(blockingStarted) })
							<-releaseDiscovery
							resolved.Store(true)
						}
						return harness.EffortCapabilities{
							Levels:  []effort.Level{effort.Low, effort.Medium, effort.High},
							Current: effort.High,
						}, nil
					},
					onRun: func() {
						runOnce.Do(func() { close(turnRan) })
					},
				}, nil
			})
			r, err := NewLocalRuntime(
				t.Context(),
				tm,
				WithSessionCompaction(false),
				WithModelStore(mockModelStore{}),
				WithModelSwitcherConfig(&modelcatalog.Config{}),
				WithHarnessFactory(factory),
			)
			require.NoError(t, err)
			const timeout = 50 * time.Millisecond
			r.streamStoppedDeliveryTimeout = timeout

			sess := session.New(session.WithUserMessage("hi"))
			events := make(chan Event, defaultEventChannelCapacity)
			entry := r.registerLiveSessionWithIdleRetry(sess, defaultIdleStreamRetryPolicy())

			loopDone := make(chan struct{})
			go func() {
				defer close(loopDone)
				r.runStreamLoop(t.Context(), sess, entry, nil, events, nil)
			}()

			<-blockingStarted
			<-turnRan
			synctest.Wait()

		fillLoop:
			for {
				select {
				case events <- Error("fill"):
				default:
					break fillLoop
				}
			}

			start := time.Now()
			close(releaseDiscovery)

			select {
			case <-loopDone:
			case <-time.After(2*timeout + 2*time.Second):
				t.Fatal("runStreamLoop deadlocked waiting for abandoned events channel during harness refresh")
			}
			assert.GreaterOrEqual(t, time.Since(start), timeout)
			for range events {
			}
			assert.False(t, r.liveSessions.hasEntries())
		})
	})

	t.Run("codex exposes low through xhigh", func(t *testing.T) {
		t.Parallel()
		r, root := newHarnessThinkingRuntime(&latest.HarnessConfig{Type: "codex"})

		assert.Equal(t, []effort.Level{effort.Low, effort.Medium, effort.High, effort.XHigh}, r.CurrentAgentThinkingLevels(t.Context()))
		assert.Equal(t, "adaptive", r.models.agentThinkingLabel(t.Context(), root))

		level, err := r.SetAgentThinkingLevel(t.Context(), "root", effort.XHigh)
		require.NoError(t, err)
		assert.Equal(t, effort.XHigh, level)
		assert.Equal(t, "xhigh", root.Harness().Effort)

		_, err = r.SetAgentThinkingLevel(t.Context(), "root", effort.Max)
		require.ErrorContains(t, err, "not supported")
	})

	t.Run("pi exposes none through max and displays off for none", func(t *testing.T) {
		t.Parallel()
		r, root := newHarnessThinkingRuntime(&latest.HarnessConfig{Type: "pi", Effort: "none"})

		want := []effort.Level{effort.None, effort.Minimal, effort.Low, effort.Medium, effort.High, effort.XHigh, effort.Max}
		assert.Equal(t, want, r.CurrentAgentThinkingLevels(t.Context()))
		assert.Equal(t, "off", r.models.agentThinkingLabel(t.Context(), root))

		level, err := r.CycleAgentThinkingLevel(t.Context(), "root")
		require.NoError(t, err)
		assert.Equal(t, effort.Minimal, level)
		assert.Equal(t, "minimal", r.models.agentThinkingLabel(t.Context(), root))
	})

	t.Run("harness without an effort flag is unsupported", func(t *testing.T) {
		t.Parallel()
		r, root := newHarnessThinkingRuntime(&latest.HarnessConfig{Type: "opencode"})

		_, err := r.CycleAgentThinkingLevel(t.Context(), "root")
		require.ErrorIs(t, err, ErrUnsupported)
		assert.Nil(t, r.CurrentAgentThinkingLevels(t.Context()))
		assert.Empty(t, r.models.agentThinkingLabel(t.Context(), root))
	})
}

// TestSetAgentThinkingLevel_NoneSurvivesOnGPT56 is the regression test for
// the gpt-5.6+ "none" gating: cycling an agent's model to None on a model
// with a real API-level none effort must produce a provider whose config
// still carries an explicit ThinkingBudget{Effort: "none"} (not nil), so the
// value actually reaches the OpenAI client instead of silently reverting to
// the model's default effort. Older OpenAI models (no none effort) keep the
// existing nil-normalize behavior.
func TestSetAgentThinkingLevel_NoneSurvivesOnGPT56(t *testing.T) {
	t.Parallel()

	t.Run("gpt-5.6 preserves explicit none", func(t *testing.T) {
		t.Parallel()
		model := newConfigProvider(latest.ModelConfig{Provider: "openai", Model: "gpt-5.6", ThinkingBudget: &latest.ThinkingBudget{Effort: "high"}})
		root := agent.New("root", "test", agent.WithModel(model))
		r := &LocalRuntime{
			team: team.New(team.WithAgents(root)),
			models: modelSwitcher{cfg: &modelcatalog.Config{
				ProviderRegistry: testProviderRegistry(),
				EnvProvider:      environment.NewMapEnvProvider(map[string]string{"OPENAI_API_KEY": "sk-test"}),
			}},
		}
		r.models.init(r.modelSwitcherDeps())

		level, err := r.SetAgentThinkingLevel(t.Context(), "root", effort.None)
		require.NoError(t, err)
		assert.Equal(t, effort.None, level)

		override := root.Model(t.Context())
		require.NotNil(t, override)
		budget := override.BaseConfig().ModelConfig.ThinkingBudget
		require.NotNil(t, budget, "gpt-5.6 has a real API none effort; the budget must survive provider construction")
		assert.Equal(t, "none", budget.Effort)
	})

	t.Run("gpt-5.2 normalizes none to nil", func(t *testing.T) {
		t.Parallel()
		model := newConfigProvider(latest.ModelConfig{Provider: "openai", Model: "gpt-5.2", ThinkingBudget: &latest.ThinkingBudget{Effort: "high"}})
		root := agent.New("root", "test", agent.WithModel(model))
		r := &LocalRuntime{
			team: team.New(team.WithAgents(root)),
			models: modelSwitcher{cfg: &modelcatalog.Config{
				ProviderRegistry: testProviderRegistry(),
				EnvProvider:      environment.NewMapEnvProvider(map[string]string{"OPENAI_API_KEY": "sk-test"}),
			}},
		}
		r.models.init(r.modelSwitcherDeps())

		level, err := r.SetAgentThinkingLevel(t.Context(), "root", effort.None)
		require.NoError(t, err)
		assert.Equal(t, effort.None, level)

		override := root.Model(t.Context())
		require.NotNil(t, override)
		assert.Nil(t, override.BaseConfig().ModelConfig.ThinkingBudget, "gpt-5.2 has no API none effort; it must keep the nil-normalize behavior")
	})
}

// TestCycleAgentThinkingLevel_PerModelTopTier verifies that cycling only
// offers the top effort tiers to the Claude models whose API accepts them.
func TestCycleAgentThinkingLevel_PerModelTopTier(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		modelID   string
		wantCycle []effort.Level
	}{
		{
			name:      "sonnet 4.5 never reaches xhigh or max",
			modelID:   "claude-sonnet-4-5",
			wantCycle: []effort.Level{effort.Low, effort.Medium, effort.High, effort.None},
		},
		{
			name:      "opus 4.5 never reaches xhigh or max",
			modelID:   "claude-opus-4-5",
			wantCycle: []effort.Level{effort.Low, effort.Medium, effort.High, effort.None},
		},
		{
			name:      "sonnet 4.6 reaches max but not xhigh",
			modelID:   "claude-sonnet-4-6",
			wantCycle: []effort.Level{effort.Low, effort.Medium, effort.High, effort.Max, effort.None},
		},
		{
			name:      "opus 4.6 reaches max but not xhigh",
			modelID:   "claude-opus-4-6",
			wantCycle: []effort.Level{effort.Low, effort.Medium, effort.High, effort.Max, effort.None},
		},
		{
			name:      "opus 4.7 reaches both xhigh and max",
			modelID:   "claude-opus-4-7",
			wantCycle: []effort.Level{effort.Low, effort.Medium, effort.High, effort.XHigh, effort.Max, effort.None},
		},
		{
			name:      "opus 4.8 reaches both xhigh and max",
			modelID:   "claude-opus-4-8",
			wantCycle: []effort.Level{effort.Low, effort.Medium, effort.High, effort.XHigh, effort.Max, effort.None},
		},
		{
			name:      "fable 5 reaches both xhigh and max",
			modelID:   "claude-fable-5",
			wantCycle: []effort.Level{effort.Low, effort.Medium, effort.High, effort.XHigh, effort.Max, effort.None},
		},
		{
			name:      "mythos 5 reaches both xhigh and max",
			modelID:   "claude-mythos-5",
			wantCycle: []effort.Level{effort.Low, effort.Medium, effort.High, effort.XHigh, effort.Max, effort.None},
		},
		{
			name:      "mythos preview reaches max but not xhigh",
			modelID:   "claude-mythos-preview",
			wantCycle: []effort.Level{effort.Low, effort.Medium, effort.High, effort.Max, effort.None},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			model := newConfigProvider(latest.ModelConfig{Provider: "anthropic", Model: tt.modelID})
			root := agent.New("root", "test", agent.WithModel(model))
			r := &LocalRuntime{
				team: team.New(team.WithAgents(root)),
				models: modelSwitcher{cfg: &modelcatalog.Config{
					ProviderRegistry: testProviderRegistry(),
					EnvProvider:      environment.NewMapEnvProvider(map[string]string{"ANTHROPIC_API_KEY": "sk-test"}),
				}},
			}
			r.models.init(r.modelSwitcherDeps())

			// Walk one full cycle starting from None and record every level.
			var got []effort.Level
			for range tt.wantCycle {
				level, err := r.CycleAgentThinkingLevel(t.Context(), "root")
				require.NoError(t, err)
				got = append(got, level)
			}
			assert.Equal(t, tt.wantCycle, got)
		})
	}
}

func TestCycleAgentThinkingLevel_Gemini4(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		modelID   string
		wantCycle []effort.Level
	}{
		{
			name:      "gemini 4 hydrogen drops minimal and reaches xhigh",
			modelID:   "gemini-4-hydrogen",
			wantCycle: []effort.Level{effort.Low, effort.Medium, effort.High, effort.XHigh, effort.None},
		},
		{
			name:      "gemini 4 neon drops minimal and reaches xhigh",
			modelID:   "gemini-4-neon",
			wantCycle: []effort.Level{effort.Low, effort.Medium, effort.High, effort.XHigh, effort.None},
		},
		{
			name:      "gemini 4 carbon drops minimal and tops out at high",
			modelID:   "gemini-4-carbon",
			wantCycle: []effort.Level{effort.Low, effort.Medium, effort.High, effort.None},
		},
		{
			name:      "gemini 4 argon drops minimal and tops out at high",
			modelID:   "gemini-4-argon",
			wantCycle: []effort.Level{effort.Low, effort.Medium, effort.High, effort.None},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			model := newConfigProvider(latest.ModelConfig{Provider: "google", Model: tt.modelID})
			root := agent.New("root", "test", agent.WithModel(model))
			r := &LocalRuntime{
				team: team.New(team.WithAgents(root)),
				models: modelSwitcher{cfg: &modelcatalog.Config{
					ProviderRegistry: testProviderRegistry(),
					EnvProvider:      environment.NewMapEnvProvider(map[string]string{"GOOGLE_API_KEY": "test-key"}),
				}},
			}
			r.models.init(r.modelSwitcherDeps())

			var got []effort.Level
			for range tt.wantCycle {
				level, err := r.CycleAgentThinkingLevel(t.Context(), "root")
				require.NoError(t, err)
				got = append(got, level)
			}
			assert.Equal(t, tt.wantCycle, got)
		})
	}
}

// TestCycleAgentThinkingLevel_VercelQualifiedGPT56 is the runtime regression
// test for the second-review Vercel finding: the exact default from
// pkg/config/auto.go ("vercel" provider, "openai/gpt-5.6-sol" model) must
// cycle through the full gpt-5.6 ladder — including xhigh and max — even
// though the provider name itself ("vercel") is not "openai". Minimal is
// skipped: gpt-5.6 drops it.
func TestCycleAgentThinkingLevel_VercelQualifiedGPT56(t *testing.T) {
	t.Parallel()

	model := newConfigProvider(latest.ModelConfig{Provider: "vercel", Model: "openai/gpt-5.6-sol"})
	root := agent.New("root", "test", agent.WithModel(model))
	r := &LocalRuntime{
		team: team.New(team.WithAgents(root)),
		models: modelSwitcher{cfg: &modelcatalog.Config{
			ProviderRegistry: testProviderRegistry(),
			EnvProvider:      environment.NewMapEnvProvider(map[string]string{"AI_GATEWAY_API_KEY": "vck-test"}),
		}},
	}
	r.models.init(r.modelSwitcherDeps())

	wantCycle := []effort.Level{effort.Low, effort.Medium, effort.High, effort.XHigh, effort.Max, effort.None}
	var got []effort.Level
	for range wantCycle {
		level, err := r.CycleAgentThinkingLevel(t.Context(), "root")
		require.NoError(t, err)
		got = append(got, level)
	}
	assert.Equal(t, wantCycle, got)
}

// TestSetAgentThinkingLevel_VercelQualifiedGPT56Max verifies that "max" is
// accepted (not rejected as unsupported) for the exact Vercel default model,
// and that the resulting override still carries the "vercel" provider and
// the "openai/" qualified model id.
func TestSetAgentThinkingLevel_VercelQualifiedGPT56Max(t *testing.T) {
	t.Parallel()

	model := newConfigProvider(latest.ModelConfig{Provider: "vercel", Model: "openai/gpt-5.6-sol"})
	root := agent.New("root", "test", agent.WithModel(model))
	r := &LocalRuntime{
		team: team.New(team.WithAgents(root)),
		models: modelSwitcher{cfg: &modelcatalog.Config{
			ProviderRegistry: testProviderRegistry(),
			EnvProvider:      environment.NewMapEnvProvider(map[string]string{"AI_GATEWAY_API_KEY": "vck-test"}),
		}},
	}
	r.models.init(r.modelSwitcherDeps())

	level, err := r.SetAgentThinkingLevel(t.Context(), "root", effort.Max)
	require.NoError(t, err)
	assert.Equal(t, effort.Max, level)

	override := root.Model(t.Context())
	require.NotNil(t, override)
	cfg := override.BaseConfig().ModelConfig
	assert.Equal(t, "vercel", cfg.Provider)
	assert.Equal(t, "openai/gpt-5.6-sol", cfg.Model)
	require.NotNil(t, cfg.ThinkingBudget)
	assert.Equal(t, "max", cfg.ThinkingBudget.Effort)
}

func TestIsInlineAlloySpec(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		modelRef string
		want     bool
	}{
		{
			name:     "single inline model",
			modelRef: "openai/gpt-4o",
			want:     false,
		},
		{
			name:     "two inline models",
			modelRef: "openai/gpt-4o,anthropic/claude-sonnet-4-0",
			want:     true,
		},
		{
			name:     "three inline models",
			modelRef: "openai/gpt-4o,anthropic/claude-sonnet-4-0,google/gemini-2.0-flash",
			want:     true,
		},
		{
			name:     "with spaces",
			modelRef: "openai/gpt-4o, anthropic/claude-sonnet-4-0",
			want:     true,
		},
		{
			name:     "named model (no slash)",
			modelRef: "my_fast_model",
			want:     false,
		},
		{
			name:     "comma separated named models (not inline alloy)",
			modelRef: "fast_model,smart_model",
			want:     false,
		},
		{
			name:     "mixed named and inline",
			modelRef: "fast_model,openai/gpt-4o",
			want:     false, // "fast_model" doesn't contain "/" so it's not an inline alloy
		},
		{
			name:     "empty string",
			modelRef: "",
			want:     false,
		},
		{
			name:     "just commas",
			modelRef: ",,",
			want:     false, // No valid parts after trimming
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := isInlineAlloySpec(tt.modelRef)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestResolveModelRef_RejectsAlloyConfig(t *testing.T) {
	t.Parallel()

	r := &LocalRuntime{
		models: modelSwitcher{cfg: &modelcatalog.Config{
			ProviderRegistry: testProviderRegistry(),
			Models: map[string]latest.ModelConfig{
				// Alloy config: no provider, comma-separated models
				"alloy_model": {Model: "openai/gpt-4o,anthropic/claude-sonnet-4-0"},
			},
		}},
	}

	_, err := r.models.resolveModelRef(t.Context(), "alloy_model")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "alloy")
}

func TestResolveModelRef_NilConfig(t *testing.T) {
	t.Parallel()

	r := &LocalRuntime{}

	_, err := r.models.resolveModelRef(t.Context(), "openai/gpt-4o")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not configured")
}

func TestResolveModelRef_InvalidFormat(t *testing.T) {
	t.Parallel()

	r := &LocalRuntime{
		models: modelSwitcher{cfg: &modelcatalog.Config{
			ProviderRegistry: testProviderRegistry(),
			Models:           map[string]latest.ModelConfig{},
		}},
	}

	tests := []struct {
		name     string
		modelRef string
	}{
		{"no slash", "invalid"},
		{"empty provider", "/model"},
		{"empty model", "provider/"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := r.models.resolveModelRef(t.Context(), tt.modelRef)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "invalid model reference")
		})
	}
}

func TestDecorateModelChoices(t *testing.T) {
	t.Parallel()

	t.Run("default marked current when no override is set", func(t *testing.T) {
		t.Parallel()
		got := modelcatalog.DecorateModelChoices(
			[]modelcatalog.ModelChoice{
				{Name: "default", Ref: "openai/gpt-4o-mini", IsDefault: true},
				{Name: "other", Ref: "openai/gpt-4o"},
			},
			"",
			nil,
		)
		require.Len(t, got, 2)
		assert.True(t, got[0].IsCurrent, "the IsDefault model must be marked IsCurrent when no override is set")
		assert.False(t, got[1].IsCurrent)
	})

	t.Run("override matching a known choice marks it current", func(t *testing.T) {
		t.Parallel()
		got := modelcatalog.DecorateModelChoices(
			[]modelcatalog.ModelChoice{
				{Name: "default", Ref: "openai/gpt-4o-mini", IsDefault: true},
				{Name: "other", Ref: "openai/gpt-4o"},
			},
			"openai/gpt-4o",
			nil,
		)
		require.Len(t, got, 2)
		assert.False(t, got[0].IsCurrent, "default must not be marked current when an override is active")
		assert.True(t, got[1].IsCurrent)
	})

	t.Run("synthesizes choice for inline override not in list", func(t *testing.T) {
		t.Parallel()
		got := modelcatalog.DecorateModelChoices(
			[]modelcatalog.ModelChoice{{Name: "default", Ref: "openai/gpt-4o-mini", IsDefault: true}},
			"anthropic/claude-sonnet-4-0",
			nil,
		)
		require.Len(t, got, 2)
		assert.Equal(t, "anthropic/claude-sonnet-4-0", got[1].Ref)
		assert.Equal(t, "anthropic", got[1].Provider)
		assert.Equal(t, "claude-sonnet-4-0", got[1].Model)
		assert.True(t, got[1].IsCurrent)
		assert.True(t, got[1].IsCustom)
	})

	t.Run("appends custom refs from session history", func(t *testing.T) {
		t.Parallel()
		got := modelcatalog.DecorateModelChoices(
			[]modelcatalog.ModelChoice{{Name: "default", Ref: "openai/gpt-4o-mini", IsDefault: true}},
			"",
			[]string{"openai/gpt-4o", "anthropic/claude-sonnet-4-0"},
		)
		require.Len(t, got, 3)
		assert.Equal(t, "openai/gpt-4o-mini", got[0].Ref)
		assert.Equal(t, "openai/gpt-4o", got[1].Ref)
		assert.True(t, got[1].IsCustom)
		assert.Equal(t, "anthropic/claude-sonnet-4-0", got[2].Ref)
		assert.True(t, got[2].IsCustom)
	})

	t.Run("does not duplicate custom ref already in list", func(t *testing.T) {
		t.Parallel()
		got := modelcatalog.DecorateModelChoices(
			[]modelcatalog.ModelChoice{{Name: "default", Ref: "openai/gpt-4o", IsDefault: true}},
			"",
			[]string{"openai/gpt-4o"},
		)
		require.Len(t, got, 1)
		assert.Equal(t, "openai/gpt-4o", got[0].Ref)
	})

	t.Run("non-provider override does not synthesize a fabricated choice", func(t *testing.T) {
		t.Parallel()
		// "my_model" is a config key (no slash); when not in the runtime's
		// list we should NOT fabricate a choice for it because we have no
		// provider/model breakdown to display.
		got := modelcatalog.DecorateModelChoices(
			[]modelcatalog.ModelChoice{{Name: "default", Ref: "default", IsDefault: true}},
			"my_model",
			nil,
		)
		require.Len(t, got, 1)
		assert.False(t, got[0].IsCurrent, "default must not be marked current when override is unknown")
	})

	t.Run("custom ref matching the active override is marked current", func(t *testing.T) {
		t.Parallel()
		got := modelcatalog.DecorateModelChoices(
			[]modelcatalog.ModelChoice{{Name: "default", Ref: "default", IsDefault: true}},
			"openai/gpt-4o",
			[]string{"openai/gpt-4o"},
		)
		require.Len(t, got, 2)
		assert.False(t, got[0].IsCurrent)
		assert.Equal(t, "openai/gpt-4o", got[1].Ref)
		assert.True(t, got[1].IsCurrent)
		assert.True(t, got[1].IsCustom)
	})

	// AvailableModels implementations may return a slice backed by an
	// internal cache; mutating its IsCurrent flag in place would leak
	// state across sessions. The function must therefore never modify
	// the input slice or its underlying array.
	t.Run("does not mutate the input slice", func(t *testing.T) {
		t.Parallel()
		input := []modelcatalog.ModelChoice{
			{Name: "default", Ref: "openai/gpt-4o-mini", IsDefault: true},
			{Name: "other", Ref: "openai/gpt-4o"},
		}
		orig := slices.Clone(input)

		_ = modelcatalog.DecorateModelChoices(input, "openai/gpt-4o", []string{"anthropic/claude-sonnet-4-0"})

		assert.Equal(t, orig, input, "DecorateModelChoices must not modify the input slice")
	})
}

func TestAgentThinkingConfigurationIsLocalAndConservative(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		cfg      latest.ModelConfig
		multiple bool
		want     bool
	}{
		{name: "explicit", cfg: latest.ModelConfig{Provider: "openai", Model: "gpt-5", ThinkingBudget: &latest.ThinkingBudget{Effort: "high"}}, want: true},
		{name: "unknown", cfg: latest.ModelConfig{Provider: "custom", Model: "unknown"}},
		{name: "budget-only recognition", cfg: latest.ModelConfig{Provider: "openai", Model: "custom-reasoner", ThinkingBudget: &latest.ThinkingBudget{Effort: "high"}}},
		{name: "router", cfg: latest.ModelConfig{Provider: "openai", Model: "gpt-5", Routing: []latest.RoutingRule{{}}}},
		{name: "alloy", cfg: latest.ModelConfig{Provider: "openai", Model: "gpt-5"}, multiple: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			models := []provider.Provider{newConfigProvider(tc.cfg)}
			if tc.multiple {
				models = append(models, newConfigProvider(tc.cfg))
			}
			a := agent.New("root", "test")
			for _, model := range models {
				agent.WithModel(model)(a)
			}
			r := &LocalRuntime{team: team.New(team.WithAgents(a)), models: modelSwitcher{cfg: &modelcatalog.Config{}}}
			r.models.init(r.modelSwitcherDeps())
			levels, current := r.AgentThinkingConfiguration("root")
			assert.Equal(t, tc.want, len(levels) > 0)
			if tc.want {
				assert.Equal(t, effort.High, current)
			}
		})
	}
}

func TestNewLocalRuntime_CustomOptModelAPIs(t *testing.T) {
	t.Parallel()

	root := agent.New("root", "test", agent.WithModel(&mockProvider{id: "openai/gpt-4o"}))
	root.SetModelOverride(&mockProvider{id: "anthropic/claude-sonnet-4-0"})
	require.True(t, root.HasModelOverride())

	tm := team.New(team.WithAgents(root))

	now := time.Unix(1_700_000_000, 0)
	clockA := time.Unix(1_800_000_000, 0)
	var optErr error
	var optChoices []modelcatalog.ModelChoice
	customOpt := func(r *LocalRuntime) {
		r.models.dmrModelLister = nil
		optErr = r.SetAgentModel(t.Context(), "root", "")
		optChoices = r.AvailableModels(t.Context())
	}

	rt, err := NewLocalRuntime(
		t.Context(),
		tm,
		WithModelStore(modelsdev.NewDatabaseStore(&modelsdev.Database{})),
		WithModelSwitcherConfig(&modelcatalog.Config{
			Models: map[string]latest.ModelConfig{
				"default": {Provider: "openai", Model: "gpt-4o"},
			},
			AgentDefaultModels: map[string]string{
				"root": "default",
			},
			EnvProvider: environment.NewMapEnvProvider(nil),
		}),
		WithClock(func() time.Time { return clockA }),
		customOpt,
		WithClock(func() time.Time { return now }),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, rt.Close()) })

	require.NoError(t, optErr, "custom Opt calling SetAgentModel must succeed")
	assert.False(t, root.HasModelOverride(), "override must be cleared by SetAgentModel inside custom Opt")
	require.NotEmpty(t, optChoices)
	assert.True(t, optChoices[0].IsDefault, "AvailableModels inside custom Opt must resolve the active agent's default")
	assert.Equal(t, clockA, rt.models.catalog().Now(), "catalog created during Opt must retain the clock active at creation")

	// Verify WithClock registered after modelSwitcher init is observed by discoveredContextLimit.
	calls := 0
	p := newContextProvider("http://local/engines/v1", func(context.Context) (int64, error) {
		calls++
		return 8192, nil
	})
	assert.Equal(t, int64(8192), rt.models.discoveredContextLimit(t.Context(), p))
	assert.Equal(t, 1, calls)
	now = now.Add(time.Minute)
	assert.Equal(t, int64(8192), rt.models.discoveredContextLimit(t.Context(), p))
	assert.Equal(t, 2, calls, "WithClock must drive discoveredContextLimit cache expiry")
}

func TestNewLocalRuntime_CustomOptAvailableModelsWithoutExplicitStore(t *testing.T) {
	t.Parallel()

	newCfg := func(store ModelStore) *modelcatalog.Config {
		return &modelcatalog.Config{
			Models: map[string]latest.ModelConfig{
				"default": {Provider: "openai", Model: "gpt-4o"},
			},
			AgentDefaultModels: map[string]string{
				"root": "default",
			},
			ModelsStore: store,
			EnvProvider: environment.NewMapEnvProvider(map[string]string{"OPENAI_API_KEY": "sk-test"}),
		}
	}

	t.Run("config-provided store", func(t *testing.T) {
		t.Parallel()
		root := agent.New("root", "test", agent.WithModel(&mockProvider{id: "openai/gpt-4o"}))
		tm := team.New(team.WithAgents(root))
		cfgStore := modelsdev.NewDatabaseStore(&modelsdev.Database{
			Providers: map[string]modelsdev.Provider{
				"openai": {Models: map[string]modelsdev.Model{"gpt-4o-mini": {Name: "GPT-4o mini", Modalities: modelsdev.Modalities{Output: []string{"text"}}}}},
			},
		})

		var optChoices []modelcatalog.ModelChoice
		rt, err := NewLocalRuntime(
			t.Context(),
			tm,
			WithModelSwitcherConfig(newCfg(cfgStore)),
			func(r *LocalRuntime) {
				r.models.dmrModelLister = nil
				optChoices = r.AvailableModels(t.Context())
			},
		)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, rt.Close()) })

		require.NotEmpty(t, optChoices)
		assert.True(t, optChoices[0].IsDefault)
		assert.True(t, slices.ContainsFunc(optChoices, func(c modelcatalog.ModelChoice) bool {
			return c.Ref == "openai/gpt-4o-mini"
		}), "AvailableModels in Opt must read catalog choices from Config.ModelsStore")
		assert.Same(t, cfgStore, rt.models.store)
		assert.Same(t, cfgStore, rt.models.catalog().Store)
	})

	t.Run("lazy fallback store", func(t *testing.T) {
		t.Parallel()
		root := agent.New("root", "test", agent.WithModel(&mockProvider{id: "openai/gpt-4o"}))
		tm := team.New(team.WithAgents(root))
		fallbackDB := &modelsdev.Database{
			Providers: map[string]modelsdev.Provider{
				"openai": {Models: map[string]modelsdev.Model{"gpt-4o-mini": {Name: "GPT-4o mini", Modalities: modelsdev.Modalities{Output: []string{"text"}}}}},
			},
		}

		expiredCtx, cancel := context.WithDeadline(t.Context(), time.Unix(0, 0))
		defer cancel()

		var optChoices []modelcatalog.ModelChoice
		rt, err := NewLocalRuntime(
			t.Context(),
			tm,
			WithModelsDevFallback(func() *modelsdev.Database { return fallbackDB }),
			WithModelSwitcherConfig(newCfg(nil)),
			func(r *LocalRuntime) {
				r.models.dmrModelLister = nil
				optChoices = r.AvailableModels(expiredCtx)
			},
		)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, rt.Close()) })

		require.NotEmpty(t, optChoices)
		assert.True(t, optChoices[0].IsDefault)
		assert.True(t, slices.ContainsFunc(optChoices, func(c modelcatalog.ModelChoice) bool {
			return c.Ref == "openai/gpt-4o-mini"
		}), "AvailableModels in Opt must read catalog choices from lazy fallback store")
		assert.IsType(t, &lazyModelStore{}, rt.models.store)
		assert.Same(t, rt.models.store, rt.models.catalog().Store)
	})

	t.Run("explicit WithModelStore after Opt preserves precedence", func(t *testing.T) {
		t.Parallel()
		root := agent.New("root", "test", agent.WithModel(&mockProvider{id: "openai/gpt-4o"}))
		tm := team.New(team.WithAgents(root))
		cfgStore := modelsdev.NewDatabaseStore(&modelsdev.Database{})
		explicitStore := modelsdev.NewDatabaseStore(&modelsdev.Database{
			Providers: map[string]modelsdev.Provider{
				"openai": {Models: map[string]modelsdev.Model{"gpt-4o-mini": {Name: "GPT-4o mini", Modalities: modelsdev.Modalities{Output: []string{"text"}}}}},
			},
		})

		var optChoices []modelcatalog.ModelChoice
		rt, err := NewLocalRuntime(
			t.Context(),
			tm,
			WithModelSwitcherConfig(newCfg(cfgStore)),
			func(r *LocalRuntime) {
				r.models.dmrModelLister = nil
				optChoices = r.AvailableModels(t.Context())
			},
			WithModelStore(explicitStore),
		)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, rt.Close()) })

		require.NotEmpty(t, optChoices)
		assert.Same(t, explicitStore, rt.models.store)
		assert.Same(t, explicitStore, rt.models.catalog().Store)

		postChoices := rt.AvailableModels(t.Context())
		assert.True(t, slices.ContainsFunc(postChoices, func(c modelcatalog.ModelChoice) bool {
			return c.Ref == "openai/gpt-4o-mini"
		}), "AvailableModels after construction must use the explicit WithModelStore")
	})
}

type stubPlainHarnessProvider struct{}

func (stubPlainHarnessProvider) Name() string { return "antigravity" }
func (stubPlainHarnessProvider) Run(context.Context, string, func(harness.Event)) error {
	return nil
}

func (stubPlainHarnessProvider) Resume(context.Context, string, string, func(harness.Event)) error {
	return nil
}

type stubEffortHarnessProvider struct {
	stubPlainHarnessProvider

	caps    harness.EffortCapabilities
	err     error
	resolve func(context.Context) (harness.EffortCapabilities, error)
	onRun   func()
}

func (p stubEffortHarnessProvider) Run(ctx context.Context, prompt string, fn func(harness.Event)) error {
	if p.onRun != nil {
		p.onRun()
	}
	return p.stubPlainHarnessProvider.Run(ctx, prompt, fn)
}

func (p stubEffortHarnessProvider) SupportedEffortLevels(ctx context.Context) (harness.EffortCapabilities, error) {
	if p.resolve != nil {
		return p.resolve(ctx)
	}
	return p.caps, p.err
}

type funcSink func(Event)

func (f funcSink) Emit(ev Event) { f(ev) }
