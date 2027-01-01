//go:build docker_agent_wasm_small

// The small wasm profile keeps a slim resolver: the browser build has no
// legacy roots or adoption markers to probe, and the state machine in
// paths.go costs about 16 KiB of the wasm size budget.

package paths

import (
	"path/filepath"
	"sync/atomic"
)

type override struct{ p atomic.Pointer[string] }

func (o *override) set(dir string) {
	if dir == "" {
		o.p.Store(nil)
		return
	}
	o.p.Store(&dir)
}

func (o *override) get(def func() string) string {
	if p := o.p.Load(); p != nil {
		return filepath.Clean(*p)
	}
	return def()
}

var (
	cacheDirOverride  override
	configDirOverride override
	dataDirOverride   override
	readOnly          atomic.Bool
)

func SetCacheDir(dir string)  { cacheDirOverride.set(dir) }
func SetConfigDir(dir string) { configDirOverride.set(dir) }
func SetDataDir(dir string)   { dataDirOverride.set(dir) }

// SetReadOnly switches the state roots to read-only (or back to writable).
func SetReadOnly(v bool) { readOnly.Store(v) }

// ReadOnly reports whether [SetReadOnly] put the state roots in read-only mode.
func ReadOnly() bool { return readOnly.Load() }

func SetRoot(root string) {
	if root == "" {
		SetDataDir("")
		SetConfigDir("")
		SetCacheDir("")
		return
	}
	SetDataDir(filepath.Join(root, "data"))
	SetConfigDir(filepath.Join(root, "config"))
	SetCacheDir(filepath.Join(root, "cache"))
}

// EnsureRoots is a no-op in the small profile: it never adopts roots or
// writes markers.
func EnsureRoots() ([]string, error) { return nil, nil }

// ResetRootsForTesting is a no-op in the small profile.
func ResetRootsForTesting() {}

// The roots target the legacy default directories; the switch to the
// XDG/OS-native locations lands with the CLI wiring.
var (
	cacheTarget  = legacyCacheDir
	configTarget = legacyDefaultConfigDir
	dataTarget   = legacyDefaultDataDir
)

func GetCacheDir() string  { return cacheDirOverride.get(cacheTarget) }
func GetConfigDir() string { return configDirOverride.get(configTarget) }
func GetDataDir() string   { return dataDirOverride.get(dataTarget) }
