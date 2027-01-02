package server

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/api"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/runtime"
)

type recordingInputRuntime struct {
	*fakeRuntime

	mu            sync.Mutex
	steered       []runtime.QueuedMessage
	followedUp    []runtime.QueuedMessage
	steerErr      func(runtime.QueuedMessage) error
	followUpErr   func(runtime.QueuedMessage) error
	steerCalls    int
	followUpCalls int
}

func newRecordingInputRuntime() *recordingInputRuntime {
	return &recordingInputRuntime{fakeRuntime: &fakeRuntime{}}
}

func (r *recordingInputRuntime) Steer(_ context.Context, msg runtime.QueuedMessage) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.steerCalls++
	if r.steerErr != nil {
		if err := r.steerErr(msg); err != nil {
			return err
		}
	}
	r.steered = append(r.steered, msg)
	return nil
}

func (r *recordingInputRuntime) FollowUp(_ context.Context, msg runtime.QueuedMessage) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.followUpCalls++
	if r.followUpErr != nil {
		if err := r.followUpErr(msg); err != nil {
			return err
		}
	}
	r.followedUp = append(r.followedUp, msg)
	return nil
}

func (r *recordingInputRuntime) snapshot() (steered, followedUp []runtime.QueuedMessage) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.steered), slices.Clone(r.followedUp)
}

func TestTurnInputRouter_Steer(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	router := newTurnInputRouter()

	t.Run("nil runtime", func(t *testing.T) {
		t.Parallel()
		err := router.Steer(ctx, nil, []api.Message{{Content: "hi"}})
		assert.ErrorIs(t, err, ErrSessionNotRunning)
	})

	t.Run("closing runtime", func(t *testing.T) {
		t.Parallel()
		rt := &activeRuntimes{runtime: newRecordingInputRuntime()}
		rt.state.markClosing()

		err := router.Steer(ctx, rt, []api.Message{{Content: "hi"}})
		assert.ErrorIs(t, err, ErrSessionNotRunning)
	})

	t.Run("forwards content and multi-content", func(t *testing.T) {
		t.Parallel()
		rec := newRecordingInputRuntime()
		rt := &activeRuntimes{runtime: rec}
		parts := []chat.MessagePart{{Type: chat.MessagePartTypeText, Text: "part"}}

		err := router.Steer(ctx, rt, []api.Message{
			{Content: "first"},
			{Content: "second", MultiContent: parts},
		})
		require.NoError(t, err)

		steered, _ := rec.snapshot()
		require.Len(t, steered, 2)
		assert.Equal(t, "first", steered[0].Content)
		assert.Equal(t, "second", steered[1].Content)
		assert.Equal(t, parts, steered[1].MultiContent)
	})

	t.Run("stops on first error", func(t *testing.T) {
		t.Parallel()
		wantErr := errors.New("steer buffer full")
		rec := newRecordingInputRuntime()
		rec.steerErr = func(msg runtime.QueuedMessage) error {
			if msg.Content == "fail" {
				return wantErr
			}
			return nil
		}
		rt := &activeRuntimes{runtime: rec}

		err := router.Steer(ctx, rt, []api.Message{
			{Content: "ok"},
			{Content: "fail"},
			{Content: "unreachable"},
		})
		require.ErrorIs(t, err, wantErr)

		steered, _ := rec.snapshot()
		require.Len(t, steered, 1)
		assert.Equal(t, "ok", steered[0].Content)
	})
}

func TestTurnInputRouter_FollowUp_IdempotencyAndRollback(t *testing.T) {
	t.Parallel()

	ctx := t.Context()

	t.Run("deduplicates same key per session", func(t *testing.T) {
		t.Parallel()
		router := newTurnInputRouter()
		rec := newRecordingInputRuntime()
		rt := &activeRuntimes{runtime: rec}

		streaming, dup, err := router.FollowUp(ctx, "s1", rt, func() bool { return true }, []api.Message{{Content: "one"}}, "k1")
		require.NoError(t, err)
		assert.True(t, streaming)
		assert.False(t, dup)

		streaming, dup, err = router.FollowUp(ctx, "s1", rt, func() bool { return true }, []api.Message{{Content: "one"}}, "k1")
		require.NoError(t, err)
		assert.False(t, streaming)
		assert.True(t, dup)

		// Same key on a different session does not collide.
		streaming, dup, err = router.FollowUp(ctx, "s2", rt, func() bool { return false }, []api.Message{{Content: "two"}}, "k1")
		require.NoError(t, err)
		assert.False(t, streaming)
		assert.False(t, dup)

		_, followedUp := rec.snapshot()
		require.Len(t, followedUp, 2)
		assert.Equal(t, "one", followedUp[0].Content)
		assert.Equal(t, "two", followedUp[1].Content)
	})

	t.Run("empty key is never deduplicated", func(t *testing.T) {
		t.Parallel()
		router := newTurnInputRouter()
		rec := newRecordingInputRuntime()
		rt := &activeRuntimes{runtime: rec}

		for range 2 {
			_, dup, err := router.FollowUp(ctx, "s1", rt, nil, []api.Message{{Content: "repeat"}}, "")
			require.NoError(t, err)
			assert.False(t, dup)
		}

		_, followedUp := rec.snapshot()
		assert.Len(t, followedUp, 2)
	})

	t.Run("rolls back key on runtime error", func(t *testing.T) {
		t.Parallel()
		router := newTurnInputRouter()
		wantErr := errors.New("queue full")
		shouldFail := true
		rec := newRecordingInputRuntime()
		rec.followUpErr = func(runtime.QueuedMessage) error {
			if shouldFail {
				return wantErr
			}
			return nil
		}
		rt := &activeRuntimes{runtime: rec}

		streaming, dup, err := router.FollowUp(ctx, "s1", rt, func() bool { return true }, []api.Message{{Content: "retry-me"}}, "k-retry")
		require.ErrorIs(t, err, wantErr)
		assert.False(t, streaming)
		assert.False(t, dup)

		shouldFail = false
		streaming, dup, err = router.FollowUp(ctx, "s1", rt, func() bool { return true }, []api.Message{{Content: "retry-me"}}, "k-retry")
		require.NoError(t, err)
		assert.True(t, streaming)
		assert.False(t, dup)

		_, followedUp := rec.snapshot()
		require.Len(t, followedUp, 1)
		assert.Equal(t, "retry-me", followedUp[0].Content)
	})

	t.Run("nil or closing runtime does not reserve key", func(t *testing.T) {
		t.Parallel()
		router := newTurnInputRouter()
		rec := newRecordingInputRuntime()

		_, dup, err := router.FollowUp(ctx, "s1", nil, nil, []api.Message{{Content: "msg"}}, "k-closing")
		require.ErrorIs(t, err, ErrSessionNotRunning)
		assert.False(t, dup)

		closing := &activeRuntimes{runtime: rec}
		closing.state.markClosing()
		_, dup, err = router.FollowUp(ctx, "s1", closing, nil, []api.Message{{Content: "msg"}}, "k-closing")
		require.ErrorIs(t, err, ErrSessionNotRunning)
		assert.False(t, dup)

		live := &activeRuntimes{runtime: rec}
		_, dup, err = router.FollowUp(ctx, "s1", live, nil, []api.Message{{Content: "msg"}}, "k-closing")
		require.NoError(t, err)
		assert.False(t, dup)

		_, followedUp := rec.snapshot()
		require.Len(t, followedUp, 1)
	})
}

func TestTurnInputRouter_FollowUp_InjectorVsRuntimeQueue(t *testing.T) {
	t.Parallel()

	ctx := t.Context()

	t.Run("registered injector bypasses runtime queue and isStreaming", func(t *testing.T) {
		t.Parallel()
		router := newTurnInputRouter()
		rec := newRecordingInputRuntime()
		rt := &activeRuntimes{runtime: rec}

		var injected []string
		router.RegisterInjector("s1", func(_ context.Context, content string) {
			injected = append(injected, content)
		})

		isStreamingCalled := false
		streaming, dup, err := router.FollowUp(ctx, "s1", rt, func() bool {
			isStreamingCalled = true
			return false
		}, []api.Message{{Content: "a"}, {Content: "b"}}, "k-inj")

		require.NoError(t, err)
		assert.True(t, streaming)
		assert.False(t, dup)
		assert.False(t, isStreamingCalled)
		assert.Equal(t, []string{"a", "b"}, injected)
		_, followedUp := rec.snapshot()
		assert.Empty(t, followedUp)
	})

	t.Run("without injector routes to runtime queue and reports isStreaming", func(t *testing.T) {
		t.Parallel()
		router := newTurnInputRouter()
		rec := newRecordingInputRuntime()
		rt := &activeRuntimes{runtime: rec}
		parts := []chat.MessagePart{{Type: chat.MessagePartTypeText, Text: "p"}}

		streaming, dup, err := router.FollowUp(ctx, "s1", rt, func() bool { return true }, []api.Message{
			{Content: "queued", MultiContent: parts},
		}, "")
		require.NoError(t, err)
		assert.True(t, streaming)
		assert.False(t, dup)

		_, followedUp := rec.snapshot()
		require.Len(t, followedUp, 1)
		assert.Equal(t, "queued", followedUp[0].Content)
		assert.Equal(t, parts, followedUp[0].MultiContent)
	})
}

func TestTurnInputRouter_Recall(t *testing.T) {
	t.Parallel()

	ctx := t.Context()

	t.Run("prefers RecallInjector over FollowUpInjector and propagates recall context", func(t *testing.T) {
		t.Parallel()
		router := newTurnInputRouter()
		wantErr := errors.New("recall backlog full")

		var gotRecall bool
		var gotContent string
		followUpCalled := false

		router.RegisterInjector("s1", func(context.Context, string) {
			followUpCalled = true
		})
		router.RegisterRecallInjector("s1", func(ctx context.Context, content string) error {
			gotRecall = runtime.IsRecall(ctx)
			gotContent = content
			return wantErr
		})

		err := router.Recall(ctx, "s1", runtime.QueuedMessage{Content: "bg done", Recall: true}, func(context.Context, runtime.QueuedMessage) error {
			t.Fatal("fallback must not be called when recall injector is registered")
			return nil
		})
		require.ErrorIs(t, err, wantErr)
		assert.True(t, gotRecall)
		assert.Equal(t, "bg done", gotContent)
		assert.False(t, followUpCalled)
	})

	t.Run("falls back to FollowUpInjector with recall context", func(t *testing.T) {
		t.Parallel()
		router := newTurnInputRouter()
		var gotRecall bool
		var gotContent string

		router.RegisterInjector("s1", func(ctx context.Context, content string) {
			gotRecall = runtime.IsRecall(ctx)
			gotContent = content
		})

		err := router.Recall(ctx, "s1", runtime.QueuedMessage{Content: "idle recall", Recall: true}, func(context.Context, runtime.QueuedMessage) error {
			t.Fatal("fallback must not be called when follow-up injector is registered")
			return nil
		})
		require.NoError(t, err)
		assert.True(t, gotRecall)
		assert.Equal(t, "idle recall", gotContent)
	})

	t.Run("invokes fallback when no injector registered", func(t *testing.T) {
		t.Parallel()
		router := newTurnInputRouter()
		var got runtime.QueuedMessage

		err := router.Recall(ctx, "s1", runtime.QueuedMessage{Content: "fallback-msg", Recall: true}, func(_ context.Context, msg runtime.QueuedMessage) error {
			got = msg
			return nil
		})
		require.NoError(t, err)
		assert.Equal(t, "fallback-msg", got.Content)
		assert.True(t, got.Recall)
	})

	t.Run("nil fallback returns ErrSessionNotRunning", func(t *testing.T) {
		t.Parallel()
		router := newTurnInputRouter()
		err := router.Recall(ctx, "s1", runtime.QueuedMessage{Content: "x"}, nil)
		assert.ErrorIs(t, err, ErrSessionNotRunning)
	})

	t.Run("registering nil unregisters injectors", func(t *testing.T) {
		t.Parallel()
		router := newTurnInputRouter()
		router.RegisterInjector("s1", func(context.Context, string) {
			t.Fatal("unregistered follow-up injector must not run")
		})
		router.RegisterRecallInjector("s1", func(context.Context, string) error {
			t.Fatal("unregistered recall injector must not run")
			return nil
		})

		router.RegisterInjector("s1", nil)
		router.RegisterRecallInjector("s1", nil)

		fallbackCalled := false
		err := router.Recall(ctx, "s1", runtime.QueuedMessage{Content: "after-clear"}, func(context.Context, runtime.QueuedMessage) error {
			fallbackCalled = true
			return nil
		})
		require.NoError(t, err)
		assert.True(t, fallbackCalled)
	})
}

func TestTurnInputRouter_Drop(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	router := newTurnInputRouter()
	rec := newRecordingInputRuntime()
	rt := &activeRuntimes{runtime: rec}

	var s2Injected []string
	var s2Recalled []string
	router.RegisterInjector("s1", func(context.Context, string) {})
	router.RegisterRecallInjector("s1", func(context.Context, string) error { return nil })
	router.RegisterInjector("s2", func(_ context.Context, content string) {
		s2Injected = append(s2Injected, content)
	})
	router.RegisterRecallInjector("s2", func(_ context.Context, content string) error {
		s2Recalled = append(s2Recalled, content)
		return nil
	})

	// Reserve idempotency keys on both sessions.
	_, dup, err := router.FollowUp(ctx, "s1", rt, nil, []api.Message{{Content: "m1"}}, "k1")
	require.NoError(t, err)
	assert.False(t, dup)
	_, dup, err = router.FollowUp(ctx, "s2", rt, nil, []api.Message{{Content: "m2"}}, "k1")
	require.NoError(t, err)
	assert.False(t, dup)

	router.Drop("s1")

	// s1: idempotency key is accepted again, FollowUp routes to runtime queue, Recall hits fallback.
	streaming, dup, err := router.FollowUp(ctx, "s1", rt, func() bool { return false }, []api.Message{{Content: "after-drop"}}, "k1")
	require.NoError(t, err)
	assert.False(t, streaming)
	assert.False(t, dup)
	_, followedUp := rec.snapshot()
	require.Len(t, followedUp, 1)
	assert.Equal(t, "after-drop", followedUp[0].Content)

	fallbackCalled := false
	err = router.Recall(ctx, "s1", runtime.QueuedMessage{Content: "r1"}, func(context.Context, runtime.QueuedMessage) error {
		fallbackCalled = true
		return nil
	})
	require.NoError(t, err)
	assert.True(t, fallbackCalled)

	// s2: unaffected by Drop("s1").
	_, dup, err = router.FollowUp(ctx, "s2", rt, nil, []api.Message{{Content: "dup"}}, "k1")
	require.NoError(t, err)
	assert.True(t, dup)
	assert.Equal(t, []string{"m2"}, s2Injected)

	err = router.Recall(ctx, "s2", runtime.QueuedMessage{Content: "r2"}, func(context.Context, runtime.QueuedMessage) error {
		t.Fatal("s2 recall injector must remain registered")
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"r2"}, s2Recalled)

	// Nil receiver is safe.
	var nilRouter *turnInputRouter
	assert.NotPanics(t, func() {
		nilRouter.RegisterInjector("s1", func(context.Context, string) {})
		nilRouter.RegisterRecallInjector("s1", func(context.Context, string) error { return nil })
		nilRouter.Drop("s1")
	})
}

func TestTurnInputRouter_ConcurrentAccess(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	router := newTurnInputRouter()
	sessions := []string{"s0", "s1", "s2", "s3"}
	runtimes := make([]*activeRuntimes, len(sessions))
	for i := range sessions {
		runtimes[i] = &activeRuntimes{runtime: newRecordingInputRuntime()}
	}

	var wg sync.WaitGroup
	for g := range 8 {
		wg.Go(func() {
			for i := range 50 {
				idx := (g + i) % len(sessions)
				sid := sessions[idx]
				rt := runtimes[idx]

				switch i % 6 {
				case 0:
					router.RegisterInjector(sid, func(context.Context, string) {})
				case 1:
					router.RegisterRecallInjector(sid, func(context.Context, string) error { return nil })
				case 2:
					_ = router.Steer(ctx, rt, []api.Message{{Content: "steer"}})
				case 3:
					key := fmt.Sprintf("k-%d", i%5)
					_, _, _ = router.FollowUp(ctx, sid, rt, func() bool { return true }, []api.Message{{Content: "follow"}}, key)
				case 4:
					_ = router.Recall(ctx, sid, runtime.QueuedMessage{Content: "recall", Recall: true}, func(context.Context, runtime.QueuedMessage) error {
						return nil
					})
				case 5:
					router.Drop(sid)
				}
			}
		})
	}
	wg.Wait()
}
