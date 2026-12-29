package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/environment"
)

func TestGMICloudRequiredCredentials(t *testing.T) {
	t.Parallel()

	cfg := &latest.Config{
		Agents: []latest.AgentConfig{{Name: "root", Model: "gmicloud/deepseek-ai/DeepSeek-V4-Flash"}},
		Models: map[string]latest.ModelConfig{
			"gmicloud/deepseek-ai/DeepSeek-V4-Flash": {Provider: "gmicloud", Model: "deepseek-ai/DeepSeek-V4-Flash"},
		},
	}
	err := CheckRequiredEnvVars(t.Context(), cfg, "", environment.NewNoEnvProvider())
	var required *environment.RequiredEnvError
	require.ErrorAs(t, err, &required)
	assert.Equal(t, []string{"GMICLOUD_API_KEY"}, required.Missing)
	assert.True(t, required.MissingModelCredentials)
	for _, key := range []string{"GMICLOUD_API_KEY", "GMI_API_KEY"} {
		require.NoError(t, CheckRequiredEnvVars(t.Context(), cfg, "", environment.NewMapEnvProvider(map[string]string{key: "test-key"})))
	}
}
