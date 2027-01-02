package root

import (
	"bytes"
	"io"
	"io/fs"
	"log"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/crane"
	testregistry "github.com/google/go-containerregistry/pkg/registry"
	"github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/static"
	"github.com/google/go-containerregistry/pkg/v1/types"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/config"
	"github.com/docker/docker-agent/pkg/configsize"
	"github.com/docker/docker-agent/pkg/content"
	"github.com/docker/docker-agent/pkg/environment"
	"github.com/docker/docker-agent/pkg/history"
	"github.com/docker/docker-agent/pkg/paths"
	"github.com/docker/docker-agent/pkg/remote"
	"github.com/docker/docker-agent/pkg/testutil"
	"github.com/docker/docker-agent/pkg/userconfig"
)

func defaultDataDir(goos, home string) string {
	switch goos {
	case "darwin":
		return filepath.Join(home, "Library", "Application Support", "cagent", "data")
	case "windows":
		return filepath.Join(home, "AppData", "Local", "cagent")
	default:
		return filepath.Join(home, ".local", "share", "cagent")
	}
}

func TestResolveDataDir_Precedence(t *testing.T) {
	t.Setenv(envDataDir, "")
	dir, err := resolveDataDir("")
	require.NoError(t, err)
	assert.Empty(t, dir)

	t.Setenv(envDataDir, "/from-env")
	dir, err = resolveDataDir("")
	require.NoError(t, err)
	assert.Equal(t, "/from-env", dir)
	dir, err = resolveDataDir("/from-flag")
	require.NoError(t, err)
	assert.Equal(t, "/from-flag", dir)
}

func TestDataDir_RootCommand(t *testing.T) {
	for _, tt := range []struct {
		name   string
		env    bool
		flag   bool
		preset bool
		nested bool
		tilde  bool
	}{
		{name: "default"},
		{name: "environment", env: true},
		{name: "flag", flag: true},
		{name: "flag overrides environment", env: true, flag: true},
		{name: "nested environment", env: true, nested: true},
		{name: "preserves programmatic override", preset: true},
		{name: "quoted tilde environment", env: true, tilde: true},
		{name: "quoted tilde flag", flag: true, tilde: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			home := t.TempDir()
			testutil.SetHome(t, home)
			paths.ResetRootsForTesting()
			t.Setenv(envConfigDir, t.TempDir())
			t.Setenv(cagentEnvConfigDir, "")
			t.Setenv(envDataDir, "")
			logger := slog.Default()
			t.Cleanup(func() {
				slog.SetDefault(logger)
				paths.SetDataDir("")
				paths.SetConfigDir("")
			})

			_, expected, _ := testutil.DefaultDirs(runtime.GOOS, home)
			if tt.preset {
				expected = t.TempDir()
				paths.SetDataDir(expected)
			}

			root := NewRootCmd()
			root.SetContext(t.Context())
			root.SetOut(io.Discard)
			root.SetErr(io.Discard)

			if tt.env {
				expected = t.TempDir()
				value := expected
				if tt.tilde {
					expected = filepath.Join(home, "data$literal")
					value = "~/data$literal"
				}
				t.Setenv(envDataDir, value)
			}

			probe := &cobra.Command{
				Use: "test-probe",
				RunE: func(*cobra.Command, []string) error {
					assert.Equal(t, expected, paths.GetDataDir())
					assert.Equal(t, filepath.Join(expected, "session.db"), sessionDBPath(""))
					h, err := history.New("")
					require.NoError(t, err)
					if tt.tilde {
						require.NoError(t, h.Load())
						assert.Equal(t, []string{"legacy prompt"}, h.Messages)
						assert.NoFileExists(t, filepath.Join(expected, "history.json"))
					}
					require.NoError(t, h.Add("test prompt"))
					assert.FileExists(t, filepath.Join(expected, "history"))
					return nil
				},
			}
			runConfig := config.RuntimeConfig{
				EnvProviderForTests: environment.NewMapEnvProvider(nil),
			}
			addGatewayFlags(probe, &runConfig, func() (*userconfig.Config, error) {
				return &userconfig.Config{}, nil
			})

			args := []string{"test-probe"}
			if tt.nested {
				parent := &cobra.Command{Use: "test-parent"}
				parent.AddCommand(probe)
				root.AddCommand(parent)
				args = append([]string{"test-parent"}, args...)
			} else {
				root.AddCommand(probe)
			}
			if tt.flag {
				expected = t.TempDir()
				value := expected
				if tt.tilde {
					expected = filepath.Join(home, "data$literal")
					value = "~/data$literal"
				}
				args = append(args, "--data-dir", value)
			}
			if tt.tilde {
				require.NoError(t, os.MkdirAll(expected, 0o700))
				require.NoError(t, os.WriteFile(filepath.Join(expected, "history.json"), []byte(`{"messages":["legacy prompt"]}`), 0o600))
			}
			root.SetArgs(args)
			require.NoError(t, root.Execute())
		})
	}
}

func runRootCommand(t *testing.T, args ...string) error {
	t.Helper()
	root := NewRootCmd()
	root.SetContext(t.Context())
	root.SetOut(io.Discard)
	root.SetErr(io.Discard)
	root.SetArgs(args)
	return root.Execute()
}

func runProbeCommand(t *testing.T) (string, error) {
	t.Helper()
	var stderr strings.Builder
	root := NewRootCmd()
	root.SetContext(t.Context())
	root.SetOut(io.Discard)
	root.SetErr(&stderr)
	root.AddCommand(&cobra.Command{
		Use: "test-probe",
		RunE: func(*cobra.Command, []string) error {
			return nil
		},
	})
	root.SetArgs([]string{"test-probe"})
	err := root.Execute()
	return stderr.String(), err
}

func isolateRootState(t *testing.T, home string) {
	t.Helper()
	testutil.SetHome(t, home)
	t.Setenv(envConfigDir, "")
	t.Setenv(cagentEnvConfigDir, "")
	t.Setenv(envDataDir, "")
	paths.SetRoot("")
	paths.SetReadOnly(false)
	paths.ResetRootsForTesting()
	logger := slog.Default()
	t.Cleanup(func() {
		slog.SetDefault(logger)
		paths.SetRoot("")
		paths.SetReadOnly(false)
		paths.ResetRootsForTesting()
	})
}

func TestRootCommand_StateDirProblemsAreNotFatal(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs POSIX permission checks as a non-root user")
	}

	t.Run("read-only home", func(t *testing.T) {
		home := t.TempDir()
		require.NoError(t, os.Chmod(home, 0o500))
		t.Cleanup(func() { _ = os.Chmod(home, 0o700) })
		isolateRootState(t, home)

		require.NoError(t, runRootCommand(t, "version"))
	})

	t.Run("unreadable legacy root", func(t *testing.T) {
		home := t.TempDir()
		legacy := filepath.Join(home, ".cagent")
		require.NoError(t, os.MkdirAll(filepath.Join(legacy, "sessions"), 0o700))
		require.NoError(t, os.Chmod(legacy, 0))
		t.Cleanup(func() { _ = os.Chmod(legacy, 0o700) })
		isolateRootState(t, home)

		require.NoError(t, runRootCommand(t, "version"))

		stderr, err := runProbeCommand(t)
		require.NoError(t, err)
		assert.Contains(t, stderr, "Warning: cannot read "+legacy)
		assert.Equal(t, legacy, paths.GetDataDir())
	})
}

func TestRootCommand_MarkerFailureBlocksStateWriters(t *testing.T) {
	home := t.TempDir()
	isolateRootState(t, home)
	target := defaultDataDir(runtime.GOOS, home)
	require.NoError(t, os.MkdirAll(filepath.Join(target, ".cagent-root-data"), 0o700))

	paths.ResetRootsForTesting()
	require.NoError(t, runRootCommand(t, "version"))

	paths.ResetRootsForTesting()
	_, err := runProbeCommand(t)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "initializing state directories")
}

func TestRootCommand_ExemptCommandsDoNotAdoptRoots(t *testing.T) {
	home := t.TempDir()
	isolateRootState(t, home)
	t.Setenv("TELEMETRY_ENABLED", "true")

	require.NoError(t, runRootCommand(t, "version", "--debug"))

	wantConfig, wantData, wantCache := testutil.DefaultDirs(runtime.GOOS, home)
	assert.NoDirExists(t, wantConfig)
	assert.NoDirExists(t, wantData)
	assert.NoDirExists(t, wantCache)
}

func TestRootCommand_ExemptDoctorDoesNotWriteState(t *testing.T) {
	home := t.TempDir()
	isolateRootState(t, home)
	t.Setenv("TELEMETRY_ENABLED", "true")

	err := runRootCommand(t, "doctor", "--json")
	if err != nil {
		assert.NotContains(t, err.Error(), "initializing state directories")
	}

	wantConfig, wantData, wantCache := testutil.DefaultDirs(runtime.GOOS, home)
	assert.NoDirExists(t, wantConfig)
	assert.NoDirExists(t, wantData)
	assert.NoDirExists(t, wantCache)
}

func TestAllowsUnsettledState(t *testing.T) {
	for _, name := range []string{"version", "help", "completion", "__complete", "__completeNoDesc", "__askpass", "doctor"} {
		assert.True(t, allowsUnsettledState(&cobra.Command{Use: name}), name)
	}
	assert.False(t, allowsUnsettledState(&cobra.Command{Use: "run"}))
}

func runRootCommandWithOutput(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var out, errOut bytes.Buffer
	root := NewRootCmd()
	root.SetContext(t.Context())
	root.SetOut(&out)
	root.SetErr(&errOut)
	root.SetArgs(args)
	err := root.Execute()
	return out.String(), err
}

// assertDirContainsOnly checks that dir holds exactly the named entries, so a
// test can prove a read-only run added nothing to the selected root. Data and
// cache are the same directory on Windows, so callers compare them explicitly
// instead of assuming separate roots exist.
func assertDirContainsOnly(t *testing.T, dir string, want ...string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	assert.Equal(t, want, names)
}

// storeCachedAgent stores an agent config as an OCI artifact in the content
// store of dataDir and returns a digest-pinned reference to it.
func storeCachedAgent(t *testing.T, dataDir, ref, agentYAML string) string {
	t.Helper()

	store, err := content.NewStore(content.WithBaseDir(filepath.Join(dataDir, "store")))
	require.NoError(t, err)

	layer := static.NewLayer([]byte(agentYAML), "application/yaml")
	img, err := mutate.AppendLayers(empty.Image, layer)
	require.NoError(t, err)
	img = mutate.Annotations(img, map[string]string{"io.docker.agent.version": "test"}).(v1.Image)

	storeKey, err := remote.FullyQualifiedReference(ref)
	require.NoError(t, err)
	digest, err := store.StoreArtifact(img, storeKey)
	require.NoError(t, err)

	repository, _, ok := strings.Cut(storeKey, ":")
	require.True(t, ok, "store key %q has no tag", storeKey)
	return repository + "@" + digest
}

func TestRootCommand_ThemeCompletionReadsSelectedDataDir(t *testing.T) {
	home := t.TempDir()
	isolateRootState(t, home)
	t.Setenv("TELEMETRY_ENABLED", "true")

	dataDir := t.TempDir()
	themes := filepath.Join(dataDir, "themes")
	require.NoError(t, os.MkdirAll(themes, 0o700))
	// A name no built-in theme has, so a match can only come from the
	// selected data directory.
	const theme = "installed-theme-7f3a"
	require.NoError(t, os.WriteFile(filepath.Join(themes, theme+".yaml"), []byte("name: "+theme+"\n"), 0o600))

	// Cobra does not parse the root flags for __complete, so --data-dir is not
	// applied there; the root pre-run still reads DOCKER_AGENT_DATA_DIR.
	t.Setenv(envDataDir, dataDir)

	stdout, err := runRootCommandWithOutput(t, "__complete", "run", "--theme", "")
	require.NoError(t, err)
	assert.Contains(t, stdout, theme)

	wantConfig, _, wantCache := testutil.DefaultDirs(runtime.GOOS, home)
	assert.NoDirExists(t, wantConfig)
	assert.NoDirExists(t, wantCache)
}

func TestRootCommand_ExemptDoctorReadsCachedDigestAgent(t *testing.T) {
	home := t.TempDir()
	isolateRootState(t, home)
	t.Setenv("TELEMETRY_ENABLED", "true")

	wantConfig, dataDir, wantCache := testutil.DefaultDirs(runtime.GOOS, home)
	require.NoError(t, os.MkdirAll(dataDir, 0o700))
	digestRef := storeCachedAgent(t, dataDir, "registry.example.com/team/agent:latest", `
agents:
  root:
    model: openai/gpt-5
    instruction: cached offline agent
`)

	stdout, err := runRootCommandWithOutput(t, "doctor", digestRef, "--json")
	if err != nil {
		assert.NotContains(t, err.Error(), "initializing state directories")
	}
	assert.Contains(t, stdout, digestRef)

	assert.NoDirExists(t, wantConfig)
	assertDirContainsOnly(t, dataDir, "store")
	if wantCache != dataDir {
		assert.NoDirExists(t, wantCache, "doctor must not create the cache root")
	}
}

func TestRootCommand_ExemptDoctorPullsUncachedRegistryAgent(t *testing.T) {
	home := t.TempDir()
	isolateRootState(t, home)
	t.Setenv("TELEMETRY_ENABLED", "true")

	server := httptest.NewServer(testregistry.New(testregistry.Logger(log.New(io.Discard, "", 0))))
	t.Cleanup(server.Close)
	ref := strings.TrimPrefix(server.URL, "http://") + "/team/fresh:v1"

	layer := static.NewLayer([]byte(`
agents:
  root:
    model: openai/gpt-5
    instruction: freshly pulled agent
`), types.OCIUncompressedLayer)
	img, err := mutate.AppendLayers(empty.Image, layer)
	require.NoError(t, err)
	img = mutate.Annotations(img, map[string]string{"io.docker.agent.version": "test"}).(v1.Image)
	require.NoError(t, crane.Push(img, ref, crane.Insecure))

	wantConfig, wantData, wantCache := testutil.DefaultDirs(runtime.GOOS, home)
	require.NoDirExists(t, wantData, "the registry agent must not be cached before the run")

	stdout, err := runRootCommandWithOutput(t, "doctor", ref, "--json")
	if err != nil {
		assert.NotContains(t, err.Error(), "initializing state directories")
	}
	assert.Contains(t, stdout, ref, "doctor must diagnose the freshly pulled agent")

	assert.NoDirExists(t, wantConfig)
	assert.NoDirExists(t, wantData, "a read-only pull must not write the selected data root")
	if wantCache != wantData {
		assert.NoDirExists(t, wantCache)
	}
}

func TestRootCommand_FailingExemptCommandRestoresReadOnlyState(t *testing.T) {
	isolateRootState(t, t.TempDir())

	_, err := runRootCommandWithOutput(t, "doctor", filepath.Join(t.TempDir(), "missing.yaml"), "--json")
	require.Error(t, err)
	assert.False(t, paths.ReadOnly(), "a failing exempt command must not leave the process read-only")
}

func TestRootCommand_ExemptDoctorPrefersFreshlyPulledTag(t *testing.T) {
	home := t.TempDir()
	isolateRootState(t, home)
	t.Setenv("TELEMETRY_ENABLED", "true")

	wantConfig, dataDir, wantCache := testutil.DefaultDirs(runtime.GOOS, home)
	require.NoError(t, os.MkdirAll(dataDir, 0o700))

	server := httptest.NewServer(testregistry.New(testregistry.Logger(log.New(io.Discard, "", 0))))
	t.Cleanup(server.Close)
	ref := strings.TrimPrefix(server.URL, "http://") + "/team/stale:v1"

	storeCachedAgent(t, dataDir, ref, `
agents:
  root:
    model: openai/gpt-5
    instruction: stale cached agent
`)
	before := snapshotTree(t, dataDir)

	layer := static.NewLayer([]byte(`
agents:
  root:
    model: anthropic/claude-sonnet-5-6
    instruction: refreshed registry agent
`), types.OCIUncompressedLayer)
	img, err := mutate.AppendLayers(empty.Image, layer)
	require.NoError(t, err)
	img = mutate.Annotations(img, map[string]string{"io.docker.agent.version": "test"}).(v1.Image)
	require.NoError(t, crane.Push(img, ref, crane.Insecure))

	stdout, err := runRootCommandWithOutput(t, "doctor", ref, "--json")
	if err != nil {
		assert.NotContains(t, err.Error(), "initializing state directories")
	}
	assert.Contains(t, stdout, `"env_var": "ANTHROPIC_API_KEY"`, "doctor must diagnose the freshly pulled agent")
	assert.NotContains(t, stdout, `"env_var": "OPENAI_API_KEY"`, "an older cached copy of the tag must not win")

	assert.NoDirExists(t, wantConfig)
	assert.Equal(t, before, snapshotTree(t, dataDir), "a read-only pull must not change the selected data root")
	if wantCache != dataDir {
		assert.NoDirExists(t, wantCache)
	}

	// An update that moves the tag to an oversized config must surface the
	// size error: the fresh artifact was selected, so the older cached copy
	// must not be diagnosed in its place.
	oversizedRef := strings.TrimPrefix(server.URL, "http://") + "/team/stale-oversized:v1"
	storeCachedAgent(t, dataDir, oversizedRef, `
agents:
  root:
    model: openai/gpt-5
    instruction: stale cached agent
`)
	oversizedLayer := static.NewLayer(bytes.Repeat([]byte("a"), int(configsize.MaxBytes)+1), types.OCIUncompressedLayer)
	oversizedImg, err := mutate.AppendLayers(empty.Image, oversizedLayer)
	require.NoError(t, err)
	oversizedImg = mutate.Annotations(oversizedImg, map[string]string{"io.docker.agent.version": "test"}).(v1.Image)
	require.NoError(t, crane.Push(oversizedImg, oversizedRef, crane.Insecure))

	stdout, err = runRootCommandWithOutput(t, "doctor", oversizedRef, "--json")
	require.Error(t, err)
	require.ErrorContains(t, err, "exceeds 32 MiB limit")
	assert.NotContains(t, stdout, "OPENAI_API_KEY", "the older cached copy must not be diagnosed")
}

func snapshotTree(t *testing.T, root string) []string {
	t.Helper()
	var entries []string
	err := filepath.WalkDir(root, func(path string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		entries = append(entries, filepath.ToSlash(rel))
		return nil
	})
	require.NoError(t, err)
	return entries
}

func TestRootCommand_ExemptDoctorLeavesRootsUntouchedWithoutTempDir(t *testing.T) {
	home := t.TempDir()
	isolateRootState(t, home)
	t.Setenv("TELEMETRY_ENABLED", "true")

	wantConfig, dataDir, wantCache := testutil.DefaultDirs(runtime.GOOS, home)
	require.NoError(t, os.MkdirAll(dataDir, 0o700))
	digestRef := storeCachedAgent(t, dataDir, "registry.example.com/team/offline:latest", `
agents:
  root:
    model: openai/gpt-5
    instruction: cached offline agent
`)

	// A scratch directory cannot be created under this TMPDIR. Exempt
	// commands must not fall back to writing the selected roots.
	blocker := filepath.Join(t.TempDir(), "not-a-dir")
	require.NoError(t, os.WriteFile(blocker, nil, 0o600))
	t.Setenv("TMPDIR", blocker)

	stdout, err := runRootCommandWithOutput(t, "doctor", digestRef, "--json")
	if err != nil {
		assert.NotContains(t, err.Error(), "initializing state directories")
	}
	assert.Contains(t, stdout, digestRef)

	assert.NoDirExists(t, wantConfig)
	assertDirContainsOnly(t, dataDir, "store")
	if wantCache != dataDir {
		assert.NoDirExists(t, wantCache, "doctor must not create the cache root")
	}
}

func TestRootCommand_ExemptCommandHonoursExplicitLogFile(t *testing.T) {
	home := t.TempDir()
	isolateRootState(t, home)

	logPath := filepath.Join(t.TempDir(), "explicit.log")
	require.NoError(t, runRootCommand(t, "version", "--debug", "--log-file", logPath))

	assert.FileExists(t, logPath)
	_, dataDir, _ := testutil.DefaultDirs(runtime.GOOS, home)
	assert.NoDirExists(t, dataDir, "the default data root must not be created")
}
