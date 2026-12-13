package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/api"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/config"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/model/provider"
	"github.com/docker/docker-agent/pkg/model/provider/base"
	"github.com/docker/docker-agent/pkg/model/provider/options"
	"github.com/docker/docker-agent/pkg/modelsdev"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/runtime/remote"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/session/sqlitestore"
	"github.com/docker/docker-agent/pkg/sessiontitle"
	"github.com/docker/docker-agent/pkg/tools"
)

type scriptedTitleProvider struct {
	id        modelsdev.ID
	mu        sync.Mutex
	calls     int
	responses []titleReply
	onCall    func(ctx context.Context, call int, msgs []chat.Message)
}

type titleReply struct {
	content string
	err     error
}

func (p *scriptedTitleProvider) ID() modelsdev.ID { return p.id }

func (p *scriptedTitleProvider) CreateChatCompletionStream(ctx context.Context, msgs []chat.Message, _ []tools.Tool) (chat.MessageStream, error) {
	p.mu.Lock()
	idx := p.calls
	p.calls++
	var reply titleReply
	if idx < len(p.responses) {
		reply = p.responses[idx]
	}
	onCall := p.onCall
	p.mu.Unlock()

	if onCall != nil {
		onCall(ctx, idx+1, msgs)
	}
	if reply.err != nil {
		return nil, reply.err
	}
	return &oneShotTitleStream{content: reply.content}, nil
}

func (p *scriptedTitleProvider) BaseConfig() base.Config {
	return base.Config{
		RebuildProvider: func(context.Context, *latest.ModelConfig, ...options.Opt) (provider.Provider, error) {
			return p, nil
		},
	}
}

func (p *scriptedTitleProvider) callCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

type oneShotTitleStream struct {
	content string
	sent    bool
}

func (s *oneShotTitleStream) Recv() (chat.MessageStreamResponse, error) {
	if s.sent {
		return chat.MessageStreamResponse{}, io.EOF
	}
	s.sent = true
	return chat.MessageStreamResponse{
		Choices: []chat.MessageStreamChoice{
			{Delta: chat.MessageDelta{Content: s.content}},
		},
	}, nil
}

func (s *oneShotTitleStream) Close() {}

func newSQLiteServerStore(t *testing.T) session.Store {
	t.Helper()
	store, err := sqlitestore.New(t.Context(), filepath.Join(t.TempDir(), "sessions.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func attachTestSessionWithTitleGen(t *testing.T, sm *SessionManager, sess *session.Session, gen *sessiontitle.Generator) {
	t.Helper()
	sm.runtimeSessions.Store(sess.ID, &activeRuntimes{
		runtime:  &fakeRuntime{},
		session:  sess,
		titleGen: gen,
	})
}

func collectTitleEvents(events <-chan runtime.Event) []string {
	var titles []string
	for ev := range events {
		if te, ok := ev.(*runtime.SessionTitleEvent); ok {
			titles = append(titles, te.Title)
		}
	}
	return titles
}

func TestServerSessionTitle_PreConfiguredTitleNeverOverwritten(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		store := newSQLiteServerStore(t)
		sm := NewSessionManager(ctx, config.Sources{}, store, 0, &config.RuntimeConfig{})

		sess, err := sm.CreateSession(ctx, &session.Session{Title: "Deploy Check"})
		require.NoError(t, err)

		tp := &scriptedTitleProvider{
			id:        modelsdev.NewID("test", "title"),
			responses: []titleReply{{content: "Should Not Run"}},
		}
		attachTestSessionWithTitleGen(t, sm, sess, sessiontitle.New(tp))

		for _, msg := range []string{"turn 1", "turn 2", "turn 3", "turn 4"} {
			events, err := sm.RunSession(ctx, sess.ID, "agent", "root", []api.Message{{Content: msg}}, "")
			require.NoError(t, err)
			titles := collectTitleEvents(events)
			assert.Equal(t, []string{"Deploy Check"}, titles)
		}

		synctest.Wait()
		assert.Zero(t, tp.callCount())
		reloaded, err := store.GetSession(ctx, sess.ID)
		require.NoError(t, err)
		assert.Equal(t, "Deploy Check", reloaded.TitleSnapshot())
		assert.Equal(t, session.TitleSourceManual, reloaded.TitleState().Source)
	})
}

func TestServerSessionTitle_ManualEditInvalidatesInFlightInitialAndRefinement(t *testing.T) {
	t.Parallel()

	t.Run("manual PATCH invalidates in-flight initial generation", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			ctx := t.Context()
			store := newSQLiteServerStore(t)
			sm := NewSessionManager(ctx, config.Sources{}, store, 0, &config.RuntimeConfig{})
			sess, err := sm.CreateSession(ctx, &session.Session{})
			require.NoError(t, err)

			started := make(chan struct{})
			release := make(chan struct{})
			var canceled atomic.Bool
			tp := &scriptedTitleProvider{
				id:        modelsdev.NewID("test", "slow"),
				responses: []titleReply{{content: "Stale Auto Title"}},
				onCall: func(callCtx context.Context, _ int, _ []chat.Message) {
					close(started)
					<-release
					canceled.Store(callCtx.Err() != nil)
				},
			}
			attachTestSessionWithTitleGen(t, sm, sess, sessiontitle.New(tp))

			events, err := sm.RunSession(ctx, sess.ID, "agent", "root", []api.Message{{Content: "turn 1"}}, "")
			require.NoError(t, err)
			<-started
			for range events {
			}

			// User manually sets title while initial auto-title is still in flight.
			require.NoError(t, sm.UpdateSessionTitle(ctx, sess.ID, "Manual Winner"))
			close(release)
			synctest.Wait()

			assert.True(t, canceled.Load())
			assert.Equal(t, "Manual Winner", sess.TitleSnapshot())
			assert.Equal(t, 1, sess.TitleState().AutoModelCalls, "completed cancelled call must still be charged on live session")
			reloaded, err := store.GetSession(ctx, sess.ID)
			require.NoError(t, err)
			assert.Equal(t, "Manual Winner", reloaded.TitleSnapshot())
			assert.Equal(t, session.TitleSourceManual, reloaded.TitleState().Source)
			assert.Equal(t, 1, reloaded.TitleState().AutoModelCalls, "completed cancelled call must still be charged in store")
		})
	})

	t.Run("manual PATCH invalidates in-flight turn-3 refinement", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			ctx := t.Context()
			store := newSQLiteServerStore(t)
			sm := NewSessionManager(ctx, config.Sources{}, store, 0, &config.RuntimeConfig{})
			sess, err := sm.CreateSession(ctx, &session.Session{})
			require.NoError(t, err)

			refineStarted := make(chan struct{})
			refineRelease := make(chan struct{})
			tp := &scriptedTitleProvider{
				id: modelsdev.NewID("test", "refine"),
				responses: []titleReply{
					{content: "Initial Auto"},
					{content: "Stale Refined"},
				},
				onCall: func(_ context.Context, call int, _ []chat.Message) {
					if call == 2 {
						close(refineStarted)
						<-refineRelease
					}
				},
			}
			attachTestSessionWithTitleGen(t, sm, sess, sessiontitle.New(tp))

			// Turn 1: initial title.
			ev1, err := sm.RunSession(ctx, sess.ID, "agent", "root", []api.Message{{Content: "turn 1"}}, "")
			require.NoError(t, err)
			for range ev1 {
			}
			synctest.Wait()
			assert.Equal(t, "Initial Auto", sess.TitleSnapshot())

			// Turn 2: no refinement.
			ev2, err := sm.RunSession(ctx, sess.ID, "agent", "root", []api.Message{{Content: "turn 2"}}, "")
			require.NoError(t, err)
			for range ev2 {
			}
			synctest.Wait()
			assert.Equal(t, 1, tp.callCount())

			// Turn 3: starts refinement; user manually sets title before it finishes.
			ev3, err := sm.RunSession(ctx, sess.ID, "agent", "root", []api.Message{{Content: "turn 3"}}, "")
			require.NoError(t, err)
			<-refineStarted
			for range ev3 {
			}

			require.NoError(t, sm.UpdateSessionTitle(ctx, sess.ID, "Manual Turn 3"))
			close(refineRelease)
			synctest.Wait()

			assert.Equal(t, "Manual Turn 3", sess.TitleSnapshot())
			assert.Equal(t, 2, sess.TitleState().AutoModelCalls, "initial + completed cancelled refinement call must both be charged")
			reloaded, err := store.GetSession(ctx, sess.ID)
			require.NoError(t, err)
			assert.Equal(t, "Manual Turn 3", reloaded.TitleSnapshot())
			assert.Equal(t, session.TitleSourceManual, reloaded.TitleState().Source)
			assert.Equal(t, 2, reloaded.TitleState().AutoModelCalls)
		})
	})
}

func TestServerSessionTitle_Turn3RefinementAndReloadAttemptCap(t *testing.T) {
	t.Parallel()

	t.Run("turn 3 refinement updates title once then stops", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			ctx := t.Context()
			store := newSQLiteServerStore(t)
			sm := NewSessionManager(ctx, config.Sources{}, store, 0, &config.RuntimeConfig{})
			sess, err := sm.CreateSession(ctx, &session.Session{})
			require.NoError(t, err)

			tp := &scriptedTitleProvider{
				id: modelsdev.NewID("test", "title"),
				responses: []titleReply{
					{content: "Initial Auto"},
					{content: "Refined Auto"},
				},
			}
			attachTestSessionWithTitleGen(t, sm, sess, sessiontitle.New(tp))

			for _, msg := range []string{"turn 1", "turn 2", "turn 3", "turn 4"} {
				ev, err := sm.RunSession(ctx, sess.ID, "agent", "root", []api.Message{{Content: msg}}, "")
				require.NoError(t, err)
				for range ev {
				}
				synctest.Wait()
			}

			assert.Equal(t, 2, tp.callCount())
			reloaded, err := store.GetSession(ctx, sess.ID)
			require.NoError(t, err)
			assert.Equal(t, "Refined Auto", reloaded.TitleSnapshot())
			assert.True(t, reloaded.TitleState().Refined)
			assert.Equal(t, 2, reloaded.TitleState().AutoAttempts)
		})
	})

	t.Run("failed refinement emits no empty event and 3-attempt cap persists across reload", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			ctx := t.Context()
			dbPath := filepath.Join(t.TempDir(), "sessions.db")
			store1, err := sqlitestore.New(ctx, dbPath)
			require.NoError(t, err)
			sm1 := NewSessionManager(ctx, config.Sources{}, store1, 0, &config.RuntimeConfig{})
			sess, err := sm1.CreateSession(ctx, &session.Session{})
			require.NoError(t, err)

			tp1 := &scriptedTitleProvider{
				id: modelsdev.NewID("test", "title"),
				responses: []titleReply{
					{content: "Initial Auto"},
					{err: errors.New("refinement failure 1")},
				},
			}
			attachTestSessionWithTitleGen(t, sm1, sess, sessiontitle.New(tp1))

			// Turns 1, 2, 3 (attempt 1 succeeds, attempt 2 fails).
			// Persist messages into session_items just as LocalRuntime does so
			// reopening SQLite restores the conversation history.
			for i, msg := range []string{"turn 1", "turn 2", "turn 3"} {
				ev, err := sm1.RunSession(ctx, sess.ID, "agent", "root", []api.Message{{Content: msg}}, "")
				require.NoError(t, err)
				titles := collectTitleEvents(ev)
				synctest.Wait()
				_, err = store1.AddMessage(ctx, sess.ID, session.UserMessage(msg))
				require.NoError(t, err)
				if i == 2 {
					for _, title := range titles {
						assert.NotEmpty(t, title, "failed refinement must never emit empty SessionTitleEvent")
					}
				}
			}
			require.NoError(t, store1.Close())

			// Reopen SQLite in a fresh SessionManager (simulating restart/reload).
			store2, err := sqlitestore.New(ctx, dbPath)
			require.NoError(t, err)
			t.Cleanup(func() { _ = store2.Close() })
			sm2 := NewSessionManager(ctx, config.Sources{}, store2, 0, &config.RuntimeConfig{})

			reloaded, err := store2.GetSession(ctx, sess.ID)
			require.NoError(t, err)
			assert.Equal(t, 2, reloaded.TitleState().AutoAttempts)

			tp2 := &scriptedTitleProvider{
				id: modelsdev.NewID("test", "title"),
				responses: []titleReply{
					{err: errors.New("refinement failure 2")},
					{content: "Should Never Run"},
				},
			}
			attachTestSessionWithTitleGen(t, sm2, reloaded, sessiontitle.New(tp2))

			// Turn 4: attempt 3 fails -> cap reached.
			ev4, err := sm2.RunSession(ctx, sess.ID, "agent", "root", []api.Message{{Content: "turn 4"}}, "")
			require.NoError(t, err)
			for range ev4 {
			}
			synctest.Wait()
			assert.Equal(t, 1, tp2.callCount())

			// Turn 5: must NOT make a 4th attempt.
			ev5, err := sm2.RunSession(ctx, sess.ID, "agent", "root", []api.Message{{Content: "turn 5"}}, "")
			require.NoError(t, err)
			for range ev5 {
			}
			synctest.Wait()
			assert.Equal(t, 1, tp2.callCount())

			finalSess, err := store2.GetSession(ctx, sess.ID)
			require.NoError(t, err)
			assert.Equal(t, "Initial Auto", finalSess.TitleSnapshot())
			assert.Equal(t, session.MaxAutoTitleAttempts, finalSess.TitleState().AutoAttempts)
		})
	})

	t.Run("KEEP refinement keeps title, emits no replacement event, and stops future attempts", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			ctx := t.Context()
			store := newSQLiteServerStore(t)
			sm := NewSessionManager(ctx, config.Sources{}, store, 0, &config.RuntimeConfig{})
			sess, err := sm.CreateSession(ctx, &session.Session{})
			require.NoError(t, err)

			tp := &scriptedTitleProvider{
				id: modelsdev.NewID("test", "keep"),
				responses: []titleReply{
					{content: "Steady Topic"},
					{content: "KEEP"},
				},
			}
			attachTestSessionWithTitleGen(t, sm, sess, sessiontitle.New(tp))

			for i, msg := range []string{"turn 1", "turn 2", "turn 3", "turn 4"} {
				ev, err := sm.RunSession(ctx, sess.ID, "agent", "root", []api.Message{{Content: msg}}, "")
				require.NoError(t, err)
				titles := collectTitleEvents(ev)
				synctest.Wait()
				if i >= 2 {
					// Only the existing title re-emission at turn start; never a blank or new title.
					assert.Equal(t, []string{"Steady Topic"}, titles)
				}
			}

			assert.Equal(t, 2, tp.callCount())
			reloaded, err := store.GetSession(ctx, sess.ID)
			require.NoError(t, err)
			assert.Equal(t, "Steady Topic", reloaded.TitleSnapshot())
			assert.True(t, reloaded.TitleState().Refined)
		})
	})
}

func TestServerForkSession_PreservesManualAndAutoTitleOwnership(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	store := newSQLiteServerStore(t)
	sm := NewSessionManager(ctx, config.Sources{}, store, 0, &config.RuntimeConfig{})

	// Manual parent -> forked title stays manual.
	manualParent, err := sm.CreateSession(ctx, &session.Session{Title: "Release Plan"})
	require.NoError(t, err)
	_, err = store.AddMessage(ctx, manualParent.ID, session.UserMessage("first"))
	require.NoError(t, err)

	forkedManual, err := sm.ForkSession(ctx, manualParent.ID, 0)
	require.NoError(t, err)
	assert.Equal(t, "Release Plan (fork 1)", forkedManual.TitleSnapshot())
	assert.Equal(t, session.TitleSourceManual, forkedManual.TitleState().Source)

	// Untitled parent -> forked title stays unset so auto-generation runs.
	untitledParent, err := sm.CreateSession(ctx, &session.Session{})
	require.NoError(t, err)
	_, err = store.AddMessage(ctx, untitledParent.ID, session.UserMessage("first"))
	require.NoError(t, err)

	forkedUntitled, err := sm.ForkSession(ctx, untitledParent.ID, 0)
	require.NoError(t, err)
	assert.Empty(t, forkedUntitled.TitleSnapshot())
	assert.Equal(t, session.TitleSourceUnset, forkedUntitled.TitleState().Source)
}

func TestServerSessionTitle_FallbackModelCallsBoundedAndReported(t *testing.T) {
	t.Parallel()

	t.Run("fallback calls are counted across initial and refinement", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			ctx := t.Context()
			store := newSQLiteServerStore(t)
			sm := NewSessionManager(ctx, config.Sources{}, store, 0, &config.RuntimeConfig{})
			sess, err := sm.CreateSession(ctx, &session.Session{})
			require.NoError(t, err)

			failingPrimary := &scriptedTitleProvider{
				id: modelsdev.NewID("test", "primary-fail"),
				responses: []titleReply{
					{err: errors.New("primary down 1")},
					{err: errors.New("primary down 2")},
				},
			}
			workingFallback := &scriptedTitleProvider{
				id: modelsdev.NewID("test", "fallback-ok"),
				responses: []titleReply{
					{content: "Initial Fallback"},
					{content: "Refined Fallback"},
				},
			}
			attachTestSessionWithTitleGen(t, sm, sess, sessiontitle.New(failingPrimary, workingFallback))

			for _, msg := range []string{"turn 1", "turn 2", "turn 3"} {
				ev, err := sm.RunSession(ctx, sess.ID, "agent", "root", []api.Message{{Content: msg}}, "")
				require.NoError(t, err)
				for range ev {
				}
				synctest.Wait()
			}

			assert.Equal(t, 2, failingPrimary.callCount())
			assert.Equal(t, 2, workingFallback.callCount())

			reloaded, err := store.GetSession(ctx, sess.ID)
			require.NoError(t, err)
			st := reloaded.TitleState()
			assert.Equal(t, "Refined Fallback", st.Title)
			assert.Equal(t, 2, st.AutoAttempts)
			assert.Equal(t, 4, st.AutoModelCalls, "actual model calls must include failed primary plus working fallback")
			assert.True(t, st.Refined)
		})
	})

	t.Run("many failing fallbacks are strictly capped at MaxAutoTitleModelCalls across turns and reload", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			ctx := t.Context()
			dbPath := filepath.Join(t.TempDir(), "sessions.db")
			store1, err := sqlitestore.New(ctx, dbPath)
			require.NoError(t, err)
			sm1 := NewSessionManager(ctx, config.Sources{}, store1, 0, &config.RuntimeConfig{})
			sess, err := sm1.CreateSession(ctx, &session.Session{})
			require.NoError(t, err)

			// 8 failing models exceed MaxAutoTitleModelCalls (6) in a single turn.
			providers := make([]provider.Provider, 8)
			scripted := make([]*scriptedTitleProvider, 8)
			for i := range scripted {
				sp := &scriptedTitleProvider{
					id:        modelsdev.NewID("test", "broken"),
					responses: []titleReply{{err: errors.New("broken")}, {err: errors.New("broken")}},
				}
				scripted[i] = sp
				providers[i] = sp
			}
			attachTestSessionWithTitleGen(t, sm1, sess, sessiontitle.New(providers...))

			ev1, err := sm1.RunSession(ctx, sess.ID, "agent", "root", []api.Message{{Content: "turn 1"}}, "")
			require.NoError(t, err)
			for range ev1 {
			}
			synctest.Wait()

			totalCalls := 0
			for _, sp := range scripted {
				totalCalls += sp.callCount()
			}
			assert.Equal(t, session.MaxAutoTitleModelCalls, totalCalls, "single attempt must stop once MaxAutoTitleModelCalls is hit")
			assert.Zero(t, scripted[6].callCount())
			assert.Zero(t, scripted[7].callCount())
			require.NoError(t, store1.Close())

			// Reopen SQLite: next turn must make zero additional model calls.
			store2, err := sqlitestore.New(ctx, dbPath)
			require.NoError(t, err)
			t.Cleanup(func() { _ = store2.Close() })
			sm2 := NewSessionManager(ctx, config.Sources{}, store2, 0, &config.RuntimeConfig{})

			reloaded, err := store2.GetSession(ctx, sess.ID)
			require.NoError(t, err)
			assert.Equal(t, 1, reloaded.TitleState().AutoAttempts)
			assert.Equal(t, session.MaxAutoTitleModelCalls, reloaded.TitleState().AutoModelCalls)

			fresh := &scriptedTitleProvider{
				id:        modelsdev.NewID("test", "should-not-run"),
				responses: []titleReply{{content: "Never"}},
			}
			attachTestSessionWithTitleGen(t, sm2, reloaded, sessiontitle.New(fresh))

			ev2, err := sm2.RunSession(ctx, sess.ID, "agent", "root", []api.Message{{Content: "turn 2"}}, "")
			require.NoError(t, err)
			for range ev2 {
			}
			synctest.Wait()
			assert.Zero(t, fresh.callCount())
		})
	})
}

func TestServerSessionTitle_FastRequestDoesNotAbortSlowerRefinement(t *testing.T) {
	t.Parallel()

	t.Run("fast HTTP response finishing does not cancel slower valid refinement", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			mgrCtx := t.Context()
			store := newSQLiteServerStore(t)
			sm := NewSessionManager(mgrCtx, config.Sources{}, store, 0, &config.RuntimeConfig{})
			sess, err := sm.CreateSession(mgrCtx, &session.Session{})
			require.NoError(t, err)

			refineStarted := make(chan struct{})
			refineRelease := make(chan struct{})
			tp := &scriptedTitleProvider{
				id: modelsdev.NewID("test", "slow-refine"),
				responses: []titleReply{
					{content: "Initial Fast"},
					{content: "Refined After Fast Response"},
				},
				onCall: func(_ context.Context, call int, _ []chat.Message) {
					if call == 2 {
						close(refineStarted)
						<-refineRelease
					}
				},
			}
			attachTestSessionWithTitleGen(t, sm, sess, sessiontitle.New(tp))

			for _, msg := range []string{"turn 1", "turn 2"} {
				reqCtx, reqCancel := context.WithCancel(mgrCtx)
				ev, err := sm.RunSession(reqCtx, sess.ID, "agent", "root", []api.Message{{Content: msg}}, "")
				require.NoError(t, err)
				for range ev {
				}
				reqCancel()
				synctest.Wait()
			}
			assert.Equal(t, "Initial Fast", sess.TitleSnapshot())

			// Record event-log cursor before turn 3 so we specifically assert
			// delivery of turn 3's post-response refinement.
			var beforeTurn3 *uint64
			if seq, ok := sm.LastEventSeq(sess.ID); ok {
				beforeTurn3 = &seq
			}

			// Turn 3: simulate fast HTTP response whose request context cancels
			// immediately when the SSE stream closes, before refinement finishes.
			reqCtx, reqCancel := context.WithCancel(mgrCtx)
			ev3, err := sm.RunSession(reqCtx, sess.ID, "agent", "root", []api.Message{{Content: "turn 3"}}, "")
			require.NoError(t, err)
			<-refineStarted
			for range ev3 {
			}
			reqCancel()

			// Now allow the slower refinement to complete.
			close(refineRelease)
			synctest.Wait()

			assert.Equal(t, "Refined After Fast Response", sess.TitleSnapshot())
			reloaded, err := store.GetSession(mgrCtx, sess.ID)
			require.NoError(t, err)
			assert.Equal(t, "Refined After Fast Response", reloaded.TitleSnapshot())
			assert.True(t, reloaded.TitleState().Refined)
			assert.Equal(t, 2, reloaded.TitleState().AutoModelCalls)

			// Verify the post-response refinement was published to the
			// session-lifetime event log so remote UIs receive it live/replay.
			subCtx, subCancel := context.WithCancel(mgrCtx)
			var delivered []string
			ok := sm.StreamEvents(subCtx, sess.ID, beforeTurn3, func(_ uint64, ev any) {
				if te, ok := ev.(*runtime.SessionTitleEvent); ok {
					delivered = append(delivered, te.Title)
					subCancel()
				}
			})
			subCancel()
			require.True(t, ok, "post-response refinement must publish to session event log")
			assert.Equal(t, []string{"Refined After Fast Response"}, delivered)
		})
	})

	t.Run("in-turn title delivery is not duplicated to session event log", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			mgrCtx := t.Context()
			store := newSQLiteServerStore(t)
			sm := NewSessionManager(mgrCtx, config.Sources{}, store, 0, &config.RuntimeConfig{})
			sess, err := sm.CreateSession(mgrCtx, &session.Session{})
			require.NoError(t, err)

			// Keep the turn stream open until the title event arrives so
			// delivery deterministically happens in-turn.
			releaseStream := make(chan struct{})
			rt := &blockingStreamFakeRuntime{release: releaseStream}
			tp := &scriptedTitleProvider{
				id:        modelsdev.NewID("test", "fast-in-turn"),
				responses: []titleReply{{content: "Fast In-Turn Title"}},
			}
			sm.runtimeSessions.Store(sess.ID, &activeRuntimes{
				runtime:  rt,
				session:  sess,
				titleGen: sessiontitle.New(tp),
			})

			ev, err := sm.RunSession(mgrCtx, sess.ID, "agent", "root", []api.Message{{Content: "turn 1"}}, "")
			require.NoError(t, err)

			var titles []string
			for event := range ev {
				if te, ok := event.(*runtime.SessionTitleEvent); ok {
					titles = append(titles, te.Title)
					close(releaseStream)
				}
			}
			synctest.Wait()

			assert.Equal(t, []string{"Fast In-Turn Title"}, titles)
			_, hasLog := sm.LastEventSeq(sess.ID)
			assert.False(t, hasLog, "in-turn title must not duplicate onto the session event log")
		})
	})

	t.Run("paused stream receiver across manual PATCH never receives stale auto or replayed title", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			mgrCtx := t.Context()
			store := newSQLiteServerStore(t)
			sm := NewSessionManager(mgrCtx, config.Sources{}, store, 0, &config.RuntimeConfig{})
			sess, err := sm.CreateSession(mgrCtx, &session.Session{})
			require.NoError(t, err)

			tp := &scriptedTitleProvider{
				id:        modelsdev.NewID("test", "instant"),
				responses: []titleReply{{content: "Auto Before Pause"}},
			}
			attachTestSessionWithTitleGen(t, sm, sess, sessiontitle.New(tp))

			// Start turn 1 and DO NOT read from ev1 yet so RunSession blocks
			// trying to send the committed auto-title onto streamChan.
			ev1, err := sm.RunSession(mgrCtx, sess.ID, "agent", "root", []api.Message{{Content: "turn 1"}}, "")
			require.NoError(t, err)
			synctest.Wait()
			assert.Equal(t, "Auto Before Pause", sess.TitleSnapshot())

			// Manual PATCH lands and returns while stream receiver is still paused.
			require.NoError(t, sm.UpdateSessionTitle(mgrCtx, sess.ID, "Manual Wins Paused Stream"))
			synctest.Wait()

			// Now drain ev1: stale auto-title must have been dropped.
			titles1 := collectTitleEvents(ev1)
			assert.Empty(t, titles1, "stale auto title must not be delivered after manual PATCH succeeded")

			// Turn 2: start run with existing title replay while receiver is paused,
			// then PATCH a newer manual title before receiver starts reading.
			ev2, err := sm.RunSession(mgrCtx, sess.ID, "agent", "root", []api.Message{{Content: "turn 2"}}, "")
			require.NoError(t, err)
			synctest.Wait()

			require.NoError(t, sm.UpdateSessionTitle(mgrCtx, sess.ID, "Manual V2 Replay"))
			synctest.Wait()

			titles2 := collectTitleEvents(ev2)
			assert.Equal(t, []string{"Manual V2 Replay"}, titles2, "turn-start replay must deliver latest manual title, not stale captured title")
		})
	})

	t.Run("manual PATCH still supersedes post-request refinement", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			mgrCtx := t.Context()
			store := newSQLiteServerStore(t)
			sm := NewSessionManager(mgrCtx, config.Sources{}, store, 0, &config.RuntimeConfig{})
			sess, err := sm.CreateSession(mgrCtx, &session.Session{})
			require.NoError(t, err)

			refineStarted := make(chan struct{})
			refineRelease := make(chan struct{})
			var refineCanceled atomic.Bool
			tp := &scriptedTitleProvider{
				id: modelsdev.NewID("test", "post-req-cancel"),
				responses: []titleReply{
					{content: "Initial"},
					{content: "Stale Refinement"},
				},
				onCall: func(callCtx context.Context, call int, _ []chat.Message) {
					if call == 2 {
						close(refineStarted)
						<-refineRelease
						refineCanceled.Store(callCtx.Err() != nil)
					}
				},
			}
			attachTestSessionWithTitleGen(t, sm, sess, sessiontitle.New(tp))

			for _, msg := range []string{"turn 1", "turn 2"} {
				reqCtx, reqCancel := context.WithCancel(mgrCtx)
				ev, err := sm.RunSession(reqCtx, sess.ID, "agent", "root", []api.Message{{Content: msg}}, "")
				require.NoError(t, err)
				for range ev {
				}
				reqCancel()
				synctest.Wait()
			}

			reqCtx, reqCancel := context.WithCancel(mgrCtx)
			ev3, err := sm.RunSession(reqCtx, sess.ID, "agent", "root", []api.Message{{Content: "turn 3"}}, "")
			require.NoError(t, err)
			<-refineStarted
			for range ev3 {
			}
			reqCancel()

			// Manual edit after HTTP request finished still cancels and supersedes the refinement.
			require.NoError(t, sm.UpdateSessionTitle(mgrCtx, sess.ID, "Manual After Request"))
			close(refineRelease)
			synctest.Wait()

			assert.True(t, refineCanceled.Load())
			reloaded, err := store.GetSession(mgrCtx, sess.ID)
			require.NoError(t, err)
			assert.Equal(t, "Manual After Request", reloaded.TitleSnapshot())
			assert.Equal(t, session.TitleSourceManual, reloaded.TitleState().Source)
			assert.Equal(t, 2, reloaded.TitleState().AutoModelCalls)
		})
	})

	t.Run("replayed eventlog skips superseded auto-title and delivers manual PATCH", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			mgrCtx := t.Context()
			store := newSQLiteServerStore(t)
			sm := NewSessionManager(mgrCtx, config.Sources{}, store, 0, &config.RuntimeConfig{})
			sess, err := sm.CreateSession(mgrCtx, &session.Session{})
			require.NoError(t, err)

			refineStarted := make(chan struct{})
			refineRelease := make(chan struct{})
			tp := &scriptedTitleProvider{
				id: modelsdev.NewID("test", "replay-superseded"),
				responses: []titleReply{
					{content: "Initial Auto"},
					{content: "Refined Auto"},
				},
				onCall: func(_ context.Context, call int, _ []chat.Message) {
					if call == 2 {
						close(refineStarted)
						<-refineRelease
					}
				},
			}
			attachTestSessionWithTitleGen(t, sm, sess, sessiontitle.New(tp))

			for _, msg := range []string{"turn 1", "turn 2"} {
				ev, err := sm.RunSession(mgrCtx, sess.ID, "agent", "root", []api.Message{{Content: msg}}, "")
				require.NoError(t, err)
				for range ev {
				}
				synctest.Wait()
			}

			// Turn 3 finishes quickly; refinement commits afterward into the session eventLog.
			ev3, err := sm.RunSession(mgrCtx, sess.ID, "agent", "root", []api.Message{{Content: "turn 3"}}, "")
			require.NoError(t, err)
			<-refineStarted
			for range ev3 {
			}
			close(refineRelease)
			synctest.Wait()

			// Now user manually PATCHes the title.
			manualState, err := sm.UpdateSessionTitleWithState(mgrCtx, sess.ID, "Manual PATCH Winner")
			require.NoError(t, err)
			assert.Equal(t, session.TitleSourceManual, manualState.Source)
			assert.Equal(t, int64(3), manualState.Version)

			// Replaying the full eventLog from the beginning must NOT emit the superseded
			// auto-title ("Refined Auto") and must emit the manual title with version/source.
			subCtx, subCancel := context.WithCancel(mgrCtx)
			var replayed []*runtime.SessionTitleEvent
			done := make(chan struct{})
			go func() {
				defer close(done)
				sm.StreamEvents(subCtx, sess.ID, nil, func(_ uint64, ev any) {
					if te, ok := ev.(*runtime.SessionTitleEvent); ok {
						replayed = append(replayed, te)
					}
				})
			}()
			synctest.Wait()
			subCancel()
			<-done

			require.Len(t, replayed, 1, "superseded auto-title must be skipped on eventlog replay")
			assert.Equal(t, "Manual PATCH Winner", replayed[0].Title)
			assert.Equal(t, int64(3), replayed[0].Version)
			assert.Equal(t, session.TitleSourceManual, replayed[0].Source)
		})
	})

	t.Run("http PATCH response and GET /events SSE replay carry version and suppress superseded auto-title", func(t *testing.T) {
		t.Parallel()

		ctx := t.Context()
		store := newSQLiteServerStore(t)
		sm := NewSessionManager(ctx, config.Sources{}, store, 0, &config.RuntimeConfig{})
		sess, err := sm.CreateSession(ctx, &session.Session{})
		require.NoError(t, err)

		// Append an earlier auto-title (v1) to the session's event log and update session state.
		tsStore := store.(session.TitleStateStore)
		claim, ok, err := tsStore.ClaimAutoTitleAttempt(ctx, sess, 1, true, 1)
		require.NoError(t, err)
		require.True(t, ok)
		st1, applied, err := tsStore.CommitAutoTitle(ctx, sess, claim, "Auto V1", true, 1)
		require.NoError(t, err)
		require.True(t, applied)
		sm.appendSessionEvent(sess.ID, runtime.SessionTitleVersioned(sess.ID, st1.Title, st1.Version, st1.Source))

		srv := NewWithManager(sm, "")
		httpSrv := httptest.NewServer(srv.e)
		defer httpSrv.Close()

		// Manual PATCH over HTTP returns version 2 + source=manual.
		body, err := json.Marshal(api.UpdateSessionTitleRequest{Title: "HTTP Manual V2"})
		require.NoError(t, err)
		req, err := http.NewRequestWithContext(ctx, http.MethodPatch, httpSrv.URL+"/api/sessions/"+sess.ID+"/title", bytes.NewReader(body))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		resp, err := httpSrv.Client().Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		require.Equal(t, http.StatusOK, resp.StatusCode)

		var patchResp api.UpdateSessionTitleResponse
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&patchResp))
		assert.Equal(t, "HTTP Manual V2", patchResp.Title)
		assert.Equal(t, int64(2), patchResp.TitleVersion)
		assert.Equal(t, session.TitleSourceManual, patchResp.TitleSource)

		// Close the event log so GET /events replays all buffered events and terminates.
		pe, loaded := sm.eventLogs.Load(sess.ID)
		require.True(t, loaded)
		pe.log.close("done")

		evReq, err := http.NewRequestWithContext(ctx, http.MethodGet, httpSrv.URL+"/api/sessions/"+sess.ID+"/events", http.NoBody)
		require.NoError(t, err)
		evResp, err := httpSrv.Client().Do(evReq)
		require.NoError(t, err)
		defer evResp.Body.Close()
		require.Equal(t, http.StatusOK, evResp.StatusCode)

		var replayed []runtime.SessionTitleEvent
		scanner := bufio.NewScanner(evResp.Body)
		for scanner.Scan() {
			line := scanner.Text()
			payload, ok := strings.CutPrefix(line, "data: ")
			if !ok {
				continue
			}
			var kind struct {
				Type string `json:"type"`
			}
			if err := json.Unmarshal([]byte(payload), &kind); err != nil || kind.Type != "session_title" {
				continue
			}
			var te runtime.SessionTitleEvent
			require.NoError(t, json.Unmarshal([]byte(payload), &te))
			replayed = append(replayed, te)
		}
		require.NoError(t, scanner.Err())

		require.Len(t, replayed, 1, "HTTP /events replay must skip superseded Auto V1 and deliver HTTP Manual V2")
		assert.Equal(t, "HTTP Manual V2", replayed[0].Title)
		assert.Equal(t, int64(2), replayed[0].Version)
		assert.Equal(t, session.TitleSourceManual, replayed[0].Source)
	})

	t.Run("manual PATCH without existing event log creates log and publishes manual title to observers", func(t *testing.T) {
		t.Parallel()

		ctx := t.Context()
		store := newSQLiteServerStore(t)
		sm := NewSessionManager(ctx, config.Sources{}, store, 0, &config.RuntimeConfig{})
		sess, err := sm.CreateSession(ctx, &session.Session{})
		require.NoError(t, err)

		releaseTurn := make(chan struct{})
		rt := &blockingStreamFakeRuntime{release: releaseTurn}
		tp := &scriptedTitleProvider{
			id:        modelsdev.NewID("test", "no-log-patch"),
			responses: []titleReply{{content: "Foreground Auto V1"}},
		}
		sm.runtimeSessions.Store(sess.ID, &activeRuntimes{
			runtime:  rt,
			session:  sess,
			titleGen: sessiontitle.New(tp),
		})

		// Foreground turn delivers auto-title on the turn stream without creating an event log.
		ev, err := sm.RunSession(ctx, sess.ID, "agent", "root", []api.Message{{Content: "turn 1"}}, "")
		require.NoError(t, err)
		var sawForegroundAuto bool
		for item := range ev {
			if te, ok := item.(*runtime.SessionTitleEvent); ok && te.Title == "Foreground Auto V1" {
				sawForegroundAuto = true
				close(releaseTurn)
			}
		}
		require.True(t, sawForegroundAuto, "auto-title must deliver on the foreground stream")
		_, hasLog := sm.eventLogs.Load(sess.ID)
		require.False(t, hasLog, "foreground-only auto-title must not have created an event log yet")

		srv := NewWithManager(sm, "")
		httpSrv := httptest.NewServer(srv.e)
		defer httpSrv.Close()

		// External client PATCHes the title while no event log exists yet.
		body, err := json.Marshal(api.UpdateSessionTitleRequest{Title: "External Manual V2"})
		require.NoError(t, err)
		req, err := http.NewRequestWithContext(ctx, http.MethodPatch, httpSrv.URL+"/api/sessions/"+sess.ID+"/title", bytes.NewReader(body))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		resp, err := httpSrv.Client().Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		require.Equal(t, http.StatusOK, resp.StatusCode)

		// Event log must now exist and deliver the manual title event over GET /events.
		pe, loaded := sm.eventLogs.Load(sess.ID)
		require.True(t, loaded, "manual PATCH must lazily create the session event log")
		pe.log.close("done")

		evReq, err := http.NewRequestWithContext(ctx, http.MethodGet, httpSrv.URL+"/api/sessions/"+sess.ID+"/events", http.NoBody)
		require.NoError(t, err)
		evResp, err := httpSrv.Client().Do(evReq)
		require.NoError(t, err)
		defer evResp.Body.Close()
		require.Equal(t, http.StatusOK, evResp.StatusCode)

		var replayed []runtime.SessionTitleEvent
		scanner := bufio.NewScanner(evResp.Body)
		for scanner.Scan() {
			payload, ok := strings.CutPrefix(scanner.Text(), "data: ")
			if !ok {
				continue
			}
			var kind struct {
				Type string `json:"type"`
			}
			if err := json.Unmarshal([]byte(payload), &kind); err != nil || kind.Type != "session_title" {
				continue
			}
			var te runtime.SessionTitleEvent
			require.NoError(t, json.Unmarshal([]byte(payload), &te))
			replayed = append(replayed, te)
		}
		require.NoError(t, scanner.Err())

		require.Len(t, replayed, 1)
		assert.Equal(t, "External Manual V2", replayed[0].Title)
		assert.Equal(t, int64(2), replayed[0].Version)
		assert.Equal(t, session.TitleSourceManual, replayed[0].Source)
	})

	t.Run("http runAgent delivers current version-zero migrated manual and forked titles", func(t *testing.T) {
		t.Parallel()

		ctx := t.Context()
		store := newSQLiteServerStore(t)
		sm := NewSessionManager(ctx, config.Sources{}, store, 0, &config.RuntimeConfig{})
		srv := NewWithManager(sm, "")
		httpSrv := httptest.NewServer(srv.e)
		defer httpSrv.Close()

		// 1. Migrated manual session at version 0 (legacy nonempty title normalized to manual, version=0).
		migrated := session.New()
		migrated.Title = "Migrated Legacy Title"
		require.NoError(t, store.AddSession(ctx, migrated))
		loadedMigrated, err := store.GetSession(ctx, migrated.ID)
		require.NoError(t, err)
		require.Equal(t, int64(0), loadedMigrated.TitleState().Version)
		require.Equal(t, session.TitleSourceManual, loadedMigrated.TitleState().Source)
		attachTestSessionWithTitleGen(t, sm, loadedMigrated, nil)

		// 2. Forked session inheriting an automatic title at version 0.
		parentAuto := session.New()
		parentAuto.AddMessage(session.UserMessage("parent question"))
		require.NoError(t, store.AddSession(ctx, parentAuto))
		tsStore := store.(session.TitleStateStore)
		claim, ok, err := tsStore.ClaimAutoTitleAttempt(ctx, parentAuto, 1, true, 1)
		require.NoError(t, err)
		require.True(t, ok)
		_, applied, err := tsStore.CommitAutoTitle(ctx, parentAuto, claim, "Forked Auto V0", true, 1)
		require.NoError(t, err)
		require.True(t, applied)
		forkedAuto, err := sm.ForkSession(ctx, parentAuto.ID, 0)
		require.NoError(t, err)
		require.Equal(t, int64(0), forkedAuto.TitleState().Version)
		require.Equal(t, session.TitleSourceAuto, forkedAuto.TitleState().Source)
		attachTestSessionWithTitleGen(t, sm, forkedAuto, nil)

		// 3. Forked session inheriting a manual title at version 0.
		parentManual := session.New(session.WithTitle("Forked Manual V0"))
		parentManual.AddMessage(session.UserMessage("parent question"))
		require.NoError(t, store.AddSession(ctx, parentManual))
		forkedManual, err := sm.ForkSession(ctx, parentManual.ID, 0)
		require.NoError(t, err)
		require.Equal(t, int64(0), forkedManual.TitleState().Version)
		require.Equal(t, session.TitleSourceManual, forkedManual.TitleState().Source)
		attachTestSessionWithTitleGen(t, sm, forkedManual, nil)

		runHTTPAndCollectTitles := func(sessionID string) []runtime.SessionTitleEvent {
			t.Helper()
			reqBody, err := json.Marshal(api.RunAgentRequest{Messages: []api.Message{{Role: chat.MessageRoleUser, Content: "hello"}}})
			require.NoError(t, err)
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, httpSrv.URL+"/api/sessions/"+sessionID+"/agent/agent", bytes.NewReader(reqBody))
			require.NoError(t, err)
			req.Header.Set("Content-Type", "application/json")
			resp, err := httpSrv.Client().Do(req)
			require.NoError(t, err)
			defer resp.Body.Close()
			require.Equal(t, http.StatusOK, resp.StatusCode)

			var got []runtime.SessionTitleEvent
			scanner := bufio.NewScanner(resp.Body)
			for scanner.Scan() {
				payload, ok := strings.CutPrefix(scanner.Text(), "data: ")
				if !ok {
					continue
				}
				var kind struct {
					Type string `json:"type"`
				}
				if err := json.Unmarshal([]byte(payload), &kind); err != nil || kind.Type != "session_title" {
					continue
				}
				var te runtime.SessionTitleEvent
				require.NoError(t, json.Unmarshal([]byte(payload), &te))
				got = append(got, te)
			}
			require.NoError(t, scanner.Err())
			return got
		}

		gotMigrated := runHTTPAndCollectTitles(loadedMigrated.ID)
		require.Len(t, gotMigrated, 1, "HTTP stream must deliver current version-0 migrated manual title")
		assert.Equal(t, "Migrated Legacy Title", gotMigrated[0].Title)
		assert.Equal(t, int64(0), gotMigrated[0].Version)
		assert.Equal(t, session.TitleSourceManual, gotMigrated[0].Source)

		gotForkedAuto := runHTTPAndCollectTitles(forkedAuto.ID)
		require.Len(t, gotForkedAuto, 1, "HTTP stream must deliver current version-0 forked auto title")
		assert.Equal(t, forkedAuto.TitleSnapshot(), gotForkedAuto[0].Title)
		assert.Equal(t, int64(0), gotForkedAuto[0].Version)
		assert.Equal(t, session.TitleSourceAuto, gotForkedAuto[0].Source)

		gotForkedManual := runHTTPAndCollectTitles(forkedManual.ID)
		require.Len(t, gotForkedManual, 1, "HTTP stream must deliver current version-0 forked manual title")
		assert.Equal(t, forkedManual.TitleSnapshot(), gotForkedManual[0].Title)
		assert.Equal(t, int64(0), gotForkedManual[0].Version)
		assert.Equal(t, session.TitleSourceManual, gotForkedManual[0].Source)
	})

	t.Run("concurrent SSE replay and RunSession turn startup is race-free", func(t *testing.T) {
		t.Parallel()

		ctx := t.Context()
		store := newSQLiteServerStore(t)
		sm := NewSessionManager(ctx, config.Sources{}, store, 0, &config.RuntimeConfig{})
		sess, err := sm.CreateSession(ctx, &session.Session{})
		require.NoError(t, err)
		attachTestSessionWithTitleGen(t, sm, sess, nil)

		sm.appendSessionEvent(sess.ID, runtime.SessionTitleVersioned(sess.ID, "Auto V1", 1, session.TitleSourceAuto))
		_, err = sm.UpdateSessionTitleWithState(ctx, sess.ID, "Manual V2")
		require.NoError(t, err)

		var wg sync.WaitGroup
		stop := make(chan struct{})

		// Concurrent replay subscribers repeatedly reading StreamEvents (calls currentSessionTitleState).
		for range 4 {
			wg.Go(func() {
				for {
					select {
					case <-stop:
						return
					default:
					}
					subCtx, cancel := context.WithCancel(ctx)
					sm.StreamEvents(subCtx, sess.ID, nil, func(_ uint64, ev any) {
						if te, ok := ev.(*runtime.SessionTitleEvent); ok && te.Title == "Manual V2" {
							cancel()
						}
					})
					cancel()
				}
			})
		}

		// Concurrently start RunSession turns (writes rt.session under modelSwitch).
		for range 20 {
			ev, runErr := sm.RunSession(ctx, sess.ID, "agent", "root", []api.Message{{Content: "ping"}}, "")
			require.NoError(t, runErr)
			for range ev {
			}
		}

		close(stop)
		wg.Wait()
	})

	t.Run("paused inactive snapshot never misses concurrent first manual PATCH across snapshot and events?since", func(t *testing.T) {
		t.Parallel()

		ctx := t.Context()
		store := newSQLiteServerStore(t)
		sm := NewSessionManager(ctx, config.Sources{}, store, 0, &config.RuntimeConfig{})

		// Inactive session (not attached to runtimeSessions, no event log yet).
		sess := session.New()
		sess.Title = "Old Inactive Title"
		require.NoError(t, store.AddSession(ctx, sess))

		// Pause GetSessionSnapshot right after reading the old title from SQLite,
		// and execute the first manual PATCH on this inactive session during the pause.
		sm.beforeInactiveSnapshotCursor = func() {
			sm.beforeInactiveSnapshotCursor = nil
			st, err := sm.UpdateSessionTitleWithState(ctx, sess.ID, "Concurrent Inactive PATCH")
			require.NoError(t, err)
			assert.Equal(t, int64(1), st.Version)
			assert.Equal(t, session.TitleSourceManual, st.Source)
		}

		snap, err := sm.GetSessionSnapshot(ctx, sess.ID)
		require.NoError(t, err)
		assert.Equal(t, "Old Inactive Title", snap.Title)
		assert.Equal(t, uint64(0), snap.LastEventSeq, "cursor must be captured before store read so concurrent first PATCH lands after LastEventSeq")
		assert.False(t, snap.Streaming, "title-only advance during inactive snapshot must not falsely mark streaming")

		// Tailing /events?since=<snap.LastEventSeq> must deliver the concurrent first PATCH event.
		pe, loaded := sm.eventLogs.Load(sess.ID)
		require.True(t, loaded)
		pe.log.close("done")

		var tailed []*runtime.SessionTitleEvent
		cursor := snap.LastEventSeq
		require.True(t, sm.StreamEvents(ctx, sess.ID, &cursor, func(_ uint64, ev any) {
			if te, ok := ev.(*runtime.SessionTitleEvent); ok {
				tailed = append(tailed, te)
			}
		}))
		require.Len(t, tailed, 1, "snapshot-then-tail client must receive the concurrent first PATCH after LastEventSeq")
		assert.Equal(t, "Concurrent Inactive PATCH", tailed[0].Title)
		assert.Equal(t, int64(1), tailed[0].Version)
		assert.Equal(t, session.TitleSourceManual, tailed[0].Source)

		// A fresh snapshot after PATCH returns the new title with the post-PATCH cursor.
		snapAfter, err := sm.GetSessionSnapshot(ctx, sess.ID)
		require.NoError(t, err)
		assert.Equal(t, "Concurrent Inactive PATCH", snapAfter.Title)
		assert.Equal(t, int64(1), snapAfter.TitleVersion)
		assert.Equal(t, session.TitleSourceManual, snapAfter.TitleSource)
		assert.False(t, snapAfter.Streaming)
	})

	t.Run("paused inactive snapshot marks streaming when non-title event advances log", func(t *testing.T) {
		t.Parallel()

		ctx := t.Context()
		store := newSQLiteServerStore(t)
		sm := NewSessionManager(ctx, config.Sources{}, store, 0, &config.RuntimeConfig{})

		sess := session.New()
		require.NoError(t, store.AddSession(ctx, sess))

		sm.beforeInactiveSnapshotCursor = func() {
			sm.beforeInactiveSnapshotCursor = nil
			_, err := sm.UpdateSessionTitleWithState(ctx, sess.ID, "Title Alongside NonTitle")
			require.NoError(t, err)
			sm.appendSessionEvent(sess.ID, runtime.Warning("background warning", "root"))
		}

		snap, err := sm.GetSessionSnapshot(ctx, sess.ID)
		require.NoError(t, err)
		assert.Equal(t, uint64(0), snap.LastEventSeq)
		assert.True(t, snap.Streaming, "non-title event advancing log during inactive snapshot must mark streaming")
	})

	t.Run("remote background subscription succeeds when inactive snapshot overlaps title PATCH", func(t *testing.T) {
		t.Parallel()

		ctx := t.Context()
		store := newSQLiteServerStore(t)
		sm := NewSessionManager(ctx, config.Sources{}, store, 0, &config.RuntimeConfig{})

		sess := session.New()
		sess.Title = "Old Inactive Title"
		require.NoError(t, store.AddSession(ctx, sess))

		sm.beforeInactiveSnapshotCursor = func() {
			sm.beforeInactiveSnapshotCursor = nil
			_, err := sm.UpdateSessionTitleWithState(ctx, sess.ID, "Remote Concurrent PATCH")
			require.NoError(t, err)
		}

		srv := httptest.NewServer(NewWithManager(sm, "").e)
		t.Cleanup(srv.Close)

		client, err := remote.NewClient(srv.URL)
		require.NoError(t, err)
		rt, err := remote.NewRuntime(client)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, rt.Close()) })

		bgEvents := make(chan runtime.Event, 8)
		rt.OnBackgroundEvent(func(ev runtime.Event) {
			bgEvents <- ev
		})

		// RunStream initializes background events via GET /snapshot on the inactive
		// session before attempting the turn request.
		for range rt.RunStream(ctx, &session.Session{ID: sess.ID}) {
		}

		select {
		case ev := <-bgEvents:
			te, ok := ev.(*runtime.SessionTitleEvent)
			require.True(t, ok, "expected SessionTitleEvent on background subscription, got %T (%+v)", ev, ev)
			assert.Equal(t, "Remote Concurrent PATCH", te.Title)
			assert.Equal(t, int64(1), te.Version)
			assert.Equal(t, session.TitleSourceManual, te.Source)
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for concurrent title PATCH on remote background events")
		}
	})

	t.Run("inactive snapshot on InMemorySessionStore clones session without racing concurrent writes", func(t *testing.T) {
		t.Parallel()

		ctx := t.Context()
		store := session.NewInMemorySessionStore()
		sm := NewSessionManager(ctx, config.Sources{}, store, 0, &config.RuntimeConfig{})

		sess := session.New(session.WithSafetyPolicy(session.SafetyPolicyStrict))
		require.NoError(t, store.AddSession(ctx, sess))

		stop := make(chan struct{})
		var wg sync.WaitGroup

		// Concurrent readers taking inactive snapshots.
		for range 4 {
			wg.Go(func() {
				for {
					select {
					case <-stop:
						return
					default:
					}
					snap, err := sm.GetSessionSnapshot(ctx, sess.ID)
					if err != nil {
						t.Errorf("GetSessionSnapshot: %v", err)
						return
					}
					assert.Equal(t, snap.SafetyPolicy == session.SafetyPolicyAutonomous, snap.ToolsApproved)
				}
			})
		}

		// Concurrent inactive writers mutating SafetyPolicy/ToolsApproved, Permissions, and Title.
		for i := range 50 {
			policy := session.SafetyPolicyAutonomous
			if i%2 == 1 {
				policy = session.SafetyPolicyStrict
			}
			require.NoError(t, sm.SetSessionSafetyPolicy(ctx, sess.ID, policy))
			require.NoError(t, sm.UpdateSessionPermissions(ctx, sess.ID, &session.PermissionsConfig{
				Allow: []string{"read_file"},
			}))
			_, err := sm.UpdateSessionTitleWithState(ctx, sess.ID, "Concurrent Title")
			require.NoError(t, err)
		}

		close(stop)
		wg.Wait()
	})
}

type blockingStreamFakeRuntime struct {
	fakeRuntime

	release <-chan struct{}
}

func (f *blockingStreamFakeRuntime) RunStream(ctx context.Context, _ *session.Session) <-chan runtime.Event {
	ch := make(chan runtime.Event)
	go func() {
		defer close(ch)
		select {
		case <-f.release:
		case <-ctx.Done():
		}
	}()
	return ch
}
