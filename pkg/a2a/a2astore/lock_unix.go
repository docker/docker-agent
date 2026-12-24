//go:build !windows

package a2astore

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

func createLockFile(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
}

func openLockFile(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDWR, 0o600)
}

// adoptLockHandle keeps the candidate fd: flock has no share-mode concept and
// remains associated with the same open file description after hard-linking.
// Reopening would introduce an unnecessary unlocked window on Unix.
func adoptLockHandle(_ string, candidate *os.File) (*os.File, error) {
	return candidate, nil
}

func isLockLinkUnsupported(err error) bool {
	return errors.Is(err, unix.EPERM) || errors.Is(err, unix.EXDEV) ||
		errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.ENOTSUP) ||
		errors.Is(err, unix.EOPNOTSUPP)
}

// flock locks are per open file description, so a second open in the same
// process conflicts too.
func tryLock(f *os.File) error {
	return unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
}

func isLockHeld(err error) bool {
	return errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN)
}
