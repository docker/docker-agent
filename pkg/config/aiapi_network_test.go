package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/environment"
)

func TestAIAPINetworkRequiredCredentials(t *testing.T) {
	t.Parallel()

	cfg := &latest.Config{
		Agents: []latest.AgentConfig{{Name: "root", Model: "aiapi-network/deepseek-v4.1-flash"}},
		Models: map[string]latest.ModelConfig{
			"aiapi-network/deepseek-v4.1-flash": {Provider: "aiapi-network", Model: "deepseek-v4.1-flash"},
		},
	}
	err := CheckRequiredEnvVars(t.Context(), cfg, "", environment.NewNoEnvProvider())
	var required *environment.RequiredEnvError
	require.ErrorAs(t, err, &required)
	assert.Equal(t, []string{"AI_API_KEY"}, required.Missing)
	assert.True(t, required.MissingModelCredentials)
	require.NoError(t, CheckRequiredEnvVars(t.Context(), cfg, "", environment.NewMapEnvProvider(map[string]string{"AI_API_KEY": "test-key"})))
}

// AI_API_KEY is a generic name: a key meant for another service must not make
// auto-selection send it, and the user's prompts, to this provider.
func TestAIAPINetworkIsNotAutoSelected(t *testing.T) {
	t.Parallel()

	env := environment.NewMapEnvProvider(map[string]string{"AI_API_KEY": "test-key"})
	assert.Equal(t, []string{"dmr"}, AvailableProviders(t.Context(), "", env))
	assert.Equal(t, "dmr", AutoModelConfig(t.Context(), "", env, nil, nil).Provider)
}
