package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"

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

	t.Run("detached inactive snapshot overlapping title PATCH keeps retained cursor and stays non-streaming", func(t *testing.T) {
		t.Parallel()

		ctx := t.Context()
		store := newSQLiteServerStore(t)
		sm := NewSessionManager(ctx, config.Sources{}, store, 0, &config.RuntimeConfig{})

		sess := session.New()
		sess.Title = "Old Detached Title"
		require.NoError(t, store.AddSession(ctx, sess))

		retainedSeq := detachSessionAtSeq(t, sm, sess, 2)

		sm.beforeInactiveSnapshotCursor = func() {
			sm.beforeInactiveSnapshotCursor = nil
			st, err := sm.UpdateSessionTitleWithState(ctx, sess.ID, "Concurrent Detached PATCH")
			require.NoError(t, err)
			assert.Equal(t, int64(1), st.Version)
			assert.Equal(t, session.TitleSourceManual, st.Source)
		}

		snap, err := sm.GetSessionSnapshot(ctx, sess.ID)
		require.NoError(t, err)
		assert.Equal(t, "Old Detached Title", snap.Title)
		assert.Equal(t, retainedSeq, snap.LastEventSeq, "inactive snapshot after detach must preserve retained cursor")
		assert.False(t, snap.Streaming, "title-only PATCH recreating a detached log must not falsely mark streaming")

		// Tailing /events?since=<snap.LastEventSeq> must deliver the concurrent PATCH without a gap.
		pe, loaded := sm.eventLogs.Load(sess.ID)
		require.True(t, loaded)
		pe.log.close("done")

		var sawGap bool
		var tailed []seqEvent
		cursor := snap.LastEventSeq
		require.True(t, sm.StreamEvents(ctx, sess.ID, &cursor, func(seq uint64, ev any) {
			if _, isGap := ev.(gapEvent); isGap {
				sawGap = true
			}
			if _, isTitle := ev.(*runtime.SessionTitleEvent); isTitle {
				tailed = append(tailed, seqEvent{seq: seq, event: ev})
			}
		}))
		assert.False(t, sawGap, "tailing from retained cursor after detached PATCH must not emit a gap")
		require.Len(t, tailed, 1)
		assert.Equal(t, retainedSeq+1, tailed[0].seq)
		te := tailed[0].event.(*runtime.SessionTitleEvent)
		assert.Equal(t, "Concurrent Detached PATCH", te.Title)
		assert.Equal(t, int64(1), te.Version)
		assert.Equal(t, session.TitleSourceManual, te.Source)

		snapAfter, err := sm.GetSessionSnapshot(ctx, sess.ID)
		require.NoError(t, err)
		assert.Equal(t, "Concurrent Detached PATCH", snapAfter.Title)
		assert.Equal(t, int64(1), snapAfter.TitleVersion)
		assert.Equal(t, session.TitleSourceManual, snapAfter.TitleSource)
		assert.False(t, snapAfter.Streaming)
	})

	t.Run("detached idle snapshot with no concurrent writes stays non-streaming and replays later PATCH without gap", func(t *testing.T) {
		t.Parallel()

		ctx := t.Context()
		store := newSQLiteServerStore(t)
		sm := NewSessionManager(ctx, config.Sources{}, store, 0, &config.RuntimeConfig{})

		sess := session.New()
		sess.Title = "Detached Idle Title"
		require.NoError(t, store.AddSession(ctx, sess))

		retainedSeq := detachSessionAtSeq(t, sm, sess, 2)

		snap, err := sm.GetSessionSnapshot(ctx, sess.ID)
		require.NoError(t, err)
		assert.Equal(t, "Detached Idle Title", snap.Title)
		assert.Equal(t, retainedSeq, snap.LastEventSeq)
		assert.False(t, snap.Streaming, "idle detached session without a live log must not report streaming")

		// A later inactive PATCH recreates the log at retainedSeq; tailing from
		// snap.LastEventSeq must deliver it without a gap.
		_, err = sm.UpdateSessionTitleWithState(ctx, sess.ID, "Later Detached PATCH")
		require.NoError(t, err)

		pe, loaded := sm.eventLogs.Load(sess.ID)
		require.True(t, loaded)
		pe.log.close("done")

		var sawGap bool
		var tailed []*runtime.SessionTitleEvent
		cursor := snap.LastEventSeq
		require.True(t, sm.StreamEvents(ctx, sess.ID, &cursor, func(_ uint64, ev any) {
			if _, isGap := ev.(gapEvent); isGap {
				sawGap = true
			}
			if te, ok := ev.(*runtime.SessionTitleEvent); ok {
				tailed = append(tailed, te)
			}
		}))
		assert.False(t, sawGap)
		require.Len(t, tailed, 1)
		assert.Equal(t, "Later Detached PATCH", tailed[0].Title)
	})

	t.Run("remote background subscription succeeds when detached inactive snapshot overlaps title PATCH", func(t *testing.T) {
		t.Parallel()

		ctx := t.Context()
		store := newSQLiteServerStore(t)
		sm := NewSessionManager(ctx, config.Sources{}, store, 0, &config.RuntimeConfig{})

		sess := session.New()
		sess.Title = "Old Detached Remote Title"
		require.NoError(t, store.AddSession(ctx, sess))

		detachSessionAtSeq(t, sm, sess, 3)

		sm.beforeInactiveSnapshotCursor = func() {
			sm.beforeInactiveSnapshotCursor = nil
			_, err := sm.UpdateSessionTitleWithState(ctx, sess.ID, "Remote Detached PATCH")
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

		for range rt.RunStream(ctx, &session.Session{ID: sess.ID}) {
		}

		select {
		case ev := <-bgEvents:
			te, ok := ev.(*runtime.SessionTitleEvent)
			require.True(t, ok, "expected SessionTitleEvent on background subscription without streaming/gap warning, got %T (%+v)", ev, ev)
			assert.Equal(t, "Remote Detached PATCH", te.Title)
			assert.Equal(t, int64(1), te.Version)
			assert.Equal(t, session.TitleSourceManual, te.Source)
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for detached concurrent title PATCH on remote background events")
		}
	})

	t.Run("detached inactive snapshot overlapping multiple title PATCHes replays latest without gap", func(t *testing.T) {
		t.Parallel()

		ctx := t.Context()
		store := newSQLiteServerStore(t)
		sm := NewSessionManager(ctx, config.Sources{}, store, 0, &config.RuntimeConfig{})

		sess := session.New()
		sess.Title = "Initial Detached"
		require.NoError(t, store.AddSession(ctx, sess))

		retainedSeq := detachSessionAtSeq(t, sm, sess, 2)

		sm.beforeInactiveSnapshotCursor = func() {
			sm.beforeInactiveSnapshotCursor = nil
			_, err := sm.UpdateSessionTitleWithState(ctx, sess.ID, "First Detached PATCH")
			require.NoError(t, err)
			_, err = sm.UpdateSessionTitleWithState(ctx, sess.ID, "Second Detached PATCH")
			require.NoError(t, err)
		}

		snap, err := sm.GetSessionSnapshot(ctx, sess.ID)
		require.NoError(t, err)
		assert.Equal(t, retainedSeq, snap.LastEventSeq)
		assert.False(t, snap.Streaming)

		pe, loaded := sm.eventLogs.Load(sess.ID)
		require.True(t, loaded)
		pe.log.close("done")

		var sawGap bool
		var tailed []seqEvent
		cursor := snap.LastEventSeq
		require.True(t, sm.StreamEvents(ctx, sess.ID, &cursor, func(seq uint64, ev any) {
			if _, isGap := ev.(gapEvent); isGap {
				sawGap = true
			}
			if _, isTitle := ev.(*runtime.SessionTitleEvent); isTitle {
				tailed = append(tailed, seqEvent{seq: seq, event: ev})
			}
		}))
		assert.False(t, sawGap)
		require.Len(t, tailed, 1, "superseded first PATCH must be filtered, leaving only the latest title")
		assert.Equal(t, retainedSeq+2, tailed[0].seq)
		te := tailed[0].event.(*runtime.SessionTitleEvent)
		assert.Equal(t, "Second Detached PATCH", te.Title)
		assert.Equal(t, int64(2), te.Version)
	})

	t.Run("detached inactive snapshot boundary cases mark streaming when non-title or unverified advances occur", func(t *testing.T) {
		t.Parallel()

		t.Run("non-title event alongside title PATCH", func(t *testing.T) {
			t.Parallel()

			ctx := t.Context()
			store := newSQLiteServerStore(t)
			sm := NewSessionManager(ctx, config.Sources{}, store, 0, &config.RuntimeConfig{})

			sess := session.New()
			require.NoError(t, store.AddSession(ctx, sess))
			retainedSeq := detachSessionAtSeq(t, sm, sess, 2)

			sm.beforeInactiveSnapshotCursor = func() {
				sm.beforeInactiveSnapshotCursor = nil
				_, err := sm.UpdateSessionTitleWithState(ctx, sess.ID, "Detached Title Plus NonTitle")
				require.NoError(t, err)
				sm.appendSessionEvent(sess.ID, runtime.Warning("background warning", "root"))
			}

			snap, err := sm.GetSessionSnapshot(ctx, sess.ID)
			require.NoError(t, err)
			assert.Equal(t, retainedSeq, snap.LastEventSeq)
			assert.True(t, snap.Streaming)
		})

		t.Run("reattach event and second detach advances retained sequence", func(t *testing.T) {
			t.Parallel()

			ctx := t.Context()
			store := newSQLiteServerStore(t)
			sm := NewSessionManager(ctx, config.Sources{}, store, 0, &config.RuntimeConfig{})

			sess := session.New()
			require.NoError(t, store.AddSession(ctx, sess))
			retainedSeq := detachSessionAtSeq(t, sm, sess, 2)

			sm.beforeInactiveSnapshotCursor = func() {
				sm.beforeInactiveSnapshotCursor = nil
				// Reattach, emit an event (advancing to retainedSeq+1), then detach again.
				att := sm.AttachRuntime(ctx, sess.ID, &fakeRuntime{}, sess)
				sm.RegisterEventSource(sess.ID, func(srcCtx context.Context, send func(any)) {
					send("mid-snapshot-event")
					<-srcCtx.Done()
				})
				require.Eventually(t, func() bool {
					seq, ok := sm.LastEventSeq(sess.ID)
					return ok && seq == retainedSeq+1
				}, time.Second, time.Millisecond)
				att.Detach()
			}

			snap, err := sm.GetSessionSnapshot(ctx, sess.ID)
			require.NoError(t, err)
			assert.Equal(t, retainedSeq, snap.LastEventSeq)
			assert.True(t, snap.Streaming, "uninspectable detached sequence advance must mark streaming")
		})

		t.Run("concurrent session deletion clears retained cursor and marks streaming", func(t *testing.T) {
			t.Parallel()

			ctx := t.Context()
			store := newSQLiteServerStore(t)
			sm := NewSessionManager(ctx, config.Sources{}, store, 0, &config.RuntimeConfig{})

			sess := session.New()
			require.NoError(t, store.AddSession(ctx, sess))
			retainedSeq := detachSessionAtSeq(t, sm, sess, 2)

			sm.beforeInactiveSnapshotCursor = func() {
				sm.beforeInactiveSnapshotCursor = nil
				require.NoError(t, sm.DeleteSession(ctx, sess.ID))
			}

			snap, err := sm.GetSessionSnapshot(ctx, sess.ID)
			require.NoError(t, err)
			assert.Equal(t, retainedSeq, snap.LastEventSeq)
			assert.True(t, snap.Streaming)

			seq, ok := sm.LastEventSeq(sess.ID)
			assert.False(t, ok)
			assert.Equal(t, uint64(0), seq, "deleted session must drop retained cursor")
		})

		t.Run("ring buffer eviction during detached snapshot marks streaming", func(t *testing.T) {
			t.Parallel()

			ctx := t.Context()
			store := session.NewInMemorySessionStore()
			sm := NewSessionManager(ctx, config.Sources{}, store, 0, &config.RuntimeConfig{})

			sess := session.New()
			require.NoError(t, store.AddSession(ctx, sess))
			retainedSeq := detachSessionAtSeq(t, sm, sess, 2)

			sm.beforeInactiveSnapshotCursor = func() {
				sm.beforeInactiveSnapshotCursor = nil
				for i := range defaultEventLogCapacity + 1 {
					sm.appendSessionEvent(sess.ID, runtime.SessionTitleVersioned(sess.ID, "Title", int64(i+1), session.TitleSourceManual))
				}
			}

			snap, err := sm.GetSessionSnapshot(ctx, sess.ID)
			require.NoError(t, err)
			assert.Equal(t, retainedSeq, snap.LastEventSeq)
			assert.True(t, snap.Streaming, "evicted title events past ring capacity must still mark streaming")
		})
	})
}

func detachSessionAtSeq(t *testing.T, sm *SessionManager, sess *session.Session, count int) uint64 {
	t.Helper()

	ctx := t.Context()
	att := sm.AttachRuntime(ctx, sess.ID, &fakeRuntime{}, sess)
	sm.RegisterEventSource(sess.ID, func(srcCtx context.Context, send func(any)) {
		for i := range count {
			send(map[string]int{"event": i + 1})
		}
		<-srcCtx.Done()
	})
	require.Eventually(t, func() bool {
		seq, ok := sm.LastEventSeq(sess.ID)
		return ok && seq == uint64(count)
	}, time.Second, time.Millisecond)

	att.Detach()
	require.False(t, sm.HasEventSource(sess.ID))

	retained, hasLog := sm.LastEventSeq(sess.ID)
	require.False(t, hasLog, "detached session must not report a live event log")
	require.Equal(t, uint64(count), retained, "detached session must retain its last sequence")
	return retained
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

type startedStreamFakeRuntime struct {
	fakeRuntime

	beforeStart <-chan struct{}
	release     <-chan struct{}
}

func (f *startedStreamFakeRuntime) RunStream(ctx context.Context, sess *session.Session) <-chan runtime.Event {
	ch := make(chan runtime.Event)
	go func() {
		defer close(ch)
		if f.beforeStart != nil {
			select {
			case <-f.beforeStart:
			case <-ctx.Done():
				return
			}
		}
		select {
		case ch <- runtime.StreamStarted(sess.ID, "root"):
		case <-ctx.Done():
			return
		}
		if f.release != nil {
			select {
			case <-f.release:
			case <-ctx.Done():
				return
			}
		}
		select {
		case ch <- runtime.StreamStopped(sess.ID, "root", runtime.TurnEndReasonNormal):
		case <-ctx.Done():
		}
	}()
	return ch
}

func TestSessionManager_CancelledRunPersistsUndeliveredAutoTitleToEventLog(t *testing.T) {
	t.Parallel()

	t.Run("dequeued_but_unsent_auto_title_flushed_on_cancel", func(t *testing.T) {
		t.Parallel()

		ctx := t.Context()
		store := newSQLiteServerStore(t)
		sm := NewSessionManager(ctx, config.Sources{}, store, 0, &config.RuntimeConfig{})

		sess := session.New()
		require.NoError(t, store.AddSession(ctx, sess))

		releaseStream := make(chan struct{})
		defer close(releaseStream)

		tp := &scriptedTitleProvider{
			id:        modelsdev.NewID("openai", "gpt-4o-mini"),
			responses: []titleReply{{content: "Committed Before Cancel"}},
		}
		gen := sessiontitle.New(tp)

		rt := &blockingStreamFakeRuntime{release: releaseStream}
		sm.runtimeSessions.Store(sess.ID, &activeRuntimes{
			runtime:  rt,
			session:  sess,
			titleGen: gen,
		})

		runCtx, cancelRun := context.WithCancel(ctx)
		streamChan, err := sm.RunSession(runCtx, sess.ID, "agent.yaml", "root", []api.Message{{Content: "Hello"}}, "")
		require.NoError(t, err)

		// Wait until the auto-title commits to the session while never reading
		// streamChan so the title is queued or dequeued-but-blocked on send.
		require.Eventually(t, func() bool {
			return sess.TitleState().Title == "Committed Before Cancel"
		}, 3*time.Second, 5*time.Millisecond)

		// Cancel the turn stream before consuming streamChan.
		cancelRun()
		var inTurnTitles []*runtime.SessionTitleEvent
		for ev := range streamChan {
			if te, ok := ev.(*runtime.SessionTitleEvent); ok {
				inTurnTitles = append(inTurnTitles, te)
			}
		}
		require.Empty(t, inTurnTitles, "cancelled unconsumed turn stream must not deliver the title in-turn")

		var replayed []*runtime.SessionTitleEvent
		require.Eventually(t, func() bool {
			replayed = nil
			streamCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			ok := sm.StreamEvents(streamCtx, sess.ID, nil, func(_ uint64, ev any) {
				if te, isTitle := ev.(*runtime.SessionTitleEvent); isTitle {
					replayed = append(replayed, te)
				}
				cancel()
			})
			return ok && len(replayed) > 0
		}, 3*time.Second, 5*time.Millisecond)

		require.Len(t, replayed, 1, "undelivered auto-title must be persisted once to the lifetime event log")
		assert.Equal(t, "Committed Before Cancel", replayed[0].Title)
		assert.Equal(t, int64(1), replayed[0].Version)
		assert.Equal(t, session.TitleSourceAuto, replayed[0].Source)
	})

	t.Run("queued_in_channel_refined_title_flushed_when_cancelled_during_initial_title_reemit", func(t *testing.T) {
		t.Parallel()

		ctx := t.Context()
		store := newSQLiteServerStore(t)
		sm := NewSessionManager(ctx, config.Sources{}, store, 0, &config.RuntimeConfig{})

		sess := session.New()
		sess.AddMessage(session.UserMessage("Turn 1"))
		sess.AddMessage(session.UserMessage("Turn 2"))
		require.NoError(t, store.AddSession(ctx, sess))

		// Seed an initial auto title v1 so turn 3 triggers refinement while
		// RunSession blocks re-emitting the existing v1 title before entering the select loop.
		claim, claimed, err := store.(session.TitleStateStore).ClaimAutoTitleAttempt(ctx, sess, 1, true, 1)
		require.NoError(t, err)
		require.True(t, claimed)
		_, applied, err := store.(session.TitleStateStore).CommitAutoTitle(ctx, sess, claim, "Initial Auto V1", true, 1)
		require.NoError(t, err)
		require.True(t, applied)

		tp := &scriptedTitleProvider{
			id:        modelsdev.NewID("openai", "gpt-4o-mini"),
			responses: []titleReply{{content: "Refined Auto V2"}},
		}
		gen := sessiontitle.New(tp)

		sm.runtimeSessions.Store(sess.ID, &activeRuntimes{
			runtime:  &fakeRuntime{},
			session:  sess,
			titleGen: gen,
		})

		runCtx, cancelRun := context.WithCancel(ctx)
		streamChan, err := sm.RunSession(runCtx, sess.ID, "agent.yaml", "root", []api.Message{{Content: "Turn 3 triggers refinement"}}, "")
		require.NoError(t, err)

		// Because streamChan is unread, RunSession stays blocked sending the
		// existing v1 title while runAutoTitle commits and queues v2 into titleDelivery.ch.
		require.Eventually(t, func() bool {
			st := sess.TitleState()
			return st.Title == "Refined Auto V2" && st.Version == 2
		}, 3*time.Second, 5*time.Millisecond)

		cancelRun()
		for range streamChan {
		}

		var replayed []*runtime.SessionTitleEvent
		require.Eventually(t, func() bool {
			replayed = nil
			streamCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			ok := sm.StreamEvents(streamCtx, sess.ID, nil, func(_ uint64, ev any) {
				if te, isTitle := ev.(*runtime.SessionTitleEvent); isTitle {
					replayed = append(replayed, te)
				}
				cancel()
			})
			return ok && len(replayed) > 0
		}, 3*time.Second, 5*time.Millisecond)

		require.Len(t, replayed, 1, "queued refined auto-title must be persisted once to the lifetime event log")
		assert.Equal(t, "Refined Auto V2", replayed[0].Title)
		assert.Equal(t, int64(2), replayed[0].Version)
		assert.Equal(t, session.TitleSourceAuto, replayed[0].Source)
	})

	t.Run("queued_auto_title_superseded_by_manual_patch_not_logged_on_cancel", func(t *testing.T) {
		t.Parallel()

		ctx := t.Context()
		store := newSQLiteServerStore(t)
		sm := NewSessionManager(ctx, config.Sources{}, store, 0, &config.RuntimeConfig{})

		sess := session.New()
		require.NoError(t, store.AddSession(ctx, sess))

		releaseStream := make(chan struct{})
		defer close(releaseStream)

		tp := &scriptedTitleProvider{
			id:        modelsdev.NewID("openai", "gpt-4o-mini"),
			responses: []titleReply{{content: "Auto Before Manual"}},
		}
		gen := sessiontitle.New(tp)

		sm.runtimeSessions.Store(sess.ID, &activeRuntimes{
			runtime:  &blockingStreamFakeRuntime{release: releaseStream},
			session:  sess,
			titleGen: gen,
		})

		runCtx, cancelRun := context.WithCancel(ctx)
		streamChan, err := sm.RunSession(runCtx, sess.ID, "agent.yaml", "root", []api.Message{{Content: "Hello"}}, "")
		require.NoError(t, err)

		// Wait for auto-title v1 to commit while streamChan is unread.
		require.Eventually(t, func() bool {
			return sess.TitleState().Title == "Auto Before Manual"
		}, 3*time.Second, 5*time.Millisecond)

		// Manual PATCH supersedes auto v1 before cancellation.
		manualState, err := sm.UpdateSessionTitleWithState(ctx, sess.ID, "Manual Wins Over Cancel")
		require.NoError(t, err)
		assert.Equal(t, int64(2), manualState.Version)

		cancelRun()
		for range streamChan {
		}

		// Replay event log: only the manual title should be present, never the superseded auto title.
		seq, ok := sm.LastEventSeq(sess.ID)
		require.True(t, ok)
		require.Equal(t, uint64(1), seq, "superseded undelivered auto-title must not be appended to event log")

		var replayed []*runtime.SessionTitleEvent
		streamCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		sm.StreamEvents(streamCtx, sess.ID, nil, func(s uint64, ev any) {
			if te, isTitle := ev.(*runtime.SessionTitleEvent); isTitle {
				replayed = append(replayed, te)
			}
			if s >= seq {
				cancel()
			}
		})
		require.Len(t, replayed, 1)
		assert.Equal(t, "Manual Wins Over Cancel", replayed[0].Title)
		assert.Equal(t, session.TitleSourceManual, replayed[0].Source)
	})
}

func TestSessionManager_EmitsTitleCompletionAfterStreamStart(t *testing.T) {
	t.Parallel()

	t.Run("initial_failure_before_stream_started_emits_clear_after_stream_started", func(t *testing.T) {
		t.Parallel()

		ctx := t.Context()
		store := newSQLiteServerStore(t)
		sm := NewSessionManager(ctx, config.Sources{}, store, 0, &config.RuntimeConfig{})

		sess := session.New()
		require.NoError(t, store.AddSession(ctx, sess))

		beforeStart := make(chan struct{})
		attempted := make(chan struct{})
		tp := &scriptedTitleProvider{
			id:        modelsdev.NewID("openai", "gpt-4o-mini"),
			responses: []titleReply{{err: errors.New("provider failure")}},
			onCall: func(context.Context, int, []chat.Message) {
				close(attempted)
			},
		}
		gen := sessiontitle.New(tp)

		sm.runtimeSessions.Store(sess.ID, &activeRuntimes{
			runtime:  &startedStreamFakeRuntime{beforeStart: beforeStart},
			session:  sess,
			titleGen: gen,
		})

		streamChan, err := sm.RunSession(ctx, sess.ID, "agent.yaml", "root", []api.Message{{Content: "Hello"}}, "")
		require.NoError(t, err)

		// Wait for the initial title attempt to finish failing BEFORE StreamStartedEvent is emitted.
		<-attempted
		require.Eventually(t, func() bool {
			rt, ok := sm.runtimeSessions.Load(sess.ID)
			return ok && !rt.isTitleJobRunning()
		}, 3*time.Second, 5*time.Millisecond)
		close(beforeStart)

		var events []runtime.Event
		for ev := range streamChan {
			events = append(events, ev)
		}

		startedIdx := -1
		clearIdx := -1
		for i, ev := range events {
			switch e := ev.(type) {
			case *runtime.StreamStartedEvent:
				if startedIdx == -1 {
					startedIdx = i
				}
			case *runtime.SessionTitleEvent:
				if e.Title == "" {
					clearIdx = i
				}
			}
		}
		require.NotEqual(t, -1, startedIdx, "expected StreamStartedEvent")
		require.NotEqual(t, -1, clearIdx, "expected empty SessionTitleEvent completion after initial failure")
		assert.Greater(t, clearIdx, startedIdx, "empty SessionTitleEvent must be emitted AFTER StreamStartedEvent")
	})

	t.Run("exhausted_auto_title_budget_emits_clear_after_stream_started", func(t *testing.T) {
		t.Parallel()

		ctx := t.Context()
		store := newSQLiteServerStore(t)
		sm := NewSessionManager(ctx, config.Sources{}, store, 0, &config.RuntimeConfig{})

		sess := session.New()
		require.NoError(t, store.AddSession(ctx, sess))

		// Exhaust all automatic title attempts so RunSession cannot start a new auto job.
		for range session.MaxAutoTitleAttempts {
			claim, claimed, err := store.(session.TitleStateStore).ClaimAutoTitleAttempt(ctx, sess, 1, true, 1)
			require.NoError(t, err)
			require.True(t, claimed)
			require.NoError(t, store.(session.TitleStateStore).SettleAutoTitleAttempt(ctx, sess, claim, 1))
		}
		require.Empty(t, sess.TitleState().Title)

		tp := &scriptedTitleProvider{
			id:        modelsdev.NewID("openai", "gpt-4o-mini"),
			responses: []titleReply{{content: "Should Not Be Called"}},
		}
		gen := sessiontitle.New(tp)

		sm.runtimeSessions.Store(sess.ID, &activeRuntimes{
			runtime:  &startedStreamFakeRuntime{},
			session:  sess,
			titleGen: gen,
		})

		streamChan, err := sm.RunSession(ctx, sess.ID, "agent.yaml", "root", []api.Message{{Content: "Turn after exhaustion"}}, "")
		require.NoError(t, err)

		var events []runtime.Event
		for ev := range streamChan {
			events = append(events, ev)
		}

		assert.Equal(t, 0, tp.callCount(), "exhausted budget must not invoke title provider")
		startedIdx := -1
		clearIdx := -1
		for i, ev := range events {
			switch e := ev.(type) {
			case *runtime.StreamStartedEvent:
				if startedIdx == -1 {
					startedIdx = i
				}
			case *runtime.SessionTitleEvent:
				if e.Title == "" {
					clearIdx = i
				}
			}
		}
		require.NotEqual(t, -1, startedIdx, "expected StreamStartedEvent")
		require.NotEqual(t, -1, clearIdx, "expected empty SessionTitleEvent when auto-title budget is exhausted")
		assert.Greater(t, clearIdx, startedIdx, "empty SessionTitleEvent must be emitted AFTER StreamStartedEvent")
	})

	t.Run("initial_failure_after_stream_closes_logs_clear_to_event_log", func(t *testing.T) {
		t.Parallel()

		ctx := t.Context()
		store := newSQLiteServerStore(t)
		sm := NewSessionManager(ctx, config.Sources{}, store, 0, &config.RuntimeConfig{})

		sess := session.New()
		require.NoError(t, store.AddSession(ctx, sess))

		releaseTitle := make(chan struct{})
		tp := &scriptedTitleProvider{
			id:        modelsdev.NewID("openai", "gpt-4o-mini"),
			responses: []titleReply{{err: errors.New("late failure")}},
			onCall: func(context.Context, int, []chat.Message) {
				<-releaseTitle
			},
		}
		gen := sessiontitle.New(tp)

		sm.runtimeSessions.Store(sess.ID, &activeRuntimes{
			runtime:  &startedStreamFakeRuntime{},
			session:  sess,
			titleGen: gen,
		})

		streamChan, err := sm.RunSession(ctx, sess.ID, "agent.yaml", "root", []api.Message{{Content: "Hello"}}, "")
		require.NoError(t, err)
		for range streamChan {
		}

		// Now let the initial auto-title fail after the turn stream already closed.
		close(releaseTitle)

		var replayed []*runtime.SessionTitleEvent
		require.Eventually(t, func() bool {
			replayed = nil
			streamCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			ok := sm.StreamEvents(streamCtx, sess.ID, nil, func(_ uint64, ev any) {
				if te, isTitle := ev.(*runtime.SessionTitleEvent); isTitle {
					replayed = append(replayed, te)
				}
				cancel()
			})
			return ok && len(replayed) > 0
		}, 3*time.Second, 5*time.Millisecond)

		require.Len(t, replayed, 1)
		assert.Empty(t, replayed[0].Title, "late initial failure must log an empty SessionTitleEvent to clear remote indicator")
	})
}

type coalesceScriptFakeRuntime struct {
	fakeRuntime

	emitB        <-chan struct{}
	emittedB     chan struct{}
	finishStream <-chan struct{}
}

func (f *coalesceScriptFakeRuntime) RunStream(ctx context.Context, sess *session.Session) <-chan runtime.Event {
	ch := make(chan runtime.Event)
	go func() {
		defer close(ch)
		select {
		case ch <- runtime.AgentChoice("root", sess.ID, "a", "m1"):
		case <-ctx.Done():
			return
		}
		if f.emitB != nil {
			select {
			case <-f.emitB:
			case <-ctx.Done():
				return
			}
		}
		select {
		case ch <- runtime.AgentChoice("root", sess.ID, "b", "m1"):
		case <-ctx.Done():
			return
		}
		if f.emittedB != nil {
			close(f.emittedB)
		}
		if f.finishStream != nil {
			select {
			case <-f.finishStream:
			case <-ctx.Done():
			}
		} else {
			<-ctx.Done()
		}
	}()
	return ch
}

type hookResponseWriter struct {
	header  http.Header
	code    int
	mu      sync.Mutex
	buf     bytes.Buffer
	onWrite func(chunk string) error
	onFlush func() error
}

func newHookResponseWriter(onWrite func(chunk string) error) *hookResponseWriter {
	return &hookResponseWriter{
		header:  make(http.Header),
		onWrite: onWrite,
	}
}

func (w *hookResponseWriter) Header() http.Header        { return w.header }
func (w *hookResponseWriter) WriteHeader(statusCode int) { w.code = statusCode }
func (w *hookResponseWriter) Flush()                     { _ = w.FlushError() }

func (w *hookResponseWriter) FlushError() error {
	if w.onFlush != nil {
		return w.onFlush()
	}
	return nil
}

func (w *hookResponseWriter) Write(p []byte) (int, error) {
	if w.onWrite != nil {
		if err := w.onWrite(string(p)); err != nil {
			return 0, err
		}
	}
	w.mu.Lock()
	w.buf.Write(p)
	w.mu.Unlock()
	return len(p), nil
}

func TestServer_HTTPSSERunCoalesceTitleDeliveryAndCancelFallback(t *testing.T) {
	t.Parallel()

	t.Run("cancelled_after_coalescer_reads_title_logs_once_to_event_log", func(t *testing.T) {
		t.Parallel()

		ctx := t.Context()
		store := newSQLiteServerStore(t)
		sm := NewSessionManager(ctx, config.Sources{}, store, 0, &config.RuntimeConfig{}, WithStreamCoalesceWindow(time.Hour))
		srv := NewWithManager(sm, "")

		sess := session.New()
		require.NoError(t, store.AddSession(ctx, sess))

		emitB := make(chan struct{})
		emittedB := make(chan struct{})
		releaseTitle := make(chan struct{})

		tp := &scriptedTitleProvider{
			id:        modelsdev.NewID("openai", "gpt-4o-mini"),
			responses: []titleReply{{content: "Coalesced Auto V1"}},
			onCall: func(context.Context, int, []chat.Message) {
				<-releaseTitle
			},
		}
		gen := sessiontitle.New(tp)

		sm.runtimeSessions.Store(sess.ID, &activeRuntimes{
			runtime:  &coalesceScriptFakeRuntime{emitB: emitB, emittedB: emittedB},
			session:  sess,
			titleGen: gen,
		})

		reqCtx, cancelReq := context.WithCancel(ctx)
		defer cancelReq()

		sawA := make(chan struct{}, 1)
		sawB := make(chan struct{}, 1)
		rec := newHookResponseWriter(func(chunk string) error {
			if strings.Contains(chunk, `"content":"a"`) {
				select {
				case sawA <- struct{}{}:
				default:
				}
			}
			// Because the coalesce window is 1 hour, delta "b" can only flush
			// after eventmerge.Coalesce has already read the non-mergeable
			// SessionTitleEvent from runEvents. Cancelling and failing the write
			// here guarantees the title was consumed from runEvents yet never
			// reached the SSE client.
			if strings.Contains(chunk, `"content":"b"`) {
				select {
				case sawB <- struct{}{}:
				default:
				}
				cancelReq()
				return errors.New("client disconnected during coalesced flush")
			}
			return nil
		})

		body, err := json.Marshal(api.RunAgentRequest{Messages: []api.Message{{Content: "Hello"}}})
		require.NoError(t, err)
		req := httptest.NewRequestWithContext(reqCtx, http.MethodPost, "/api/sessions/"+sess.ID+"/agent/agent.yaml/root", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")

		done := make(chan struct{})
		go func() {
			defer close(done)
			srv.httpHandler(nil).ServeHTTP(rec, req)
		}()

		<-sawA
		close(emitB)
		<-emittedB
		close(releaseTitle)
		<-sawB
		<-done

		assert.NotContains(t, rec.buf.String(), "Coalesced Auto V1", "title must not have been written to cancelled SSE response")

		var replayed []*runtime.SessionTitleEvent
		require.Eventually(t, func() bool {
			replayed = nil
			streamCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			ok := sm.StreamEvents(streamCtx, sess.ID, nil, func(_ uint64, ev any) {
				if te, isTitle := ev.(*runtime.SessionTitleEvent); isTitle {
					replayed = append(replayed, te)
				}
				cancel()
			})
			return ok && len(replayed) > 0
		}, 3*time.Second, 5*time.Millisecond)

		require.Len(t, replayed, 1, "title dropped by coalescer on cancel must be logged once to lifetime event log")
		assert.Equal(t, "Coalesced Auto V1", replayed[0].Title)
		assert.Equal(t, int64(1), replayed[0].Version)
		assert.Equal(t, session.TitleSourceAuto, replayed[0].Source)
	})

	t.Run("cancelled_after_coalescer_reads_title_superseded_by_manual_patch_does_not_log_stale_auto", func(t *testing.T) {
		t.Parallel()

		ctx := t.Context()
		store := newSQLiteServerStore(t)
		sm := NewSessionManager(ctx, config.Sources{}, store, 0, &config.RuntimeConfig{}, WithStreamCoalesceWindow(time.Hour))
		srv := NewWithManager(sm, "")

		sess := session.New()
		require.NoError(t, store.AddSession(ctx, sess))

		emitB := make(chan struct{})
		emittedB := make(chan struct{})
		releaseTitle := make(chan struct{})

		tp := &scriptedTitleProvider{
			id:        modelsdev.NewID("openai", "gpt-4o-mini"),
			responses: []titleReply{{content: "Coalesced Stale Auto"}},
			onCall: func(context.Context, int, []chat.Message) {
				<-releaseTitle
			},
		}
		gen := sessiontitle.New(tp)

		sm.runtimeSessions.Store(sess.ID, &activeRuntimes{
			runtime:  &coalesceScriptFakeRuntime{emitB: emitB, emittedB: emittedB},
			session:  sess,
			titleGen: gen,
		})

		reqCtx, cancelReq := context.WithCancel(ctx)
		defer cancelReq()

		sawA := make(chan struct{}, 1)
		rec := newHookResponseWriter(func(chunk string) error {
			if strings.Contains(chunk, `"content":"a"`) {
				select {
				case sawA <- struct{}{}:
				default:
				}
			}
			if strings.Contains(chunk, `"content":"b"`) {
				_, patchErr := sm.UpdateSessionTitleWithState(ctx, sess.ID, "Manual Wins Coalesce")
				require.NoError(t, patchErr)
				cancelReq()
				return errors.New("client disconnected after manual override")
			}
			return nil
		})

		body, err := json.Marshal(api.RunAgentRequest{Messages: []api.Message{{Content: "Hello"}}})
		require.NoError(t, err)
		req := httptest.NewRequestWithContext(reqCtx, http.MethodPost, "/api/sessions/"+sess.ID+"/agent/agent.yaml/root", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")

		done := make(chan struct{})
		go func() {
			defer close(done)
			srv.httpHandler(nil).ServeHTTP(rec, req)
		}()

		<-sawA
		close(emitB)
		<-emittedB
		close(releaseTitle)
		<-done

		seq, ok := sm.LastEventSeq(sess.ID)
		require.True(t, ok)
		require.Equal(t, uint64(1), seq, "superseded coalesced auto-title must not be logged after manual PATCH")

		var replayed []*runtime.SessionTitleEvent
		streamCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		sm.StreamEvents(streamCtx, sess.ID, nil, func(s uint64, ev any) {
			if te, isTitle := ev.(*runtime.SessionTitleEvent); isTitle {
				replayed = append(replayed, te)
			}
			if s >= seq {
				cancel()
			}
		})
		require.Len(t, replayed, 1)
		assert.Equal(t, "Manual Wins Coalesce", replayed[0].Title)
		assert.Equal(t, session.TitleSourceManual, replayed[0].Source)
	})

	t.Run("normal_coalesced_sse_delivery_does_not_duplicate_in_event_log", func(t *testing.T) {
		t.Parallel()

		ctx := t.Context()
		store := newSQLiteServerStore(t)
		sm := NewSessionManager(ctx, config.Sources{}, store, 0, &config.RuntimeConfig{}, WithStreamCoalesceWindow(time.Hour))
		srv := NewWithManager(sm, "")

		sess := session.New()
		require.NoError(t, store.AddSession(ctx, sess))

		emitB := make(chan struct{})
		emittedB := make(chan struct{})
		finishStream := make(chan struct{})
		releaseTitle := make(chan struct{})

		tp := &scriptedTitleProvider{
			id:        modelsdev.NewID("openai", "gpt-4o-mini"),
			responses: []titleReply{{content: "Delivered Over SSE"}},
			onCall: func(context.Context, int, []chat.Message) {
				<-releaseTitle
			},
		}
		gen := sessiontitle.New(tp)

		sm.runtimeSessions.Store(sess.ID, &activeRuntimes{
			runtime:  &coalesceScriptFakeRuntime{emitB: emitB, emittedB: emittedB, finishStream: finishStream},
			session:  sess,
			titleGen: gen,
		})

		sawA := make(chan struct{}, 1)
		sawTitle := make(chan struct{}, 1)
		rec := newHookResponseWriter(func(chunk string) error {
			if strings.Contains(chunk, `"content":"a"`) {
				select {
				case sawA <- struct{}{}:
				default:
				}
			}
			if strings.Contains(chunk, "Delivered Over SSE") {
				select {
				case sawTitle <- struct{}{}:
				default:
				}
			}
			return nil
		})

		body, err := json.Marshal(api.RunAgentRequest{Messages: []api.Message{{Content: "Hello"}}})
		require.NoError(t, err)
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/sessions/"+sess.ID+"/agent/agent.yaml/root", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")

		done := make(chan struct{})
		go func() {
			defer close(done)
			srv.httpHandler(nil).ServeHTTP(rec, req)
		}()

		<-sawA
		close(emitB)
		<-emittedB
		close(releaseTitle)
		<-sawTitle
		close(finishStream)
		<-done

		assert.Contains(t, rec.buf.String(), "Delivered Over SSE")
		assert.False(t, sm.HasEventSource(sess.ID), "in-turn SSE-delivered auto-title must not be duplicated into the lifetime event log")
	})

	t.Run("title_write_succeeds_but_flush_fails_replays_once_on_events", func(t *testing.T) {
		t.Parallel()

		ctx := t.Context()
		store := newSQLiteServerStore(t)
		sm := NewSessionManager(ctx, config.Sources{}, store, 0, &config.RuntimeConfig{}, WithStreamCoalesceWindow(0))
		srv := NewWithManager(sm, "")

		sess := session.New()
		require.NoError(t, store.AddSession(ctx, sess))

		releaseTitle := make(chan struct{})
		finishStream := make(chan struct{})
		defer close(finishStream)

		tp := &scriptedTitleProvider{
			id:        modelsdev.NewID("openai", "gpt-4o-mini"),
			responses: []titleReply{{content: "Flush Failed Auto V1"}},
			onCall: func(context.Context, int, []chat.Message) {
				<-releaseTitle
			},
		}
		gen := sessiontitle.New(tp)

		sm.runtimeSessions.Store(sess.ID, &activeRuntimes{
			runtime:  &coalesceScriptFakeRuntime{finishStream: finishStream},
			session:  sess,
			titleGen: gen,
		})

		sawA := make(chan struct{}, 1)
		var failNextFlush atomic.Bool
		rec := newHookResponseWriter(func(chunk string) error {
			if strings.Contains(chunk, `"content":"a"`) {
				select {
				case sawA <- struct{}{}:
				default:
				}
			}
			if strings.Contains(chunk, "Flush Failed Auto V1") {
				// Accept the buffered Write, then fail the subsequent FlushError.
				failNextFlush.Store(true)
			}
			return nil
		})
		rec.onFlush = func() error {
			if failNextFlush.Load() {
				return errors.New("broken pipe on flush")
			}
			return nil
		}

		body, err := json.Marshal(api.RunAgentRequest{Messages: []api.Message{{Content: "Hello"}}})
		require.NoError(t, err)
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/sessions/"+sess.ID+"/agent/agent.yaml/root", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")

		done := make(chan struct{})
		go func() {
			defer close(done)
			srv.httpHandler(nil).ServeHTTP(rec, req)
		}()

		<-sawA
		close(releaseTitle)
		<-done

		// Verify the buffered write succeeded before FlushError failed, and the
		// still-current title is replayed exactly once via GET /api/sessions/:id/events.
		assert.Contains(t, rec.buf.String(), "Flush Failed Auto V1")

		seq, ok := sm.LastEventSeq(sess.ID)
		require.True(t, ok, "failed flush must leave title unacknowledged and log it to /events")
		require.Equal(t, uint64(1), seq, "title must be logged exactly once")

		httpSrv := httptest.NewServer(srv.httpHandler(nil))
		defer httpSrv.Close()

		eventsCtx, cancelEvents := context.WithCancel(ctx)
		defer cancelEvents()
		evReq, err := http.NewRequestWithContext(eventsCtx, http.MethodGet, httpSrv.URL+"/api/sessions/"+sess.ID+"/events", http.NoBody)
		require.NoError(t, err)
		evResp, err := httpSrv.Client().Do(evReq)
		require.NoError(t, err)
		defer evResp.Body.Close()

		var replayed []runtime.SessionTitleEvent
		scanner := bufio.NewScanner(evResp.Body)
		for scanner.Scan() {
			line := scanner.Text()
			if !strings.HasPrefix(line, "data: ") {
				continue
			}
			var te runtime.SessionTitleEvent
			require.NoError(t, json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &te))
			replayed = append(replayed, te)
			cancelEvents()
			break
		}

		require.Len(t, replayed, 1)
		assert.Equal(t, "Flush Failed Auto V1", replayed[0].Title)
		assert.Equal(t, int64(1), replayed[0].Version)
		assert.Equal(t, session.TitleSourceAuto, replayed[0].Source)
	})

	t.Run("title_write_succeeds_flush_fails_superseded_by_manual_patch_does_not_log_stale_auto", func(t *testing.T) {
		t.Parallel()

		ctx := t.Context()
		store := newSQLiteServerStore(t)
		sm := NewSessionManager(ctx, config.Sources{}, store, 0, &config.RuntimeConfig{}, WithStreamCoalesceWindow(0))
		srv := NewWithManager(sm, "")

		sess := session.New()
		require.NoError(t, store.AddSession(ctx, sess))

		releaseTitle := make(chan struct{})
		finishStream := make(chan struct{})
		defer close(finishStream)

		tp := &scriptedTitleProvider{
			id:        modelsdev.NewID("openai", "gpt-4o-mini"),
			responses: []titleReply{{content: "Flush Failed Stale Auto"}},
			onCall: func(context.Context, int, []chat.Message) {
				<-releaseTitle
			},
		}
		gen := sessiontitle.New(tp)

		sm.runtimeSessions.Store(sess.ID, &activeRuntimes{
			runtime:  &coalesceScriptFakeRuntime{finishStream: finishStream},
			session:  sess,
			titleGen: gen,
		})

		sawA := make(chan struct{}, 1)
		var failNextFlush atomic.Bool
		rec := newHookResponseWriter(func(chunk string) error {
			if strings.Contains(chunk, `"content":"a"`) {
				select {
				case sawA <- struct{}{}:
				default:
				}
			}
			if strings.Contains(chunk, "Flush Failed Stale Auto") {
				failNextFlush.Store(true)
			}
			return nil
		})
		rec.onFlush = func() error {
			if failNextFlush.Load() {
				_, patchErr := sm.UpdateSessionTitleWithState(ctx, sess.ID, "Manual Wins Over Flush Error")
				require.NoError(t, patchErr)
				return errors.New("broken pipe on flush")
			}
			return nil
		}

		body, err := json.Marshal(api.RunAgentRequest{Messages: []api.Message{{Content: "Hello"}}})
		require.NoError(t, err)
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/sessions/"+sess.ID+"/agent/agent.yaml/root", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")

		done := make(chan struct{})
		go func() {
			defer close(done)
			srv.httpHandler(nil).ServeHTTP(rec, req)
		}()

		<-sawA
		close(releaseTitle)
		<-done

		seq, ok := sm.LastEventSeq(sess.ID)
		require.True(t, ok)
		require.Equal(t, uint64(1), seq, "superseded auto-title must not be logged after flush error")

		var replayed []*runtime.SessionTitleEvent
		streamCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		sm.StreamEvents(streamCtx, sess.ID, nil, func(s uint64, ev any) {
			if te, isTitle := ev.(*runtime.SessionTitleEvent); isTitle {
				replayed = append(replayed, te)
			}
			if s >= seq {
				cancel()
			}
		})
		require.Len(t, replayed, 1)
		assert.Equal(t, "Manual Wins Over Flush Error", replayed[0].Title)
		assert.Equal(t, int64(2), replayed[0].Version)
		assert.Equal(t, session.TitleSourceManual, replayed[0].Source)
	})

	t.Run("server_serve_production_otelhttp_flush_error_replays_once_on_events", func(t *testing.T) {
		t.Parallel()

		ctx := t.Context()
		store := newSQLiteServerStore(t)
		sm := NewSessionManager(ctx, config.Sources{}, store, 0, &config.RuntimeConfig{}, WithStreamCoalesceWindow(0))
		srv := NewWithManager(sm, "")

		sess := session.New()
		require.NoError(t, store.AddSession(ctx, sess))

		releaseTitle := make(chan struct{})
		finishStream := make(chan struct{})
		defer close(finishStream)

		const expectedTitle = "ServerServe Flush Failed V1"
		tp := &scriptedTitleProvider{
			id:        modelsdev.NewID("openai", "gpt-4o-mini"),
			responses: []titleReply{{content: expectedTitle}},
			onCall: func(context.Context, int, []chat.Message) {
				<-releaseTitle
			},
		}
		gen := sessiontitle.New(tp)

		sm.runtimeSessions.Store(sess.ID, &activeRuntimes{
			runtime:  &coalesceScriptFakeRuntime{finishStream: finishStream},
			session:  sess,
			titleGen: gen,
		})

		var lc net.ListenConfig
		rawLn, err := lc.Listen(ctx, "tcp", "127.0.0.1:0")
		require.NoError(t, err)
		ln := &failWriteOnceListener{
			Listener: rawLn,
			match:    []byte(expectedTitle),
		}
		ln.armed.Store(true)

		serveCtx, cancelServe := context.WithCancel(ctx)
		serveDone := make(chan error, 1)
		go func() {
			serveDone <- srv.Serve(serveCtx, ln)
		}()
		t.Cleanup(func() {
			cancelServe()
			_ = ln.Close()
			require.NoError(t, <-serveDone)
		})

		baseURL := "http://" + rawLn.Addr().String()
		body, err := json.Marshal(api.RunAgentRequest{Messages: []api.Message{{Content: "Hello"}}})
		require.NoError(t, err)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/api/sessions/"+sess.ID+"/agent/agent.yaml/root", bytes.NewReader(body))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")

		client := &http.Client{}
		t.Cleanup(client.CloseIdleConnections)
		resp, err := client.Do(req)
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, resp.StatusCode)

		// Read until the first SSE event ("a") arrives over the real TCP socket,
		// then release the title so net/http buffers the SSE title write and hits
		// the failing socket Write during flushSSEResponse through otelhttp.
		scanner := bufio.NewScanner(resp.Body)
		var sawA bool
		for scanner.Scan() {
			line := scanner.Text()
			if strings.Contains(line, `"content":"a"`) {
				sawA = true
				close(releaseTitle)
				continue
			}
			assert.NotContains(t, line, expectedTitle, "failed flush must not have delivered title to SSE client")
		}
		_ = resp.Body.Close()
		require.True(t, sawA, "expected initial SSE event before releasing title")
		require.False(t, ln.armed.Load(), "expected Server.Serve flush write to hit and fail on the underlying socket")

		require.Eventually(t, func() bool {
			seq, ok := sm.LastEventSeq(sess.ID)
			return ok && seq == 1
		}, 3*time.Second, 5*time.Millisecond, "failed flush on Server.Serve must leave title unacknowledged and log it once to /events")

		eventsCtx, cancelEvents := context.WithCancel(ctx)
		defer cancelEvents()
		evReq, err := http.NewRequestWithContext(eventsCtx, http.MethodGet, baseURL+"/api/sessions/"+sess.ID+"/events", http.NoBody)
		require.NoError(t, err)
		evResp, err := client.Do(evReq)
		require.NoError(t, err)
		defer evResp.Body.Close()
		require.Equal(t, http.StatusOK, evResp.StatusCode)

		var replayed []runtime.SessionTitleEvent
		evScanner := bufio.NewScanner(evResp.Body)
		for evScanner.Scan() {
			line := evScanner.Text()
			payload, ok := strings.CutPrefix(line, "data: ")
			if !ok {
				continue
			}
			var te runtime.SessionTitleEvent
			require.NoError(t, json.Unmarshal([]byte(payload), &te))
			replayed = append(replayed, te)
			cancelEvents()
			break
		}

		require.Len(t, replayed, 1)
		assert.Equal(t, expectedTitle, replayed[0].Title)
		assert.Equal(t, int64(1), replayed[0].Version)
		assert.Equal(t, session.TitleSourceAuto, replayed[0].Source)
	})
}

type failWriteOnceListener struct {
	net.Listener

	match []byte
	armed atomic.Bool
}

func (l *failWriteOnceListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &failWriteOnceConn{Conn: conn, match: l.match, armed: &l.armed}, nil
}

type failWriteOnceConn struct {
	net.Conn

	match []byte
	armed *atomic.Bool
}

func (c *failWriteOnceConn) Write(p []byte) (int, error) {
	if bytes.Contains(p, c.match) && c.armed.CompareAndSwap(true, false) {
		_ = c.Close()
		return 0, errors.New("broken pipe")
	}
	return c.Conn.Write(p)
}

type nonFlushingResponseWriter struct {
	header http.Header
	code   int
}

func (w *nonFlushingResponseWriter) Header() http.Header         { return w.header }
func (w *nonFlushingResponseWriter) WriteHeader(statusCode int)  { w.code = statusCode }
func (w *nonFlushingResponseWriter) Write(p []byte) (int, error) { return len(p), nil }

type selfUnwrappingResponseWriter struct {
	nonFlushingResponseWriter
}

func (w *selfUnwrappingResponseWriter) Unwrap() http.ResponseWriter { return w }

func TestFlushSSEResponse(t *testing.T) {
	t.Parallel()

	t.Run("unwraps_otelhttp_httpsnoop_to_underlying_flush_error", func(t *testing.T) {
		t.Parallel()

		wantErr := errors.New("broken pipe on flush")
		raw := newHookResponseWriter(nil)
		raw.onFlush = func() error { return wantErr }

		var directWrapperErr error
		var helperErr error
		h := otelhttp.NewHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if fe, ok := w.(interface{ FlushError() error }); ok {
				directWrapperErr = fe.FlushError()
			}
			res := echo.NewResponse(w, echo.New())
			res.WriteHeader(http.StatusOK)
			helperErr = flushSSEResponse(res)
		}), "test-api")

		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/test", http.NoBody)
		h.ServeHTTP(raw, req)

		require.NoError(t, directWrapperErr, "otelhttp/httpsnoop wrapper masks FlushError via void Flush hook")
		require.ErrorIs(t, helperErr, wantErr, "flushSSEResponse must unwrap to underlying FlushError")
	})

	t.Run("falls_back_to_flusher_when_no_flush_error", func(t *testing.T) {
		t.Parallel()

		rec := httptest.NewRecorder()
		var helperErr error
		h := otelhttp.NewHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			res := echo.NewResponse(w, echo.New())
			res.WriteHeader(http.StatusOK)
			helperErr = flushSSEResponse(res)
		}), "test-api")

		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/test", http.NoBody)
		h.ServeHTTP(rec, req)

		require.NoError(t, helperErr)
		assert.True(t, rec.Flushed)
	})

	t.Run("ignores_err_not_supported_and_terminates_on_unwrap_cycle", func(t *testing.T) {
		t.Parallel()

		plain := &nonFlushingResponseWriter{header: make(http.Header)}
		require.NoError(t, flushSSEResponse(echo.NewResponse(plain, echo.New())))

		cycle := &selfUnwrappingResponseWriter{nonFlushingResponseWriter: nonFlushingResponseWriter{header: make(http.Header)}}
		require.NoError(t, flushSSEResponse(echo.NewResponse(cycle, echo.New())))
		require.NoError(t, flushSSEResponse(nil))
	})
}
