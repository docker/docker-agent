//go:build docker_agent_wasm_small

package paths

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The small profile shares its resolver with the full build; these tests keep
// its overlap check and overrides covered in the slim build.

func isolateSmallHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("APPDATA", filepath.Join(home, "AppData", "Roaming"))
	t.Setenv("LOCALAPPDATA", filepath.Join(home, "AppData", "Local"))
	for _, name := range []string{"XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME"} {
		t.Setenv(name, "")
	}
	return home
}

// useSmallXDGTargets points the small profile at the XDG/OS-native targets
// that the CLI switch selects; the shipped targets are still the legacy
// defaults.
func useSmallXDGTargets(t *testing.T) {
	t.Helper()
	previous := [3]func() string{configTarget, dataTarget, cacheTarget}
	configTarget, dataTarget, cacheTarget = xdgConfigDir, xdgDataDir, xdgCacheDir
	t.Cleanup(func() {
		configTarget, dataTarget, cacheTarget = previous[0], previous[1], previous[2]
	})
}

func TestSmallProfileDefaultsKeepLegacyLocations(t *testing.T) {
	home := isolateSmallHome(t)
	previous := currentOS
	currentOS = "linux"
	t.Cleanup(func() { currentOS = previous })
	t.Cleanup(func() { SetRoot("") })

	base := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(base, "data"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(base, "cache"))

	assert.Equal(t, filepath.Join(home, ".config", "cagent"), GetConfigDir())
	assert.Equal(t, filepath.Join(home, ".cagent"), GetDataDir())
	assert.Equal(t, filepath.Join(base, "cache", "cagent"), GetCacheDir())
}

func TestSmallProfileCoincidentXDGBases(t *testing.T) {
	useSmallXDGTargets(t)
	isolateSmallHome(t)
	base := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", base)
	t.Setenv("XDG_DATA_HOME", base)
	t.Setenv("XDG_CACHE_HOME", base)

	assert.Equal(t, filepath.Join(base, "cagent", "config"), GetConfigDir())
	assert.Equal(t, filepath.Join(base, "cagent"), GetDataDir())
	assert.Equal(t, filepath.Join(base, "cagent"), GetCacheDir())
}

func TestSmallProfileOverlapFollowsSymlinks(t *testing.T) {
	useSmallXDGTargets(t)
	isolateSmallHome(t)
	realBase := t.TempDir()
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(realBase, alias); err != nil {
		t.Skipf("cannot create symlink: %v", err)
	}
	// The data base is reached through a symlink into the config base, so
	// only file-identity comparison sees that the data root is inside config.
	t.Setenv("XDG_CONFIG_HOME", realBase)
	t.Setenv("XDG_DATA_HOME", filepath.Join(alias, "cagent"))

	assert.Equal(t, filepath.Join(realBase, "cagent", "config"), GetConfigDir())
	assert.Equal(t, filepath.Join(alias, "cagent", "cagent"), GetDataDir())
}

// An explicit override must win over a valid absolute XDG base, and clearing
// the override must return to that XDG base instead of sticking to the
// override or falling back to the native default.
func TestSmallProfileOverrideBeatsXDGDefaultAndClearingFallsBack(t *testing.T) {
	useSmallXDGTargets(t)
	isolateSmallHome(t)
	previous := currentOS
	currentOS = "linux"
	t.Cleanup(func() { currentOS = previous })
	t.Cleanup(func() { SetRoot("") })

	configurationBase := t.TempDir()
	dataBase := t.TempDir()
	cacheBase := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", configurationBase)
	t.Setenv("XDG_DATA_HOME", dataBase)
	t.Setenv("XDG_CACHE_HOME", cacheBase)

	tests := []struct {
		name     string
		set      func(string)
		get      func() string
		override string
		wantXDG  string
	}{
		{"ConfigDir", SetConfigDir, GetConfigDir, "/custom/config", filepath.Join(configurationBase, "cagent")},
		{"DataDir", SetDataDir, GetDataDir, "/custom/data", filepath.Join(dataBase, "cagent")},
		{"CacheDir", SetCacheDir, GetCacheDir, "/custom/cache", filepath.Join(cacheBase, "cagent")},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.wantXDG, tt.get())

			tt.set(tt.override)
			assert.Equal(t, filepath.Clean(tt.override), tt.get())

			tt.set("")
			assert.Equal(t, tt.wantXDG, tt.get())
		})
	}
}

func TestSmallProfileRelativeXDGIsIgnored(t *testing.T) {
	useSmallXDGTargets(t)
	home := isolateSmallHome(t)
	previous := currentOS
	currentOS = "linux"
	t.Cleanup(func() { currentOS = previous })

	t.Setenv("XDG_CONFIG_HOME", "relative/base")
	t.Setenv("XDG_DATA_HOME", "relative/base")

	assert.Equal(t, filepath.Join(home, ".config", "cagent"), GetConfigDir())
	assert.Equal(t, filepath.Join(home, ".local", "share", "cagent"), GetDataDir())
}

func TestSmallProfileSetRoot(t *testing.T) {
	home := isolateSmallHome(t)
	previous := currentOS
	currentOS = "linux"
	t.Cleanup(func() { currentOS = previous })
	t.Cleanup(func() { SetRoot("") })

	SetRoot("/custom/root")
	assert.Equal(t, filepath.Clean("/custom/root/data"), GetDataDir())
	assert.Equal(t, filepath.Clean("/custom/root/config"), GetConfigDir())
	assert.Equal(t, filepath.Clean("/custom/root/cache"), GetCacheDir())

	SetRoot("")
	assert.Equal(t, filepath.Join(home, ".config", "cagent"), GetConfigDir())
}
