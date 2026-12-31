package app

import (
	"context"
	"errors"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/sessiontitle"
)

type recordingTitleGenerator struct {
	calls    int
	id       string
	messages []string
	title    string
	err      error
}

func (g *recordingTitleGenerator) Generate(_ context.Context, id string, messages []string) (string, error) {
	g.calls++
	g.id = id
	g.messages = messages
	return g.title, g.err
}

func TestTitleGeneratorContract(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		title string
		err   error
	}{
		{name: "success", title: "Generated title"},
		{name: "empty"},
		{name: "failure", err: errors.New("generation failed")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				sess := session.New()
				sess.AddMessage(session.UserMessage("hello"))
				gen := &recordingTitleGenerator{title: tc.title, err: tc.err}
				app := New(t.Context(), &mockRuntime{}, sess, WithTitleGenerator(gen))
				assert.Zero(t, gen.calls)
				require.NoError(t, app.RegenerateSessionTitle(t.Context()))
				synctest.Wait()
				assert.Equal(t, 1, gen.calls)
				assert.Equal(t, sess.ID, gen.id)
				assert.Equal(t, []string{"hello"}, gen.messages)
				assert.False(t, app.IsTitleGenerating())
				event, ok := unwrappedTestEvent(<-app.events.events).(*runtime.SessionTitleEvent)
				require.True(t, ok)
				assert.Equal(t, sess.ID, event.SessionID)
				want := tc.title
				if tc.err != nil {
					want = ""
				}
				assert.Equal(t, want, sess.TitleSnapshot())
				assert.Equal(t, want, event.Title)
			})
		})
	}
}

func TestNilTitleGenerator(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		gen  sessiontitle.Source
	}{
		{"nil", nil}, {"typed nil", (*sessiontitle.Generator)(nil)}, {"no providers", sessiontitle.New()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := New(t.Context(), &mockRuntime{}, session.New(), WithTitleGenerator(tc.gen))
			assert.Nil(t, app.titleGen)
			require.EqualError(t, app.RegenerateSessionTitle(t.Context()), "title regeneration not available")
			assert.False(t, app.IsTitleGenerating())
		})
	}
}

type scriptedTitleGen struct {
	mu          sync.Mutex
	genFn       func(context.Context, string, []string) (string, error)
	refineFn    func(context.Context, string, string, []chat.Message) (string, bool, error)
	refineCalls int
}

func (g *scriptedTitleGen) Generate(ctx context.Context, id string, msgs []string) (string, error) {
	if g.genFn != nil {
		return g.genFn(ctx, id, msgs)
	}
	return "", nil
}

func (g *scriptedTitleGen) SupportsRefinement() bool { return g.refineFn != nil }

func (g *scriptedTitleGen) Refine(ctx context.Context, id, cur string, msgs []chat.Message) (string, bool, error) {
	g.mu.Lock()
	g.refineCalls++
	g.mu.Unlock()
	return g.refineFn(ctx, id, cur, msgs)
}

type failingTitleRuntime struct {
	mockRuntime

	updateErr   error
	streamStart bool
}

func (r *failingTitleRuntime) UpdateSessionTitle(ctx context.Context, sess *session.Session, title string) error {
	if r.updateErr != nil {
		return r.updateErr
	}
	return r.mockRuntime.UpdateSessionTitle(ctx, sess, title)
}

func (r *failingTitleRuntime) RunStream(_ context.Context, sess *session.Session) <-chan runtime.Event {
	ch := make(chan runtime.Event, 2)
	if r.streamStart {
		ch <- runtime.StreamStarted(sess.ID, "root")
	}
	close(ch)
	return ch
}

type failingAutoStore struct {
	session.Store

	saveAutoErr error
}

func (s *failingAutoStore) UpdateTitleState(context.Context, string, string, session.TitleChange) (session.TitleState, bool, error) {
	return session.TitleState{}, false, s.saveAutoErr
}

func TestApp_TitleRefinementAndManualSupersession(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		store := session.NewInMemorySessionStore()
		sess := session.New()
		require.NoError(t, store.AddSession(t.Context(), sess))

		gen := &scriptedTitleGen{
			genFn: func(context.Context, string, []string) (string, error) { return "Initial Auto", nil },
			refineFn: func(context.Context, string, string, []chat.Message) (string, bool, error) {
				return "Refined Auto", true, nil
			},
		}
		app := New(t.Context(), &mockRuntime{store: store}, sess, WithTitleGenerator(gen))

		// Turn 1 -> initial auto title.
		app.Run(t.Context(), func() {}, "hello 1", nil)
		synctest.Wait()
		assert.Equal(t, "Initial Auto", sess.TitleSnapshot())
		assert.Equal(t, session.TitleSourceAuto, sess.TitleState().Source)

		// Turn 2 -> no refinement yet.
		app.Run(t.Context(), func() {}, "hello 2", nil)
		synctest.Wait()
		assert.Zero(t, gen.refineCalls)

		// Turn 3 -> one-time refinement.
		app.Run(t.Context(), func() {}, "hello 3", nil)
		synctest.Wait()
		assert.Equal(t, 1, gen.refineCalls)
		assert.Equal(t, "Refined Auto", sess.TitleSnapshot())
		assert.True(t, sess.TitleState().Refined)

		// Turn 4 -> no second refinement.
		app.Run(t.Context(), func() {}, "hello 4", nil)
		synctest.Wait()
		assert.Equal(t, 1, gen.refineCalls)
	})
}

func TestApp_RefinesWhenInitialTitleLandsAfterRefinementTurn(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		store := session.NewInMemorySessionStore()
		sess := session.New(session.WithUserMessage("hello 1"), session.WithUserMessage("hello 2"))
		require.NoError(t, store.AddSession(t.Context(), sess))
		gen := &scriptedTitleGen{
			genFn: func(context.Context, string, []string) (string, error) { return "Initial Auto", nil },
			refineFn: func(context.Context, string, string, []chat.Message) (string, bool, error) {
				return "Refined Auto", true, nil
			},
		}
		app := New(t.Context(), &mockRuntime{store: store}, sess, WithTitleGenerator(gen))

		app.Run(t.Context(), func() {}, "hello 3", nil)
		synctest.Wait()
		assert.Equal(t, 1, gen.refineCalls)
		assert.Equal(t, "Refined Auto", sess.TitleSnapshot())
	})
}

func TestApp_FailedManualSavePreservesJobAndFailedPersistClearsSpinner(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		started := make(chan struct{})
		release := make(chan struct{})
		gen := &scriptedTitleGen{
			genFn: func(ctx context.Context, _ string, _ []string) (string, error) {
				close(started)
				select {
				case <-release:
					return "Auto Winner", nil
				case <-ctx.Done():
					return "", ctx.Err()
				}
			},
		}

		// Failed manual save must not cancel the running job.
		sess := session.New()
		rt := &failingTitleRuntime{updateErr: errors.New("save failed"), streamStart: true}
		app := New(t.Context(), rt, sess, WithTitleGenerator(gen))
		app.Run(t.Context(), func() {}, "first", nil)
		<-started
		require.Error(t, app.UpdateSessionTitle(t.Context(), "Manual Attempt"))
		assert.True(t, app.IsTitleGenerating())

		close(release)
		synctest.Wait()
		assert.Equal(t, "Auto Winner", sess.TitleSnapshot())
		assert.False(t, app.IsTitleGenerating())

		// Initial persistence failure must emit a spinner-clear event after StreamStartedEvent.
		badStore := &failingAutoStore{Store: session.NewInMemorySessionStore(), saveAutoErr: errors.New("sqlite busy")}
		sess2 := session.New()
		rt2 := &failingTitleRuntime{mockRuntime: mockRuntime{store: badStore}, streamStart: true}
		gen2 := &recordingTitleGenerator{title: "Won't Persist"}
		app2 := New(t.Context(), rt2, sess2, WithTitleGenerator(gen2))
		app2.Run(t.Context(), func() {}, "hello", nil)
		synctest.Wait()

		assert.Zero(t, gen2.calls)
		var seen []string
	drain:
		for {
			select {
			case msg := <-app2.events.events:
				switch ev := unwrappedTestEvent(msg).(type) {
				case *runtime.StreamStartedEvent:
					seen = append(seen, "start")
				case *runtime.SessionTitleEvent:
					seen = append(seen, "title:"+ev.Title)
				}
			default:
				break drain
			}
		}
		require.Contains(t, seen, "start")
		assert.Equal(t, "title:", seen[len(seen)-1])
	})
}

func TestApp_RegenerateRespectsConcurrentManualEdit(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		store := session.NewInMemorySessionStore()
		sess := session.New()
		sess.AddMessage(session.UserMessage("hello"))
		require.NoError(t, store.AddSession(t.Context(), sess))

		started := make(chan struct{})
		release := make(chan struct{})
		gen := &scriptedTitleGen{
			genFn: func(ctx context.Context, _ string, _ []string) (string, error) {
				close(started)
				select {
				case <-release:
					return "Stale Regen", nil
				case <-ctx.Done():
					return "", ctx.Err()
				}
			},
		}
		app := New(t.Context(), &mockRuntime{store: store}, sess, WithTitleGenerator(gen))
		require.NoError(t, app.RegenerateSessionTitle(t.Context()))
		<-started

		// Manual edit succeeds and cancels/supersedes /title regeneration.
		require.NoError(t, app.UpdateSessionTitle(t.Context(), "User Chosen"))
		close(release)
		synctest.Wait()
		assert.Equal(t, "User Chosen", sess.TitleSnapshot())
	})
}

func TestRegenerateReplacesAutoJob(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		sess := session.New(session.WithUserMessage("hello"))
		store := struct{ session.Store }{session.NewInMemorySessionStore()}
		require.NoError(t, store.UpdateSession(ctx, sess))
		auto := make(chan struct{})
		manual := make(chan struct{})
		calls := 0
		gen := &scriptedTitleGen{genFn: func(context.Context, string, []string) (string, error) {
			calls++
			if calls == 1 {
				<-auto
				return "Superseded", nil
			}
			<-manual
			return "Requested", nil
		}}
		app := New(ctx, &mockRuntime{store: store}, sess, WithTitleGenerator(gen))
		app.maybeStartAutoTitle(ctx, sess)
		synctest.Wait()
		require.NoError(t, app.RegenerateSessionTitle(ctx))
		close(auto)
		synctest.Wait()
		assert.True(t, app.IsTitleGenerating())
		assert.Empty(t, app.events.events)
		assert.Empty(t, sess.TitleSnapshot())
		close(manual)
		synctest.Wait()
		assert.False(t, app.IsTitleGenerating())
		stored, err := store.GetSession(ctx, sess.ID)
		require.NoError(t, err)
		assert.Equal(t, session.TitleState{Title: "Requested", Source: session.TitleSourceManual, AutoAttempts: 1, Version: 1}, stored.TitleState())
		assert.Equal(t, stored.TitleState(), sess.TitleState())
	})
}

type blockingClaimStore struct {
	session.Store

	mu      sync.Mutex
	calls   int
	blockOn int
	started chan struct{}
	release chan struct{}
}

func (s *blockingClaimStore) UpdateTitleState(ctx context.Context, id, origin string, change session.TitleChange) (session.TitleState, bool, error) {
	s.mu.Lock()
	s.calls++
	blockOn := s.blockOn
	if blockOn == 0 {
		blockOn = 1
	}
	shouldBlock := s.calls == blockOn
	s.mu.Unlock()
	if shouldBlock {
		close(s.started)
		<-s.release
	}
	return s.Store.UpdateTitleState(ctx, id, origin, change)
}

func TestApp_RegenerateDoesNotBlockOnAutoClaim(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		sess := session.New(session.WithUserMessage("hello"))
		baseStore := session.NewInMemorySessionStore()
		require.NoError(t, baseStore.AddSession(ctx, sess))

		store := &blockingClaimStore{
			Store:   baseStore,
			started: make(chan struct{}),
			release: make(chan struct{}),
		}
		var closeRelease sync.Once
		releaseClaim := func() { closeRelease.Do(func() { close(store.release) }) }
		defer releaseClaim()

		calls := 0
		gen := &scriptedTitleGen{genFn: func(context.Context, string, []string) (string, error) {
			calls++
			return "Manual Title", nil
		}}

		app := New(ctx, &mockRuntime{store: store}, sess, WithTitleGenerator(gen))
		app.maybeStartAutoTitle(ctx, sess)
		<-store.started

		// Manual regeneration must return immediately without waiting for the
		// blocked auto-title claim, and reject duplicate manual requests.
		require.NoError(t, app.RegenerateSessionTitle(ctx))
		assert.True(t, app.IsTitleGenerating())
		require.ErrorIs(t, app.RegenerateSessionTitle(ctx), ErrTitleGenerating)

		// Unblock the claim; the superseded auto job must exit and manual must win.
		releaseClaim()
		synctest.Wait()

		assert.Equal(t, 1, calls)
		assert.False(t, app.IsTitleGenerating())
		assert.Equal(t, "Manual Title", sess.TitleSnapshot())
		assert.Equal(t, session.TitleSourceManual, sess.TitleState().Source)
		assert.Equal(t, int64(1), sess.TitleState().Version)

		stored, err := baseStore.GetSession(ctx, sess.ID)
		require.NoError(t, err)
		assert.Equal(t, "Manual Title", stored.TitleSnapshot())
		assert.Equal(t, session.TitleSourceManual, stored.TitleState().Source)
	})
}

func TestApp_RegenerateDoesNotBlockOnAutoSave(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name        string
		manualTitle string
		manualErr   error
		wantTitle   string
		wantSource  session.TitleSource
		wantVersion int64
	}{
		{
			name:        "manual succeeds",
			manualTitle: "Manual Title",
			wantTitle:   "Manual Title",
			wantSource:  session.TitleSourceManual,
			wantVersion: 2,
		},
		{
			name:        "manual error publishes committed auto title",
			manualErr:   errors.New("provider failed"),
			wantTitle:   "Auto Title",
			wantSource:  session.TitleSourceAuto,
			wantVersion: 1,
		},
		{
			name:        "manual empty publishes committed auto title",
			wantTitle:   "Auto Title",
			wantSource:  session.TitleSourceAuto,
			wantVersion: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				sess := session.New(session.WithUserMessage("hello"))
				baseStore := session.NewInMemorySessionStore()
				require.NoError(t, baseStore.AddSession(ctx, sess))

				// Block the 2nd UpdateTitleState call (SaveAutoTitle inside App's Persist hook).
				store := &blockingClaimStore{
					Store:   baseStore,
					blockOn: 2,
					started: make(chan struct{}),
					release: make(chan struct{}),
				}
				var closeRelease sync.Once
				releaseSave := func() { closeRelease.Do(func() { close(store.release) }) }
				defer releaseSave()

				calls := 0
				gen := &scriptedTitleGen{genFn: func(context.Context, string, []string) (string, error) {
					calls++
					if calls == 1 {
						return "Auto Title", nil
					}
					return tc.manualTitle, tc.manualErr
				}}

				app := New(ctx, &mockRuntime{store: store}, sess, WithTitleGenerator(gen))
				app.maybeStartAutoTitle(ctx, sess)
				<-store.started

				// Manual regeneration must return immediately without waiting on
				// titleCommitMu held by the in-flight SaveAutoTitle, and reject duplicates.
				require.NoError(t, app.RegenerateSessionTitle(ctx))
				assert.True(t, app.IsTitleGenerating())
				require.ErrorIs(t, app.RegenerateSessionTitle(ctx), ErrTitleGenerating)

				releaseSave()
				synctest.Wait()

				assert.Equal(t, 2, calls)
				assert.False(t, app.IsTitleGenerating())
				assert.Equal(t, tc.wantTitle, sess.TitleSnapshot())
				assert.Equal(t, tc.wantSource, sess.TitleState().Source)
				assert.Equal(t, tc.wantVersion, sess.TitleState().Version)

				var titleEvents []*runtime.SessionTitleEvent
			drain:
				for {
					select {
					case msg := <-app.events.events:
						if ev, ok := unwrappedTestEvent(msg).(*runtime.SessionTitleEvent); ok {
							titleEvents = append(titleEvents, ev)
						}
					default:
						break drain
					}
				}
				require.Len(t, titleEvents, 1)
				assert.Equal(t, tc.wantTitle, titleEvents[0].Title)
				assert.Equal(t, tc.wantVersion, titleEvents[0].Version)
				assert.Equal(t, tc.wantSource, titleEvents[0].Source)

				stored, err := baseStore.GetSession(ctx, sess.ID)
				require.NoError(t, err)
				assert.Equal(t, tc.wantTitle, stored.TitleSnapshot())
				assert.Equal(t, tc.wantSource, stored.TitleState().Source)
				assert.Equal(t, tc.wantVersion, stored.TitleState().Version)
			})
		})
	}
}
