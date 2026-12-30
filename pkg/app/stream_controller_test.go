package app

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/runtime"
)

func TestStreamController_OperationTrackingAndContextReuse(t *testing.T) {
	t.Parallel()

	var sc streamController

	op1Ctx := sc.beginOperation(t.Context())
	require.Same(t, op1Ctx, sc.operationContext(op1Ctx), "already-stamped context must be reused")

	ev1 := operationEvent(op1Ctx, runtime.StreamStarted("s1", "root"))
	assert.True(t, sc.isCurrentOperation(ev1))

	op2Ctx := sc.operationContext(t.Context())
	ev2 := operationEvent(op2Ctx, runtime.StreamStarted("s1", "root"))
	assert.False(t, sc.isCurrentOperation(ev1))
	assert.True(t, sc.isCurrentOperation(ev2))

	// Untagged events are always accepted as current, including on a nil App.
	assert.True(t, sc.isCurrentOperation(runtime.StreamStarted("s1", "root")))
	assert.True(t, sc.isCurrentOperation(runtime.SessionTitle("s1", "title")))
	assert.True(t, (*App)(nil).IsCurrentOperation(runtime.StreamStarted("s1", "root")))
	assert.True(t, (*App)(nil).IsCurrentOperation(runtime.SessionTitle("s1", "title")))
	assert.False(t, (*App)(nil).IsCurrentOperation(ev1))
}

func TestStreamController_CancelActiveClearsAndIsIdempotent(t *testing.T) {
	t.Parallel()

	var sc streamController
	var firstCalls, secondCalls atomic.Int32

	sc.prepareRun(t.Context(), func() { firstCalls.Add(1) })
	sc.cancelActive()
	sc.cancelActive()
	assert.Equal(t, int32(1), firstCalls.Load())

	sc.prepareRun(t.Context(), func() { firstCalls.Add(1) })
	sc.prepareRun(t.Context(), func() { secondCalls.Add(1) })
	sc.cancelActive()
	assert.Equal(t, int32(1), firstCalls.Load(), "replaced cancel func must not be called")
	assert.Equal(t, int32(1), secondCalls.Load())
}

func TestStreamController_RunGuardedEnforcesStreamGuardAndDeletion(t *testing.T) {
	t.Parallel()

	t.Run("holds guard for run duration and releases after", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			var sc streamController
			var mu sync.Mutex
			sc.setStreamGuard(&mu)

			release := make(chan struct{})
			ran := make(chan struct{})
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			sc.runGuarded(ctx, cancel, nil, nil, func(context.Context) {
				close(ran)
				<-release
			}, nil)

			synctest.Wait()
			select {
			case <-ran:
			default:
				t.Fatal("expected run callback to start")
			}
			require.False(t, mu.TryLock(), "guard must be held while run is active")

			close(release)
			synctest.Wait()
			require.True(t, mu.TryLock(), "guard must be released once run completes")
			mu.Unlock()
		})
	})

	t.Run("invokes onReject when guard is deleted", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			var sc streamController
			sc.setStreamGuard(&deletedStreamGuard{})

			var ran, rejected atomic.Bool
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			sc.runGuarded(ctx, cancel, nil, nil, func(context.Context) {
				ran.Store(true)
			}, func(context.Context) {
				rejected.Store(true)
			})

			synctest.Wait()
			assert.False(t, ran.Load())
			assert.True(t, rejected.Load())
		})
	})

	t.Run("skips run when canceled while waiting for guard", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			var sc streamController
			guard := &signalingLocker{
				locked:   make(chan struct{}),
				release:  make(chan struct{}),
				unlocked: make(chan struct{}),
			}
			sc.setStreamGuard(guard)

			var ran atomic.Bool
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			sc.runGuarded(ctx, cancel, nil, nil, func(context.Context) {
				ran.Store(true)
			}, nil)

			<-guard.locked
			sc.cancelActive()
			close(guard.release)
			<-guard.unlocked
			synctest.Wait()

			assert.False(t, ran.Load())
		})
	})
}
