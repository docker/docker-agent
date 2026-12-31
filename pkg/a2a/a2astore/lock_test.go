package a2astore

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewRejectsStoreInUse(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	s1, err := New(t.Context(), dir)
	require.NoError(t, err)

	_, err = New(t.Context(), dir)
	require.ErrorIs(t, err, ErrInUse)

	require.NoError(t, s1.Close())
	require.FileExists(t, filepath.Join(dir, lockFile), "the lock sentinel must never be deleted")
	s2, err := New(t.Context(), dir)
	require.NoError(t, err, "the lock must be released on Close")
	require.NoError(t, s2.Close())
}

// Sequential: mutates package-level firstInitAfterCandidateLock hook.
func TestFirstInitNeverPublishesUnlockedSentinel(t *testing.T) {
	dir := t.TempDir()
	lockPath := filepath.Join(dir, lockFile)

	type createResult struct {
		lock    *os.File
		created bool
		err     error
	}
	type openResult struct {
		store *Store
		err   error
	}

	entered := make(chan chan struct{}, 2)
	releaseAll := make(chan struct{})
	firstInitAfterCandidateLock = func() {
		release := make(chan struct{})
		entered <- release
		select {
		case <-release:
		case <-releaseAll:
		}
	}
	defer func() {
		firstInitAfterCandidateLock = nil
		close(releaseAll)
	}()

	firstResult := make(chan createResult, 1)
	go func() {
		lock, created, err := createLockSentinel(dir)
		firstResult <- createResult{lock: lock, created: created, err: err}
	}()
	firstRelease := <-entered

	// The candidate may exist under a temporary name, but the public sentinel
	// must not appear until its creator already owns the lock.
	assert.NoFileExists(t, lockPath, "first init published an unlocked lock sentinel")

	secondResult := make(chan openResult, 1)
	go func() {
		store, err := openStore(t.Context(), dir, false)
		secondResult <- openResult{store: store, err: err}
	}()

	// In the lock-then-publish protocol the concurrent starter also reaches the
	// candidate-lock seam. Keep it there until the first starter has published,
	// making its subsequent EEXIST/acquireLock result deterministic. A legacy
	// create-before-lock implementation instead lets it open the store here.
	var secondRelease chan struct{}
	var earlyResult *openResult
	select {
	case secondRelease = <-entered:
		select {
		case result := <-secondResult:
			earlyResult = &result
		default:
		}
	case result := <-secondResult:
		earlyResult = &result
	}

	if earlyResult != nil && earlyResult.err == nil {
		if earlyResult.store != nil {
			require.NoError(t, earlyResult.store.Close())
		}
		close(firstRelease)
		first := <-firstResult
		if first.lock != nil {
			require.NoError(t, first.lock.Close())
		}
		require.FailNow(t, "concurrent starter opened a store from a published-but-unlocked sentinel")
	}

	close(firstRelease)
	first := <-firstResult
	if secondRelease != nil {
		close(secondRelease)
	}
	var second openResult
	if earlyResult != nil {
		second = *earlyResult
	} else {
		second = <-secondResult
	}
	if second.store != nil {
		require.NoError(t, second.store.Close())
	}
	if first.lock != nil {
		defer func() {
			if first.lock != nil {
				require.NoError(t, first.lock.Close())
			}
		}()
	}

	require.NoError(t, first.err)
	require.True(t, first.created)
	require.NotNil(t, first.lock)
	require.Error(t, second.err)
	require.Truef(t, errors.Is(second.err, ErrInUse) || errors.Is(second.err, ErrLockReplaced),
		"concurrent starter returned %v, want ErrInUse or ErrLockReplaced", second.err)
	require.NoFileExists(t, filepath.Join(dir, dbFile), "the losing starter must not create or recover a database")
	require.FileExists(t, lockPath)
	assertNoLockCandidates(t, dir)

	require.NoError(t, first.lock.Close())
	first.lock = nil
	firstInitAfterCandidateLock = nil
	store, err := New(t.Context(), dir)
	require.NoError(t, err)
	require.NoError(t, store.Close())
	assertNoLockCandidates(t, dir)
}

func TestFirstInitExistingLockedSentinelFallsBackToAcquire(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	lockPath := filepath.Join(dir, lockFile)
	require.NoError(t, os.WriteFile(lockPath, nil, 0o600))
	held, err := acquireLock(dir)
	require.NoError(t, err)
	defer func() { require.NoError(t, held.Close()) }()

	candidate, created, err := createLockSentinel(dir)
	require.NoError(t, err)
	require.False(t, created)
	require.Nil(t, candidate)
	assertNoLockCandidates(t, dir)

	store, err := openStore(t.Context(), dir, false)
	if store != nil {
		require.NoError(t, store.Close())
	}
	require.ErrorIs(t, err, ErrInUse)
	assertNoLockCandidates(t, dir)
}

func assertNoLockCandidates(t *testing.T, dir string) {
	t.Helper()
	candidates, err := filepath.Glob(filepath.Join(dir, lockFile+".tmp.*"))
	require.NoError(t, err)
	require.Empty(t, candidates)
}

func TestDiscardLockSentinelWhileHeld(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	held, created, err := createLockSentinel(dir)
	require.NoError(t, err)
	require.True(t, created)
	defer func() { require.NoError(t, held.Close()) }()

	require.NoError(t, discardLockSentinel(dir, held))
	require.NoFileExists(t, filepath.Join(dir, lockFile))
}
