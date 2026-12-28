package v9

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	previous "github.com/docker/docker-agent/pkg/config/v8"
)

func TestUpgradeFromV8RedactSecrets(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		raw         string
		oldValue    bool // value v8 parses for the plain bool field
		wantSet     bool
		wantVal     bool
		wantEnabled bool
	}{
		{
			name: "explicit false is preserved",
			raw: `version: "8"
agents:
  root:
    model: openai/gpt-4o
    redact_secrets: false
`,
			oldValue:    false,
			wantSet:     true,
			wantVal:     false,
			wantEnabled: false,
		},
		{
			name: "explicit true is preserved",
			raw: `version: "8"
agents:
  root:
    model: openai/gpt-4o
    redact_secrets: true
`,
			oldValue:    true,
			wantSet:     true,
			wantVal:     true,
			wantEnabled: true,
		},
		{
			name: "omitted defaults to enabled",
			raw: `version: "8"
agents:
  root:
    model: openai/gpt-4o
`,
			oldValue:    false,
			wantSet:     false,
			wantEnabled: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			// v8 stores redact_secrets as a plain bool with omitempty, so an
			// explicit false is already gone by the time the config reaches
			// this upgrader.
			old := previous.Config{
				Version: "8",
				Agents: previous.Agents{{
					Name:          "root",
					Model:         "openai/gpt-4o",
					RedactSecrets: tt.oldValue,
				}},
			}

			upgraded, err := upgradeIfNeeded(old, []byte(tt.raw))
			require.NoError(t, err)
			cfg, ok := upgraded.(Config)
			require.True(t, ok)
			require.Len(t, cfg.Agents, 1)

			agent := cfg.Agents[0]
			if tt.wantSet {
				require.NotNil(t, agent.RedactSecrets)
				assert.Equal(t, tt.wantVal, *agent.RedactSecrets)
			} else {
				assert.Nil(t, agent.RedactSecrets)
			}
			assert.Equal(t, tt.wantEnabled, agent.RedactSecretsEnabled())
		})
	}
}

func TestUpgradeFromV8RedactSecretsPerAgent(t *testing.T) {
	t.Parallel()

	raw := []byte(`version: "8"
agents:
  root:
    model: openai/gpt-4o
    redact_secrets: false
  helper:
    model: openai/gpt-4o
    redact_secrets: true
  worker:
    model: openai/gpt-4o
`)

	old := previous.Config{
		Version: "8",
		Agents: previous.Agents{
			{Name: "root", Model: "openai/gpt-4o"},
			{Name: "helper", Model: "openai/gpt-4o", RedactSecrets: true},
			{Name: "worker", Model: "openai/gpt-4o"},
		},
	}

	upgraded, err := upgradeIfNeeded(old, raw)
	require.NoError(t, err)
	cfg, ok := upgraded.(Config)
	require.True(t, ok)
	require.Len(t, cfg.Agents, 3)

	root, ok := cfg.Agents.Lookup("root")
	require.True(t, ok)
	require.NotNil(t, root.RedactSecrets)
	assert.False(t, *root.RedactSecrets)
	assert.False(t, root.RedactSecretsEnabled())

	helper, ok := cfg.Agents.Lookup("helper")
	require.True(t, ok)
	require.NotNil(t, helper.RedactSecrets)
	assert.True(t, *helper.RedactSecrets)
	assert.True(t, helper.RedactSecretsEnabled())

	worker, ok := cfg.Agents.Lookup("worker")
	require.True(t, ok)
	assert.Nil(t, worker.RedactSecrets)
	assert.True(t, worker.RedactSecretsEnabled())
}
