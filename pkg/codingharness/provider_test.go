package codingharness

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/effort"
	"github.com/docker/docker-agent/pkg/harness"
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

func TestNewProviderForwardsCodexAndPiEffort(t *testing.T) {
	t.Parallel()

	pCodex, err := NewProvider(&latest.HarnessConfig{Type: TypeCodex, Model: "gpt-5.4-mini", Effort: "high"})
	require.NoError(t, err)
	require.Contains(t, pCodex.PrintCommand("do it"), "-c 'model_reasoning_effort=high'")

	pPiNone, err := NewProvider(&latest.HarnessConfig{Type: TypePi, Model: "claude-sonnet-4-6", Effort: "none"})
	require.NoError(t, err)
	require.Contains(t, pPiNone.PrintCommand("do it"), "--thinking 'off'")

	pPiXHigh, err := NewProvider(&latest.HarnessConfig{Type: TypePi, Model: "claude-sonnet-4-6", Effort: "xhigh"})
	require.NoError(t, err)
	require.Contains(t, pPiXHigh.PrintCommand("do it"), "--thinking 'xhigh'")
}

func TestFactoryEffortResolver(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		cfg         *latest.HarnessConfig
		wantLevels  []effort.Level
		wantCurrent effort.Level
	}{
		{
			name:        "claude-code",
			cfg:         &latest.HarnessConfig{Type: TypeClaudeCode, Effort: "high"},
			wantLevels:  []effort.Level{effort.Low, effort.Medium, effort.High, effort.XHigh, effort.Max},
			wantCurrent: effort.High,
		},
		{
			name:       "command-code",
			cfg:        &latest.HarnessConfig{Type: TypeCommandCode},
			wantLevels: []effort.Level{effort.Low, effort.Medium, effort.High, effort.XHigh, effort.Max},
		},
		{
			name:        "codex",
			cfg:         &latest.HarnessConfig{Type: TypeCodex, Effort: "xhigh"},
			wantLevels:  []effort.Level{effort.Low, effort.Medium, effort.High, effort.XHigh},
			wantCurrent: effort.XHigh,
		},
		{
			name:        "pi",
			cfg:         &latest.HarnessConfig{Type: TypePi, Effort: "none"},
			wantLevels:  []effort.Level{effort.None, effort.Minimal, effort.Low, effort.Medium, effort.High, effort.XHigh, effort.Max},
			wantCurrent: effort.None,
		},
		{
			name: "opencode has no effort capabilities",
			cfg:  &latest.HarnessConfig{Type: TypeOpenCode},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p, err := Factory(tc.cfg)
			require.NoError(t, err)
			resolver, ok := p.(harness.EffortResolver)
			require.True(t, ok)

			caps, err := resolver.SupportedEffortLevels(t.Context())
			require.NoError(t, err)
			require.Equal(t, tc.wantLevels, caps.Levels)
			require.Equal(t, tc.wantCurrent, caps.Current)
		})
	}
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
