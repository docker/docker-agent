package server

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/config"
	"github.com/docker/docker-agent/pkg/internal/sqlitestoretest"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/team"
)

func TestRuntimeFactory_ResolveSource(t *testing.T) {
	t.Parallel()

	t.Run("exact match preferred over stable-key sibling", func(t *testing.T) {
		t.Parallel()

		f := &runtimeFactory{
			sources: config.Sources{
				gordonKey("v9-light"): config.NewBytesSource("light", []byte("light")),
				gordonKey("v9-dev"):   config.NewBytesSource("dev", []byte("dev")),
			},
		}

		got, err := f.resolveSource(gordonKey("v9-dev"))
		require.NoError(t, err)
		assert.Equal(t, "dev", got.Name())
	})

	t.Run("unambiguous stable-key fallback across volatile URL params", func(t *testing.T) {
		t.Parallel()

		f := &runtimeFactory{
			sources: config.Sources{
				gordonKey("v9-dev"): config.NewBytesSource("dev", []byte("dev")),
			},
		}

		got, err := f.resolveSource(gordonKey("v9-light"))
		require.NoError(t, err)
		assert.Equal(t, "dev", got.Name())
	})

	t.Run("ambiguous fallback returns ErrAgentNotFound", func(t *testing.T) {
		t.Parallel()

		f := &runtimeFactory{
			sources: config.Sources{
				gordonKey("v9-light"): config.NewBytesSource("light", []byte("light")),
				gordonKey("v9-dev"):   config.NewBytesSource("dev", []byte("dev")),
			},
		}

		_, err := f.resolveSource(gordonKey("v9-canary"))
		require.ErrorIs(t, err, ErrAgentNotFound)
	})

	t.Run("unknown key returns ErrAgentNotFound", func(t *testing.T) {
		t.Parallel()

		f := &runtimeFactory{
			sources: config.Sources{
				gordonKey("v9-dev"): config.NewBytesSource("dev", []byte("dev")),
			},
		}

		_, err := f.resolveSource(url.QueryEscape("http://localhost:7777/other-agent?gordonTag=v9-dev"))
		require.ErrorIs(t, err, ErrAgentNotFound)
	})
}

func TestRuntimeFactory_SourceLoadError(t *testing.T) {
	t.Parallel()

	f := &runtimeFactory{}

	require.ErrorIs(t, f.sourceLoadError("agent", context.Canceled), context.Canceled)
	require.ErrorIs(t, f.sourceLoadError("agent", context.DeadlineExceeded), context.DeadlineExceeded)

	fetchErr := fmt.Errorf("fetch failed: %w", config.ErrSourceFetchFailed)
	wrappedFetch := f.sourceLoadError("agent", fetchErr)
	require.ErrorIs(t, wrappedFetch, ErrAgentSourceUnavailable)
	require.ErrorIs(t, wrappedFetch, config.ErrSourceFetchFailed)

	otherErr := errors.New("bad yaml")
	wrappedOther := f.sourceLoadError("agent", otherErr)
	require.ErrorIs(t, wrappedOther, otherErr)
	assert.NotErrorIs(t, wrappedOther, ErrAgentSourceUnavailable)
}

func TestRuntimeFactory_Build_FailedBuildKeepsPendingSafetyDefault(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	store := sqlitestoretest.OpenMemory(t)
	sources := config.Sources{
		"agent.yaml":  config.NewBytesSource("agent.yaml", []byte(authorSafetyConfig)),
		"strict.yaml": config.NewBytesSource("strict.yaml", []byte(strictRootConfig)),
	}
	f := newRuntimeFactory(ctx, sources, store, 0, offlineRuntimeConfig())

	sess := session.New()
	require.NoError(t, store.AddSession(ctx, sess))
	f.MarkPendingSafetyDefault(sess.ID)

	buildErr := errors.New("post-team-load build failure")
	f.newRuntime = func(context.Context, *team.Team, ...runtime.Opt) (runtime.Runtime, error) {
		return nil, buildErr
	}

	run, titleGen, tm, err := f.Build(ctx, sess, "agent.yaml", "root", nil)
	require.ErrorIs(t, err, buildErr)
	assert.Nil(t, run)
	assert.Nil(t, titleGen)
	assert.Nil(t, tm)

	assert.Equal(t, session.SafetyPolicy(""), sess.GetSafetyPolicy())
	stored, err := store.GetSession(ctx, sess.ID)
	require.NoError(t, err)
	assert.Equal(t, session.SafetyPolicy(""), stored.GetSafetyPolicy())
	_, pending := f.pendingSafetyDefaults.Load(sess.ID)
	assert.True(t, pending, "pending marker must survive a failed build")

	f.newRuntime = nil
	run, _, _, err = f.Build(ctx, sess, "strict.yaml", "root", nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = run.Close() })

	assert.Equal(t, session.SafetyPolicyStrict, sess.GetSafetyPolicy())
	stored, err = store.GetSession(ctx, sess.ID)
	require.NoError(t, err)
	assert.Equal(t, session.SafetyPolicyStrict, stored.GetSafetyPolicy())
	_, pending = f.pendingSafetyDefaults.Load(sess.ID)
	assert.False(t, pending, "pending marker must be consumed after successful build")
}

func TestRuntimeFactory_Build_OneShotAuthorSafetyDefault(t *testing.T) {
	t.Parallel()

	newFactory := func(t *testing.T) (*runtimeFactory, session.Store) {
		t.Helper()
		store := sqlitestoretest.OpenMemory(t)
		sources := config.Sources{
			"agent.yaml":  config.NewBytesSource("agent.yaml", []byte(authorSafetyConfig)),
			"plain.yaml":  config.NewBytesSource("plain.yaml", []byte(plainConfig)),
			"strict.yaml": config.NewBytesSource("strict.yaml", []byte(strictRootConfig)),
		}
		return newRuntimeFactory(t.Context(), sources, store, 0, offlineRuntimeConfig()), store
	}

	t.Run("agent safety overrides runtime safety and commits once", func(t *testing.T) {
		t.Parallel()

		ctx := t.Context()
		f, store := newFactory(t)

		sess := session.New()
		require.NoError(t, store.AddSession(ctx, sess))
		f.MarkPendingSafetyDefault(sess.ID)

		var received []runtime.Event
		run, _, _, err := f.Build(ctx, sess, "agent.yaml", "root", func(ev runtime.Event) {
			received = append(received, ev)
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = run.Close() })

		assert.Equal(t, session.SafetyPolicyBalanced, sess.GetSafetyPolicy())
		stored, err := store.GetSession(ctx, sess.ID)
		require.NoError(t, err)
		assert.Equal(t, session.SafetyPolicyBalanced, stored.GetSafetyPolicy())

		lr, ok := run.(*runtime.LocalRuntime)
		require.True(t, ok, "Build must return *runtime.LocalRuntime, got %T", run)
		lr.EmitElicitationRequestForTesting(runtime.ElicitationRequest("prompt", "form", nil, "", "eid-1", "", sess.ID, nil, "root"))
		assert.Len(t, received, 1, "elicitationSink passed to Build must receive emitted elicitation events")

		// A subsequent build against a different default must not overwrite the committed policy.
		run2, _, _, err := f.Build(ctx, sess, "strict.yaml", "root", nil)
		require.NoError(t, err)
		t.Cleanup(func() { _ = run2.Close() })
		assert.Equal(t, session.SafetyPolicyBalanced, sess.GetSafetyPolicy())
	})

	t.Run("ClearPendingSafetyDefault before first build prevents seeding", func(t *testing.T) {
		t.Parallel()

		ctx := t.Context()
		f, store := newFactory(t)

		sess := session.New()
		require.NoError(t, store.AddSession(ctx, sess))
		f.MarkPendingSafetyDefault(sess.ID)
		f.ClearPendingSafetyDefault(sess.ID)

		run, _, _, err := f.Build(ctx, sess, "agent.yaml", "root", nil)
		require.NoError(t, err)
		t.Cleanup(func() { _ = run.Close() })

		assert.Equal(t, session.SafetyPolicy(""), sess.GetSafetyPolicy())
	})

	t.Run("first build without defaults consumes marker", func(t *testing.T) {
		t.Parallel()

		ctx := t.Context()
		f, store := newFactory(t)

		sess := session.New()
		require.NoError(t, store.AddSession(ctx, sess))
		f.MarkPendingSafetyDefault(sess.ID)

		run, _, _, err := f.Build(ctx, sess, "plain.yaml", "root", nil)
		require.NoError(t, err)
		t.Cleanup(func() { _ = run.Close() })

		assert.Equal(t, session.SafetyPolicy(""), sess.GetSafetyPolicy())
		_, pending := f.pendingSafetyDefaults.Load(sess.ID)
		assert.False(t, pending)

		// Later build against a config with a default must not seed the session.
		run2, _, _, err := f.Build(ctx, sess, "strict.yaml", "root", nil)
		require.NoError(t, err)
		t.Cleanup(func() { _ = run2.Close() })

		assert.Equal(t, session.SafetyPolicy(""), sess.GetSafetyPolicy())
	})
}

func TestSessionManager_ReplacedSourcesOptionIsAuthoritative(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	store := session.NewInMemorySessionStore()
	initial := config.Sources{
		"initial.yaml": config.NewBytesSource("initial.yaml", []byte(plainConfig)),
	}
	replaceSources := func(sm *SessionManager) {
		sm.Sources = config.Sources{
			"replacement.yaml": config.NewBytesSource("replacement.yaml", []byte(plainConfig)),
		}
	}

	sm := NewSessionManager(ctx, initial, store, 0, offlineRuntimeConfig(), replaceSources)

	require.Contains(t, sm.Sources, "replacement.yaml")
	require.NotContains(t, sm.Sources, "initial.yaml")

	cfg, err := sm.LoadAgentConfig(ctx, "replacement.yaml")
	require.NoError(t, err)
	require.NotNil(t, cfg)

	_, err = sm.LoadAgentConfig(ctx, "initial.yaml")
	require.ErrorIs(t, err, ErrAgentNotFound)

	toolCount, err := sm.GetAgentToolCount(ctx, "replacement.yaml", "root")
	require.NoError(t, err)
	assert.GreaterOrEqual(t, toolCount, 0)

	sess, err := sm.CreateSession(ctx, session.New())
	require.NoError(t, err)

	run, _, _, err := sm.factory.Build(ctx, sess, "replacement.yaml", "root", sm.sessionElicitationSink(sess.ID))
	require.NoError(t, err)
	t.Cleanup(func() { _ = run.Close() })

	failedRun, _, _, err := sm.factory.Build(ctx, sess, "initial.yaml", "root", nil)
	require.ErrorIs(t, err, ErrAgentNotFound)
	assert.Nil(t, failedRun)
}
