package a2astore

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/windows"
)

const maxLockRange = ^uint32(0)

func createLockFile(path string) (*os.File, error) {
	return openLockFileWithDisposition(path, windows.CREATE_NEW, true)
}

func openLockFile(path string) (*os.File, error) {
	return openLockFileWithDisposition(path, windows.OPEN_EXISTING, false)
}

// adoptLockHandle swaps the delete-shared candidate for a lifetime handle that
// denies delete and rename operations. LockFileEx locks conflict across handles,
// even in one process, so the candidate must be closed before the new handle is
// locked. The brief unlocked interval is safe here: openStore calls this only
// after the first-init post-lock check found no DB and before creating one. A
// racer that wins can therefore only become the initializer, giving us ErrInUse;
// it cannot run recovery over an existing DB. Opening the deny-delete handle
// before releasing the candidate also prevents deletion during the handoff.
func adoptLockHandle(path string, candidate *os.File) (*os.File, error) {
	lifetime, err := openLockFile(path)
	if err != nil {
		closeErr := candidate.Close()
		switch {
		case isLockHeld(err):
			err = fmt.Errorf("%w: %s", ErrInUse, filepath.Dir(path))
		case os.IsNotExist(err):
			err = fmt.Errorf("%w: %s", ErrLockReplaced, filepath.Dir(path))
		default:
			err = fmt.Errorf("reopen a2a store lock sentinel: %w", err)
		}
		return nil, errors.Join(err, closeErr)
	}

	candidateInfo, candidateStatErr := candidate.Stat()
	lifetimeInfo, lifetimeStatErr := lifetime.Stat()
	if candidateStatErr != nil || lifetimeStatErr != nil || !os.SameFile(candidateInfo, lifetimeInfo) {
		closeErr := errors.Join(candidate.Close(), lifetime.Close())
		if statErr := errors.Join(candidateStatErr, lifetimeStatErr); statErr != nil {
			return nil, errors.Join(fmt.Errorf("inspect adopted a2a store lock sentinel: %w", statErr), closeErr)
		}
		return nil, errors.Join(fmt.Errorf("%w: %s", ErrLockReplaced, filepath.Dir(path)), closeErr)
	}

	if err := candidate.Close(); err != nil {
		_ = lifetime.Close()
		return nil, fmt.Errorf("release a2a lock candidate: %w", err)
	}
	if err := tryLock(lifetime); err != nil {
		_ = lifetime.Close()
		if isLockHeld(err) {
			return nil, fmt.Errorf("%w: %s", ErrInUse, filepath.Dir(path))
		}
		return nil, fmt.Errorf("lock a2a store: %w", err)
	}
	return lifetime, nil
}

func isLockLinkUnsupported(err error) bool {
	return errors.Is(err, windows.ERROR_NOT_SUPPORTED) ||
		errors.Is(err, windows.ERROR_INVALID_FUNCTION) ||
		errors.Is(err, windows.ERROR_NOT_SAME_DEVICE)
}

func openLockFileWithDisposition(path string, disposition uint32, candidate bool) (*os.File, error) {
	fixed, err := fixLongPath(path)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	pathp, err := windows.UTF16PtrFromString(fixed)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	share := uint32(windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE)
	if candidate {
		// Only transient candidates permit unlinking their temporary name (or
		// discarding a stale first-init sentinel). Lifetime handles omit
		// FILE_SHARE_DELETE, matching os.OpenFile and denying rename as well.
		share |= windows.FILE_SHARE_DELETE
	}
	h, err := windows.CreateFile(
		pathp,
		windows.GENERIC_READ|windows.GENERIC_WRITE,
		share,
		nil,
		disposition,
		windows.FILE_ATTRIBUTE_NORMAL,
		0,
	)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	f := os.NewFile(uintptr(h), path)
	if f == nil {
		_ = windows.CloseHandle(h)
		return nil, &os.PathError{Op: "open", Path: path, Err: windows.ERROR_INVALID_HANDLE}
	}
	return f, nil
}

// fixLongPath applies the same extended-length path handling as os.OpenFile,
// which direct CreateFile calls bypass.
func fixLongPath(path string) (string, error) {
	if path == "" {
		return "", syscall.ENOENT
	}
	if isExtendedOrDevicePath(path) {
		return path, nil
	}
	abs, err := windows.FullPath(path)
	if err != nil {
		return "", err
	}
	if isExtendedOrDevicePath(abs) {
		return abs, nil
	}
	if len(abs) >= 2 && os.IsPathSeparator(abs[0]) && os.IsPathSeparator(abs[1]) {
		return `\\?\UNC` + abs[1:], nil
	}
	return `\\?\` + abs, nil
}

func isExtendedOrDevicePath(path string) bool {
	if len(path) < 4 {
		return false
	}
	if path[:4] == `\??\` {
		return true
	}
	return os.IsPathSeparator(path[0]) && os.IsPathSeparator(path[1]) &&
		(path[2] == '?' || path[2] == '.') && os.IsPathSeparator(path[3])
}

func tryLock(f *os.File) error {
	var ol windows.Overlapped
	return windows.LockFileEx(windows.Handle(f.Fd()),
		windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY,
		0, maxLockRange, maxLockRange, &ol)
}

func isLockHeld(err error) bool {
	return errors.Is(err, windows.ERROR_LOCK_VIOLATION) || errors.Is(err, windows.ERROR_SHARING_VIOLATION)
}
