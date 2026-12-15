// Package sandbox provides Docker sandbox lifecycle management including
// creation, detection, argument building, and environment forwarding.
package sandbox

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"slices"
	"strings"

	"github.com/docker/docker-agent/pkg/config"
	"github.com/docker/docker-agent/pkg/config/legacy"
	"github.com/docker/docker-agent/pkg/config/sources"
	"github.com/docker/docker-agent/pkg/environment"
	"github.com/docker/docker-agent/pkg/model/provider/options"
)

// CheckAvailable checks sbx without requiring a local daemon.
func (b *Backend) CheckAvailable(ctx context.Context) error {
	if _, err := exec.LookPath(sbx); err != nil {
		return fmt.Errorf("--sandbox requires Docker Sandboxes (%s): %w\nInstall from https://docs.docker.com/ai/sandboxes/", sbx, err)
	}
	cmd := b.command(ctx, nil, "version")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		mode := ""
		if b.cloud {
			mode = " with cloud support"
		}
		out := strings.TrimSpace(stdout.String() + stderr.String())
		return fmt.Errorf("--sandbox requires a working sbx CLI%s: %w\n%s", mode, err, out)
	}
	b.setVersionOutput(stdout.String())
	return nil
}

// Existing holds the name and workspaces of an existing Docker sandbox.
type Existing struct {
	ID         string   `json:"id"`
	Name       string   `json:"name"`
	Workspaces []string `json:"workspaces"`
}

// HasWorkspace reports whether the sandbox has dir mounted as a workspace.
func (s *Existing) HasWorkspace(dir string) bool {
	return slices.ContainsFunc(s.Workspaces, func(ws string) bool {
		// Workspaces may have a ":ro" suffix.
		return strings.TrimSuffix(ws, ":ro") == dir
	})
}

// ForWorkspace returns the existing sandbox whose primary workspace
// matches wd, or nil if none exists. When several sandboxes share the
// same primary workspace (e.g. "foo" and "foo-1" left behind by a
// previous run that couldn't rm cleanly), the first one returned by
// the backend is picked.
func (b *Backend) ForWorkspace(ctx context.Context, wd string) *Existing {
	all := b.allForWorkspace(ctx, wd)
	if len(all) == 0 {
		return nil
	}
	return &all[0]
}

// allForWorkspace returns every existing sandbox whose primary
// workspace matches wd, in backend-listing order.
func (b *Backend) allForWorkspace(ctx context.Context, wd string) []Existing {
	all, err := b.list(ctx)
	if err != nil {
		return nil
	}

	var matches []Existing
	for _, entry := range all {
		if len(entry.Workspaces) > 0 && entry.Workspaces[0] == wd {
			matches = append(matches, entry)
		}
	}
	return matches
}

// Ensure reuses only the sandbox named for this launch configuration. Other
// sandboxes, including older docker-agent sandboxes, are never removed.
func (b *Backend) Ensure(ctx context.Context, wd string, extras []string, configDir, loginKit string, opts Options) (string, error) {
	return b.ensure(ctx, wd, extras, configDir, LaunchLoginKit{dir: loginKit}, opts)
}

// EnsureForLaunch reuses or creates the sandbox named for this launch
// configuration using the login kit returned by [Backend.LoginKitForLaunch].
// When loginKit is reuse-only (selected during a remote shortcut inspection
// outage), EnsureForLaunch never runs sbx create; if the matching sandbox is
// no longer present, it fails and preserves the original inspection error.
func (b *Backend) EnsureForLaunch(ctx context.Context, wd string, extras []string, configDir string, loginKit LaunchLoginKit, opts Options) (string, error) {
	return b.ensure(ctx, wd, extras, configDir, loginKit, opts)
}

func (b *Backend) ensure(ctx context.Context, wd string, extras []string, configDir string, loginKit LaunchLoginKit, opts Options) (string, error) {
	wd, err := CanonicalPath(wd)
	if err != nil {
		return "", fmt.Errorf("resolving workspace path: %w", err)
	}
	configDir, err = CanonicalPath(configDir)
	if err != nil {
		return "", fmt.Errorf("resolving config dir: %w", err)
	}
	extras = slices.Clone(extras)
	if loginKit.dir != "" {
		extras = append(extras, loginKit.dir)
	}
	extras = append(extras, configDir)
	extras, err = cleanExtras(extras, wd)
	if err != nil {
		return "", err
	}
	name, err := launchName(wd, extras, loginKit.dir, opts)
	if err != nil {
		return "", err
	}
	if loginKit.inspectErr != nil && loginKit.reuseName != "" && name != loginKit.reuseName {
		return "", fmt.Errorf("cannot reuse sandbox %s because launch configuration changed to %s while remote kit inspection is unavailable: %w",
			loginKit.reuseName, name, loginKit.inspectErr)
	}
	all, err := b.list(ctx)
	if err != nil {
		return "", err
	}
	for _, candidate := range all {
		if candidate.Name != name {
			continue
		}
		wanted := []string{wd}
		for _, extra := range extras {
			wanted = append(wanted, extra+":ro")
		}
		if !sameWorkspaces(candidate.Workspaces, wanted) {
			return "", fmt.Errorf("sandbox %s already exists with different mounts; refusing to replace it", name)
		}
		return name, nil
	}
	if loginKit.inspectErr != nil {
		return "", fmt.Errorf("sandbox %s is no longer available to reuse while remote kit inspection is unavailable: %w",
			name, loginKit.inspectErr)
	}

	createArgs := []string{"create", "--name", name}
	createArgs = append(createArgs, opts.kitFlags()...)
	if opts.Template != "" {
		createArgs = append(createArgs, "-t", opts.Template)
	}
	if loginKit.dir != "" {
		createArgs = append(createArgs, "--kit="+csvValue(loginKit.dir))
	}
	createArgs = append(createArgs, opts.agent(), wd)
	for _, e := range extras {
		createArgs = append(createArgs, e+":ro")
	}
	createCmd := b.command(ctx, nil, createArgs...)
	createCmd.Stdin = os.Stdin
	// Keep machine-readable agent output separate from provisioning messages.
	createCmd.Stdout = os.Stderr
	createCmd.Stderr = os.Stderr
	if err := createCmd.Run(); err != nil {
		return "", fmt.Errorf("sandbox create failed: %w", err)
	}
	return name, nil
}

func (b *Backend) list(ctx context.Context) ([]Existing, error) {
	cmd := b.command(ctx, nil, "ls", "--json")
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("listing sandboxes: %w", err)
	}
	var raw struct {
		Sandboxes []Existing `json:"sandboxes"`
	}
	// Recent sbx releases return an array; older releases wrap it in an object.
	if bytes.HasPrefix(bytes.TrimSpace(out), []byte("[")) {
		err = json.Unmarshal(out, &raw.Sandboxes)
	} else {
		err = json.Unmarshal(out, &raw)
	}
	if err != nil {
		return nil, fmt.Errorf("decoding sandbox list: %w", err)
	}
	return raw.Sandboxes, nil
}

// cleanExtras drops empty entries, normalises every other entry with
// [CanonicalPath], removes duplicates, and filters out anything that
// resolves to wd — wd is already mounted read-write, so a second
// mount of the same path would shadow it.
//
// wd is expected to already be canonical (caller passes Ensure's
// resolved wd).
func cleanExtras(extras []string, wd string) ([]string, error) {
	dedup := map[string]bool{wd: true}
	cleaned := make([]string, 0, len(extras))
	for _, e := range extras {
		if e == "" {
			continue
		}
		abs, err := CanonicalPath(e)
		if err != nil {
			return nil, fmt.Errorf("resolving extra workspace %q: %w", e, err)
		}
		if dedup[abs] {
			continue
		}
		dedup[abs] = true
		cleaned = append(cleaned, abs)
	}
	return cleaned, nil
}

func sameWorkspaces(actual, wanted []string) bool {
	if len(actual) != len(wanted) || len(actual) == 0 || actual[0] != wanted[0] {
		return false
	}
	actual = slices.Clone(actual[1:])
	wanted = slices.Clone(wanted[1:])
	slices.Sort(actual)
	slices.Sort(wanted)
	return slices.Equal(actual, wanted)
}

// BuildExecCmd assembles the sandbox exec command.
func (b *Backend) BuildExecCmd(ctx context.Context, name, wd string, tty bool, cagentArgs, envFlags, envVars []string) *exec.Cmd {
	execArgs := []string{"exec", "-i"}
	if tty {
		execArgs = append(execArgs, "-t")
	}
	if wd != "" {
		execArgs = append(execArgs, "-w", wd)
	}
	execArgs = append(execArgs, envFlags...)

	// Improve the rendering of the TUI. C.UTF-8 is the only UTF-8 locale
	// shipped by the template image; a locale it lacks (en_US.UTF-8) makes
	// vim fall back to latin1 and mangle non-ASCII input.
	execArgs = append(execArgs,
		"-e", "TERM=xterm-256color",
		"-e", "COLORTERM=truecolor",
		"-e", "LANG=C.UTF-8",
		name, "docker-agent", "run",
	)
	execArgs = append(execArgs, cagentArgs...)

	cmd := b.command(ctx, envVars, execArgs...)
	if b.cloud {
		gracefulCancel(cmd)
	}
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr

	return cmd
}

// proxyManagedEnvVars lists env vars EnvForAgent never forwards to
// the sandbox. Docker Desktop proxies the API keys automatically;
// DOCKER_TOKEN is handled by the caller — it is either the login
// kit's proxy-managed sentinel (see [LoginKit]) or an explicit
// one-shot forward for localhost gateways.
var proxyManagedEnvVars = []string{
	"OPENAI_API_KEY",
	"ANTHROPIC_API_KEY",
	"GOOGLE_API_KEY",
	"MISTRAL_API_KEY",
	"OPENROUTER_API_KEY",
	"XAI_API_KEY",
	"NEBIUS_API_KEY",
	environment.DockerDesktopTokenEnv,
}

// EnvForAgent loads the agent config and gathers the environment
// variables it requires. It returns:
//   - flags: `-e KEY` args for sbx exec (name only, no value)
//   - envVars: `KEY=VALUE` entries to set on the exec process environment
//
// Variables that Docker Desktop already proxies are skipped.
func EnvForAgent(ctx context.Context, agentRef string, env environment.Provider, flavors []string, defaults ...*config.RuntimeConfig) (flags, envVars []string) {
	if agentRef == "" {
		return nil, nil
	}

	source, err := sources.Resolve(agentRef, env)
	if err != nil {
		slog.DebugContext(ctx, "Failed to resolve agent for sandbox", "error", err)
		return nil, nil
	}
	return EnvForSource(ctx, source, env, flavors, defaults...)
}

// EnvForSource collects credentials from the already resolved agent selection.
func EnvForSource(ctx context.Context, source config.Source, env environment.Provider, flavors []string, defaults ...*config.RuntimeConfig) (flags, envVars []string) {
	names, err := gatherSourceEnvVars(ctx, source, env, flavors, defaults...)
	if err != nil {
		slog.DebugContext(ctx, "Failed to gather agent env vars for sandbox", "error", err)
		return nil, nil
	}

	for _, name := range names {
		if slices.Contains(proxyManagedEnvVars, name) {
			continue
		}
		val, ok := env.Get(ctx, name)
		if !ok || val == "" {
			continue
		}
		flags = append(flags, "-e", name)
		envVars = append(envVars, name+"="+val)
	}

	return flags, envVars
}

func gatherSourceEnvVars(ctx context.Context, source config.Source, env environment.Provider, flavors []string, defaults ...*config.RuntimeConfig) ([]string, error) {
	cfg, err := config.Load(ctx, source, config.WithFlavors(flavors...), config.WithVersions(legacy.Register))
	if err != nil {
		return nil, fmt.Errorf("loading agent config: %w", err)
	}

	var evaluatorOpts []options.Opt
	for _, rc := range defaults {
		if rc == nil {
			continue
		}
		evaluatorOpts = append(evaluatorOpts, options.WithGateway(rc.ModelsGateway))
		evaluatorOpts = append(evaluatorOpts, rc.EvaluatorOptions...)
		config.MergeGlobalProviders(cfg, rc.Providers)
		config.MergeAgentHooks(cfg, config.MergeHooks(rc.GlobalHooks, rc.CLIHooks()))
	}
	if err := cfg.ValidateEvaluators(); err != nil {
		return nil, err
	}
	for name, def := range cfg.Evaluators {
		if _, err := def.Resolve(cfg.Providers); err != nil {
			return nil, fmt.Errorf("evaluator %q: %w", name, err)
		}
	}

	var names []string
	names = append(names, config.GatherEnvVarsForModels(ctx, cfg, env)...)
	names = append(names, config.RequiredEvaluatorEnvVars(ctx, cfg, env, evaluatorOpts...)...)

	toolNames, err := config.GatherEnvVarsForTools(ctx, cfg)
	if err != nil {
		slog.DebugContext(ctx, "Failed to gather tool env vars", "error", err)
	}
	names = append(names, toolNames...)

	return names, nil
}
