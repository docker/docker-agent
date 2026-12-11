package codingharness

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"hash"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	baseharness "github.com/rumpl/harness"
	"github.com/rumpl/harness/antigravity"

	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/effort"
	"github.com/docker/docker-agent/pkg/harness"
)

const (
	antigravityCatalogTimeout    = 5 * time.Second
	antigravityCatalogSuccessTTL = 30 * time.Second
	antigravityCatalogFailureTTL = 15 * time.Second
)

var errAntigravityCatalogPending = errors.New("antigravity model catalog discovery in progress")

// antigravityTiers defines the canonical low-to-high ordering of Antigravity
// effort tiers accepted by harness.effort validation and agy --effort.
var antigravityTiers = []effort.Level{
	effort.Low,
	effort.Medium,
	effort.High,
	effort.XHigh,
	effort.Max,
}

// antigravityAccountEnvVars lists environment variables that can change which
// account, project, or model catalog `agy models` returns. Their values are
// hashed into the cache key (never retained in plaintext).
var antigravityAccountEnvVars = []string{
	"HOME",
	"USERPROFILE",
	"XDG_CONFIG_HOME",
	"GEMINI_API_KEY",
	"AGY_ADC_AUTH",
	"GOOGLE_APPLICATION_CREDENTIALS",
	"GOOGLE_CLOUD_PROJECT",
	"CLOUDSDK_CORE_PROJECT",
	"AGY_LLM_GATEWAY_MODELS",
}

// antigravityStateRelPaths lists agy account/settings paths under $HOME whose
// stat metadata (mtime and size, never file contents) changes on account or
// configuration updates.
var antigravityStateRelPaths = []string{
	filepath.Join(".gemini", "google_accounts.json"),
	filepath.Join(".gemini", "jetski-standalone-oauth-token"),
	filepath.Join(".gemini", "antigravity-cli", "settings.json"),
	filepath.Join(".gemini", "config", "config.json"),
}

type antigravityFamily struct {
	base   string
	levels []effort.Level
}

type antigravityVariant struct {
	base   string
	levels []effort.Level
	tier   effort.Level
}

type antigravityResolution struct {
	base        string
	levels      []effort.Level
	variantTier effort.Level
}

// antigravityCatalog indexes multi-tier model families discovered from
// `agy models`. A base model family is recognized only when at least two
// distinct tier-suffixed variants share that base in the catalog, avoiding
// unsupported suffix stripping on standalone or custom model IDs.
type antigravityCatalog struct {
	byBase    map[string]antigravityFamily
	byVariant map[string]antigravityVariant
}

func (c *antigravityCatalog) resolve(model string) (antigravityResolution, bool) {
	if c == nil {
		return antigravityResolution{}, false
	}
	key := strings.ToLower(strings.TrimSpace(model))
	if key == "" {
		return antigravityResolution{}, false
	}
	if v, ok := c.byVariant[key]; ok {
		return antigravityResolution{
			base:        v.base,
			levels:      v.levels,
			variantTier: v.tier,
		}, true
	}
	if f, ok := c.byBase[key]; ok {
		return antigravityResolution{
			base:   f.base,
			levels: f.levels,
		}, true
	}
	return antigravityResolution{}, false
}

// parseAntigravityModels parses tab-separated `<id>\t<label>` lines emitted by
// `agy models`. Non-tab lines (such as progress messages on older agy builds)
// are ignored.
func parseAntigravityModels(output string) *antigravityCatalog {
	type candidateGroup struct {
		base  string
		tiers map[effort.Level]string
	}

	groups := make(map[string]*candidateGroup)
	for line := range strings.SplitSeq(output, "\n") {
		line = strings.TrimSuffix(line, "\r")
		id, _, ok := strings.Cut(line, "\t")
		if !ok {
			continue
		}
		id = strings.TrimSpace(id)
		if id == "" || strings.ContainsAny(id, " \t") {
			continue
		}
		base, tier, ok := splitAntigravityTier(id)
		if !ok {
			continue
		}
		baseKey := strings.ToLower(base)
		g := groups[baseKey]
		if g == nil {
			g = &candidateGroup{
				base:  base,
				tiers: make(map[effort.Level]string),
			}
			groups[baseKey] = g
		}
		if _, exists := g.tiers[tier]; !exists {
			g.tiers[tier] = id
		}
	}

	cat := &antigravityCatalog{
		byBase:    make(map[string]antigravityFamily),
		byVariant: make(map[string]antigravityVariant),
	}
	for baseKey, g := range groups {
		if len(g.tiers) < 2 {
			continue
		}
		levels := make([]effort.Level, 0, len(g.tiers))
		for _, tier := range antigravityTiers {
			if _, ok := g.tiers[tier]; ok {
				levels = append(levels, tier)
			}
		}
		cat.byBase[baseKey] = antigravityFamily{
			base:   g.base,
			levels: levels,
		}
		for tier, variantID := range g.tiers {
			cat.byVariant[strings.ToLower(variantID)] = antigravityVariant{
				base:   g.base,
				levels: levels,
				tier:   tier,
			}
		}
	}
	return cat
}

func splitAntigravityTier(id string) (base string, tier effort.Level, ok bool) {
	lower := strings.ToLower(id)
	for _, t := range antigravityTiers {
		suffix := "-" + string(t)
		if len(id) > len(suffix) && strings.HasSuffix(lower, suffix) {
			return id[:len(id)-len(suffix)], t, true
		}
	}
	return "", "", false
}

func writeFileStatHash(h hash.Hash, label, path string) {
	_, _ = h.Write([]byte(label))
	if info, err := os.Stat(path); err == nil {
		_, _ = h.Write([]byte(":"))
		_, _ = h.Write([]byte(strconv.FormatInt(info.ModTime().UnixNano(), 10)))
		_, _ = h.Write([]byte(":"))
		_, _ = h.Write([]byte(strconv.FormatInt(info.Size(), 10)))
	}
	_, _ = h.Write([]byte{0})
}

func defaultAntigravityCacheKey(binPath string) string {
	h := sha256.New()
	_, _ = h.Write([]byte("bin:"))
	_, _ = h.Write([]byte(binPath))
	_, _ = h.Write([]byte{0})

	for _, name := range antigravityAccountEnvVars {
		val, ok := os.LookupEnv(name)
		_, _ = h.Write([]byte(name))
		if ok {
			_, _ = h.Write([]byte("="))
			_, _ = h.Write([]byte(val))
		}
		_, _ = h.Write([]byte{0})
	}

	if credPath := strings.TrimSpace(os.Getenv("GOOGLE_APPLICATION_CREDENTIALS")); credPath != "" {
		writeFileStatHash(h, "adc", credPath)
	}

	if home, err := os.UserHomeDir(); err == nil && home != "" {
		for _, rel := range antigravityStateRelPaths {
			writeFileStatHash(h, rel, filepath.Join(home, rel))
		}
	}

	return hex.EncodeToString(h.Sum(nil))
}

type antigravityCacheEntry struct {
	catalog   *antigravityCatalog
	err       error
	expiresAt time.Time
}

type antigravityInflight struct {
	done    chan struct{}
	catalog *antigravityCatalog
	err     error
}

type antigravityCatalogCache struct {
	lookPath   func(string) (string, error)
	cacheKey   func(binPath string) string
	list       func(ctx context.Context, binPath string) (string, error)
	now        func() time.Time
	timeout    time.Duration
	successTTL time.Duration
	failureTTL time.Duration

	mu       sync.Mutex
	entries  map[string]*antigravityCacheEntry
	inflight map[string]*antigravityInflight
}

func newAntigravityCatalogCache(
	lookPath func(string) (string, error),
	list func(ctx context.Context, binPath string) (string, error),
	now func() time.Time,
) *antigravityCatalogCache {
	return &antigravityCatalogCache{
		lookPath:   lookPath,
		cacheKey:   defaultAntigravityCacheKey,
		list:       list,
		now:        now,
		timeout:    antigravityCatalogTimeout,
		successTTL: antigravityCatalogSuccessTTL,
		failureTTL: antigravityCatalogFailureTTL,
		entries:    make(map[string]*antigravityCacheEntry),
		inflight:   make(map[string]*antigravityInflight),
	}
}

var defaultAntigravityCatalog = newAntigravityCatalogCache(exec.LookPath, listAntigravityModels, time.Now)

// listAntigravityModels invokes the dedicated read-only `agy models` subcommand
// (available since agy 1.0.5) rather than `-p "/effort"`, which older agy builds
// would execute as a live prompt.
func listAntigravityModels(ctx context.Context, binPath string) (string, error) {
	cmd := exec.CommandContext(ctx, binPath, "models")
	cmd.Stdin = nil
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	return string(out), nil
}

func (c *antigravityCatalogCache) load(ctx context.Context) (*antigravityCatalog, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	binPath, err := c.lookPath("agy")
	if err != nil {
		return nil, err
	}
	key := c.cacheKey(binPath)

	c.mu.Lock()
	if entry := c.entries[key]; entry != nil && c.now().Before(entry.expiresAt) {
		c.mu.Unlock()
		return entry.catalog, entry.err
	}
	flight := c.inflight[key]
	if flight == nil {
		flight = &antigravityInflight{done: make(chan struct{})}
		c.inflight[key] = flight
		go c.fetch(context.WithoutCancel(ctx), key, binPath, flight)
	}
	c.mu.Unlock()

	if harness.NonBlockingDiscovery(ctx) {
		harness.MarkDiscoveryPending(ctx)
		return nil, errAntigravityCatalogPending
	}

	select {
	case <-flight.done:
		return flight.catalog, flight.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (c *antigravityCatalogCache) invalidate() {
	c.mu.Lock()
	defer c.mu.Unlock()
	clear(c.entries)
}

func (c *antigravityCatalogCache) fetch(baseCtx context.Context, key, binPath string, flight *antigravityInflight) {
	// Use a bounded detached context so one caller canceling does not abort
	// the shared discovery for concurrent waiters or poison the cache.
	fetchCtx, cancel := context.WithTimeout(baseCtx, c.timeout)
	defer cancel()

	out, err := c.list(fetchCtx, binPath)
	var cat *antigravityCatalog
	if err == nil {
		cat = parseAntigravityModels(out)
	}

	ttl := c.successTTL
	if err != nil {
		ttl = c.failureTTL
	}
	expiresAt := c.now().Add(ttl)

	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries[key] = &antigravityCacheEntry{
		catalog:   cat,
		err:       err,
		expiresAt: expiresAt,
	}
	delete(c.inflight, key)
	flight.catalog = cat
	flight.err = err
	close(flight.done)
}

type antigravityHarnessProvider struct {
	provider

	cfg     latest.HarnessConfig
	catalog *antigravityCatalogCache
}

func newAntigravityHarnessProvider(cfg *latest.HarnessConfig, base baseharness.Provider) antigravityHarnessProvider {
	return antigravityHarnessProvider{
		provider: provider{base},
		cfg:      *cfg,
		catalog:  defaultAntigravityCatalog,
	}
}

// SupportedEffortLevels resolves the account's confirmed effort tiers for the
// configured model from `agy models`. It fails closed (returning empty Levels)
// when model is omitted, not a multi-tier family, or discovery fails.
func (p antigravityHarnessProvider) SupportedEffortLevels(ctx context.Context) (harness.EffortCapabilities, error) {
	if strings.TrimSpace(p.cfg.Model) == "" {
		return harness.EffortCapabilities{}, nil
	}
	cat, err := p.catalog.load(ctx)
	if err != nil {
		return harness.EffortCapabilities{}, err
	}
	res, ok := cat.resolve(p.cfg.Model)
	if !ok {
		return harness.EffortCapabilities{}, nil
	}
	current := effort.Level(p.cfg.Effort)
	if current == "" && res.variantTier != "" {
		current = res.variantTier
	}
	normalizedModel := ""
	if res.variantTier != "" {
		normalizedModel = res.base
	}
	return harness.EffortCapabilities{
		Levels:  slices.Clone(res.levels),
		Current: current,
		Model:   normalizedModel,
	}, nil
}

// resolvedProvider normalizes a confirmed tier-suffixed model ID (such as
// gemini-4-hydrogen-high) to its base family (gemini-4-hydrogen) when an
// explicit effort is passed, preventing agy's conflicting --model/--effort error.
// When effort is unset, the configured tier-suffixed model is preserved verbatim.
func (p antigravityHarnessProvider) resolvedProvider(ctx context.Context) baseharness.Provider {
	if p.cfg.Effort == "" || strings.TrimSpace(p.cfg.Model) == "" {
		return p.Provider
	}
	cat, err := p.catalog.load(ctx)
	if err != nil {
		return p.Provider
	}
	if res, ok := cat.resolve(p.cfg.Model); ok && res.variantTier != "" {
		return antigravity.New(res.base, antigravity.WithEffort(antigravity.Effort(p.cfg.Effort)))
	}
	return p.Provider
}

func (p antigravityHarnessProvider) Run(ctx context.Context, prompt string, handle func(harness.Event)) error {
	err := baseharness.Run(ctx, p.resolvedProvider(ctx), prompt, adapt(handle))
	if err != nil && ctx.Err() == nil {
		p.catalog.invalidate()
	}
	return err
}

func (p antigravityHarnessProvider) Resume(ctx context.Context, sessionID, prompt string, handle func(harness.Event)) error {
	err := baseharness.Resume(ctx, p.resolvedProvider(ctx), sessionID, prompt, adapt(handle))
	if err != nil && ctx.Err() == nil {
		p.catalog.invalidate()
	}
	return err
}
