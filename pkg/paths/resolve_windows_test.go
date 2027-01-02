//go:build windows && !docker_agent_wasm_small

package paths_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/docker/docker-agent/pkg/paths"
)

// Without LOCALAPPDATA the legacy cache lookup falls back to the temp
// directory, as os.UserCacheDir did; it never derives a profile path.
func TestCacheDirWithoutLocalAppDataFallsBackToTemp(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("APPDATA", filepath.Join(home, "AppData", "Roaming"))
	t.Setenv("LOCALAPPDATA", "")
	t.Setenv("XDG_CACHE_HOME", "")
	paths.ResetRootsForTesting()
	t.Cleanup(paths.ResetRootsForTesting)

	got := paths.GetCacheDir()
	assert.Equal(t, filepath.Join(os.TempDir(), ".cagent-cache"), got)
	assert.NotEqual(t, filepath.Join(home, "AppData", "Local", "cagent"), got)
}
