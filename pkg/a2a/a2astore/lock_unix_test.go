//go:build !windows

package a2astore

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestLockLinkUnsupported(t *testing.T) {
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
			require.Equal(t, tt.want, isLockLinkUnsupported(tt.err))
		})
	}
}

func TestFirstInitFallbackRejectsStaleDB(t *testing.T) {
	dir := t.TempDir()
	lockPath := filepath.Join(dir, lockFile)
	require.NoError(t, os.WriteFile(filepath.Join(dir, dbFile), nil, 0o600))

	held, created, err := createLockSentinelFallback(dir, lockPath)
	if held != nil {
		defer func() { require.NoError(t, held.Close()) }()
	}
	require.ErrorIs(t, err, ErrLockReplaced)
	require.Nil(t, held)
	require.False(t, created)
	require.NoFileExists(t, lockPath)
	assertNoLockCandidates(t, dir)
}

func TestFirstInitFallbackPublishesAndHoldsLock(t *testing.T) {
	dir := t.TempDir()
	lockPath := filepath.Join(dir, lockFile)

	held, created, err := createLockSentinelFallback(dir, lockPath)
	require.NoError(t, err)
	require.True(t, created)
	require.NotNil(t, held)
	defer func() { require.NoError(t, held.Close()) }()

	heldInfo, err := held.Stat()
	require.NoError(t, err)
	publishedInfo, err := os.Stat(lockPath)
	require.NoError(t, err)
	require.True(t, os.SameFile(heldInfo, publishedInfo))

	published, err := openLockFile(lockPath)
	require.NoError(t, err)
	defer func() { require.NoError(t, published.Close()) }()
	err = tryLock(published)
	require.Truef(t, isLockHeld(err), "locking the fallback sentinel returned %v; the creator must retain its lock", err)

	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Equal(t, lockFile, entries[0].Name())
	assertNoLockCandidates(t, dir)
}

func TestFirstInitCandidateCleanupIgnoresRemoveFailure(t *testing.T) {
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
