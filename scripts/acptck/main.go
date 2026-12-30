package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	tckRepoURL          = "https://github.com/agentclientprotocol/acp-tck.git"
	tckTag              = "v0.6.0"
	tckCommitSHA        = "9ac481c8f418471fe53cc3305990cba219f8345c"
	defaultCancelMarker = "ACP_TCK_CANCEL_TURN"
	defaultCancelPrompt = "ACP_TCK_CANCEL_TURN: stream slowly until cancelled."
	defaultAPIKeyEnv    = "ACP_TCK_API_KEY"
	defaultAPIKeyValue  = "acp-tck-offline-token"
)

var strippedEnvNames = map[string]struct{}{
	"HTTP_PROXY":                             {},
	"HTTPS_PROXY":                            {},
	"ALL_PROXY":                              {},
	"NO_PROXY":                               {},
	"OPENAI_API_KEY":                         {},
	"ANTHROPIC_API_KEY":                      {},
	"GOOGLE_API_KEY":                         {},
	"GEMINI_API_KEY":                         {},
	"MISTRAL_API_KEY":                        {},
	"GROQ_API_KEY":                           {},
	"XAI_API_KEY":                            {},
	"DEEPSEEK_API_KEY":                       {},
	"OPENROUTER_API_KEY":                     {},
	"AZURE_OPENAI_API_KEY":                   {},
	"DOCKER_AGENT_MODELS_GATEWAY":            {},
	"CAGENT_MODELS_GATEWAY":                  {},
	"DOCKER_CLI_PLUGIN_ORIGINAL_CLI_COMMAND": {},
	"OTEL_EXPORTER_OTLP_ENDPOINT":            {},
	"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT":     {},
	"OTEL_EXPORTER_OTLP_METRICS_ENDPOINT":    {},
	"OTEL_EXPORTER_OTLP_LOGS_ENDPOINT":       {},
	"DOCKER_AGENT_CONFIG_DIR":                {},
	"CAGENT_CONFIG_DIR":                      {},
	"DOCKER_AGENT_DATA_DIR":                  {},
	"DOCKER_AGENT_AUTO_UPDATE":               {},
	"DOCKER_AGENT_SELF_UPDATE_REEXEC":        {},
	"DOCKER_AGENT_SELF_UPDATE_BACKUP":        {},
	"GITHUB_TOKEN":                           {},
	"GH_TOKEN":                               {},
	"GH_ENTERPRISE_TOKEN":                    {},
	"GITHUB_ENTERPRISE_TOKEN":                {},
	"PYTEST_ADDOPTS":                         {},
	"TMPDIR":                                 {},
	"TEMP":                                   {},
	"TMP":                                    {},
}

type options struct {
	binary            string
	tckBin            string
	reportJSON        string
	filterExpr        string
	verbose           bool
	keepTemp          bool
	allowLogout       bool
	timeoutSec        int
	startupTimeoutSec int
	testTimeoutSec    int
	overallTimeout    time.Duration
}

func main() {
	if code, handled := maybeRunAgentShim(os.Args[1:]); handled {
		os.Exit(code)
	}
	ctx, stop := signal.NotifyContext(context.Background(), shutdownSignals()...)
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	opts, err := parseFlags(args, stderr)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	tckBin, err := resolveTCKBinary(opts.tckBin)
	if err != nil {
		fmt.Fprintf(stderr, "acptck: %v\n", err)
		return 2
	}

	agentBin, err := filepath.Abs(opts.binary)
	if err != nil {
		fmt.Fprintf(stderr, "acptck: resolve binary path: %v\n", err)
		return 2
	}
	if _, err := os.Stat(agentBin); err != nil {
		fmt.Fprintf(stderr, "acptck: docker-agent binary not found at %s (run `task build` first): %v\n", agentBin, err)
		return 2
	}

	runCtx, cancel := context.WithTimeout(ctx, opts.overallTimeout)
	defer cancel()

	tempRoot, err := os.MkdirTemp("", "docker-agent-acp-tck-*")
	if err != nil {
		fmt.Fprintf(stderr, "acptck: create temp dir: %v\n", err)
		return 1
	}
	if opts.keepTemp {
		fmt.Fprintf(stderr, "acptck: keeping temp dir %s\n", tempRoot)
	} else {
		defer func() {
			_ = os.RemoveAll(tempRoot)
		}()
	}

	homeDir := filepath.Join(tempRoot, "home")
	configDir := filepath.Join(tempRoot, "config")
	dataDir := filepath.Join(tempRoot, "data")
	cacheDir := filepath.Join(tempRoot, "cache")
	workspaceDir := filepath.Join(tempRoot, "workspace")
	tmpDir := filepath.Join(tempRoot, "tmp")
	for _, dir := range []string{homeDir, configDir, dataDir, cacheDir, workspaceDir, tmpDir} {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			fmt.Fprintf(stderr, "acptck: create %s: %v\n", dir, err)
			return 1
		}
	}

	cancelHold := time.Duration(opts.timeoutSec+5) * time.Second
	srv, err := startMockOpenAIServer(runCtx, backendConfig{
		CancelMarker: defaultCancelMarker,
		CancelHold:   cancelHold,
		ModelID:      defaultModelID,
	})
	if err != nil {
		fmt.Fprintf(stderr, "acptck: start mock backend: %v\n", err)
		return 1
	}
	defer func() {
		shutdownCtx, shutdownCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer shutdownCancel()
		_ = srv.Close(shutdownCtx)
	}()

	agentYAMLPath := filepath.Join(tempRoot, "agent.yaml")
	if err := os.WriteFile(agentYAMLPath, []byte(buildAgentYAML(srv.URL(), defaultModelID)), 0o600); err != nil {
		fmt.Fprintf(stderr, "acptck: write agent.yaml: %v\n", err)
		return 1
	}

	sessionDBPath := filepath.Join(tempRoot, "session.db")
	pidsDir := filepath.Join(tempRoot, "pids")
	launchAgentBin, err := prepareAgentLauncher(tempRoot, pidsDir, agentBin)
	if err != nil {
		fmt.Fprintf(stderr, "acptck: prepare agent launcher: %v\n", err)
		return 1
	}

	envOverrides := map[string]string{
		"HOME":                               homeDir,
		"XDG_CONFIG_HOME":                    configDir,
		"XDG_DATA_HOME":                      dataDir,
		"XDG_CACHE_HOME":                     cacheDir,
		"TMPDIR":                             tmpDir,
		"TEMP":                               tmpDir,
		"TMP":                                tmpDir,
		"DOCKER_AGENT_CONFIG_DIR":            configDir,
		"DOCKER_AGENT_DATA_DIR":              dataDir,
		"DOCKER_AGENT_AUTO_UPDATE":           "false",
		"TELEMETRY_ENABLED":                  "false",
		"DOCKER_AGENT_HIDE_TELEMETRY_BANNER": "1",
		"CAGENT_HIDE_TELEMETRY_BANNER":       "1",
		defaultAPIKeyEnv:                     defaultAPIKeyValue,
		"NO_PROXY":                           "127.0.0.1,localhost",
		"no_proxy":                           "127.0.0.1,localhost",
	}

	tckArgs := buildTCKArgs(opts, workspaceDir, cacheDir, configDir, dataDir, sessionDBPath, agentYAMLPath, launchAgentBin, envOverrides)

	// #nosec G204 -- tckBin and launchAgentBin are explicitly resolved local executables for this developer tool.
	cmd := exec.CommandContext(runCtx, tckBin, tckArgs...)
	cmd.Env = sanitizedEnv(os.Environ(), envOverrides)
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	cmd.WaitDelay = 5 * time.Second

	waitDone := make(chan struct{})
	configureProcessGroup(cmd, pidsDir, waitDone)

	if err := cmd.Start(); err != nil {
		fmt.Fprintf(stderr, "acptck: start acp-tck: %v\n", err)
		return 1
	}

	pid := cmd.Process.Pid
	defer cleanupProcessTree(pid, pidsDir)

	err = cmd.Wait()
	close(waitDone)
	if err != nil {
		if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
			return exitErr.ExitCode()
		}
		fmt.Fprintf(stderr, "acptck: run acp-tck: %v\n", err)
		return 1
	}
	return 0
}

func parseFlags(args []string, stderr io.Writer) (options, error) {
	var opts options
	fs := flag.NewFlagSet("acptck", flag.ContinueOnError)
	fs.SetOutput(stderr)

	fs.StringVar(&opts.binary, "binary", defaultAgentBinary(), "path to the docker-agent binary")
	fs.StringVar(&opts.tckBin, "tck-bin", "", "path to the acp-tck executable (overrides ACP_TCK_BIN and .cache/acp-tck-venv)")
	fs.StringVar(&opts.reportJSON, "report-json", "", "path to write the acp-tck JSON report")
	fs.StringVar(&opts.filterExpr, "k", "", "optional pytest -k filter expression passed to acp-tck")
	fs.BoolVar(&opts.verbose, "v", false, "enable verbose acp-tck output")
	fs.BoolVar(&opts.keepTemp, "keep-temp", false, "keep temporary fixture directory after exit")
	fs.BoolVar(&opts.allowLogout, "allow-logout", false, "pass --allow-logout to acp-tck")
	fs.IntVar(&opts.timeoutSec, "timeout", 15, "per-RPC timeout in seconds passed to acp-tck")
	fs.IntVar(&opts.startupTimeoutSec, "startup-timeout", 15, "agent startup timeout in seconds passed to acp-tck")
	fs.IntVar(&opts.testTimeoutSec, "test-timeout", 60, "per-test timeout in seconds passed to acp-tck")
	fs.DurationVar(&opts.overallTimeout, "overall-timeout", 5*time.Minute, "maximum wall-clock duration for the full run")

	if err := fs.Parse(args); err != nil {
		return opts, err
	}
	if opts.timeoutSec <= 0 || opts.startupTimeoutSec <= 0 || opts.testTimeoutSec <= 0 || opts.overallTimeout <= 0 {
		return opts, errors.New("timeouts must be positive")
	}
	return opts, nil
}

func resolveTCKBinary(explicit string) (string, error) {
	candidates := make([]string, 0, 3)
	if explicit != "" {
		candidates = append(candidates, explicit)
	}
	if envBin := os.Getenv("ACP_TCK_BIN"); envBin != "" {
		candidates = append(candidates, envBin)
	}

	venvBin := filepath.Join(".cache", "acp-tck-venv", "bin", "acp-tck")
	if runtime.GOOS == "windows" {
		venvBin = filepath.Join(".cache", "acp-tck-venv", "Scripts", "acp-tck.exe")
	}
	candidates = append(candidates, venvBin)

	for _, candidate := range candidates {
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			return filepath.Abs(candidate)
		}
	}

	if pathBin, err := exec.LookPath("acp-tck"); err == nil {
		return pathBin, nil
	}

	return "", fmt.Errorf(
		"acp-tck executable not found (checked --tck-bin, ACP_TCK_BIN, %s, and PATH).\n"+
			"Install the pinned snapshot (%s @ %s) once with network access:\n"+
			"  task install-acp-tck\n"+
			"or:\n"+
			"  uv tool install git+%s@%s",
		venvBin, tckTag, tckCommitSHA, tckRepoURL, tckCommitSHA,
	)
}

func defaultAgentBinary() string {
	name := "docker-agent"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	return filepath.Join(".", "bin", name)
}

func buildAgentYAML(baseURL, modelID string) string {
	return fmt.Sprintf(`providers:
  acp-tck:
    api_type: openai_chatcompletions
    base_url: %s/v1
    token_key: %s
models:
  %s:
    provider: acp-tck
    model: %s
agents:
  root:
    model: %s
    description: Offline ACP TCK test agent
    instruction: Reply concisely.
`, baseURL, defaultAPIKeyEnv, modelID, modelID, modelID)
}

func buildTCKArgs(
	opts options,
	workspaceDir, cacheDir, configDir, dataDir, sessionDBPath, agentYAMLPath, agentBin string,
	envOverrides map[string]string,
) []string {
	args := []string{
		"--protocol-version", "1",
		"--agent-cwd", workspaceDir,
		"--timeout", strconv.Itoa(opts.timeoutSec),
		"--startup-timeout", strconv.Itoa(opts.startupTimeoutSec),
		"--test-timeout", strconv.Itoa(opts.testTimeoutSec),
		"--cancel-prompt", defaultCancelPrompt,
	}

	if opts.reportJSON != "" {
		args = append(args, "--report-json", opts.reportJSON)
	}
	if opts.filterExpr != "" {
		args = append(args, "-k", opts.filterExpr)
	}
	if opts.verbose {
		args = append(args, "-v")
	}
	if opts.allowLogout {
		args = append(args, "--allow-logout")
	}

	keys := slices.Sorted(maps.Keys(envOverrides))
	for _, k := range keys {
		args = append(args, "--agent-env", k+"="+envOverrides[k])
	}

	args = append(args,
		"--",
		agentBin,
		"--cache-dir", cacheDir,
		"--config-dir", configDir,
		"--data-dir", dataDir,
		"serve", "acp",
		"--session-db", sessionDBPath,
		agentYAMLPath,
	)
	return args
}

func sanitizedEnv(base []string, overrides map[string]string) []string {
	result := make([]string, 0, len(base)+len(overrides))
	for _, entry := range base {
		key, _, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		upper := strings.ToUpper(key)
		if _, stripped := strippedEnvNames[upper]; stripped {
			continue
		}
		if strings.HasPrefix(upper, "AWS_") {
			continue
		}
		if _, overridden := overrides[key]; overridden {
			continue
		}
		result = append(result, entry)
	}

	keys := slices.Sorted(maps.Keys(overrides))
	for _, k := range keys {
		result = append(result, k+"="+overrides[k])
	}
	return result
}
