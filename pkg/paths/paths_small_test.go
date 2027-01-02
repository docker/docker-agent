//go:build docker_agent_wasm_small

package paths

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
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

func TestSmallProfileCoincidentXDGBases(t *testing.T) {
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
	isolateSmallHome(t)
	realBase := t.TempDir()
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(realBase, alias); err != nil {
		t.Skipf("cannot create symlink: %v", err)
	}
	// The data base is reached through a symlink into the config base, so
	// only symlink resolution sees that the data root is inside config.
	t.Setenv("XDG_CONFIG_HOME", realBase)
	t.Setenv("XDG_DATA_HOME", filepath.Join(alias, "cagent"))

	assert.Equal(t, filepath.Join(realBase, "cagent", "config"), GetConfigDir())
	assert.Equal(t, filepath.Join(alias, "cagent", "cagent"), GetDataDir())
}

func TestSmallProfileOverlapIgnoresCaseOnDarwin(t *testing.T) {
	isolateSmallHome(t)
	previous := currentOS
	currentOS = "darwin"
	t.Cleanup(func() { currentOS = previous })

	base := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", base)
	t.Setenv("XDG_DATA_HOME", filepath.Join(base, "CAGENT"))

	assert.Equal(t, filepath.Join(base, "cagent", "config"), GetConfigDir())
}

func TestSmallProfileOverridesAndRelativeXDG(t *testing.T) {
	home := isolateSmallHome(t)
	previous := currentOS
	currentOS = "linux"
	t.Cleanup(func() { currentOS = previous })

	t.Setenv("XDG_CONFIG_HOME", "relative/base")
	t.Setenv("XDG_DATA_HOME", "relative/base")

	assert.Equal(t, filepath.Join(home, ".config", "cagent"), GetConfigDir())
	assert.Equal(t, filepath.Join(home, ".local", "share", "cagent"), GetDataDir())

	t.Cleanup(func() { SetRoot("") })
	SetConfigDir("/custom/config")
	assert.Equal(t, filepath.Clean("/custom/config"), GetConfigDir())

	SetRoot("/custom/root")
	assert.Equal(t, filepath.Clean("/custom/root/data"), GetDataDir())
	assert.Equal(t, filepath.Clean("/custom/root/config"), GetConfigDir())
	assert.Equal(t, filepath.Clean("/custom/root/cache"), GetCacheDir())
}
