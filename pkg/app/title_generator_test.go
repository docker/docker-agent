package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/model/provider"
	"github.com/docker/docker-agent/pkg/model/provider/base"
	"github.com/docker/docker-agent/pkg/model/provider/options"
	"github.com/docker/docker-agent/pkg/modelsdev"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/session/sqlitestore"
	"github.com/docker/docker-agent/pkg/sessiontitle"
	"github.com/docker/docker-agent/pkg/tools"
)

type recordingTitleGenerator struct {
	mu       sync.Mutex
	calls    int
	id       string
	messages []string
	title    string
	err      error
}

func (g *recordingTitleGenerator) Generate(_ context.Context, id string, messages []string) (string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.calls++
	g.id = id
	g.messages = messages
	return g.title, g.err
}

type scriptedTitleGenerator struct {
	mu           sync.Mutex
	genFn        func(ctx context.Context, sessionID string, userMessages []string) (string, error)
	refineFn     func(ctx context.Context, sessionID string, req sessiontitle.RefineRequest) (sessiontitle.RefineResult, error)
	supportsRef  bool
	genCalls     int
	refineCalls  int
	lastRefine   sessiontitle.RefineRequest
	maxInFlight  int
	currInFlight int
}

func (g *scriptedTitleGenerator) SupportsRefinement() bool { return g.supportsRef }

func (g *scriptedTitleGenerator) Generate(ctx context.Context, sessionID string, userMessages []string) (string, error) {
	g.mu.Lock()
	g.genCalls++
	g.currInFlight++
	if g.currInFlight > g.maxInFlight {
		g.maxInFlight = g.currInFlight
	}
	fn := g.genFn
	g.mu.Unlock()

	defer func() {
		g.mu.Lock()
		g.currInFlight--
		g.mu.Unlock()
	}()

	if fn != nil {
		return fn(ctx, sessionID, userMessages)
	}
	return "", nil
}

func (g *scriptedTitleGenerator) Refine(ctx context.Context, sessionID string, req sessiontitle.RefineRequest) (sessiontitle.RefineResult, error) {
	g.mu.Lock()
	g.refineCalls++
	g.lastRefine = req
	g.currInFlight++
	if g.currInFlight > g.maxInFlight {
		g.maxInFlight = g.currInFlight
	}
	fn := g.refineFn
	g.mu.Unlock()

	defer func() {
		g.mu.Lock()
		g.currInFlight--
		g.mu.Unlock()
	}()

	if fn != nil {
		res, err := fn(ctx, sessionID, req)
		if res.ModelCalls == 0 {
			res.ModelCalls = 1
		}
		return res, err
	}
	return sessiontitle.RefineResult{ModelCalls: 1}, nil
}

type stubHarnessCompleter struct {
	calls atomic.Int32
	title string
}

func (c *stubHarnessCompleter) Name() string { return "claude-code" }

func (c *stubHarnessCompleter) Complete(context.Context, string, string) (string, error) {
	c.calls.Add(1)
	return c.title, nil
}

func drainTitleEvents(events <-chan tea.Msg) []*runtime.SessionTitleEvent {
	var out []*runtime.SessionTitleEvent
	for {
		select {
		case msg := <-events:
			if ev, ok := unwrappedTestEvent(msg).(*runtime.SessionTitleEvent); ok {
				out = append(out, ev)
			}
		default:
			return out
		}
	}
}

func newTestSQLiteAppStore(t *testing.T) session.Store {
	t.Helper()
	store, err := sqlitestore.New(t.Context(), filepath.Join(t.TempDir(), "sessions.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	return store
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
				event, ok := unwrappedTestEvent(<-app.events).(*runtime.SessionTitleEvent)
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
		gen  titleGenerator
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

func TestApp_ManualTitleNeverOverwrittenUnderConcurrentGeneration(t *testing.T) {
	t.Parallel()

	t.Run("manual edit invalidates in-flight initial generation", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			store := newTestSQLiteAppStore(t)
			sess := session.New()
			require.NoError(t, store.AddSession(t.Context(), sess))

			started := make(chan struct{})
			release := make(chan struct{})
			var observedCanceled atomic.Bool
			gen := &scriptedTitleGenerator{
				supportsRef: true,
				genFn: func(ctx context.Context, _ string, _ []string) (string, error) {
					close(started)
					<-release
					observedCanceled.Store(ctx.Err() != nil)
					// Even if a provider ignores ctx cancellation and returns a title,
					// the conditional commit must reject it.
					return "Stale Auto Title", nil
				},
			}

			rt := &mockRuntime{store: store}
			app := New(t.Context(), rt, sess, WithTitleGenerator(gen))
			sess.AddMessage(session.UserMessage("first prompt"))
			app.maybeStartAutoTitle(t.Context(), sess)
			<-started

			require.NoError(t, app.UpdateSessionTitle(t.Context(), "User Fixed Title"))
			close(release)
			synctest.Wait()

			assert.True(t, observedCanceled.Load(), "manual edit should cancel in-flight job context")
			assert.Equal(t, "User Fixed Title", sess.TitleSnapshot())
			assert.Equal(t, session.TitleSourceManual, sess.TitleState().Source)
			assert.Equal(t, 1, sess.TitleState().AutoModelCalls, "completed cancelled call must still be charged on live session")

			reloaded, err := store.GetSession(t.Context(), sess.ID)
			require.NoError(t, err)
			assert.Equal(t, "User Fixed Title", reloaded.TitleSnapshot())
			assert.Equal(t, session.TitleSourceManual, reloaded.TitleState().Source)
			assert.Equal(t, 1, reloaded.TitleState().AutoModelCalls, "completed cancelled call must still be charged in store")

			// Only the manual title event should have been emitted, never the stale auto title.
			evs := drainTitleEvents(app.events)
			require.Len(t, evs, 1)
			assert.Equal(t, "User Fixed Title", evs[0].Title)
		})
	})

	t.Run("manual edit invalidates in-flight turn-3 refinement", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			store := newTestSQLiteAppStore(t)
			sess := session.New()
			require.NoError(t, store.AddSession(t.Context(), sess))

			started := make(chan struct{})
			release := make(chan struct{})
			gen := &scriptedTitleGenerator{
				supportsRef: true,
				genFn: func(context.Context, string, []string) (string, error) {
					return "Initial Auto", nil
				},
				refineFn: func(context.Context, string, sessiontitle.RefineRequest) (sessiontitle.RefineResult, error) {
					close(started)
					<-release
					return sessiontitle.RefineResult{Title: "Stale Refined", Changed: true}, nil
				},
			}

			rt := &mockRuntime{store: store}
			app := New(t.Context(), rt, sess, WithTitleGenerator(gen))

			// Turn 1: initial title.
			sess.AddMessage(session.UserMessage("turn 1"))
			app.maybeStartAutoTitle(t.Context(), sess)
			synctest.Wait()
			assert.Equal(t, "Initial Auto", sess.TitleSnapshot())
			_ = drainTitleEvents(app.events)

			// Turns 2 and 3: trigger refinement and race a manual edit.
			sess.AddMessage(session.NewAgentMessage("root", &chat.Message{Role: chat.MessageRoleAssistant, Content: "reply 1"}))
			sess.AddMessage(session.UserMessage("turn 2"))
			sess.AddMessage(session.NewAgentMessage("root", &chat.Message{Role: chat.MessageRoleAssistant, Content: "reply 2"}))
			sess.AddMessage(session.UserMessage("turn 3"))
			app.maybeStartAutoTitle(t.Context(), sess)
			<-started

			require.NoError(t, app.UpdateSessionTitle(t.Context(), "Locked By User"))
			close(release)
			synctest.Wait()

			assert.Equal(t, "Locked By User", sess.TitleSnapshot())
			assert.Equal(t, session.TitleSourceManual, sess.TitleState().Source)
			assert.Equal(t, 2, sess.TitleState().AutoModelCalls, "initial + completed cancelled refinement call must both be charged")

			reloaded, err := store.GetSession(t.Context(), sess.ID)
			require.NoError(t, err)
			assert.Equal(t, "Locked By User", reloaded.TitleSnapshot())
			assert.Equal(t, session.TitleSourceManual, reloaded.TitleState().Source)
			assert.Equal(t, 2, reloaded.TitleState().AutoModelCalls)

			evs := drainTitleEvents(app.events)
			require.Len(t, evs, 1)
			assert.Equal(t, "Locked By User", evs[0].Title)
		})
	})

	t.Run("pre-set manual title never triggers automatic generation or refinement", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			sess := session.New(session.WithTitle("Configured Title"))
			gen := &scriptedTitleGenerator{
				supportsRef: true,
				genFn: func(context.Context, string, []string) (string, error) {
					return "Wrong", nil
				},
				refineFn: func(context.Context, string, sessiontitle.RefineRequest) (sessiontitle.RefineResult, error) {
					return sessiontitle.RefineResult{Title: "Wrong Refined", Changed: true}, nil
				},
			}
			app := New(t.Context(), &mockRuntime{}, sess, WithTitleGenerator(gen))

			for _, msg := range []string{"turn 1", "turn 2", "turn 3", "turn 4"} {
				sess.AddMessage(session.UserMessage(msg))
				app.maybeStartAutoTitle(t.Context(), sess)
				synctest.Wait()
			}

			assert.Zero(t, gen.genCalls)
			assert.Zero(t, gen.refineCalls)
			assert.Equal(t, "Configured Title", sess.TitleSnapshot())
		})
	})
}

func TestApp_AutoRefinement_ChangeKeepFailureAndReloadCap(t *testing.T) {
	t.Parallel()

	t.Run("initial at turn 1, refine at turn 3, stop at turn 4", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			store := newTestSQLiteAppStore(t)
			sess := session.New()
			require.NoError(t, store.AddSession(t.Context(), sess))

			gen := &scriptedTitleGenerator{
				supportsRef: true,
				genFn: func(context.Context, string, []string) (string, error) {
					return "Initial Topic", nil
				},
				refineFn: func(context.Context, string, sessiontitle.RefineRequest) (sessiontitle.RefineResult, error) {
					return sessiontitle.RefineResult{Title: "Refined Topic", Changed: true}, nil
				},
			}
			app := New(t.Context(), &mockRuntime{store: store}, sess, WithTitleGenerator(gen))

			// Turn 1: initial title.
			sess.AddMessage(session.UserMessage("help me debug SQLite"))
			app.maybeStartAutoTitle(t.Context(), sess)
			synctest.Wait()
			assert.Equal(t, 1, gen.genCalls)
			assert.Equal(t, 0, gen.refineCalls)
			assert.Equal(t, "Initial Topic", sess.TitleSnapshot())
			_ = drainTitleEvents(app.events)

			// Turn 2: no automatic call.
			sess.AddMessage(session.NewAgentMessage("root", &chat.Message{Role: chat.MessageRoleAssistant, Content: "Sure, what error?"}))
			sess.AddMessage(session.UserMessage("title race condition"))
			app.maybeStartAutoTitle(t.Context(), sess)
			synctest.Wait()
			assert.Equal(t, 1, gen.genCalls)
			assert.Equal(t, 0, gen.refineCalls)

			// Turn 3: triggers refinement with current title + anchor + recent user/assistant text.
			sess.AddMessage(session.NewAgentMessage("root", &chat.Message{Role: chat.MessageRoleAssistant, Content: "Let's add version CAS."}))
			sess.AddMessage(session.UserMessage("add out-of-order persistence tests"))
			app.maybeStartAutoTitle(t.Context(), sess)
			synctest.Wait()
			assert.Equal(t, 1, gen.genCalls)
			assert.Equal(t, 1, gen.refineCalls)
			assert.Equal(t, "Initial Topic", gen.lastRefine.CurrentTitle)
			assert.Equal(t, "help me debug SQLite", gen.lastRefine.OriginalPrompt)
			assert.Equal(t, "Refined Topic", sess.TitleSnapshot())
			assert.True(t, sess.TitleState().Refined)

			evs := drainTitleEvents(app.events)
			require.Len(t, evs, 1)
			assert.Equal(t, "Refined Topic", evs[0].Title)

			// Turn 4: already refined, no more calls.
			sess.AddMessage(session.UserMessage("turn 4"))
			app.maybeStartAutoTitle(t.Context(), sess)
			synctest.Wait()
			assert.Equal(t, 1, gen.genCalls)
			assert.Equal(t, 1, gen.refineCalls)
		})
	})

	t.Run("KEEP refinement emits no event and stops future refinements across reload", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			store := newTestSQLiteAppStore(t)
			sess := session.New()
			require.NoError(t, store.AddSession(t.Context(), sess))

			gen := &scriptedTitleGenerator{
				supportsRef: true,
				genFn:       func(context.Context, string, []string) (string, error) { return "Accurate Title", nil },
				refineFn: func(context.Context, string, sessiontitle.RefineRequest) (sessiontitle.RefineResult, error) {
					return sessiontitle.RefineResult{Title: "Accurate Title", Changed: false}, nil
				},
			}
			app := New(t.Context(), &mockRuntime{store: store}, sess, WithTitleGenerator(gen))

			sess.AddMessage(session.UserMessage("turn 1"))
			app.maybeStartAutoTitle(t.Context(), sess)
			synctest.Wait()
			_ = drainTitleEvents(app.events)

			sess.AddMessage(session.UserMessage("turn 2"))
			sess.AddMessage(session.UserMessage("turn 3"))
			app.maybeStartAutoTitle(t.Context(), sess)
			synctest.Wait()

			assert.Equal(t, 1, gen.refineCalls)
			assert.Empty(t, drainTitleEvents(app.events), "KEEP refinement must not emit a title event")

			// Reload from SQLite and send turn 4: must not refine again.
			reloaded, err := store.GetSession(t.Context(), sess.ID)
			require.NoError(t, err)
			assert.True(t, reloaded.TitleState().Refined)

			app2 := New(t.Context(), &mockRuntime{store: store}, reloaded, WithTitleGenerator(gen))
			reloaded.AddMessage(session.UserMessage("turn 4"))
			app2.maybeStartAutoTitle(t.Context(), reloaded)
			synctest.Wait()
			assert.Equal(t, 1, gen.refineCalls)
		})
	})

	t.Run("failed refinement emits no empty event and counts toward 3-attempt cap across reload", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			store := newTestSQLiteAppStore(t)
			sess := session.New()
			require.NoError(t, store.AddSession(t.Context(), sess))

			gen := &scriptedTitleGenerator{
				supportsRef: true,
				genFn:       func(context.Context, string, []string) (string, error) { return "Draft Title", nil },
				refineFn: func(context.Context, string, sessiontitle.RefineRequest) (sessiontitle.RefineResult, error) {
					return sessiontitle.RefineResult{}, errors.New("provider error")
				},
			}
			app := New(t.Context(), &mockRuntime{store: store}, sess, WithTitleGenerator(gen))

			// Attempt 1: initial title succeeds.
			sess.AddMessage(session.UserMessage("turn 1"))
			_, err := store.AddMessage(t.Context(), sess.ID, session.UserMessage("turn 1"))
			require.NoError(t, err)
			app.maybeStartAutoTitle(t.Context(), sess)
			synctest.Wait()
			_ = drainTitleEvents(app.events)

			// Attempt 2: turn 3 refinement fails — must NOT emit empty event.
			sess.AddMessage(session.UserMessage("turn 2"))
			_, err = store.AddMessage(t.Context(), sess.ID, session.UserMessage("turn 2"))
			require.NoError(t, err)
			sess.AddMessage(session.UserMessage("turn 3"))
			_, err = store.AddMessage(t.Context(), sess.ID, session.UserMessage("turn 3"))
			require.NoError(t, err)
			app.maybeStartAutoTitle(t.Context(), sess)
			synctest.Wait()
			assert.Empty(t, drainTitleEvents(app.events), "failed refinement must not emit empty SessionTitleEvent")
			assert.Equal(t, "Draft Title", sess.TitleSnapshot())

			// Reload from SQLite: attempt 3 fails on turn 4, exhausting MaxAutoTitleAttempts (3).
			reloaded, err := store.GetSession(t.Context(), sess.ID)
			require.NoError(t, err)
			assert.Equal(t, 2, reloaded.TitleState().AutoAttempts)

			app2 := New(t.Context(), &mockRuntime{store: store}, reloaded, WithTitleGenerator(gen))
			reloaded.AddMessage(session.UserMessage("turn 4"))
			_, err = store.AddMessage(t.Context(), sess.ID, session.UserMessage("turn 4"))
			require.NoError(t, err)
			app2.maybeStartAutoTitle(t.Context(), reloaded)
			synctest.Wait()
			assert.Empty(t, drainTitleEvents(app2.events))
			assert.Equal(t, 3, reloaded.TitleState().AutoAttempts)

			// Reload again: turn 5 must make NO call (cap reached).
			reloaded2, err := store.GetSession(t.Context(), sess.ID)
			require.NoError(t, err)
			app3 := New(t.Context(), &mockRuntime{store: store}, reloaded2, WithTitleGenerator(gen))
			reloaded2.AddMessage(session.UserMessage("turn 5"))
			app3.maybeStartAutoTitle(t.Context(), reloaded2)
			synctest.Wait()

			assert.Equal(t, 1, gen.genCalls)
			assert.Equal(t, 2, gen.refineCalls, "total automatic attempts (1 initial + 2 failed refinements) must stop at 3")
		})
	})

	t.Run("external harness completer skips automatic refinement", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			completer := &stubHarnessCompleter{title: "Harness Initial"}
			gen := sessiontitle.NewFromCompleters(completer)
			sess := session.New()
			app := New(t.Context(), &mockRuntime{}, sess, WithTitleGenerator(gen))

			sess.AddMessage(session.UserMessage("turn 1"))
			app.maybeStartAutoTitle(t.Context(), sess)
			synctest.Wait()
			assert.Equal(t, "Harness Initial", sess.TitleSnapshot())
			assert.Equal(t, int32(1), completer.calls.Load())

			sess.AddMessage(session.UserMessage("turn 2"))
			sess.AddMessage(session.UserMessage("turn 3"))
			app.maybeStartAutoTitle(t.Context(), sess)
			synctest.Wait()
			assert.Equal(t, int32(1), completer.calls.Load(), "external harness must not run automatic refinement")
		})
	})

	t.Run("manual regeneration keeps manual provenance and prevents later auto overwrite", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			store := newTestSQLiteAppStore(t)
			sess := session.New(session.WithTitle("User Custom Title"))
			require.NoError(t, store.AddSession(t.Context(), sess))

			gen := &scriptedTitleGenerator{
				supportsRef: true,
				genFn:       func(context.Context, string, []string) (string, error) { return "Manually Regenerated", nil },
				refineFn: func(context.Context, string, sessiontitle.RefineRequest) (sessiontitle.RefineResult, error) {
					return sessiontitle.RefineResult{Title: "Auto Overwrite", Changed: true}, nil
				},
			}
			app := New(t.Context(), &mockRuntime{store: store}, sess, WithTitleGenerator(gen))

			sess.AddMessage(session.UserMessage("turn 1"))
			require.NoError(t, app.RegenerateSessionTitle(t.Context()))
			synctest.Wait()
			assert.Equal(t, "Manually Regenerated", sess.TitleSnapshot())
			assert.Equal(t, session.TitleSourceManual, sess.TitleState().Source)

			// Subsequent turns must NOT trigger automatic refinement over the manually regenerated title.
			sess.AddMessage(session.UserMessage("turn 2"))
			sess.AddMessage(session.UserMessage("turn 3"))
			app.maybeStartAutoTitle(t.Context(), sess)
			synctest.Wait()

			assert.Zero(t, gen.refineCalls)
			assert.Equal(t, "Manually Regenerated", sess.TitleSnapshot())
		})
	})

	t.Run("prevents duplicate concurrent automatic title jobs", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			started := make(chan struct{})
			release := make(chan struct{})
			gen := &scriptedTitleGenerator{
				supportsRef: true,
				genFn: func(context.Context, string, []string) (string, error) {
					close(started)
					<-release
					return "Single Job Title", nil
				},
			}
			sess := session.New()
			app := New(t.Context(), &mockRuntime{}, sess, WithTitleGenerator(gen))

			sess.AddMessage(session.UserMessage("turn 1"))
			app.maybeStartAutoTitle(t.Context(), sess)
			<-started

			// A second trigger while job 1 is still in flight must be ignored.
			app.maybeStartAutoTitle(t.Context(), sess)
			close(release)
			synctest.Wait()

			assert.Equal(t, 1, gen.genCalls)
			assert.Equal(t, 1, gen.maxInFlight)
			assert.Equal(t, 1, sess.TitleState().AutoAttempts)
		})
	})

	t.Run("manual edit invalidates in-flight manual regeneration", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			store := newTestSQLiteAppStore(t)
			sess := session.New(session.WithTitle("Original Manual"))
			require.NoError(t, store.AddSession(t.Context(), sess))
			sess.AddMessage(session.UserMessage("hello"))

			started := make(chan struct{})
			release := make(chan struct{})
			gen := &scriptedTitleGenerator{
				supportsRef: true,
				genFn: func(context.Context, string, []string) (string, error) {
					close(started)
					<-release
					return "Stale Regenerated", nil
				},
			}
			app := New(t.Context(), &mockRuntime{store: store}, sess, WithTitleGenerator(gen))
			require.NoError(t, app.RegenerateSessionTitle(t.Context()))
			<-started

			require.NoError(t, app.UpdateSessionTitle(t.Context(), "Explicit Override"))
			close(release)
			synctest.Wait()

			assert.Equal(t, "Explicit Override", sess.TitleSnapshot())
			reloaded, err := store.GetSession(t.Context(), sess.ID)
			require.NoError(t, err)
			assert.Equal(t, "Explicit Override", reloaded.TitleSnapshot())

			evs := drainTitleEvents(app.events)
			require.Len(t, evs, 1)
			assert.Equal(t, "Explicit Override", evs[0].Title)
		})
	})

	t.Run("explicit manual regeneration supersedes silent in-flight background refinement", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			store := newTestSQLiteAppStore(t)
			sess := session.New()
			require.NoError(t, store.AddSession(t.Context(), sess))

			refineStarted := make(chan struct{})
			refineRelease := make(chan struct{})
			var refineCanceled atomic.Bool
			var genCalls atomic.Int32
			gen := &scriptedTitleGenerator{
				supportsRef: true,
				genFn: func(context.Context, string, []string) (string, error) {
					if genCalls.Add(1) == 1 {
						return "Initial Auto", nil
					}
					return "User Regenerated", nil
				},
				refineFn: func(ctx context.Context, _ string, _ sessiontitle.RefineRequest) (sessiontitle.RefineResult, error) {
					close(refineStarted)
					<-refineRelease
					refineCanceled.Store(ctx.Err() != nil)
					return sessiontitle.RefineResult{Title: "Stale Auto Refinement", Changed: true, ModelCalls: 1}, nil
				},
			}

			app := New(t.Context(), &mockRuntime{store: store}, sess, WithTitleGenerator(gen))
			sess.AddMessage(session.UserMessage("turn 1"))
			app.maybeStartAutoTitle(t.Context(), sess)
			synctest.Wait()
			_ = drainTitleEvents(app.events)

			sess.AddMessage(session.UserMessage("turn 2"))
			sess.AddMessage(session.UserMessage("turn 3"))
			app.maybeStartAutoTitle(t.Context(), sess)
			<-refineStarted

			// Silent refinement must NOT block /title regeneration; it must be canceled instead.
			require.NoError(t, app.RegenerateSessionTitle(t.Context()))
			close(refineRelease)
			synctest.Wait()

			assert.True(t, refineCanceled.Load())
			assert.Equal(t, "User Regenerated", sess.TitleSnapshot())
			assert.Equal(t, session.TitleSourceManual, sess.TitleState().Source)

			reloaded, err := store.GetSession(t.Context(), sess.ID)
			require.NoError(t, err)
			assert.Equal(t, "User Regenerated", reloaded.TitleSnapshot())
			assert.Equal(t, session.TitleSourceManual, reloaded.TitleState().Source)
		})
	})

	t.Run("concurrent external store edit rejects in-flight manual regeneration without divergence", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			store := newTestSQLiteAppStore(t)
			sess := session.New(session.WithTitle("Original"))
			require.NoError(t, store.AddSession(t.Context(), sess))
			sess.AddMessage(session.UserMessage("hello"))

			started := make(chan struct{})
			release := make(chan struct{})
			gen := &scriptedTitleGenerator{
				supportsRef: true,
				genFn: func(context.Context, string, []string) (string, error) {
					close(started)
					<-release
					return "Stale Regenerated", nil
				},
			}

			app := New(t.Context(), &mockRuntime{store: store}, sess, WithTitleGenerator(gen))
			require.NoError(t, app.RegenerateSessionTitle(t.Context()))
			<-started

			// External writer (e.g. control plane PATCH) updates SQLite directly.
			require.NoError(t, store.UpdateSessionTitle(t.Context(), sess.ID, "External Winner"))
			close(release)
			synctest.Wait()

			// Regeneration must not overwrite store or mutate live session,
			// and must emit an empty completion event so the sidebar clears its spinner.
			assert.Equal(t, "Original", sess.TitleSnapshot())
			evs := drainTitleEvents(app.events)
			require.Len(t, evs, 1)
			assert.Empty(t, evs[0].Title, "rejected manual regeneration should emit empty spinner-clear event")
			reloaded, err := store.GetSession(t.Context(), sess.ID)
			require.NoError(t, err)
			assert.Equal(t, "External Winner", reloaded.TitleSnapshot())
		})
	})

	t.Run("manual edit between auto commit and UI publication keeps manual title in UI", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			store := newTestSQLiteAppStore(t)
			sess := session.New()
			require.NoError(t, store.AddSession(t.Context(), sess))

			autoCommitted := make(chan struct{})
			releasePublish := make(chan struct{})
			gen := &scriptedTitleGenerator{
				supportsRef: true,
				genFn: func(context.Context, string, []string) (string, error) {
					return "Committed Auto Title", nil
				},
			}
			app := New(t.Context(), &mockRuntime{store: store}, sess, WithTitleGenerator(gen))
			app.beforePublishTitleEvent = func() {
				close(autoCommitted)
				<-releasePublish
			}

			sess.AddMessage(session.UserMessage("turn 1"))
			app.maybeStartAutoTitle(t.Context(), sess)
			<-autoCommitted

			// User manually edits title AFTER auto-title committed to SQLite but BEFORE it published to UI.
			require.NoError(t, app.UpdateSessionTitle(t.Context(), "Manual UI Winner"))
			close(releasePublish)
			synctest.Wait()

			evs := drainTitleEvents(app.events)
			require.Len(t, evs, 1, "superseded auto title must never be published after manual edit")
			assert.Equal(t, "Manual UI Winner", evs[0].Title)
			assert.Equal(t, "Manual UI Winner", sess.TitleSnapshot())
		})
	})

	t.Run("NewSession (/clear) and ReplaceSession during in-flight title job stay race-free and unblock new session", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			store := newTestSQLiteAppStore(t)
			oldSess := session.New()
			require.NoError(t, store.AddSession(t.Context(), oldSess))

			firstStarted := make(chan struct{})
			releaseFirst := make(chan struct{})
			var calls atomic.Int32
			gen := &scriptedTitleGenerator{
				supportsRef: true,
				genFn: func(_ context.Context, _ string, _ []string) (string, error) {
					if calls.Add(1) == 1 {
						close(firstStarted)
						<-releaseFirst
						return "Old Session Title", nil
					}
					return "Cleared Session Title", nil
				},
			}

			app := New(t.Context(), &mockRuntime{store: store}, oldSess, WithTitleGenerator(gen))
			oldSess.AddMessage(session.UserMessage("old prompt"))
			app.maybeStartAutoTitle(t.Context(), oldSess)
			<-firstStarted
			assert.True(t, app.IsTitleGenerating())

			// /clear creates a brand-new session while oldSess's title job is still running.
			app.NewSession()
			assert.False(t, app.IsTitleGenerating(), "NewSession must clear titleGenerating for the new session")

			clearedSess := app.Session()
			require.NoError(t, store.AddSession(t.Context(), clearedSess))
			clearedSess.AddMessage(session.UserMessage("new prompt"))
			app.maybeStartAutoTitle(t.Context(), clearedSess)

			// Also test ReplaceSession concurrently while old job finishes.
			close(releaseFirst)
			synctest.Wait()

			assert.Equal(t, "Cleared Session Title", clearedSess.TitleSnapshot())
			assert.False(t, app.IsTitleGenerating())

			replacement := session.New()
			app.ReplaceSession(t.Context(), replacement)
			assert.False(t, app.IsTitleGenerating())
		})
	})

	t.Run("real generator fallback calls are bounded and reported across reloads", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			store := newTestSQLiteAppStore(t)
			sess := session.New()
			require.NoError(t, store.AddSession(t.Context(), sess))

			failingProviders := make([]provider.Provider, 8)
			var totalCalls atomic.Int32
			for i := range failingProviders {
				failingProviders[i] = &failingTitleProvider{
					id:    modelsdev.NewID("test", "broken"),
					calls: &totalCalls,
				}
			}

			gen := sessiontitle.New(failingProviders...)
			app := New(t.Context(), &mockRuntime{store: store}, sess, WithTitleGenerator(gen))
			sess.AddMessage(session.UserMessage("turn 1"))
			app.maybeStartAutoTitle(t.Context(), sess)
			synctest.Wait()

			assert.Equal(t, int32(session.MaxAutoTitleModelCalls), totalCalls.Load())
			reloaded, err := store.GetSession(t.Context(), sess.ID)
			require.NoError(t, err)
			assert.Equal(t, 1, reloaded.TitleState().AutoAttempts)
			assert.Equal(t, session.MaxAutoTitleModelCalls, reloaded.TitleState().AutoModelCalls)

			// Turn 2 after reload must make zero additional calls because model-call budget is exhausted.
			app2 := New(t.Context(), &mockRuntime{store: store}, reloaded, WithTitleGenerator(gen))
			reloaded.AddMessage(session.UserMessage("turn 2"))
			app2.maybeStartAutoTitle(t.Context(), reloaded)
			synctest.Wait()
			assert.Equal(t, int32(session.MaxAutoTitleModelCalls), totalCalls.Load())
		})
	})

	t.Run("fresh unpersisted session inserted mid-flight charges actual calls and still refines at turn 3", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			store := newTestSQLiteAppStore(t)
			// Fresh session NOT yet persisted in SQLite (matches lazy local RunStream insert).
			sess := session.New()

			started := make(chan struct{})
			release := make(chan struct{})
			primary := &gatedTitleProvider{
				id: modelsdev.NewID("test", "primary"),
				replies: []string{
					"Initial Fresh Title",
					"Refined Fresh Title",
				},
				onCall: func(call int) {
					if call == 1 {
						close(started)
						<-release
					}
				},
			}
			// Add 5 fallback models (6 candidates total) so an unpersisted
			// reservation would equal MaxAutoTitleModelCalls if persisted.
			var extraCalls atomic.Int32
			candidates := make([]provider.Provider, 0, 6)
			candidates = append(candidates, primary)
			for range 5 {
				candidates = append(candidates, &failingTitleProvider{
					id:    modelsdev.NewID("test", "fallback"),
					calls: &extraCalls,
				})
			}

			gen := sessiontitle.New(candidates...)
			app := New(t.Context(), &mockRuntime{store: store}, sess, WithTitleGenerator(gen))

			// Turn 1: starts title job BEFORE the session row exists in SQLite.
			sess.AddMessage(session.UserMessage("first prompt"))
			app.maybeStartAutoTitle(t.Context(), sess)
			<-started

			// Simulate LocalRuntime.RunStream inserting the session row while
			// initial title generation is still in flight.
			require.NoError(t, store.UpdateSession(t.Context(), sess))

			close(release)
			synctest.Wait()

			assert.Equal(t, "Initial Fresh Title", sess.TitleSnapshot())
			assert.Equal(t, 1, sess.TitleState().AutoModelCalls, "only the 1 executed call should be charged")
			assert.Zero(t, extraCalls.Load())

			reloaded, err := store.GetSession(t.Context(), sess.ID)
			require.NoError(t, err)
			assert.Equal(t, 1, reloaded.TitleState().AutoModelCalls, "SQLite must record 1 actual call, not the 6-call reservation")

			// Turns 2 and 3: third-turn refinement must still be eligible and succeed.
			sess.AddMessage(session.UserMessage("second prompt"))
			sess.AddMessage(session.UserMessage("third prompt"))
			app.maybeStartAutoTitle(t.Context(), sess)
			synctest.Wait()

			assert.Equal(t, "Refined Fresh Title", sess.TitleSnapshot())
			assert.True(t, sess.TitleState().Refined)
			assert.Equal(t, 2, sess.TitleState().AutoModelCalls)
		})
	})

	t.Run("exhausted untitled session emits spinner-clear event on subsequent StreamStarted", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			store := newTestSQLiteAppStore(t)
			sess := session.New()
			require.NoError(t, store.AddSession(t.Context(), sess))

			gen := &scriptedTitleGenerator{
				supportsRef: true,
				genFn: func(context.Context, string, []string) (string, error) {
					return "", errors.New("always fails")
				},
			}
			app := New(t.Context(), &mockRuntime{store: store}, sess, WithTitleGenerator(gen))

			// Exhaust all 3 automatic attempts.
			for _, msg := range []string{"turn 1", "turn 2", "turn 3"} {
				sess.AddMessage(session.UserMessage(msg))
				app.maybeStartAutoTitle(t.Context(), sess)
				synctest.Wait()
				_ = drainTitleEvents(app.events)
			}
			assert.Equal(t, session.MaxAutoTitleAttempts, sess.TitleState().AutoAttempts)

			// Turn 4: no title job starts, and StreamStarted must emit an empty
			// SessionTitleEvent so the sidebar clears "Generating title…".
			sess.AddMessage(session.UserMessage("turn 4"))
			app.maybeStartAutoTitle(t.Context(), sess)
			assert.False(t, app.IsTitleGenerating())

			stream := make(chan runtime.Event, 2)
			stream <- runtime.StreamStarted(sess.ID, "root")
			stream <- runtime.StreamStopped(sess.ID, "root", runtime.TurnEndReasonNormal)
			close(stream)
			app.forwardRunStreamEvents(t.Context(), sess, stream, nil)

			evs := drainTitleEvents(app.events)
			require.Len(t, evs, 1)
			assert.Empty(t, evs[0].Title, "exhausted untitled turn must clear sidebar title spinner")
		})
	})

	t.Run("initially unpersisted session gates second handle on durable budget reservation", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			store := newTestSQLiteAppStore(t)

			// Brand-new local session, NOT persisted in SQLite yet.
			sess1 := session.New()
			sess1.AddMessage(session.UserMessage("first prompt on unpersisted session"))

			started1 := make(chan struct{})
			release1 := make(chan struct{})
			var calls1 atomic.Int32
			// 4 failing candidates on handle 1 reserve 4 of 6 durable calls.
			candidates1 := make([]provider.Provider, 4)
			for i := range candidates1 {
				idx := i
				candidates1[i] = &gatedTitleProvider{
					id: modelsdev.NewID("test", fmt.Sprintf("h1-cand-%d", idx)),
					onCall: func(int) {
						if calls1.Add(1) == 1 {
							close(started1)
							<-release1
						}
					},
				}
			}

			var calls2 atomic.Int32
			candidates2 := make([]provider.Provider, 4)
			for i := range candidates2 {
				idx := i
				candidates2[i] = &gatedTitleProvider{
					id: modelsdev.NewID("test", fmt.Sprintf("h2-cand-%d", idx)),
					onCall: func(int) {
						calls2.Add(1)
					},
				}
			}

			app1 := New(t.Context(), &mockRuntime{store: store}, sess1, WithTitleGenerator(sessiontitle.New(candidates1...)))
			app1.maybeStartAutoTitle(t.Context(), sess1)
			<-started1

			// Simulate lazy RunStream persistence of sess1 while handle 1 is blocked inside provider.
			require.NoError(t, store.UpdateSession(t.Context(), sess1))

			// Second handle loads the session from SQLite and tries to start auto-title while handle 1 is gated.
			sess2, err := store.GetSession(t.Context(), sess1.ID)
			require.NoError(t, err)
			sess2.AddMessage(session.UserMessage("first prompt on unpersisted session"))
			app2 := New(t.Context(), &mockRuntime{store: store}, sess2, WithTitleGenerator(sessiontitle.New(candidates2...)))
			app2.maybeStartAutoTitle(t.Context(), sess2)
			synctest.Wait()

			// Handle 2 must be capped to the remaining 2 calls (6 - 4 reserved by handle 1).
			assert.Equal(t, int32(2), calls2.Load(), "second handle must only spend unreserved remaining budget")

			close(release1)
			synctest.Wait()

			assert.Equal(t, int32(4), calls1.Load())
			assert.Equal(t, int32(session.MaxAutoTitleModelCalls), calls1.Load()+calls2.Load(), "combined calls across both handles must never exceed MaxAutoTitleModelCalls")

			reloaded, err := store.GetSession(t.Context(), sess1.ID)
			require.NoError(t, err)
			assert.Equal(t, session.MaxAutoTitleModelCalls, reloaded.TitleState().AutoModelCalls)
		})
	})

	t.Run("remote runtime delayed auto-title cannot override manually PATCHed title in App", func(t *testing.T) {
		t.Parallel()

		sess := session.New(session.WithID("remote-sess"))
		rt := &remoteManualMockRuntime{}
		// Remote runtime has nil titleGen (server generates titles).
		a := New(t.Context(), rt, sess)

		// Manual edit succeeds at server version 2.
		require.NoError(t, a.UpdateSessionTitle(t.Context(), "Manual PATCH Title"))
		evs := drainTitleEvents(a.events)
		require.Len(t, evs, 1)
		assert.Equal(t, "Manual PATCH Title", evs[0].Title)
		assert.Equal(t, int64(2), evs[0].Version)
		assert.Equal(t, session.TitleSourceManual, evs[0].Source)

		// Delayed HTTP RunStream delivers older auto-title (version 1, source=auto).
		stream := make(chan runtime.Event, 2)
		stream <- runtime.SessionTitleVersioned(sess.ID, "Delayed Auto Title", 1, session.TitleSourceAuto)
		stream <- runtime.StreamStopped(sess.ID, "root", runtime.TurnEndReasonNormal)
		close(stream)
		a.forwardRunStreamEvents(t.Context(), sess, stream, nil)

		// Delayed background /events replay also delivers older auto-title and unversioned title.
		a.forwardBackgroundEvent(t.Context(), runtime.SessionTitleVersioned(sess.ID, "Replayed Auto Title", 1, session.TitleSourceAuto))
		a.forwardBackgroundEvent(t.Context(), runtime.SessionTitle(sess.ID, "Legacy Unversioned Auto"))

		assert.Empty(t, drainTitleEvents(a.events), "delayed/replayed auto-title events must be suppressed after manual PATCH")
		assert.Equal(t, "Manual PATCH Title", sess.TitleSnapshot())
		assert.Equal(t, session.TitleSourceManual, sess.TitleState().Source)
		assert.Equal(t, int64(2), sess.TitleState().Version)
	})

	t.Run("reconciled own commit still emits UI title event while superseding write suppresses it", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			// Auto-title: own commit already reconciled onto sess still emits UI event.
			baseStore := newTestSQLiteAppStore(t)
			tsStore := baseStore.(session.TitleStateStore)
			reconcilingStore := &reconcilingTitleStore{Store: baseStore, ts: tsStore}
			sess := session.New()
			sess.AddMessage(session.UserMessage("build feature"))
			require.NoError(t, baseStore.AddSession(t.Context(), sess))

			gen := &scriptedTitleGenerator{
				supportsRef: true,
				genFn:       func(context.Context, string, []string) (string, error) { return "Own Auto Commit", nil },
			}
			a := New(t.Context(), &mockRuntime{store: reconcilingStore}, sess, WithTitleGenerator(gen))
			a.maybeStartAutoTitle(t.Context(), sess)
			synctest.Wait()

			evs := drainTitleEvents(a.events)
			require.Len(t, evs, 1, "reconciled own auto-title commit must still emit UI title event")
			assert.Equal(t, "Own Auto Commit", evs[0].Title)
			assert.Equal(t, int64(1), evs[0].Version)
			assert.Equal(t, session.TitleSourceAuto, evs[0].Source)

			// Manual regeneration: own commit already reconciled onto sess still emits UI event.
			gen.genFn = func(context.Context, string, []string) (string, error) { return "Own Regen Commit", nil }
			require.NoError(t, a.RegenerateSessionTitle(t.Context()))
			synctest.Wait()

			evs = drainTitleEvents(a.events)
			require.Len(t, evs, 1, "reconciled own manual regen commit must still emit UI title event")
			assert.Equal(t, "Own Regen Commit", evs[0].Title)
			assert.Equal(t, int64(2), evs[0].Version)
			assert.Equal(t, session.TitleSourceManual, evs[0].Source)

			// Superseding external manual edit before commit suppresses regen UI title event.
			other, err := baseStore.GetSession(t.Context(), sess.ID)
			require.NoError(t, err)
			reconcilingStore.supersedeWith = func(ctx context.Context) {
				require.NoError(t, tsStore.SaveManualTitle(ctx, other, "External Winner"))
				require.NoError(t, baseStore.UpdateSession(ctx, sess))
			}
			gen.genFn = func(context.Context, string, []string) (string, error) { return "Stale Regen", nil }
			require.NoError(t, a.RegenerateSessionTitle(t.Context()))
			synctest.Wait()

			evs = drainTitleEvents(a.events)
			for _, ev := range evs {
				assert.NotEqual(t, "Stale Regen", ev.Title, "superseded regen must not emit stale title event")
			}
			assert.Equal(t, "External Winner", sess.TitleSnapshot())
		})
	})
}

type reconcilingTitleStore struct {
	session.Store

	ts            session.TitleStateStore
	supersedeWith func(ctx context.Context)
}

func (s *reconcilingTitleStore) ClaimAutoTitleAttempt(ctx context.Context, sess *session.Session, userTurns int, supportsRefinement bool, candidateCount int) (session.TitleAttemptClaim, bool, error) {
	return s.ts.ClaimAutoTitleAttempt(ctx, sess, userTurns, supportsRefinement, candidateCount)
}

func (s *reconcilingTitleStore) SettleAutoTitleAttempt(ctx context.Context, sess *session.Session, claim session.TitleAttemptClaim, actualModelCalls int) error {
	return s.ts.SettleAutoTitleAttempt(ctx, sess, claim, actualModelCalls)
}

func (s *reconcilingTitleStore) CommitAutoTitle(ctx context.Context, sess *session.Session, claim session.TitleAttemptClaim, title string, changed bool, actualModelCalls int) (session.TitleState, bool, error) {
	st, applied, err := s.ts.CommitAutoTitle(ctx, sess, claim, title, changed, actualModelCalls)
	if err == nil && applied {
		// Reconcile metadata snapshot right after commit (mirrors intervening metadata save).
		_ = s.UpdateSession(ctx, sess)
	}
	return st, applied, err
}

func (s *reconcilingTitleStore) SaveManualTitle(ctx context.Context, sess *session.Session, title string) error {
	return s.ts.SaveManualTitle(ctx, sess, title)
}

func (s *reconcilingTitleStore) CommitManualRegeneratedTitle(ctx context.Context, sess *session.Session, expectedVersion int64, title string) (session.TitleState, bool, error) {
	if s.supersedeWith != nil {
		s.supersedeWith(ctx)
	}
	st, applied, err := s.ts.CommitManualRegeneratedTitle(ctx, sess, expectedVersion, title)
	if err == nil && applied {
		_ = s.UpdateSession(ctx, sess)
	}
	return st, applied, err
}

type remoteManualMockRuntime struct {
	mockRuntime
}

func (r *remoteManualMockRuntime) UpdateSessionTitle(_ context.Context, sess *session.Session, title string) error {
	sess.SyncRemoteManualTitle(title, 2)
	return nil
}

type gatedTitleProvider struct {
	id      modelsdev.ID
	mu      sync.Mutex
	calls   int
	replies []string
	onCall  func(call int)
}

func (p *gatedTitleProvider) ID() modelsdev.ID { return p.id }

func (p *gatedTitleProvider) CreateChatCompletionStream(context.Context, []chat.Message, []tools.Tool) (chat.MessageStream, error) {
	p.mu.Lock()
	idx := p.calls
	p.calls++
	reply := ""
	if idx < len(p.replies) {
		reply = p.replies[idx]
	}
	onCall := p.onCall
	p.mu.Unlock()
	if onCall != nil {
		onCall(idx + 1)
	}
	return &singleTitleStream{content: reply}, nil
}

func (p *gatedTitleProvider) BaseConfig() base.Config {
	return base.Config{
		RebuildProvider: func(context.Context, *latest.ModelConfig, ...options.Opt) (provider.Provider, error) {
			return p, nil
		},
	}
}

type singleTitleStream struct {
	content string
	sent    bool
}

func (s *singleTitleStream) Recv() (chat.MessageStreamResponse, error) {
	if s.sent {
		return chat.MessageStreamResponse{}, io.EOF
	}
	s.sent = true
	return chat.MessageStreamResponse{
		Choices: []chat.MessageStreamChoice{{Delta: chat.MessageDelta{Content: s.content}}},
	}, nil
}

func (s *singleTitleStream) Close() {}

type failingTitleProvider struct {
	id    modelsdev.ID
	calls *atomic.Int32
}

func (p *failingTitleProvider) ID() modelsdev.ID { return p.id }

func (p *failingTitleProvider) CreateChatCompletionStream(context.Context, []chat.Message, []tools.Tool) (chat.MessageStream, error) {
	p.calls.Add(1)
	return nil, errors.New("provider failure")
}

func (p *failingTitleProvider) BaseConfig() base.Config {
	return base.Config{
		RebuildProvider: func(context.Context, *latest.ModelConfig, ...options.Opt) (provider.Provider, error) {
			return p, nil
		},
	}
}
