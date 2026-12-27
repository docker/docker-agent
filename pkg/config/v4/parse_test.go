package v4

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	previous "github.com/docker/docker-agent/pkg/config/v3"
)

func TestUpgradeIfNeededNonStringAgentKey(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		raw  string
		old  previous.Config
	}{
		{
			name: "integer agent key",
			raw:  "version: \"3\"\nagents:\n  123:\n    model: openai/gpt-4o\n",
			old: previous.Config{
				Version: "3",
				Agents: map[string]previous.AgentConfig{
					"123": {Model: "openai/gpt-4o"},
				},
			},
		},
		{
			name: "boolean agent key",
			raw:  "version: \"3\"\nagents:\n  true:\n    model: openai/gpt-4o\n",
			old: previous.Config{
				Version: "3",
				Agents: map[string]previous.AgentConfig{
					"true": {Model: "openai/gpt-4o"},
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := upgradeIfNeeded(tt.old, []byte(tt.raw))
			require.Error(t, err)
			assert.Contains(t, err.Error(), "agent name must be a string")
			assert.Nil(t, got)
		})
	}
}

func TestUpgradeIfNeededPreservesAgentOrder(t *testing.T) {
	t.Parallel()

	raw := "version: \"3\"\nagents:\n  second:\n    model: openai/gpt-4o\n  first:\n    model: openai/gpt-4o-mini\n"
	old := previous.Config{
		Version: "3",
		Agents: map[string]previous.AgentConfig{
			"first":  {Model: "openai/gpt-4o-mini"},
			"second": {Model: "openai/gpt-4o"},
		},
	}

	got, err := upgradeIfNeeded(old, []byte(raw))
	require.NoError(t, err)

	cfg, ok := got.(Config)
	require.True(t, ok)
	require.Len(t, cfg.Agents, 2)
	assert.Equal(t, "second", cfg.Agents[0].Name)
	assert.Equal(t, "first", cfg.Agents[1].Name)
}
