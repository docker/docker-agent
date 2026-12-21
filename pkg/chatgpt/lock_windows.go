//go:build windows

package chatgpt

import (
	"errors"
	"os"

	"golang.org/x/sys/windows"
)

const (
	defaultFileLockMode   = storeFileLockOS
	allowDefaultHostStore = true
	maxLockRange          = ^uint32(0)
)

func tryAcquireFileLock(lockPath string) (release func(), err error) {
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	var ol windows.Overlapped
	if err := windows.LockFileEx(
		windows.Handle(f.Fd()),
		windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY,
		0,
		maxLockRange,
		maxLockRange,
		&ol,
	); err != nil {
		_ = f.Close()
		return nil, err
	}
	return func() {
		var unlockOL windows.Overlapped
		_ = windows.UnlockFileEx(windows.Handle(f.Fd()), 0, maxLockRange, maxLockRange, &unlockOL)
		_ = f.Close()
	}, nil
}

func isLockUnavailable(err error) bool {
	return errors.Is(err, windows.ERROR_LOCK_VIOLATION) || errors.Is(err, windows.ERROR_SHARING_VIOLATION)
}
