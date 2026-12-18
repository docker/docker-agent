package openai

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/environment"
)

func TestBuildWSHeaderFn_KeylessAliasOmitsOpenAIKey(t *testing.T) {
	t.Parallel()

	client, err := NewClient(t.Context(),
		&latest.ModelConfig{Provider: "ollama", Model: "llama3.2"},
		environment.NewMapEnvProvider(map[string]string{"OPENAI_API_KEY": "sk-test"}))
	require.NoError(t, err)

	header, err := client.buildWSHeaderFn()(t.Context())
	require.NoError(t, err)
	assert.Empty(t, header.Get("Authorization"))
}
