package sessiontitle

import (
	"context"
	"errors"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/session"
)

type coordinatorTestSource struct {
	mu          sync.Mutex
	genFn       func(context.Context, string, []string) (string, error)
	refineFn    func(context.Context, string, string, []chat.Message) (string, bool, error)
	genCalls    int
	refineCalls int
}

func (s *coordinatorTestSource) Generate(ctx context.Context, id string, msgs []string) (string, error) {
	s.mu.Lock()
	s.genCalls++
	fn := s.genFn
	s.mu.Unlock()
	if fn != nil {
		return fn(ctx, id, msgs)
	}
	return "", nil
}

func (s *coordinatorTestSource) SupportsRefinement() bool { return s.refineFn != nil }

func (s *coordinatorTestSource) Refine(ctx context.Context, id, cur string, msgs []chat.Message) (string, bool, error) {
	s.mu.Lock()
	s.refineCalls++
	fn := s.refineFn
	s.mu.Unlock()
	return fn(ctx, id, cur, msgs)
}

func TestCoordinator_AutoLifecycleAndRetireBeforeOnTitle(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		var coord Coordinator
		sess := session.New()
		sess.AddMessage(session.UserMessage("build a title coordinator"))

		release := make(chan struct{})
		src := &coordinatorTestSource{
			genFn: func(context.Context, string, []string) (string, error) {
				<-release
				return "Title Coordinator", nil
			},
		}

		onStartCalled := false
		var gotState session.TitleState
		spinnerDuringOnTitle := true
		clearCount := 0

		started := coord.StartAuto(t.Context(), sess, src, nil, Hooks{
			OnStart: func() {
				onStartCalled = true
				assert.True(t, coord.HasSpinner(sess.ID))
			},
			OnTitle: func(_ context.Context, state session.TitleState) {
				spinnerDuringOnTitle = coord.HasSpinner(sess.ID)
				gotState = state
			},
			OnClear: func(context.Context) {
				clearCount++
			},
		})
		require.True(t, started)
		assert.True(t, onStartCalled)
		assert.True(t, coord.HasSpinner(sess.ID))

		// Duplicate StartAuto is ignored while a job is running.
		assert.False(t, coord.StartAuto(t.Context(), sess, src, nil, Hooks{}))

		close(release)
		synctest.Wait()

		assert.False(t, coord.HasSpinner(sess.ID))
		assert.False(t, spinnerDuringOnTitle, "job must be retired before OnTitle runs")
		assert.Equal(t, "Title Coordinator", gotState.Title)
		assert.Equal(t, int64(1), gotState.Version)
		assert.Equal(t, session.TitleSourceAuto, gotState.Source)
		assert.Zero(t, clearCount)
	})
}

func TestCoordinator_AutoChainsIntoRefinementKeep(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		var coord Coordinator
		sess := session.New()
		sess.AddMessage(session.UserMessage("turn 1"))

		releaseInitial := make(chan struct{})
		releaseRefine := make(chan struct{})
		src := &coordinatorTestSource{
			genFn: func(context.Context, string, []string) (string, error) {
				<-releaseInitial
				return "Initial Title", nil
			},
			refineFn: func(context.Context, string, string, []chat.Message) (string, bool, error) {
				<-releaseRefine
				return "Initial Title", false, nil
			},
		}

		var titles []session.TitleState
		clearCount := 0
		refinementHooksCalled := 0
		require.True(t, coord.StartAuto(t.Context(), sess, src, nil, Hooks{
			RefinementHooks: func() Hooks {
				refinementHooksCalled++
				return Hooks{
					OnTitle: func(_ context.Context, state session.TitleState) {
						titles = append(titles, state)
					},
					OnClear: func(context.Context) {
						clearCount++
					},
				}
			},
			OnTitle: func(_ context.Context, state session.TitleState) {
				titles = append(titles, state)
			},
			OnClear: func(context.Context) {
				clearCount++
			},
		}))

		// Reach refinement turn while the initial job is still running.
		sess.AddMessage(session.UserMessage("turn 2"))
		sess.AddMessage(session.UserMessage("turn 3"))

		close(releaseInitial)
		synctest.Wait()

		// Initial job committed and chained into refinement; refinement shows no spinner.
		require.Len(t, titles, 1)
		assert.Equal(t, "Initial Title", titles[0].Title)
		assert.False(t, coord.HasSpinner(sess.ID))
		assert.Equal(t, 1, refinementHooksCalled)
		assert.Equal(t, 1, src.refineCalls)

		close(releaseRefine)
		synctest.Wait()

		// KEEP marks Refined without emitting another OnTitle or OnClear.
		assert.True(t, sess.TitleState().Refined)
		assert.Equal(t, int64(1), sess.TitleState().Version)
		assert.Len(t, titles, 1)
		assert.Zero(t, clearCount)
	})
}

func TestCoordinator_ManualSupersedesAutoAndRejectsConcurrentManual(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		var coord Coordinator
		sess := session.New()
		sess.AddMessage(session.UserMessage("first message"))

		autoCancelled := make(chan struct{})
		releaseAuto := make(chan struct{})
		releaseManual := make(chan struct{})
		call := 0
		src := &coordinatorTestSource{
			genFn: func(ctx context.Context, _ string, _ []string) (string, error) {
				call++
				if call == 1 {
					<-ctx.Done()
					close(autoCancelled)
					<-releaseAuto
					return "Stale Auto Title", nil
				}
				<-releaseManual
				return "Manual Title", nil
			},
		}

		var titles []session.TitleState
		hooks := Hooks{
			OnTitle: func(_ context.Context, state session.TitleState) {
				titles = append(titles, state)
			},
		}

		require.True(t, coord.StartAuto(t.Context(), sess, src, nil, hooks))
		assert.True(t, coord.HasSpinner(sess.ID))
		synctest.Wait()

		// Manual supersedes auto.
		require.NoError(t, coord.StartManual(t.Context(), sess, src, nil, hooks))
		assert.True(t, coord.HasSpinner(sess.ID))
		<-autoCancelled

		// Second manual is rejected while manual is running.
		require.ErrorIs(t, coord.StartManual(t.Context(), sess, src, nil, hooks), ErrTitleGenerating)

		// Let the superseded auto job finish first; its result must be discarded.
		close(releaseAuto)
		synctest.Wait()
		assert.Empty(t, titles)
		assert.True(t, coord.HasSpinner(sess.ID))

		// Let the manual job finish.
		close(releaseManual)
		synctest.Wait()
		assert.False(t, coord.HasSpinner(sess.ID))
		require.Len(t, titles, 1)
		assert.Equal(t, "Manual Title", titles[0].Title)
		assert.Equal(t, session.TitleSourceManual, titles[0].Source)
	})
}

func TestCoordinator_CancelPreventsLatePersistAndEvents(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		var coord Coordinator
		sess := session.New()
		sess.AddMessage(session.UserMessage("hello"))

		release := make(chan struct{})
		var jobCtxErr error
		src := &coordinatorTestSource{
			genFn: func(ctx context.Context, _ string, _ []string) (string, error) {
				<-release
				jobCtxErr = ctx.Err()
				return "Late Title", nil
			},
		}

		persistCalls := 0
		titleCalls := 0
		clearCalls := 0
		require.True(t, coord.StartAuto(t.Context(), sess, src, nil, Hooks{
			Persist: func(ctx context.Context, save func() (session.TitleState, bool, error), onCommitted func(session.TitleState) bool, _ func() (session.TitleState, bool)) bool {
				persistCalls++
				if state, ok, _ := save(); ok {
					return onCommitted(state)
				}
				return true
			},
			OnTitle: func(context.Context, session.TitleState) { titleCalls++ },
			OnClear: func(context.Context) { clearCalls++ },
		}))
		assert.True(t, coord.HasSpinner(sess.ID))
		synctest.Wait()

		coord.Cancel(sess.ID)
		assert.False(t, coord.HasSpinner(sess.ID))

		close(release)
		synctest.Wait()

		require.ErrorIs(t, jobCtxErr, context.Canceled)
		assert.Zero(t, persistCalls)
		assert.Zero(t, titleCalls)
		assert.Zero(t, clearCalls)
		assert.Empty(t, sess.TitleSnapshot())
	})
}

func TestCoordinator_WaitClearAndClearHooks(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		var coord Coordinator
		sess := session.New()
		sess.AddMessage(session.UserMessage("hello"))

		src := &coordinatorTestSource{
			genFn: func(context.Context, string, []string) (string, error) {
				return "", errors.New("provider failed")
			},
		}

		rootStarted := make(chan struct{})
		cleared := false
		spinnerDuringClear := true

		require.True(t, coord.StartAuto(t.Context(), sess, src, nil, Hooks{
			WaitClear: func(ctx context.Context) bool {
				select {
				case <-rootStarted:
					return true
				case <-ctx.Done():
					return false
				}
			},
			Clear: func(_ context.Context, doClear func() (session.TitleState, bool)) {
				doClear()
			},
			OnClear: func(context.Context) {
				spinnerDuringClear = coord.HasSpinner(sess.ID)
				cleared = true
			},
		}))

		synctest.Wait()
		assert.False(t, cleared, "clear must wait for WaitClear")
		assert.True(t, coord.HasSpinner(sess.ID))

		close(rootStarted)
		synctest.Wait()
		assert.True(t, cleared)
		assert.False(t, spinnerDuringClear, "job must be retired before OnClear runs")
		assert.False(t, coord.HasSpinner(sess.ID))
	})
}

func TestCoordinator_CancelOwnerIsolatesReplacement(t *testing.T) {
	t.Parallel()

	t.Run("late provider return", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			var coord Coordinator
			oldSess := session.New()
			oldSess.AddMessage(session.UserMessage("hello"))

			newSess := session.New()
			newSess.ID = oldSess.ID
			newSess.AddMessage(session.UserMessage("hello"))
			sessionID := oldSess.ID

			const (
				oldOwner = "old-owner"
				newOwner = "new-owner"
			)

			releaseOld := make(chan struct{})
			releaseNew := make(chan struct{})
			var oldCtxErr error

			oldSrc := &coordinatorTestSource{
				genFn: func(ctx context.Context, _ string, _ []string) (string, error) {
					<-releaseOld
					oldCtxErr = ctx.Err()
					return "Old Owner Title", nil
				},
			}
			newSrc := &coordinatorTestSource{
				genFn: func(context.Context, string, []string) (string, error) {
					<-releaseNew
					return "New Owner Title", nil
				},
			}

			oldPersistCalls := 0
			oldTitleCalls := 0
			oldClearCalls := 0
			require.True(t, coord.StartAuto(t.Context(), oldSess, oldSrc, nil, Hooks{
				Owner: oldOwner,
				Persist: func(_ context.Context, save func() (session.TitleState, bool, error), onCommitted func(session.TitleState) bool, _ func() (session.TitleState, bool)) bool {
					oldPersistCalls++
					if state, ok, _ := save(); ok {
						return onCommitted(state)
					}
					return true
				},
				OnTitle: func(context.Context, session.TitleState) { oldTitleCalls++ },
				OnClear: func(context.Context) { oldClearCalls++ },
			}))

			var newTitles []session.TitleState
			newClearCalls := 0
			require.True(t, coord.StartAuto(t.Context(), newSess, newSrc, nil, Hooks{
				Owner: newOwner,
				OnTitle: func(_ context.Context, state session.TitleState) {
					newTitles = append(newTitles, state)
				},
				OnClear: func(context.Context) { newClearCalls++ },
			}))

			assert.True(t, coord.HasSpinnerForOwner(sessionID, oldOwner))
			assert.True(t, coord.HasSpinnerForOwner(sessionID, newOwner))
			synctest.Wait()

			coord.CancelOwner(sessionID, oldOwner)
			assert.False(t, coord.HasSpinnerForOwner(sessionID, oldOwner))
			assert.True(t, coord.HasSpinnerForOwner(sessionID, newOwner))

			close(releaseOld)
			synctest.Wait()

			require.ErrorIs(t, oldCtxErr, context.Canceled)
			assert.Zero(t, oldPersistCalls)
			assert.Zero(t, oldTitleCalls)
			assert.Zero(t, oldClearCalls)
			assert.Empty(t, oldSess.TitleSnapshot())
			assert.Empty(t, newSess.TitleSnapshot())
			assert.Empty(t, newTitles)
			assert.True(t, coord.HasSpinnerForOwner(sessionID, newOwner))

			close(releaseNew)
			synctest.Wait()

			assert.False(t, coord.HasSpinnerForOwner(sessionID, newOwner))
			assert.Zero(t, newClearCalls)
			require.Len(t, newTitles, 1)
			assert.Equal(t, "New Owner Title", newTitles[0].Title)
			assert.Equal(t, "New Owner Title", newSess.TitleSnapshot())
		})
	})

	t.Run("before claim does not consume replacement attempt", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			var coord Coordinator
			store := session.NewInMemorySessionStore()

			oldSess := session.New()
			oldSess.AddMessage(session.UserMessage("hello"))
			require.NoError(t, store.AddSession(t.Context(), oldSess))

			newSess, err := store.GetSession(t.Context(), oldSess.ID)
			require.NoError(t, err)
			sessionID := oldSess.ID

			const (
				oldOwner = "old-owner"
				newOwner = "new-owner"
			)

			oldOnStart := make(chan struct{})
			releaseOldStart := make(chan struct{})
			newOnStart := make(chan struct{})
			releaseNewStart := make(chan struct{})

			oldSrc := &coordinatorTestSource{
				genFn: func(context.Context, string, []string) (string, error) {
					return "Old Owner Title", nil
				},
			}
			newSrc := &coordinatorTestSource{
				genFn: func(context.Context, string, []string) (string, error) {
					return "New Owner Title", nil
				},
			}

			go func() {
				assert.True(t, coord.StartAuto(t.Context(), oldSess, oldSrc, store, Hooks{
					Owner: oldOwner,
					OnStart: func() {
						close(oldOnStart)
						<-releaseOldStart
					},
				}))
			}()
			<-oldOnStart

			var newTitles []session.TitleState
			newClearCalls := 0
			go func() {
				assert.True(t, coord.StartAuto(t.Context(), newSess, newSrc, store, Hooks{
					Owner: newOwner,
					OnStart: func() {
						close(newOnStart)
						<-releaseNewStart
					},
					OnTitle: func(_ context.Context, state session.TitleState) {
						newTitles = append(newTitles, state)
					},
					OnClear: func(context.Context) { newClearCalls++ },
				}))
			}()
			<-newOnStart

			coord.CancelOwner(sessionID, oldOwner)

			close(releaseOldStart)
			synctest.Wait()

			assert.Zero(t, oldSrc.genCalls)
			stored, err := store.GetSession(t.Context(), sessionID)
			require.NoError(t, err)
			assert.Zero(t, stored.TitleState().AutoAttempts)

			close(releaseNewStart)
			synctest.Wait()

			assert.Equal(t, 1, newSrc.genCalls)
			assert.Zero(t, newClearCalls)
			require.Len(t, newTitles, 1)
			assert.Equal(t, "New Owner Title", newTitles[0].Title)
			assert.Equal(t, "New Owner Title", newSess.TitleSnapshot())
		})
	})
}

type blockingNthUpdateStore struct {
	session.Store

	mu      sync.Mutex
	calls   int
	blockOn int
	started chan struct{}
	release chan struct{}
}

func (s *blockingNthUpdateStore) UpdateTitleState(ctx context.Context, id, origin string, change session.TitleChange) (session.TitleState, bool, error) {
	s.mu.Lock()
	s.calls++
	shouldBlock := s.calls == s.blockOn
	s.mu.Unlock()
	if shouldBlock {
		close(s.started)
		<-s.release
	}
	return s.Store.UpdateTitleState(ctx, id, origin, change)
}

func TestCoordinator_StartManualDoesNotBlockOnInFlightAutoSave(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		var coord Coordinator
		baseStore := session.NewInMemorySessionStore()
		sess := session.New()
		sess.AddMessage(session.UserMessage("hello"))
		require.NoError(t, baseStore.AddSession(t.Context(), sess))

		// Block the 2nd UpdateTitleState call (SaveAutoTitle, after ClaimAutoTitle).
		store := &blockingNthUpdateStore{
			Store:   baseStore,
			blockOn: 2,
			started: make(chan struct{}),
			release: make(chan struct{}),
		}
		var closeRelease sync.Once
		releaseSave := func() { closeRelease.Do(func() { close(store.release) }) }
		defer releaseSave()

		call := 0
		src := &coordinatorTestSource{
			genFn: func(context.Context, string, []string) (string, error) {
				call++
				if call == 1 {
					return "Auto Title", nil
				}
				return "Manual Title", nil
			},
		}

		var titles []session.TitleState
		hooks := Hooks{
			OnTitle: func(_ context.Context, state session.TitleState) {
				titles = append(titles, state)
			},
		}

		require.True(t, coord.StartAuto(t.Context(), sess, src, store, hooks))
		<-store.started

		// StartManual must return immediately even while SaveAutoTitle holds persistMu.
		require.NoError(t, coord.StartManual(t.Context(), sess, src, store, hooks))
		assert.True(t, coord.HasSpinner(sess.ID))
		require.ErrorIs(t, coord.StartManual(t.Context(), sess, src, store, hooks), ErrTitleGenerating)

		releaseSave()
		synctest.Wait()

		assert.False(t, coord.HasSpinner(sess.ID))
		require.Len(t, titles, 1)
		assert.Equal(t, "Manual Title", titles[0].Title)
		assert.Equal(t, session.TitleSourceManual, titles[0].Source)
		assert.Equal(t, int64(2), titles[0].Version)
		assert.Equal(t, "Manual Title", sess.TitleSnapshot())
	})
}

func TestCoordinator_CancelDoesNotBlockOnUnrelatedClaim(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		var coord Coordinator
		baseStore := session.NewInMemorySessionStore()

		sessA := session.New()
		sessA.AddMessage(session.UserMessage("hello A"))
		require.NoError(t, baseStore.AddSession(t.Context(), sessA))

		sessB := session.New()
		sessB.AddMessage(session.UserMessage("hello B"))
		require.NoError(t, baseStore.AddSession(t.Context(), sessB))

		// Block the 1st UpdateTitleState call (ClaimAutoTitle for sessA).
		store := &blockingNthUpdateStore{
			Store:   baseStore,
			blockOn: 1,
			started: make(chan struct{}),
			release: make(chan struct{}),
		}
		var closeRelease sync.Once
		releaseClaim := func() { closeRelease.Do(func() { close(store.release) }) }
		defer releaseClaim()

		src := &coordinatorTestSource{
			genFn: func(context.Context, string, []string) (string, error) {
				return "Title A", nil
			},
		}

		require.True(t, coord.StartAuto(t.Context(), sessA, src, store, Hooks{Owner: "owner-a"}))
		<-store.started
		assert.True(t, coord.HasOwner(sessA.ID, "owner-a"))
		assert.False(t, coord.HasOwner(sessB.ID, "owner-b"))

		// Cancelling an unrelated session or owner must not wait for sessA's blocked claim.
		coord.CancelOwner(sessB.ID, "owner-b")
		coord.Cancel(sessB.ID)

		releaseClaim()
		synctest.Wait()

		assert.False(t, coord.HasOwner(sessA.ID, "owner-a"))
		assert.Equal(t, "Title A", sessA.TitleSnapshot())
	})
}

type blockingAfterCommitStore struct {
	session.Store

	mu        sync.Mutex
	calls     int
	blockOn   int
	committed chan struct{}
	release   chan struct{}
}

func (s *blockingAfterCommitStore) UpdateTitleState(ctx context.Context, id, origin string, change session.TitleChange) (session.TitleState, bool, error) {
	state, applied, err := s.Store.UpdateTitleState(ctx, id, origin, change)
	s.mu.Lock()
	s.calls++
	shouldBlock := s.calls == s.blockOn
	s.mu.Unlock()
	if shouldBlock {
		close(s.committed)
		<-s.release
	}
	return state, applied, err
}

func TestCoordinator_CancelRacingCommittedSaveDeliversOnTitle(t *testing.T) {
	t.Parallel()

	var coord Coordinator
	baseStore := session.NewInMemorySessionStore()

	sess := session.New()
	sess.AddMessage(session.UserMessage("hello"))
	require.NoError(t, baseStore.AddSession(t.Context(), sess))

	// Block after the 2nd UpdateTitleState call (SaveAutoTitle) has durably committed.
	store := &blockingAfterCommitStore{
		Store:     baseStore,
		blockOn:   2,
		committed: make(chan struct{}),
		release:   make(chan struct{}),
	}
	var closeRelease sync.Once
	releaseSave := func() { closeRelease.Do(func() { close(store.release) }) }
	defer releaseSave()

	src := &coordinatorTestSource{
		genFn: func(context.Context, string, []string) (string, error) {
			return "Committed Title", nil
		},
	}

	const owner = "owner-1"
	titleDelivered := make(chan session.TitleState, 1)
	require.True(t, coord.StartAuto(t.Context(), sess, src, store, Hooks{
		Owner: owner,
		OnTitle: func(_ context.Context, state session.TitleState) {
			titleDelivered <- state
		},
	}))
	<-store.committed

	cancelDone := make(chan struct{})
	go func() {
		coord.CancelOwner(sess.ID, owner)
		close(cancelDone)
	}()

	select {
	case <-cancelDone:
		t.Fatal("CancelOwner must wait for in-flight save+retire before returning")
	case <-time.After(20 * time.Millisecond):
	}
	// Key remains occupied while the in-flight save drains.
	assert.True(t, coord.HasOwner(sess.ID, owner))

	releaseSave()
	<-cancelDone

	state := <-titleDelivered
	assert.False(t, coord.HasOwner(sess.ID, owner))
	assert.Equal(t, "Committed Title", state.Title)
	assert.Equal(t, int64(1), state.Version)
	assert.Equal(t, session.TitleSourceAuto, state.Source)
}

func TestCoordinator_CancelOwnerCancelsManualReplacementRegisteredWhileWaiting(t *testing.T) {
	t.Parallel()

	var coord Coordinator
	baseStore := session.NewInMemorySessionStore()

	sess := session.New()
	sess.AddMessage(session.UserMessage("hello"))
	require.NoError(t, baseStore.AddSession(t.Context(), sess))

	// Block the 2nd UpdateTitleState call (SaveAutoTitle) while it holds autoJob.persistMu.
	store := &blockingNthUpdateStore{
		Store:   baseStore,
		blockOn: 2,
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
	var closeRelease sync.Once
	releaseSave := func() { closeRelease.Do(func() { close(store.release) }) }
	defer releaseSave()

	manualRelease := make(chan struct{})
	var closeManual sync.Once
	releaseManual := func() { closeManual.Do(func() { close(manualRelease) }) }
	defer releaseManual()

	call := 0
	src := &coordinatorTestSource{
		genFn: func(context.Context, string, []string) (string, error) {
			call++
			if call == 1 {
				return "Auto Title", nil
			}
			<-manualRelease
			return "Manual Title", nil
		},
	}

	const owner = "owner-1"
	titleDelivered := make(chan session.TitleState, 2)
	hooks := Hooks{
		Owner: owner,
		OnTitle: func(_ context.Context, state session.TitleState) {
			titleDelivered <- state
		},
	}

	require.True(t, coord.StartAuto(t.Context(), sess, src, store, hooks))
	<-store.started

	cancelDone := make(chan struct{})
	go func() {
		coord.CancelOwner(sess.ID, owner)
		close(cancelDone)
	}()

	// Let CancelOwner snapshot autoJob and park on autoJob.persistMu.
	select {
	case <-cancelDone:
		t.Fatal("CancelOwner must wait for in-flight auto save")
	case <-time.After(20 * time.Millisecond):
	}

	// Register a manual replacement while CancelOwner is waiting.
	require.NoError(t, coord.StartManual(t.Context(), sess, src, store, hooks))

	releaseSave()
	<-cancelDone
	assert.False(t, coord.HasOwner(sess.ID, owner))

	releaseManual()
	select {
	case state := <-titleDelivered:
		t.Fatalf("cancelled manual replacement must not publish title: %+v", state)
	case <-time.After(20 * time.Millisecond):
	}
	assert.NotEqual(t, session.TitleSourceManual, sess.TitleState().Source)
}
