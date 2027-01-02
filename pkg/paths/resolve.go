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

// --- legacy default locations ---
//
// The roots still target the directories earlier versions used; [EnsureRoots]
// and its markers only become active once the target moves to the
// XDG/OS-native locations.

// legacyDefaultConfigDir returns the directory earlier versions used for the
// config root.
func legacyDefaultConfigDir() string {
	if home := GetHomeDir(); home != "" {
		return filepath.Join(home, ".config", "cagent")
	}
	return filepath.Join(os.TempDir(), ".cagent-config")
}

// legacyDefaultDataDir returns the directory earlier versions used for the
// data root.
func legacyDefaultDataDir() string {
	if home := GetHomeDir(); home != "" {
		return filepath.Join(home, ".cagent")
	}
	return filepath.Join(os.TempDir(), ".cagent")
}

// legacyCacheDir mirrors os.UserCacheDir, which earlier versions used: it
// honoured XDG_CACHE_HOME everywhere but macOS and Windows. On Windows it
// only reads LOCALAPPDATA and falls back to the temp directory when it is
// unset, never to a profile-derived AppData path.
func legacyCacheDir() string {
	switch currentOS {
	case "windows":
		if dir := absEnv("LOCALAPPDATA"); dir != "" {
			return filepath.Join(dir, "cagent")
		}
		return filepath.Join(os.TempDir(), ".cagent-cache")
	case "darwin":
		return nativeDir(".cagent-cache", "Library", "Caches", "cagent")
	default:
		return xdgCacheDir()
	}
}

func xdgOr(env string, native func() string) string {
	dir := absEnv(env)
	if dir == "" {
		return native()
	}
	return filepath.Join(dir, "cagent")
}

func configContainsData(config, data string) bool {
	return pathContains(config, data)
}

// existingPrefix splits a path into its deepest existing ancestor and the
// remaining tail. The ancestor is compared by file identity (os.SameFile), so
// symlink and hard-link aliases match without resolving the whole path.
type existingPrefix struct {
	info os.FileInfo
	path string
	tail string
}

func (p existingPrefix) full() string {
	if p.tail == "" {
		return p.path
	}
	return filepath.Join(p.path, p.tail)
}

func deepestExisting(p string) existingPrefix {
	p = filepath.Clean(p)
	var tail []string
	for {
		if info, err := os.Stat(p); err == nil {
			t := filepath.Join(tail...)
			if t == "." {
				t = ""
			}
			return existingPrefix{info: info, path: p, tail: t}
		}
		parent := filepath.Dir(p)
		if parent == p {
			return existingPrefix{path: p}
		}
		tail = append([]string{filepath.Base(p)}, tail...)
		p = parent
	}
}

func pathContains(parent, child string) bool {
	pp, cp := deepestExisting(parent), deepestExisting(child)
	if pp.info == nil || cp.info == nil {
		return lexicalContains(pathKey(pp.full()), pathKey(cp.full()))
	}
	if os.SameFile(pp.info, cp.info) {
		return lexicalContains(tailKey(pp.tail), tailKey(cp.tail))
	}
	// The parent itself must exist to contain a different existing child
	// anchor, and the child anchor must sit below the parent once both are
	// resolved.
	return pp.tail == "" && anchorWithin(pp.path, cp.path)
}

// anchorWithin reports whether the existing directory childAnchor resolves
// to a directory at or below the existing directory parent. Symlinks along
// either spelling are resolved first, so an alias placed outside the tree
// that points below the parent still counts as contained.
func anchorWithin(parent, childAnchor string) bool {
	resolvedParent, err := filepath.EvalSymlinks(parent)
	if err != nil {
		return false
	}
	resolvedChild, err := filepath.EvalSymlinks(childAnchor)
	if err != nil {
		return false
	}
	return lexicalContains(pathKey(resolvedParent), pathKey(resolvedChild))
}

func tailKey(tail string) string {
	if tail == "" {
		return "."
	}
	return pathKey(tail)
}

func lexicalContains(parent, child string) bool {
	rel, err := filepath.Rel(parent, child)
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
