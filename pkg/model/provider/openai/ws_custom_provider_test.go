package openai

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/environment"
)

func TestBuildWSHeaderFn_CustomProviderOmitsOpenAIKey(t *testing.T) {
	t.Parallel()

	client, err := NewClient(t.Context(), &latest.ModelConfig{
		Provider: "local_llm",
		Model:    "qwen3",
		BaseURL:  "http://127.0.0.1:9/v1",
		ProviderOpts: map[string]any{
			"api_type":  "openai_chatcompletions",
			"transport": "websocket",
		},
	}, environment.NewMapEnvProvider(map[string]string{
		"OPENAI_API_KEY": "sk-test",
	}))
	require.NoError(t, err)

	header, err := client.buildWSHeaderFn()(t.Context())
	require.NoError(t, err)
	require.Empty(t, header.Get("Authorization"))
}

func TestBuildWSHeaderFn_CustomProviderUsesTokenKey(t *testing.T) {
	t.Parallel()

	client, err := NewClient(t.Context(), &latest.ModelConfig{
		Provider: "local_llm",
		Model:    "qwen3",
		BaseURL:  "http://127.0.0.1:9/v1",
		TokenKey: "MY_TOKEN",
		ProviderOpts: map[string]any{
			"api_type":  "openai_chatcompletions",
			"transport": "websocket",
		},
	}, environment.NewMapEnvProvider(map[string]string{
		"MY_TOKEN": "secret-token-123",
	}))
	require.NoError(t, err)

	header, err := client.buildWSHeaderFn()(t.Context())
	require.NoError(t, err)
	require.Equal(t, "Bearer secret-token-123", header.Get("Authorization"))
}

func TestBuildWSHeaderFn_OpenAIProviderUsesEnvKey(t *testing.T) {
	t.Parallel()

	client, err := NewClient(t.Context(), &latest.ModelConfig{
		Provider: "openai",
		Model:    "gpt-4o",
		BaseURL:  "http://127.0.0.1:9/v1",
		ProviderOpts: map[string]any{
			"transport": "websocket",
		},
	}, environment.NewMapEnvProvider(map[string]string{
		"OPENAI_API_KEY": "sk-test",
	}))
	require.NoError(t, err)

	header, err := client.buildWSHeaderFn()(t.Context())
	require.NoError(t, err)
	require.Equal(t, "Bearer sk-test", header.Get("Authorization"))
}
