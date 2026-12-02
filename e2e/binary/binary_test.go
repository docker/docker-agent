//go:build binary_required

package binary

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const binDir = "../../bin"

func TestHelpInAllExecMode(t *testing.T) {
	t.Parallel()
	t.Run("cli plugin help", func(t *testing.T) {
		res, err := ExecWithContext(t.Context(), "docker", "agent", "help")
		require.NoError(t, err)
		require.Contains(t, res.Stdout, "docker agent run ./agent.yaml")
	})

	t.Run("docker-agent help", func(t *testing.T) {
		res, err := ExecWithContext(t.Context(), binDir+"/docker-agent", "help")
		require.NoError(t, err)
		require.Contains(t, res.Stdout, "docker-agent run ./agent.yaml")
	})
}

func TestExecMissingKeys(t *testing.T) {
	t.Parallel()
	t.Run("cli plugin exec", func(t *testing.T) {
		res, err := ExecWithContext(t.Context(), "docker", "agent", "run", "--exec", "./test-agent.yaml")
		require.Error(t, err)
		require.Contains(t, res.Stderr, "environment variables must be set")
		require.Contains(t, res.Stderr, "OPENAI_API_KEY")
	})

	t.Run("docker-agent exec", func(t *testing.T) {
		res, err := ExecWithContext(t.Context(), binDir+"/docker-agent", "run", "--exec", "./test-agent.yaml")
		require.Error(t, err)
		require.Contains(t, res.Stderr, "environment variables must be set")
		require.Contains(t, res.Stderr, "OPENAI_API_KEY")
	})
}

func TestAutoComplete(t *testing.T) {
	t.Parallel()
	t.Run("cli plugin auto-complete docker-agent", func(t *testing.T) {
		res, err := ExecWithContext(t.Context(), binDir+"/docker-agent", "__complete", "ser")
		require.NoError(t, err)
		props := lines(res.Stdout)
		require.Contains(t, props[0], "serve")
	})

	t.Run("cli plugin auto-complete docker-agent sub commands", func(t *testing.T) {
		res, err := ExecWithContext(t.Context(), binDir+"/docker-agent", "__complete", "serve", "")
		require.NoError(t, err)
		commands := completions(res.Stdout)
		for _, name := range []string{"a2a", "acp", "ag-ui", "api", "chat", "mcp"} {
			require.Contains(t, commands, name)
		}
		require.Contains(t, commands["a2a"], "Start an agent as an A2A")
	})

	t.Run("cli plugin auto-complete docker agent", func(t *testing.T) {
		res, err := ExecWithContextAndEnv(t.Context(), []string{"DOCKER_CLI_PLUGIN_ORIGINAL_CLI_COMMAND=/docker-agent"}, binDir+"/docker-agent", "__complete", "agent", "ser")
		require.NoError(t, err)
		props := lines(res.Stdout)
		require.Contains(t, props[0], "serve")
	})

	t.Run("cli plugin auto-complete docker agent sub commands", func(t *testing.T) {
		res, err := ExecWithContextAndEnv(t.Context(), []string{"DOCKER_CLI_PLUGIN_ORIGINAL_CLI_COMMAND=/docker-agent"}, binDir+"/docker-agent", "__complete", "agent", "serve", "")
		require.NoError(t, err)
		commands := completions(res.Stdout)
		for _, name := range []string{"a2a", "acp", "ag-ui"} {
			require.Contains(t, commands, name)
		}
	})
}

// completions maps each completed command name to its description.
func completions(stdout string) map[string]string {
	out := make(map[string]string)
	for _, line := range lines(stdout) {
		if name, description, ok := strings.Cut(line, "\t"); ok {
			out[name] = description
		}
	}
	return out
}

func lines(s string) []string {
	return strings.Split(s, "\n")
}
