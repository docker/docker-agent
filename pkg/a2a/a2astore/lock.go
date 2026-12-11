package a2astore

import (
	"errors"
	"fmt"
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
// lifetime and intentionally never deleted: deleting it would let two servers
// lock different inodes for the same logical store and both run recovery.
// Startup recovery fails every working task, which is only safe when no other
// server can be running them.
const lockFile = "a2a.lock"

const lockAcquireAttempts = 3

func createLockSentinel(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(dir, lockFile), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	return f.Close()
}

func acquireLock(dir string) (*os.File, error) {
	path := filepath.Join(dir, lockFile)
	for range lockAcquireAttempts {
		f, err := os.OpenFile(path, os.O_RDWR, 0o600)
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
