// Package testutil holds helpers shared by tests.
package testutil

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/docker/docker-agent/pkg/paths"
)

// tempHomeEnv marks a process tree that already runs with a temporary home.
const tempHomeEnv = "TESTUTIL_TEMP_HOME"

// envOverridePrefix is environment.EnvOverridePrefix, which cannot be imported
// here: the tests of pkg/environment import this package.
const envOverridePrefix = "DOCKER_AGENT_ENV_"

// envValue is one environment variable assignment RunWithTempHome makes while
// a suite runs.
type envValue struct {
	name  string
	value string
}

// xdgVariables redirect state away from HOME when set by the host.
var xdgVariables = []string{"XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME"}

// ClearXDG unsets the XDG base-directory variables so tests that isolate state
// via HOME keep resolving under it. Call it from TestMain in packages with a
// custom TestMain; RunWithTempHome already does this.
func ClearXDG() {
	for _, name := range xdgVariables {
		_ = os.Unsetenv(name)
	}
}

// EnvSetter is implemented by *testing.T and *testing.B.
type EnvSetter interface{ Setenv(key, value string) }

// DefaultDirs returns the config, data and cache directories of a fresh
// install on goos. Spelled out rather than derived from pkg/paths, so a
// regression in any platform branch is caught.
func DefaultDirs(goos, home string) (config, data, cache string) {
	switch goos {
	case "darwin":
		support := filepath.Join(home, "Library", "Application Support", "cagent")
		return filepath.Join(support, "config"), filepath.Join(support, "data"), filepath.Join(home, "Library", "Caches", "cagent")
	case "windows":
		local := filepath.Join(home, "AppData", "Local", "cagent")
		return filepath.Join(home, "AppData", "Roaming", "cagent"), local, local
	default:
		return filepath.Join(home, ".config", "cagent"),
			filepath.Join(home, ".local", "share", "cagent"),
			filepath.Join(home, ".cache", "cagent")
	}
}

// SetHome isolates state under home for a single test. HOME and USERPROFILE
// are not enough on Windows, where config and data resolve from the
// %APPDATA% and %LOCALAPPDATA% known folders, and XDG variables take
// precedence everywhere.
func SetHome(t EnvSetter, home string) {
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	if runtime.GOOS == "windows" {
		t.Setenv("APPDATA", filepath.Join(home, "AppData", "Roaming"))
		t.Setenv("LOCALAPPDATA", filepath.Join(home, "AppData", "Local"))
	}
	for _, name := range xdgVariables {
		t.Setenv(name, "")
	}
}

// RunWithTempHome runs a test suite with the home directory and the effective
// cache root pointing at an empty temporary directory, so tests neither read
// nor write the developer's configuration, data, or cache. It also unsets the
// developer's DOCKER_AGENT_ENV_<NAME> overrides, which would win over the <NAME>
// a test sets. Call it from TestMain.
func RunWithTempHome(run func() int) int {
	// A test binary re-executed as a helper keeps the home its parent gave it:
	// helpers often exit without returning, which would leak their own.
	if os.Getenv(tempHomeEnv) != "" {
		return run()
	}

	home, err := os.MkdirTemp("", "docker-agent-test-home-*")
	if err != nil {
		panic(err)
	}
	// os.MkdirTemp returns TMPDIR as supplied, so a relative TMPDIR yields a
	// relative home. Make it absolute before exporting the cache variables:
	// os.UserCacheDir rejects a relative XDG_CACHE_HOME, and paths.GetCacheDir
	// would then fall back to a relative .cagent-cache directory outside the
	// temporary home.
	home, err = filepath.Abs(home)
	if err != nil {
		panic(err)
	}
	defer os.RemoveAll(home)

	restores := []func(){setenv(tempHomeEnv, home)}
	for _, name := range homeVariables(runtime.GOOS, os.Getenv("HOME")) {
		restores = append(restores, setenv(name, home))
	}
	if runtime.GOOS == "windows" {
		restores = append(restores, setenv("APPDATA", filepath.Join(home, "AppData", "Roaming")))
	}
	// XDG variables would redirect state outside home on every platform.
	for _, name := range xdgVariables {
		restores = append(restores, unsetenv(name))
	}
	// The cache root does not follow HOME everywhere, so point it inside home.
	for _, variable := range cacheVariables(runtime.GOOS, home) {
		restores = append(restores, setenv(variable.name, variable.value))
	}
	for _, entry := range os.Environ() {
		if name, _, _ := strings.Cut(entry, "="); strings.HasPrefix(name, envOverridePrefix) {
			restores = append(restores, unsetenv(name))
		}
	}
	defer func() {
		for _, restore := range slices.Backward(restores) {
			restore()
		}
	}()

	return run()
}

// RequireTempHome fails unless the test binary runs under
// [RunWithTempHome]. State-touching packages call it from a test so that
// dropping the isolated TestMain fails loudly instead of writing to the
// developer's real home directory again.
//
// It also fails when the effective cache directory escapes the temporary
// home. The cache root does not always follow the home directory: Windows
// resolves it from %LocalAppData% and Linux from an absolute
// $XDG_CACHE_HOME, so a suite can keep writing the developer's cache while
// its home directory already looks isolated.
func RequireTempHome(tb testing.TB) {
	tb.Helper()
	home := os.Getenv(tempHomeEnv)
	if home == "" {
		tb.Fatal("tests must run with testutil.RunWithTempHome from TestMain")
	}
	if cache := paths.GetCacheDir(); !withinDir(home, cache) {
		tb.Fatalf("cache directory %q is outside the temporary home %q: testutil.RunWithTempHome must isolate the effective cache root, not just HOME", cache, home)
	}
}

// homeVariables lists the environment variables that locate the home
// directory: the one os.UserHomeDir reads, plus HOME when it is set, because
// pkg/path prefers it on every platform.
func homeVariables(goos, home string) []string {
	switch {
	case goos != "windows":
		return []string{"HOME"}
	case home == "":
		// Introducing HOME would shadow the USERPROFILE that tests set on Windows.
		return []string{"USERPROFILE"}
	default:
		return []string{"USERPROFILE", "HOME"}
	}
}

// cacheVariables lists the environment variables that locate the platform's
// cache root, with the values that keep it inside home.
//
// os.UserCacheDir — and therefore [paths.GetCacheDir] — does not always derive
// the cache root from the home directory: it reads %LocalAppData% on Windows
// and an absolute $XDG_CACHE_HOME when set on Linux/BSD. Changing HOME
// alone leaves those pointing at the developer's real cache. On macOS the
// cache lives under $HOME/Library/Caches, so changing HOME already covers it.
func cacheVariables(goos, home string) []envValue {
	switch goos {
	case "windows":
		return []envValue{{name: "LocalAppData", value: filepath.Join(home, "AppData", "Local")}}
	case "darwin", "ios":
		return nil
	default:
		// A relative XDG_CACHE_HOME makes os.UserCacheDir fail, which would
		// send pkg/paths.GetCacheDir to the shared system temporary directory.
		return []envValue{{name: "XDG_CACHE_HOME", value: filepath.Join(home, ".cache")}}
	}
}

// withinDir reports whether path is dir or one of its descendants.
func withinDir(dir, path string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && filepath.IsLocal(rel)
}

// setenv sets an environment variable and returns a function that restores it.
func setenv(name, value string) (restore func()) {
	previous, wasSet := os.LookupEnv(name)
	if err := os.Setenv(name, value); err != nil {
		panic(err)
	}
	return func() {
		if wasSet {
			_ = os.Setenv(name, previous)
		} else {
			_ = os.Unsetenv(name)
		}
	}
}

// unsetenv unsets an environment variable and returns a function that restores it.
func unsetenv(name string) (restore func()) {
	restore = setenv(name, "")
	if err := os.Unsetenv(name); err != nil {
		panic(err)
	}
	return restore
}
