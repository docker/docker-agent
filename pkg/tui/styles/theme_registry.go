package styles

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/goccy/go-yaml"

	"github.com/docker/docker-agent/pkg/paths"
	"github.com/docker/docker-agent/pkg/userconfig"
)

// themeCacheEntry holds a cached theme with metadata for invalidation.
type themeCacheEntry struct {
	theme   *Theme
	modTime time.Time // For user themes: file modTime; for built-in: zero value
	path    string    // For user themes: file path; for built-in: empty
}

// themeRegistry holds the mutable theme state: embedder-registered theme
// sources and the lazy caches derived from them. The package-level theme API
// is backed by a single process-wide defaultRegistry, but tests can construct
// isolated instances with newThemeRegistry to exercise registration and
// loading in parallel without racing on shared globals.
type themeRegistry struct {
	cacheMu sync.RWMutex
	cache   map[string]*themeCacheEntry
	// generation changes whenever cached entries are invalidated, so in-flight
	// loads can avoid repopulating stale data after registration.
	generation uint64

	// builtinRefs caches the list of built-in theme refs (they never change at
	// runtime); builtinRefsOK guards its lazy population.
	refsMu        sync.Mutex
	builtinRefs   []string
	builtinRefsOK bool

	// extraFSes holds additional theme sources contributed by embedders via
	// RegisterBuiltinThemes. They are consulted alongside the bundled themes.
	extraMu   sync.RWMutex
	extraFSes []fs.FS
}

// newThemeRegistry returns an empty registry with an initialized theme cache.
func newThemeRegistry() *themeRegistry {
	return &themeRegistry{cache: make(map[string]*themeCacheEntry)}
}

// defaultRegistry backs the package-level theme API. It is an atomic pointer so
// tests can swap in an isolated registry without racing package-level callers
// that read it through the exported wrapper functions.
var defaultRegistry = func() *atomic.Pointer[themeRegistry] {
	p := &atomic.Pointer[themeRegistry]{}
	p.Store(newThemeRegistry())
	return p
}()

// RegisterBuiltinThemes adds an additional source of built-in themes from fsys.
// It must contain theme files at "themes/<ref>.yaml" (or .yml) — the same layout
// and partial-override-onto-default semantics as cagent's bundled themes — so an
// embedder typically passes an embed.FS declared with //go:embed themes/*.yaml.
//
// Registered themes are treated exactly like cagent's own built-ins: they appear
// in ListThemeRefs and the theme picker, resolve via LoadTheme/ApplyThemeRef, and
// can be persisted as the user's selection. Registered sources take precedence
// over the bundled themes, so a registered ref overrides the bundled theme of the
// same name — including masking "default" with the embedder's own. Precedence is
// last-wins: when more than one registered source provides the same ref, a later
// RegisterBuiltinThemes call overrides an earlier one. An override is still merged
// onto cagent's pristine DefaultTheme() base, so a registered theme only needs to
// specify the fields it changes; DefaultTheme() itself stays the bundled merge
// base, and each name is listed once.
//
// Call this at startup, before applying any persisted theme, so that a persisted
// selection naming a registered theme resolves.
func RegisterBuiltinThemes(fsys fs.FS) error {
	return defaultRegistry.Load().RegisterBuiltinThemes(fsys)
}

func (r *themeRegistry) RegisterBuiltinThemes(fsys fs.FS) error {
	if fsys == nil {
		return errors.New("register built-in themes: nil fs")
	}
	// Surface an unreadable source eagerly rather than at picker time.
	if _, err := fs.ReadDir(fsys, "themes"); err != nil {
		return fmt.Errorf("register built-in themes: %w", err)
	}

	r.extraMu.Lock()
	r.extraFSes = append(r.extraFSes, fsys)
	r.extraMu.Unlock()

	// Newly registered themes must appear in subsequent listings.
	r.refsMu.Lock()
	r.builtinRefsOK = false
	r.refsMu.Unlock()

	// Drop any theme already resolved under a ref this source overrides (a bundled
	// built-in, or "default"), so the registered override/mask wins even when it
	// was loaded before registration — built-in cache entries are otherwise treated
	// as permanently valid. DefaultTheme()'s own cache is separate and untouched, so
	// it stays the pristine merge base.
	r.InvalidateThemeCache("")

	return nil
}

// registeredThemeFSes returns a snapshot of the embedder-contributed theme
// sources.
func (r *themeRegistry) registeredThemeFSes() []fs.FS {
	r.extraMu.RLock()
	defer r.extraMu.RUnlock()
	return slices.Clone(r.extraFSes)
}

// readThemeRefsFromFS lists the theme refs (file basenames without extension)
// under the "themes" directory of fsys.
func readThemeRefsFromFS(fsys fs.FS) ([]string, error) {
	entries, err := fs.ReadDir(fsys, "themes")
	if err != nil {
		return nil, err
	}
	return themeRefs(entries), nil
}

func themeRefs(entries []fs.DirEntry) []string {
	var refs []string
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if before, ok := strings.CutSuffix(name, ".yaml"); ok {
			refs = append(refs, before)
		} else if before, ok := strings.CutSuffix(name, ".yml"); ok {
			refs = append(refs, before)
		}
	}
	return refs
}

// readThemeData returns the raw YAML for ref from fsys, trying .yaml then .yml.
func readThemeData(fsys fs.FS, ref string) ([]byte, bool) {
	if data, err := fs.ReadFile(fsys, "themes/"+ref+".yaml"); err == nil {
		return data, true
	}
	if data, err := fs.ReadFile(fsys, "themes/"+ref+".yml"); err == nil {
		return data, true
	}
	return nil, false
}

// readRegisteredThemeData returns the raw YAML for ref from the most recently
// registered source that provides it. Registered sources take precedence over
// cagent's bundled themes, so an embedder can override a built-in — including
// masking "default" with their own — and a later RegisterBuiltinThemes call wins
// a name collision with an earlier one (last-wins).
func (r *themeRegistry) readRegisteredThemeData(ref string) ([]byte, bool) {
	// Iterate newest-first so a later RegisterBuiltinThemes call wins (last-wins).
	for _, fsys := range slices.Backward(r.registeredThemeFSes()) {
		if data, ok := readThemeData(fsys, ref); ok {
			return data, true
		}
	}
	return nil, false
}

// InvalidateThemeCache clears the theme cache for a specific ref, or all if ref is empty.
// This is primarily for testing; the cache is mtime-aware so it auto-invalidates on file changes.
func InvalidateThemeCache(ref string) {
	defaultRegistry.Load().InvalidateThemeCache(ref)
}

func (r *themeRegistry) InvalidateThemeCache(ref string) {
	r.cacheMu.Lock()
	defer r.cacheMu.Unlock()
	r.generation++
	if ref == "" {
		r.cache = make(map[string]*themeCacheEntry)
	} else {
		delete(r.cache, ref)
	}
}

// ThemesDir returns the directory where user themes are stored.
func ThemesDir() string {
	return filepath.Join(paths.GetDataDir(), "themes")
}

// ListThemeRefs returns the list of available theme references.
// It includes all built-in themes (including "default") and user themes from ~/.cagent/themes/.
// User themes with names matching built-in themes are prefixed with "user:" to distinguish them.
// The "default" theme is always listed first for UX purposes.
func ListThemeRefs() ([]string, error) {
	return defaultRegistry.Load().ListThemeRefs()
}

func (r *themeRegistry) ListThemeRefs() ([]string, error) {
	// Track built-in refs to detect conflicts with user themes
	builtinSet := make(map[string]bool)

	// Start with default theme (listed first for UX)
	refs := []string{DefaultThemeRef}
	builtinSet[DefaultThemeRef] = true

	// Reserve the auto sentinel: a user theme named "auto" must not shadow
	// it, so such a theme lists under the "user:" prefix instead. The
	// sentinel itself is not listed; pickers add their own entry for it.
	builtinSet[AutoThemeRef] = true

	// Add built-in themes from embedded files (default.yaml will be skipped since already added)
	builtinRefs, err := r.listBuiltinThemeRefs()
	if err != nil {
		return nil, fmt.Errorf("listing built-in themes: %w", err)
	}
	for _, ref := range builtinRefs {
		if !builtinSet[ref] {
			refs = append(refs, ref)
			builtinSet[ref] = true
		}
	}

	// Add user themes from data directory
	// If a user theme has the same name as a built-in, prefix it with "user:"
	userRefs, err := listUserThemeRefs()
	if err != nil {
		return nil, fmt.Errorf("listing user themes: %w", err)
	}
	for _, ref := range userRefs {
		if builtinSet[ref] {
			// User theme has same name as built-in - use prefixed ref
			refs = append(refs, UserThemePrefix+ref)
		} else {
			refs = append(refs, ref)
		}
	}

	return refs, nil
}

// listBuiltinThemeRefs returns the list of built-in theme references from embedded files.
// Results are cached since built-in themes never change at runtime.
func listBuiltinThemeRefs() ([]string, error) {
	return defaultRegistry.Load().listBuiltinThemeRefs()
}

func (r *themeRegistry) listBuiltinThemeRefs() ([]string, error) {
	r.refsMu.Lock()
	defer r.refsMu.Unlock()

	if r.builtinRefsOK {
		return slices.Clone(r.builtinRefs), nil
	}

	refs, err := readThemeRefsFromFS(builtinThemes)
	if err != nil {
		return nil, fmt.Errorf("reading embedded themes directory: %w", err)
	}

	// Append themes contributed by embedders, skipping the reserved "default"
	// ref and any name that collides with an existing built-in.
	seen := make(map[string]bool, len(refs))
	for _, ref := range refs {
		seen[ref] = true
	}
	for _, fsys := range r.registeredThemeFSes() {
		extraRefs, err := readThemeRefsFromFS(fsys)
		if err != nil {
			return nil, fmt.Errorf("reading registered themes: %w", err)
		}
		for _, ref := range extraRefs {
			if ref == DefaultThemeRef || seen[ref] {
				continue
			}
			seen[ref] = true
			refs = append(refs, ref)
		}
	}

	r.builtinRefs = refs
	r.builtinRefsOK = true
	return slices.Clone(refs), nil
}

// listUserThemeRefs returns the list of user theme references from ~/.cagent/themes/.
func listUserThemeRefs() ([]string, error) {
	return listThemeRefsFrom(ThemesDir())
}

// SaveThemeToUserConfig persists the theme reference to the user config file.
// If themeRef equals DefaultThemeRef, the setting is cleared (empty string).
func SaveThemeToUserConfig(themeRef string) error {
	err := userconfig.Update(func(cfg *userconfig.Config) error {
		if cfg.Settings == nil {
			cfg.Settings = &userconfig.Settings{}
		}

		// Clear the setting if using the default theme
		if themeRef == DefaultThemeRef {
			cfg.Settings.Theme = ""
		} else {
			cfg.Settings.Theme = themeRef
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("saving user config: %w", err)
	}

	return nil
}

// GetPersistedThemeRef returns the theme reference persisted in user config.
// Returns DefaultThemeRef if no theme is set or if loading fails.
func GetPersistedThemeRef() string {
	cfg, err := userconfig.Load()
	if err != nil {
		return DefaultThemeRef
	}

	if cfg.Settings == nil || cfg.Settings.Theme == "" {
		return DefaultThemeRef
	}

	return cfg.Settings.Theme
}

// listThemeRefsFrom lists theme refs from a specific directory (for testing).
// It only returns theme refs found in the directory, without adding any defaults.
func listThemeRefsFrom(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("reading themes directory: %w", err)
	}
	return themeRefs(entries), nil
}

// LoadTheme loads a theme by reference with mtime-aware caching.
// If ref is "" (empty), this is an error - caller should resolve to DefaultThemeRef first.
//
// Refs starting with "user:" (e.g., "user:nord") explicitly load from user themes directory.
// Other refs load built-in themes first, falling back to user themes if no built-in exists.
//
// The cache is mtime-aware: user themes are re-parsed only when the file's modTime changes.
// If a user theme file exists but fails to parse, an error is returned (no silent fallback).
func LoadTheme(ref string) (*Theme, error) {
	return defaultRegistry.Load().LoadTheme(ref)
}

func (r *themeRegistry) LoadTheme(ref string) (*Theme, error) {
	// Empty ref means "use default theme" - caller should resolve this to DefaultThemeRef
	if ref == "" {
		return nil, fmt.Errorf("cannot load theme with empty ref; use %q instead", DefaultThemeRef)
	}

	// Check if this is an explicit user theme reference (user:name)
	forceUserTheme := strings.HasPrefix(ref, UserThemePrefix)
	baseRef := ref
	if forceUserTheme {
		baseRef = strings.TrimPrefix(ref, UserThemePrefix)
	}

	// Validate the base ref - reject path traversal attempts
	if err := validateThemeRef(baseRef); err != nil {
		return nil, err
	}

	for {
		// Snapshot the generation before classifying the theme, so a registration
		// that changes the built-in/user classification (and bumps the generation)
		// while we load forces the store-time check below to retry rather than
		// caching a stale classification under the fresh generation.
		r.cacheMu.RLock()
		generation := r.generation
		r.cacheMu.RUnlock()

		// Determine if this should load from built-in or user themes
		isBuiltin := !forceUserTheme && r.IsBuiltinTheme(baseRef)

		// For user themes, check if file exists and get modTime
		var userThemePath string
		var userModTime time.Time
		if !isBuiltin {
			userThemePath, userModTime = getUserThemeFileInfo(baseRef)
		}

		// Check the cache (use the full ref as cache key to distinguish user:nord from nord)
		r.cacheMu.RLock()
		cached, hasCached := r.cache[ref]
		r.cacheMu.RUnlock()

		if hasCached {
			if isBuiltin {
				// Built-in themes don't change at runtime, cache is always valid
				return cached.theme, nil
			}
			// User theme: check if modTime matches
			if cached.path == userThemePath && cached.modTime.Equal(userModTime) {
				return cached.theme, nil
			}
			// modTime changed or path changed, need to reload
		}

		// Load and cache the theme
		var theme *Theme
		var err error
		var entry *themeCacheEntry

		switch {
		case isBuiltin:
			// Load built-in theme from embedded files
			theme, err = r.loadBuiltinTheme(baseRef)
			if err != nil {
				return nil, err
			}
			entry = &themeCacheEntry{
				theme:   theme,
				modTime: time.Time{}, // Zero time for built-in themes
				path:    "",          // Empty path for built-in themes
			}
		case userThemePath != "":
			// User theme file exists - load it
			theme, err = loadThemeFrom(baseRef, ThemesDir())
			if err != nil {
				return nil, err
			}
			entry = &themeCacheEntry{
				theme:   theme,
				modTime: userModTime,
				path:    userThemePath,
			}
		default:
			// Not a built-in and no user theme file exists
			return nil, fmt.Errorf("theme %q not found", ref)
		}

		// Store in cache (use full ref as key). If registration or explicit
		// invalidation happened while we loaded, retry so an old source cannot
		// repopulate the cache after invalidation.
		r.cacheMu.Lock()
		if r.generation != generation {
			r.cacheMu.Unlock()
			continue
		}
		r.cache[ref] = entry
		r.cacheMu.Unlock()

		return theme, nil
	}
}

// getUserThemeFileInfo returns the path and modTime of a user theme file if it exists.
// Returns empty path and zero time if the file doesn't exist.
func getUserThemeFileInfo(ref string) (path string, modTime time.Time) {
	dir := ThemesDir()

	// Try .yaml first, then .yml
	yamlPath := filepath.Join(dir, ref+".yaml")
	if info, err := os.Stat(yamlPath); err == nil {
		return yamlPath, info.ModTime()
	}

	ymlPath := filepath.Join(dir, ref+".yml")
	if info, err := os.Stat(ymlPath); err == nil {
		return ymlPath, info.ModTime()
	}

	return "", time.Time{}
}

// validateThemeRef validates a theme reference to prevent path traversal attacks.
func validateThemeRef(ref string) error {
	if ref == "" || ref == DefaultThemeRef {
		return nil // These are valid sentinel values
	}
	if strings.Contains(ref, "/") || strings.Contains(ref, "\\") || strings.Contains(ref, "..") {
		return fmt.Errorf("invalid theme ref %q: must not contain path separators or traversal", ref)
	}
	return nil
}

// loadBuiltinTheme loads a built-in theme from embedded files.
func loadBuiltinTheme(ref string) (*Theme, error) {
	return defaultRegistry.Load().loadBuiltinTheme(ref)
}

func (r *themeRegistry) loadBuiltinTheme(ref string) (*Theme, error) {
	base := DefaultTheme()

	// Prefer embedder-registered sources over cagent's bundled themes, so an
	// embedder can override a built-in — including masking "default" with their
	// own. The override is still merged onto the bundled DefaultTheme() base, so
	// a registered theme only needs to specify the fields it changes.
	data, ok := r.readRegisteredThemeData(ref)
	if !ok {
		data, ok = readThemeData(builtinThemes, ref)
	}
	if !ok {
		return nil, fmt.Errorf("built-in theme %q not found", ref)
	}

	var override Theme
	if err := yaml.Unmarshal(data, &override); err != nil {
		return nil, fmt.Errorf("parsing built-in theme %q: %w", ref, err)
	}

	// Merge override onto base
	merged := mergeTheme(base, &override)
	merged.Ref = ref
	if merged.Name == "" {
		merged.Name = ref
	}

	return merged, nil
}

// IsBuiltinTheme returns true if the given theme reference is a built-in theme.
// Refs prefixed with "user:" are always considered user themes, not built-in.
func IsBuiltinTheme(ref string) bool {
	return defaultRegistry.Load().IsBuiltinTheme(ref)
}

func (r *themeRegistry) IsBuiltinTheme(ref string) bool {
	// User-prefixed refs are explicitly user themes
	if strings.HasPrefix(ref, UserThemePrefix) {
		return false
	}

	if ref == DefaultThemeRef {
		return true
	}

	builtinRefs, err := r.listBuiltinThemeRefs()
	if err != nil {
		return false
	}

	return slices.Contains(builtinRefs, ref)
}

// loadThemeFrom loads a theme from a specific directory (for testing).
// Returns an error if the theme file is not found.
func loadThemeFrom(ref, dir string) (*Theme, error) {
	base := DefaultTheme()

	// Try .yaml first, then .yml
	var data []byte
	var err error

	yamlPath := filepath.Join(dir, ref+".yaml")
	ymlPath := filepath.Join(dir, ref+".yml")

	data, err = os.ReadFile(yamlPath)
	if os.IsNotExist(err) {
		data, err = os.ReadFile(ymlPath)
	}
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("theme %q not found in %s", ref, dir)
		}
		return nil, fmt.Errorf("reading theme file: %w", err)
	}

	var override Theme
	if err := yaml.Unmarshal(data, &override); err != nil {
		return nil, fmt.Errorf("parsing theme %q: %w", ref, err)
	}

	// Merge override onto base
	merged := mergeTheme(base, &override)
	merged.Ref = ref
	if merged.Name == "" {
		merged.Name = ref
	}

	return merged, nil
}
