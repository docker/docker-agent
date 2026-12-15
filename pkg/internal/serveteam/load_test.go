package serveteam

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/config"
	"github.com/docker/docker-agent/pkg/modelsdev"
	"github.com/docker/docker-agent/pkg/servesafety"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/testutil"
	"github.com/docker/docker-agent/pkg/tools"
)

func TestMain(m *testing.M) {
	os.Exit(testutil.RunWithTempHome(m.Run))
}

func TestLoad(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "DUMMY")
	file := filepath.Join(t.TempDir(), "agent.yaml")
	const yaml = `version: "15"
runtime:
  safety: balanced
agents:
  root:
    model: openai/gpt-4o
    safety: strict
    instruction: Default agent.
  analyst:
    model: openai/gpt-4o
    safety: restricted
    instruction: Analyze.
  helper:
    model: openai/gpt-4o
    instruction: Help.
  unattended:
    model: openai/gpt-4o
    safety: autonomous
    instruction: Work unattended.
`
	require.NoError(t, os.WriteFile(file, []byte(yaml), 0o600))
	for _, tc := range []struct {
		name, agent string
		cli         session.SafetyPolicy
		wantAgent   string
		policy      session.SafetyPolicy
		source      servesafety.Source
		wantErr     string
	}{
		{name: "default agent", wantAgent: "root", policy: session.SafetyPolicyStrict, source: servesafety.SourceAgentYAML},
		{name: "named agent", agent: "analyst", wantAgent: "analyst", policy: session.SafetyPolicyRestricted, source: servesafety.SourceAgentYAML},
		{name: "runtime fallback", agent: "helper", wantAgent: "helper", policy: session.SafetyPolicyBalanced, source: servesafety.SourceRuntimeYAML},
		{name: "CLI override", agent: "analyst", cli: session.SafetyPolicyAutonomous, wantAgent: "analyst", policy: session.SafetyPolicyAutonomous, source: servesafety.SourceCLI},
		{name: "unknown agent", agent: "missing", wantErr: "failed to get agent"},
		{name: "autonomous requires CLI opt-in", agent: "unattended", wantErr: "--safety autonomous"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.RuntimeConfig{ModelsDevStoreOverride: modelsdev.NewDatabaseStore(&modelsdev.Database{})}
			var reported []servesafety.Resolved
			loaded, err := Load(t.Context(), file, tc.agent, cfg, tc.cli, func(s servesafety.Resolved) { reported = append(reported, s) })
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				assert.Nil(t, loaded)
				assert.Empty(t, reported)
				return
			}
			require.NoError(t, err)
			defer loaded.Stop(t.Context())
			assert.Equal(t, tc.wantAgent, loaded.AgentName)
			want := servesafety.Resolved{Policy: tc.policy, Source: tc.source}
			assert.Equal(t, want, loaded.Safety)
			assert.Equal(t, []servesafety.Resolved{want}, reported)
		})
	}
}

func loadBackgroundTeam(t *testing.T, ctx context.Context) *Loaded {
	t.Helper()
	t.Setenv("OPENAI_API_KEY", "DUMMY")
	file := filepath.Join(t.TempDir(), "team.yaml")
	const yaml = `version: "15"
agents:
  root:
    model: openai/gpt-4o
    instruction: Default agent.
    toolsets:
      - type: background_jobs
  helper:
    model: openai/gpt-4o
    instruction: Selected agent.
    toolsets:
      - type: background_jobs
`
	require.NoError(t, os.WriteFile(file, []byte(yaml), 0o600))
	cfg := &config.RuntimeConfig{ModelsDevStoreOverride: modelsdev.NewDatabaseStore(&modelsdev.Database{})}
	loaded, err := Load(ctx, file, "helper", cfg, "", nil)
	require.NoError(t, err)
	t.Cleanup(func() { loaded.Stop(t.Context()) })
	return loaded
}

func TestStopShutsDownToolSetsAcrossAgents(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	loaded := loadBackgroundTeam(t, ctx)
	var started []*tools.StartableToolSet
	for _, name := range []string{"root", "helper"} {
		a, err := loaded.Team.Agent(name)
		require.NoError(t, err)
		sets := a.ToolSets()
		require.NotEmpty(t, sets)
		for _, set := range sets {
			s, ok := set.(*tools.StartableToolSet)
			require.True(t, ok)
			require.NoError(t, s.Start(ctx))
			require.True(t, s.IsStarted())
			started = append(started, s)
		}
	}
	cancel()
	loaded.Stop(ctx)
	for _, s := range started {
		assert.False(t, s.IsStarted())
	}
}
