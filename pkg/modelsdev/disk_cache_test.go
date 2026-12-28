package modelsdev

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/atomicfile"
)

func writeTestCacheFile(t *testing.T, path, etag, modelName string) []byte {
	t.Helper()

	cached := CachedData{
		Database: Database{
			Providers: map[string]Provider{
				"openai": {
					Models: map[string]Model{
						"gpt-5": {
							Name: modelName,
							Cost: &Cost{
								Input:  1.25,
								Output: 10.0,
								Tiers: []CostTier{
									{
										Rates: Rates{Input: 2.5, Output: 20.0},
										Tier:  TierSpec{Type: "context", Size: 128000},
									},
								},
							},
							Modalities: Modalities{
								Input:  []string{"text", "image"},
								Output: []string{"text"},
							},
						},
					},
				},
			},
		},
		LastRefresh: time.Now().UTC().Truncate(time.Second),
		ETag:        etag,
	}

	data, err := json.MarshalIndent(cached, "", "  ")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, data, 0o600))
	return data
}

func TestDiskCacheHitAcrossStores(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	cacheFile := filepath.Join(dir, CacheFileName)
	writeTestCacheFile(t, cacheFile, `"etag-v1"`, "GPT-5")

	var parses atomic.Int32
	cache := newDiskSnapshotCache(4, 1<<20, func(data []byte) (CachedData, error) {
		parses.Add(1)
		return parseCachedData(data)
	})

	first, _, err := cache.load(cacheFile)
	require.NoError(t, err)
	assert.Equal(t, int32(1), parses.Load())
	assert.Equal(t, `"etag-v1"`, first.ETag)
	assert.Equal(t, "GPT-5", first.Database.Providers["openai"].Models["gpt-5"].Name)

	// Mutating metadata and nested catalog fields on a returned copy must not
	// leak into the cached snapshot.
	originalRefresh := first.LastRefresh
	first.LastRefresh = time.Unix(0, 0)
	first.Database.Providers["openai"].Models["gpt-5"].Cost.Input = 999
	first.Database.Providers["openai"].Models["gpt-5"].Cost.Tiers[0].Input = 888
	first.Database.Providers["openai"].Models["gpt-5"].Modalities.Input[0] = "mutated"
	first.Database.Providers["extra"] = Provider{}

	second, _, err := cache.load(cacheFile)
	require.NoError(t, err)
	assert.Equal(t, int32(1), parses.Load())
	assert.NotSame(t, first, second)
	assert.Equal(t, originalRefresh, second.LastRefresh)
	assert.InDelta(t, 1.25, second.Database.Providers["openai"].Models["gpt-5"].Cost.Input, 1e-9)
	assert.InDelta(t, 2.5, second.Database.Providers["openai"].Models["gpt-5"].Cost.Tiers[0].Input, 1e-9)
	assert.Equal(t, []string{"text", "image"}, second.Database.Providers["openai"].Models["gpt-5"].Modalities.Input)
	assert.NotContains(t, second.Database.Providers, "extra")

	// Distinct Store instances reading the same unchanged file each get an
	// independent mutable catalog so mutations on one store do not affect the other.
	var fetches atomic.Int32
	noFetch := func(_ context.Context, _ string) (*Database, string, error) {
		fetches.Add(1)
		return nil, "", assert.AnError
	}

	store1, err := NewStore(WithCache(cacheFile), WithFetcher(noFetch))
	require.NoError(t, err)
	store2, err := NewStore(WithCache(cacheFile), WithFetcher(noFetch))
	require.NoError(t, err)

	db1, err := store1.GetDatabase(t.Context())
	require.NoError(t, err)
	m1, err := store1.GetModel(t.Context(), NewID("openai", "gpt-5"))
	require.NoError(t, err)
	require.NotNil(t, m1.Cost)

	m1.Cost.Input = 42.0
	m1.Cost.Tiers[0].Input = 84.0
	m1.Modalities.Input[0] = "audio"
	db1.Providers["injected"] = Provider{}

	db2, err := store2.GetDatabase(t.Context())
	require.NoError(t, err)
	m2, err := store2.GetModel(t.Context(), NewID("openai", "gpt-5"))
	require.NoError(t, err)
	require.NotNil(t, m2.Cost)

	assert.Equal(t, "GPT-5", m2.Name)
	assert.NotSame(t, m1.Cost, m2.Cost)
	assert.InDelta(t, 1.25, m2.Cost.Input, 1e-9)
	assert.InDelta(t, 2.5, m2.Cost.Tiers[0].Input, 1e-9)
	assert.Equal(t, []string{"text", "image"}, m2.Modalities.Input)
	assert.NotContains(t, db2.Providers, "injected")
	assert.Zero(t, fetches.Load())
}

func TestDiskCacheSymlinkParentPath(t *testing.T) {
	t.Parallel()

	if runtime.GOOS == "windows" {
		t.Skip("symlink parent traversal semantics differ on Windows")
	}

	root := t.TempDir()
	cacheDir := filepath.Join(root, "cache")
	otherDir := filepath.Join(root, "other")
	otherSubdir := filepath.Join(otherDir, "subdir")
	require.NoError(t, os.MkdirAll(cacheDir, 0o700))
	require.NoError(t, os.MkdirAll(otherSubdir, 0o700))

	cachePath := filepath.Join(cacheDir, CacheFileName)
	otherPath := filepath.Join(otherDir, CacheFileName)
	writeTestCacheFile(t, cachePath, `"etag-cache"`, "model-cache")
	writeTestCacheFile(t, otherPath, `"etag-other"`, "model-other")

	linkDir := filepath.Join(cacheDir, "link")
	require.NoError(t, os.Symlink(otherSubdir, linkDir))

	// Construct the uncleaned symlink traversal path without filepath.Join
	// collapsing "link/..".
	linkParentPath := strings.Join([]string{linkDir, "..", CacheFileName}, string(os.PathSeparator))

	noFetch := func(_ context.Context, _ string) (*Database, string, error) {
		return nil, "", assert.AnError
	}

	storeViaLink, err := NewStore(WithCache(linkParentPath), WithFetcher(noFetch))
	require.NoError(t, err)
	storeViaCache, err := NewStore(WithCache(cachePath), WithFetcher(noFetch))
	require.NoError(t, err)

	mLink, err := storeViaLink.GetModel(t.Context(), NewID("openai", "gpt-5"))
	require.NoError(t, err)
	assert.Equal(t, "model-other", mLink.Name)

	mCache, err := storeViaCache.GetModel(t.Context(), NewID("openai", "gpt-5"))
	require.NoError(t, err)
	assert.Equal(t, "model-cache", mCache.Name)

	// Saving through the symlink traversal path updates /other/models_dev.json
	// without affecting /cache/models_dev.json.
	updated := &Database{
		Providers: map[string]Provider{
			"openai": {Models: map[string]Model{"gpt-5": {Name: "model-other-v2"}}},
		},
	}
	require.NoError(t, saveToCache(linkParentPath, updated, `"etag-other-v2"`, time.Now()))

	gotViaLink, err := loadFromCache(linkParentPath)
	require.NoError(t, err)
	assert.Equal(t, "model-other-v2", gotViaLink.Database.Providers["openai"].Models["gpt-5"].Name)

	gotOther, err := loadFromCache(otherPath)
	require.NoError(t, err)
	assert.Equal(t, "model-other-v2", gotOther.Database.Providers["openai"].Models["gpt-5"].Name)

	gotCache, err := loadFromCache(cachePath)
	require.NoError(t, err)
	assert.Equal(t, "model-cache", gotCache.Database.Providers["openai"].Models["gpt-5"].Name)
}

func TestDiskCacheInvalidation(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	cacheFile := filepath.Join(dir, CacheFileName)

	dbV1 := &Database{
		Providers: map[string]Provider{
			"openai": {Models: map[string]Model{"gpt-5": {Name: "v1"}}},
		},
	}
	require.NoError(t, saveToCache(cacheFile, dbV1, `"v1"`, time.Now()))

	got, err := loadFromCache(cacheFile)
	require.NoError(t, err)
	assert.Equal(t, `"v1"`, got.ETag)
	assert.Equal(t, "v1", got.Database.Providers["openai"].Models["gpt-5"].Name)

	// saveToCache updates the cached snapshot immediately (even within the same
	// filesystem mtime tick).
	dbV2 := &Database{
		Providers: map[string]Provider{
			"openai": {Models: map[string]Model{"gpt-5": {Name: "v2"}}},
		},
	}
	require.NoError(t, saveToCache(cacheFile, dbV2, `"v2"`, time.Now()))

	got, err = loadFromCache(cacheFile)
	require.NoError(t, err)
	assert.Equal(t, `"v2"`, got.ETag)
	assert.Equal(t, "v2", got.Database.Providers["openai"].Models["gpt-5"].Name)

	// External os.WriteFile with changed size/mtime forces a re-read.
	writeTestCacheFile(t, cacheFile, `"v3-external"`, "v3-external-model")
	future := time.Now().Add(2 * time.Second)
	require.NoError(t, os.Chtimes(cacheFile, future, future))

	got, err = loadFromCache(cacheFile)
	require.NoError(t, err)
	assert.Equal(t, `"v3-external"`, got.ETag)
	assert.Equal(t, "v3-external-model", got.Database.Providers["openai"].Models["gpt-5"].Name)

	// Corrupting the file invalidates the entry and surfaces a decode error.
	require.NoError(t, os.WriteFile(cacheFile, []byte("{not valid json"), 0o600))
	_, err = loadFromCache(cacheFile)
	require.ErrorContains(t, err, "failed to decode cached data")

	// Restoring valid data succeeds again, then removing the file invalidates it.
	writeTestCacheFile(t, cacheFile, `"v4"`, "v4")
	got, err = loadFromCache(cacheFile)
	require.NoError(t, err)
	assert.Equal(t, `"v4"`, got.ETag)

	require.NoError(t, os.Remove(cacheFile))
	_, err = loadFromCache(cacheFile)
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestDiskCacheConcurrentColdLoads(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	cacheFile := filepath.Join(dir, CacheFileName)
	writeTestCacheFile(t, cacheFile, `"etag-concurrent"`, "Concurrent Model")

	var parses atomic.Int32
	parseStarted := make(chan struct{})
	releaseParse := make(chan struct{})

	cache := newDiskSnapshotCache(4, 1<<20, func(data []byte) (CachedData, error) {
		if parses.Add(1) == 1 {
			close(parseStarted)
			select {
			case <-releaseParse:
			case <-t.Context().Done():
				return CachedData{}, t.Context().Err()
			case <-time.After(5 * time.Second):
				return CachedData{}, assert.AnError
			}
		}
		return parseCachedData(data)
	})

	const workers = 32
	results := make([]*CachedData, workers)
	errs := make([]error, workers)

	var wg sync.WaitGroup
	entered := make(chan struct{}, workers)
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			entered <- struct{}{}
			res, _, err := cache.load(cacheFile)
			if err != nil {
				errs[idx] = err
				return
			}
			// Mutate our own copy to verify no shared CachedData race.
			res.LastRefresh = time.Unix(int64(idx), 0)
			results[idx] = res
		}(i)
	}

	for range workers {
		select {
		case <-entered:
		case <-t.Context().Done():
			t.Fatal("timed out waiting for workers to start")
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for workers to start")
		}
	}

	select {
	case <-parseStarted:
	case <-t.Context().Done():
		t.Fatal("timed out waiting for parse to start")
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for parse to start")
	}

	close(releaseParse)

	wg.Wait()

	assert.Equal(t, int32(1), parses.Load())
	for i := range workers {
		require.NoError(t, errs[i])
		require.NotNil(t, results[i])
		assert.Equal(t, `"etag-concurrent"`, results[i].ETag)
		assert.Equal(t, time.Unix(int64(i), 0), results[i].LastRefresh)
	}
}

func TestDiskCacheBoundedEviction(t *testing.T) {
	t.Parallel()

	t.Run("entry count LRU", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		fileA := filepath.Join(dir, "a.json")
		fileB := filepath.Join(dir, "b.json")
		fileC := filepath.Join(dir, "c.json")
		writeTestCacheFile(t, fileA, `"a"`, "A")
		writeTestCacheFile(t, fileB, `"b"`, "B")
		writeTestCacheFile(t, fileC, `"c"`, "C")

		var parses atomic.Int32
		cache := newDiskSnapshotCache(2, 1<<20, func(data []byte) (CachedData, error) {
			parses.Add(1)
			return parseCachedData(data)
		})

		_, _, err := cache.load(fileA)
		require.NoError(t, err)
		_, _, err = cache.load(fileB)
		require.NoError(t, err)
		assert.Equal(t, int32(2), parses.Load())

		// Touch A so B becomes least recently used.
		_, _, err = cache.load(fileA)
		require.NoError(t, err)
		assert.Equal(t, int32(2), parses.Load())

		// Loading C must evict B while keeping A.
		_, _, err = cache.load(fileC)
		require.NoError(t, err)
		assert.Equal(t, int32(3), parses.Load())

		_, _, err = cache.load(fileA)
		require.NoError(t, err)
		_, _, err = cache.load(fileC)
		require.NoError(t, err)
		assert.Equal(t, int32(3), parses.Load())

		// B was evicted and must re-parse.
		_, _, err = cache.load(fileB)
		require.NoError(t, err)
		assert.Equal(t, int32(4), parses.Load())
	})

	t.Run("byte cap and oversized rejection leaves existing intact", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		fileA := filepath.Join(dir, "a.json")
		fileB := filepath.Join(dir, "b.json")
		fileBig := filepath.Join(dir, "big.json")

		dataA := writeTestCacheFile(t, fileA, `"a"`, "A")
		dataB := writeTestCacheFile(t, fileB, `"b"`, "B")
		dataBig := writeTestCacheFile(t, fileBig, `"big"`, strings.Repeat("x", len(dataA)+len(dataB)))

		maxBytes := int64(len(dataA)) + int64(len(dataB)) - 1
		require.Greater(t, int64(len(dataBig)), maxBytes)
		require.LessOrEqual(t, int64(len(dataA)), maxBytes)
		require.LessOrEqual(t, int64(len(dataB)), maxBytes)

		var parses atomic.Int32
		cache := newDiskSnapshotCache(4, maxBytes, func(data []byte) (CachedData, error) {
			parses.Add(1)
			return parseCachedData(data)
		})

		_, _, err := cache.load(fileA)
		require.NoError(t, err)
		assert.Equal(t, int32(1), parses.Load())

		// Loading an oversized file must succeed without evicting fileA.
		gotBig, _, err := cache.load(fileBig)
		require.NoError(t, err)
		assert.Equal(t, `"big"`, gotBig.ETag)
		assert.Equal(t, int32(2), parses.Load())

		// fileA is still cached (no re-parse).
		_, _, err = cache.load(fileA)
		require.NoError(t, err)
		assert.Equal(t, int32(2), parses.Load())

		// fileBig was not retained (re-parses on next load).
		_, _, err = cache.load(fileBig)
		require.NoError(t, err)
		assert.Equal(t, int32(3), parses.Load())

		// Loading fileB exceeds the aggregate byte cap with fileA, so fileA is evicted.
		_, _, err = cache.load(fileB)
		require.NoError(t, err)
		assert.Equal(t, int32(4), parses.Load())

		// fileB hits, fileA misses.
		_, _, err = cache.load(fileB)
		require.NoError(t, err)
		assert.Equal(t, int32(4), parses.Load())

		_, _, err = cache.load(fileA)
		require.NoError(t, err)
		assert.Equal(t, int32(5), parses.Load())
	})
}

func TestDiskCacheCompetingSameSizeSaves(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	cacheFile := filepath.Join(dir, CacheFileName)

	dbA := &Database{
		Providers: map[string]Provider{
			"openai": {Models: map[string]Model{"gpt-5": {Name: "model-A"}}},
		},
	}
	dbB := &Database{
		Providers: map[string]Provider{
			"openai": {Models: map[string]Model{"gpt-5": {Name: "model-B"}}},
		},
	}

	// Same-size atomic replacement (identical serialized byte length and mtime)
	// must surface the replacement snapshot rather than serving the old entry.
	fixedRefresh := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	fixedA, err := json.MarshalIndent(CachedData{
		Database:    *dbA,
		LastRefresh: fixedRefresh,
		ETag:        `"etag-A"`,
	}, "", "  ")
	require.NoError(t, err)
	fixedB, err := json.MarshalIndent(CachedData{
		Database:    *dbB,
		LastRefresh: fixedRefresh,
		ETag:        `"etag-B"`,
	}, "", "  ")
	require.NoError(t, err)
	require.Len(t, fixedB, len(fixedA))

	require.NoError(t, atomicfile.Write(cacheFile, bytes.NewReader(fixedA), 0o600))
	require.NoError(t, os.Chtimes(cacheFile, fixedRefresh, fixedRefresh))
	infoA, err := os.Stat(cacheFile)
	require.NoError(t, err)
	got, err := loadFromCache(cacheFile)
	require.NoError(t, err)
	assert.Equal(t, "model-A", got.Database.Providers["openai"].Models["gpt-5"].Name)

	require.NoError(t, atomicfile.Write(cacheFile, bytes.NewReader(fixedB), 0o600))
	require.NoError(t, os.Chtimes(cacheFile, fixedRefresh, fixedRefresh))
	infoB, err := os.Stat(cacheFile)
	require.NoError(t, err)
	assert.Equal(t, infoA.Size(), infoB.Size())

	got, err = loadFromCache(cacheFile)
	require.NoError(t, err)
	assert.Equal(t, "model-B", got.Database.Providers["openai"].Models["gpt-5"].Name)

	// Competing concurrent saveToCache calls must never leave an older snapshot
	// cached under the winning file's identity.
	const iterations = 16
	var wg sync.WaitGroup
	errs := make(chan error, iterations*2)
	for range iterations {
		wg.Add(2)
		go func() {
			defer wg.Done()
			if err := saveToCache(cacheFile, dbA, `"etag-A"`, fixedRefresh); err != nil {
				errs <- err
			}
		}()
		go func() {
			defer wg.Done()
			if err := saveToCache(cacheFile, dbB, `"etag-B"`, fixedRefresh); err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}

	raw, err := os.ReadFile(cacheFile)
	require.NoError(t, err)
	var onDisk CachedData
	require.NoError(t, json.Unmarshal(raw, &onDisk))

	loaded, err := loadFromCache(cacheFile)
	require.NoError(t, err)
	assert.Equal(t, onDisk.ETag, loaded.ETag)
	assert.Equal(t, onDisk.Database.Providers["openai"].Models["gpt-5"].Name,
		loaded.Database.Providers["openai"].Models["gpt-5"].Name)
}

func TestDiskCacheInFlightReplacement(t *testing.T) {
	t.Parallel()

	t.Run("valid replacement during in-flight parse", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			dir := t.TempDir()
			cacheFile := filepath.Join(dir, CacheFileName)
			writeTestCacheFile(t, cacheFile, `"etag-A"`, "model-A")

			var parses atomic.Int32
			parseAStarted := make(chan struct{})
			releaseParseA := make(chan struct{})

			cache := newDiskSnapshotCache(4, 1<<20, func(data []byte) (CachedData, error) {
				if parses.Add(1) == 1 {
					close(parseAStarted)
					select {
					case <-releaseParseA:
					case <-t.Context().Done():
						return CachedData{}, t.Context().Err()
					}
				}
				return parseCachedData(data)
			})

			firstDone := make(chan *CachedData, 1)
			firstErr := make(chan error, 1)
			go func() {
				res, _, err := cache.load(cacheFile)
				if err != nil {
					firstErr <- err
					return
				}
				firstDone <- res
			}()

			select {
			case <-parseAStarted:
			case <-t.Context().Done():
				t.Fatal("cancelled waiting for first parse to start")
			}

			// Replace the file atomically while the first parse of A is paused.
			replacement := CachedData{
				Database: Database{
					Providers: map[string]Provider{
						"openai": {Models: map[string]Model{"gpt-5": {Name: "model-B"}}},
					},
				},
				LastRefresh: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
				ETag:        `"etag-B"`,
			}
			repBytes, err := json.MarshalIndent(replacement, "", "  ")
			require.NoError(t, err)
			require.NoError(t, atomicfile.Write(cacheFile, bytes.NewReader(repBytes), 0o600))

			// Second caller observes B, joins the in-flight call for A, and must retry
			// to return B rather than A once A finishes.
			secondDone := make(chan *CachedData, 1)
			secondErr := make(chan error, 1)
			go func() {
				res, _, err := cache.load(cacheFile)
				if err != nil {
					secondErr <- err
					return
				}
				secondDone <- res
			}()

			// Wait until the second caller is durably blocked inside singleflight.Do
			// on the first flight before releasing parseA.
			synctest.Wait()
			close(releaseParseA)

			select {
			case err := <-firstErr:
				require.NoError(t, err)
			case first := <-firstDone:
				assert.Equal(t, `"etag-A"`, first.ETag)
			case <-t.Context().Done():
				t.Fatal("cancelled waiting for first load")
			}

			select {
			case err := <-secondErr:
				require.NoError(t, err)
			case second := <-secondDone:
				assert.Equal(t, `"etag-B"`, second.ETag)
				assert.Equal(t, "model-B", second.Database.Providers["openai"].Models["gpt-5"].Name)
			case <-t.Context().Done():
				t.Fatal("cancelled waiting for second load")
			}

			assert.Equal(t, int32(2), parses.Load())
		})
	})

	t.Run("corrupt replacement during in-flight parse", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			dir := t.TempDir()
			cacheFile := filepath.Join(dir, CacheFileName)
			writeTestCacheFile(t, cacheFile, `"etag-A"`, "model-A")

			var parses atomic.Int32
			parseAStarted := make(chan struct{})
			releaseParseA := make(chan struct{})

			cache := newDiskSnapshotCache(4, 1<<20, func(data []byte) (CachedData, error) {
				if parses.Add(1) == 1 {
					close(parseAStarted)
					select {
					case <-releaseParseA:
					case <-t.Context().Done():
						return CachedData{}, t.Context().Err()
					}
				}
				return parseCachedData(data)
			})

			firstDone := make(chan *CachedData, 1)
			firstErr := make(chan error, 1)
			go func() {
				res, _, err := cache.load(cacheFile)
				if err != nil {
					firstErr <- err
					return
				}
				firstDone <- res
			}()

			select {
			case <-parseAStarted:
			case <-t.Context().Done():
				t.Fatal("cancelled waiting for first parse to start")
			}

			require.NoError(t, atomicfile.Write(cacheFile, bytes.NewReader([]byte("{corrupt")), 0o600))

			secondErr := make(chan error, 1)
			go func() {
				_, _, err := cache.load(cacheFile)
				secondErr <- err
			}()

			// Wait until the second caller has joined the first flight before releasing parseA.
			synctest.Wait()
			close(releaseParseA)

			select {
			case err := <-firstErr:
				require.NoError(t, err)
			case first := <-firstDone:
				assert.Equal(t, `"etag-A"`, first.ETag)
			case <-t.Context().Done():
				t.Fatal("cancelled waiting for first load")
			}

			select {
			case err := <-secondErr:
				require.ErrorContains(t, err, "failed to decode cached data")
			case <-t.Context().Done():
				t.Fatal("cancelled waiting for second load")
			}
		})
	})
}
