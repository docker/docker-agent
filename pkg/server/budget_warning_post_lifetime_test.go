package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/model/provider"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/team"
	"github.com/docker/docker-agent/pkg/tools"
)

// Keep reading the real runtime while the HTTP consumer is stalled. The
// second channel lets the test observe when the manager starts draining a
// retired attachment, rather than relying on a scheduling delay.
type maxIterationBudgetRuntime struct {
	*runtime.LocalRuntime

	reached  chan struct{}
	drained  chan struct{}
	contexts chan context.Context
}

func (r *maxIterationBudgetRuntime) RunStream(ctx context.Context, sess *session.Session) <-chan runtime.Event {
	r.contexts <- ctx
	in := r.LocalRuntime.RunStream(ctx, sess)
	relay := make(chan runtime.Event, 128)
	out := make(chan runtime.Event)
	go func() {
		defer close(relay)
		for event := range in {
			if _, ok := event.(*runtime.MaxIterationsReachedEvent); ok {
				close(r.reached)
			}
			relay <- event
		}
	}()
	go func() {
		defer close(out)
		for event := range relay {
			out <- event
			if _, ok := event.(*runtime.MaxIterationsReachedEvent); ok {
				close(r.drained)
			}
		}
	}()
	return out
}

type budgetWarningDeleteStore struct {
	session.Store

	fail atomic.Bool
}

func (s *budgetWarningDeleteStore) DeleteSession(ctx context.Context, id string) error {
	if s.fail.Load() {
		return errors.New("injected store delete failure")
	}
	return s.Store.DeleteSession(ctx, id)
}

func TestRunAgentDeleteAttachedPausedDuringBudgetWarningFlush(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name         string
		detachFirst  bool
		failDelete   bool
		replaceFirst bool
	}{
		{name: "attached"},
		{name: "detached_already_draining", detachFirst: true},
		{name: "failed_delete_then_success", failDelete: true},
		{name: "replacement_before_delete", replaceFirst: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const agentsYAML = `agents:
  root:
    model: offline
    instruction: Reply briefly.
    max_iterations: 1
    sub_agents: [child]
  child:
    model: offline
    instruction: Reply briefly.
budget:
  max_tokens: 180
`
			rc, requests := newAPIRuntimeConfig(t)
			sm := newAPIRuntimeConfigManager(t, rc, agentsYAML+fmt.Sprintf(apiBudgetModelsYAML, rc.ModelsGateway))
			store := &budgetWarningDeleteStore{Store: sm.sessionStore}
			sm.sessionStore = store
			reached, drained := make(chan struct{}), make(chan struct{})
			contexts := make(chan context.Context, 1)
			var model *apiBudgetDelegatingModel
			sm.factory.newRuntime = func(ctx context.Context, tm *team.Team, opts ...runtime.Opt) (runtime.Runtime, error) {
				for _, name := range []string{"root", "child"} {
					a, err := tm.Agent(name)
					if err != nil {
						return nil, err
					}
					m := &apiBudgetDelegatingModel{Provider: a.Model(ctx)}
					a.SetModelOverride(m)
					if name == "root" {
						model = m
					}
				}
				rt, err := runtime.New(ctx, tm, opts...)
				if err != nil {
					return nil, err
				}
				return &maxIterationBudgetRuntime{LocalRuntime: rt.(*runtime.LocalRuntime), reached: reached, drained: drained, contexts: contexts}, nil
			}
			sess, err := sm.CreateSession(t.Context(), session.New(session.WithTitle("paused while flushing"), session.WithToolsApproved(true), session.WithMaxIterations(1)))
			require.NoError(t, err)
			rt, _, tm, err := sm.factory.Build(t.Context(), sess, "agent.yaml", "root", sm.sessionElicitationSink(sess.ID))
			require.NoError(t, err)
			t.Cleanup(func() {
				require.NoError(t, rt.Close())
				require.NoError(t, tm.StopToolSets(context.WithoutCancel(t.Context())))
			})
			a := sm.AttachRuntime(t.Context(), sess.ID, rt, sess)
			first := lastAPIBudgetUsage(t, runAPIBudgetTurn(t, sm, sess.ID, "root"))
			<-contexts
			require.Len(t, first.Budgets, 1)
			require.EqualValues(t, 150, first.Budgets[0].Tokens)
			// The warning occurs on the next turn. Force that turn to make
			// a real transfer_task call so the owning loop reaches max_iterations.
			model.delegate = true
			model.calls.Store(0)
			srv := NewWithManager(sm, "")
			writer := newStalledBudgetWriter(foregroundBudgetWarningText, false)
			ctx, cancel := context.WithCancel(t.Context())
			done := startBudgetPost(ctx, srv, writer, sess.ID)
			release := sync.OnceFunc(func() { close(writer.release) })
			defer func() { cancel(); release(); <-done }()
			wait := func(ch <-chan struct{}, what string) {
				t.Helper()
				select {
				case <-ch:
				case <-time.After(5 * time.Second):
					t.Fatalf("did not reach %s", what)
				}
			}
			wait(writer.started, "stalled warning flush")
			wait(reached, "real interactive max_iterations gate")
			runCtx := <-contexts
			if tc.detachFirst {
				a.Detach()
				wait(drained, "manager draining the retired run")
				require.False(t, a.Deleted())
				require.NoError(t, runCtx.Err(), "ordinary detach must not cancel the waiting run")
			}
			current := a
			if tc.replaceFirst {
				stored, err := sm.sessionStore.GetSession(t.Context(), sess.ID)
				require.NoError(t, err)
				current = sm.AttachRuntime(t.Context(), sess.ID, &scriptedStreamRuntime{}, stored)
			}
			deleteSession := func() *httptest.ResponseRecorder {
				req := httptest.NewRequestWithContext(t.Context(), http.MethodDelete, "/api/sessions/"+sess.ID+"?wait=true&timeout=2s", nil)
				rec := httptest.NewRecorder()
				srv.e.ServeHTTP(rec, req)
				return rec
			}
			if tc.failDelete {
				store.fail.Store(true)
				failed := deleteSession()
				require.Equal(t, http.StatusInternalServerError, failed.Code, failed.Body.String())
				require.False(t, a.Deleted())
				require.NoError(t, runCtx.Err(), "failed deletion must not cancel the waiting run")
				store.fail.Store(false)
			}
			rec := deleteSession()
			assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			assert.True(t, current.Deleted())
			require.ErrorIs(t, runCtx.Err(), context.Canceled)
			if assert.True(t, a.rs.state.streaming.TryLock(), "DELETE wait must include the old POST run") {
				a.rs.state.streaming.Unlock()
			}
			select {
			case <-done:
				t.Error("writer finished before release")
			default:
			}
			cancel()
			release()
			<-done
			_, err = sm.sessionStore.GetSession(t.Context(), sess.ID)
			require.Error(t, err, "the old writer must not resurrect the deleted session")
			assert.Empty(t, requests, "all calls use scripted models")
		})
	}
}

// Fresh runtimes start with fresh budget counters. Tiny model usage prevents
// a new threshold claim from being mistaken for a duplicate replay of the
// previous runtime's failed POST delivery.
type tinyBudgetModel struct {
	provider.Provider
}

func (m *tinyBudgetModel) CreateChatCompletionStream(context.Context, []chat.Message, []tools.Tool) (chat.MessageStream, error) {
	return &apiBudgetStream{responses: []chat.MessageStreamResponse{
		{Choices: []chat.MessageStreamChoice{{Delta: chat.MessageDelta{Content: "Reply"}}}},
		{Choices: []chat.MessageStreamChoice{{FinishReason: chat.FinishReasonStop}}, Usage: &chat.Usage{InputTokens: 1, OutputTokens: 1}},
	}}, nil
}

func TestAPIBudgetWarningFreshRuntimeWhileFlushing(t *testing.T) {
	for _, tc := range []struct {
		name    string
		fail    bool
		replace bool
	}{
		{name: "detached_success"},
		{name: "detached_failure", fail: true},
		{name: "replacement_before_retirement", fail: true, replace: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const agentsYAML = warningBudgetSingle
			rc, requests := newAPIRuntimeConfig(t)
			sm := newAPIRuntimeConfigManager(t, rc, agentsYAML+fmt.Sprintf(apiBudgetModelsYAML, rc.ModelsGateway))
			spent := make(chan struct{})
			var builds int
			sm.factory.newRuntime = func(ctx context.Context, tm *team.Team, opts ...runtime.Opt) (runtime.Runtime, error) {
				a, err := tm.Agent("root")
				if err != nil {
					return nil, err
				}
				builds++
				if builds == 1 {
					a.SetModelOverride(&apiBudgetDelegatingModel{Provider: a.Model(ctx)})
				} else {
					a.SetModelOverride(&tinyBudgetModel{Provider: a.Model(ctx)})
				}
				rt, err := runtime.New(ctx, tm, opts...)
				if err != nil {
					return nil, err
				}
				if builds == 1 {
					return &foregroundBudgetWarningRuntime{LocalRuntime: rt.(*runtime.LocalRuntime), spent: spent}, nil
				}
				t.Cleanup(func() {
					require.NoError(t, rt.Close())
					require.NoError(t, tm.StopToolSets(context.WithoutCancel(t.Context())))
				})
				return rt, nil
			}
			sess, err := sm.CreateSession(t.Context(), session.New(session.WithTitle("A")))
			require.NoError(t, err)
			rt, _, tm, err := sm.factory.Build(t.Context(), sess, "agent.yaml", "root", sm.sessionElicitationSink(sess.ID))
			require.NoError(t, err)
			t.Cleanup(func() {
				require.NoError(t, rt.Close())
				require.NoError(t, tm.StopToolSets(context.WithoutCancel(t.Context())))
			})
			a := sm.AttachRuntime(t.Context(), sess.ID, rt, sess)
			first := lastAPIBudgetUsage(t, runAPIBudgetTurn(t, sm, sess.ID, "root"))
			require.Len(t, first.Budgets, 1)
			require.EqualValues(t, 150, first.Budgets[0].Tokens)
			srv := NewWithManager(sm, "")
			writer := newStalledBudgetWriter(foregroundBudgetWarningText, tc.fail)
			postDone := startBudgetPost(t.Context(), srv, writer, sess.ID)
			release := sync.OnceFunc(func() { close(writer.release) })
			defer func() { release(); <-postDone }()
			select {
			case <-writer.started:
			case <-time.After(5 * time.Second):
				t.Fatal("warning did not reach writer")
			}
			budgetReceive(t, spent, 5*time.Second, "old runtime did not finish spending")
			post := func(id string) *httptest.ResponseRecorder {
				rec := serveBudgetPOST(srv.e, t.Context(), id, "continue")
				return rec
			}
			if tc.replace {
				stored, err := sm.sessionStore.GetSession(t.Context(), sess.ID)
				require.NoError(t, err)
				replacement, _, _, err := sm.factory.Build(t.Context(), stored, "agent.yaml", "root", sm.sessionElicitationSink(stored.ID))
				require.NoError(t, err)
				sm.AttachRuntime(t.Context(), sess.ID, replacement, stored)
			} else {
				a.Detach()
				require.True(t, awaitStreamIdle(a.rs, 5*time.Second))
				require.Eventually(t, func() bool { _, ok := sm.runtimeSessions.Load(sess.ID); return !ok }, 5*time.Second, time.Millisecond)
			}
			b, err := sm.CreateSession(t.Context(), session.New(session.WithTitle("B")))
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, post(b.ID).Code)
			before, err := sm.sessionStore.GetSession(t.Context(), sess.ID)
			require.NoError(t, err)
			beforeCount := before.MessageCount()
			overlap := post(sess.ID)
			require.Equal(t, http.StatusConflict, overlap.Code, overlap.Body.String())
			after, err := sm.sessionStore.GetSession(t.Context(), sess.ID)
			require.NoError(t, err)
			require.Equal(t, beforeCount, after.MessageCount(), "busy POST must not append input")
			select {
			case <-postDone:
				t.Fatal("old writer was not stalled")
			default:
			}
			release()
			<-postDone
			require.True(t, awaitStreamIdle(a.rs, 5*time.Second))
			next := post(sess.ID)
			require.Equal(t, http.StatusOK, next.Code, next.Body.String())
			if tc.fail {
				require.Equal(t, 1, strings.Count(next.Body.String(), foregroundBudgetWarningText), next.Body.String())
			} else {
				assert.NotContains(t, next.Body.String(), foregroundBudgetWarningText)
			}
			assert.NotContains(t, post(sess.ID).Body.String(), foregroundBudgetWarningText)
			assert.Empty(t, requests)
		})
	}
}

// Exercise same-ID replacement before the warning reaches the manager. The old
// POST already owns the turn, although no delivery receipt exists yet.
type gatedPostWarningRuntime struct {
	fakeRuntime

	began   chan struct{}
	release chan struct{}
	warning *runtime.WarningEvent
}

func (r *gatedPostWarningRuntime) RunStream(ctx context.Context, _ *session.Session) <-chan runtime.Event {
	events := make(chan runtime.Event, 1)
	close(r.began)
	go func() {
		defer close(events)
		select {
		case <-r.release:
			events <- r.warning
		case <-ctx.Done():
		}
	}()
	return events
}

func TestAPIBudgetWarningReplacementBeforeHandoff(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		sess := session.New(session.WithTitle("same ID"))
		rt := &gatedPostWarningRuntime{
			began:   make(chan struct{}),
			release: make(chan struct{}),
			warning: &runtime.WarningEvent{Type: "warning", SessionID: sess.ID, Message: "threshold", BudgetWarningID: "stable-id"},
		}
		sm := newTestSessionManager(t, sess, rt)
		old := sm.AttachRuntime(t.Context(), sess.ID, rt, sess)
		old.rs.budgetWarningMirrored = true
		srv := NewWithManager(sm, "")
		post := func(rec *httptest.ResponseRecorder) {
			req := budgetPostRequest(t.Context(), sess.ID, "continue")
			srv.e.ServeHTTP(rec, req)
		}
		oldRec := httptest.NewRecorder()
		oldDone := make(chan struct{})
		go func() { defer close(oldDone); post(oldRec) }()
		release := sync.OnceFunc(func() { close(rt.release) })
		defer func() { release(); <-oldDone }()
		<-rt.began
		stored, err := sm.sessionStore.GetSession(t.Context(), sess.ID)
		require.NoError(t, err)
		before := stored.MessageCount()
		sm.AttachRuntime(t.Context(), sess.ID, &scriptedStreamRuntime{}, stored)
		overlap := httptest.NewRecorder()
		post(overlap)
		require.Equal(t, http.StatusConflict, overlap.Code)
		after, err := sm.sessionStore.GetSession(t.Context(), sess.ID)
		require.NoError(t, err)
		require.Equal(t, before, after.MessageCount(), "same session cannot append input before the old warning handoff")
		release()
		<-oldDone
		require.Equal(t, http.StatusOK, oldRec.Code)
		require.Equal(t, 1, strings.Count(oldRec.Body.String(), `"budget_warning_id":"stable-id"`))
		next := httptest.NewRecorder()
		post(next)
		require.Equal(t, http.StatusOK, next.Code)
		assert.NotContains(t, next.Body.String(), "stable-id")
	})
}

type gatedPostCompletionRuntime struct {
	*runtime.LocalRuntime

	reached chan struct{}
	release chan struct{}
}

func (r *gatedPostCompletionRuntime) RunStream(ctx context.Context, sess *session.Session) <-chan runtime.Event {
	in := r.LocalRuntime.RunStream(ctx, sess)
	out := make(chan runtime.Event)
	go func() {
		defer close(out)
		for event := range in {
			select {
			case out <- event:
			case <-ctx.Done():
				for range in {
				}
				return
			}
		}
		close(r.reached)
		select {
		case <-r.release:
		case <-ctx.Done():
		}
	}()
	return out
}

func TestRunAgentCompletesDuringOtherSessionColdStartup(t *testing.T) {
	t.Parallel()
	const agentsYAML = `agents:
  root:
    model: offline
    instruction: Reply briefly.
`
	sm, _ := newWarningBudgetManager(t, agentsYAML)

	foregroundReached, foregroundRelease := make(chan struct{}), make(chan struct{})
	startupReached, startupRelease := make(chan struct{}), make(chan struct{})
	completeForeground := sync.OnceFunc(func() { close(foregroundRelease) })
	completeStartup := sync.OnceFunc(func() { close(startupRelease) })

	first := true
	sm.factory.newRuntime = func(ctx context.Context, tm *team.Team, opts ...runtime.Opt) (runtime.Runtime, error) {
		if first {
			first = false
			rt, err := runtime.New(ctx, tm, opts...)
			if err != nil {
				return nil, err
			}
			return &gatedPostCompletionRuntime{LocalRuntime: rt.(*runtime.LocalRuntime), reached: foregroundReached, release: foregroundRelease}, nil
		}
		close(startupReached)
		<-startupRelease
		return runtime.New(ctx, tm, opts...)
	}

	a, err := sm.CreateSession(t.Context(), session.New(session.WithTitle("foreground")))
	require.NoError(t, err)
	b, err := sm.CreateSession(t.Context(), session.New(session.WithTitle("cold startup")))
	require.NoError(t, err)
	srv := NewWithManager(sm, "")
	ctx, cancel := context.WithCancel(t.Context())
	var handlers sync.WaitGroup
	defer func() {
		cancel()
		completeForeground()
		completeStartup()
		handlers.Wait()
	}()
	post := func(id string) (*httptest.ResponseRecorder, <-chan struct{}) {
		req := budgetPostRequest(ctx, id, "Reply offline")
		rec := httptest.NewRecorder()
		done := make(chan struct{})
		handlers.Go(func() {
			defer close(done)
			srv.e.ServeHTTP(rec, req)
		})
		return rec, done
	}
	wait := func(ch <-chan struct{}, what string) {
		t.Helper()
		select {
		case <-ch:
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for %s", what)
		}
	}
	aResponse, aDone := post(a.ID)
	wait(foregroundReached, "the foreground runtime to emit its response")
	bResponse, bDone := post(b.ID)
	wait(startupReached, "the other session's cold startup")
	completeForeground()
	wait(aDone, "the foreground HTTP handler to return before cold startup is released")
	require.Equal(t, http.StatusOK, aResponse.Code)
	require.Contains(t, aResponse.Body.String(), "Offline reply")
	require.NotContains(t, aResponse.Body.String(), foregroundBudgetWarningText)
	select {
	case <-bDone:
		t.Fatal("cold startup returned before its gate was released")
	default:
	}
	completeStartup()
	wait(bDone, "the cold session's HTTP handler to return")
	require.Equal(t, http.StatusOK, bResponse.Code)
	require.Contains(t, bResponse.Body.String(), "Offline reply")
}

type gatedDeleteRun struct {
	fakeRuntime

	entered chan struct{}
	release chan struct{}
}

func (r *gatedDeleteRun) RunStream(context.Context, *session.Session) <-chan runtime.Event {
	out := make(chan runtime.Event)
	close(r.entered)
	go func() {
		<-r.release
		close(out)
	}()
	return out
}

func TestDeleteSessionWaitCompletesDuringOtherSessionColdStartup(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	rc, _ := newAPIRuntimeConfig(t)
	sm := newAPIRuntimeConfigManager(t, rc, fmt.Sprintf(apiRuntimeConfigYAML, rc.ModelsGateway))
	a, err := sm.CreateSession(ctx, session.New(session.WithTitle("deleted")))
	require.NoError(t, err)
	b, err := sm.CreateSession(ctx, session.New(session.WithTitle("cold startup")))
	require.NoError(t, err)
	rt := &gatedDeleteRun{entered: make(chan struct{}), release: make(chan struct{})}
	sm.AttachRuntime(ctx, a.ID, rt, a)
	startupReached, startupRelease := make(chan struct{}), make(chan struct{})
	sm.factory.newRuntime = func(context.Context, *team.Team, ...runtime.Opt) (runtime.Runtime, error) {
		close(startupReached)
		<-startupRelease
		return nil, errors.New("end of gated startup")
	}
	completeRun := sync.OnceFunc(func() { close(rt.release) })
	completeStartup := sync.OnceFunc(func() { close(startupRelease) })
	srv := NewWithManager(sm, "")
	var handlers sync.WaitGroup
	defer func() {
		completeRun()
		completeStartup()
		handlers.Wait()
	}()
	request := func(method, path string) (*httptest.ResponseRecorder, <-chan struct{}) {
		req := httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(`{"messages":[{"role":"user","content":"hello"}]}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		done := make(chan struct{})
		handlers.Go(func() {
			defer close(done)
			srv.e.ServeHTTP(rec, req)
		})
		return rec, done
	}
	wait := func(ch <-chan struct{}, what string) {
		t.Helper()
		select {
		case <-ch:
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for %s", what)
		}
	}
	_, aDone := request(http.MethodPost, "/api/sessions/"+a.ID+"/agent/agent.yaml/root")
	wait(rt.entered, "A's run")
	deleted, deleteDone := request(http.MethodDelete, "/api/sessions/"+a.ID+"?wait=true&timeout=1s")
	require.Eventually(t, func() bool {
		_, ok := sm.deletedSessions.Load(a.ID)
		return ok
	}, 5*time.Second, time.Millisecond, "A's deletion must reach its wait while the stream is active")
	_, bDone := request(http.MethodPost, "/api/sessions/"+b.ID+"/agent/agent.yaml/root")
	wait(startupReached, "B's cold startup")
	completeRun()
	wait(aDone, "A's POST to finish before cold startup is released")
	wait(deleteDone, "A's DELETE to return before cold startup is released")
	require.Equal(t, http.StatusOK, deleted.Code, deleted.Body.String())
	completeStartup()
	wait(bDone, "B to finish")
}
