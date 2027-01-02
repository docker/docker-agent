package app

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/runtime"
)

func newTestEventHub(ctx context.Context) *eventHub {
	var hub eventHub
	hub.init(ctx, time.Millisecond)
	return &hub
}

func TestEventHub_StartOnceBindsOwnerCancellation(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		hub := newTestEventHub(t.Context())
		ownerCtx, cancelOwner := context.WithCancel(t.Context())
		defer cancelOwner()

		var initCalls atomic.Int32
		hub.start(ownerCtx, func() { initCalls.Add(1) })
		hub.start(t.Context(), func() { initCalls.Add(1) })
		require.Equal(t, int32(1), initCalls.Load())

		subDone := make(chan struct{})
		go func() {
			defer close(subDone)
			hub.subscribeWith(t.Context(), func(tea.Msg) {})
		}()
		synctest.Wait()
		require.False(t, hub.isClosed())

		cancelOwner()
		synctest.Wait()
		require.True(t, hub.isClosed())
		select {
		case <-subDone:
		default:
			t.Fatal("subscriber did not exit after owner cancellation")
		}
	})
}

func TestEventHub_RetireBumpsGenerationAndPurgesReliableQueues(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		hub := newTestEventHub(ctx)
		oldCtx := hub.eventContext(ctx)
		require.True(t, hub.isCurrentGeneration(0))
		require.False(t, hub.isRetired(oldCtx))

		release := make(chan struct{})
		ready := make(chan struct{})
		var received []tea.Msg
		go hub.subscribeReliable(ctx, func(msg tea.Msg) {
			select {
			case <-release:
			case <-ctx.Done():
				return
			}
			received = append(received, msg)
		}, WithSubscriptionReady(func() { close(ready) }))
		<-ready

		// First event blocks in callback; second stays queued behind it.
		first := runtime.SessionTitle("s1", "first")
		stale := runtime.SessionTitle("s1", "stale")
		hub.send(oldCtx, first)
		hub.send(oldCtx, stale)
		synctest.Wait()

		gen := hub.retire()
		require.Equal(t, uint64(1), gen)
		require.False(t, hub.isCurrentGeneration(0))
		require.True(t, hub.isCurrentGeneration(1))
		require.True(t, hub.isRetired(oldCtx))

		fresh := runtime.SessionTitle("s2", "fresh")
		hub.send(hub.eventContext(ctx), fresh)
		synctest.Wait()

		close(release)
		synctest.Wait()

		assert.Equal(t, []tea.Msg{first, fresh}, received)
	})
}

func TestEventHub_PumpForwardsLiveAndDrainsCanceled(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		hub := newTestEventHub(ctx)

		liveEvent := runtime.SessionTitle("s1", "live")
		hub.pump(hub.eventContext(ctx), func(sink runtime.EventSink) {
			sink.Emit(liveEvent)
		})
		synctest.Wait()

		require.Len(t, hub.events, 1)
		stamped, ok := (<-hub.events).(generationEvent)
		require.True(t, ok)
		assert.Equal(t, uint64(0), stamped.generation)
		assert.Same(t, liveEvent, stamped.inner)

		pumpCtx, cancelPump := context.WithCancel(ctx)
		started := make(chan struct{})
		drained := make(chan struct{})
		hub.pump(pumpCtx, func(sink runtime.EventSink) {
			close(started)
			<-pumpCtx.Done()
			for range 64 {
				sink.Emit(runtime.SessionTitle("s1", "after-cancel"))
			}
			close(drained)
		})
		<-started
		cancelPump()
		synctest.Wait()

		select {
		case <-drained:
		default:
			t.Fatal("canceled pump producer was not drained")
		}
		assert.Empty(t, hub.events)
	})
}

func TestBudgetWarningObserverDoesNotDeliverRetiredGeneration(t *testing.T) {
	t.Parallel()
	hub := newTestEventHub(t.Context())
	observer := &eventSubscriber{ch: make(chan tea.Msg, 2), budgetWarningObserver: true}
	hub.addSubscriber(observer)
	defer hub.removeSubscriber(observer)

	hub.setBudgetWarningOwner("owner")
	stale := runtime.WarningForSession("owner", "stale", "worker").(*runtime.WarningEvent)
	require.False(t, hub.publishBudgetWarning(stale, 0, "owner"), "observer cannot accept the owner receipt")
	generation := hub.retire()
	hub.setBudgetWarningOwner("owner")
	fresh := runtime.WarningForSession("owner", "fresh", "worker").(*runtime.WarningEvent)
	require.False(t, hub.publishBudgetWarning(fresh, generation, "owner"))

	var received []tea.Msg
	for range 2 {
		select {
		case msg := <-observer.ch:
			sendSubscriberEvent(msg, func(msg tea.Msg) { received = append(received, msg) })
		default:
			t.Fatal("observer queue did not receive the notification")
		}
	}
	require.Equal(t, []tea.Msg{fresh}, received)
}
