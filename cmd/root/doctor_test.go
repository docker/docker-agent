package root

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/docker/cli/cli"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/chatgpt"
	"github.com/docker/docker-agent/pkg/codingharness"
	"github.com/docker/docker-agent/pkg/config"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/environment"
	"github.com/docker/docker-agent/pkg/model/provider/dmr"
	"github.com/docker/docker-agent/pkg/modelsdev"
	"github.com/docker/docker-agent/pkg/userconfig"
)

// withDoctorTestEnv wires a hermetic doctor command: a map-backed secret
// source chain, a stubbed DMR lister, and an empty user config, so tests
// never exec `docker model` or credential helpers and never read the developer's
// real configuration. The Claude Code probe panics unless a test overrides
// it, proving that configs without a claude-code harness never probe the CLI.
func withDoctorTestEnv(env map[string]string, dmrModels []string, dmrErr error) doctorCmdOption {
	return func(f *doctorFlags) {
		mapProvider := environment.NewMapEnvProvider(env)
		f.runConfig.EnvProviderForTests = mapProvider
		f.runConfig.ModelsDevStoreOverride = modelsdev.NewDatabaseStore(&modelsdev.Database{})
		f.sourcesForTests = []environment.Source{{Name: "environment", Provider: mapProvider}}
		f.loadHookDropIns = func() *latest.HooksConfig { return nil }
		f.dmrLister = func(context.Context) ([]string, error) { return dmrModels, dmrErr }
		f.loadUserConfig = func() (*userconfig.Config, error) { return &userconfig.Config{}, nil }
		f.claudeProbe = func(context.Context) codingharness.ClaudeCLIStatus {
			panic("doctor test: the Claude Code CLI probe must only run for claude-code harness configs")
		}
	}
}

// withClaudeProbe overrides the Claude Code CLI probe with a canned status.
func withClaudeProbe(status codingharness.ClaudeCLIStatus) doctorCmdOption {
	return func(f *doctorFlags) {
		f.claudeProbe = func(context.Context) codingharness.ClaudeCLIStatus { return status }
	}
}

func executeDoctor(t *testing.T, args []string, opts ...doctorCmdOption) (string, error) {
	t.Helper()

	defaultStoreOpt := func(f *doctorFlags) {
		f.runConfig.ModelsDevStoreOverride = modelsdev.NewDatabaseStore(&modelsdev.Database{})
	}
	var buf bytes.Buffer
	cmd := newDoctorCmd(append([]doctorCmdOption{defaultStoreOpt}, opts...)...)
	cmd.SilenceErrors = true
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	cmd.SetArgs(args)

	err := cmd.Execute()
	return buf.String(), err
}

func TestDoctorCommand_ReportsCredentialSource(t *testing.T) {
	t.Parallel()

	output, err := executeDoctor(t, nil, withDoctorTestEnv(
		map[string]string{"ANTHROPIC_API_KEY": "sk-secret-value"},
		[]string{"ai/qwen3:latest"}, nil,
	))

	require.NoError(t, err)
	assert.Regexp(t, `anthropic\s+found\s+ANTHROPIC_API_KEY\s+environment`, output)
	assert.Regexp(t, `openai\s+not set\s+OPENAI_API_KEY\s+-`, output)
	assert.Contains(t, output, "auto -> anthropic/claude-sonnet-5-6")
	assert.Contains(t, output, "No issues found.")
	assert.NotContains(t, output, "sk-secret-value", "secret values must never be printed")
}

func TestDoctorCommand_SourcePrecedenceMatchesProviderChain(t *testing.T) {
	t.Parallel()

	fileProvider := environment.NewMapEnvProvider(map[string]string{"OPENAI_API_KEY": "from-file"})
	osProvider := environment.NewMapEnvProvider(map[string]string{"OPENAI_API_KEY": "from-env"})

	output, err := executeDoctor(t, nil, func(f *doctorFlags) {
		f.runConfig.EnvProviderForTests = environment.NewMultiProvider(fileProvider, osProvider)
		f.sourcesForTests = []environment.Source{
			{Name: "env-file", Provider: fileProvider},
			{Name: "environment", Provider: osProvider},
		}
		f.dmrLister = func(context.Context) ([]string, error) { return nil, nil }
		f.loadUserConfig = func() (*userconfig.Config, error) { return &userconfig.Config{}, nil }
	})

	require.NoError(t, err)
	assert.Regexp(t, `openai\s+found\s+OPENAI_API_KEY\s+env-file`, output)
}

func TestDoctorCommand_ChatGPTLoginSource(t *testing.T) {
	t.Parallel()

	// The chatgpt-login source serves the virtual CHATGPT_OAUTH_TOKEN
	// variable from the stored browser sign-in.
	login := environment.NewMapEnvProvider(map[string]string{"CHATGPT_OAUTH_TOKEN": "chatgpt-access-token"})

	output, err := executeDoctor(t, nil, func(f *doctorFlags) {
		f.runConfig.EnvProviderForTests = login
		f.sourcesForTests = []environment.Source{
			{Name: "environment", Provider: environment.NewMapEnvProvider(nil)},
			{Name: "chatgpt-login", Provider: login},
		}
		f.dmrLister = func(context.Context) ([]string, error) { return []string{"ai/qwen3:latest"}, nil }
		f.loadUserConfig = func() (*userconfig.Config, error) { return &userconfig.Config{}, nil }
	})

	require.NoError(t, err)
	assert.Regexp(t, `chatgpt\s+found\s+CHATGPT_OAUTH_TOKEN\s+chatgpt-login`, output)
	assert.Contains(t, output, "auto -> chatgpt/gpt-5.6")
	assert.Contains(t, output, "No issues found.")
	assert.NotContains(t, output, "chatgpt-access-token", "secret values must never be printed")
}

func TestDoctorChatGPTEndpointCredentials(t *testing.T) {
	path := filepath.Join(t.TempDir(), "chatgpt-auth.json")
	require.NoError(t, os.WriteFile(path, []byte(`{"access_token":"stored"}`), 0o600))
	t.Cleanup(chatgpt.SetCredentialsPathForTests(path))
	for _, tc := range []struct {
		name, endpoint, token, wantSource string
	}{
		{name: "default", wantSource: "chatgpt-login"},
		{name: "custom", endpoint: "https://custom.invalid"},
		{name: "blank", endpoint: "https://custom.invalid", token: " "},
		{name: "explicit", endpoint: "https://custom.invalid", token: "explicit", wantSource: "environment"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &latest.Config{
				Models: map[string]latest.ModelConfig{"model": {Provider: "chatgpt", Model: "gpt-5.2", BaseURL: tc.endpoint}},
				Agents: []latest.AgentConfig{{Name: "root", Model: "model"}},
			}
			values := map[string]string{}
			if tc.token != "" {
				values[chatgpt.TokenEnvVar] = tc.token
			}
			sources := []environment.Source{
				{Name: "environment", Provider: environment.NewMapEnvProvider(values)},
				{Name: "chatgpt-login", Provider: environment.NewChatGPTLoginProvider()},
			}
			var report doctorReport
			env := environment.NewPrefixedProvider(environment.SourceProviders(sources)...)
			var flags doctorFlags
			flags.checkAgentFile(t.Context(), "agent.yaml", cfg, env, sources, &report)
			require.Len(t, report.AgentFile.Requirements, 1)
			req := report.AgentFile.Requirements[0]
			assert.Equal(t, tc.wantSource, req.Source)
			assert.Equal(t, tc.wantSource != "", req.Found)
			assert.Equal(t, tc.wantSource == "", len(report.Issues) > 0)
		})
	}
}

func TestDoctorCommand_ChatGPTDefaultModelWithoutLoginSuggestsSignIn(t *testing.T) {
	t.Parallel()

	output, err := executeDoctor(t, nil,
		withDoctorTestEnv(nil, []string{"ai/qwen3:latest"}, nil),
		func(f *doctorFlags) {
			f.runConfig.DefaultModel = &latest.ModelConfig{Provider: "chatgpt", Model: "gpt-5.2"}
		})

	require.Error(t, err, "a default model without credentials is an issue")
	assert.Regexp(t, `chatgpt\s+not set\s+CHATGPT_OAUTH_TOKEN`, output)
	assert.Contains(t, output, "sign in with `docker agent setup` (pick chatgpt) or set CHATGPT_OAUTH_TOKEN")
}

func TestDoctorCommand_EmptyValueIsNotACredential(t *testing.T) {
	t.Parallel()

	output, err := executeDoctor(t, nil, withDoctorTestEnv(
		map[string]string{"OPENAI_API_KEY": "", "MISTRAL_API_KEY": "key"},
		[]string{"ai/qwen3:latest"}, nil,
	))

	require.NoError(t, err)
	assert.Regexp(t, `openai\s+not set`, output)
	assert.Regexp(t, `mistral\s+found\s+MISTRAL_API_KEY\s+environment`, output)
}

func TestDoctorCommand_NoUsableModel(t *testing.T) {
	t.Parallel()

	output, err := executeDoctor(t, nil, withDoctorTestEnv(nil, nil, dmr.ErrNotInstalled))

	require.Error(t, err)
	statusErr, ok := errors.AsType[cli.StatusError](err)
	require.True(t, ok, "expected a cli.StatusError, got %T", err)
	assert.Equal(t, 1, statusErr.StatusCode)

	assert.Contains(t, output, "Status: not installed")
	assert.Contains(t, output, "Issues")
	assert.Contains(t, output, "no usable model")
	assert.Contains(t, output, environment.SecretsDocsURL)
	assert.Contains(t, output, dmrDocsURL)
}

func TestDoctorCommand_DMRUnreachable(t *testing.T) {
	t.Parallel()

	output, err := executeDoctor(t, nil, withDoctorTestEnv(nil, nil, errors.New("connection refused")))

	require.Error(t, err)
	assert.Contains(t, output, "Status: unreachable: connection refused")
	assert.Contains(t, output, "no usable model")
}

func TestDoctorCommand_DMRModelNotPulled(t *testing.T) {
	t.Parallel()

	// DMR reachable with no models pulled: the run would offer a pull, so it
	// is a note on the selection, not an issue.
	output, err := executeDoctor(t, nil, withDoctorTestEnv(nil, nil, nil))

	require.NoError(t, err)
	assert.Contains(t, output, "auto -> dmr/ai/qwen3:latest")
	assert.Contains(t, output, "docker model pull ai/qwen3:latest")
	assert.Contains(t, output, "No issues found.")
}

func TestDoctorCommand_DMRPrefersLocalModel(t *testing.T) {
	t.Parallel()

	output, err := executeDoctor(t, nil, withDoctorTestEnv(nil, []string{"ai/smollm2"}, nil))

	require.NoError(t, err)
	assert.Contains(t, output, "auto -> dmr/ai/smollm2")
	assert.Contains(t, output, "- ai/smollm2")
	assert.Contains(t, output, "No issues found.")
}

func TestDoctorCommand_InvalidUserConfig(t *testing.T) {
	t.Parallel()

	output, err := executeDoctor(t, nil,
		withDoctorTestEnv(map[string]string{"ANTHROPIC_API_KEY": "sk-secret"}, []string{"ai/qwen3:latest"}, nil),
		func(f *doctorFlags) {
			f.loadUserConfig = func() (*userconfig.Config, error) {
				return nil, errors.New("failed to parse config file")
			}
		})

	require.Error(t, err)
	assert.Contains(t, output, "User configuration")
	assert.Contains(t, output, "cannot be parsed")
}

func TestDoctorCommand_DefaultModelWithoutCredential(t *testing.T) {
	t.Parallel()

	output, err := executeDoctor(t, nil, func(f *doctorFlags) {
		mapProvider := environment.NewMapEnvProvider(nil)
		f.runConfig.EnvProviderForTests = mapProvider
		f.sourcesForTests = []environment.Source{{Name: "environment", Provider: mapProvider}}
		f.dmrLister = func(context.Context) ([]string, error) { return []string{"ai/qwen3:latest"}, nil }
		f.loadUserConfig = func() (*userconfig.Config, error) {
			return &userconfig.Config{
				DefaultModel: &latest.FlexibleModelConfig{
					ModelConfig: latest.ModelConfig{Provider: "openai", Model: "gpt-5"},
				},
			}, nil
		}
	})

	require.Error(t, err)
	assert.Contains(t, output, "auto -> openai/gpt-5 (configured default model)")
	assert.Contains(t, output, "no credential for provider openai")
	assert.Contains(t, output, "OPENAI_API_KEY")
}

func TestDoctorCommand_ModelsGateway(t *testing.T) {
	t.Parallel()

	output, err := executeDoctor(t, []string{"--models-gateway", "https://gateway.example.com"},
		withDoctorTestEnv(nil, nil, dmr.ErrNotInstalled))

	require.NoError(t, err)
	assert.Contains(t, output, "https://gateway.example.com")
	assert.Contains(t, output, "credentials are supplied by the models gateway")
	assert.Contains(t, output, "No issues found.")
}

func TestDoctorCommand_DockerGatewayNeedsSignIn(t *testing.T) {
	t.Parallel()

	output, err := executeDoctor(t, []string{"--models-gateway", "https://api.docker.com/gateway"},
		withDoctorTestEnv(nil, nil, dmr.ErrNotInstalled))

	require.Error(t, err)
	assert.Contains(t, output, "requires a Docker sign-in")
	assert.Contains(t, output, "docker login")

	output, err = executeDoctor(t, []string{"--models-gateway", "https://api.docker.com/gateway"},
		withDoctorTestEnv(map[string]string{"DOCKER_TOKEN": "jwt"}, nil, dmr.ErrNotInstalled))

	require.NoError(t, err)
	assert.Contains(t, output, "No issues found.")
}

func TestDoctorCommand_JSON(t *testing.T) {
	t.Parallel()

	output, err := executeDoctor(t, []string{"--json"}, withDoctorTestEnv(
		map[string]string{"OPENAI_API_KEY": "sk-json-secret"},
		[]string{"ai/qwen3:latest"}, nil,
	))

	require.NoError(t, err)
	assert.NotContains(t, output, "sk-json-secret", "secret values must never be printed")

	var report doctorReport
	require.NoError(t, json.Unmarshal([]byte(output), &report))

	assert.Equal(t, dmrStatusReachable, report.DMR.Status)
	assert.Equal(t, []string{"ai/qwen3:latest"}, report.DMR.Models)
	assert.Equal(t, "openai", report.AutoModel.Provider)
	assert.Equal(t, "gpt-5.6", report.AutoModel.Model)
	assert.True(t, report.AutoModel.Usable)
	assert.Empty(t, report.Issues)

	byProvider := map[string]doctorProviderStatus{}
	for _, p := range report.Providers {
		byProvider[p.Provider] = p
	}
	assert.True(t, byProvider["openai"].Found)
	assert.Equal(t, "OPENAI_API_KEY", byProvider["openai"].EnvVar)
	assert.Equal(t, "environment", byProvider["openai"].Source)
	assert.False(t, byProvider["anthropic"].Found)
}

func TestDoctorCommand_JSONReportsGitHubCopilot(t *testing.T) {
	t.Parallel()

	output, err := executeDoctor(t, []string{"--json"}, withDoctorTestEnv(
		map[string]string{"GH_TOKEN": "gh-token"},
		[]string{"ai/qwen3:latest"}, nil,
	))

	require.NoError(t, err)
	assert.NotContains(t, output, "gh-token", "secret values must never be printed")

	var report doctorReport
	require.NoError(t, json.Unmarshal([]byte(output), &report))

	byProvider := map[string]doctorProviderStatus{}
	for _, p := range report.Providers {
		byProvider[p.Provider] = p
	}

	copilot := byProvider["github-copilot"]
	assert.True(t, copilot.Found)
	assert.Equal(t, []string{"GITHUB_TOKEN", "GH_TOKEN"}, copilot.EnvVars)
	assert.Equal(t, "GH_TOKEN", copilot.EnvVar)
	assert.Equal(t, "environment", copilot.Source)
	assert.Equal(t, "github-copilot", report.AutoModel.Provider)
	assert.Equal(t, config.DefaultModels["github-copilot"], report.AutoModel.Model)
}

func writeDoctorAgentFile(t *testing.T) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "agent.yaml")
	require.NoError(t, os.WriteFile(path, []byte(`
agents:
  root:
    model: openai/gpt-5
    instruction: test agent
`), 0o600))
	return path
}

func TestDoctorCommand_AgentFileMissingVars(t *testing.T) {
	t.Parallel()

	path := writeDoctorAgentFile(t)

	output, err := executeDoctor(t, []string{path}, withDoctorTestEnv(
		map[string]string{"ANTHROPIC_API_KEY": "key"},
		[]string{"ai/qwen3:latest"}, nil,
	))

	require.Error(t, err)
	statusErr, ok := errors.AsType[cli.StatusError](err)
	require.True(t, ok, "expected a cli.StatusError, got %T", err)
	assert.Equal(t, 1, statusErr.StatusCode)

	assert.Contains(t, output, "Agent requirements: "+path)
	assert.Regexp(t, `OPENAI_API_KEY\s+models\s+not set\s+-`, output)
	assert.Contains(t, output, "requires environment variables that are not set: OPENAI_API_KEY")
}

func TestDoctorCommand_AgentFileVarsSatisfied(t *testing.T) {
	t.Parallel()

	path := writeDoctorAgentFile(t)

	output, err := executeDoctor(t, []string{path}, withDoctorTestEnv(
		map[string]string{"OPENAI_API_KEY": "key"},
		[]string{"ai/qwen3:latest"}, nil,
	))

	require.NoError(t, err)
	assert.Regexp(t, `OPENAI_API_KEY\s+models\s+found\s+environment`, output)
	assert.Contains(t, output, "No issues found.")
}

func TestDoctorCommand_AgentFileVarsSatisfiedByPrefixedName(t *testing.T) {
	t.Parallel()

	path := writeDoctorAgentFile(t)

	output, err := executeDoctor(t, []string{path}, withDoctorTestEnv(
		map[string]string{"DOCKER_AGENT_ENV_OPENAI_API_KEY": "key"},
		[]string{"ai/qwen3:latest"}, nil,
	))

	require.NoError(t, err)
	assert.Regexp(t, `OPENAI_API_KEY\s+models\s+found\s+environment \(DOCKER_AGENT_ENV_OPENAI_API_KEY\)`, output)
	assert.Regexp(t, `openai\s+found\s+OPENAI_API_KEY\s+environment \(DOCKER_AGENT_ENV_OPENAI_API_KEY\)`, output)
	assert.Contains(t, output, "No issues found.")
}

func TestDoctorCommand_AgentFileBehindGateway(t *testing.T) {
	t.Parallel()

	// A models gateway supplies model credentials, so the file's model env
	// vars are not required (mirrors the run-time preflight).
	path := writeDoctorAgentFile(t)

	output, err := executeDoctor(t, []string{"--models-gateway", "https://gateway.example.com", path},
		withDoctorTestEnv(nil, []string{"ai/qwen3:latest"}, nil))

	require.NoError(t, err)
	assert.Contains(t, output, "No environment variables required.")
	assert.Contains(t, output, "No issues found.")
}

func TestDoctorCommand_AgentFileNotFound(t *testing.T) {
	t.Parallel()

	_, err := executeDoctor(t, []string{filepath.Join(t.TempDir(), "missing.yaml")},
		withDoctorTestEnv(nil, []string{"ai/qwen3:latest"}, nil))

	require.Error(t, err)
}

// writeDoctorClaudeHarnessAgentFile writes an agent file whose root agent
// delegates to a claude-code harness.
func writeDoctorClaudeHarnessAgentFile(t *testing.T) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "claude-agent.yaml")
	require.NoError(t, os.WriteFile(path, []byte(`
agents:
  root:
    description: Claude Code specialist
    instruction: test harness agent
    harness:
      type: claude-code
      effort: xhigh
`), 0o600))
	return path
}

func TestDoctorCommand_ClaudeHarnessAuthenticated(t *testing.T) {
	t.Parallel()

	path := writeDoctorClaudeHarnessAgentFile(t)

	output, err := executeDoctor(t, []string{path},
		withDoctorTestEnv(nil, []string{"ai/qwen3:latest"}, nil),
		withClaudeProbe(codingharness.ClaudeCLIStatus{
			State:            codingharness.ClaudeStateAuthenticated,
			Version:          "2.1.210 (Claude Code)",
			AuthMethod:       "claude.ai",
			APIProvider:      "firstParty",
			SubscriptionType: "pro",
		}))

	require.NoError(t, err)
	assert.Contains(t, output, "Claude Code harness")
	assert.Contains(t, output, "Status: logged in (auth: claude.ai, api: firstParty, subscription: pro)")
	assert.Contains(t, output, "Version: 2.1.210 (Claude Code)")
	assert.Contains(t, output, "No issues found.")
}

func TestDoctorCommand_ClaudeHarnessNotInstalled(t *testing.T) {
	t.Parallel()

	path := writeDoctorClaudeHarnessAgentFile(t)

	output, err := executeDoctor(t, []string{path},
		withDoctorTestEnv(nil, []string{"ai/qwen3:latest"}, nil),
		withClaudeProbe(codingharness.ClaudeCLIStatus{
			State:  codingharness.ClaudeStateNotInstalled,
			Detail: "the `claude` CLI was not found in PATH",
		}))

	require.Error(t, err)
	statusErr, ok := errors.AsType[cli.StatusError](err)
	require.True(t, ok, "expected a cli.StatusError, got %T", err)
	assert.Equal(t, 1, statusErr.StatusCode)

	assert.Contains(t, output, "Claude Code harness")
	assert.Contains(t, output, "not found in PATH")
	assert.Contains(t, output, codingharness.ClaudeInstallDocsURL)
	assert.Contains(t, output, "log in with `claude auth login --claudeai`")
}

func TestDoctorCommand_ClaudeHarnessUnauthenticated(t *testing.T) {
	t.Parallel()

	path := writeDoctorClaudeHarnessAgentFile(t)

	output, err := executeDoctor(t, []string{path},
		withDoctorTestEnv(nil, []string{"ai/qwen3:latest"}, nil),
		withClaudeProbe(codingharness.ClaudeCLIStatus{
			State:   codingharness.ClaudeStateUnauthenticated,
			Version: "2.1.210 (Claude Code)",
		}))

	require.Error(t, err)
	assert.Contains(t, output, "Status: installed (2.1.210 (Claude Code)), not logged in")
	assert.Contains(t, output, "run `claude auth login --claudeai`")
	assert.Contains(t, output, "same OS user and environment")
}

func TestDoctorCommand_ClaudeHarnessAuthCheckFailed(t *testing.T) {
	t.Parallel()

	path := writeDoctorClaudeHarnessAgentFile(t)

	output, err := executeDoctor(t, []string{path},
		withDoctorTestEnv(nil, []string{"ai/qwen3:latest"}, nil),
		withClaudeProbe(codingharness.ClaudeCLIStatus{
			State:   codingharness.ClaudeStateAuthCheckFailed,
			Version: "2.1.210 (Claude Code)",
			Detail:  "`claude auth status` failed: exit status 1",
		}))

	require.Error(t, err)
	assert.Contains(t, output, "login check failed")
	assert.Contains(t, output, "exit status 1")
	assert.Contains(t, output, "could not be verified")
}

func TestDoctorCommand_ClaudeHarnessJSON(t *testing.T) {
	t.Parallel()

	path := writeDoctorClaudeHarnessAgentFile(t)

	output, err := executeDoctor(t, []string{"--json", path},
		withDoctorTestEnv(nil, []string{"ai/qwen3:latest"}, nil),
		withClaudeProbe(codingharness.ClaudeCLIStatus{
			State:            codingharness.ClaudeStateAuthenticated,
			Version:          "2.1.210 (Claude Code)",
			AuthMethod:       "claude.ai",
			APIProvider:      "firstParty",
			SubscriptionType: "pro",
		}))

	require.NoError(t, err)
	assert.NotContains(t, output, "email", "identity fields must never appear in the report")

	var report doctorReport
	require.NoError(t, json.Unmarshal([]byte(output), &report))
	require.NotNil(t, report.AgentFile)
	require.NotNil(t, report.AgentFile.ClaudeCode)
	assert.Equal(t, codingharness.ClaudeStateAuthenticated, report.AgentFile.ClaudeCode.State)
	assert.Equal(t, "2.1.210 (Claude Code)", report.AgentFile.ClaudeCode.Version)
	assert.Equal(t, "claude.ai", report.AgentFile.ClaudeCode.AuthMethod)
	assert.Equal(t, "pro", report.AgentFile.ClaudeCode.SubscriptionType)
	assert.Empty(t, report.Issues)
}

// An agent file without a claude-code harness must not probe the CLI at all:
// the withDoctorTestEnv probe panics when called, and the section must not
// appear. Harnesses of other types do not trigger the probe either.
func TestDoctorCommand_NoClaudeHarnessDoesNotProbe(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "codex-agent.yaml")
	require.NoError(t, os.WriteFile(path, []byte(`
agents:
  root:
    description: Codex specialist
    instruction: test harness agent
    harness:
      type: codex
`), 0o600))

	output, err := executeDoctor(t, []string{path},
		withDoctorTestEnv(nil, []string{"ai/qwen3:latest"}, nil))

	require.NoError(t, err)
	assert.NotContains(t, output, "Claude Code harness")
	assert.Contains(t, output, "No issues found.")
}

// A file whose agents all delegate to coding harnesses needs no model from
// Docker Agent: a machine without provider credentials or Docker Model Runner
// must still pass as long as the harness itself is ready. Bare `doctor` in
// the same environment stays an issue (see TestDoctorCommand_NoUsableModel).
func TestDoctorCommand_HarnessOnlyFileDoesNotNeedAutoModel(t *testing.T) {
	t.Parallel()

	path := writeDoctorClaudeHarnessAgentFile(t)
	opts := []doctorCmdOption{
		withDoctorTestEnv(nil, nil, dmr.ErrNotInstalled),
		withClaudeProbe(codingharness.ClaudeCLIStatus{
			State:            codingharness.ClaudeStateAuthenticated,
			Version:          "2.1.210 (Claude Code)",
			AuthMethod:       "claude.ai",
			APIProvider:      "firstParty",
			SubscriptionType: "pro",
		}),
	}

	output, err := executeDoctor(t, []string{path}, opts...)

	require.NoError(t, err, "a harness-only file must not fail for the unused auto model")
	assert.Contains(t, output, "Status: logged in (auth: claude.ai, api: firstParty, subscription: pro)")
	assert.Contains(t, output, "Note: not required: every agent in "+path+" runs through a coding harness")
	assert.NotContains(t, output, "no usable model")
	assert.Contains(t, output, "No issues found.")

	output, err = executeDoctor(t, []string{"--json", path}, opts...)

	require.NoError(t, err)
	var report doctorReport
	require.NoError(t, json.Unmarshal([]byte(output), &report))
	assert.False(t, report.AutoModel.Usable, "the JSON must stay truthful: the auto model itself is still unusable")
	assert.Contains(t, report.AutoModel.Note, "not required")
	assert.Empty(t, report.Issues)
}

// The harness-only demotion only covers the auto model: a harness that is not
// ready to run stays a blocking issue even when no model setup exists.
func TestDoctorCommand_HarnessOnlyFileStillFailsForUnreadyHarness(t *testing.T) {
	t.Parallel()

	path := writeDoctorClaudeHarnessAgentFile(t)

	output, err := executeDoctor(t, []string{path},
		withDoctorTestEnv(nil, nil, dmr.ErrNotInstalled),
		withClaudeProbe(codingharness.ClaudeCLIStatus{
			State:  codingharness.ClaudeStateNotInstalled,
			Detail: "the `claude` CLI was not found in PATH",
		}))

	require.Error(t, err)
	assert.NotContains(t, output, "no usable model")
	assert.Contains(t, output, "not found in PATH")
}

// A mixed file keeps the model-backed agents' requirements: the global model
// diagnosis stays blocking even though one agent runs through a harness.
func TestDoctorCommand_MixedFileStillFailsForModelSetup(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "mixed-agent.yaml")
	require.NoError(t, os.WriteFile(path, []byte(`
agents:
  root:
    model: openai/gpt-5
    instruction: route coding tasks
    sub_agents:
      - coder
  coder:
    description: Claude Code specialist
    instruction: test harness agent
    harness:
      type: claude-code
`), 0o600))

	output, err := executeDoctor(t, []string{path},
		withDoctorTestEnv(nil, nil, dmr.ErrNotInstalled),
		withClaudeProbe(codingharness.ClaudeCLIStatus{
			State:   codingharness.ClaudeStateAuthenticated,
			Version: "2.1.210 (Claude Code)",
		}))

	require.Error(t, err, "a model-backed agent still needs the model setup")
	assert.Contains(t, output, "no usable model")
	assert.NotContains(t, output, "runs through a coding harness")
}

// An unusable auto model only blocks a file that may need it.
func TestDoctorCommand_AutoModelIssueDependsOnFile(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, gateway, file string
		ready               bool
	}{
		{name: "own model and harness", ready: true, file: `agents: {root: {model: local/m}, coder: {harness: {type: codex}}}`},
		{name: "first_available", ready: true, file: `{models: {main: {first_available: [openai/gpt-5, local/m]}}, agents: {root: {model: main}}}`},
		{name: "provider defined in the model", ready: true, file: `{models: {main: {provider: mine, model: m, base_url: "http://localhost:9999/v1", provider_opts: {api_type: openai_chatcompletions}}}, agents: {root: {model: main}}}`},
		{name: "unknown provider", file: `{models: {main: {provider: mine, model: m, base_url: "http://localhost:9999/v1"}}, agents: {root: {model: main}}}`},
		{name: "auto", file: `agents: {root: {model: "local/m,auto"}}`},
		{name: "dmr compaction model with a base_url", file: `{models: {small: {provider: dmr, model: ai/qwen3, base_url: "http://127.0.0.1:12434/engines/v1"}}, agents: {root: {model: local/m, compaction_model: small}}}`},
		{name: "routing", file: `{models: {main: {provider: local, model: m, routing: [{model: local/n, examples: [hi]}]}}, agents: {root: {model: main}}}`},
		{name: "model picker", file: `agents: {root: {model: local/m, toolsets: [{type: model_picker, models: [dmr/ai/qwen3]}]}}`},
		{name: "toolset model of a harness", file: `agents: {root: {model: local/m}, coder: {harness: {type: codex}, toolsets: [{type: think, model: dmr/ai/qwen3}]}}`},
		{name: "skills", file: `agents: {root: {model: local/m, skills: true}}`},
		{name: "hook", file: `agents: {root: {model: local/m, hooks: {pre_tool_use: [{hooks: [{type: model, model: dmr/ai/qwen3, prompt: p, schema: pre_tool_use_decision}]}]}}}`},
		{name: "external agent", file: `agents: {root: {model: local/m, sub_agents: ["example/agent:latest"]}}`},
		{name: "fallback without credential", file: `agents: {root: {model: local/m, fallback: {models: [openai/gpt-5]}}}`},
		{name: "openai with a base_url", file: `{models: {main: {provider: openai, model: gpt-5, base_url: "http://localhost:9998/v1"}}, agents: {root: {model: main}}}`},
		{name: "base_url with a missing variable", file: `{models: {main: {provider: local, model: m, base_url: "${env.MISSING_URL}/v1"}}, agents: {root: {model: main}}}`},
		{name: "token_key of the provider", file: `{providers: {keyed: {base_url: "http://localhost:9999/v1", token_key: LOCAL_KEY}}, models: {main: {provider: keyed, model: m, base_url: "http://localhost:9998/v1"}}, agents: {root: {model: main}}}`},
		{name: "title model without credential", file: `{models: {main: {provider: local, model: m, title_model: openai/gpt-5}}, agents: {root: {model: main}}}`},
		{name: "gateway sign-in", gateway: "https://api.docker.com/gateway", file: `agents: {root: {model: local/m}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			path := filepath.Join(t.TempDir(), "agent.yaml")
			require.NoError(t, os.WriteFile(path, []byte(tc.file), 0o600))

			output, err := executeDoctor(t, []string{"--models-gateway", tc.gateway, path},
				withDoctorTestEnv(nil, nil, dmr.ErrNotInstalled), func(f *doctorFlags) {
					f.loadUserConfig = func() (*userconfig.Config, error) {
						return &userconfig.Config{Providers: map[string]latest.ProviderConfig{"local": {BaseURL: "http://localhost:9999/v1"}}}, nil
					}
				})

			if tc.ready {
				require.NoError(t, err, output)
				assert.Contains(t, output, "not required: the agents in "+path+" use their own models")
			} else {
				require.Error(t, err)
				assert.NotContains(t, output, "not required")
			}
		})
	}
}

func TestCredentialCandidates(t *testing.T) {
	t.Parallel()

	assert.Equal(t, "-", credentialCandidates(nil))
	assert.Equal(t, "OPENAI_API_KEY", credentialCandidates([]string{"OPENAI_API_KEY"}))
	assert.Equal(t, "GOOGLE_API_KEY (+2 more)", credentialCandidates([]string{"GOOGLE_API_KEY", "GEMINI_API_KEY", "GOOGLE_GENAI_USE_VERTEXAI"}))
}

func TestDoctorCommand_AutoSelectionSeesOverride(t *testing.T) {
	t.Parallel()

	output, err := executeDoctor(t, nil, withDoctorTestEnv(
		map[string]string{"DOCKER_AGENT_ENV_ANTHROPIC_API_KEY": "key"},
		nil, errors.New("connection refused"),
	))

	require.NoError(t, err)
	assert.Contains(t, output, "auto -> anthropic/claude-sonnet-5-6")
}

func TestDoctorCommand_ProviderJSONKeepsCanonicalEnvVar(t *testing.T) {
	t.Parallel()

	output, err := executeDoctor(t, []string{"--json"}, withDoctorTestEnv(
		map[string]string{"DOCKER_AGENT_ENV_ANTHROPIC_API_KEY": "key"},
		[]string{"ai/qwen3:latest"}, nil,
	))

	require.NoError(t, err)
	var report doctorReport
	require.NoError(t, json.Unmarshal([]byte(output), &report))
	idx := slices.IndexFunc(report.Providers, func(p doctorProviderStatus) bool { return p.Provider == "anthropic" })
	require.GreaterOrEqual(t, idx, 0)
	assert.Equal(t, "ANTHROPIC_API_KEY", report.Providers[idx].EnvVar)
	assert.Equal(t, "DOCKER_AGENT_ENV_ANTHROPIC_API_KEY", report.Providers[idx].FoundAs)
}

func TestFindSource_EmptyOverrideFallsBack(t *testing.T) {
	t.Parallel()

	sources := []environment.Source{
		{Name: "environment", Provider: environment.NewMapEnvProvider(map[string]string{"KEY": "plain"})},
		{Name: "config-env-file", Provider: environment.NewMapEnvProvider(map[string]string{"DOCKER_AGENT_ENV_KEY": ""})},
	}

	source, foundAs, found := findSource(t.Context(), sources, "KEY")
	require.True(t, found)
	assert.Equal(t, "environment", source)
	assert.Equal(t, "KEY", foundAs)
}

func TestFindSource_EmptyOverrideDoesNotHideLaterOverride(t *testing.T) {
	t.Parallel()

	sources := []environment.Source{
		{Name: "environment", Provider: environment.NewMapEnvProvider(map[string]string{"DOCKER_AGENT_ENV_KEY": ""})},
		{Name: "config-env-file", Provider: environment.NewMapEnvProvider(map[string]string{"DOCKER_AGENT_ENV_KEY": "override"})},
	}

	source, foundAs, found := findSource(t.Context(), sources, "KEY")
	require.True(t, found)
	assert.Equal(t, "config-env-file", source)
	assert.Equal(t, "DOCKER_AGENT_ENV_KEY", foundAs)

	value, _ := environment.NewPrefixedProvider(environment.SourceProviders(sources)...).Get(t.Context(), "KEY")
	assert.Equal(t, "override", value, "doctor and the run-time chain must agree")
}

func TestFindSource_SkipsSourcesWithoutValue(t *testing.T) {
	t.Parallel()

	sources := []environment.Source{
		{Name: "empty", Provider: environment.NewMapEnvProvider(map[string]string{"KEY": ""})},
		{Name: "none", Provider: environment.NewNoEnvProvider()},
		{Name: "filled", Provider: environment.NewMapEnvProvider(map[string]string{"KEY": "value"})},
	}

	source, foundAs, found := findSource(t.Context(), sources, "KEY")
	require.True(t, found)
	assert.Equal(t, "filled", source)
	assert.Equal(t, "KEY", foundAs)

	_, _, found = findSource(t.Context(), sources, "OTHER")
	assert.False(t, found)
}

func TestFindSource_PrefixedNameWinsAcrossSources(t *testing.T) {
	t.Parallel()

	sources := []environment.Source{
		{Name: "environment", Provider: environment.NewMapEnvProvider(map[string]string{"KEY": "plain"})},
		{Name: "config-env-file", Provider: environment.NewMapEnvProvider(map[string]string{"DOCKER_AGENT_ENV_KEY": "prefixed"})},
	}

	source, foundAs, found := findSource(t.Context(), sources, "KEY")
	require.True(t, found)
	assert.Equal(t, "config-env-file", source)
	assert.Equal(t, "DOCKER_AGENT_ENV_KEY", foundAs)
}

func TestDoctorEvaluatorGlobalProvider(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "agent.yaml")
	require.NoError(t, os.WriteFile(path, []byte(`
evaluators:
  risk:
    provider: corporate
    model: jev-latest
    type: boolean
    instructions: Assess risk.
agents:
  root:
    model: openai/gpt-5-mini
    hooks:
      tool_guard:
        - hooks:
            - type: evaluator
              evaluator: risk
              evaluator_policy:
                decisions: {"true": ask}
                min_probability: 0.9
                fallback: ask
`), 0o600))
	output, err := executeDoctor(t, []string{path}, withDoctorTestEnv(map[string]string{"OPENAI_API_KEY": "test"}, nil, nil), func(f *doctorFlags) {
		f.loadUserConfig = func() (*userconfig.Config, error) {
			return &userconfig.Config{Providers: map[string]latest.ProviderConfig{"corporate": {Provider: "typesafe", TokenKey: "CORPORATE_KEY"}}}, nil
		}
	})
	require.Error(t, err)
	assert.Contains(t, output, "CORPORATE_KEY")
	assert.Contains(t, output, "evaluators")
}

func TestDoctorGoogleEvaluator(t *testing.T) {
	t.Parallel()
	write := func(t *testing.T, choices string) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), "agent.yaml")
		require.NoError(t, os.WriteFile(path, []byte(`
evaluators:
  risk:
    provider: google
    model: gemini-decision-1
    type: choice
    instructions: Assess risk.
    choices: `+choices+`
agents:
  root:
    model: openai/gpt-5-mini
    hooks:
      tool_guard:
        - hooks:
            - type: evaluator
              evaluator: risk
              evaluator_policy:
                decisions: {unsafe: deny}
                min_probability: 0.9
                fallback: ask
`), 0o600))
		return path
	}

	t.Run("gemini key satisfies the default", func(t *testing.T) {
		t.Parallel()
		output, err := executeDoctor(t, []string{write(t, `{safe: "", unsafe: ""}`)}, withDoctorTestEnv(map[string]string{"OPENAI_API_KEY": "test", "GEMINI_API_KEY": "test"}, nil, nil))
		require.NoError(t, err, output)
		assert.NotContains(t, output, "GOOGLE_API_KEY")
	})
	t.Run("missing key", func(t *testing.T) {
		t.Parallel()
		output, err := executeDoctor(t, []string{write(t, `{safe: "", unsafe: ""}`)}, withDoctorTestEnv(map[string]string{"OPENAI_API_KEY": "test"}, nil, nil))
		require.Error(t, err)
		assert.Contains(t, output, "GOOGLE_API_KEY")
	})
	t.Run("blank keys are missing", func(t *testing.T) {
		t.Parallel()
		output, err := executeDoctor(t, []string{write(t, `{safe: "", unsafe: ""}`)}, withDoctorTestEnv(map[string]string{"OPENAI_API_KEY": "test", "GOOGLE_API_KEY": " "}, nil, nil))
		require.Error(t, err)
		assert.Contains(t, output, "GOOGLE_API_KEY")
	})
	t.Run("blank google key falls back to gemini", func(t *testing.T) {
		t.Parallel()
		output, err := executeDoctor(t, []string{write(t, `{safe: "", unsafe: ""}`)}, withDoctorTestEnv(map[string]string{"OPENAI_API_KEY": "test", "GOOGLE_API_KEY": " ", "GEMINI_API_KEY": "test"}, nil, nil))
		require.NoError(t, err, output)
	})
	t.Run("blank value shadows a lower-priority source", func(t *testing.T) {
		t.Parallel()
		for name, osEnv := range map[string]map[string]string{
			"blank variable": {"OPENAI_API_KEY": "test", "GOOGLE_API_KEY": " "},
			"blank override": {"OPENAI_API_KEY": "test", "DOCKER_AGENT_ENV_GOOGLE_API_KEY": " "},
		} {
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				osProvider := environment.NewMapEnvProvider(osEnv)
				fileProvider := environment.NewMapEnvProvider(map[string]string{"GOOGLE_API_KEY": "from-file"})
				output, err := executeDoctor(t, []string{write(t, `{safe: "", unsafe: ""}`)}, withDoctorTestEnv(nil, nil, nil), func(f *doctorFlags) {
					f.runConfig.EnvProviderForTests = environment.NewPrefixedProvider(osProvider, fileProvider)
					f.sourcesForTests = []environment.Source{{Name: "environment", Provider: osProvider}, {Name: "env-file", Provider: fileProvider}}
				})
				require.Error(t, err)
				assert.Contains(t, output, "GOOGLE_API_KEY")
			})
		}
	})
	t.Run("invalid option key", func(t *testing.T) {
		t.Parallel()
		output, err := executeDoctor(t, []string{"--json", write(t, `{" safe": "", unsafe: ""}`)}, withDoctorTestEnv(map[string]string{"OPENAI_API_KEY": "test", "GEMINI_API_KEY": "test"}, nil, nil))
		require.Error(t, err)
		var report doctorReport
		require.NoError(t, json.Unmarshal([]byte(output), &report))
		assert.Contains(t, report.Issues, `evaluators.risk: choice name " safe" is not a valid Gemini option key`)
	})
}

func TestDoctorEvaluatorResolutionErrors(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		provider *latest.ProviderConfig
		want     string
	}{
		{name: "missing provider", want: `unsupported evaluator provider "corporate"`},
		{name: "unsupported backend", provider: &latest.ProviderConfig{Provider: "anthropic"}, want: `unsupported evaluator provider "anthropic"`},
		{name: "chat api type", provider: &latest.ProviderConfig{Provider: "typesafe", BaseURL: "https://example.com", APIType: "openai_responses"}, want: "evaluator providers do not support auth or api_type"},
		{name: "invalid inherited url", provider: &latest.ProviderConfig{Provider: "typesafe", BaseURL: "https://user:private-secret@example.com"}, want: "base_url must be an HTTP(S) URL without credentials, query, or fragment"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "agent.yaml")
			require.NoError(t, os.WriteFile(path, []byte(`
evaluators:
  risk:
    provider: corporate
    model: jev-latest
    type: boolean
    instructions: Assess risk.
agents:
  root:
    model: openai/gpt-5-mini
    hooks:
      tool_guard:
        - hooks:
            - type: evaluator
              evaluator: risk
              evaluator_policy:
                decisions: {"true": ask}
                min_probability: 0.9
                fallback: ask
`), 0o600))
			output, err := executeDoctor(t, []string{"--json", path}, withDoctorTestEnv(map[string]string{"OPENAI_API_KEY": "test"}, nil, nil), func(f *doctorFlags) {
				f.loadUserConfig = func() (*userconfig.Config, error) {
					cfg := &userconfig.Config{}
					if tc.provider != nil {
						cfg.Providers = map[string]latest.ProviderConfig{"corporate": *tc.provider}
					}
					return cfg, nil
				}
			})
			require.Error(t, err)
			var report doctorReport
			require.NoError(t, json.Unmarshal([]byte(output), &report))
			assert.Contains(t, report.Issues, "evaluators.risk: "+tc.want)
			assert.NotContains(t, output, "private-secret")
		})
	}
}

func TestDoctorCommand_DoesNotRefreshStoredChatGPTLogin(t *testing.T) {
	// Not parallel: swaps the OAuth issuer to count refresh requests and
	// overrides the credentials path.
	home := t.TempDir()
	isolateRootState(t, home)
	t.Setenv("TELEMETRY_ENABLED", "true")

	var refreshes atomic.Int32
	issuer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/oauth/token" {
			refreshes.Add(1)
		}
		http.Error(w, "unexpected token request", http.StatusInternalServerError)
	}))
	t.Cleanup(issuer.Close)
	t.Cleanup(chatgpt.SetAuthBaseURLForTests(issuer.URL))

	credsPath := filepath.Join(home, "chatgpt-auth.json")
	t.Cleanup(chatgpt.SetCredentialsPathForTests(credsPath))

	chatgptStatus := func(t *testing.T, report *doctorReport) doctorProviderStatus {
		t.Helper()
		for _, p := range report.Providers {
			if p.Provider == chatgpt.ProviderName {
				return p
			}
		}
		require.FailNow(t, "the report must list the chatgpt provider")
		return doctorProviderStatus{}
	}

	t.Run("valid stored login is found", func(t *testing.T) {
		// One minute left and a refresh token: AccessToken would refresh this
		// login early, so zero refresh requests proves doctor never calls it.
		creds := fmt.Sprintf(`{"access_token":"stored-access-token","refresh_token":"stored-refresh-token","expires_at":%q}`,
			time.Now().Add(time.Minute).UTC().Format(time.RFC3339))
		require.NoError(t, os.WriteFile(credsPath, []byte(creds), 0o600))
		before, err := os.ReadFile(credsPath)
		require.NoError(t, err)

		stdout, err := runRootCommandWithOutput(t, "doctor", "--json")
		require.NoError(t, err, stdout)

		var report doctorReport
		require.NoError(t, json.Unmarshal([]byte(stdout), &report))
		found := chatgptStatus(t, &report)
		assert.True(t, found.Found, "the stored login must supply the provider credential")
		assert.False(t, found.Expired, "a token with time left has not expired")
		assert.Equal(t, "chatgpt-login", found.Source)
		assert.Equal(t, "chatgpt", report.AutoModel.Provider, "the model check must use the stored login too")
		assert.True(t, report.AutoModel.Usable)

		text, _ := runRootCommandWithOutput(t, "doctor")
		assert.Regexp(t, `(?m)chatgpt\s+found\s+CHATGPT_OAUTH_TOKEN\s+chatgpt-login`, text)
		assert.NotRegexp(t, `(?m)chatgpt\s+expired\s`, text)

		assert.Zero(t, refreshes.Load(), "doctor must not refresh a stored login nearing expiry")
		after, err := os.ReadFile(credsPath)
		require.NoError(t, err)
		assert.Equal(t, before, after, "doctor must leave the credentials file unchanged")
	})

	t.Run("expired stored login is reported expired", func(t *testing.T) {
		// A refresh token is present, so a refresh request would succeed if
		// doctor tried to refresh; zero requests proves it never did.
		creds := fmt.Sprintf(`{"access_token":"stored-access-token","refresh_token":"stored-refresh-token","expires_at":%q}`,
			time.Now().Add(-time.Hour).UTC().Format(time.RFC3339))
		require.NoError(t, os.WriteFile(credsPath, []byte(creds), 0o600))
		before, err := os.ReadFile(credsPath)
		require.NoError(t, err)

		stdout, err := runRootCommandWithOutput(t, "doctor", "--json")
		var report doctorReport
		require.NoError(t, json.Unmarshal([]byte(stdout), &report), "doctor --json must print a report: %v", err)
		expired := chatgptStatus(t, &report)
		assert.False(t, expired.Found, "an expired login supplies no usable credential")
		assert.True(t, expired.Expired)
		assert.Equal(t, "CHATGPT_OAUTH_TOKEN", expired.EnvVar)
		assert.Equal(t, "chatgpt-login", expired.Source)
		assert.NotEqual(t, "chatgpt", report.AutoModel.Provider, "the model check must not select an expired login")

		text, _ := runRootCommandWithOutput(t, "doctor")
		assert.Regexp(t, `(?m)chatgpt\s+expired\s+CHATGPT_OAUTH_TOKEN\s+chatgpt-login`, text)

		assert.Zero(t, refreshes.Load(), "doctor must not refresh a stored login even when it is expired")
		after, err := os.ReadFile(credsPath)
		require.NoError(t, err)
		assert.Equal(t, before, after, "doctor must leave the credentials file unchanged")
	})
}

func TestDoctorEvaluatorGatewayCredentials(t *testing.T) {
	t.Parallel()
	for _, backend := range []string{"typesafe", "openai"} {
		t.Run(backend, func(t *testing.T) {
			t.Parallel()
			cfg := &latest.Config{
				Evaluators: map[string]latest.EvaluatorConfig{"risk": {
					Provider: backend, Model: "model", Type: "boolean", Instructions: "Assess risk.", TokenKey: "CUSTOM_EVALUATOR_KEY",
				}},
				Agents: latest.Agents{{Name: "root", Model: "openai/gpt-5-mini"}},
			}
			config.MergeAgentHooks(cfg, &latest.HooksConfig{ToolGuard: latest.HookMatcherConfigs{{Hooks: latest.HookDefinitions{{
				Type: "evaluator", Evaluator: "risk", EvaluatorPolicy: &latest.EvaluatorPolicy{
					Decisions: map[string]string{"true": "ask"}, MinProbability: 0.9, Fallback: "ask",
				},
			}}}}})
			f := &doctorFlags{runConfig: config.RuntimeConfig{Config: config.Config{ModelsGateway: "http://localhost:7777"}}}
			report := &doctorReport{}
			f.checkAgentFile(t.Context(), "agent.yaml", cfg, environment.NewNoEnvProvider(), nil, report)
			require.NotNil(t, report.AgentFile)
			assert.Empty(t, report.AgentFile.Requirements)
			assert.Empty(t, report.Issues)
		})
	}
}
