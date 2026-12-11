package codingharness

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/effort"
	"github.com/docker/docker-agent/pkg/harness"
)

const sampleAgyModelsOutput = `Fetching available models...
gemini-4-carbon-medium	Gemini 4 Carbon (Medium)
gemini-4-carbon-high	Gemini 4 Carbon (High)
gemini-4-carbon-low	Gemini 4 Carbon (Low)
gemini-4-neon-high	Gemini 4 Neon (High)
gemini-4-neon-xhigh	Gemini 4 Neon (XHigh)
gemini-4-neon-medium	Gemini 4 Neon (Medium)
gemini-4-neon-low	Gemini 4 Neon (Low)
gemini-4-hydrogen-high	Gemini 4 Hydrogen (High)
gemini-4-hydrogen-medium	Gemini 4 Hydrogen (Medium)
gemini-4-hydrogen-low	Gemini 4 Hydrogen (Low)
gemini-3.1-pro-low	Gemini 3.1 Pro (Low)
gemini-3.1-pro-high	Gemini 3.1 Pro (High)
gemini-pro-orchestrator	Orchestrator
custom-single-high	Custom Single High
`

func TestParseAntigravityModels(t *testing.T) {
	t.Parallel()

	cat := parseAntigravityModels(sampleAgyModelsOutput)

	t.Run("resolves base and tier-suffixed models in canonical ascending order", func(t *testing.T) {
		t.Parallel()

		res, ok := cat.resolve("gemini-4-hydrogen")
		require.True(t, ok)
		assert.Equal(t, "gemini-4-hydrogen", res.base)
		assert.Equal(t, []effort.Level{effort.Low, effort.Medium, effort.High}, res.levels)
		assert.Empty(t, res.variantTier)

		res, ok = cat.resolve("gemini-4-hydrogen-high")
		require.True(t, ok)
		assert.Equal(t, "gemini-4-hydrogen", res.base)
		assert.Equal(t, []effort.Level{effort.Low, effort.Medium, effort.High}, res.levels)
		assert.Equal(t, effort.High, res.variantTier)

		res, ok = cat.resolve("GEMINI-4-NEON-XHIGH")
		require.True(t, ok)
		assert.Equal(t, "gemini-4-neon", res.base)
		assert.Equal(t, []effort.Level{effort.Low, effort.Medium, effort.High, effort.XHigh}, res.levels)
		assert.Equal(t, effort.XHigh, res.variantTier)

		res, ok = cat.resolve("gemini-3.1-pro-low")
		require.True(t, ok)
		assert.Equal(t, "gemini-3.1-pro", res.base)
		assert.Equal(t, []effort.Level{effort.Low, effort.High}, res.levels)
		assert.Equal(t, effort.Low, res.variantTier)
	})

	t.Run("rejects non-adjustable, single-tier, and unlisted models", func(t *testing.T) {
		t.Parallel()

		for _, model := range []string{
			"",
			"   ",
			"gemini-pro-orchestrator",
			"custom-single-high",
			"custom-single",
			"gemini-4-hydrogen-xhigh", // tier not present in this catalog
			"gemini-3.1-pro-medium",   // tier not present in this catalog
			"unknown-model",
		} {
			_, ok := cat.resolve(model)
			assert.False(t, ok, "expected model %q not to resolve as a multi-tier family", model)
		}
	})

	t.Run("duplicate entries for a single tier do not form a multi-tier family", func(t *testing.T) {
		t.Parallel()

		dup := parseAntigravityModels("solo-high\tSolo (High)\nsolo-high\tSolo (High)\n-high\tInvalid\n")
		_, ok := dup.resolve("solo-high")
		assert.False(t, ok)
		_, ok = dup.resolve("solo")
		assert.False(t, ok)
	})
}

func TestAntigravityCatalogCache(t *testing.T) {
	t.Parallel()

	t.Run("caches successes within TTL and refreshes after expiry", func(t *testing.T) {
		t.Parallel()

		now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
		var mu sync.Mutex
		calls := 0
		cache := newAntigravityCatalogCache(
			func(string) (string, error) { return "/usr/local/bin/agy", nil },
			func(context.Context, string) (string, error) {
				calls++
				return sampleAgyModelsOutput, nil
			},
			func() time.Time {
				mu.Lock()
				defer mu.Unlock()
				return now
			},
		)
		cache.cacheKey = func(binPath string) string { return binPath }

		cat, err := cache.load(t.Context())
		require.NoError(t, err)
		require.NotNil(t, cat)
		assert.Equal(t, 1, calls)

		_, err = cache.load(t.Context())
		require.NoError(t, err)
		assert.Equal(t, 1, calls, "second load within TTL must hit cache")

		mu.Lock()
		now = now.Add(antigravityCatalogSuccessTTL + time.Second)
		mu.Unlock()

		_, err = cache.load(t.Context())
		require.NoError(t, err)
		assert.Equal(t, 2, calls, "load after TTL must refresh")
	})

	t.Run("caches failures briefly and recovers after failure TTL", func(t *testing.T) {
		t.Parallel()

		now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
		var mu sync.Mutex
		calls := 0
		failErr := errors.New("not signed in")
		cache := newAntigravityCatalogCache(
			func(string) (string, error) { return "/usr/local/bin/agy", nil },
			func(context.Context, string) (string, error) {
				calls++
				if calls == 1 {
					return "", failErr
				}
				return sampleAgyModelsOutput, nil
			},
			func() time.Time {
				mu.Lock()
				defer mu.Unlock()
				return now
			},
		)
		cache.cacheKey = func(binPath string) string { return binPath }

		_, err := cache.load(t.Context())
		require.ErrorIs(t, err, failErr)
		assert.Equal(t, 1, calls)

		_, err = cache.load(t.Context())
		require.ErrorIs(t, err, failErr)
		assert.Equal(t, 1, calls, "failure must be cached within failure TTL")

		mu.Lock()
		now = now.Add(antigravityCatalogFailureTTL + time.Second)
		mu.Unlock()

		cat, err := cache.load(t.Context())
		require.NoError(t, err)
		_, ok := cat.resolve("gemini-4-hydrogen")
		assert.True(t, ok)
		assert.Equal(t, 2, calls)
	})

	t.Run("separates cached catalogs for different accounts on the same executable path", func(t *testing.T) {
		t.Parallel()

		var account atomic.Value
		account.Store("acct-a")
		calls := 0
		cache := newAntigravityCatalogCache(
			func(string) (string, error) { return "/usr/local/bin/agy", nil },
			func(context.Context, string) (string, error) {
				calls++
				if account.Load().(string) == "acct-a" {
					return "gemini-4-hydrogen-low\tLow\ngemini-4-hydrogen-high\tHigh\n", nil
				}
				return "gemini-4-hydrogen-low\tLow\ngemini-4-hydrogen-medium\tMedium\ngemini-4-hydrogen-high\tHigh\ngemini-4-hydrogen-xhigh\tXHigh\n", nil
			},
			time.Now,
		)
		cache.cacheKey = func(binPath string) string { return binPath + ":" + account.Load().(string) }

		catA, err := cache.load(t.Context())
		require.NoError(t, err)
		resA, ok := catA.resolve("gemini-4-hydrogen")
		require.True(t, ok)
		assert.Equal(t, []effort.Level{effort.Low, effort.High}, resA.levels)

		account.Store("acct-b")
		catB, err := cache.load(t.Context())
		require.NoError(t, err)
		resB, ok := catB.resolve("gemini-4-hydrogen")
		require.True(t, ok)
		assert.Equal(t, []effort.Level{effort.Low, effort.Medium, effort.High, effort.XHigh}, resB.levels)
		assert.Equal(t, 2, calls)
	})

	t.Run("non-blocking discovery warms cache asynchronously without blocking caller", func(t *testing.T) {
		t.Parallel()

		started := make(chan struct{})
		release := make(chan struct{})
		var calls atomic.Int32
		cache := newAntigravityCatalogCache(
			func(string) (string, error) { return "/usr/local/bin/agy", nil },
			func(context.Context, string) (string, error) {
				calls.Add(1)
				close(started)
				<-release
				return sampleAgyModelsOutput, nil
			},
			time.Now,
		)
		cache.cacheKey = func(binPath string) string { return binPath }

		probeCtx := harness.WithNonBlockingDiscovery(t.Context())
		cat, err := cache.load(probeCtx)
		require.ErrorIs(t, err, errAntigravityCatalogPending)
		assert.Nil(t, cat)
		assert.True(t, harness.DiscoveryPending(probeCtx), "cache miss must mark discovery pending")
		<-started

		close(release)
		require.Eventually(t, func() bool {
			warmCtx := harness.WithNonBlockingDiscovery(t.Context())
			loaded, loadErr := cache.load(warmCtx)
			return loadErr == nil && loaded != nil && !harness.DiscoveryPending(warmCtx)
		}, 2*time.Second, 10*time.Millisecond)
		assert.Equal(t, int32(1), calls.Load())
	})

	t.Run("deduplicates concurrent fetches and isolates caller cancellation", func(t *testing.T) {
		t.Parallel()

		started := make(chan struct{})
		release := make(chan struct{})
		var calls atomic.Int32

		cache := newAntigravityCatalogCache(
			func(string) (string, error) { return "/usr/local/bin/agy", nil },
			func(context.Context, string) (string, error) {
				calls.Add(1)
				close(started)
				<-release
				return sampleAgyModelsOutput, nil
			},
			time.Now,
		)
		cache.cacheKey = func(binPath string) string { return binPath }

		ctx1, cancel1 := context.WithCancel(t.Context())
		defer cancel1()
		err1Ch := make(chan error, 1)
		go func() {
			_, err := cache.load(ctx1)
			err1Ch <- err
		}()

		<-started

		cat2Ch := make(chan *antigravityCatalog, 1)
		err2Ch := make(chan error, 1)
		go func() {
			cat, err := cache.load(t.Context())
			cat2Ch <- cat
			err2Ch <- err
		}()

		// Cancel caller 1 while the shared fetch is still running.
		cancel1()
		require.ErrorIs(t, <-err1Ch, context.Canceled)

		// Release the shared fetch: caller 2 must still receive the catalog.
		close(release)
		require.NoError(t, <-err2Ch)
		cat := <-cat2Ch
		require.NotNil(t, cat)
		assert.Equal(t, int32(1), calls.Load())
	})

	t.Run("returns lookup error immediately when agy is missing", func(t *testing.T) {
		t.Parallel()

		called := false
		cache := newAntigravityCatalogCache(
			func(string) (string, error) { return "", errors.New("executable not found") },
			func(context.Context, string) (string, error) {
				called = true
				return "", nil
			},
			time.Now,
		)

		_, err := cache.load(t.Context())
		require.Error(t, err)
		assert.False(t, called)
	})
}

func TestDefaultAntigravityCacheKeyChangesWithAccountState(t *testing.T) {
	home := t.TempDir()
	// Set both HOME (Unix) and USERPROFILE (Windows) so os.UserHomeDir resolves
	// to the test directory on every platform.
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", "")

	baseKey := defaultAntigravityCacheKey("/usr/local/bin/agy")

	t.Setenv("GEMINI_API_KEY", "test-key-1")
	apiKey1 := defaultAntigravityCacheKey("/usr/local/bin/agy")
	assert.NotEqual(t, baseKey, apiKey1, "changing GEMINI_API_KEY must change cache key")

	t.Setenv("GEMINI_API_KEY", "")
	accountsFile := filepath.Join(home, ".gemini", "google_accounts.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(accountsFile), 0o755))
	require.NoError(t, os.WriteFile(accountsFile, []byte(`{"active":"a@example.com"}`), 0o600))
	withAccount := defaultAntigravityCacheKey("/usr/local/bin/agy")
	assert.NotEqual(t, baseKey, withAccount, "writing google_accounts.json must change cache key")

	// Replacing ADC credentials at a stable path must also change the cache key.
	adcPath := filepath.Join(home, "adc.json")
	require.NoError(t, os.WriteFile(adcPath, []byte(`{"client_email":"a@example.iam.gserviceaccount.com"}`), 0o600))
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", adcPath)
	adcKey1 := defaultAntigravityCacheKey("/usr/local/bin/agy")
	assert.NotEqual(t, withAccount, adcKey1)

	require.NoError(t, os.WriteFile(adcPath, []byte(`{"client_email":"b-longer@example.iam.gserviceaccount.com"}`), 0o600))
	future := time.Now().Add(2 * time.Second)
	require.NoError(t, os.Chtimes(adcPath, future, future))
	adcKey2 := defaultAntigravityCacheKey("/usr/local/bin/agy")
	assert.NotEqual(t, adcKey1, adcKey2, "replacing credential file at stable GOOGLE_APPLICATION_CREDENTIALS path must change cache key")
}

func TestAntigravityHarnessProviderSupportedEffortLevels(t *testing.T) {
	t.Parallel()

	newProviderWithOutput := func(cfg *latest.HarnessConfig, out string, listErr error) (antigravityHarnessProvider, *int) {
		calls := 0
		cache := newAntigravityCatalogCache(
			func(string) (string, error) { return "/fake/agy", nil },
			func(context.Context, string) (string, error) {
				calls++
				return out, listErr
			},
			time.Now,
		)
		cache.cacheKey = func(binPath string) string { return binPath }
		base, err := NewProvider(cfg)
		require.NoError(t, err)
		return antigravityHarnessProvider{
			provider: provider{base},
			cfg:      *cfg,
			catalog:  cache,
		}, &calls
	}

	t.Run("empty model fails closed without invoking agy", func(t *testing.T) {
		t.Parallel()
		p, calls := newProviderWithOutput(&latest.HarnessConfig{Type: TypeAntigravity, Effort: "high"}, sampleAgyModelsOutput, nil)
		caps, err := p.SupportedEffortLevels(t.Context())
		require.NoError(t, err)
		assert.Empty(t, caps.Levels)
		assert.Empty(t, caps.Current)
		assert.Empty(t, caps.Model)
		assert.Zero(t, *calls)
	})

	t.Run("tier-suffixed model infers current tier and returns normalized base model", func(t *testing.T) {
		t.Parallel()
		p, _ := newProviderWithOutput(&latest.HarnessConfig{Type: TypeAntigravity, Model: "gemini-4-hydrogen-high"}, sampleAgyModelsOutput, nil)
		caps, err := p.SupportedEffortLevels(t.Context())
		require.NoError(t, err)
		assert.Equal(t, []effort.Level{effort.Low, effort.Medium, effort.High}, caps.Levels)
		assert.Equal(t, effort.High, caps.Current)
		assert.Equal(t, "gemini-4-hydrogen", caps.Model)
	})

	t.Run("explicit effort overrides tier-suffixed model's inferred current level", func(t *testing.T) {
		t.Parallel()
		p, _ := newProviderWithOutput(&latest.HarnessConfig{Type: TypeAntigravity, Model: "gemini-4-hydrogen-high", Effort: "low"}, sampleAgyModelsOutput, nil)
		caps, err := p.SupportedEffortLevels(t.Context())
		require.NoError(t, err)
		assert.Equal(t, []effort.Level{effort.Low, effort.Medium, effort.High}, caps.Levels)
		assert.Equal(t, effort.Low, caps.Current)
		assert.Equal(t, "gemini-4-hydrogen", caps.Model)
	})

	t.Run("base model leaves current and normalized model empty until effort is set", func(t *testing.T) {
		t.Parallel()
		p, _ := newProviderWithOutput(&latest.HarnessConfig{Type: TypeAntigravity, Model: "gemini-3.1-pro"}, sampleAgyModelsOutput, nil)
		caps, err := p.SupportedEffortLevels(t.Context())
		require.NoError(t, err)
		assert.Equal(t, []effort.Level{effort.Low, effort.High}, caps.Levels)
		assert.Empty(t, caps.Current)
		assert.Empty(t, caps.Model)
	})

	t.Run("non-adjustable model returns empty levels", func(t *testing.T) {
		t.Parallel()
		p, _ := newProviderWithOutput(&latest.HarnessConfig{Type: TypeAntigravity, Model: "gemini-pro-orchestrator"}, sampleAgyModelsOutput, nil)
		caps, err := p.SupportedEffortLevels(t.Context())
		require.NoError(t, err)
		assert.Empty(t, caps.Levels)
		assert.Empty(t, caps.Current)
	})

	t.Run("catalog failure fails closed", func(t *testing.T) {
		t.Parallel()
		p, _ := newProviderWithOutput(&latest.HarnessConfig{Type: TypeAntigravity, Model: "gemini-4-hydrogen-high"}, "", errors.New("offline"))
		caps, err := p.SupportedEffortLevels(t.Context())
		require.Error(t, err)
		assert.Empty(t, caps.Levels)
		assert.Empty(t, caps.Current)
	})
}

func TestAntigravityHarnessProviderResolvedProvider(t *testing.T) {
	t.Parallel()

	newProvider := func(cfg *latest.HarnessConfig, out string, listErr error) antigravityHarnessProvider {
		cache := newAntigravityCatalogCache(
			func(string) (string, error) { return "/fake/agy", nil },
			func(context.Context, string) (string, error) { return out, listErr },
			time.Now,
		)
		cache.cacheKey = func(binPath string) string { return binPath }
		base, err := NewProvider(cfg)
		require.NoError(t, err)
		return antigravityHarnessProvider{
			provider: provider{base},
			cfg:      *cfg,
			catalog:  cache,
		}
	}

	t.Run("normalizes confirmed tier-suffixed model when effort is set", func(t *testing.T) {
		t.Parallel()
		p := newProvider(&latest.HarnessConfig{
			Type:   TypeAntigravity,
			Model:  "gemini-4-hydrogen-high",
			Effort: "low",
		}, sampleAgyModelsOutput, nil)

		cmd := p.resolvedProvider(t.Context()).PrintCommand("hello")
		assert.Contains(t, cmd, "--model 'gemini-4-hydrogen'")
		assert.NotContains(t, cmd, "gemini-4-hydrogen-high")
		assert.Contains(t, cmd, "--effort 'low'")
	})

	t.Run("preserves tier-suffixed model verbatim when effort is empty", func(t *testing.T) {
		t.Parallel()
		p := newProvider(&latest.HarnessConfig{
			Type:  TypeAntigravity,
			Model: "gemini-4-hydrogen-high",
		}, sampleAgyModelsOutput, nil)

		cmd := p.resolvedProvider(t.Context()).PrintCommand("hello")
		assert.Contains(t, cmd, "--model 'gemini-4-hydrogen-high'")
		assert.NotContains(t, cmd, "--effort")
	})

	t.Run("does not strip suffix from unconfirmed standalone model", func(t *testing.T) {
		t.Parallel()
		p := newProvider(&latest.HarnessConfig{
			Type:   TypeAntigravity,
			Model:  "custom-single-high",
			Effort: "low",
		}, sampleAgyModelsOutput, nil)

		cmd := p.resolvedProvider(t.Context()).PrintCommand("hello")
		assert.Contains(t, cmd, "--model 'custom-single-high'")
		assert.Contains(t, cmd, "--effort 'low'")
	})

	t.Run("does not strip suffix when catalog discovery fails", func(t *testing.T) {
		t.Parallel()
		p := newProvider(&latest.HarnessConfig{
			Type:   TypeAntigravity,
			Model:  "gemini-4-hydrogen-high",
			Effort: "low",
		}, "", errors.New("offline"))

		cmd := p.resolvedProvider(t.Context()).PrintCommand("hello")
		assert.Contains(t, cmd, "--model 'gemini-4-hydrogen-high'")
		assert.Contains(t, cmd, "--effort 'low'")
	})
}

func TestAntigravityFactoryShimRunAndResume(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script shim test")
	}

	dir := t.TempDir()
	argsLog := filepath.Join(dir, "agy.args")
	modelsCalls := filepath.Join(dir, "models.calls")
	failRun := filepath.Join(dir, "fail.run")
	script := `#!/bin/sh
if [ "$1" = "models" ]; then
  printf 'x' >> ` + modelsCalls + `
  printf 'gemini-4-hydrogen-high\tGemini 4 Hydrogen (High)\n'
  printf 'gemini-4-hydrogen-medium\tGemini 4 Hydrogen (Medium)\n'
  printf 'gemini-4-hydrogen-low\tGemini 4 Hydrogen (Low)\n'
  exit 0
fi
if [ -f ` + failRun + ` ]; then
  echo "simulated error" >&2
  exit 1
fi
printf '%s\n' "$@" > ` + argsLog + `
printf '{"event":"init","conversation_id":"conv-42"}\n'
printf '{"event":"result","result":{"conversation_id":"conv-42","status":"SUCCESS","response":"ok"}}\n'
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "agy"), []byte(script), 0o755))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	p, err := Factory(&latest.HarnessConfig{
		Type:   TypeAntigravity,
		Model:  "gemini-4-hydrogen-high",
		Effort: "low",
	})
	require.NoError(t, err)

	resolver, ok := p.(harness.EffortResolver)
	require.True(t, ok, "antigravity factory provider must implement harness.EffortResolver")

	caps, err := resolver.SupportedEffortLevels(t.Context())
	require.NoError(t, err)
	assert.Equal(t, []effort.Level{effort.Low, effort.Medium, effort.High}, caps.Levels)
	assert.Equal(t, effort.Low, caps.Current)
	assert.Equal(t, "gemini-4-hydrogen", caps.Model)

	require.NoError(t, p.Run(t.Context(), "first prompt", func(harness.Event) {}))
	args, err := os.ReadFile(argsLog)
	require.NoError(t, err)
	assert.Contains(t, string(args), "--model\ngemini-4-hydrogen\n")
	assert.NotContains(t, string(args), "gemini-4-hydrogen-high")
	assert.Contains(t, string(args), "--effort\nlow\n")

	require.NoError(t, p.Resume(t.Context(), "conv-42", "second prompt", func(harness.Event) {}))
	args, err = os.ReadFile(argsLog)
	require.NoError(t, err)
	assert.Contains(t, string(args), "--model\ngemini-4-hydrogen\n")
	assert.Contains(t, string(args), "--effort\nlow\n")
	assert.Contains(t, string(args), "--resume\nconv-42\n")

	// A failed turn invalidates the cached catalog so the next lookup refreshes.
	require.NoError(t, os.WriteFile(failRun, []byte("1"), 0o600))
	require.Error(t, p.Run(t.Context(), "failing prompt", func(harness.Event) {}))
	_, err = resolver.SupportedEffortLevels(t.Context())
	require.NoError(t, err)
	rawCalls, err := os.ReadFile(modelsCalls)
	require.NoError(t, err)
	assert.Len(t, rawCalls, 2, "failed turn must invalidate cache so next discovery refreshes")
}
