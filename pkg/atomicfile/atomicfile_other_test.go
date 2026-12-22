//go:build !windows

package atomicfile

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWrite_ChmodFailurePreservesExistingDestination(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	target := filepath.Join(dir, "credentials.json")
	require.NoError(t, os.WriteFile(target, []byte("original-login"), 0o600))

	chmodErr := errors.New("injected chmod failure")
	err := writeFile(target, bytes.NewReader([]byte("replacement-login")), 0o600, func(*os.File, os.FileMode) error {
		return chmodErr
	})
	require.ErrorIs(t, err, chmodErr)

	data, readErr := os.ReadFile(target)
	require.NoError(t, readErr)
	assert.Equal(t, "original-login", string(data), "existing destination must remain intact when chmod fails")

	info, statErr := os.Stat(target)
	require.NoError(t, statErr)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())

	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 1, "temp file must be cleaned up after chmod failure")
	assert.Equal(t, "credentials.json", entries[0].Name())
}

func TestWrite_ChmodFailureCleansUpNewFile(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	target := filepath.Join(dir, "credentials.json")

	chmodErr := errors.New("injected chmod failure")
	err := writeFile(target, bytes.NewReader([]byte("new-login")), 0o600, func(*os.File, os.FileMode) error {
		return chmodErr
	})
	require.ErrorIs(t, err, chmodErr)

	_, statErr := os.Stat(target)
	assert.True(t, os.IsNotExist(statErr), "destination must not be created when chmod fails")

	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Empty(t, entries, "temp file must be cleaned up after chmod failure")
}
