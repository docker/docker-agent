//go:build docker_agent_wasm_small

// The small wasm profile keeps a slim resolver: the browser build has no
// legacy roots or adoption markers to probe, and the state machine in
// paths.go costs about 16 KiB of the wasm size budget.

package paths

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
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
)

func SetCacheDir(dir string)  { cacheDirOverride.set(dir) }
func SetConfigDir(dir string) { configDirOverride.set(dir) }
func SetDataDir(dir string)   { dataDirOverride.set(dir) }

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

func GetCacheDir() string  { return cacheDirOverride.get(xdgCacheDir) }
func GetConfigDir() string { return configDirOverride.get(xdgConfigDir) }
func GetDataDir() string   { return dataDirOverride.get(xdgDataDir) }

func GetHomeDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return home
}

func absEnv(name string) string {
	dir := os.Getenv(name)
	if dir == "" || !filepath.IsAbs(dir) {
		return ""
	}
	return dir
}

func xdgOr(env string, native func() string) string {
	if dir := absEnv(env); dir != "" {
		return filepath.Join(dir, "cagent")
	}
	return native()
}

func xdgConfigDir() string {
	config := xdgOr("XDG_CONFIG_HOME", nativeConfigDir)
	data := xdgDataDir()
	for config == data || strings.HasPrefix(data, config+string(filepath.Separator)) {
		config = filepath.Join(config, "config")
	}
	return config
}

func xdgDataDir() string  { return xdgOr("XDG_DATA_HOME", nativeDataDir) }
func xdgCacheDir() string { return xdgOr("XDG_CACHE_HOME", nativeCacheDir) }

func nativeConfigDir() string {
	switch runtime.GOOS {
	case "darwin":
		return nativeDir(".cagent-config", "Library", "Application Support", "cagent", "config")
	case "windows":
		return windowsNative("APPDATA", ".cagent-config", "AppData", "Roaming", "cagent")
	default:
		return nativeDir(".cagent-config", ".config", "cagent")
	}
}

func nativeDataDir() string {
	switch runtime.GOOS {
	case "darwin":
		return nativeDir(".cagent", "Library", "Application Support", "cagent", "data")
	case "windows":
		return windowsNative("LOCALAPPDATA", ".cagent", "AppData", "Local", "cagent")
	default:
		return nativeDir(".cagent", ".local", "share", "cagent")
	}
}

func nativeCacheDir() string {
	switch runtime.GOOS {
	case "darwin":
		return nativeDir(".cagent-cache", "Library", "Caches", "cagent")
	case "windows":
		return windowsNative("LOCALAPPDATA", ".cagent-cache", "AppData", "Local", "cagent")
	default:
		return nativeDir(".cagent-cache", ".cache", "cagent")
	}
}

func windowsNative(envName, tempFallback string, fallbackParts ...string) string {
	if dir := absEnv(envName); dir != "" {
		return filepath.Join(dir, "cagent")
	}
	return nativeDir(tempFallback, fallbackParts...)
}

func nativeDir(tempFallback string, parts ...string) string {
	home := GetHomeDir()
	if home == "" {
		return filepath.Join(os.TempDir(), tempFallback)
	}
	return filepath.Join(append([]string{home}, parts...)...)
}
