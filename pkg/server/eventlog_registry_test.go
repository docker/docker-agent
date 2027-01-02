package server

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEventLogRegistry_LazyAdoption(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		r := newEventLogRegistry()
		const id = "sess-adopt"

		r.append(id, "lazy-event")
		require.True(t, r.has(id))

		lazyPE, ok := r.logs.Load(id)
		require.True(t, ok)
		require.True(t, lazyPE.lazy)

		streamCtx, cancelStream := context.WithCancel(t.Context())
		defer cancelStream()

		var (
			mu       sync.Mutex
			received []seqEvent
		)
		streamDone := make(chan struct{})
		go func() {
			defer close(streamDone)
			ok := r.stream(streamCtx, id, nil, func(seq uint64, event any) {
				mu.Lock()
				defer mu.Unlock()
				received = append(received, seqEvent{seq: seq, event: event})
			})
			assert.True(t, ok)
		}()
		synctest.Wait()

		mu.Lock()
		require.Len(t, received, 1)
		assert.Equal(t, seqEvent{seq: 1, event: "lazy-event"}, received[0])
		mu.Unlock()

		pumped := make(chan struct{})
		r.register(id, func(ctx context.Context, send func(any)) {
			send("source-event")
			close(pumped)
			<-ctx.Done()
		})
		<-pumped
		synctest.Wait()

		adoptedPE, ok := r.logs.Load(id)
		require.True(t, ok)
		assert.False(t, adoptedPE.lazy, "adopted entry must no longer be marked lazy")
		assert.Same(t, lazyPE.log, adoptedPE.log, "register must adopt the existing lazy eventLog")

		seq, ok := r.lastSeq(id)
		require.True(t, ok)
		assert.Equal(t, uint64(2), seq)

		r.drop(id)
		synctest.Wait()

		select {
		case <-streamDone:
		default:
			t.Fatal("drop must stop the adopted pump and close live streams")
		}
		assert.False(t, r.has(id))

		mu.Lock()
		defer mu.Unlock()
		require.Len(t, received, 3)
		assert.Equal(t, seqEvent{seq: 1, event: "lazy-event"}, received[0])
		assert.Equal(t, seqEvent{seq: 2, event: "source-event"}, received[1])
		assert.Equal(t, uint64(3), received[2].seq)
		exited, ok := received[2].event.(sessionExitedEvent)
		require.True(t, ok, "final event must be sessionExitedEvent, got %T", received[2].event)
		assert.Equal(t, "session_exited", exited.Type)
	})
}

func TestEventLogRegistry_TombstoneRejectsRegisterAndEnsure(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		r := newEventLogRegistry()

		// Session that had an active log before drop.
		r.append("sess-active", "before-drop")
		require.True(t, r.has("sess-active"))
		r.drop("sess-active")

		// Session that never had a log before drop.
		r.drop("sess-never-seen")

		for _, id := range []string{"sess-active", "sess-never-seen"} {
			assert.False(t, r.has(id))
			assert.Nil(t, r.ensure(id), "ensure must return nil for tombstoned session %s", id)

			r.append(id, "after-drop")
			assert.False(t, r.has(id), "append must not resurrect tombstoned session %s", id)

			var called atomic.Bool
			r.register(id, func(context.Context, func(any)) {
				called.Store(true)
			})
			synctest.Wait()

			assert.False(t, r.has(id), "register must not resurrect tombstoned session %s", id)
			assert.False(t, called.Load(), "register must never invoke src for tombstoned session %s", id)
		}
	})
}

func TestEventLogRegistry_DetachSequenceContinuity(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		r := newEventLogRegistry()
		const id = "sess-detach"

		pumped1 := make(chan struct{})
		r.register(id, func(ctx context.Context, send func(any)) {
			send("ev-1")
			send("ev-2")
			close(pumped1)
			<-ctx.Done()
		})
		<-pumped1

		cursor, ok := r.lastSeq(id)
		require.True(t, ok)
		require.Equal(t, uint64(2), cursor)

		r.detach(id)
		synctest.Wait()
		assert.False(t, r.has(id), "detach must remove the log")

		// Re-registering continues sequence numbering without a gap.
		pumped2 := make(chan struct{})
		r.register(id, func(ctx context.Context, send func(any)) {
			send("ev-3")
			close(pumped2)
			<-ctx.Done()
		})
		<-pumped2

		seq, ok := r.lastSeq(id)
		require.True(t, ok)
		assert.Equal(t, uint64(3), seq)

		streamCtx, cancelStream := context.WithCancel(t.Context())
		var replayed []seqEvent
		require.True(t, r.stream(streamCtx, id, &cursor, func(s uint64, ev any) {
			replayed = append(replayed, seqEvent{seq: s, event: ev})
			cancelStream()
		}))
		require.Equal(t, []seqEvent{{seq: 3, event: "ev-3"}}, replayed)

		// Detaching again and lazily appending also continues numbering.
		r.detach(id)
		synctest.Wait()
		r.append(id, "ev-4")

		seq, ok = r.lastSeq(id)
		require.True(t, ok)
		assert.Equal(t, uint64(4), seq)

		// drop clears saved sequence state and tombstones the session.
		r.drop(id)
		synctest.Wait()
		assert.False(t, r.has(id))
		func() {
			r.mu.Lock()
			defer r.mu.Unlock()
			_, hasLastSeq := r.lastSeqs[id]
			_, isDeleted := r.deleted.Load(id)
			assert.False(t, hasLastSeq, "drop must clear saved lastSeq")
			assert.True(t, isDeleted, "drop must tombstone the session")
		}()
	})
}

func TestEventLogRegistry_AppendIfExists(t *testing.T) {
	t.Parallel()

	r := newEventLogRegistry()
	const id = "sess-if-exists"

	r.appendIfExists(id, "ignored")
	assert.False(t, r.has(id), "appendIfExists must not create a log")

	r.ensure(id)
	t.Cleanup(func() { r.drop(id) })

	r.appendIfExists(id, "recorded")
	seq, ok := r.lastSeq(id)
	require.True(t, ok)
	assert.Equal(t, uint64(1), seq)
}

func TestEventLogRegistry_ConcurrentRegisterDropAppend(t *testing.T) {
	t.Parallel()

	const sessions = 16
	r := newEventLogRegistry()

	for i := range sessions {
		id := "sess-race-" + string(rune('a'+i))
		var wg sync.WaitGroup
		start := make(chan struct{})

		wg.Go(func() {
			<-start
			for range 8 {
				r.register(id, func(ctx context.Context, send func(any)) {
					send("from-source")
					select {
					case <-ctx.Done():
					case <-t.Context().Done():
					}
				})
			}
		})
		wg.Go(func() {
			<-start
			for range 16 {
				r.ensure(id)
				r.append(id, "lazy")
				r.appendIfExists(id, "if-exists")
			}
		})
		wg.Go(func() {
			<-start
			for range 8 {
				r.detach(id)
				_, _ = r.lastSeq(id)
				_ = r.has(id)
			}
		})
		wg.Go(func() {
			<-start
			r.drop(id)
		})

		close(start)
		wg.Wait()

		// Once drop has completed, no interleaving may leave a live log behind.
		assert.False(t, r.has(id), "no concurrent interleaving with drop may leave a log behind for %s", id)
		assert.Nil(t, r.ensure(id))
	}
}
