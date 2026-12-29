package modelsdev

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"sync"

	"golang.org/x/sync/singleflight"
)

const (
	defaultDiskCacheMaxEntries = 4
	defaultDiskCacheMaxBytes   = 32 << 20
	maxFlightRetries           = 4
)

var defaultDiskCache = newDiskSnapshotCache(defaultDiskCacheMaxEntries, defaultDiskCacheMaxBytes, nil)

type diskCacheEntry struct {
	// info is always obtained from f.Stat() on the open file handle that was read
	// (never from os.Stat by path) so its file identity is eagerly populated on Windows.
	info     os.FileInfo
	size     int64
	cached   CachedData
	lastUsed uint64
}

type diskLoadResult struct {
	info   os.FileInfo
	cached CachedData
	err    error
}

type diskSnapshotCache struct {
	maxEntries int
	maxBytes   int64
	parse      func([]byte) (CachedData, error)

	group singleflight.Group

	mu         sync.Mutex
	entries    map[string]*diskCacheEntry
	totalBytes int64
	clock      uint64
	// gen advances on invalidation so an older in-flight read cannot repopulate a stale entry.
	gen uint64
}

func newDiskSnapshotCache(maxEntries int, maxBytes int64, parse func([]byte) (CachedData, error)) *diskSnapshotCache {
	if parse == nil {
		parse = parseCachedData
	}
	return &diskSnapshotCache{
		maxEntries: maxEntries,
		maxBytes:   maxBytes,
		parse:      parse,
		entries:    make(map[string]*diskCacheEntry),
	}
}

func parseCachedData(data []byte) (CachedData, error) {
	var cached CachedData
	if err := json.Unmarshal(data, &cached); err != nil {
		return CachedData{}, err
	}
	return cached, nil
}

func (c *diskSnapshotCache) load(path string) (*CachedData, os.FileInfo, error) {
	for range maxFlightRetries {
		observed, err := os.Stat(path)
		if err != nil {
			c.invalidate(path)
			return nil, nil, fmt.Errorf("failed to read cache file: %w", err)
		}
		if cached, entryInfo, ok := c.get(path, observed); ok {
			return cloneCachedData(cached), entryInfo, nil
		}

		// Eagerly resolve file identity before joining singleflight: on Windows,
		// os.Stat defers file ID lookup until os.SameFile, so waiting until after
		// an in-flight parse would load a replacement file's ID into observed.
		_ = os.SameFile(observed, observed)

		v, _, shared := c.group.Do(path, func() (any, error) {
			statInfo, statErr := os.Stat(path)
			if statErr != nil {
				c.delete(path)
				return diskLoadResult{err: fmt.Errorf("failed to read cache file: %w", statErr)}, nil
			}
			if cached, entryInfo, ok := c.get(path, statInfo); ok {
				return diskLoadResult{info: entryInfo, cached: cached}, nil
			}
			return c.loadDirect(path), nil
		})

		res := v.(diskLoadResult)
		if res.info != nil && matchesFile(res.info, observed) {
			return finalizeLoadResult(res)
		}
		if res.info != nil {
			// Accept the flight result only if it matches the file currently on disk
			// (the flight loaded a version newer than observed); otherwise retry so
			// a caller that already observed a replacement does not receive stale data.
			if cur, statErr := os.Stat(path); statErr == nil && matchesFile(res.info, cur) {
				return finalizeLoadResult(res)
			}
			continue
		}
		if !shared {
			return nil, nil, res.err
		}
		if _, statErr := os.Stat(path); statErr != nil {
			return nil, nil, res.err
		}
	}

	return finalizeLoadResult(c.loadDirect(path))
}

func finalizeLoadResult(res diskLoadResult) (*CachedData, os.FileInfo, error) {
	if res.err != nil {
		return nil, nil, res.err
	}
	return cloneCachedData(res.cached), res.info, nil
}

// cloneCachedData returns an independent deep copy of src so mutations by one
// Store or caller cannot affect the cached snapshot or other Stores.
func cloneCachedData(src CachedData) *CachedData {
	return &CachedData{
		Database:    cloneDatabase(src.Database),
		LastRefresh: src.LastRefresh,
		ETag:        src.ETag,
	}
}

func cloneDatabase(src Database) Database {
	if src.Providers == nil {
		return Database{}
	}
	providers := make(map[string]Provider, len(src.Providers))
	for pid, prov := range src.Providers {
		var models map[string]Model
		if prov.Models != nil {
			models = make(map[string]Model, len(prov.Models))
			for mid, m := range prov.Models {
				if m.Cost != nil {
					costCopy := *m.Cost
					costCopy.Tiers = slices.Clone(m.Cost.Tiers)
					m.Cost = &costCopy
				}
				m.Modalities.Input = slices.Clone(m.Modalities.Input)
				m.Modalities.Output = slices.Clone(m.Modalities.Output)
				models[mid] = m
			}
		}
		providers[pid] = Provider{Models: models}
	}
	return Database{Providers: providers}
}

func (c *diskSnapshotCache) loadDirect(path string) diskLoadResult {
	gen := c.generation()
	fileInfo, data, readErr := readCacheFile(path)
	if readErr != nil {
		if errors.Is(readErr, os.ErrNotExist) {
			c.delete(path)
		}
		return diskLoadResult{err: fmt.Errorf("failed to read cache file: %w", readErr)}
	}

	cached, parseErr := c.parse(data)
	if parseErr != nil {
		c.delete(path)
		return diskLoadResult{info: fileInfo, err: fmt.Errorf("failed to decode cached data: %w", parseErr)}
	}

	if int64(len(data)) == fileInfo.Size() {
		c.putIfUnchanged(path, fileInfo, int64(len(data)), cached, gen)
	}
	return diskLoadResult{info: fileInfo, cached: cached}
}

func (c *diskSnapshotCache) invalidate(path string) {
	c.delete(path)
	c.group.Forget(path)
}

func (c *diskSnapshotCache) get(key string, info os.FileInfo) (CachedData, os.FileInfo, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	entry, ok := c.entries[key]
	if !ok || !matchesFile(entry.info, info) {
		return CachedData{}, nil, false
	}

	c.clock++
	entry.lastUsed = c.clock
	return entry.cached, entry.info, true
}

func (c *diskSnapshotCache) generation() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.gen
}

func (c *diskSnapshotCache) putIfUnchanged(key string, info os.FileInfo, size int64, cached CachedData, gen uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.gen != gen {
		return
	}
	c.putLocked(key, info, size, cached)
}

func (c *diskSnapshotCache) delete(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.gen++
	if existing, ok := c.entries[key]; ok {
		c.totalBytes -= existing.size
		delete(c.entries, key)
	}
}

func (c *diskSnapshotCache) putLocked(key string, info os.FileInfo, size int64, cached CachedData) {
	if size < 0 {
		size = 0
	}
	if size > c.maxBytes || c.maxEntries <= 0 || c.maxBytes <= 0 {
		if existing, ok := c.entries[key]; ok {
			c.totalBytes -= existing.size
			delete(c.entries, key)
		}
		return
	}

	if existing, ok := c.entries[key]; ok {
		c.totalBytes -= existing.size
		delete(c.entries, key)
	}

	for len(c.entries) >= c.maxEntries || c.totalBytes+size > c.maxBytes {
		if !c.evictOldestLocked() {
			break
		}
	}

	c.clock++
	c.entries[key] = &diskCacheEntry{
		info:     info,
		size:     size,
		cached:   cached,
		lastUsed: c.clock,
	}
	c.totalBytes += size
}

func (c *diskSnapshotCache) evictOldestLocked() bool {
	var (
		oldestKey   string
		oldestEntry *diskCacheEntry
	)
	for k, entry := range c.entries {
		if oldestEntry == nil || entry.lastUsed < oldestEntry.lastUsed {
			oldestKey = k
			oldestEntry = entry
		}
	}
	if oldestEntry == nil {
		return false
	}
	c.totalBytes -= oldestEntry.size
	delete(c.entries, oldestKey)
	return true
}

func matchesFile(a, b os.FileInfo) bool {
	return os.SameFile(a, b) && a.Size() == b.Size() && a.ModTime().Equal(b.ModTime())
}

func readCacheFile(path string) (os.FileInfo, []byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return nil, nil, err
	}

	data, err := io.ReadAll(f)
	if err != nil {
		return nil, nil, err
	}

	return info, data, nil
}
