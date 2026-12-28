package modelsdev

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/docker/docker-agent/pkg/atomicfile"
	"github.com/docker/docker-agent/pkg/desktop/transport"
	"github.com/docker/docker-agent/pkg/paths"
)

const (
	// APIHost is the models.dev catalog host. Sandbox callers allowlist
	// it so the in-sandbox agent can reach the catalog through the
	// default-deny network proxy.
	APIHost = "models.dev"
	// ModelsDevAPIURL is derived from APIHost so the two can't drift.
	ModelsDevAPIURL = "https://" + APIHost + "/api.json"
	CacheFileName   = "models_dev.json"
	refreshInterval = 24 * time.Hour
	// failedRefreshCooldown bounds how long a stale on-disk snapshot is reused
	// after a failed refresh before retrying, preventing sequential lookups in
	// one turn from repeating doomed network fetches.
	failedRefreshCooldown = 5 * time.Minute
)

// fetcher fetches the models.dev catalog. If etag is non-empty it is sent as
// If-None-Match; a 304 response returns (nil, etag, nil) to indicate no change.
type fetcher func(ctx context.Context, etag string) (*Database, string, error)

// Store manages access to the models.dev data.
// All methods are safe for concurrent use.
//
// The database is loaded on first access via GetDatabase and cached in memory
// until its refresh interval expires.
type Store struct {
	cacheFile     string
	knownProvider func(string) bool
	fallback      func() *Database
	// fetch retrieves the catalog from the network. It defaults to
	// fetchFromAPI and is overridable via WithFetcher so tests can stub the
	// network out without mutating package-level state.
	fetch     fetcher
	nowFn     func() time.Time
	statFn    func(string) (os.FileInfo, error)
	refreshMu sync.Mutex
	mu        sync.Mutex
	// db is the authoritative catalog from the full (fetch-eligible) load path.
	db *Database
	// dbFreshUntil is when db expires for fetch-eligible lookups.
	dbFreshUntil time.Time
	// dbStamp tracks the on-disk cache file matching db so cache-only lookups
	// detect when another process replaces the cache file.
	dbStamp cacheFileStamp
	// gen increments each time a catalog is published to db/disk so a
	// superseded automatic load cannot overwrite a newer Refresh.
	gen uint64
	// cacheDB is a cache-only snapshot served to fetch-disallowed lookups. It is
	// kept separate from db because it may be empty or stale and must never
	// satisfy a later fetch-eligible lookup for a known provider; memoizing it
	// keeps the hot path from re-reading and re-parsing the catalog file on
	// every custom-provider resolution.
	cacheDB       *Database
	cacheDBStamp  cacheFileStamp
	cacheDBLoaded bool
	// inflight coalesces concurrent fetch-eligible misses so they share one
	// network round-trip instead of queuing serially behind mu.
	inflight *inflightLoad
}

type inflightLoad struct {
	done     chan struct{}
	db       *Database
	canceled bool
	waiters  int
}

type cacheFileStamp struct {
	exists bool
	info   os.FileInfo
}

func (s *Store) statCacheFile(path string) (cacheFileStamp, error) {
	stat := os.Stat
	if s.statFn != nil {
		stat = s.statFn
	}
	info, err := stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return cacheFileStamp{}, nil
		}
		return cacheFileStamp{}, err
	}
	return cacheFileStamp{exists: true, info: info}, nil
}

// statOpenCacheFile captures FileInfo from an open handle so Windows populates
// file identity eagerly (os.Stat defers file ID lookup until os.SameFile).
func statOpenCacheFile(path string) cacheFileStamp {
	f, err := os.Open(path)
	if err != nil {
		return cacheFileStamp{}
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return cacheFileStamp{}
	}
	return cacheFileStamp{exists: true, info: info}
}

func (a cacheFileStamp) equal(b cacheFileStamp) bool {
	if a.exists != b.exists {
		return false
	}
	if !a.exists {
		return true
	}
	return os.SameFile(a.info, b.info) &&
		a.info.Size() == b.info.Size() &&
		a.info.ModTime().Equal(b.info.ModTime())
}

// Opt configures a Store created with NewStore.
type Opt func(*storeOptions)

type storeOptions struct {
	cacheFile     string
	knownProvider func(string) bool
	fallback      func() *Database
	fetch         fetcher
	now           func() time.Time
}

// WithFallback supplies a catalog when neither cache nor network has data.
// The callback runs lazily and may be shared by concurrent stores; treat its
// result as read-only. Without it, a cache/network miss returns an empty catalog.
func WithFallback(load func() *Database) Opt {
	return func(o *storeOptions) { o.fallback = load }
}

// WithCache overrides the path of the on-disk cache file used by the Store.
// The parent directory will be created if it does not already exist.
func WithCache(path string) Opt {
	return func(o *storeOptions) {
		o.cacheFile = path
	}
}

// WithFetcher overrides the function used to fetch the catalog from the
// network. It is primarily a test seam: callers can stub the network out
// (and observe whether a fetch was attempted) without mutating package-level
// state, which keeps such tests safe to run in parallel.
func WithFetcher(fn fetcher) Opt {
	return func(o *storeOptions) {
		o.fetch = fn
	}
}

// WithNow overrides the clock used for cache freshness checks and timestamps.
func WithNow(fn func() time.Time) Opt {
	return func(o *storeOptions) {
		o.now = fn
	}
}

// WithKnownProvider restricts which provider names may trigger an outbound
// fetch of the models.dev catalog. The predicate should report whether a
// provider is one models.dev could plausibly contain (a built-in or alias).
//
// Looking up a model for a provider the predicate rejects — typically a
// user-defined custom provider whose config (base_url + token) is already
// self-contained — resolves against the cached catalog only and never reaches
// the network. This keeps custom providers working in internet-restricted
// environments instead of blocking on a doomed GET to models.dev (issue #3165).
//
// When no predicate is set, every provider may trigger a fetch (the default,
// backwards-compatible behaviour).
func WithKnownProvider(fn func(string) bool) Opt {
	return func(o *storeOptions) {
		o.knownProvider = fn
	}
}

// NewStore creates a new Store backed by an on-disk cache. By default the
// cache lives at ~/.cagent/models_dev.json; use WithCache to override the
// location. A cache/network miss uses WithFallback when configured, otherwise
// an empty catalog.
// Callers should create one Store and share it rather than calling NewStore
// repeatedly. RuntimeConfig.ModelsDevStore() is the standard way to obtain
// a shared instance.
func NewStore(opts ...Opt) (*Store, error) {
	var options storeOptions
	for _, opt := range opts {
		opt(&options)
	}

	cacheFile := options.cacheFile
	if cacheFile == "" {
		cacheFile = filepath.Join(paths.GetCacheDir(), CacheFileName)
	}

	if err := os.MkdirAll(filepath.Dir(cacheFile), 0o700); err != nil {
		return nil, fmt.Errorf("failed to create cache directory: %w", err)
	}

	fetch := options.fetch
	if fetch == nil {
		fetch = fetchFromAPI
	}
	return &Store{
		cacheFile:     cacheFile,
		knownProvider: options.knownProvider,
		fallback:      options.fallback,
		fetch:         fetch,
		nowFn:         options.now,
	}, nil
}

// NewDatabaseStore creates a Store pre-populated with the given database.
// The returned store serves data entirely from memory and never fetches
// from the network or touches the filesystem, making it suitable for
// tests and any scenario where the provider data is already known.
func NewDatabaseStore(db *Database) *Store {
	return &Store{db: db, fetch: fetchFromAPI}
}

// GetDatabase returns the models.dev database, fetching from cache or API as needed.
func (s *Store) GetDatabase(ctx context.Context) (*Database, error) {
	return s.getDatabase(ctx, true), nil
}

// getDatabase returns the models.dev database. When allowFetch is false the
// catalog is served from memory or the on-disk cache only and the network is
// never touched; a cache miss yields the fallback or an empty database.
func (s *Store) getDatabase(ctx context.Context, allowFetch bool) *Database {
	if !allowFetch {
		return s.getCacheOnlyDatabase()
	}

	for {
		fresh, wait, own, startGen := s.beginFetchOrWait()
		if fresh != nil {
			return fresh
		}
		if wait != nil {
			select {
			case <-wait.done:
				if wait.canceled && ctx.Err() == nil {
					continue
				}
				return wait.db
			case <-ctx.Done():
				return s.staleOrFallback()
			}
		}

		return s.runFetch(ctx, own, startGen)
	}
}

func (s *Store) runFetch(ctx context.Context, own *inflightLoad, startGen uint64) (db *Database) {
	var res loadResult
	defer func() {
		db = s.finishFetch(ctx, own, startGen, res)
	}()

	res = loadDatabase(ctx, s.cacheFile, s.fetcher(), s.now())
	return db
}

func (s *Store) getCacheOnlyDatabase() *Database {
	if s.cacheFile == "" {
		return s.staleOrFallback()
	}

	stamp, err := s.statCacheFile(s.cacheFile)
	if err != nil {
		// Do not memoize a stat error; preserve the last good snapshot so the
		// next lookup retries once the path can be statted again.
		return s.lastGoodCacheOnly()
	}
	db, startGen := s.peekCacheOnly(stamp)
	if db != nil {
		return db
	}

	// Load outside s.mu so cache-only lookups never wait on an in-flight fetch.
	if stamp.exists {
		cached, fileStamp, loadErr := loadFromCacheWithStamp(s.cacheFile)
		if loadErr != nil {
			// Do not memoize a failed read of an existing file so recovery
			// succeeds on the next lookup once the file is readable/valid again.
			return s.lastGoodCacheOnly()
		}
		db = &cached.Database
		stamp = fileStamp
	} else {
		db = fallbackDatabase(s.fallback)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db != nil && (s.gen != startGen || s.dbStamp.equal(stamp)) {
		return s.db
	}
	s.cacheDB = db
	s.cacheDBStamp = stamp
	s.cacheDBLoaded = true
	return s.cacheDB
}

func (s *Store) lastGoodCacheOnly() *Database {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cacheDBLoaded && s.cacheDBStamp.exists && s.cacheDB != nil {
		return s.cacheDB
	}
	if s.db != nil {
		return s.db
	}
	return fallbackDatabase(s.fallback)
}

func (s *Store) peekCacheOnly(stamp cacheFileStamp) (*Database, uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db != nil && s.dbStamp.equal(stamp) {
		return s.db, s.gen
	}
	if s.cacheDBLoaded && s.cacheDBStamp.equal(stamp) {
		return s.cacheDB, s.gen
	}
	return nil, s.gen
}

func (s *Store) beginFetchOrWait() (fresh *Database, wait, own *inflightLoad, startGen uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db != nil && (s.cacheFile == "" || s.now().Before(s.dbFreshUntil)) {
		return s.db, nil, nil, s.gen
	}
	if s.inflight != nil {
		s.inflight.waiters++
		return nil, s.inflight, nil, s.gen
	}
	call := &inflightLoad{done: make(chan struct{})}
	s.inflight = call
	return nil, nil, call, s.gen
}

func (s *Store) finishFetch(ctx context.Context, call *inflightLoad, startGen uint64, res loadResult) *Database {
	s.mu.Lock()
	defer s.mu.Unlock()

	superseded := s.gen != startGen
	db := res.db
	if superseded && s.db != nil {
		// Refresh published a newer catalog while this automatic load was in
		// flight: preserve both the newer on-disk cache and in-memory snapshot.
		db = s.db
	} else if !superseded {
		stamp := res.cacheStamp
		if res.save && db != nil {
			if saveErr := saveToCache(s.cacheFile, db, res.etag, s.now()); saveErr != nil {
				slog.WarnContext(ctx, "Failed to save catalog to cache", "error", saveErr)
			}
			stamp = statOpenCacheFile(s.cacheFile)
		}
		if !res.freshUntil.IsZero() && db != nil {
			s.gen++
			s.db = db
			s.dbFreshUntil = res.freshUntil
			s.dbStamp = stamp
			s.cacheDB = nil
			s.cacheDBLoaded = false
		} else if res.fromCache && s.db == nil && db != nil {
			s.cacheDB = db
			s.cacheDBStamp = stamp
			s.cacheDBLoaded = true
		}
	}
	if db == nil {
		db = s.staleOrFallbackLocked()
	}
	call.db = db
	call.canceled = res.canceled && (!superseded || s.db == nil)
	s.inflight = nil
	close(call.done)
	return db
}

func (s *Store) staleOrFallback() *Database {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.staleOrFallbackLocked()
}

func (s *Store) staleOrFallbackLocked() *Database {
	if s.db != nil {
		return s.db
	}
	if s.cacheDB != nil {
		return s.cacheDB
	}
	return fallbackDatabase(s.fallback)
}

func (s *Store) now() time.Time {
	if s.nowFn != nil {
		return s.nowFn()
	}
	return time.Now()
}

// Refresh forces a catalog fetch, bypassing the refresh interval. The ETag
// of the on-disk cache is still sent so an unchanged catalog costs only a
// cheap 304 round-trip. On success the catalog replaces the in-memory copies
// and the on-disk cache. A memory-only store (no cache file, e.g. one built
// with NewDatabaseStore) keeps serving its pre-populated database.
func (s *Store) Refresh(ctx context.Context) error {
	if s.cacheFile == "" {
		return errors.New("models.dev catalog refresh is unavailable for an in-memory store")
	}

	// Serialize refreshes without blocking catalog readers during network I/O.
	s.refreshMu.Lock()
	defer s.refreshMu.Unlock()

	var etag string
	cached, err := loadFromCache(s.cacheFile)
	if err == nil {
		etag = cached.ETag
	}

	db, newETag, err := s.fetcher()(ctx, etag)
	if err != nil {
		return fmt.Errorf("failed to refresh models.dev catalog: %w", err)
	}

	// db is nil when the server returned 304 Not Modified: the cached catalog
	// is already current, so only its LastRefresh timestamp needs bumping.
	if db == nil {
		if cached == nil {
			return errors.New("models.dev returned not modified without a cached catalog")
		}
		db = &cached.Database
		newETag = cached.ETag
	}

	// Keep file replacement and in-memory installation atomic with respect to
	// normal store loads, but never hold this lock during the network request.
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if saveErr := saveToCache(s.cacheFile, db, newETag, now); saveErr != nil {
		slog.WarnContext(ctx, "Failed to save refreshed catalog to cache", "error", saveErr)
	}
	s.gen++
	s.db = db
	s.dbFreshUntil = now.Add(refreshInterval)
	s.dbStamp = statOpenCacheFile(s.cacheFile)
	s.cacheDB = nil
	s.cacheDBLoaded = false
	return nil
}

// fetcher returns the Store's catalog fetcher, defaulting to fetchFromAPI when
// unset. The constructors always populate s.fetch, but defaulting here guards
// against a zero-value or partially-constructed Store panicking on a nil call.
func (s *Store) fetcher() fetcher {
	if s.fetch != nil {
		return s.fetch
	}
	return fetchFromAPI
}

// getProvider returns a specific provider by ID. A provider the Store's
// knownProvider predicate rejects (a user-defined custom provider) is looked
// up without ever fetching the catalog from the network, so a self-contained
// custom-provider config keeps working when models.dev is unreachable.
func (s *Store) getProvider(ctx context.Context, providerID string) (*Provider, error) {
	allowFetch := s.knownProvider == nil || s.knownProvider(providerID)

	db := s.getDatabase(ctx, allowFetch)

	provider, exists := db.Providers[providerID]
	if !exists {
		provider, exists = db.Providers[CanonicalProviderID(providerID)]
	}
	if !exists {
		return nil, fmt.Errorf("provider %q not found", providerID)
	}

	return &provider, nil
}

// legacyProviderIDs contains shipped names for the same service in models.dev.
var legacyProviderIDs = map[string]string{
	"fireworks":    "fireworks-ai",
	"together":     "togetherai",
	"moonshot":     "moonshotai",
	"opencode-zen": "opencode",
}

// CanonicalProviderID returns the models.dev ID for a built-in provider name.
// Unknown names and distinct services, including ChatGPT, are unchanged.
func CanonicalProviderID(providerID string) string {
	if canonical, ok := legacyProviderIDs[providerID]; ok {
		return canonical
	}
	return providerID
}

// GetModel returns a specific model by ID. The ID must carry both a
// provider and a model component; pass the result of [NewID], [ParseID],
// or a provider's [ID] method.
func (s *Store) GetModel(ctx context.Context, id ID) (*Model, error) {
	if !id.IsValid() {
		return nil, fmt.Errorf("invalid model ID: %q", id.String())
	}

	allowFetch := s.knownProvider == nil || s.knownProvider(id.Provider)
	db := s.getDatabase(ctx, allowFetch)

	provider, exists := db.Providers[id.Provider]
	if model, ok := lookupModel(provider, id); ok {
		model.Cost = model.Cost.withFastPricing(db, id)
		return &model, nil
	}

	if id.Provider == "google" {
		if base, _, hasAt := strings.Cut(id.Model, "@"); hasAt && base != "" {
			vertexProvider := db.Providers["google-vertex"]
			for _, candidate := range []struct {
				prov Provider
				id   ID
			}{
				// Exact regional Vertex entry first to preserve regional pricing (e.g. @eu/@us).
				{vertexProvider, NewID("google-vertex", id.Model)},
				{provider, NewID("google", base)},
				{vertexProvider, NewID("google-vertex", base)},
			} {
				if model, ok := lookupModel(candidate.prov, candidate.id); ok {
					model.Cost = model.Cost.withFastPricing(db, candidate.id)
					return &model, nil
				}
			}
		}
	}

	if canonical := CanonicalProviderID(id.Provider); canonical != id.Provider {
		aliasedProvider, aliasExists := db.Providers[canonical]
		exists = exists || aliasExists
		if model, ok := lookupModel(aliasedProvider, NewID(canonical, id.Model)); ok {
			return &model, nil
		}
	}

	if !exists {
		return nil, fmt.Errorf("provider %q not found", id.Provider)
	}
	return nil, fmt.Errorf("model %q not found in provider %q", id.Model, id.Provider)
}

func lookupModel(provider Provider, id ID) (Model, bool) {
	model, exists := provider.Models[id.Model]
	if !exists && id.Provider == "amazon-bedrock" {
		// Cross-region inference profile prefixes are absent from the catalog.
		if prefix, after, ok := strings.Cut(id.Model, "."); ok && bedrockRegionPrefixes[prefix] {
			model, exists = provider.Models[after]
		}
	}
	if !exists && id.Provider == "ovhcloud" {
		// OVHcloud's API uses mixed-case IDs; its catalog uses lowercase IDs.
		model, exists = provider.Models[strings.ToLower(id.Model)]
	}
	model.Cost = model.Cost.forModel(id)
	return model, exists
}

type loadResult struct {
	db         *Database
	etag       string
	freshUntil time.Time
	cacheStamp cacheFileStamp
	fromCache  bool
	save       bool
	canceled   bool
}

// loadDatabase loads the database from the local cache file or fetches from
// the models.dev API when the cache is missing or expired. Disk writes are
// deferred to the caller under s.mu so a superseded load cannot clobber a
// concurrent Refresh.
func loadDatabase(ctx context.Context, cacheFile string, fetch fetcher, now time.Time) loadResult {
	// Try to load from cache first.
	cached, cacheStamp, err := loadFromCacheWithStamp(cacheFile)
	if err == nil && now.Sub(cached.LastRefresh) < refreshInterval {
		return loadResult{
			db:         &cached.Database,
			freshUntil: cached.LastRefresh.Add(refreshInterval),
			cacheStamp: cacheStamp,
			fromCache:  true,
		}
	}

	// Cache is stale or doesn't exist — try a conditional fetch with the ETag.
	var etag string
	if cached != nil {
		etag = cached.ETag
	}

	database, newETag, fetchErr := fetch(ctx, etag)
	if fetchErr != nil {
		canceled := ctx.Err() != nil
		// If API fetch fails but we have cached data, reuse it for a short
		// cooldown without writing to disk so sequential lookups in one turn
		// don't repeat doomed fetches while later runs still recover. Skip the
		// cooldown when the caller canceled so waiting callers can retry.
		if cached != nil {
			slog.DebugContext(ctx, "API fetch failed, using stale cache", "error", fetchErr)
			res := loadResult{
				db:         &cached.Database,
				cacheStamp: cacheStamp,
				fromCache:  true,
				canceled:   canceled,
			}
			if !canceled {
				res.freshUntil = now.Add(failedRefreshCooldown)
			}
			return res
		}
		// No cache either — let finishFetch serve any last good in-memory
		// snapshot before falling back to the configured fallback catalog.
		slog.DebugContext(ctx, "API fetch failed and no cache available, using fallback catalog", "error", fetchErr)
		return loadResult{canceled: canceled}
	}

	// database is nil when the server returned 304 Not Modified.
	if database == nil && cached != nil {
		return loadResult{
			db:         &cached.Database,
			etag:       cached.ETag,
			freshUntil: now.Add(refreshInterval),
			cacheStamp: cacheStamp,
			fromCache:  true,
			save:       true,
		}
	}

	return loadResult{
		db:         database,
		etag:       newETag,
		freshUntil: now.Add(refreshInterval),
		save:       true,
	}
}

func fallbackDatabase(load func() *Database) *Database {
	if load != nil {
		if db := load(); db != nil {
			return db
		}
	}
	return &Database{Providers: map[string]Provider{}}
}

// Fetch retrieves the models.dev catalog directly from the live API,
// bypassing any on-disk cache or the embedded build-time snapshot. Unlike a
// Store lookup, a failure here is always returned to the caller rather than
// silently degraded to cached or embedded data — callers that need to detect
// live-catalog drift (as opposed to resolving a model as best-effort) should
// use this instead of GetDatabase.
func Fetch(ctx context.Context) (*Database, error) {
	db, _, err := fetchFromAPI(ctx, "")
	if err != nil {
		return nil, err
	}
	if db == nil {
		// fetchFromAPI returns (nil, etag, nil) only for a 304 response, which
		// requires a non-empty If-None-Match — unreachable with the empty etag
		// passed above. Guard it anyway so a future change to fetchFromAPI
		// can't silently turn this into a nil-database success.
		return nil, errors.New("models.dev fetch returned no data")
	}
	return db, nil
}

// fetchFromAPI fetches the models.dev database.
// If etag is non-empty it is sent as If-None-Match; a 304 response
// returns (nil, etag, nil) to indicate no change.
func fetchFromAPI(ctx context.Context, etag string) (*Database, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ModelsDevAPIURL, http.NoBody)
	if err != nil {
		return nil, "", fmt.Errorf("failed to create request: %w", err)
	}

	if etag != "" {
		req.Header.Set("If-None-Match", etag)
	}

	resp, err := (&http.Client{Timeout: 30 * time.Second, Transport: transport.New(ctx)}).Do(req)
	if err != nil {
		return nil, "", fmt.Errorf("failed to fetch from API: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotModified {
		slog.DebugContext(ctx, "models.dev data not modified (304)")
		return nil, etag, nil
	}

	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("API returned status %d", resp.StatusCode)
	}

	// Read the full body then unmarshal — avoids the extra intermediate
	// buffering that json.Decoder.Decode performs.
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, "", fmt.Errorf("failed to read response body: %w", err)
	}

	var providers map[string]Provider
	if err := json.Unmarshal(body, &providers); err != nil {
		return nil, "", fmt.Errorf("failed to decode response: %w", err)
	}

	newETag := resp.Header.Get("ETag")

	return &Database{
		Providers: providers,
	}, newETag, nil
}

func loadFromCache(cacheFile string) (*CachedData, error) {
	cached, _, err := loadFromCacheWithStamp(cacheFile)
	return cached, err
}

func loadFromCacheWithStamp(cacheFile string) (*CachedData, cacheFileStamp, error) {
	f, err := os.Open(cacheFile)
	if err != nil {
		return nil, cacheFileStamp{}, fmt.Errorf("failed to read cache file: %w", err)
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return nil, cacheFileStamp{}, fmt.Errorf("failed to stat cache file: %w", err)
	}

	data, err := io.ReadAll(f)
	if err != nil {
		return nil, cacheFileStamp{}, fmt.Errorf("failed to read cache file: %w", err)
	}

	var cached CachedData
	if err := json.Unmarshal(data, &cached); err != nil {
		return nil, cacheFileStamp{}, fmt.Errorf("failed to decode cached data: %w", err)
	}

	return &cached, cacheFileStamp{exists: true, info: info}, nil
}

func saveToCache(cacheFile string, database *Database, etag string, now time.Time) error {
	cached := CachedData{
		Database:    *database,
		LastRefresh: now,
		ETag:        etag,
	}

	data, err := json.MarshalIndent(cached, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal cached data: %w", err)
	}

	if err := atomicfile.Write(cacheFile, bytes.NewReader(data), 0o600); err != nil {
		return fmt.Errorf("failed to write cache file: %w", err)
	}

	return nil
}

// datePattern matches date suffixes like -20251101, -2024-11-20, etc.
var datePattern = regexp.MustCompile(`-\d{4}-?\d{2}-?\d{2}$`)

// ResolveModelAlias resolves a model alias to its pinned version.
// For example, ("anthropic", "claude-haiku-4-5") might resolve to "claude-haiku-4-5-20251001".
// If the model is not an alias (already pinned or unknown), the original model name is returned.
// This method uses the models.dev database to find the corresponding pinned version.
func (s *Store) ResolveModelAlias(ctx context.Context, providerID, modelName string) string {
	if providerID == "" || modelName == "" {
		return modelName
	}

	// If the model already has a date suffix, it's already pinned
	if datePattern.MatchString(modelName) {
		return modelName
	}

	provider, err := s.getProvider(ctx, providerID)
	if err != nil {
		return modelName
	}

	// Check if the model exists and is marked as "(latest)"
	model, exists := provider.Models[modelName]
	if !exists || !strings.Contains(model.Name, "(latest)") {
		return modelName
	}

	// Find the pinned version by matching the base display name
	// e.g., "Claude Sonnet 4 (latest)" -> "Claude Sonnet 4"
	baseDisplayName := strings.TrimSuffix(model.Name, " (latest)")

	for pinnedID, pinnedModel := range provider.Models {
		if pinnedID != modelName &&
			!strings.Contains(pinnedModel.Name, "(latest)") &&
			pinnedModel.Name == baseDisplayName &&
			datePattern.MatchString(pinnedID) {
			return pinnedID
		}
	}

	return modelName
}

// bedrockRegionPrefixes contains known regional/inference profile prefixes used in Bedrock model IDs.
// These prefixes should be stripped when looking up models in the database since models.dev
// stores models without regional prefixes. AWS uses these for cross-region inference profiles.
// See: https://docs.aws.amazon.com/bedrock/latest/userguide/cross-region-inference.html
var bedrockRegionPrefixes = map[string]bool{
	"us":     true,
	"eu":     true,
	"apac":   true,
	"global": true,
}
