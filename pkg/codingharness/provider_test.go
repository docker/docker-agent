package codingharness

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/config/latest"
)

func TestNewProviderOmitsModelFlagWhenModelEmpty(t *testing.T) {
	t.Parallel()
	p, err := NewProvider(&latest.HarnessConfig{Type: TypeCodex})
	require.NoError(t, err)

	cmd := p.PrintCommand("do it")
	require.Contains(t, cmd, "codex exec --json")
	require.NotContains(t, cmd, " -m ")
}

func TestNewProviderUsesConfiguredModel(t *testing.T) {
	t.Parallel()
	p, err := NewProvider(&latest.HarnessConfig{Type: TypeClaudeCode, Model: "claude-sonnet-5-5", Effort: "high"})
	require.NoError(t, err)

	cmd := p.PrintCommand("do it")
	require.Contains(t, cmd, "--model 'claude-sonnet-5-5'")
	require.Contains(t, cmd, "--effort high")
}

func TestNewProviderAntigravity(t *testing.T) {
	t.Parallel()
	p, err := NewProvider(&latest.HarnessConfig{Type: TypeAntigravity, Model: "gemini-4-hydrogen-high", Effort: "high"})
	require.NoError(t, err)

	cmd := p.PrintCommand("do it")
	require.Contains(t, cmd, "agy ")
	require.Contains(t, cmd, "--model 'gemini-4-hydrogen-high'")
	require.Contains(t, cmd, "--effort 'high'")
}
