package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/effort"
)

func TestValidateEffortOverrides(t *testing.T) {
	t.Parallel()

	for _, overrides := range [][]string{
		nil,
		{"high"},
		{"HIGH"},
		{"none"},
		{"adaptive"},
		{"adaptive/low"},
		{"coder=xhigh", "reviewer=low"},
		{"coder=xhigh,reviewer=low"},
	} {
		require.NoError(t, ValidateEffortOverrides(overrides), "overrides=%v", overrides)
	}

	for _, tt := range []struct {
		name      string
		overrides []string
		want      string
	}{
		{name: "empty", overrides: []string{""}, want: effort.ValidNames()},
		{name: "invalid level", overrides: []string{"turbo"}, want: effort.ValidNames()},
		{name: "empty agent", overrides: []string{"=high"}, want: "empty agent name"},
		{name: "empty agent level", overrides: []string{"coder="}, want: effort.ValidNames()},
		{name: "invalid agent level", overrides: []string{"coder=bogus"}, want: effort.ValidNames()},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := ValidateEffortOverrides(tt.overrides)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.want)
		})
	}
}

func TestResolveEffortOverrides(t *testing.T) {
	t.Parallel()

	cfg := &latest.Config{
		Agents: latest.Agents{
			{Name: "coder"},
			{Name: "reviewer"},
		},
	}

	resolved, err := ResolveEffortOverrides(cfg, []string{"LOW", "coder=xhigh"})
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"coder": "xhigh", "reviewer": "low"}, resolved)

	resolved, err = ResolveEffortOverrides(cfg, []string{"coder=high,reviewer=none"})
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"coder": "high", "reviewer": "none"}, resolved)

	_, err = ResolveEffortOverrides(cfg, []string{"ghost=high"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unknown agent 'ghost'")

	harnessCfg := &latest.Config{
		Agents: latest.Agents{
			{Name: "opencode_agent", Harness: &latest.HarnessConfig{Type: "opencode"}},
			{Name: "claude_agent", Harness: &latest.HarnessConfig{Type: "claude-code"}},
		},
	}
	_, err = ResolveEffortOverrides(harnessCfg, []string{"opencode_agent=high"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "harness.effort can only be used")

	resolved, err = ResolveEffortOverrides(harnessCfg, []string{"claude_agent=high"})
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"claude_agent": "high"}, resolved)
}
