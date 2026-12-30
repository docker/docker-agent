//go:build !windows

package a2astore

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestLockLinkUnsupported(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "EPERM", err: unix.EPERM, want: true},
		{name: "EXDEV", err: unix.EXDEV, want: true},
		{name: "ENOTSUP", err: unix.ENOTSUP, want: true},
		{name: "EOPNOTSUPP", err: unix.EOPNOTSUPP, want: true},
		{name: "ENOSYS", err: unix.ENOSYS, want: true},
		{name: "EEXIST", err: unix.EEXIST, want: false},
		{name: "EACCES", err: unix.EACCES, want: false},
		{name: "other error", err: errors.New("random failure"), want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.want, isLockLinkUnsupported(tt.err))
		})
	}
}

func stubUnsupportedLockLinks(t *testing.T, linkErr error) {
	t.Helper()
	previous := linkLockFile
	linkLockFile = func(oldPath, newPath string) error {
		return &os.LinkError{Op: "link", Old: oldPath, New: newPath, Err: linkErr}
	}
	t.Cleanup(func() { linkLockFile = previous })
}

// Sequential: mutates package-level linkLockFile hook.
func TestFirstInitLinkUnsupportedFailsClosed(t *testing.T) {
	for _, tt := range []struct {
		name string
		err  error
	}{
		{name: "EPERM", err: unix.EPERM},
		{name: "ENOTSUP", err: unix.ENOTSUP},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			lockPath := filepath.Join(dir, lockFile)
			stubUnsupportedLockLinks(t, tt.err)

			held, created, err := createLockSentinel(dir)
			if held != nil {
				// Do not let an incorrectly returned lock mask the third-startup check.
				require.NoError(t, held.Close())
			}
			require.ErrorIs(t, err, ErrLockUnsupported)
			require.ErrorContains(t, err, dir)
			assert.Nil(t, held)
			assert.False(t, created)
			assert.NoFileExists(t, lockPath)
			assertNoLockCandidates(t, dir)

			store, thirdErr := openStore(t.Context(), dir, false)
			if store != nil {
				require.NoError(t, store.Close())
			}
			require.ErrorIs(t, thirdErr, ErrLockUnsupported, "a third startup must not open the store")
			assert.Nil(t, store)
			assert.NoFileExists(t, lockPath, "no startup may publish an unlocked sentinel")
			assertNoLockCandidates(t, dir)
		})
	}
}

// Sequential: mutates package-level linkLockFile hook.
func TestFirstInitLinkUnsupportedRemovedLiveSentinel(t *testing.T) {
	dir := t.TempDir()
	lockPath := filepath.Join(dir, lockFile)
	require.NoError(t, os.WriteFile(lockPath, nil, 0o600))
	running, err := acquireLock(dir)
	require.NoError(t, err)
	defer func() { require.NoError(t, running.Close()) }()

	// Keep the live server's locked inode open after its public name disappears.
	require.NoError(t, os.Remove(lockPath))
	stubUnsupportedLockLinks(t, unix.EPERM)

	stale, staleErr := openStore(t.Context(), dir, false)
	if stale != nil {
		require.NoError(t, stale.Close())
	}
	require.ErrorIs(t, staleErr, ErrLockUnsupported)
	assert.Nil(t, stale)
	assert.NoFileExists(t, lockPath)
	assertNoLockCandidates(t, dir)

	third, thirdErr := openStore(t.Context(), dir, false)
	if third != nil {
		require.NoError(t, third.Close())
	}
	require.ErrorIs(t, thirdErr, ErrLockUnsupported, "a third startup must not open the live server's store")
	assert.Nil(t, third)
	assert.NoFileExists(t, lockPath, "no startup may publish an unlocked replacement sentinel")
	assertNoLockCandidates(t, dir)
}

func TestFirstInitCandidateCleanupIgnoresRemoveFailure(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	temp := filepath.Join(dir, lockFile+".tmp.test")
	candidate, err := createLockFile(temp)
	require.NoError(t, err)

	// A non-empty directory at the temporary name makes os.Remove fail without
	// depending on filesystem permissions or the user running the test.
	require.NoError(t, os.Remove(temp))
	require.NoError(t, os.Mkdir(temp, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(temp, "keep"), nil, 0o600))

	require.NoError(t, cleanupLockCandidate(temp, candidate))
	require.DirExists(t, temp)
}

func TestFirstInitPublishedSentinelSharesCandidateFlock(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	held, created, err := createLockSentinel(dir)
	require.NoError(t, err)
	require.True(t, created)
	defer func() { require.NoError(t, held.Close()) }()

	heldInfo, err := held.Stat()
	require.NoError(t, err)
	publishedInfo, err := os.Stat(filepath.Join(dir, lockFile))
	require.NoError(t, err)
	require.True(t, os.SameFile(heldInfo, publishedInfo), "publication must preserve the locked inode")
	assertNoLockCandidates(t, dir)

	published, err := openLockFile(filepath.Join(dir, lockFile))
	require.NoError(t, err)
	defer func() { require.NoError(t, published.Close()) }()
	err = tryLock(published)
	require.Truef(t, isLockHeld(err), "locking the hard-linked published name returned %v; flock must conflict across opens of the same inode", err)
}

func TestFirstInitIgnoresStrayLockCandidate(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	stray := filepath.Join(dir, lockFile+".tmp.0123456789abcdef")
	require.NoError(t, os.WriteFile(stray, []byte("fake stale candidate"), 0o600))

	store, err := New(t.Context(), dir)
	require.NoError(t, err)
	require.NoError(t, store.Close())

	contents, err := os.ReadFile(stray)
	require.NoError(t, err)
	require.Equal(t, []byte("fake stale candidate"), contents, "later starts must ignore, not delete, stray candidate names")
}

func TestAcquireLockFailsAfterSentinelRemoved(t *testing.T) {
	t.Parallel()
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

func TestNewStaleFirstInitDoesNotRecreateOrOpen(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, dbFile)
	lockPath := filepath.Join(dir, lockFile)
	require.NoError(t, os.WriteFile(dbPath, nil, 0o600))
	require.NoError(t, os.WriteFile(lockPath, nil, 0o600))

	running, err := acquireLock(dir)
	require.NoError(t, err)
	defer func() { require.NoError(t, running.Close()) }()

	require.NoError(t, os.Remove(lockPath))
	store, err := openStore(t.Context(), dir, false)
	if store != nil {
		defer func() { require.NoError(t, store.Close()) }()
	}
	require.ErrorIs(t, err, ErrLockReplaced)
	require.NoFileExists(t, lockPath)
}

func TestNewConcurrentFirstInitSentinelInUse(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	held, created, err := createLockSentinel(dir)
	require.NoError(t, err)
	require.True(t, created)
	defer func() { require.NoError(t, held.Close()) }()

	store, err := openStore(t.Context(), dir, false)
	if store != nil {
		defer func() { require.NoError(t, store.Close()) }()
	}
	require.ErrorIs(t, err, ErrInUse)
}

func TestNewRejectsAfterSentinelRemoved(t *testing.T) {
	t.Parallel()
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
