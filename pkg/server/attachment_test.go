package server

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/concurrent"
	"github.com/docker/docker-agent/pkg/session"
)

func waitClosed(t *testing.T, ch <-chan struct{}, msg string) {
	t.Helper()
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	select {
	case <-ch:
	case <-t.Context().Done():
		t.Fatalf("%s: context cancelled", msg)
	case <-timer.C:
		t.Fatalf("%s: timed out", msg)
	}
}

func assertPhasePredicates(t *testing.T, s *attachmentState, want attachmentPhase) {
	t.Helper()
	assert.Equal(t, want, s.currentPhase())
	assert.Equal(t, want == phaseLive, s.isLive())
	assert.Equal(t, want == phaseClosing || want == phaseClosingDeleting || want == phaseDeletedClosing, s.isClosing())
	assert.Equal(t, want == phaseDeleting || want == phaseClosingDeleting || want == phaseDeleted || want == phaseDeletedClosing, s.isDeleting())
	assert.Equal(t, want == phaseDeleted || want == phaseDeletedClosing, s.isDeleted())
}

func TestAttachmentState_PhaseTransitions(t *testing.T) {
	t.Parallel()

	t.Run("phase names", func(t *testing.T) {
		t.Parallel()
		assert.Equal(t, "live", phaseLive.String())
		assert.Equal(t, "closing", phaseClosing.String())
		assert.Equal(t, "deleting", phaseDeleting.String())
		assert.Equal(t, "closing_deleting", phaseClosingDeleting.String())
		assert.Equal(t, "deleted", phaseDeleted.String())
		assert.Equal(t, "deleted_closing", phaseDeletedClosing.String())
		assert.Equal(t, "unknown", attachmentPhase(99).String())
	})

	t.Run("live to closing is idempotent", func(t *testing.T) {
		t.Parallel()
		var s attachmentState
		assertPhasePredicates(t, &s, phaseLive)

		assert.True(t, s.markClosing())
		assertPhasePredicates(t, &s, phaseClosing)
		assert.False(t, s.markClosing())
		assertPhasePredicates(t, &s, phaseClosing)
	})

	t.Run("live to deleting and rollback", func(t *testing.T) {
		t.Parallel()
		var s attachmentState
		s.beginDelete()
		assertPhasePredicates(t, &s, phaseDeleting)

		s.abortDelete()
		assertPhasePredicates(t, &s, phaseLive)
	})

	t.Run("closing to closingDeleting and rollback preserves closing", func(t *testing.T) {
		t.Parallel()
		var s attachmentState
		require.True(t, s.markClosing())
		s.beginDelete()
		assertPhasePredicates(t, &s, phaseClosingDeleting)

		s.abortDelete()
		assertPhasePredicates(t, &s, phaseClosing)
	})

	t.Run("deleting to closingDeleting and rollback transitions to closing", func(t *testing.T) {
		t.Parallel()
		var s attachmentState
		s.beginDelete()
		assert.True(t, s.markClosing())
		assertPhasePredicates(t, &s, phaseClosingDeleting)
		assert.False(t, s.markClosing())

		s.abortDelete()
		assertPhasePredicates(t, &s, phaseClosing)
	})

	t.Run("deleted is irreversible and permits one-time detach cleanup", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name             string
			init             func(*attachmentState)
			wantAfterDelete  attachmentPhase
			wantFirstClosing bool
		}{
			{"live", func(*attachmentState) {}, phaseDeleted, true},
			{"deleting", func(s *attachmentState) { s.beginDelete() }, phaseDeleted, true},
			{"closing", func(s *attachmentState) { s.markClosing() }, phaseDeletedClosing, false},
			{"closing_deleting", func(s *attachmentState) { s.markClosing(); s.beginDelete() }, phaseDeletedClosing, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				var s attachmentState
				tc.init(&s)

				s.markDeleted()
				assertPhasePredicates(t, &s, tc.wantAfterDelete)

				assert.Equal(t, tc.wantFirstClosing, s.markClosing())
				assertPhasePredicates(t, &s, phaseDeletedClosing)
				assert.False(t, s.markClosing(), "second markClosing after delete must be a no-op")

				s.beginDelete()
				s.abortDelete()
				assertPhasePredicates(t, &s, phaseDeletedClosing)
			})
		}
	})
}

func TestAttachmentState_ConcurrentDeleteRefCounting(t *testing.T) {
	t.Parallel()

	t.Run("two overlapping deletes roll back only when last fails", func(t *testing.T) {
		t.Parallel()
		var mu sync.Mutex
		sessions := concurrent.NewMap[string, *activeRuntimes]()
		coord := newAttachmentCoordinator(&mu, sessions, attachmentHooks{})
		rs := &activeRuntimes{}
		sessions.Store("s1", rs)

		mu.Lock()
		tx1, ok1 := coord.beginDeleteLocked("s1")
		tx2, ok2 := coord.beginDeleteLocked("s1")
		require.True(t, ok1)
		require.True(t, ok2)
		ch := rs.state.deleteDone
		require.NotNil(t, ch)
		assert.Equal(t, 2, rs.state.deleteInFlight)
		assertPhasePredicates(t, &rs.state, phaseDeleting)

		// First delete fails: refcount drops to 1, stays deleting, channel stays open.
		tx1.abortLocked()
		assert.Equal(t, 1, rs.state.deleteInFlight)
		assertPhasePredicates(t, &rs.state, phaseDeleting)
		select {
		case <-ch:
			t.Fatal("deleteDone must stay open while another delete is in flight")
		default:
		}

		// Second delete fails: refcount reaches 0, rolls back to live, channel closes.
		tx2.abortLocked()
		mu.Unlock()

		assert.Equal(t, 0, rs.state.deleteInFlight)
		assertPhasePredicates(t, &rs.state, phaseLive)
		waitClosed(t, ch, "deleteDone must close after last delete aborts")
	})

	t.Run("failed delete does not roll back after concurrent delete succeeded", func(t *testing.T) {
		t.Parallel()
		var mu sync.Mutex
		sessions := concurrent.NewMap[string, *activeRuntimes]()
		coord := newAttachmentCoordinator(&mu, sessions, attachmentHooks{})
		rs := &activeRuntimes{}
		sessions.Store("s1", rs)

		mu.Lock()
		tx1, ok1 := coord.beginDeleteLocked("s1")
		tx2, ok2 := coord.beginDeleteLocked("s1")
		require.True(t, ok1)
		require.True(t, ok2)

		// tx1 commits the store delete and completes.
		rs.state.markDeleted()
		rs.state.completeDeleteLocked()
		// tx2 fails afterwards and aborts: deleted must stay terminal.
		tx2.abortLocked()
		mu.Unlock()

		_ = tx1
		assertPhasePredicates(t, &rs.state, phaseDeleted)
	})
}

func TestAttachmentState_DeleteChainAndSelectiveRollback(t *testing.T) {
	t.Parallel()

	t.Run("committed delete tears down multi-hop replacement chain", func(t *testing.T) {
		t.Parallel()
		var mu sync.Mutex
		sessions := concurrent.NewMap[string, *activeRuntimes]()
		dropped := 0
		coord := newAttachmentCoordinator(&mu, sessions, attachmentHooks{
			dropResources: func(string) { dropped++ },
		})

		a := &activeRuntimes{}
		b := &activeRuntimes{}
		c := &activeRuntimes{}
		sessions.Store("s1", c)

		mu.Lock()
		ch := make(chan struct{})
		a.state.deleteDone = ch
		a.state.replacedBy = b
		b.state.awaitingDelete = ch
		b.state.replacedBy = c
		c.state.awaitingDelete = ch

		coord.tearDownReplacementChainLocked("s1", a)
		mu.Unlock()

		assertPhasePredicates(t, &b.state, phaseDeleted)
		assertPhasePredicates(t, &c.state, phaseDeleted)
		assert.Nil(t, a.state.replacedBy)
		assert.Nil(t, b.state.replacedBy)
		assert.Nil(t, b.state.awaitingDelete)
		assert.Nil(t, c.state.awaitingDelete)
		_, stillRegistered := sessions.Load("s1")
		assert.False(t, stillRegistered)
		assert.Equal(t, 1, dropped)
	})

	t.Run("failed delete unlinks only replacements awaiting its own deleteDone", func(t *testing.T) {
		t.Parallel()
		var mu sync.Mutex
		sessions := concurrent.NewMap[string, *activeRuntimes]()
		coord := newAttachmentCoordinator(&mu, sessions, attachmentHooks{})

		a := &activeRuntimes{}
		b := &activeRuntimes{}
		c := &activeRuntimes{}
		sessions.Store("s1", a)

		mu.Lock()
		txA, ok := coord.beginDeleteLocked("s1")
		require.True(t, ok)
		chA := a.state.deleteDone

		// B replaced A while A's delete was in flight.
		a.state.replacedBy = b
		b.state.awaitingDelete = chA

		// B later started its own delete, and C replaced B awaiting B's delete.
		chB := make(chan struct{})
		b.state.deleteDone = chB
		b.state.replacedBy = c
		c.state.awaitingDelete = chB

		// A's delete fails: unlink A -> B, but preserve B -> C awaiting chB.
		txA.abortLocked()
		mu.Unlock()

		waitClosed(t, chA, "A's deleteDone must close on abort")
		assert.Nil(t, a.state.replacedBy)
		assert.Nil(t, b.state.awaitingDelete)
		assert.Equal(t, c, b.state.replacedBy, "B's own replacement link must be preserved")
		var wantB <-chan struct{} = chB
		assert.Equal(t, wantB, c.state.awaitingDelete, "C's awaitingDelete on B must be preserved")
	})
}

func TestAttachmentState_HandoffCommitsAndClearedModels(t *testing.T) {
	t.Parallel()

	var s attachmentState

	// Before handoffWaiting is set, commits are not buffered.
	s.withMetadataLock(func() func(*session.Session) {
		return func(*session.Session) {}
	})
	commits, cleared := s.drainHandoffState()
	assert.Empty(t, commits)
	assert.Empty(t, cleared)

	// Once handoffWaiting is set, non-nil commits are buffered in order and drained once.
	s.setHandoffWaiting()
	var order []int
	s.withMetadataLock(func() func(*session.Session) {
		return func(*session.Session) { order = append(order, 1) }
	})
	s.withMetadataLock(func() func(*session.Session) {
		return nil
	})
	s.withMetadataLock(func() func(*session.Session) {
		return func(*session.Session) { order = append(order, 2) }
	})

	s.recordClearedModel("")
	s.recordClearedModel("root")
	s.recordClearedModel("root")
	s.recordClearedModel("helper")

	commits, cleared = s.drainHandoffState()
	require.Len(t, commits, 2)
	for _, fn := range commits {
		fn(nil)
	}
	assert.Equal(t, []int{1, 2}, order)
	assert.Equal(t, map[string]struct{}{"root": {}, "helper": {}}, cleared)

	// Second drain returns empty.
	commits2, cleared2 := s.drainHandoffState()
	assert.Empty(t, commits2)
	assert.Empty(t, cleared2)
}

func TestAttachmentCoordinator_DrainCoalescing(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	sessions := concurrent.NewMap[string, *activeRuntimes]()
	var drainSpawns atomic.Int32
	drainStarted := make(chan struct{}, 1)
	coord := newAttachmentCoordinator(&mu, sessions, attachmentHooks{
		onDetachDrain: func() {
			if drainSpawns.Add(1) == 1 {
				drainStarted <- struct{}{}
			}
		},
	})

	att := coord.attach(t.Context(), "s1", &fakeRuntime{}, session.New(), nil)
	att.rs.state.modelSwitch.Lock()

	att.Detach()
	waitClosed(t, drainStarted, "first finishDetach must spawn a drain goroutine")

	// Repeated finishDetach calls while modelSwitch is held must coalesce.
	for range 10 {
		coord.finishDetach("s1", att.rs)
	}
	assert.Equal(t, int32(1), drainSpawns.Load())

	// Entry stays registered until modelSwitch is released.
	_, stillRegistered := sessions.Load("s1")
	assert.True(t, stillRegistered)

	att.rs.state.modelSwitch.Unlock()

	require.Eventually(t, func() bool {
		_, ok := sessions.Load("s1")
		return !ok
	}, 2*time.Second, time.Millisecond, "drain goroutine must remove closing attachment after modelSwitch unlocks")
	assert.False(t, att.rs.state.drainPending.Load())
}

func TestAttachmentCoordinator_DeleteTransactionRollbackAndCommit(t *testing.T) {
	t.Parallel()

	t.Run("rollback finishes pending detach on closing attachment", func(t *testing.T) {
		t.Parallel()
		var mu sync.Mutex
		sessions := concurrent.NewMap[string, *activeRuntimes]()
		coord := newAttachmentCoordinator(&mu, sessions, attachmentHooks{})
		att := coord.attach(t.Context(), "s1", &fakeRuntime{}, session.New(), nil)

		mu.Lock()
		tx, ok := coord.beginDeleteLocked("s1")
		require.True(t, ok)
		mu.Unlock()

		// Detach arrives while delete is in flight: entry stays registered.
		att.Detach()
		assertPhasePredicates(t, &att.rs.state, phaseClosingDeleting)
		_, stillRegistered := sessions.Load("s1")
		assert.True(t, stillRegistered)

		wantErr := errors.New("store delete failed")
		err := tx.execute(
			func() error { return wantErr },
			func() { t.Fatal("afterStoreDelete must not run on error") },
			func(*activeRuntimes) { t.Fatal("finishLocked must not run on error") },
		)
		require.ErrorIs(t, err, wantErr)
		assertPhasePredicates(t, &att.rs.state, phaseClosing)
		_, stillRegistered = sessions.Load("s1")
		assert.False(t, stillRegistered, "failed delete must trigger finishDetach and remove closing attachment")
	})

	t.Run("commit tears down replacement chain and wakes deleteDone waiters", func(t *testing.T) {
		t.Parallel()
		var mu sync.Mutex
		sessions := concurrent.NewMap[string, *activeRuntimes]()
		coord := newAttachmentCoordinator(&mu, sessions, attachmentHooks{})
		att1 := coord.attach(t.Context(), "s1", &fakeRuntime{}, session.New(), nil)

		mu.Lock()
		tx, ok := coord.beginDeleteLocked("s1")
		require.True(t, ok)
		deleteDone := att1.rs.state.deleteDone
		mu.Unlock()

		// Same-ID replacement attaches while delete is in flight.
		att2 := coord.attach(t.Context(), "s1", &fakeRuntime{}, session.New(), nil)
		require.NotNil(t, att2.rs.state.handoffDone)

		var steps []string
		err := tx.execute(
			func() error {
				steps = append(steps, "store")
				return nil
			},
			func() {
				steps = append(steps, "afterStore")
				assert.True(t, att1.Deleted())
			},
			func(rs *activeRuntimes) {
				steps = append(steps, "finish")
				assert.Equal(t, att1.rs, rs)
			},
		)
		require.NoError(t, err)
		assert.Equal(t, []string{"store", "afterStore", "finish"}, steps)

		waitClosed(t, deleteDone, "deleteDone must close after commit")
		waitClosed(t, att2.rs.state.handoffDone, "replacement handoff must finish after commit")
		assert.True(t, att1.Deleted())
		assert.True(t, att2.Deleted())
		_, stillRegistered := sessions.Load("s1")
		assert.False(t, stillRegistered)
	})
}
