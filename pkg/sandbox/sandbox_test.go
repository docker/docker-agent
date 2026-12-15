package sandbox_test

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/config/sources"
	"github.com/docker/docker-agent/pkg/paths"
	"github.com/docker/docker-agent/pkg/sandbox"
	"github.com/docker/docker-agent/pkg/userconfig"
)

func TestCheckAvailable(t *testing.T) {
	tests := []struct {
		name    string
		script  string // empty means sbx is missing
		wantErr string
	}{
		{
			name:    "docker is not a fallback when sbx is missing",
			wantErr: "--sandbox requires Docker Sandboxes (sbx)",
		},
		{
			name:    "sbx version fails",
			script:  "exit 1",
			wantErr: "--sandbox requires a working sbx CLI",
		},
		{
			name:   "sbx version succeeds",
			script: "exit 0",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeDir := t.TempDir()
			writeMockScript(t, fakeDir, "docker", "exit 0")
			if tt.script != "" {
				writeMockScript(t, fakeDir, "sbx", tt.script)
			}
			t.Setenv("PATH", fakeDir)

			backend := sandbox.NewBackend(false)
			err := backend.CheckAvailable(t.Context())
			if tt.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tt.wantErr)
			}
		})
	}
}

func TestForWorkspace(t *testing.T) {
	tests := []struct {
		name     string
		json     string
		wd       string
		wantName string
	}{
		{
			name:     "matching workspace",
			json:     `{"sandboxes":[{"name":"my-sandbox","workspaces":["/my/project"]}]}`,
			wd:       "/my/project",
			wantName: "my-sandbox",
		},
		{
			name:     "array with matching workspace",
			json:     `[{"id":"sandbox-id","name":"my-sandbox","workspaces":["/my/project"]}]`,
			wd:       "/my/project",
			wantName: "my-sandbox",
		},
		{
			name:     "array with leading whitespace",
			json:     " \n\t" + `[{"name":"my-sandbox","workspaces":["/my/project"]}]`,
			wd:       "/my/project",
			wantName: "my-sandbox",
		},
		{
			name: "empty array",
			json: `[]`,
			wd:   "/my/project",
		},
		{
			name: "array with no match",
			json: `[{"name":"other","workspaces":["/other/project"]}]`,
			wd:   "/my/project",
		},
		{
			name: "malformed array",
			json: `[{`,
			wd:   "/my/project",
		},
		{
			name: "no match",
			json: `{"sandboxes":[{"name":"other","workspaces":["/other/project"]}]}`,
			wd:   "/my/project",
		},
		{
			name: "empty list",
			json: `{"sandboxes":[]}`,
			wd:   "/my/project",
		},
		{
			name:     "multiple sandboxes",
			json:     `{"sandboxes":[{"name":"a","workspaces":["/a"]},{"name":"b","workspaces":["/b"]}]}`,
			wd:       "/b",
			wantName: "b",
		},
	}

	// Write the fake "sbx" executable once and have it cat a data
	// file the subtests rewrite. Re-creating the script per subtest
	// would pay the macOS cold-exec penalty (~0.2s) every time, since
	// the OS validates each freshly written binary on first run.
	fakeDir := t.TempDir()
	dataFile := filepath.Join(fakeDir, "ls.json")
	script := fmt.Sprintf("cat %q", dataFile)
	writeMockScript(t, fakeDir, "sbx", script)
	// Prepend (not replace) so the fake "sbx" wins while the script
	// can still resolve "cat".
	t.Setenv("PATH", fakeDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.NoError(t, os.WriteFile(dataFile, []byte(tt.json), 0o600))

			backend := sandbox.NewBackend(false)
			got := backend.ForWorkspace(t.Context(), tt.wd)
			if tt.wantName == "" {
				assert.Nil(t, got)
			} else {
				require.NotNil(t, got)
				assert.Equal(t, tt.wantName, got.Name)
			}
		})
	}
}

func TestExisting_HasWorkspace(t *testing.T) {
	t.Parallel()

	s := &sandbox.Existing{
		Name:       "test",
		Workspaces: []string{"/workspace", "/extra:ro"},
	}

	assert.True(t, s.HasWorkspace("/workspace"))
	assert.True(t, s.HasWorkspace("/extra"), "should match ignoring :ro suffix")
	assert.False(t, s.HasWorkspace("/other"))
}

func TestExtraWorkspace(t *testing.T) {
	t.Parallel()
	t.Run("empty ref", func(t *testing.T) {
		assert.Empty(t, sandbox.ExtraWorkspace("/workspace", ""))
	})

	t.Run("built-in name", func(t *testing.T) {
		assert.Empty(t, sandbox.ExtraWorkspace("/workspace", "default"))
	})

	t.Run("OCI reference", func(t *testing.T) {
		assert.Empty(t, sandbox.ExtraWorkspace("/workspace", "docker.io/myorg/agent:latest"))
	})

	t.Run("yaml outside workspace", func(t *testing.T) {
		agentDir := t.TempDir()
		agent := filepath.Join(agentDir, "agent.yaml")
		require.NoError(t, os.WriteFile(agent, []byte("x"), 0o600))

		got := sandbox.ExtraWorkspace(t.TempDir(), agent)
		canonicalDir, err := sandbox.CanonicalPath(agentDir)
		require.NoError(t, err)
		assert.Equal(t, canonicalDir, got)
	})

	t.Run("yaml inside workspace", func(t *testing.T) {
		wd := t.TempDir()
		sub := filepath.Join(wd, "sub")
		require.NoError(t, os.Mkdir(sub, 0o755))
		agent := filepath.Join(sub, "agent.yaml")
		require.NoError(t, os.WriteFile(agent, []byte("x"), 0o600))

		assert.Empty(t, sandbox.ExtraWorkspace(wd, agent))
	})

	t.Run("alias points to file outside workspace", func(t *testing.T) {
		// Regression: ExtraWorkspace used to call filepath.Abs("gopher")
		// directly and miss the alias hop, returning "". The sandbox
		// would then launch without the alias's target YAML mounted
		// and the in-sandbox docker-agent could not read it.
		agentDir := t.TempDir()
		agent := filepath.Join(agentDir, "gopher.yaml")
		require.NoError(t, os.WriteFile(agent, []byte("x"), 0o600))

		writeAlias(t, "gopher", agent)

		got := sandbox.ExtraWorkspace(t.TempDir(), "gopher")
		canonicalDir, err := sandbox.CanonicalPath(agentDir)
		require.NoError(t, err)
		assert.Equal(t, canonicalDir, got)
	})

	t.Run("alias points to OCI reference", func(t *testing.T) {
		// OCI-backed aliases have nothing on the host filesystem to
		// mount; ExtraWorkspace returns "".
		writeAlias(t, "remote", "docker.io/myorg/agent:latest")

		assert.Empty(t, sandbox.ExtraWorkspace(t.TempDir(), "remote"))
	})
}

// writeAlias points the docker-agent config dir at a fresh tempdir
// and writes a single-alias config.yaml inside it. The override is
// reverted via t.Cleanup.
func writeAlias(t *testing.T, name, path string) {
	t.Helper()

	dir := t.TempDir()
	paths.SetConfigDir(dir)
	t.Cleanup(func() { paths.SetConfigDir("") })

	content := "aliases:\n  " + name + ":\n    path: " + path + "\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(content), 0o600))
}

func TestAllowHosts_RejectsCommaOrWhitespaceEntries(t *testing.T) {
	t.Parallel()

	// Smuggling additional rules through a single argument by
	// embedding a comma (or whitespace) in a hostname must fail
	// loudly: the backend joins the list with commas before
	// forwarding it to the policy engine, and the inner CLI
	// otherwise has no way to distinguish a typo from an attack.
	backend := sandbox.NewBackend(false)
	cases := []string{
		"good.example.com,evil.example.com",
		"good.example.com evil.example.com",
		"good.example.com\tother",
	}
	for _, host := range cases {
		t.Run(host, func(t *testing.T) {
			err := backend.AllowHosts(t.Context(), "sandbox-x", []string{host})
			require.Error(t, err)
			assert.Contains(t, err.Error(), "comma or whitespace")
		})
	}
}

func TestAllowHosts_ArgvSpelling(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("argv-capture script is POSIX-only")
	}

	fakeDir := t.TempDir()
	argsFile := filepath.Join(fakeDir, "args.txt")
	writeMockScript(t, fakeDir, "sbx", fmt.Sprintf("echo \"$@\" > %q", argsFile))
	t.Setenv("PATH", fakeDir)

	backend := sandbox.NewBackend(false)
	require.NoError(t, backend.AllowHosts(t.Context(), "my-sbx", []string{"a.example.com", "b.example.com"}))

	got, err := os.ReadFile(argsFile)
	require.NoError(t, err)
	assert.Equal(t, "policy allow network --sandbox my-sbx a.example.com,b.example.com", strings.TrimSpace(string(got)))
}

func TestAllowHosts_SkipsEmptyEntries(t *testing.T) {
	// Empty / whitespace-only entries are silently dropped; if every
	// requested host is empty we must end up calling no command at
	// all — turn that into an observable check by pointing PATH at
	// a fake "sbx" that fails loudly when invoked.
	fakeDir := t.TempDir()
	writeMockScript(t, fakeDir, "sbx", "exit 99")
	t.Setenv("PATH", fakeDir)

	backend := sandbox.NewBackend(false)
	require.NoError(t, backend.AllowHosts(t.Context(), "sandbox-x", []string{"", "   ", "\t"}))
}

// BuildExecCmd must inject LANG=C.UTF-8 — the only UTF-8 locale shipped
// by the sandbox template image; a locale the image lacks (en_US.UTF-8)
// silently degrades vim to latin1 and mangles non-ASCII input (#3874).
// It must also hand the wrapper the real host stdio for the interactive
// TUI session.
func TestBuildExecCmd(t *testing.T) {
	fakeDir := t.TempDir()
	writeMockScript(t, fakeDir, "sbx", "exit 0")
	t.Setenv("PATH", fakeDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	const pluginEnv = "DOCKER_CLI_PLUGIN_ORIGINAL_CLI_COMMAND"
	t.Setenv(pluginEnv, "/path/to/docker-agent")
	backend := sandbox.NewBackend(false)
	cmd := backend.BuildExecCmd(t.Context(), "my-sbx", "/my/project", false,
		[]string{"agent.yaml", "--yolo"}, []string{"-e", "FOO"}, []string{"FOO=bar"})

	assert.Equal(t, []string{
		"sbx", "exec", "-i", "-w", "/my/project",
		"-e", "FOO",
		"-e", "TERM=xterm-256color",
		"-e", "COLORTERM=truecolor",
		"-e", "LANG=C.UTF-8",
		"my-sbx", "docker-agent", "run",
		"agent.yaml", "--yolo",
	}, cmd.Args)
	assert.Same(t, os.Stdin, cmd.Stdin, "Stdin must be os.Stdin")
	assert.Same(t, os.Stdout, cmd.Stdout, "Stdout must be os.Stdout")
	assert.Same(t, os.Stderr, cmd.Stderr, "Stderr must be os.Stderr")
	assert.Contains(t, cmd.Environ(), "FOO=bar")
	assert.Contains(t, cmd.Environ(), pluginEnv+"=")
	assert.NotContains(t, cmd.Environ(), pluginEnv+"=/path/to/docker-agent")
}

// writeMockScript uses a shared executable with per-test script bodies on POSIX.
// On Windows, it converts the POSIX shell script to a basic .bat script.
//
// Limitations:
//   - String-replace of "cat " -> "type " could mis-translate if a future script
//     embeds "cat" in a different context (e.g. a filename).
//   - The "#!/bin/sh\n" prefix strip is vestigial as some callers omit it.
//   - Replaces "exit 0" with "exit /b 0" but leaves plain "exit" untouched.
//
// This helper covers exactly the mock scripts currently used by the sandbox tests.
func writeMockScript(t *testing.T, dir, name, script string) {
	t.Helper()
	script = strings.TrimPrefix(script, "#!/bin/sh\n")

	if runtime.GOOS == "windows" {
		name += ".bat"
		script = strings.ReplaceAll(script, "cat ", "type ")
		script = strings.ReplaceAll(script, "exit 0", "exit /b 0")
		script = "@echo off\n" + script
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(script), 0o755))
		return
	}

	launcher, err := filepath.Abs("testdata/cli")
	require.NoError(t, err)
	binary := filepath.Join(dir, name)
	require.NoError(t, os.WriteFile(binary+".script", []byte(script), 0o600))
	require.NoError(t, os.Symlink(launcher, binary))
}

func TestEnsureNeverRemovesOtherSandboxes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX argv capture")
	}
	fakeDir := t.TempDir()
	workspace, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	configDir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	listing := filepath.Join(fakeDir, "listing.json")
	log := filepath.Join(fakeDir, "calls")
	require.NoError(t, os.WriteFile(listing, fmt.Appendf(nil, `{"sandboxes":[{"name":"my-claude","workspaces":[%q]}]}`, workspace), 0o600))
	writeMockScript(t, fakeDir, "sbx", fmt.Sprintf(`
echo "$@" >> %q
case "$1" in
  ls) cat %q ;;
  create) printf 'provisioning\n' >&2 ;;
  *) exit 99 ;;
esac`, log, listing))
	t.Setenv("PATH", fakeDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	backend := sandbox.NewBackend(false)
	opts := sandbox.Options{Template: "image:v1"}
	name, err := backend.Ensure(t.Context(), workspace, nil, configDir, "", opts)
	require.NoError(t, err)
	assert.NotEqual(t, "my-claude", name)
	calls, err := os.ReadFile(log)
	require.NoError(t, err)
	assert.Contains(t, string(calls), "create --name "+name+" -t image:v1 docker-agent "+workspace)
	assert.NotContains(t, string(calls), "rm")

	require.NoError(t, os.WriteFile(listing, fmt.Appendf(nil, `{"sandboxes":[{"name":%q,"workspaces":[%q,%q]}]}`, name, workspace, configDir+":ro"), 0o600))
	reused, err := backend.Ensure(t.Context(), workspace, nil, configDir, "", opts)
	require.NoError(t, err)
	assert.Equal(t, name, reused)
	calls, err = os.ReadFile(log)
	require.NoError(t, err)
	assert.Equal(t, 1, strings.Count(string(calls), "create"))

	require.NoError(t, os.WriteFile(listing, []byte("bad json"), 0o600))
	_, err = backend.Ensure(t.Context(), workspace, nil, configDir, "", opts)
	require.ErrorContains(t, err, "decoding sandbox list")
}

func TestEnsureArrayListing(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX argv capture")
	}
	fakeDir := t.TempDir()
	workspace, err := sandbox.CanonicalPath(t.TempDir())
	require.NoError(t, err)
	configDir, err := sandbox.CanonicalPath(t.TempDir())
	require.NoError(t, err)
	listing := filepath.Join(fakeDir, "listing.json")
	log := filepath.Join(fakeDir, "calls")
	writeMockScript(t, fakeDir, "sbx", fmt.Sprintf(`
printf '%%s\n' "$*" >> %q
case "$1" in
  ls) cat %q ;;
  create) ;;
  *) exit 99 ;;
esac`, log, listing))
	t.Setenv("PATH", fakeDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	backend := sandbox.NewBackend(false)
	opts := sandbox.Options{Template: "image:v1"}

	require.NoError(t, os.WriteFile(listing, []byte("[]\n"), 0o600))
	name, err := backend.Ensure(t.Context(), workspace, nil, configDir, "", opts)
	require.NoError(t, err, "an empty array must allow sandbox creation")

	for _, tc := range []struct {
		name    string
		listing string
		wantErr string
	}{
		{
			name: "reuse matching sandbox",
			listing: fmt.Sprintf(`[
  {"name":"unrelated","workspaces":[%q]},
  {"name":%q,"workspaces":[%q,%q]}
]`, workspace, name, workspace, configDir+":ro"),
		},
		{
			name:    "refuse conflicting mounts",
			listing: fmt.Sprintf(`[{"name":%q,"workspaces":[%q,%q]}]`, name, workspace, configDir),
			wantErr: "already exists with different mounts",
		},
		{
			name:    "refuse malformed array",
			listing: `[{`,
			wantErr: "decoding sandbox list",
		},
		{
			name:    "refuse invalid entry",
			listing: `[1]`,
			wantErr: "decoding sandbox list",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, os.WriteFile(listing, []byte(tc.listing), 0o600))
			got, err := backend.Ensure(t.Context(), workspace, nil, configDir, "", opts)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
			} else {
				require.NoError(t, err)
				assert.Equal(t, name, got)
			}
		})
	}
	calls, err := os.ReadFile(log)
	require.NoError(t, err)
	assert.Equal(t, 1, strings.Count(string(calls), "create "), "reuse and invalid listings must not create another sandbox")
	assert.NotContains(t, string(calls), "rm")
}

func TestEnsureWithV2AndV3LoginKitDefaultWorkload(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX argv capture")
	}

	const gateway = "https://ai-backend-service-stage.docker.com/proxy"
	const tmpl = "docker/docker-agent-sbx-templates:latest"

	for _, tc := range []struct {
		name string
		v3   bool
	}{
		{name: "v3 login kit on default workload", v3: true},
		{name: "v2 login kit on default workload", v3: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			paths.SetCacheDir(t.TempDir())
			t.Cleanup(func() { paths.SetCacheDir("") })

			loginKit, err := sandbox.LoginKit(gateway, tc.v3)
			require.NoError(t, err)
			canonicalLoginKit, err := sandbox.CanonicalPath(loginKit)
			require.NoError(t, err)

			workspace, err := sandbox.CanonicalPath(t.TempDir())
			require.NoError(t, err)
			configDir, err := sandbox.CanonicalPath(t.TempDir())
			require.NoError(t, err)

			fakeDir := t.TempDir()
			listing := filepath.Join(fakeDir, "listing.json")
			logFile := filepath.Join(fakeDir, "calls")
			require.NoError(t, os.WriteFile(listing, []byte("[]\n"), 0o600))
			writeMockScript(t, fakeDir, "sbx", fmt.Sprintf(`
printf '%%s\n' "$*" >> %q
case "$1" in
  ls) cat %q ;;
  create) ;;
  *) exit 99 ;;
esac`, logFile, listing))
			t.Setenv("PATH", fakeDir+string(os.PathListSeparator)+os.Getenv("PATH"))

			backend := sandbox.NewBackend(false)
			opts := sandbox.Options{Template: tmpl}

			name, err := backend.Ensure(t.Context(), workspace, nil, configDir, loginKit, opts)
			require.NoError(t, err)

			calls, err := os.ReadFile(logFile)
			require.NoError(t, err)
			wantCreate := fmt.Sprintf("create --name %s -t %s --kit=%s docker-agent %s %s:ro %s:ro",
				name, tmpl, loginKit, workspace, canonicalLoginKit, configDir)
			assert.Contains(t, string(calls), wantCreate)

			// Reuse on subsequent run with matching mounts.
			require.NoError(t, os.WriteFile(listing,
				fmt.Appendf(nil, `[{"name":%q,"workspaces":[%q,%q,%q]}]`, name, workspace, canonicalLoginKit+":ro", configDir+":ro"),
				0o600))
			reused, err := backend.Ensure(t.Context(), workspace, nil, configDir, loginKit, opts)
			require.NoError(t, err)
			assert.Equal(t, name, reused)

			calls, err = os.ReadFile(logFile)
			require.NoError(t, err)
			assert.Equal(t, 1, strings.Count(string(calls), "create "))
		})
	}
}

func TestCreateCloud(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX argv capture")
	}
	fakeDir := t.TempDir()
	log := filepath.Join(fakeDir, "calls")
	writeMockScript(t, fakeDir, "sbx", fmt.Sprintf(`
printf '%%s\n' "$@" > %q
printf 'sbx_test123\n'
`, log))
	t.Setenv("PATH", fakeDir)
	backend := sandbox.NewBackend(true)
	id, err := backend.CreateCloud(t.Context(), sandbox.Options{
		Cloud: true, Workload: "./workload", Kits: []string{"docker/mixin:v3", "./second"},
		KitArgs: []string{"greeting=hello world", "list=a,b"}, TTL: time.Hour,
	}, io.Discard)
	require.NoError(t, err)
	assert.Equal(t, "sbx_test123", id)
	calls, err := os.ReadFile(log)
	require.NoError(t, err)
	argv := strings.Split(strings.TrimSpace(string(calls)), "\n")
	require.Greater(t, len(argv), 6)
	assert.Regexp(t, `^docker-agent-[a-f0-9]{32}$`, argv[5])
	assert.Equal(t, []string{
		"--cloud", "run", "--detach", "--new", "--name", argv[5], "--ttl", "1h0m0s", "--on-timeout", "stop",
		"--kit", "docker/mixin:v3", "--kit", "./second", "--kit-arg", "greeting=hello world", "--kit-arg", "list=a,b", "./workload",
	}, strings.Split(strings.TrimSpace(string(calls)), "\n"))
	assert.Contains(t, backend.BuildExecCmd(t.Context(), id, "", true, nil, nil, nil).Args, "-t")
	assert.NotContains(t, backend.BuildExecCmd(t.Context(), id, "", false, nil, nil, nil).Args, "-w")
}

func TestExtraWorkspaceCanonicalContainment(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink privileges required")
	}
	root := t.TempDir()
	workspace := filepath.Join(root, "real")
	require.NoError(t, os.MkdirAll(filepath.Join(workspace, "agents"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(workspace, "agents", "agent.yaml"), []byte("agents: {}"), 0o600))
	linked := filepath.Join(root, "link")
	require.NoError(t, os.Symlink(workspace, linked))
	canonical, err := sandbox.CanonicalPath(workspace)
	require.NoError(t, err)
	assert.Empty(t, sandbox.ExtraWorkspace(canonical, filepath.Join(linked, "agents", "agent.yaml")), "must not shadow the agent subtree with a read-only mount")
}

func TestGuestBuiltinDoesNotResolveAnotherAlias(t *testing.T) {
	paths.SetCacheDir(t.TempDir())
	paths.SetConfigDir(t.TempDir())
	t.Cleanup(func() { paths.SetCacheDir(""); paths.SetConfigDir("") })
	other := filepath.Join(t.TempDir(), "other.yaml")
	require.NoError(t, os.WriteFile(other, []byte("agents: {}"), 0o600))
	for _, name := range []string{"default", "minimal"} {
		t.Run(name, func(t *testing.T) {
			cfgText := fmt.Sprintf("aliases:\n  selected:\n    path: %s\n    safety: strict\n  %s:\n    path: %s\n", name, name, other)
			require.NoError(t, os.WriteFile(filepath.Join(paths.GetConfigDir(), "config.yaml"), []byte(cfgText), 0o600))
			cfg, err := userconfig.Load()
			require.NoError(t, err)
			host, _, err := sources.ResolveWithConfig("selected", cfg, nil)
			require.NoError(t, err)
			require.Equal(t, name, host.Name())
			ref, extra, err := sandbox.GuestAgentRef(t.Context(), host)
			require.NoError(t, err)
			assert.Equal(t, filepath.Dir(ref), extra)
			guest, err := sources.Resolve(ref, nil)
			require.NoError(t, err)
			want, err := host.Read(t.Context())
			require.NoError(t, err)
			got, err := guest.Read(t.Context())
			require.NoError(t, err)
			assert.Equal(t, want, got)
			assert.NotEqual(t, other, guest.Name())
		})
	}
}
