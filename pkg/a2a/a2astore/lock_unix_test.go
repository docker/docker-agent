//go:build !windows

package a2astore

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAcquireLockFailsAfterSentinelRemoved(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, lockFile)
	require.NoError(t, os.WriteFile(path, nil, 0o600))

	first, err := acquireLock(dir)
	require.NoError(t, err)
	defer func() { require.NoError(t, first.Close()) }()

	require.NoError(t, os.Remove(path))
	second, err := acquireLock(dir)
	if second != nil {
		defer func() { require.NoError(t, second.Close()) }()
	}
	require.ErrorIs(t, err, ErrLockReplaced)
}

func TestNewRejectsAfterSentinelRemoved(t *testing.T) {
	dir := t.TempDir()
	first, err := New(t.Context(), dir)
	require.NoError(t, err)
	defer func() { require.NoError(t, first.Close()) }()

	info, err := os.Stat(filepath.Join(dir, lockFile))
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())

	require.NoError(t, os.Remove(filepath.Join(dir, lockFile)))
	second, err := New(t.Context(), dir)
	if second != nil {
		defer func() { require.NoError(t, second.Close()) }()
	}
	require.ErrorIs(t, err, ErrLockReplaced)
	require.NoFileExists(t, filepath.Join(dir, lockFile))
}
