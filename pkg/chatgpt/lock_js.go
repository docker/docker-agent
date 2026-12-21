//go:build js && wasm

package chatgpt

// Under js/wasm, Node's fs module exposes no flock/LockFileEx primitive and
// browser builds have no host filesystem. Enforcing allowDefaultHostStore=false
// isolates js/wasm from the host's shared <config-dir>/chatgpt-auth.json so
// Node-hosted WASM can never race with native processes; isolated test paths
// (via SetCredentialsPathForTests) still exercise in-process storeMu, atomic
// writes, and CAS checks with a no-op OS lock.
const (
	defaultFileLockMode   = storeFileLockSingleProcessNoop
	allowDefaultHostStore = false
)

func tryAcquireFileLock(string) (func(), error) {
	return func() {}, nil
}

func isLockUnavailable(error) bool {
	return false
}
