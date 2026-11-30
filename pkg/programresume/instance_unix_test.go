//go:build linux || (darwin && cgo)

package programresume

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

const instanceStoreSupported = true

func TestInstanceStoreRejectsWritableParentReplacement(t *testing.T) {
	parent := testInstanceDataDir(t)
	for _, perm := range []os.FileMode{0o777, 0o770, 0o775} {
		require.NoError(t, os.Chmod(parent, perm))
		t.Cleanup(func() { _ = os.Chmod(parent, 0o700) })
		store, err := OpenInstanceStore(parent)
		require.Error(t, err)
		require.Nil(t, store)
		_, err = os.Stat(filepath.Join(parent, instanceDirName))
		require.ErrorIs(t, err, os.ErrNotExist)
	}
}

func TestInstanceStoreAllowsNonWritableDataDirWithPrivateSubdir(t *testing.T) {
	parent := testInstanceDataDir(t)
	require.NoError(t, os.Chmod(parent, 0o755))
	t.Cleanup(func() { _ = os.Chmod(parent, 0o700) })

	store, err := OpenInstanceStore(parent)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })

	info, err := os.Lstat(filepath.Join(parent, instanceDirName))
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o700), info.Mode().Perm())
}

func TestInstanceStoreRejectsUnsafeAncestorsAndSymlinkDataDir(t *testing.T) {
	base := testInstanceDataDir(t)
	child := filepath.Join(base, "data")
	require.NoError(t, os.Mkdir(child, 0o700))

	require.NoError(t, os.Chmod(base, 0o777))
	t.Cleanup(func() { _ = os.Chmod(base, 0o700) })
	_, err := OpenInstanceStore(child)
	require.Error(t, err)

	require.NoError(t, os.Chmod(base, 0o700))
	link := filepath.Join(base, "link")
	require.NoError(t, os.Symlink(child, link))
	_, err = OpenInstanceStore(link)
	require.Error(t, err)

	// Intermediate non-system symlink must also fail closed.
	nested := filepath.Join(link, "nested")
	require.NoError(t, os.Mkdir(filepath.Join(child, "nested"), 0o700))
	_, err = OpenInstanceStore(nested)
	require.Error(t, err)
}

func TestInstanceStoreRejectsNonPrivateSubdirAndFile(t *testing.T) {
	dir := testInstanceDataDir(t)
	store, err := OpenInstanceStore(dir)
	require.NoError(t, err)
	id, err := NewInstanceID()
	require.NoError(t, err)
	require.NoError(t, store.Save(id, testInstance(t)))

	filePath := filepath.Join(dir, instanceDirName, id+".json")
	require.NoError(t, os.Chmod(filePath, 0o644))
	_, err = store.Load(id)
	require.Error(t, err)
	require.NoError(t, os.Chmod(filePath, 0o600))
	_, err = store.Load(id)
	require.NoError(t, err)
	require.NoError(t, store.Close())

	subDir := filepath.Join(dir, instanceDirName)
	require.NoError(t, os.Chmod(subDir, 0o755))
	t.Cleanup(func() { _ = os.Chmod(subDir, 0o700) })
	_, err = OpenExistingInstanceStore(dir)
	require.Error(t, err)
}
