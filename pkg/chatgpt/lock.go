package chatgpt

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

const (
	storeFileLockTimeout       = 5 * time.Second
	storeFileLockRetryInterval = 10 * time.Millisecond
)

type storeFileLockMode uint8

const (
	// storeFileLockOS uses an OS-enforced cross-process lock (flock on Unix,
	// LockFileEx on Windows).
	storeFileLockOS storeFileLockMode = iota
	// storeFileLockSingleProcessNoop is used on js/wasm, matching the rest of
	// the repository (keyringstore, userconfig, cache, memory/database, plan):
	// the browser runtime is single-process without a host filesystem, and
	// Node's fs module exposes no flock/LockFileEx syscall. In-process storeMu
	// serialization, atomic writes, and CAS checks remain active.
	storeFileLockSingleProcessNoop
	// storeFileLockUnsupported fails closed on multi-process or unknown
	// targets without an OS file-locking implementation (e.g. wasip1, plan9).
	storeFileLockUnsupported
)

// activeFileLockMode is the runtime lock mode; tests may override it via
// setFileLockModeForTests to verify unsupported-platform fail-closed paths.
var activeFileLockMode = defaultFileLockMode

// errUnsupportedFileLock is returned on targets without a cross-process OS
// file-locking primitive so shared credential store mutations fail closed
// rather than running without cross-process serialization.
var errUnsupportedFileLock = errors.New("cross-process credential file locking is unsupported on this platform")

// Test seam (nil in production) invoked when acquireStoreFileLock observes
// lock contention so tests can deterministically synchronize on a blocked wait.
var onFileLockContended func()

// acquireStoreFileLock takes an exclusive cross-process lock on
// <credentialsPath>.lock so local file operations (save after refresh, login
// commit, and sign-out unlink) are serialized across concurrent docker-agent
// processes without ever holding the file lock across network I/O.
func acquireStoreFileLock(ctx context.Context, credentialsFilePath string) (release func(), err error) {
	if activeFileLockMode == storeFileLockUnsupported {
		return nil, errUnsupportedFileLock
	}
	var done <-chan struct{}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		done = ctx.Done()
	}
	if activeFileLockMode == storeFileLockSingleProcessNoop {
		return func() {}, nil
	}
	lockPath := credentialsFilePath + ".lock"
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o700); err != nil {
		return nil, fmt.Errorf("create config directory: %w", err)
	}

	deadline := time.Now().Add(storeFileLockTimeout)
	for {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		release, err := tryAcquireFileLock(lockPath)
		if err == nil {
			return release, nil
		}
		if !isLockUnavailable(err) {
			return nil, fmt.Errorf("lock credentials file %s: %w", lockPath, err)
		}
		if onFileLockContended != nil {
			onFileLockContended()
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("timed out waiting for credentials lock %s: %w", lockPath, err)
		}
		timer := time.NewTimer(storeFileLockRetryInterval)
		select {
		case <-done:
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}
