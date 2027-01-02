package server

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/config"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/team"
)

type stalledBudgetWarningWriter struct {
	*httptest.ResponseRecorder

	started        chan struct{}
	release        chan struct{}
	warningWritten bool
	warningText    string
	fail           bool
}

func (w *stalledBudgetWarningWriter) Write(p []byte) (int, error) {
	w.warningWritten = strings.Contains(string(p), w.warningText)
	return w.ResponseRecorder.Write(p)
}

func (w *stalledBudgetWarningWriter) FlushError() error {
	if w.warningWritten {
		close(w.started)
		<-w.release
	}
	w.Flush()
	if w.warningWritten && w.fail {
		return io.ErrClosedPipe
	}
	return nil
}

func newStalledBudgetWriter(text string, fail bool) *stalledBudgetWarningWriter {
	return &stalledBudgetWarningWriter{
		ResponseRecorder: httptest.NewRecorder(),
		started:          make(chan struct{}),
		release:          make(chan struct{}),
		warningText:      text,
		fail:             fail,
	}
}

func startBudgetPost(ctx context.Context, srv *Server, writer http.ResponseWriter, sessionID string) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		srv.e.ServeHTTP(writer, budgetPostRequest(ctx, sessionID, "continue"))
	}()
	return done
}

func TestRunAgentDeleteDoesNotWaitForBudgetWarningFlush(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		sess := session.New(session.WithTitle("delete while flushing"))
		warning := &runtime.WarningEvent{Type: "warning", SessionID: sess.ID, Message: "budget warning", BudgetWarningID: "delete-id"}
		fake := &scriptedStreamRuntime{events: []runtime.Event{warning}}
		sm := newTestSessionManager(t, sess, fake)
		rs, ok := sm.runtimeSessions.Load(sess.ID)
		require.True(t, ok)
		rs.budgetWarningMirrored = true
		srv := NewWithManager(sm, "")
		writer := newStalledBudgetWriter(`"budget_warning_id":"delete-id"`, false)
		postDone := startBudgetPost(t.Context(), srv, writer, sess.ID)
		defer func() {
			close(writer.release)
			<-postDone
			// Let the manager's stopped-session polling cleanup finish.
			time.Sleep(100 * time.Millisecond) //nolint:forbidigo // synctest advances virtual time to the cleanup ticker.
			synctest.Wait()
		}()
		<-writer.started
		req := httptest.NewRequestWithContext(t.Context(), http.MethodDelete, "/api/sessions/"+sess.ID+"?wait=true&timeout=1s", nil)
		rec := httptest.NewRecorder()
		srv.e.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	})
}

// The attached runtime has no API mirror ID and its lifetime is owned by the
// embedding app. The POST writer must not prevent deletion from stopping it.
func TestRunAgentDeleteAttachedDoesNotWaitForBudgetWarningFlush(t *testing.T) {
	t.Parallel()
	sm, sess, _, attachment, awaitSpent := newAttachedForegroundBudget(t)
	srv := NewWithManager(sm, "")
	writer := newStalledBudgetWriter(foregroundBudgetWarningText, false)
	postDone := startBudgetPost(t.Context(), srv, writer, sess.ID)
	defer func() {
		close(writer.release)
		<-postDone
	}()
	select {
	case <-writer.started:
	case <-time.After(5 * time.Second):
		t.Fatal("attached POST did not reach the warning flush")
	}
	awaitSpent()

	req := httptest.NewRequestWithContext(t.Context(), http.MethodDelete, "/api/sessions/"+sess.ID+"?wait=true&timeout=2s", nil)
	rec := httptest.NewRecorder()
	srv.e.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.True(t, attachment.Deleted())
	// The writer is still blocked until this test returns.
	select {
	case <-postDone:
		t.Fatal("POST unexpectedly finished before the writer was released")
	default:
	}
}

// newAttachedForegroundBudget starts a real, seeded attached runtime used by
// both deletion and retirement tests.
func newAttachedForegroundBudget(t *testing.T) (*SessionManager, *session.Session, runtime.Runtime, *RuntimeAttachment, func() *apiBudgetDelegatingModel) {
	t.Helper()
	const agentsYAML = warningBudgetSingle
	rc, requests := newAPIRuntimeConfig(t)
	sm := newAPIRuntimeConfigManager(t, rc, agentsYAML+fmt.Sprintf(apiBudgetModelsYAML, rc.ModelsGateway))
	spent := make(chan struct{})
	var model *apiBudgetDelegatingModel
	sm.factory.newRuntime = func(ctx context.Context, tm *team.Team, opts ...runtime.Opt) (runtime.Runtime, error) {
		a, err := tm.Agent("root")
		if err != nil {
			return nil, err
		}
		model = &apiBudgetDelegatingModel{Provider: a.Model(ctx)}
		a.SetModelOverride(model)
		rt, err := runtime.New(ctx, tm, opts...)
		if err != nil {
			return nil, err
		}
		return &foregroundBudgetWarningRuntime{LocalRuntime: rt.(*runtime.LocalRuntime), spent: spent}, nil
	}
	sess, err := sm.CreateSession(t.Context(), session.New(session.WithTitle("delete attached while flushing")))
	require.NoError(t, err)
	rt, _, tm, err := sm.factory.Build(t.Context(), sess, "agent.yaml", "root", sm.sessionElicitationSink(sess.ID))
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, rt.Close())
		require.NoError(t, tm.StopToolSets(context.WithoutCancel(t.Context())))
	})
	attachment := sm.AttachRuntime(t.Context(), sess.ID, rt, sess)
	first := lastAPIBudgetUsage(t, runAPIBudgetTurn(t, sm, sess.ID, "root"))
	require.Len(t, first.Budgets, 1)
	require.EqualValues(t, 150, first.Budgets[0].Tokens)

	initialModel := model
	return sm, sess, rt, attachment, func() *apiBudgetDelegatingModel {
		t.Helper()
		budgetReceive(t, spent, 5*time.Second, "attached runtime did not finish spending")
		require.EqualValues(t, 2, initialModel.calls.Load())
		require.Empty(t, requests, "all calls use the scripted model")
		return initialModel
	}
}

// A session that never ran needs only the existing authoritative deletion
// fact; no POST queue or second tombstone is created.
func TestBudgetWarningOrdinaryDeletionUsesAuthoritativeTombstone(t *testing.T) {
	store := session.NewInMemorySessionStore()
	sm := NewSessionManager(t.Context(), nil, store, 0, &config.RuntimeConfig{})
	for range 100 {
		sess := session.New()
		require.NoError(t, store.AddSession(t.Context(), sess))
		require.NoError(t, sm.DeleteSession(t.Context(), sess.ID))
	}
	require.Equal(t, 100, sm.eventLogReg.deleted.Length())
	require.Empty(t, sm.postRuns)
}

type deletionGateRuntime struct {
	fakeRuntime

	entered, release chan struct{}
}

func (r *deletionGateRuntime) OnBackgroundEvent(handler func(runtime.Event)) {
	if handler == nil {
		close(r.entered)
		<-r.release
	}
}

// Freeze real deletion after the POST state is removed but before dropEventLog
// completes. An old producer cannot recreate A, nor block B's independent
// delivery while the manager is held by A's teardown.
func TestBudgetWarningDeletionFactPrecedesLogDrop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, b := session.New(), session.New()
		rt := &deletionGateRuntime{entered: make(chan struct{}), release: make(chan struct{})}
		sm := newTestSessionManager(t, a, rt)
		require.NoError(t, sm.sessionStore.AddSession(t.Context(), b))
		warning := func(id string) *runtime.WarningEvent {
			return &runtime.WarningEvent{SessionID: id, Message: "warning", BudgetWarningID: id}
		}
		require.True(t, sm.retainPOSTWarningFor(a.ID, nil, warning(a.ID)))
		done := make(chan error, 1)
		go func() { done <- sm.DeleteSession(t.Context(), a.ID) }()
		release := sync.OnceFunc(func() { close(rt.release) })
		defer release()
		<-rt.entered
		_, deleted := sm.eventLogReg.deleted.Load(a.ID)
		require.True(t, deleted, "the authoritative deletion fact precedes teardown I/O")
		require.True(t, sm.retainPOSTWarningFor(a.ID, nil, warning(a.ID)), "late producer discards A's delivery")
		require.True(t, sm.retainPOSTWarningFor(b.ID, nil, warning(b.ID)), "independent B can retain without manager lock")
		sm.runStateMu.Lock()
		aState, bState := sm.postRuns[a.ID], sm.postRuns[b.ID]
		sm.runStateMu.Unlock()
		require.Nil(t, aState)
		require.NotNil(t, bState)
		require.Len(t, bState.pending, 1)
		release()
		require.NoError(t, <-done)
		require.NoError(t, sm.DeleteSession(t.Context(), b.ID))
		require.Equal(t, 2, sm.eventLogReg.deleted.Length())
		require.Empty(t, sm.postRuns)
	})
}

// A configured runtime registers its warnings before buffering their stream markers.
type claimingScriptRuntime struct {
	scriptedStreamRuntime

	handoff     func(*runtime.WarningEvent) bool
	reserveOnly *runtime.WarningEvent
	pending     *runtime.WarningEvent
}

func (r *claimingScriptRuntime) OnRetainedPOSTBudgetWarning(handoff func(*runtime.WarningEvent) bool) {
	r.handoff = handoff
	// Match LocalRuntime.OnRetainedPOSTBudgetWarning's registration drain:
	// a successfully handed-off pending warning no longer emits a marker.
	if r.pending != nil && handoff(r.pending) {
		r.pending = nil
	}
}

func (r *claimingScriptRuntime) RunStream(ctx context.Context, sess *session.Session) <-chan runtime.Event {
	for _, event := range r.events {
		if warning, ok := event.(*runtime.WarningEvent); ok && r.handoff != nil {
			r.handoff(warning)
		}
	}
	if r.reserveOnly != nil {
		if !r.handoff(r.reserveOnly) {
			r.pending = r.reserveOnly
		}
		r.reserveOnly = nil
	}
	return r.scriptedStreamRuntime.RunStream(ctx, sess)
}

func TestRunAgentRetainedBudgetWarningPreservesFIFOAfterFailedWriter(t *testing.T) {
	t.Run("buffered-marker", func(t *testing.T) { testRetainedBudgetWarningFIFO(t, false) })
	t.Run("rebind-before-marker", func(t *testing.T) { testRetainedBudgetWarningFIFO(t, true) })
}

func testRetainedBudgetWarningFIFO(t *testing.T, rebind bool) {
	t.Helper()
	ctx := t.Context()
	sess := session.New(session.WithTitle("fifo control"))
	first := &runtime.WarningEvent{Type: "warning", SessionID: sess.ID, Message: "fifo-first-warning", BudgetWarningID: "fifo-w1"}
	second := &runtime.WarningEvent{Type: "warning", SessionID: sess.ID, Message: "fifo-second-warning", BudgetWarningID: "fifo-w2"}
	third := &runtime.WarningEvent{Type: "warning", SessionID: sess.ID, Message: "fifo-third-warning", BudgetWarningID: "fifo-w3"}
	rt := &claimingScriptRuntime{scriptedStreamRuntime: scriptedStreamRuntime{events: []runtime.Event{first, second}}}
	if rebind {
		rt.events = []runtime.Event{first}
		rt.reserveOnly = second
	}
	sm := newTestSessionManager(t, sess, rt)
	a := sm.AttachRuntime(ctx, sess.ID, rt, sess)
	a.rs.budgetWarningMirrored = true
	srv := NewWithManager(sm, "")
	writer := newStalledBudgetWriter(first.Message, true)
	done := startBudgetPost(ctx, srv, writer, sess.ID)
	release := sync.OnceFunc(func() { close(writer.release) })
	defer func() { release(); <-done }()
	select {
	case <-writer.started:
	case <-time.After(5 * time.Second):
		t.Fatal("first warning never reached actual POST writer")
	}
	// W2's stream marker is still buffered while W1's real SSE writer
	// is stalled. A retired producer claims W3 before the old run drains.
	require.False(t, sm.retainPOSTWarning(a.rs, second), "re-offer while waiting must retain the existing reservation and marker")
	require.True(t, sm.retainPOSTWarningFor(sess.ID, nil, third), "retired source must retain later warning")
	if rebind {
		// Rebinding the same runtime transfers its still-pending warning
		// through the actual manager registrar, not the old POST stream.
		replacement := sm.AttachRuntime(ctx, sess.ID, rt, sess)
		replacement.rs.budgetWarningMirrored = true
		require.Nil(t, rt.pending, "successful registration must transfer the pending copy")
	}
	release()
	<-done
	require.True(t, awaitStreamIdle(a.rs, 5*time.Second), "prior POST must have ended")
	require.Eventually(t, func() bool { return !sm.postRunBusy(sess.ID) }, 5*time.Second, time.Millisecond, "prior logical POST ownership must be released")
	// The same runtime may offer its retained warning again on rebind.
	// It still owns precisely the original queue position.
	warningCopy := *second
	require.True(t, sm.retainPOSTWarning(a.rs, &warningCopy))
	rt.events = nil
	next := serveBudgetPOST(srv.e, ctx, sess.ID, "continue")
	require.Equal(t, http.StatusOK, next.Code, next.Body.String())
	body := next.Body.String()
	require.Equal(t, 1, strings.Count(body, first.Message), body)
	require.Equal(t, 1, strings.Count(body, second.Message), body)
	require.Equal(t, 1, strings.Count(body, third.Message), body)
	t.Logf("replay offsets: %d, %d, %d", strings.Index(body, first.Message), strings.Index(body, second.Message), strings.Index(body, third.Message))
	require.Less(t, strings.Index(body, first.Message), strings.Index(body, second.Message), "reconnect must preserve existing pending queue order")
	require.Less(t, strings.Index(body, second.Message), strings.Index(body, third.Message), "buffered claim must precede the later retired claim")
	after := serveBudgetPOST(srv.e, ctx, sess.ID, "continue")
	require.NotContains(t, after.Body.String(), first.Message)
	require.NotContains(t, after.Body.String(), second.Message)
	require.NotContains(t, after.Body.String(), third.Message)
}
