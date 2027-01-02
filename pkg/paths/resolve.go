package paths

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// currentOS is a test seam for the per-platform defaults.
var currentOS = runtime.GOOS

// GetHomeDir returns the user's home directory.
//
// Returns an empty string if the home directory cannot be determined.
func GetHomeDir() string {
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Clean(homeDir)
}

// --- XDG / OS-native default resolution ---

// absEnv returns the XDG-style base directory only when it is absolute, as
// required by the XDG Base Directory Specification. Relative values are
// ignored so state never lands in the process working directory.
func absEnv(name string) string {
	if name == "" {
		return ""
	}
	dir := os.Getenv(name)
	if dir == "" || !filepath.IsAbs(dir) {
		return ""
	}
	return dir
}

func xdgConfigDir() string {
	config := xdgOr("XDG_CONFIG_HOME", nativeConfigDir)
	data := xdgDataDir()
	for configContainsData(config, data) {
		config = filepath.Join(config, "config")
	}
	return config
}

func xdgDataDir() string  { return xdgOr("XDG_DATA_HOME", nativeDataDir) }
func xdgCacheDir() string { return xdgOr("XDG_CACHE_HOME", nativeCacheDir) }

func xdgOr(env string, native func() string) string {
	dir := absEnv(env)
	if dir == "" {
		return native()
	}
	return filepath.Join(dir, "cagent")
}

func configContainsData(config, data string) bool {
	return samePath(config, data) || pathContains(config, data)
}

func caseInsensitivePaths() bool {
	return currentOS == "darwin" || currentOS == "windows"
}

func samePath(a, b string) bool {
	resolvedA, resolvedB := resolvePathForComparison(a), resolvePathForComparison(b)
	if resolvedA == resolvedB {
		return true
	}
	return caseInsensitivePaths() && strings.EqualFold(resolvedA, resolvedB)
}

func resolvePathForComparison(path string) string {
	path = filepath.Clean(path)
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return resolved
	}
	prefix := path
	var tail []string
	for {
		parent := filepath.Dir(prefix)
		if parent == prefix {
			return path
		}
		tail = append([]string{filepath.Base(prefix)}, tail...)
		prefix = parent
		if resolved, err := filepath.EvalSymlinks(prefix); err == nil {
			return filepath.Join(append([]string{resolved}, tail...)...)
		}
	}
}

func pathContains(parent, child string) bool {
	resolvedParent, resolvedChild := resolvePathForComparison(parent), resolvePathForComparison(child)
	if caseInsensitivePaths() {
		resolvedParent, resolvedChild = strings.ToLower(resolvedParent), strings.ToLower(resolvedChild)
	}
	rel, err := filepath.Rel(resolvedParent, resolvedChild)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

func nativeConfigDir() string {
	switch currentOS {
	case "darwin":
		return nativeDir(".cagent-config", "Library", "Application Support", "cagent", "config")
	case "windows":
		return windowsNative("APPDATA", ".cagent-config", "AppData", "Roaming", "cagent")
	default:
		return nativeDir(".cagent-config", ".config", "cagent")
	}
}

func nativeDataDir() string {
	switch currentOS {
	case "darwin":
		return nativeDir(".cagent", "Library", "Application Support", "cagent", "data")
	case "windows":
		return windowsNative("LOCALAPPDATA", ".cagent", "AppData", "Local", "cagent")
	default:
		return nativeDir(".cagent", ".local", "share", "cagent")
	}
}

func nativeCacheDir() string {
	switch currentOS {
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
