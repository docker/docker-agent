package root

import (
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/config"
	"github.com/docker/docker-agent/pkg/environment"
	"github.com/docker/docker-agent/pkg/history"
	"github.com/docker/docker-agent/pkg/paths"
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
	paths.ResetRootsForTesting()
	logger := slog.Default()
	t.Cleanup(func() {
		slog.SetDefault(logger)
		paths.SetRoot("")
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
