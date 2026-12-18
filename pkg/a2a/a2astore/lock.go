package a2astore

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
)

// ErrInUse reports that another process holds the store.
var ErrInUse = errors.New("a2a store is in use by another server")

// ErrLockReplaced reports that the persistent store lock sentinel is missing
// or no longer identifies the locked file.
var ErrLockReplaced = errors.New("a2a store lock sentinel was removed or replaced while locking; another server may still be running")

// lockFile is the persistent sentinel file, inside the store directory, that
// serializes store recovery across processes. It is held for the store's
// lifetime and never deleted after the store opens: deleting it would let two
// servers lock different inodes for the same logical store and both run recovery.
// Startup recovery fails every working task, which is only safe when no other
// server can be running them.
//
// Hard-link publication eliminates the published-but-unlocked window during
// first initialization. Replacement before open is still undetectable. The
// documented fallback for filesystems without hard-link support retains a
// narrow create-before-lock window instead of pretending publication is atomic.
const lockFile = "a2a.lock"

const (
	lockAcquireAttempts   = 3
	lockCandidateAttempts = 10
)

// firstInitAfterCandidateLock is a deterministic test seam. Production leaves
// it nil; tests use it to pause after locking the private candidate and before
// publishing its inode as lockFile.
var firstInitAfterCandidateLock func()

func createLockSentinel(dir string) (*os.File, bool, error) {
	path := filepath.Join(dir, lockFile)
	temp, candidate, err := createLockCandidate(dir)
	if err != nil {
		return nil, false, err
	}
	if err := tryLock(candidate); err != nil {
		cleanupErr := cleanupLockCandidate(temp, candidate)
		if isLockHeld(err) {
			return nil, false, errors.Join(fmt.Errorf("%w: %s", ErrInUse, dir), cleanupErr)
		}
		return nil, false, errors.Join(fmt.Errorf("lock a2a store: %w", err), cleanupErr)
	}

	if firstInitAfterCandidateLock != nil {
		firstInitAfterCandidateLock()
	}

	// A database appearing after New's preflight means the old sentinel could
	// have belonged to a live server. Do not publish a replacement for it.
	dbExists, err := storeDBExists(filepath.Join(dir, dbFile))
	if err != nil {
		return nil, false, errors.Join(fmt.Errorf("failed to inspect a2a store: %w", err), cleanupLockCandidate(temp, candidate))
	}
	if dbExists {
		return nil, false, errors.Join(fmt.Errorf("%w: %s", ErrLockReplaced, dir), cleanupLockCandidate(temp, candidate))
	}

	// A hard link publishes the very inode whose open file description is
	// already locked, and unlike rename it cannot clobber another starter's
	// sentinel. Only the creator removes its own temporary name: later starts
	// ignore stray lockFile.tmp.* names, since one may belong to a live starter.
	// Temp-removal failure is non-fatal, bounded litter; it must not cause the
	// published sentinel to be discarded.
	err = os.Link(temp, path)
	if errors.Is(err, os.ErrExist) {
		return nil, false, cleanupLockCandidate(temp, candidate)
	}
	if err != nil {
		if !isLockLinkUnsupported(err) {
			return nil, false, errors.Join(fmt.Errorf("publish a2a store lock sentinel: %w", err), cleanupLockCandidate(temp, candidate))
		}
		linkErr := err
		if err := cleanupLockCandidate(temp, candidate); err != nil {
			return nil, false, fmt.Errorf("clean up unlinked lock candidate: %w", err)
		}
		slog.Debug("Hard-linking A2A lock sentinel failed; using create-and-lock fallback", "dir", dir, "error", linkErr)
		return createLockSentinelFallback(dir, path)
	}

	// The lock remains on the inode now reachable as lockFile. On Windows the
	// candidate permits delete sharing so this temporary name can be unlinked;
	// openStore adopts a deny-delete lifetime handle before creating the DB.
	removeLockCandidate(temp)
	return candidate, true, nil
}

// createLockCandidate returns an exclusively created, same-directory temporary
// file. The random suffix avoids both collisions and predictable temp names.
func createLockCandidate(dir string) (string, *os.File, error) {
	for range lockCandidateAttempts {
		var suffix [16]byte
		if _, err := rand.Read(suffix[:]); err != nil {
			return "", nil, fmt.Errorf("generate lock candidate name: %w", err)
		}
		path := filepath.Join(dir, lockFile+".tmp."+hex.EncodeToString(suffix[:]))
		candidate, err := createLockFile(path)
		if errors.Is(err, os.ErrExist) {
			continue
		}
		if err != nil {
			return "", nil, err
		}
		return path, candidate, nil
	}
	return "", nil, fmt.Errorf("create unique a2a lock candidate: %w", os.ErrExist)
}

// removeLockCandidate makes a best-effort attempt to unlink a temporary name.
// Failure leaves accepted litter that later starts ignore, so it is not fatal.
func removeLockCandidate(path string) {
	if err := os.Remove(path); err != nil {
		slog.Warn("Failed to remove temporary A2A lock candidate; leaving ignored litter", "dir", filepath.Dir(path))
	}
}

func cleanupLockCandidate(path string, candidate *os.File) error {
	removeLockCandidate(path)
	return candidate.Close()
}

// createLockSentinelFallback is used only when the filesystem cannot hard-link
// the locked candidate. Creating the final name before locking it necessarily
// reopens a small race in which another starter can lock it first; the under-
// lock DB check here and openStore's post-lock check are therefore essential.
func createLockSentinelFallback(dir, path string) (*os.File, bool, error) {
	candidate, err := createLockFile(path)
	if errors.Is(err, os.ErrExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if err := tryLock(candidate); err != nil {
		_ = candidate.Close()
		if isLockHeld(err) {
			return nil, false, fmt.Errorf("%w: %s", ErrInUse, dir)
		}
		return nil, false, fmt.Errorf("lock a2a store: %w", err)
	}

	dbExists, err := storeDBExists(filepath.Join(dir, dbFile))
	if err != nil {
		_ = candidate.Close()
		return nil, false, fmt.Errorf("failed to inspect a2a store: %w", err)
	}
	if dbExists {
		err = discardLockSentinel(dir, candidate)
		closeErr := candidate.Close()
		return nil, false, errors.Join(fmt.Errorf("%w: %s", ErrLockReplaced, dir), err, closeErr)
	}
	return candidate, true, nil
}

// discardLockSentinel removes path only if it still identifies the held
// candidate. First-init callers do this before adopting a deny-delete lifetime
// handle on Windows, while deletion is still permitted and the lock is held.
func discardLockSentinel(dir string, held *os.File) error {
	path := filepath.Join(dir, lockFile)
	heldInfo, err := held.Stat()
	if err != nil {
		return err
	}
	pathInfo, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !os.SameFile(heldInfo, pathInfo) {
		return nil
	}
	return os.Remove(path)
}

func acquireLock(dir string) (*os.File, error) {
	path := filepath.Join(dir, lockFile)
	for range lockAcquireAttempts {
		f, err := openLockFile(path)
		if err != nil {
			if os.IsNotExist(err) {
				return nil, fmt.Errorf("%w: %s", ErrLockReplaced, dir)
			}
			return nil, err
		}
		if err := tryLock(f); err != nil {
			_ = f.Close()
			if isLockHeld(err) {
				return nil, fmt.Errorf("%w: %s", ErrInUse, dir)
			}
			return nil, fmt.Errorf("lock a2a store: %w", err)
		}

		lockedInfo, lockedStatErr := f.Stat()
		pathInfo, pathStatErr := os.Stat(path)
		if lockedStatErr == nil && pathStatErr == nil && os.SameFile(lockedInfo, pathInfo) {
			return f, nil
		}
		_ = f.Close()
	}
	return nil, fmt.Errorf("%w: %s", ErrLockReplaced, dir)
}
