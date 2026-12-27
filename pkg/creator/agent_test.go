package creator

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/config"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/environment"
)

func TestBuildCreatorConfigYAML(t *testing.T) {
	t.Parallel()

	instructions := "Test instructions for the agent builder"

	data, err := buildCreatorConfigYAML(instructions)
	require.NoError(t, err)

	// Verify it can be loaded by the config loader
	cfg, err := config.Load(t.Context(), config.NewBytesSource("test", data))
	require.NoError(t, err)

	// Verify the config structure
	require.Len(t, cfg.Agents, 1)
	assert.Equal(t, "root", cfg.Agents[0].Name)
	assert.Equal(t, "auto", cfg.Agents[0].Model)
	assert.Equal(t, creatorWelcomeMessage, cfg.Agents[0].WelcomeMessage)
	assert.Equal(t, instructions, cfg.Agents[0].Instruction)
	require.Len(t, cfg.Agents[0].Toolsets, 2)
	assert.Equal(t, "shell", cfg.Agents[0].Toolsets[0].Type)
	assert.Equal(t, "filesystem", cfg.Agents[0].Toolsets[1].Type)
}

func TestBuildInstructions(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	runConfig := &config.RuntimeConfig{
		Config: config.Config{
			WorkingDir: t.TempDir(),
		},
	}

	instructions := buildInstructions(ctx, runConfig, "")

	// Verify the instructions contain the base instructions
	assert.Contains(t, instructions, agentBuilderInstructions)

	// Verify the instructions contain provider guidance
	assert.Contains(t, instructions, "Preferred model providers to use:")
	assert.Contains(t, instructions, "models:")
}

func TestBuildInstructions_GMICloudHasNoMaxTokens(t *testing.T) {
	t.Parallel()

	runConfig := &config.RuntimeConfig{
		Config:              config.Config{WorkingDir: t.TempDir()},
		EnvProviderForTests: environment.NewEnvListProvider([]string{"GMICLOUD_API_KEY=dummy"}),
	}

	instructions := buildInstructions(t.Context(), runConfig, "")

	_, rest, found := strings.Cut(instructions, "provider: gmicloud\n")
	require.True(t, found)
	block, _, _ := strings.Cut(rest, "models:")
	assert.Contains(t, block, "model: deepseek-ai/DeepSeek-V4-Flash")
	assert.NotContains(t, block, "max_tokens")
}

func TestBuildInstructions_CustomProviders(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	runConfig := &config.RuntimeConfig{
		Config: config.Config{
			WorkingDir: t.TempDir(),
			Providers: map[string]latest.ProviderConfig{
				"myprovider": {
					BaseURL:  "https://llm.corp.example.com/v1",
					APIType:  "openai_chatcompletions",
					TokenKey: "MYPROVIDER_API_KEY",
				},
				"no-creds": {
					BaseURL:  "https://other.example.com/v1",
					TokenKey: "UNSET_KEY",
				},
			},
		},
		EnvProviderForTests: environment.NewEnvListProvider([]string{
			"MYPROVIDER_API_KEY=dummy",
		}),
	}

	t.Run("without model override", func(t *testing.T) {
		t.Parallel()

		instructions := buildInstructions(ctx, runConfig, "")

		assert.Contains(t, instructions, "custom providers")
		assert.Contains(t, instructions, "base_url: https://llm.corp.example.com/v1")
		assert.Contains(t, instructions, "api_type: openai_chatcompletions")
		assert.Contains(t, instructions, "token_key: MYPROVIDER_API_KEY")
		assert.Contains(t, instructions, "docker agent models --provider myprovider")
		assert.NotContains(t, instructions, "no-creds", "providers without credentials are excluded")
	})

	t.Run("with model override", func(t *testing.T) {
		t.Parallel()

		instructions := buildInstructions(ctx, runConfig, "myprovider/corp-model")

		assert.Contains(t, instructions, "model: corp-model")
		assert.NotContains(t, instructions, "REPLACE_WITH_MODEL_ID")
	})
}

func TestLoad(t *testing.T) {
	t.Parallel()

	ctx := t.Context()

	// Create a runtime config with a mock env provider that has a dummy API key
	// so the auto model can resolve to a provider without needing real credentials
	runConfig := &config.RuntimeConfig{
		Config: config.Config{
			WorkingDir: t.TempDir(),
		},
		EnvProviderForTests: environment.NewEnvListProvider([]string{
			"OPENAI_API_KEY=dummy-key-for-testing",
		}),
	}

	// The auto model will be resolved based on available providers
	result, err := Load(ctx, runConfig, "")
	require.NoError(t, err)
	require.NotNil(t, result)
	require.NotNil(t, result.Team)

	// Verify the team has a root agent
	rootAgent, err := result.Team.DefaultAgent()
	require.NoError(t, err)
	require.NotNil(t, rootAgent)
	assert.Equal(t, "root", rootAgent.Name())

	// Verify the welcome message
	assert.Contains(t, rootAgent.WelcomeMessage(), "Hello! I'm here to create agents for you.")

	// Verify tools are available
	tools, err := rootAgent.Tools(ctx)
	require.NoError(t, err)
	require.NotEmpty(t, tools)

	// Check that both shell and filesystem tools are available
	toolNames := make([]string, 0, len(tools))
	for _, tool := range tools {
		toolNames = append(toolNames, tool.Name)
	}
	assert.Contains(t, toolNames, "shell")
	// Filesystem tool provides multiple tools
	assert.Contains(t, toolNames, "read_file")
	assert.Contains(t, toolNames, "write_file")
}

func TestBuildCreatorConfigYAML_MultilineStrings(t *testing.T) {
	t.Parallel()

	// Test with instructions containing newlines to ensure proper YAML formatting
	instructions := "Line 1\n\nLine 2\n\nLine 3"

	data, err := buildCreatorConfigYAML(instructions)
	require.NoError(t, err)

	// The YAML should properly indent multi-line strings
	yamlStr := string(data)
	t.Logf("YAML output:\n%s", yamlStr)

	// Verify the YAML can be parsed
	cfg, err := config.Load(t.Context(), config.NewBytesSource("test", data))
	require.NoError(t, err)

	// Verify the instruction is preserved correctly
	assert.Equal(t, instructions, cfg.Agents[0].Instruction)

	// Also verify welcome message with newlines is preserved
	assert.Contains(t, cfg.Agents[0].WelcomeMessage, "\n",
		"welcome message should contain newlines")
}
