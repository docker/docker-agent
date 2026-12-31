package testutil

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/environment"
	pathx "github.com/docker/docker-agent/pkg/path"
	"github.com/docker/docker-agent/pkg/paths"
)

// useHome gives the test a known home, as if no suite had isolated it yet.
func useHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv(tempHomeEnv, "")
	return home
}

func userHomeDir(t *testing.T) string {
	t.Helper()
	home, err := os.UserHomeDir()
	require.NoError(t, err)
	return home
}

// requireInsideHome fails unless dir resolves inside home.
func requireInsideHome(t *testing.T, home, dir string) {
	t.Helper()
	rel, err := filepath.Rel(home, dir)
	require.NoError(t, err)
	assert.True(t, filepath.IsLocal(rel), "%q must resolve inside the temporary home %q", dir, home)
}

func TestRunWithTempHome(t *testing.T) {
	original := useHome(t)
	config := filepath.Join(original, ".config", "cagent", "config.yaml")
	require.NoError(t, os.MkdirAll(filepath.Dir(config), 0o700))
	require.NoError(t, os.WriteFile(config, []byte("settings:\n  lean: true\n"), 0o600))

	var home string
	code := RunWithTempHome(func() int {
		home = userHomeDir(t)
		assert.NotEqual(t, original, home)

		entries, err := os.ReadDir(home)
		require.NoError(t, err)
		assert.Empty(t, entries)

		wantConfig, wantData, wantCache := DefaultDirs(runtime.GOOS, home)
		assert.Equal(t, wantConfig, paths.GetConfigDir())
		assert.Equal(t, wantData, paths.GetDataDir())
		assert.Equal(t, wantCache, paths.GetCacheDir())

		// pkg/path prefers HOME over os.UserHomeDir on every platform.
		expanded, err := pathx.ExpandHomeDir("~")
		require.NoError(t, err)
		assert.Equal(t, home, expanded)

		require.NoError(t, os.WriteFile(filepath.Join(home, "leftover"), nil, 0o600))
		return 23
	})

	assert.Equal(t, 23, code)
	assert.Equal(t, original, os.Getenv("HOME"))
	assert.Equal(t, original, os.Getenv("USERPROFILE"))
	assert.Empty(t, os.Getenv(tempHomeEnv))
	assert.NoDirExists(t, home)
	assert.FileExists(t, config)
}

func TestRunWithTempHomeCleansUpAfterPanic(t *testing.T) {
	original := useHome(t)

	var home string
	assert.Panics(t, func() {
		RunWithTempHome(func() int {
			home = userHomeDir(t)
			panic("boom")
		})
	})

	assert.Equal(t, original, os.Getenv("HOME"))
	assert.Equal(t, original, os.Getenv("USERPROFILE"))
	assert.Empty(t, os.Getenv(tempHomeEnv))
	assert.NoDirExists(t, home)
}

// A re-executed test binary inherits the environment of the test that starts
// it, including a home that test may have chosen on purpose.
func TestRunWithTempHomeNestedRunKeepsInheritedHome(t *testing.T) {
	useHome(t)

	RunWithTempHome(func() int {
		suiteHome := userHomeDir(t)
		chosen := t.TempDir()
		defer setenv("HOME", chosen)()
		defer setenv("USERPROFILE", chosen)()

		code := RunWithTempHome(func() int {
			assert.Equal(t, chosen, userHomeDir(t))
			return 7
		})

		assert.Equal(t, 7, code)
		assert.Equal(t, chosen, userHomeDir(t))
		assert.Equal(t, suiteHome, os.Getenv(tempHomeEnv))
		assert.DirExists(t, suiteHome)
		return 0
	})
}

func TestHomeVariables(t *testing.T) {
	t.Parallel()

	assert.Equal(t, []string{"HOME"}, homeVariables("linux", ""))
	assert.Equal(t, []string{"HOME"}, homeVariables("darwin", "/Users/me"))

	// Windows tests that set only USERPROFILE must not be shadowed by a HOME
	// the runner never had.
	assert.Equal(t, []string{"USERPROFILE"}, homeVariables("windows", ""))
	assert.Equal(t, []string{"USERPROFILE", "HOME"}, homeVariables("windows", `C:\Users\me`))
}

// A developer can start a test run with the cache root preset outside the home
// directory (Windows %LocalAppData%, Linux $XDG_CACHE_HOME). RunWithTempHome
// must override it, otherwise suites keep writing the developer's cache while
// only their home directory looks isolated.
func TestRunWithTempHomeIsolatesPresetCache(t *testing.T) {
	useHome(t)
	preset := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", preset)
	t.Setenv("LocalAppData", preset)

	var home, cache string
	code := RunWithTempHome(func() int {
		home = userHomeDir(t)
		cache = paths.GetCacheDir()
		require.NoError(t, os.MkdirAll(cache, 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(cache, "written-by-suite"), nil, 0o600))
		return 0
	})

	assert.Equal(t, 0, code)
	require.NotEmpty(t, home)
	requireInsideHome(t, home, cache)

	// The cache root variables are restored, so the next suite starts from
	// the developer's values again.
	assert.Equal(t, preset, os.Getenv("XDG_CACHE_HOME"))
	assert.Equal(t, preset, os.Getenv("LocalAppData"))

	entries, err := os.ReadDir(preset)
	require.NoError(t, err)
	assert.Empty(t, entries, "suite wrote into the preset cache root %q", preset)
}

// An override exported by the developer's shell would shadow the plain variable
// a test sets, and could resolve a real op:// secret.
func TestRunWithTempHomeUnsetsEnvOverrides(t *testing.T) {
	useHome(t)
	const name = "TESTUTIL_API_KEY"
	t.Setenv(name, "dummy")
	t.Setenv(environment.EnvOverridePrefix+name, "developer")

	RunWithTempHome(func() int {
		value, found := environment.NewPrefixedProvider(environment.NewOsEnvProvider()).Get(t.Context(), name)
		assert.True(t, found)
		assert.Equal(t, "dummy", value)
		return 0
	})

	assert.Equal(t, "developer", os.Getenv(environment.EnvOverridePrefix+name))
}

func TestSetenvRestoresUnsetVariable(t *testing.T) {
	const name = "TESTUTIL_UNSET_VARIABLE"
	t.Setenv(name, "") // Restores the variable after the test.
	require.NoError(t, os.Unsetenv(name))

	restore := setenv(name, "value")
	assert.Equal(t, "value", os.Getenv(name))

	restore()
	_, set := os.LookupEnv(name)
	assert.False(t, set)
}

func TestSetHomeIsolatesState(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	paths.SetRoot("")

	home := t.TempDir()
	SetHome(t, home)

	assert.Equal(t, home, os.Getenv("HOME"))
	assert.Equal(t, home, os.Getenv("USERPROFILE"))
	for _, name := range xdgVariables {
		assert.Empty(t, os.Getenv(name), name)
	}
	requireInsideHome(t, home, paths.GetConfigDir())
	requireInsideHome(t, home, paths.GetDataDir())
	requireInsideHome(t, home, paths.GetCacheDir())
}

func TestRunWithTempHomeClearsXDGConfigAndData(t *testing.T) {
	useHome(t)
	config := t.TempDir()
	data := t.TempDir()
	cache := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", config)
	t.Setenv("XDG_DATA_HOME", data)
	t.Setenv("XDG_CACHE_HOME", cache)

	RunWithTempHome(func() int {
		assert.Empty(t, os.Getenv("XDG_CONFIG_HOME"))
		assert.Empty(t, os.Getenv("XDG_DATA_HOME"))
		assert.NotEqual(t, cache, os.Getenv("XDG_CACHE_HOME"))
		return 0
	})

	assert.Equal(t, config, os.Getenv("XDG_CONFIG_HOME"))
	assert.Equal(t, data, os.Getenv("XDG_DATA_HOME"))
	assert.Equal(t, cache, os.Getenv("XDG_CACHE_HOME"))
}
