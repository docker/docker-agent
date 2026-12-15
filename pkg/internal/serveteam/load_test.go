package serveteam

import (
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
)

func TestMain(m *testing.M) {
	os.Exit(testutil.RunWithTempHome(m.Run))
}

func TestLoad(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "DUMMY")
	file := filepath.Join(t.TempDir(), "agent.yaml")
	require.NoError(t, os.WriteFile(file, []byte("version: \"15\"\nagents:\n  root:\n    model: openai/gpt-4o\n    safety: strict\n    instruction: Be helpful.\n"), 0o600))
	var reported []servesafety.Resolved
	report := func(policy servesafety.Resolved) { reported = append(reported, policy) }
	ctx := t.Context()
	cfg := &config.RuntimeConfig{ModelsDevStoreOverride: modelsdev.NewDatabaseStore(&modelsdev.Database{})}
	_, err := Load(ctx, file, "missing", cfg, "", report)
	require.ErrorContains(t, err, "failed to get agent")
	assert.Empty(t, reported)
	loaded, err := Load(ctx, file, "", cfg, "", report)
	require.NoError(t, err)
	defer loaded.Stop(ctx)
	assert.Equal(t, "root", loaded.AgentName)
	assert.Equal(t, servesafety.Resolved{Policy: session.SafetyPolicyStrict, Source: servesafety.SourceAgentYAML}, loaded.Safety)
	assert.Equal(t, []servesafety.Resolved{loaded.Safety}, reported)
}
