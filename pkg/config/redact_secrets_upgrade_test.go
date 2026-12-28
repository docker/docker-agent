package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/config/legacy"
)

func TestLoadRedactSecretsFromV8(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		version     string
		agentFields string
		wantSet     bool
		wantVal     bool
		wantEnabled bool
	}{
		{name: "v8 explicit false opts out", version: "8", agentFields: "    redact_secrets: false\n", wantSet: true, wantVal: false, wantEnabled: false},
		{name: "v8 explicit true stays on", version: "8", agentFields: "    redact_secrets: true\n", wantSet: true, wantVal: true, wantEnabled: true},
		{name: "v8 omitted defaults to on", version: "8", agentFields: "", wantSet: false, wantEnabled: true},
		{name: "v9 explicit false opts out", version: "9", agentFields: "    redact_secrets: false\n", wantSet: true, wantVal: false, wantEnabled: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			cfgStr := "version: \"" + tt.version + "\"\nagents:\n  root:\n    model: openai/gpt-4o\n    instruction: test\n" + tt.agentFields
			cfg, err := Load(t.Context(), NewBytesSource("test.yaml", []byte(cfgStr)), WithVersions(legacy.Register))
			require.NoError(t, err)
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

func TestLoadV8RedactSecretsThroughYAMLMerge(t *testing.T) {
	t.Parallel()

	cfgStr := `version: "8"
agents:
  reviewer: &specialist
    model: openai/gpt-4o
    redact_secrets: false
  documenter:
    <<: *specialist
    instruction: test
`
	cfg, err := Load(t.Context(), NewBytesSource("test.yaml", []byte(cfgStr)), WithVersions(legacy.Register))
	require.NoError(t, err)
	require.Len(t, cfg.Agents, 2)

	for _, agent := range cfg.Agents {
		require.NotNil(t, agent.RedactSecrets, "agent %q should inherit explicit false", agent.Name)
		assert.False(t, *agent.RedactSecrets, "agent %q", agent.Name)
		assert.False(t, agent.RedactSecretsEnabled(), "agent %q", agent.Name)
	}
}
