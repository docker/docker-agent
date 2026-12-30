package root

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/config"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/effort"
	"github.com/docker/docker-agent/pkg/environment"
	"github.com/docker/docker-agent/pkg/model/provider/base"
	"github.com/docker/docker-agent/pkg/model/provider/dmr"
	"github.com/docker/docker-agent/pkg/model/provider/options"
	"github.com/docker/docker-agent/pkg/modelsdev"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
)

func TestRunEffortRejectsInvalidBeforeExecution(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name string
		args []string
		want []string
	}{
		{
			name: "interactive invalid effort",
			args: []string{"--effort", "turbo", "nonexistent-config.yaml"},
			want: []string{"invalid effort", "turbo", effort.ValidNames()},
		},
		{
			name: "exec invalid effort",
			args: []string{"--exec", "--effort", "invalid", "nonexistent-config.yaml", "hello"},
			want: []string{"invalid effort", "invalid", effort.ValidNames()},
		},
		{
			name: "per-agent invalid effort",
			args: []string{"--exec", "--effort", "coder=high", "--effort", "reviewer=bogus", "nonexistent-config.yaml", "hello"},
			want: []string{"invalid effort", "bogus", effort.ValidNames()},
		},
		{
			name: "empty effort",
			args: []string{"--effort", "", "nonexistent-config.yaml"},
			want: []string{"empty effort", effort.ValidNames()},
		},
		{
			name: "mutually exclusive with remote",
			args: []string{"--remote", "http://127.0.0.1:8080", "--effort", "high", "nonexistent-config.yaml"},
			want: []string{"remote", "effort"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			cmd := newRunCmd()
			cmd.SetContext(t.Context())
			cmd.SetArgs(tt.args)
			var out bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetErr(&out)

			err := cmd.Execute()
			require.Error(t, err)
			for _, substr := range tt.want {
				assert.Contains(t, err.Error(), substr)
			}
		})
	}
}

func TestRunEffortOverridesAndPrecedence(t *testing.T) {
	t.Parallel()

	const yamlCfg = `agents:
  coder:
    model: shared
    instruction: Write code.
  reviewer:
    model: shared
    instruction: Review code.
  planner:
    model: token_model
    instruction: Plan work.
models:
  shared:
    provider: openai
    model: gpt-5
    thinking_budget: medium
  token_model:
    provider: anthropic
    model: claude-sonnet-4-5
    thinking_budget: 8192
`

	loadWithEffort := func(t *testing.T, effortFlags []string) map[string]*base.Config {
		t.Helper()

		flags := &runExecFlags{
			effortOverrides: effortFlags,
			runConfig: config.RuntimeConfig{
				EnvProviderForTests: environment.NewEnvListProvider([]string{
					"OPENAI_API_KEY=test-key",
					"ANTHROPIC_API_KEY=test-key",
				}),
				ModelsDevStoreOverride: modelsdev.NewDatabaseStore(&modelsdev.Database{}),
			},
		}

		res, err := flags.loadAgentFrom(t.Context(), flags.loadTeamRequest(config.NewBytesSource("test.yaml", []byte(yamlCfg))))
		require.NoError(t, err)
		t.Cleanup(func() { _ = res.Team.Dispose(t.Context()) })

		configs := make(map[string]*base.Config)
		for _, name := range []string{"coder", "reviewer", "planner"} {
			ag, err := res.Team.Agent(name)
			require.NoError(t, err)
			models := ag.ConfiguredModels()
			require.Len(t, models, 1)
			configs[name] = new(models[0].BaseConfig())
		}
		return configs
	}

	t.Run("single unscoped override overrides YAML effort and tokens", func(t *testing.T) {
		t.Parallel()

		cfgs := loadWithEffort(t, []string{"high"})
		assert.Equal(t, &latest.ThinkingBudget{Effort: "high"}, cfgs["coder"].ModelConfig.ThinkingBudget)
		assert.Equal(t, &latest.ThinkingBudget{Effort: "high"}, cfgs["reviewer"].ModelConfig.ThinkingBudget)
		assert.Equal(t, &latest.ThinkingBudget{Effort: "high"}, cfgs["planner"].ModelConfig.ThinkingBudget)
	})

	t.Run("per-agent overrides isolate agents sharing the same model", func(t *testing.T) {
		t.Parallel()

		cfgs := loadWithEffort(t, []string{"coder=xhigh", "reviewer=low"})
		assert.Equal(t, &latest.ThinkingBudget{Effort: "xhigh"}, cfgs["coder"].ModelConfig.ThinkingBudget)
		assert.Equal(t, &latest.ThinkingBudget{Effort: "low"}, cfgs["reviewer"].ModelConfig.ThinkingBudget)
		assert.Equal(t, &latest.ThinkingBudget{Tokens: 8192}, cfgs["planner"].ModelConfig.ThinkingBudget)
	})

	t.Run("none disables YAML thinking_budget", func(t *testing.T) {
		t.Parallel()

		cfgs := loadWithEffort(t, []string{"coder=none", "planner=none"})
		assert.Nil(t, cfgs["coder"].ModelConfig.ThinkingBudget)
		assert.True(t, cfgs["coder"].ModelOptions.NoThinking())
		assert.Equal(t, &latest.ThinkingBudget{Effort: "medium"}, cfgs["reviewer"].ModelConfig.ThinkingBudget)
		assert.True(t, cfgs["planner"].ModelOptions.NoThinking())
	})

	t.Run("unscoped plus per-agent ordering", func(t *testing.T) {
		t.Parallel()

		cfgs := loadWithEffort(t, []string{"low", "coder=max"})
		assert.Equal(t, &latest.ThinkingBudget{Effort: "max"}, cfgs["coder"].ModelConfig.ThinkingBudget)
		assert.Equal(t, &latest.ThinkingBudget{Effort: "low"}, cfgs["reviewer"].ModelConfig.ThinkingBudget)
	})
}

func TestRunEffortPreservedOnResumeWithStoredModelOverride(t *testing.T) {
	t.Parallel()

	const gatewayURL = "http://127.0.0.1:9999"
	const yamlCfg = `agents:
  root:
    model: default_model
    instruction: Be helpful.
models:
  default_model:
    provider: openai
    model: gpt-5-mini
    thinking_budget: medium
`

	store := session.NewInMemorySessionStore()
	saved := session.New(session.WithID("resume-effort-test"))
	saved.SetAgentModelOverride("root", "mistral/mistral-large-latest")
	require.NoError(t, store.AddSession(t.Context(), saved))

	flags := &runExecFlags{
		effortOverrides: []string{"none"},
		runConfig: config.RuntimeConfig{
			ModelsGateway:          gatewayURL,
			EnvProviderForTests:    environment.NewEnvListProvider(nil),
			ModelsDevStoreOverride: modelsdev.NewDatabaseStore(&modelsdev.Database{}),
		},
	}

	loadResult, err := flags.loadAgentFrom(t.Context(), flags.loadTeamRequest(config.NewBytesSource("test.yaml", []byte(yamlCfg))))
	require.NoError(t, err)
	t.Cleanup(func() { _ = loadResult.Team.Dispose(t.Context()) })

	_, _, err = flags.createLocalRuntimeAndSession(t.Context(), loadResult, runtime.CreateSessionRequest{ResumeSessionID: saved.ID}, store)
	require.NoError(t, err)

	ag, err := loadResult.Team.Agent("root")
	require.NoError(t, err)
	effective := ag.EffectiveModels()
	require.Len(t, effective, 1)

	cfg := effective[0].BaseConfig()
	assert.Equal(t, "mistral", cfg.ModelConfig.Provider)
	assert.Equal(t, "mistral-large-latest", cfg.ModelConfig.Model)
	assert.Equal(t, gatewayURL, cfg.ModelOptions.Gateway())
	assert.True(t, cfg.ModelOptions.NoThinking())
	assert.Nil(t, cfg.ModelConfig.ThinkingBudget)
}

func TestRunEffortRejectsLocalDMRLlamaCppBeforeConfigure(t *testing.T) {
	var configureCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/engines/_configure" {
			configureCalls.Add(1)
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	t.Setenv("MODEL_RUNNER_HOST", srv.URL)

	_, err := dmr.NewClient(
		t.Context(),
		&latest.ModelConfig{Provider: "dmr", Model: "ai/qwen3"},
		options.WithEffortOverride("low"),
	)
	require.ErrorIs(t, err, dmr.ErrEffortOverrideUnsupported)
	assert.Zero(t, configureCalls.Load(), "must reject before writing model-wide budget to runner")

	// Resuming onto a saved local llama.cpp DMR selection with --effort must
	// also surface the error rather than silently falling back to the cloud default.
	const yamlCfg = `agents:
  root:
    model: openai/gpt-5
    instruction: Be helpful.
`
	store := session.NewInMemorySessionStore()
	saved := session.New(session.WithID("resume-dmr-unsupported"))
	saved.SetAgentModelOverride("root", "dmr/ai/qwen3")
	require.NoError(t, store.AddSession(t.Context(), saved))

	flags := &runExecFlags{
		effortOverrides: []string{"low"},
		runConfig: config.RuntimeConfig{
			EnvProviderForTests:    environment.NewEnvListProvider([]string{"OPENAI_API_KEY=test-key"}),
			ModelsDevStoreOverride: modelsdev.NewDatabaseStore(&modelsdev.Database{}),
		},
	}
	loadResult, err := flags.loadAgentFrom(t.Context(), flags.loadTeamRequest(config.NewBytesSource("test.yaml", []byte(yamlCfg))))
	require.NoError(t, err)
	t.Cleanup(func() { _ = loadResult.Team.Dispose(t.Context()) })

	_, _, err = flags.createLocalRuntimeAndSession(t.Context(), loadResult, runtime.CreateSessionRequest{ResumeSessionID: saved.ID}, store)
	require.ErrorIs(t, err, dmr.ErrEffortOverrideUnsupported)
	assert.Zero(t, configureCalls.Load())
}
