package server

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/app"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/team"
	agenttool "github.com/docker/docker-agent/pkg/tools/builtin/agent"
	"github.com/docker/docker-agent/pkg/tui/messages"
)

func TestAPIDeleteBeforeBudgetWarningHandoff(t *testing.T) {
	for _, withWarning := range []bool{false, true} {
		t.Run(map[bool]string{false: "control", true: "warning"}[withWarning], func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				sess := session.New(session.WithTitle("stalled first"))
				events := []runtime.Event{runtime.Warning("ordinary event", "root")}
				if withWarning {
					events = append(events, &runtime.WarningEvent{Type: "warning", SessionID: sess.ID, Message: "threshold", BudgetWarningID: "stable-id"})
				}
				rt := &scriptedStreamRuntime{events: events}
				sm := newTestSessionManager(t, sess, rt)
				sm.streamCoalesceWindow = 50 * time.Millisecond
				a := sm.AttachRuntime(ctx, sess.ID, rt, sess)
				a.rs.budgetWarningMirrored = true
				srv := NewWithManager(sm, "")
				writer := &pausedBudgetHTTPWriter{ResponseRecorder: httptest.NewRecorder(), stalled: make(chan struct{}), release: make(chan struct{})}
				done := startBudgetPost(ctx, srv, writer, sess.ID)
				defer func() {
					close(writer.release)
					<-done
					time.Sleep(100 * time.Millisecond) //nolint:forbidigo // advance virtual synctest clock
					synctest.Wait()
				}()
				<-writer.stalled
				synctest.Wait()
				req := httptest.NewRequestWithContext(ctx, http.MethodDelete, "/api/sessions/"+sess.ID+"?wait=true&timeout=1s", nil)
				rec := httptest.NewRecorder()
				srv.e.ServeHTTP(rec, req)
				t.Log("delete HTTP", rec.Code)
				require.Equal(t, http.StatusOK, rec.Code)
			})
		})
	}
}

// Capture the actual POST-origin context. A background task is allowed to
// outlive this request, just as run_background_agent uses WithoutCancel.
type budgetOriginRuntime struct {
	*runtime.LocalRuntime

	origins chan context.Context
}

func (r *budgetOriginRuntime) RunStream(ctx context.Context, sess *session.Session) <-chan runtime.Event {
	select {
	case r.origins <- context.WithoutCancel(ctx):
	default:
	}
	return r.LocalRuntime.RunStream(ctx, sess)
}

func TestAPIBudgetWarningDoesNotCrossAppAttachment(t *testing.T) {
	for _, claimWhileAway := range []bool{true, false} {
		t.Run(fmt.Sprintf("claim_while_away=%v", claimWhileAway), func(t *testing.T) {
			testAPIBudgetWarningDoesNotCrossAppAttachment(t, claimWhileAway)
		})
	}
}

func testAPIBudgetWarningDoesNotCrossAppAttachment(t *testing.T, claimWhileAway bool) {
	t.Helper()
	sm, requests := newOriginBudgetManager(t, 1)
	first, err := sm.CreateSession(t.Context(), session.New(session.WithTitle("A")))
	require.NoError(t, err)
	a, warnings, stoppedA := attachBudgetApp(t, sm, first)
	cached, ok := sm.runtimeSessions.Load(first.ID)
	require.True(t, ok)
	rt := cached.runtime.(*budgetOriginRuntime)
	srv := NewWithManager(sm, "")
	post := func(sess *session.Session) *httptest.ResponseRecorder {
		rec := serveBudgetPOST(srv.e, t.Context(), sess.ID, "Reply offline")
		return rec
	}
	require.Equal(t, http.StatusOK, post(first).Code)
	origin := <-rt.origins
	// Rebind the same runtime as bindCoordinator does when ReplaceSession
	// switches conversations. The old POST is complete, but its origin lives.
	previous := &RuntimeAttachment{sm: sm, coord: sm.attachmentCoord(), sessionID: first.ID, rs: cached}
	second, err := sm.CreateSession(t.Context(), session.New(session.WithTitle("B")))
	require.NoError(t, err)
	stoppedB, staleRecall := make(chan struct{}, 1), make(chan struct{}, 4)
	gateRelease := make(chan struct{})
	releaseGate := sync.OnceFunc(func() { close(gateRelease) })
	defer releaseGate()
	if claimWhileAway {
		// Let the real attached recall injector enqueue A's recall behind
		// a blocked reliable view before the conversation is retired.
		gateEntered, viewReady := make(chan struct{}), make(chan struct{})
		recallQueued, observerReady := make(chan struct{}), make(chan struct{})
		go a.SubscribeReliable(t.Context(), func(msg tea.Msg) {
			switch event := msg.(type) {
			case messages.SendMsg:
				switch event.Content {
				case "hold view":
					close(gateEntered)
					<-gateRelease
				case "retired recall":
					staleRecall <- struct{}{}
				}
			case *runtime.StreamStoppedEvent:
				if event.SessionID == second.ID {
					stoppedB <- struct{}{}
				}
			}
		}, app.WithSubscriptionReady(func() { close(viewReady) }), app.WithEventMapper(func(msg tea.Msg) tea.Msg {
			switch msg.(type) {
			case messages.SendMsg, *runtime.StreamStoppedEvent:
				return msg
			}
			return nil
		}))
		<-viewReady
		go a.SubscribeObserver(t.Context(), func(msg tea.Msg) {
			if event, ok := msg.(messages.SendMsg); ok && event.Content == "retired recall" && event.Recall {
				close(recallQueued)
			}
		}, func() { close(observerReady) })
		<-observerReady
		a.InjectUserMessage(t.Context(), "hold view")
		budgetReceive(t, gateEntered, 5*time.Second, "view did not enter its gate")
		previous.RegisterRecallInjector(a.InjectRecall)
		require.NoError(t, sm.recallSession(t.Context(), first.ID, runtime.QueuedMessage{Content: "retired recall", Recall: true}))
		budgetReceive(t, recallQueued, 5*time.Second, "attached recall did not enter the event fan-out")
	}
	previous.Detach()
	attachment := sm.AttachRuntimeAfter(t.Context(), second.ID, rt, second, previous)
	a.SetStreamGuard(attachment)
	sourceReady := make(chan struct{})
	attachment.RegisterEventSource(func(ctx context.Context, send func(any)) {
		a.SubscribeReliable(ctx, func(msg tea.Msg) {
			if ev, ok := msg.(runtime.Event); ok {
				send(ev)
			}
		}, app.WithEventLogBudgetWarningAck(), app.WithSubscriptionReady(func() { close(sourceReady) }))
	})
	<-sourceReady
	a.ReplaceSession(t.Context(), second)
	releaseGate()
	// This uses the original HTTP POST context, not B's App context.
	claim := func() {
		require.Empty(t, rt.RunAgent(origin, agenttool.RunParams{AgentName: "child", Task: "late work", ParentSession: first}).ErrMsg)
	}
	if claimWhileAway {
		claim()
		// A local B turn is a deterministic delivery barrier for the App.
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		a.Run(ctx, cancel, "B follow-up", nil)
		budgetReceive(t, stoppedB, 5*time.Second, "B did not finish")
		assert.Empty(t, staleRecall, "A's queued recall must not be delivered to B's view")
		assert.Empty(t, warnings, "A's asynchronous warning must not leak to B's App")
		require.Eventually(t, func() bool {
			entry, ok := sm.eventLogReg.logs.Load(second.ID)
			if !ok {
				return false
			}
			entry.log.mu.Lock()
			defer entry.log.mu.Unlock()
			return slices.ContainsFunc(entry.log.backlogLocked(nil), func(item seqEvent) bool {
				_, ok := item.event.(*runtime.StreamStoppedEvent)
				return ok
			})
		}, 5*time.Second, time.Millisecond)
		entry, ok := sm.eventLogReg.logs.Load(second.ID)
		require.True(t, ok)
		entry.log.mu.Lock()
		logged := entry.log.backlogLocked(nil)
		entry.log.mu.Unlock()
		assert.False(t, slices.ContainsFunc(logged, func(item seqEvent) bool {
			warning, ok := item.event.(*runtime.WarningEvent)
			return ok && warning.Message == foregroundBudgetWarningText
		}), "A's warning must not be logged on B's GET feed")
	}
	// Revisit A. The warning is still owned by the original budget and POST.
	require.True(t, awaitStreamIdle(attachment.rs, 5*time.Second))
	attachment.Detach()
	back := sm.AttachRuntimeAfter(t.Context(), first.ID, rt, first, attachment)
	a.SetStreamGuard(back)
	backReady, sourceStarted, startSource, registered := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
	backGETStopped := make(chan struct{}, 4)
	releaseSource := sync.OnceFunc(func() { close(startSource) })
	defer releaseSource()
	go func() {
		defer close(registered)
		back.RegisterEventSourceAndWait(func(ctx context.Context, send func(any)) {
			close(sourceStarted)
			<-startSource
			a.SubscribeReliable(ctx, func(msg tea.Msg) {
				if ev, ok := msg.(runtime.Event); ok {
					send(ev)
					if event, ok := ev.(*runtime.StreamStoppedEvent); ok && event.SessionID == first.ID {
						backGETStopped <- struct{}{}
					}
				}
			}, app.WithEventLogBudgetWarningAck(), app.WithSubscriptionReady(func() { close(backReady) }))
		}, backReady)
	}()
	<-sourceStarted
	select {
	case <-registered:
		t.Fatal("App owner must not activate before GET subscription registration")
	default:
	}
	releaseSource()
	<-registered
	a.ReplaceSession(t.Context(), first)
	if !claimWhileAway {
		claim()
	}
	// The owner is active and its GET source is ready. A pending local
	// notification should replay without requiring another model turn.
	localWarning := budgetReceive(t, warnings, 5*time.Second, "A App notification was not resumed at owner activation")
	rec := post(first)
	require.Equal(t, http.StatusOK, rec.Code)
	requireBudgetWarningBeforeStop(t, rec.Body.String())
	warningID := budgetWarningIDFromSSE(t, rec.Body.String(), foregroundBudgetWarningText)
	assert.NotContains(t, post(first).Body.String(), foregroundBudgetWarningText)

	// If A was absent when its callback ran, it must still receive the
	// independently retained App notification on its next local turn.
	require.True(t, awaitStreamIdle(back.rs, 5*time.Second))
	localCtx, localCancel := context.WithCancel(t.Context())
	defer localCancel()
	a.Run(localCtx, localCancel, "local A follow-up", nil)
	budgetReceive(t, stoppedA, 5*time.Second, "A local turn did not finish")
	budgetReceive(t, backGETStopped, 5*time.Second, "A GET log did not reach the local turn boundary")
	require.Equal(t, warningID, localWarning.BudgetWarningID)
	assert.Empty(t, warnings, "one local notification, independent of POST")
	require.Eventually(t, func() bool {
		entry, ok := sm.eventLogReg.logs.Load(first.ID)
		if !ok {
			return false
		}
		entry.log.mu.Lock()
		defer entry.log.mu.Unlock()
		count := 0
		for _, item := range entry.log.backlogLocked(nil) {
			if warning, ok := item.event.(*runtime.WarningEvent); ok && warning.BudgetWarningID == warningID {
				count++
			}
		}
		return count == 1
	}, 5*time.Second, time.Millisecond, "GET and POST use the same warning ID")
	assert.Empty(t, requests)
}

func TestAPIBudgetWarningDetachWhileFlushing(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprintf("flush_failure=%v", fail), func(t *testing.T) {
			testAPIBudgetWarningDetachWhileFlushing(t, fail)
		})
	}
}

func testAPIBudgetWarningDetachWhileFlushing(t *testing.T, fail bool) {
	t.Helper()
	sm, sess, rt, attachment, awaitSpent := newAttachedForegroundBudget(t)
	srv := NewWithManager(sm, "")
	writer := newStalledBudgetWriter(foregroundBudgetWarningText, fail)
	postDone := startBudgetPost(t.Context(), srv, writer, sess.ID)
	release := sync.OnceFunc(func() { close(writer.release) })
	defer func() {
		release()
		<-postDone
	}()
	select {
	case <-writer.started:
	case <-time.After(5 * time.Second):
		t.Fatal("attached POST did not reach the warning flush")
	}
	model := awaitSpent()

	second, err := sm.CreateSession(t.Context(), session.New(session.WithTitle("B")))
	require.NoError(t, err)
	attachment.Detach()
	b := sm.AttachRuntimeAfter(t.Context(), second.ID, rt, second, attachment)
	require.True(t, awaitStreamIdle(b.rs, 2*time.Second), "retired warning flush must not keep the next attachment busy")
	post := func(sess *session.Session) *httptest.ResponseRecorder {
		rec := serveBudgetPOST(srv.e, t.Context(), sess.ID, "continue")
		return rec
	}
	bRec := post(second)
	require.Equal(t, http.StatusOK, bRec.Code)
	assert.NotContains(t, bRec.Body.String(), foregroundBudgetWarningText)
	select {
	case <-postDone:
		t.Fatal("old writer was not stalled")
	default:
	}
	require.True(t, awaitStreamIdle(b.rs, 2*time.Second))
	b.Detach()
	sm.AttachRuntimeAfter(t.Context(), sess.ID, rt, sess, b)
	before := sess.MessageCount()
	overlap := post(sess)
	require.Equal(t, http.StatusConflict, overlap.Code)
	require.Equal(t, before, sess.MessageCount(), "busy POST must not append input")
	require.EqualValues(t, 2, model.calls.Load())
	release()
	<-postDone
	next := post(sess)
	require.Equal(t, http.StatusOK, next.Code)
	require.Contains(t, next.Body.String(), `"type":"budget_exceeded"`)
	if fail {
		requireBudgetWarningBeforeStop(t, next.Body.String())
	} else {
		assert.NotContains(t, next.Body.String(), foregroundBudgetWarningText, "late successful flush must acknowledge the retained receipt")
	}
	assert.NotContains(t, post(sess).Body.String(), foregroundBudgetWarningText)
}

// Simulate a just-retired event pump whose subscriber has not yet exited.
// The real warning for B must not be appended to A by that stale pump.
func TestAPIBudgetWarningStaleGETSourceDoesNotCrossOwner(t *testing.T) {
	const agentsYAML = warningBudgetDelegated
	sm, requests := newDelegatedBudgetManager(t, agentsYAML)
	first, err := sm.CreateSession(t.Context(), session.New(session.WithTitle("A")))
	require.NoError(t, err)
	rtAny, _, tm, err := sm.factory.Build(t.Context(), first, "agent.yaml", "root", sm.sessionElicitationSink(first.ID))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, tm.StopToolSets(context.WithoutCancel(t.Context()))) })
	rt := rtAny.(*runtime.LocalRuntime)
	old := sm.AttachRuntime(t.Context(), first.ID, rt, first)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	a := app.New(ctx, rt, first, app.WithStreamGuard(old))
	a.Start(ctx)
	staleObserved := make(chan *runtime.WarningEvent, 1)
	register := func(attachment *RuntimeAttachment, stale bool) {
		ready := make(chan struct{})
		attachment.RegisterEventSourceAndWait(func(ctx context.Context, send func(any)) {
			a.SubscribeReliable(ctx, func(msg tea.Msg) {
				if event, ok := msg.(runtime.Event); ok {
					send(event)
					if warning, ok := event.(*runtime.WarningEvent); ok && warning.IsBudgetWarning() && stale {
						staleObserved <- warning
					}
				}
			}, app.WithSubscriptionReady(func() { close(ready) }))
		}, ready)
	}
	register(old, true)
	firstUsage := lastAPIBudgetUsage(t, runAPIBudgetTurn(t, sm, first.ID, "root"))
	require.EqualValues(t, 150, firstUsage.Budgets[0].Tokens)
	second, err := sm.CreateSession(t.Context(), session.New(session.WithTitle("B")))
	require.NoError(t, err)
	a.ReplaceSession(ctx, second)
	// Leave the old event pump subscribed deliberately to model delayed
	// subscriber cleanup. Its final session-log boundary must reject B.
	b := sm.AttachRuntimeAfter(ctx, second.ID, rt, second, old)
	a.SetStreamGuard(b)
	register(b, false)
	require.Empty(t, rt.RunAgent(ctx, agenttool.RunParams{AgentName: "child", Task: "B work", ParentSession: second}).ErrMsg)
	var observedID string
	select {
	case warning := <-staleObserved:
		require.Equal(t, second.ID, warning.BudgetWarningOwner(), "stale source really received B's local notification")
		observedID = warning.BudgetWarningID
	case <-time.After(5 * time.Second):
		t.Fatal("stale source was not exercised")
	}
	count := func(id string) int {
		entry, ok := sm.eventLogReg.logs.Load(id)
		require.True(t, ok)
		entry.log.mu.Lock()
		defer entry.log.mu.Unlock()
		n := 0
		for _, item := range entry.log.backlogLocked(nil) {
			if warning, ok := item.event.(*runtime.WarningEvent); ok && warning.IsBudgetWarning() {
				n++
			}
		}
		return n
	}
	require.Equal(t, 0, count(first.ID), "A GET must not receive B warning")
	require.Eventually(t, func() bool { return count(second.ID) == 1 }, 5*time.Second, time.Millisecond)
	srv := NewWithManager(sm, "")
	rec := serveBudgetPOST(srv.e, ctx, second.ID, "continue")
	require.Equal(t, http.StatusOK, rec.Code)
	body := rec.Body.String()
	require.Equal(t, 1, strings.Count(body, foregroundBudgetWarningText))
	require.Equal(t, observedID, budgetWarningIDFromSSE(t, body, foregroundBudgetWarningText))
	require.Contains(t, body, `"type":"budget_exceeded"`)
	require.Less(t, strings.Index(body, foregroundBudgetWarningText), strings.Index(body, `"type":"budget_exceeded"`))
	old.Detach()
	b.Detach()
	assert.Empty(t, requests)
}

// A source may be retired before it reaches its ready callback. This must
// not block an App session change or start a stale event pump.
func TestBudgetWarningGETRegistrationWaitEndsOnRetirement(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sess := session.New(session.WithTitle("retiring source"))
		rt := &scriptedStreamRuntime{}
		sm := newTestSessionManager(t, sess, rt)
		attachment := sm.AttachRuntime(t.Context(), sess.ID, rt, sess)
		entered, ready, returned := make(chan struct{}), make(chan struct{}), make(chan struct{})
		go func() {
			defer close(returned)
			attachment.RegisterEventSourceAndWait(func(ctx context.Context, _ func(any)) {
				close(entered)
				<-ctx.Done()
			}, ready)
		}()
		<-entered
		synctest.Wait()
		select {
		case <-returned:
			t.Fatal("registration unexpectedly returned without readiness")
		default:
		}
		attachment.Detach()
		<-returned
		attachment.RegisterEventSourceAndWait(func(context.Context, func(any)) {
			t.Error("retired attachment started another event source")
		}, ready)
	})
}

func TestAPIBudgetWarningSurvivesIdleRuntimeReplacement(t *testing.T) {
	const agentsYAML = warningBudgetDelegated
	for _, tc := range []struct {
		name       string
		fresh      bool
		claimAfter bool
		deleted    bool
		postOnly   bool
	}{
		{name: "same_runtime"},
		{name: "fresh_runtime", fresh: true},
		{name: "claim_after_detach", fresh: true, claimAfter: true},
		{name: "claim_after_delete", fresh: true, claimAfter: true, deleted: true},
		{name: "post_only_same_runtime", postOnly: true},
		{name: "post_only_fresh_runtime", fresh: true, postOnly: true},
		{name: "post_only_claim_after_detach", fresh: true, claimAfter: true, postOnly: true},
		{name: "post_only_claim_after_delete", fresh: true, claimAfter: true, deleted: true, postOnly: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			rc, _ := newAPIRuntimeConfig(t)
			sm := newAPIRuntimeConfigManager(t, rc, agentsYAML+fmt.Sprintf(apiBudgetModelsYAML, rc.ModelsGateway))
			builds := 0
			sm.factory.newRuntime = func(ctx context.Context, tm *team.Team, opts ...runtime.Opt) (runtime.Runtime, error) {
				builds++
				for _, name := range []string{"root", "child"} {
					a, err := tm.Agent(name)
					if err != nil {
						return nil, err
					}
					if builds == 1 {
						a.SetModelOverride(&apiBudgetDelegatingModel{Provider: a.Model(ctx)})
					} else {
						a.SetModelOverride(&tinyBudgetModel{Provider: a.Model(ctx)})
					}
				}
				rt, err := runtime.New(ctx, tm, opts...)
				if err != nil {
					return nil, err
				}
				t.Cleanup(func() {
					require.NoError(t, rt.Close())
					require.NoError(t, tm.StopToolSets(context.WithoutCancel(t.Context())))
				})
				return &budgetOriginRuntime{LocalRuntime: rt.(*runtime.LocalRuntime), origins: make(chan context.Context, 4)}, nil
			}
			sess, err := sm.CreateSession(ctx, session.New(session.WithTitle("idle warning")))
			require.NoError(t, err)
			old, _, _, err := sm.factory.Build(ctx, sess, "agent.yaml", "root", sm.sessionElicitationSink(sess.ID))
			require.NoError(t, err)
			rt := old.(*budgetOriginRuntime)
			attachment := sm.AttachRuntime(ctx, sess.ID, rt, sess)
			localCtx, stopLocal := context.WithCancel(ctx)
			defer stopLocal()
			local := make(chan *runtime.WarningEvent, 4)
			if tc.postOnly {
				require.False(t, sm.HasEventSource(sess.ID), "POST-only embedder has no GET source")
				require.False(t, attachment.rs.budgetWarningMirrored)
			} else {
				rt.SetBackgroundBudgetWarningMirroring(true)
				view := app.New(localCtx, rt, sess, app.WithStreamGuard(attachment))
				ready := make(chan struct{})
				attachment.RegisterEventSourceAndWait(func(eventCtx context.Context, send func(any)) {
					view.SubscribeReliable(eventCtx, func(msg tea.Msg) {
						if event, ok := msg.(runtime.Event); ok {
							send(event)
							if w, ok := event.(*runtime.WarningEvent); ok && w.IsBudgetWarning() {
								local <- w
							}
						}
					}, app.WithSubscriptionReady(func() { close(ready) }))
				}, ready)
				view.Start(localCtx)
			}
			srv := NewWithManager(sm, "")
			post := func() string {
				rec := serveBudgetPOST(srv.e, ctx, sess.ID, "continue")
				require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
				return rec.Body.String()
			}
			require.NotContains(t, post(), foregroundBudgetWarningText)
			origin := <-rt.origins
			if tc.claimAfter {
				attachment.Detach()
				stopLocal()
			}
			if tc.deleted {
				require.NoError(t, sm.DeleteSession(ctx, sess.ID))
			}
			// The first POST already returned. A real detached child claims
			// the threshold for its original logical conversation.
			require.Empty(t, rt.RunAgent(origin, agenttool.RunParams{AgentName: "child", Task: "late work", ParentSession: sess}).ErrMsg)
			if tc.deleted {
				// Definitive deletion cannot leave an orphan warning in the
				// manager or the retired runtime.
				sm.runStateMu.Lock()
				_, retained := sm.postRuns[sess.ID]
				sm.runStateMu.Unlock()
				require.False(t, retained)
				require.Empty(t, rt.TakePOSTBudgetWarnings(sess.ID))
				return
			}
			var id string
			if !tc.claimAfter && !tc.postOnly {
				select {
				case warning := <-local:
					id = warning.BudgetWarningID
				case <-time.After(5 * time.Second):
					t.Fatal("idle warning did not reach the App/GET source")
				}
				require.NotEmpty(t, id)
			}
			if tc.fresh && !tc.claimAfter {
				attachment.Detach()
				stopLocal()
			}
			response := post()
			if tc.fresh {
				require.Equal(t, 2, builds)
			} else {
				require.Equal(t, 1, builds)
			}
			require.Equal(t, 1, strings.Count(response, foregroundBudgetWarningText))
			if id != "" {
				require.Equal(t, 1, strings.Count(response, id), "the POST copy retains the local notification's identity")
			}
			require.NotContains(t, post(), foregroundBudgetWarningText)
			if !tc.fresh {
				attachment.Detach()
			}
		})
	}
}

func TestRunSessionDetachedBudgetWarning(t *testing.T) {
	for _, usePOST := range []bool{false, true} {
		t.Run(fmt.Sprintf("retry_via_POST=%t", usePOST), func(t *testing.T) {
			ctx := t.Context()
			sm, _ := newOriginBudgetManager(t, 4)
			sess, err := sm.CreateSession(ctx, session.New(session.WithTitle("direct background warning")))
			require.NoError(t, err)
			first := lastAPIBudgetUsage(t, runAPIBudgetTurn(t, sm, sess.ID, "root"))
			require.EqualValues(t, 150, first.Budgets[0].Tokens)
			rs, ok := sm.runtimeSessions.Load(sess.ID)
			require.True(t, ok)
			rt := rs.runtime.(*budgetOriginRuntime)
			origin := <-rt.origins
			require.Empty(t, rt.RunAgent(origin, agenttool.RunParams{AgentName: "child", Task: "late work", ParentSession: sess}).ErrMsg)

			// The manager's independent GET feed is already notified, even
			// for a caller that has never constructed an HTTP server.
			pe, ok := sm.eventLogReg.logs.Load(sess.ID)
			require.True(t, ok)
			pe.log.mu.Lock()
			var id string
			for _, item := range pe.log.backlogLocked(nil) {
				if warning, ok := item.event.(*runtime.WarningEvent); ok && warning.IsBudgetWarning() {
					id = warning.BudgetWarningID
				}
			}
			pe.log.mu.Unlock()
			require.NotEmpty(t, id)

			direct := func(expectWarning bool) {
				events := runAPIBudgetTurn(t, sm, sess.ID, "root")
				requireAPIBudgetStop(t, events, "root", "run", "max_tokens")
				warningIndex, stopIndex, count := -1, -1, 0
				for i, event := range events {
					switch event := event.(type) {
					case *runtime.WarningEvent:
						if event.IsBudgetWarning() {
							require.Equal(t, id, event.BudgetWarningID)
							count++
							warningIndex = i
						}
					case *runtime.BudgetExceededEvent:
						stopIndex = i
					}
				}
				if expectWarning {
					require.Equal(t, 1, count)
					require.Less(t, warningIndex, stopIndex)
				} else {
					require.Zero(t, count)
				}
			}
			if !usePOST {
				direct(true)
				direct(false)
				return
			}

			// A direct-origin pending warning can instead be offered to an
			// actual POST. If its SSE write fails, only a POST may retry it.
			srv := NewWithManager(sm, "")
			post := func(ctx context.Context, writer http.ResponseWriter) {
				req := budgetPostRequest(ctx, sess.ID, "continue")
				srv.e.ServeHTTP(writer, req)
			}
			spent := make(chan struct{})
			close(spent)
			postCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			failed := &foregroundBudgetWarningWriter{ResponseRecorder: httptest.NewRecorder(), spent: spent, cancel: cancel, failBeforeWrite: true}
			post(postCtx, failed)
			require.True(t, failed.triggered)
			require.True(t, failed.hadMirrorID)
			require.Eventually(t, func() bool {
				sm.runStateMu.Lock()
				defer sm.runStateMu.Unlock()
				state := sm.postRuns[sess.ID]
				return state != nil && !state.busy()
			}, 5*time.Second, time.Millisecond)
			direct(false)
			rec := httptest.NewRecorder()
			post(ctx, rec)
			require.Equal(t, http.StatusOK, rec.Code)
			body := rec.Body.String()
			require.Equal(t, 1, strings.Count(body, foregroundBudgetWarningText))
			require.Equal(t, id, budgetWarningIDFromSSE(t, body, foregroundBudgetWarningText))
			require.Contains(t, body, `"type":"budget_exceeded"`)
			require.Less(t, strings.Index(body, foregroundBudgetWarningText), strings.Index(body, `"type":"budget_exceeded"`))
			repeat := httptest.NewRecorder()
			post(ctx, repeat)
			require.NotContains(t, repeat.Body.String(), foregroundBudgetWarningText)
		})
	}
}

// newOriginBudgetManager records the real owning context for late background
// work. Local-only, listen/rebind, and delayed startup scenarios share setup.
func newOriginBudgetManager(t *testing.T, originBuffer int) (*SessionManager, <-chan apiRuntimeProviderRequest) {
	t.Helper()
	const agentsYAML = warningBudgetDelegated
	sm, requests := newWarningBudgetManager(t, agentsYAML)
	sm.factory.newRuntime = func(ctx context.Context, tm *team.Team, opts ...runtime.Opt) (runtime.Runtime, error) {
		if err := setBudgetDelegatingModels(ctx, tm, "root", "child"); err != nil {
			return nil, err
		}
		rt, err := runtime.New(ctx, tm, opts...)
		if err != nil {
			return nil, err
		}
		return &budgetOriginRuntime{LocalRuntime: rt.(*runtime.LocalRuntime), origins: make(chan context.Context, originBuffer)}, nil
	}
	return sm, requests
}
