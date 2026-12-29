package agui

import (
	"context"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/config"
	"github.com/docker/docker-agent/pkg/internal/serveteam"
	"github.com/docker/docker-agent/pkg/modelsdev"
	"github.com/docker/docker-agent/pkg/paths"
	"github.com/docker/docker-agent/pkg/session"
)

// The production entry point serves the endpoint behind its auth token and
// returns once its context is canceled.
func TestRun_ServesUntilCanceled(t *testing.T) {
	t.Parallel()

	ln := listen(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, "testdata/basic.yaml", "", filepath.Join(t.TempDir(), "session.db"), testRuntimeConfig(), ln, RunOptions{AuthToken: "secret"})
	}()

	post := func(token string) int {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://"+ln.Addr().String()+Path, strings.NewReader(`{"threadId":"t"}`))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		return resp.StatusCode
	}
	assert.Equal(t, http.StatusUnauthorized, post(""))
	assert.Equal(t, http.StatusBadRequest, post("secret"))

	cancel()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not return after its context was canceled")
	}
}

func TestRun_UnknownAgent(t *testing.T) {
	t.Parallel()

	err := Run(t.Context(), "testdata/basic.yaml", "missing", filepath.Join(t.TempDir(), "session.db"), testRuntimeConfig(), listen(t), RunOptions{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to get agent")
}

// Not parallel: overrides the global cache directory via paths.SetCacheDir.
func TestRunServer_ModelStoreFallback(t *testing.T) {
	paths.SetCacheDir(t.TempDir())
	t.Cleanup(func() { paths.SetCacheDir("") })

	loaded := &serveteam.Loaded{
		Team:      singleAgentTeam(script(text("ok"))),
		AgentName: "root",
		Safety:    autonomous,
	}
	offlineCtx, cancel := context.WithDeadline(t.Context(), time.Unix(0, 0))
	defer cancel()

	t.Run("default RuntimeConfig preserves embedded catalog fallback", func(t *testing.T) {
		srv := newRunServer(t.Context(), loaded, session.NewInMemorySessionStore(), testWorkspaceRoot, &config.RuntimeConfig{}, RunOptions{})
		require.NotNil(t, srv.modelStore)

		model, err := srv.modelStore.GetModel(offlineCtx, modelsdev.NewID("openai", "gpt-4o"))
		require.NoError(t, err)
		assert.Positive(t, model.Limit.Context)
		assert.NotNil(t, model.Cost)
	})

	t.Run("nil RuntimeConfig preserves embedded catalog fallback", func(t *testing.T) {
		srv := newRunServer(t.Context(), loaded, session.NewInMemorySessionStore(), testWorkspaceRoot, nil, RunOptions{})
		require.NotNil(t, srv.modelStore)

		model, err := srv.modelStore.GetModel(offlineCtx, modelsdev.NewID("openai", "gpt-4o"))
		require.NoError(t, err)
		assert.Positive(t, model.Limit.Context)
	})

	t.Run("caller fallback is reused from RuntimeConfig", func(t *testing.T) {
		rc := &config.RuntimeConfig{
			ModelsDevFallback: func() *modelsdev.Database {
				return &modelsdev.Database{Providers: map[string]modelsdev.Provider{
					"custom": {Models: map[string]modelsdev.Model{"m": {Name: "custom-fallback"}}},
				}}
			},
		}
		srv := newRunServer(t.Context(), loaded, session.NewInMemorySessionStore(), testWorkspaceRoot, rc, RunOptions{})
		expected, err := rc.ModelsDevStore()
		require.NoError(t, err)
		assert.Same(t, expected, srv.modelStore)

		model, err := srv.modelStore.GetModel(offlineCtx, modelsdev.NewID("custom", "m"))
		require.NoError(t, err)
		assert.Equal(t, "custom-fallback", model.Name)
	})

	t.Run("caller store override is reused directly", func(t *testing.T) {
		override := modelsdev.NewDatabaseStore(&modelsdev.Database{})
		rc := &config.RuntimeConfig{ModelsDevStoreOverride: override}
		srv := newRunServer(t.Context(), loaded, session.NewInMemorySessionStore(), testWorkspaceRoot, rc, RunOptions{})
		assert.Same(t, override, srv.modelStore)

		_, err := srv.modelStore.GetModel(offlineCtx, modelsdev.NewID("openai", "gpt-4o"))
		require.Error(t, err)
	})
}
