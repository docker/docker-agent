package session

import (
	"database/sql"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/sqliteutil"
	"github.com/docker/docker-agent/pkg/tools"
)

func TestMigration033_LegacyNonemptyTitlesBecomeManual(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	db := openTestSQLiteDB(t)
	t.Cleanup(func() { _ = db.Close() })

	// Bootstrap schema and run migrations 1..32 to simulate a pre-033 database.
	_, err := db.ExecContext(ctx, `CREATE TABLE sessions (id TEXT PRIMARY KEY, messages TEXT, created_at TEXT)`)
	require.NoError(t, err)

	all := getAllMigrations()
	require.GreaterOrEqual(t, len(all), 33)
	preMgr := NewMigrationManagerWithMigrations(db, all[:32])
	require.NoError(t, preMgr.InitializeMigrations(ctx))

	now := time.Now().UTC().Format(time.RFC3339)
	_, err = db.ExecContext(ctx,
		`INSERT INTO sessions (id, origin, title, created_at) VALUES (?, 'run', ?, ?), (?, 'run', ?, ?), (?, 'run', ?, ?)`,
		"legacy-titled", "My Old Session", now,
		"legacy-empty", "", now,
		"legacy-spaces", "   ", now,
	)
	require.NoError(t, err)

	// Upgrade through migration 033 via NewSQLiteSessionStoreFromDB.
	store, err := NewSQLiteSessionStoreFromDB(ctx, db)
	require.NoError(t, err)

	titled, err := store.GetSession(ctx, "legacy-titled")
	require.NoError(t, err)
	assert.Equal(t, "My Old Session", titled.TitleState().Title)
	assert.Equal(t, TitleSourceManual, titled.TitleState().Source)
	_, claimed := titled.ClaimAutoTitleAttempt(5, true, 1)
	assert.False(t, claimed, "legacy nonempty title must be treated as manual/frozen")

	for _, id := range []string{"legacy-empty", "legacy-spaces"} {
		untitled, err := store.GetSession(ctx, id)
		require.NoError(t, err)
		assert.Equal(t, TitleSourceUnset, untitled.TitleState().Source)
		claim, ok := untitled.ClaimAutoTitleAttempt(1, true, 1)
		require.True(t, ok, "legacy empty title %s should remain eligible for auto-generation", id)
		assert.Equal(t, TitleAttemptInitial, claim.Kind)
	}
}

func TestSessionTitle_UnbackfilledLegacyNonemptyTreatedAsManual(t *testing.T) {
	t.Parallel()

	// Struct literal simulating an unbackfilled legacy session.
	legacy := &Session{ID: "legacy", Title: "Pre-existing Title"}
	assert.Equal(t, TitleSourceManual, legacy.TitleState().Source)

	_, ok := legacy.ClaimAutoTitleAttempt(3, true, 1)
	assert.False(t, ok)

	_, applied := legacy.ApplyAutoTitle(TitleAttemptClaim{
		Kind:            TitleAttemptInitial,
		ExpectedVersion: 0,
		AttemptNumber:   1,
		ReservedCalls:   1,
	}, "Overwrite", true, 1)
	assert.False(t, applied)
	assert.Equal(t, "Pre-existing Title", legacy.TitleSnapshot())

	// Also verify SQLite refuses to overwrite a raw row with title_source='' and nonempty title.
	ctx := t.Context()
	store := newTestSQLiteStore(t)
	_, err := store.db.ExecContext(ctx,
		`INSERT INTO sessions (id, origin, title, title_source, title_version, created_at) VALUES (?, 'run', ?, '', 0, ?)`,
		"raw-legacy", "Raw Legacy Title", time.Now().UTC().Format(time.RFC3339),
	)
	require.NoError(t, err)

	staleAuto := New(WithID("raw-legacy"))
	claim, ok := staleAuto.ClaimAutoTitleAttempt(1, true, 1)
	require.True(t, ok)
	_, committed, err := store.CommitAutoTitle(ctx, staleAuto, claim, "Bad Auto", true, 1)
	require.NoError(t, err)
	assert.False(t, committed)

	// Even a full-session UpdateSession with an auto title must not clobber the raw legacy title.
	_, ok = staleAuto.ApplyAutoTitle(claim, "Bad Auto", true, 1)
	require.True(t, ok)
	require.NoError(t, store.UpdateSession(ctx, staleAuto))

	reloaded, err := store.GetSession(ctx, "raw-legacy")
	require.NoError(t, err)
	assert.Equal(t, "Raw Legacy Title", reloaded.TitleSnapshot())
	assert.Equal(t, TitleSourceManual, reloaded.TitleState().Source)
}

func TestSessionTitle_AutoLifecycleAndBoundedAttemptsAcrossReload(t *testing.T) {
	t.Parallel()

	ctx := t.Context()

	t.Run("happy path initial + turn 3 refinement + stop", func(t *testing.T) {
		t.Parallel()
		store := newTestSQLiteStore(t)
		sess := New()
		require.NoError(t, store.AddSession(ctx, sess))

		// Turn 1: initial attempt succeeds (1 of 2 candidates used -> refund 1).
		claim1, ok, err := store.ClaimAutoTitleAttempt(ctx, sess, 1, true, 2)
		require.NoError(t, err)
		require.True(t, ok)
		assert.Equal(t, TitleAttemptInitial, claim1.Kind)
		assert.Equal(t, 1, claim1.AttemptNumber)
		assert.Equal(t, 2, claim1.MaxModelCalls)

		_, committed, err := store.CommitAutoTitle(ctx, sess, claim1, "Initial Title", true, 1)
		require.NoError(t, err)
		require.True(t, committed)

		// Turn 2: not eligible for refinement yet.
		_, ok, err = store.ClaimAutoTitleAttempt(ctx, sess, 2, true, 2)
		require.NoError(t, err)
		assert.False(t, ok)

		// Reload from SQLite and check turn 3 refinement.
		reloaded, err := store.GetSession(ctx, sess.ID)
		require.NoError(t, err)
		assert.Equal(t, TitleSourceAuto, reloaded.TitleState().Source)
		assert.Equal(t, 1, reloaded.TitleState().AutoAttempts)
		assert.Equal(t, 1, reloaded.TitleState().AutoModelCalls)
		assert.False(t, reloaded.TitleState().Refined)

		claim2, ok, err := store.ClaimAutoTitleAttempt(ctx, reloaded, 3, true, 2)
		require.NoError(t, err)
		require.True(t, ok)
		assert.Equal(t, TitleAttemptRefinement, claim2.Kind)
		assert.Equal(t, 2, claim2.AttemptNumber)

		_, committed, err = store.CommitAutoTitle(ctx, reloaded, claim2, "Refined Title", true, 2)
		require.NoError(t, err)
		require.True(t, committed)

		// Reload again: marked refined, never claims again.
		finalSess, err := store.GetSession(ctx, sess.ID)
		require.NoError(t, err)
		st := finalSess.TitleState()
		assert.Equal(t, "Refined Title", st.Title)
		assert.Equal(t, TitleSourceAuto, st.Source)
		assert.True(t, st.Refined)
		assert.Equal(t, 2, st.AutoAttempts)
		assert.Equal(t, 3, st.AutoModelCalls)

		_, ok, err = store.ClaimAutoTitleAttempt(ctx, finalSess, 4, true, 2)
		require.NoError(t, err)
		assert.False(t, ok)
	})

	t.Run("refinement KEEP persists refined=true and stops future attempts", func(t *testing.T) {
		t.Parallel()
		store := newTestSQLiteStore(t)
		sess := New()
		require.NoError(t, store.AddSession(ctx, sess))

		claim1, ok, err := store.ClaimAutoTitleAttempt(ctx, sess, 1, true, 1)
		require.NoError(t, err)
		require.True(t, ok)
		_, committed, err := store.CommitAutoTitle(ctx, sess, claim1, "Accurate Title", true, 1)
		require.NoError(t, err)
		require.True(t, committed)

		claim2, ok, err := store.ClaimAutoTitleAttempt(ctx, sess, 3, true, 1)
		require.NoError(t, err)
		require.True(t, ok)
		_, committed, err = store.CommitAutoTitle(ctx, sess, claim2, "Accurate Title", false, 1)
		require.NoError(t, err)
		require.True(t, committed)

		reloaded, err := store.GetSession(ctx, sess.ID)
		require.NoError(t, err)
		assert.Equal(t, "Accurate Title", reloaded.TitleSnapshot())
		assert.True(t, reloaded.TitleState().Refined)
		assert.Equal(t, 2, reloaded.TitleState().AutoAttempts)
		assert.Equal(t, 2, reloaded.TitleState().AutoModelCalls)

		_, ok, err = store.ClaimAutoTitleAttempt(ctx, reloaded, 4, true, 1)
		require.NoError(t, err)
		assert.False(t, ok)
	})

	t.Run("failures count toward MaxAutoTitleAttempts across reloads", func(t *testing.T) {
		t.Parallel()
		store := newTestSQLiteStore(t)
		sess := New()
		require.NoError(t, store.AddSession(ctx, sess))

		// Attempt 1 fails without committing a title.
		claim1, ok, err := store.ClaimAutoTitleAttempt(ctx, sess, 1, true, 1)
		require.NoError(t, err)
		require.True(t, ok)
		require.NoError(t, store.SettleAutoTitleAttempt(ctx, sess, claim1, 1))

		// Reload after failure 1.
		reloaded, err := store.GetSession(ctx, sess.ID)
		require.NoError(t, err)
		assert.Equal(t, 1, reloaded.TitleState().AutoAttempts)
		assert.Equal(t, 1, reloaded.TitleState().AutoModelCalls)

		// Attempt 2 fails.
		claim2, ok, err := store.ClaimAutoTitleAttempt(ctx, reloaded, 2, true, 1)
		require.NoError(t, err)
		require.True(t, ok)
		assert.Equal(t, 2, claim2.AttemptNumber)
		require.NoError(t, store.SettleAutoTitleAttempt(ctx, reloaded, claim2, 1))

		// Reload after failure 2; attempt 3 fails.
		reloaded, err = store.GetSession(ctx, sess.ID)
		require.NoError(t, err)
		claim3, ok, err := store.ClaimAutoTitleAttempt(ctx, reloaded, 3, true, 1)
		require.NoError(t, err)
		require.True(t, ok)
		assert.Equal(t, 3, claim3.AttemptNumber)
		require.NoError(t, store.SettleAutoTitleAttempt(ctx, reloaded, claim3, 1))

		// Reload after failure 3: exhausted, no 4th attempt allowed.
		reloaded, err = store.GetSession(ctx, sess.ID)
		require.NoError(t, err)
		assert.Equal(t, MaxAutoTitleAttempts, reloaded.TitleState().AutoAttempts)
		assert.Equal(t, 3, reloaded.TitleState().AutoModelCalls)
		_, ok, err = store.ClaimAutoTitleAttempt(ctx, reloaded, 4, true, 1)
		require.NoError(t, err)
		assert.False(t, ok)
	})

	t.Run("model call cap across fallbacks persists across reloads", func(t *testing.T) {
		t.Parallel()
		store := newTestSQLiteStore(t)
		sess := New()
		require.NoError(t, store.AddSession(ctx, sess))

		claim1, ok, err := store.ClaimAutoTitleAttempt(ctx, sess, 1, true, 8)
		require.NoError(t, err)
		require.True(t, ok)
		assert.Equal(t, MaxAutoTitleModelCalls, claim1.MaxModelCalls)
		// Attempt hit 4 fallback models before failing -> refunds 2.
		require.NoError(t, store.SettleAutoTitleAttempt(ctx, sess, claim1, 4))

		reloaded, err := store.GetSession(ctx, sess.ID)
		require.NoError(t, err)
		assert.Equal(t, 4, reloaded.TitleState().AutoModelCalls)

		claim2, ok, err := store.ClaimAutoTitleAttempt(ctx, reloaded, 2, true, 8)
		require.NoError(t, err)
		require.True(t, ok)
		assert.Equal(t, MaxAutoTitleModelCalls-4, claim2.MaxModelCalls)
		// Exhaust remaining 2 calls -> reaches MaxAutoTitleModelCalls on attempt 2.
		require.NoError(t, store.SettleAutoTitleAttempt(ctx, reloaded, claim2, 2))

		reloaded, err = store.GetSession(ctx, sess.ID)
		require.NoError(t, err)
		assert.Equal(t, 2, reloaded.TitleState().AutoAttempts)
		assert.Equal(t, MaxAutoTitleModelCalls, reloaded.TitleState().AutoModelCalls)
		_, ok, err = store.ClaimAutoTitleAttempt(ctx, reloaded, 3, true, 8)
		require.NoError(t, err)
		assert.False(t, ok, "reaching MaxAutoTitleModelCalls must stop further attempts even below MaxAutoTitleAttempts")
	})
}

func TestSessionTitle_CloneBranchAndForkOwnership(t *testing.T) {
	t.Parallel()

	t.Run("manual parent stays manual across clone, branch, and fork", func(t *testing.T) {
		t.Parallel()
		parent := New(WithTitle("Fixed Title"))
		parent.AddMessage(UserMessage("hi"))

		cloned := parent.Clone()
		assert.Equal(t, parent.TitleState(), cloned.TitleState())

		branched, err := BranchSession(parent, 1)
		require.NoError(t, err)
		assert.Equal(t, "Fixed Title (branched)", branched.TitleSnapshot())
		assert.Equal(t, TitleSourceManual, branched.TitleState().Source)
		_, ok := branched.ClaimAutoTitleAttempt(5, true, 1)
		assert.False(t, ok)

		forked, err := ForkSession(parent, 1)
		require.NoError(t, err)
		assert.Equal(t, "Fixed Title (fork 1)", forked.TitleSnapshot())
		assert.Equal(t, TitleSourceManual, forked.TitleState().Source)
		_, ok = forked.ClaimAutoTitleAttempt(5, true, 1)
		assert.False(t, ok)
	})

	t.Run("legacy nonempty parent stays manual across branch and fork", func(t *testing.T) {
		t.Parallel()
		parent := &Session{ID: "legacy-parent", Title: "Legacy Name"}
		parent.AddMessage(UserMessage("hi"))

		forked, err := ForkSession(parent, 1)
		require.NoError(t, err)
		assert.Equal(t, "Legacy Name (fork 1)", forked.TitleSnapshot())
		assert.Equal(t, TitleSourceManual, forked.TitleState().Source)
	})

	t.Run("auto parent carries auto and refined state", func(t *testing.T) {
		t.Parallel()
		parent := New()
		parent.AddMessage(UserMessage("hi"))
		claim, ok := parent.ClaimAutoTitleAttempt(1, true, 2)
		require.True(t, ok)
		_, ok = parent.ApplyAutoTitle(claim, "Auto Title", true, 2)
		require.True(t, ok)

		// Unrefined auto parent -> fork keeps auto provenance, attempt & model-call counts.
		forkUnrefined, err := ForkSession(parent, 1)
		require.NoError(t, err)
		assert.Equal(t, "Auto Title (fork 1)", forkUnrefined.TitleSnapshot())
		assert.Equal(t, TitleSourceAuto, forkUnrefined.TitleState().Source)
		assert.Equal(t, 1, forkUnrefined.TitleState().AutoAttempts)
		assert.Equal(t, 2, forkUnrefined.TitleState().AutoModelCalls)
		assert.False(t, forkUnrefined.TitleState().Refined)

		// Refine parent -> fork inherits refined=true so it won't re-refine.
		claimRefine, ok := parent.ClaimAutoTitleAttempt(3, true, 1)
		require.True(t, ok)
		_, ok = parent.ApplyAutoTitle(claimRefine, "Refined Auto Title", true, 1)
		require.True(t, ok)

		forkRefined, err := ForkSession(parent, 1)
		require.NoError(t, err)
		assert.Equal(t, "Refined Auto Title (fork 1)", forkRefined.TitleSnapshot())
		assert.Equal(t, TitleSourceAuto, forkRefined.TitleState().Source)
		assert.True(t, forkRefined.TitleState().Refined)
		_, ok = forkRefined.ClaimAutoTitleAttempt(5, true, 1)
		assert.False(t, ok)
	})

	t.Run("untitled parent produces untitled fork eligible for auto generation", func(t *testing.T) {
		t.Parallel()
		parent := New()
		parent.AddMessage(UserMessage("hi"))

		forked, err := ForkSession(parent, 1)
		require.NoError(t, err)
		assert.Empty(t, forked.TitleSnapshot())
		assert.Equal(t, TitleSourceUnset, forked.TitleState().Source)
		claim, ok := forked.ClaimAutoTitleAttempt(1, true, 1)
		require.True(t, ok)
		assert.Equal(t, TitleAttemptInitial, claim.Kind)
	})
}

func TestStore_OutOfOrderSnapshotsCannotOverwriteManualOrNewerTitle(t *testing.T) {
	t.Parallel()

	stores := []struct {
		name  string
		build func(t *testing.T) Store
	}{
		{"sqlite", func(t *testing.T) Store { t.Helper(); return newTestSQLiteStore(t) }},
		{"memory", func(t *testing.T) Store { t.Helper(); return NewInMemorySessionStore() }},
	}

	for _, tc := range stores {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			store := tc.build(t)
			tsStore := store.(TitleStateStore)

			// 1. Seed session with an auto-generated title (v1).
			sess := New()
			require.NoError(t, store.AddSession(ctx, sess))
			claim1, ok, err := tsStore.ClaimAutoTitleAttempt(ctx, sess, 1, true, 1)
			require.NoError(t, err)
			require.True(t, ok)
			_, committed, err := tsStore.CommitAutoTitle(ctx, sess, claim1, "Auto V1", true, 1)
			require.NoError(t, err)
			require.True(t, committed)

			// 2. Take a stale full-session snapshot BEFORE a manual edit.
			staleAutoSnapshot := sess.Clone()
			staleAutoSnapshot.SetTokensAndCost(100, 50, 0.01)

			// 3. Another writer applies a manual title edit (v2, manual).
			manualHandle := sess.Clone()
			manualHandle.SetTitle("User Fixed Title")
			require.NoError(t, store.UpdateSession(ctx, manualHandle))

			// 4. Stale full-session snapshot saves out of order (tokens update).
			require.NoError(t, store.UpdateSession(ctx, staleAutoSnapshot))

			reloaded, err := store.GetSession(ctx, sess.ID)
			require.NoError(t, err)
			assert.Equal(t, "User Fixed Title", reloaded.TitleSnapshot(), "stale auto snapshot must not overwrite manual title")
			assert.Equal(t, TitleSourceManual, reloaded.TitleState().Source)
			assert.Equal(t, int64(100), reloaded.InputTokens, "non-title fields still update")

			// 5. Stale manual snapshot (v2) saved AFTER a newer manual edit (v3) must not win.
			staleManual := reloaded.Clone()
			newerManual := reloaded.Clone()
			newerManual.SetTitle("User Fixed Title V2")
			require.NoError(t, store.UpdateSession(ctx, newerManual))
			require.NoError(t, store.UpdateSession(ctx, staleManual))

			reloaded, err = store.GetSession(ctx, sess.ID)
			require.NoError(t, err)
			assert.Equal(t, "User Fixed Title V2", reloaded.TitleSnapshot())

			// 6. Stale snapshot with lower AutoAttempts/AutoModelCalls must not regress counts.
			require.NoError(t, tsStore.SettleAutoTitleAttempt(ctx, reloaded, TitleAttemptClaim{AttemptNumber: 3, BaseModelCalls: 0}, 5))
			require.NoError(t, store.UpdateSession(ctx, staleAutoSnapshot))
			reloaded, err = store.GetSession(ctx, sess.ID)
			require.NoError(t, err)
			assert.Equal(t, 3, reloaded.TitleState().AutoAttempts)
			assert.Equal(t, 5, reloaded.TitleState().AutoModelCalls)

			// 7. Manual edit from a stale v0 handle beats stored auto v1 AND allows a follow-up manual edit.
			sess2 := New()
			require.NoError(t, store.AddSession(ctx, sess2))
			staleV0 := sess2.Clone()

			c, ok, err := tsStore.ClaimAutoTitleAttempt(ctx, sess2, 1, true, 1)
			require.NoError(t, err)
			require.True(t, ok)
			_, applied, err := tsStore.CommitAutoTitle(ctx, sess2, c, "Auto First", true, 1)
			require.NoError(t, err)
			require.True(t, applied)

			staleV0.SetTitle("Manual Override 1")
			require.NoError(t, store.UpdateSession(ctx, staleV0))
			reloaded2, err := store.GetSession(ctx, sess2.ID)
			require.NoError(t, err)
			assert.Equal(t, "Manual Override 1", reloaded2.TitleSnapshot())
			assert.Equal(t, TitleSourceManual, reloaded2.TitleState().Source)

			// Second manual edit on the same staleV0 handle must also succeed because UpdateSession synced its version.
			staleV0.SetTitle("Manual Override 2")
			require.NoError(t, store.UpdateSession(ctx, staleV0))
			reloaded2, err = store.GetSession(ctx, sess2.ID)
			require.NoError(t, err)
			assert.Equal(t, "Manual Override 2", reloaded2.TitleSnapshot())

			// 8. SaveManualTitle wins even when another writer already bumped stored manual version.
			externalBump := reloaded2.Clone()
			require.NoError(t, tsStore.SaveManualTitle(ctx, externalBump, "External Manual"))
			require.NoError(t, tsStore.SaveManualTitle(ctx, staleV0, "Explicit Local Manual"))
			reloaded2, err = store.GetSession(ctx, sess2.ID)
			require.NoError(t, err)
			assert.Equal(t, "Explicit Local Manual", reloaded2.TitleSnapshot())

			// 9. CommitManualRegeneratedTitle rejects stale regeneration when store moved past expectedVersion.
			staleRegenHandle := reloaded2.Clone()
			expectedVer := staleRegenHandle.TitleState().Version
			require.NoError(t, store.UpdateSessionTitle(ctx, sess2.ID, "Concurrent Manual Win"))
			_, committedRegen, err := tsStore.CommitManualRegeneratedTitle(ctx, staleRegenHandle, expectedVer, "Stale Regenerated")
			require.NoError(t, err)
			assert.False(t, committedRegen)
			assert.Equal(t, "Explicit Local Manual", staleRegenHandle.TitleSnapshot(), "rejected commit must not mutate handle")
			reloaded2, err = store.GetSession(ctx, sess2.ID)
			require.NoError(t, err)
			assert.Equal(t, "Concurrent Manual Win", reloaded2.TitleSnapshot())
		})
	}
}

func TestStore_ConcurrentTitleWritesRaceSafe(t *testing.T) {
	t.Parallel()

	stores := []struct {
		name  string
		build func(t *testing.T) Store
	}{
		{"sqlite", func(t *testing.T) Store { t.Helper(); return newTestSQLiteStore(t) }},
		{"memory", func(t *testing.T) Store { t.Helper(); return NewInMemorySessionStore() }},
	}

	for _, tc := range stores {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			store := tc.build(t)
			tsStore := store.(TitleStateStore)

			sess := New()
			require.NoError(t, store.AddSession(ctx, sess))

			// Claim an initial auto title attempt before concurrent manual writes begin.
			claim, ok, err := tsStore.ClaimAutoTitleAttempt(ctx, sess, 1, true, 1)
			require.NoError(t, err)
			require.True(t, ok)

			var wg sync.WaitGroup
			// Goroutine 1: tries to commit automatic title repeatedly.
			wg.Go(func() {
				for range 20 {
					_, _, _ = tsStore.CommitAutoTitle(ctx, sess, claim, "Stale Auto", true, 1)
				}
			})
			// Goroutine 2: writes full-session snapshots concurrently.
			wg.Go(func() {
				for i := range 20 {
					snap := sess.Clone()
					snap.SetUsage(int64(i), int64(i))
					_ = store.UpdateSession(ctx, snap)
				}
			})
			// Goroutine 3: applies manual title and persists it.
			wg.Go(func() {
				_ = tsStore.SaveManualTitle(ctx, sess, "Final Manual Title")
			})
			wg.Wait()

			reloaded, err := store.GetSession(ctx, sess.ID)
			require.NoError(t, err)
			assert.Equal(t, "Final Manual Title", reloaded.TitleSnapshot())
			assert.Equal(t, TitleSourceManual, reloaded.TitleState().Source)
		})
	}
}

func TestSQLiteSaveManualTitle_ReversedCompletionOrderPreservesNewerTitle(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	store := newTestSQLiteStore(t)
	sess := New()
	require.NoError(t, store.AddSession(ctx, sess))

	editACommitted := make(chan struct{})
	releaseEditA := make(chan struct{})
	var callNum int
	var mu sync.Mutex
	store.beforeApplyManualTitle = func() {
		mu.Lock()
		callNum++
		n := callNum
		mu.Unlock()
		if n == 1 {
			close(editACommitted)
			<-releaseEditA
		}
	}

	// Edit A commits SQLite v1, then pauses before updating the shared live sess.
	var wg sync.WaitGroup
	wg.Go(func() {
		assert.NoError(t, store.SaveManualTitle(ctx, sess, "Older Edit A"))
	})
	<-editACommitted

	// Edit B commits SQLite v2 and updates sess first.
	require.NoError(t, store.SaveManualTitle(ctx, sess, "Newer Edit B"))
	assert.Equal(t, "Newer Edit B", sess.TitleSnapshot())
	assert.Equal(t, int64(2), sess.TitleState().Version)

	// Edit A resumes: must NOT overwrite sess or promote "Older Edit A" to v3.
	close(releaseEditA)
	wg.Wait()

	assert.Equal(t, "Newer Edit B", sess.TitleSnapshot())
	assert.Equal(t, int64(2), sess.TitleState().Version)

	// A subsequent full-session metadata save must preserve "Newer Edit B".
	sess.SetUsage(42, 10)
	require.NoError(t, store.UpdateSession(ctx, sess))

	reloaded, err := store.GetSession(ctx, sess.ID)
	require.NoError(t, err)
	assert.Equal(t, "Newer Edit B", reloaded.TitleSnapshot())
	assert.Equal(t, int64(2), reloaded.TitleState().Version)
}

func TestSQLiteSaveManualTitle_InterveningMetadataSavePreservesNewerTitle(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	store := newTestSQLiteStore(t)
	sess := New(WithTitle("Initial Manual A"))
	require.NoError(t, store.AddSession(ctx, sess))
	assert.Equal(t, int64(1), sess.TitleState().Version)

	editBCommitted := make(chan struct{})
	releaseEditB := make(chan struct{})
	store.beforeApplyManualTitle = func() {
		close(editBCommitted)
		<-releaseEditB
	}

	// SaveManualTitle commits B at v2, then pauses before applying to sess.
	var wg sync.WaitGroup
	wg.Go(func() {
		assert.NoError(t, store.SaveManualTitle(ctx, sess, "Manual Edit B"))
	})
	<-editBCommitted

	// Unrelated metadata save runs on sess (which still holds A at v1).
	// It must reconcile both title text and version from SQLite, not just v2.
	sess.SetUsage(99, 12)
	require.NoError(t, store.UpdateSession(ctx, sess))

	assert.Equal(t, "Manual Edit B", sess.TitleSnapshot())
	assert.Equal(t, int64(2), sess.TitleState().Version)

	close(releaseEditB)
	wg.Wait()

	assert.Equal(t, "Manual Edit B", sess.TitleSnapshot())
	assert.Equal(t, int64(2), sess.TitleState().Version)

	reloaded, err := store.GetSession(ctx, sess.ID)
	require.NoError(t, err)
	assert.Equal(t, "Manual Edit B", reloaded.TitleSnapshot())
	assert.Equal(t, int64(2), reloaded.TitleState().Version)
	assert.Equal(t, int64(99), reloaded.InputTokens)
}

func TestStore_TwoIndependentHandlesShareAutoTitleBudget(t *testing.T) {
	t.Parallel()

	stores := []struct {
		name  string
		build func(t *testing.T) Store
	}{
		{"sqlite", func(t *testing.T) Store { t.Helper(); return newTestSQLiteStore(t) }},
		{"memory", func(t *testing.T) Store { t.Helper(); return NewInMemorySessionStore() }},
	}

	for _, tc := range stores {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			store := tc.build(t)
			tsStore := store.(TitleStateStore)

			seed := New()
			require.NoError(t, store.AddSession(ctx, seed))

			// Load two independent handles before either runs.
			handleA, err := store.GetSession(ctx, seed.ID)
			require.NoError(t, err)
			handleB, err := store.GetSession(ctx, seed.ID)
			require.NoError(t, err)

			// Handle A reserves all 6 calls (8 failing candidates) and spends them.
			claimA, ok, err := tsStore.ClaimAutoTitleAttempt(ctx, handleA, 1, true, 8)
			require.NoError(t, err)
			require.True(t, ok)
			assert.Equal(t, MaxAutoTitleModelCalls, claimA.MaxModelCalls)

			// Even while handle A is in flight, handle B must be rejected because all 6 calls are reserved.
			_, ok, err = tsStore.ClaimAutoTitleAttempt(ctx, handleB, 1, true, 8)
			require.NoError(t, err)
			assert.False(t, ok, "concurrent second handle must not overspend reserved budget")

			// After handle A settles all 6 failed calls, handle B must still be rejected sequentially.
			require.NoError(t, tsStore.SettleAutoTitleAttempt(ctx, handleA, claimA, MaxAutoTitleModelCalls))
			_, ok, err = tsStore.ClaimAutoTitleAttempt(ctx, handleB, 1, true, 8)
			require.NoError(t, err)
			assert.False(t, ok, "sequential second handle must see persisted exhausted budget")

			reloaded, err := store.GetSession(ctx, seed.ID)
			require.NoError(t, err)
			assert.Equal(t, 1, reloaded.TitleState().AutoAttempts)
			assert.Equal(t, MaxAutoTitleModelCalls, reloaded.TitleState().AutoModelCalls)
		})
	}
}

func TestSession_TitleConversationMessagesExcludesToolsAndImplicit(t *testing.T) {
	t.Parallel()

	sess := New()
	sess.AddMessage(ImplicitUserMessage("implicit transfer bootstrap"))
	sess.AddMessage(UserMessage("First visible question"))
	sess.AddMessage(NewAgentMessage("root", &chat.Message{
		Role:      chat.MessageRoleAssistant,
		ToolCalls: []tools.ToolCall{{ID: "1"}},
	}))
	sess.AddMessage(NewAgentMessage("root", &chat.Message{
		Role:       chat.MessageRoleTool,
		ToolCallID: "1",
		Content:    "giant tool output",
	}))
	sess.AddMessage(NewAgentMessage("root", &chat.Message{
		Role:    chat.MessageRoleAssistant,
		Content: "Here is the answer.",
	}))
	sess.AddMessage(UserMessage("", chat.MessagePart{Type: chat.MessagePartTypeText, Text: "Second visible question"}))

	msgs, userTurns := sess.TitleConversationMessages()
	assert.Equal(t, 2, userTurns)
	require.Len(t, msgs, 3)
	assert.Equal(t, chat.MessageRoleUser, msgs[0].Role)
	assert.Equal(t, "First visible question", msgs[0].Content)
	assert.Equal(t, chat.MessageRoleAssistant, msgs[1].Role)
	assert.Equal(t, "Here is the answer.", msgs[1].Content)
	assert.Equal(t, chat.MessageRoleUser, msgs[2].Role)
	assert.Equal(t, "Second visible question", msgs[2].Content)
}

func TestStore_InitiallyUnpersistedSessionAtomicDurableReservation(t *testing.T) {
	t.Parallel()

	stores := []struct {
		name  string
		build func(t *testing.T) Store
	}{
		{"sqlite", func(t *testing.T) Store { t.Helper(); return newTestSQLiteStore(t) }},
		{"memory", func(t *testing.T) Store { t.Helper(); return NewInMemorySessionStore() }},
	}

	for _, tc := range stores {
		t.Run(tc.name+"/full_reservation_blocks_second_handle_after_lazy_upsert", func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			store := tc.build(t)
			tsStore := store.(TitleStateStore)

			// Initially unpersisted local session (not added to store yet).
			sess1 := New()
			sess1.AddMessage(UserMessage("first prompt"))

			claim1, ok, err := tsStore.ClaimAutoTitleAttempt(ctx, sess1, 1, true, 8)
			require.NoError(t, err)
			require.True(t, ok)
			assert.True(t, claim1.StoreClaimed, "claim must durably persist the unpersisted session before provider runs")
			assert.Equal(t, MaxAutoTitleModelCalls, claim1.MaxModelCalls)

			// Simulate lazy RunStream upsert (UpdateSession and BeginRun for SQLite).
			require.NoError(t, store.UpdateSession(ctx, sess1))
			if runStore, ok := store.(RunStore); ok {
				require.NoError(t, runStore.BeginRun(ctx, sess1, nil, []byte(`{}`)))
			}

			// Second handle loads the lazily inserted session while handle 1 is still in flight.
			sess2, err := store.GetSession(ctx, sess1.ID)
			require.NoError(t, err)
			assert.Equal(t, MaxAutoTitleModelCalls, sess2.TitleState().AutoModelCalls)

			_, ok2, err := tsStore.ClaimAutoTitleAttempt(ctx, sess2, 1, true, 8)
			require.NoError(t, err)
			assert.False(t, ok2, "second handle must not reserve overlapping budget while first handle is in flight")

			// Settling 1 actual call releases the unused 5 reserved calls.
			_, applied, err := tsStore.CommitAutoTitle(ctx, sess1, claim1, "Initial Title", true, 1)
			require.NoError(t, err)
			require.True(t, applied)

			reloaded, err := store.GetSession(ctx, sess1.ID)
			require.NoError(t, err)
			assert.Equal(t, 1, reloaded.TitleState().AutoModelCalls)
			assert.Equal(t, "Initial Title", reloaded.TitleSnapshot())
		})

		t.Run(tc.name+"/partial_reservation_caps_second_handle_to_remaining_budget", func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			store := tc.build(t)
			tsStore := store.(TitleStateStore)

			sess1 := New()
			sess1.AddMessage(UserMessage("first prompt"))

			claim1, ok1, err := tsStore.ClaimAutoTitleAttempt(ctx, sess1, 1, true, 4)
			require.NoError(t, err)
			require.True(t, ok1)
			assert.True(t, claim1.StoreClaimed)
			assert.Equal(t, 4, claim1.MaxModelCalls)

			// Lazy upsert must keep the 4-call reservation intact.
			require.NoError(t, store.UpdateSession(ctx, sess1))

			sess2, err := store.GetSession(ctx, sess1.ID)
			require.NoError(t, err)
			claim2, ok2, err := tsStore.ClaimAutoTitleAttempt(ctx, sess2, 1, true, 4)
			require.NoError(t, err)
			require.True(t, ok2)
			assert.Equal(t, MaxAutoTitleModelCalls-4, claim2.MaxModelCalls, "second handle must be capped to remaining unreserved calls")

			// Third handle sees 0 remaining.
			sess3, err := store.GetSession(ctx, sess1.ID)
			require.NoError(t, err)
			_, ok3, err := tsStore.ClaimAutoTitleAttempt(ctx, sess3, 1, true, 4)
			require.NoError(t, err)
			assert.False(t, ok3)

			// Settle both handles at their full allowed calls: total equals MaxAutoTitleModelCalls.
			require.NoError(t, tsStore.SettleAutoTitleAttempt(ctx, sess1, claim1, claim1.MaxModelCalls))
			require.NoError(t, tsStore.SettleAutoTitleAttempt(ctx, sess2, claim2, claim2.MaxModelCalls))

			reloaded, err := store.GetSession(ctx, sess1.ID)
			require.NoError(t, err)
			assert.Equal(t, MaxAutoTitleModelCalls, reloaded.TitleState().AutoModelCalls)
		})
	}
}

func TestSQLite_MetadataReconciliationBetweenCommitAndApply(t *testing.T) {
	t.Parallel()

	t.Run("auto_title_own_commit_reconciled_still_reports_applied", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		store := newTestSQLiteStore(t)

		sess := New()
		require.NoError(t, store.AddSession(ctx, sess))

		claim, ok, err := store.ClaimAutoTitleAttempt(ctx, sess, 1, true, 2)
		require.NoError(t, err)
		require.True(t, ok)

		// Between DB commit and applyStoreCommittedAutoTitle, a concurrent
		// metadata UpdateSession reconciles our committed auto-title onto sess.
		store.beforeApplyAutoTitle = func() {
			sess.SetUsage(10, 5)
			require.NoError(t, store.UpdateSession(ctx, sess))
		}

		st, applied, err := store.CommitAutoTitle(ctx, sess, claim, "Reconciled Auto Title", true, 1)
		require.NoError(t, err)
		assert.True(t, applied, "reconciling our own committed state must still return applied=true so UI events are emitted")
		assert.Equal(t, "Reconciled Auto Title", st.Title)
		assert.Equal(t, TitleSourceAuto, st.Source)
		assert.Equal(t, int64(1), st.Version)
		assert.Equal(t, 1, st.AutoModelCalls)
	})

	t.Run("auto_refinement_unchanged_own_commit_reconciled_still_reports_applied", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		store := newTestSQLiteStore(t)

		sess := New()
		require.NoError(t, store.AddSession(ctx, sess))

		claim1, ok, err := store.ClaimAutoTitleAttempt(ctx, sess, 1, true, 1)
		require.NoError(t, err)
		require.True(t, ok)
		_, applied1, err := store.CommitAutoTitle(ctx, sess, claim1, "Initial Auto", true, 1)
		require.NoError(t, err)
		require.True(t, applied1)

		claim2, ok, err := store.ClaimAutoTitleAttempt(ctx, sess, 3, true, 1)
		require.NoError(t, err)
		require.True(t, ok)

		store.beforeApplyAutoTitle = func() {
			sess.SetUsage(20, 10)
			require.NoError(t, store.UpdateSession(ctx, sess))
		}

		st, applied2, err := store.CommitAutoTitle(ctx, sess, claim2, "", false, 1)
		require.NoError(t, err)
		assert.True(t, applied2)
		assert.Equal(t, "Initial Auto", st.Title)
		assert.True(t, st.Refined)
		assert.Equal(t, int64(2), st.Version)
	})

	t.Run("auto_title_superseded_between_commit_and_apply_returns_not_applied", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		store := newTestSQLiteStore(t)

		sess := New()
		require.NoError(t, store.AddSession(ctx, sess))
		other, err := store.GetSession(ctx, sess.ID)
		require.NoError(t, err)

		claim, ok, err := store.ClaimAutoTitleAttempt(ctx, sess, 1, true, 1)
		require.NoError(t, err)
		require.True(t, ok)

		// Between DB commit (v1 auto) and applyStoreCommittedAutoTitle, a
		// superseding manual edit commits v2 and metadata UpdateSession reconciles it.
		store.beforeApplyAutoTitle = func() {
			require.NoError(t, store.SaveManualTitle(ctx, other, "Superseding Manual"))
			require.NoError(t, store.UpdateSession(ctx, sess))
		}

		st, applied, err := store.CommitAutoTitle(ctx, sess, claim, "Stale Auto Title", true, 1)
		require.NoError(t, err)
		assert.False(t, applied, "superseding manual write must return applied=false so stale auto UI event is suppressed")
		assert.Equal(t, "Superseding Manual", st.Title)
		assert.Equal(t, TitleSourceManual, st.Source)
		assert.Equal(t, int64(2), st.Version)
		assert.Equal(t, "Superseding Manual", sess.TitleSnapshot())
	})

	t.Run("manual_regen_own_commit_reconciled_still_reports_applied", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		store := newTestSQLiteStore(t)

		sess := New()
		require.NoError(t, store.AddSession(ctx, sess))

		store.beforeApplyManualRegen = func() {
			sess.SetUsage(30, 15)
			require.NoError(t, store.UpdateSession(ctx, sess))
		}

		st, applied, err := store.CommitManualRegeneratedTitle(ctx, sess, 0, "Regenerated Winner")
		require.NoError(t, err)
		assert.True(t, applied, "reconciling our own regenerated title commit must still return applied=true")
		assert.Equal(t, "Regenerated Winner", st.Title)
		assert.Equal(t, TitleSourceManual, st.Source)
		assert.Equal(t, int64(1), st.Version)
	})

	t.Run("manual_regen_superseded_between_commit_and_apply_returns_not_applied", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		store := newTestSQLiteStore(t)

		sess := New()
		require.NoError(t, store.AddSession(ctx, sess))
		other, err := store.GetSession(ctx, sess.ID)
		require.NoError(t, err)

		store.beforeApplyManualRegen = func() {
			require.NoError(t, store.SaveManualTitle(ctx, other, "Later Manual Edit"))
			require.NoError(t, store.UpdateSession(ctx, sess))
		}

		st, applied, err := store.CommitManualRegeneratedTitle(ctx, sess, 0, "Earlier Regen")
		require.NoError(t, err)
		assert.False(t, applied, "superseding manual write must return applied=false so stale regen UI event is suppressed")
		assert.Equal(t, "Later Manual Edit", st.Title)
		assert.Equal(t, TitleSourceManual, st.Source)
		assert.Equal(t, int64(2), st.Version)
		assert.Equal(t, "Later Manual Edit", sess.TitleSnapshot())
	})
}

func TestTitleOrder_SupersessionRules(t *testing.T) {
	t.Parallel()

	var order TitleOrder
	// Empty titles never apply.
	assert.False(t, order.Accept("", 1, TitleSourceAuto))
	assert.False(t, order.Accept("   ", 1, TitleSourceManual))

	// Auto v1 accepted, auto v2 accepted, delayed auto v1 rejected.
	assert.True(t, order.Accept("Auto V1", 1, TitleSourceAuto))
	assert.True(t, order.Accept("Auto V2", 2, TitleSourceAuto))
	assert.False(t, order.Accept("Auto V1", 1, TitleSourceAuto))

	// Manual v3 accepted; delayed auto (even with higher version!) and older manual rejected.
	assert.True(t, order.Accept("Manual V3", 3, TitleSourceManual))
	assert.False(t, order.Accept("Delayed Auto", 2, TitleSourceAuto))
	assert.False(t, order.Accept("Stale Auto High", 99, TitleSourceAuto))
	assert.False(t, order.Accept("Older Manual", 2, TitleSourceManual))
	assert.False(t, order.Accept("Legacy Unversioned", 0, TitleSourceUnset))

	// Higher manual v4 accepted.
	assert.True(t, order.Accept("Manual V4", 4, TitleSourceManual))
	assert.Equal(t, "Manual V4", order.Title)
	assert.Equal(t, int64(4), order.Version)

	// Unversioned legacy events still work when no versioned/manual state has been seen.
	var legacy TitleOrder
	assert.True(t, legacy.Accept("Legacy 1", 0, TitleSourceUnset))
	assert.True(t, legacy.Accept("Legacy 2", 0, TitleSourceUnset))
	legacy.RecordManual("User Set", 0)
	assert.False(t, legacy.Accept("Legacy After Manual", 0, TitleSourceUnset))

	// Version-0 restored manual titles (without RecordManual pin) must reject
	// unversioned and no-source events while preserving manual provenance.
	restoredManual := TitleOrder{Version: 0, Source: TitleSourceManual, Title: "Restored Legacy Manual"}
	assert.False(t, restoredManual.Accept("Legacy Unversioned Override", 0, TitleSourceUnset))
	assert.False(t, restoredManual.Accept("No-Source Versioned Override", 1, TitleSourceUnset))
	assert.False(t, restoredManual.Accept("Auto Override", 0, TitleSourceAuto))
	assert.False(t, restoredManual.Accept("Auto Versioned Override", 2, TitleSourceAuto))
	assert.Equal(t, "Restored Legacy Manual", restoredManual.Title)
	assert.Equal(t, TitleSourceManual, restoredManual.Source)
	assert.Equal(t, int64(0), restoredManual.Version)

	// Authoritative re-emit of the same v0 manual title and newer manual updates still pass.
	assert.True(t, restoredManual.Accept("Restored Legacy Manual", 0, TitleSourceManual))
	assert.True(t, restoredManual.Accept("Updated Manual V1", 1, TitleSourceManual))
	assert.Equal(t, "Updated Manual V1", restoredManual.Title)
	assert.Equal(t, TitleSourceManual, restoredManual.Source)
	assert.Equal(t, int64(1), restoredManual.Version)

	// Session.SyncRemoteTitleEvent must also protect version-0 restored manual titles.
	sess := New()
	sess.Title = "Restored Session Manual"
	require.Equal(t, int64(0), sess.TitleState().Version)
	require.Equal(t, TitleSourceManual, sess.TitleState().Source)
	assert.False(t, sess.SyncRemoteTitleEvent("Legacy No-Source Override", 0, TitleSourceUnset))
	assert.False(t, sess.SyncRemoteTitleEvent("Versioned No-Source Override", 1, TitleSourceUnset))
	st := sess.TitleState()
	assert.Equal(t, "Restored Session Manual", st.Title)
	assert.Equal(t, TitleSourceManual, st.Source)
	assert.Equal(t, int64(0), st.Version)
}

func newTestSQLiteStore(t *testing.T) *SQLiteSessionStore {
	t.Helper()
	store, err := newSQLiteStoreForTest(t, filepath.Join(t.TempDir(), "sessions.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	return store.(*SQLiteSessionStore)
}

func openTestSQLiteDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sqliteutil.OpenDB(t.Context(), filepath.Join(t.TempDir(), "legacy.db"))
	require.NoError(t, err)
	return db
}
