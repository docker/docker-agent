//go:build !unix && !windows && !(js && wasm)

package chatgpt

// Multi-process or unknown targets without an OS file-locking implementation
// (e.g. wasip1, plan9) fail closed rather than silently bypassing
// cross-process exclusion or colliding with native flock/LockFileEx files.
const (
	defaultFileLockMode   = storeFileLockUnsupported
	allowDefaultHostStore = true
)

func tryAcquireFileLock(string) (func(), error) {
	return nil, errUnsupportedFileLock
}

func isLockUnavailable(error) bool {
	return false
}
