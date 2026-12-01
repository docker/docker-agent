package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLoadHookDropInsStrict(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	_, err := loadHookDropInsStrict(filepath.Join(dir, "missing"))
	require.NoError(t, err)

	writeHookDropIn(t, dir, "10-good.yaml", "stop:\n  - type: command\n    command: echo ok\n")
	writeHookDropIn(t, dir, "README.md", "invalid yaml [")
	hooks, err := loadHookDropInsStrict(dir)
	require.NoError(t, err)
	require.Len(t, hooks.Stop, 1)

	writeHookDropIn(t, dir, "20-bad.yml", "pre_tool_uss: []\n")
	_, err = loadHookDropInsStrict(dir)
	require.ErrorContains(t, err, "20-bad.yml")

	file := filepath.Join(dir, "not-a-directory")
	require.NoError(t, os.WriteFile(file, nil, 0o600))
	_, err = loadHookDropInsStrict(file)
	require.Error(t, err)

	dangling := filepath.Join(dir, "dangling-hooks")
	if err := os.Symlink(filepath.Join(dir, "missing-target"), dangling); err == nil {
		_, err = loadHookDropInsStrict(dangling)
		require.Error(t, err)
	}
}
