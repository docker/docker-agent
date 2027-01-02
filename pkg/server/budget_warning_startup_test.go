package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/app"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
	agenttool "github.com/docker/docker-agent/pkg/tools/builtin/agent"
)

// The listener can accept POST before App.Start installs its callback.
func TestAPIBudgetWarningBeforeAppStartup(t *testing.T) {
	sm, requests := newOriginBudgetManager(t, 1)
	sess, err := sm.CreateSession(t.Context(), session.New(session.WithTitle("startup")))
	require.NoError(t, err)
	rtAny, _, tm, err := sm.factory.Build(t.Context(), sess, "agent.yaml", "root", sm.sessionElicitationSink(sess.ID))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, tm.StopToolSets(context.WithoutCancel(t.Context()))) })
	rt := rtAny.(*budgetOriginRuntime)
	// The logical --listen mirror is configured before its App callback exists.
	rt.SetBackgroundBudgetWarningMirroring(true)
	attachment := sm.AttachRuntime(t.Context(), sess.ID, rt, sess)
	srv := NewWithManager(sm, "")
	post := func() *httptest.ResponseRecorder {
		rec := serveBudgetPOST(srv.e, t.Context(), sess.ID, "Reply offline")
		return rec
	}
	require.Equal(t, http.StatusOK, post().Code)
	origin := <-rt.origins
	require.Empty(t, rt.RunAgent(origin, agenttool.RunParams{AgentName: "child", Task: "before app starts", ParentSession: sess}).ErrMsg)
	rec := post()
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, 1, strings.Count(rec.Body.String(), foregroundBudgetWarningText))
	require.Contains(t, rec.Body.String(), `"budget_warning_id"`, "logical API mirror must not depend on callback installation")
	warningID := budgetWarningIDFromSSE(t, rec.Body.String(), foregroundBudgetWarningText)
	require.Contains(t, rec.Body.String(), `"type":"budget_exceeded"`)
	assert.Less(t, strings.Index(rec.Body.String(), foregroundBudgetWarningText), strings.Index(rec.Body.String(), `"type":"budget_exceeded"`))
	assert.NotContains(t, post().Body.String(), foregroundBudgetWarningText)
	// App starts later, as in cmd/root after the HTTP listener is published.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	a := app.New(ctx, rt, sess, app.WithStreamGuard(attachment))
	ready := make(chan struct{})
	attachment.RegisterEventSourceAndWait(func(ctx context.Context, send func(any)) {
		a.SubscribeReliable(ctx, func(msg tea.Msg) {
			if event, ok := msg.(runtime.Event); ok {
				send(event)
			}
		}, app.WithSubscriptionReady(func() { close(ready) }))
	}, ready)
	events := make(chan runtime.Event, 128)
	subReady := make(chan struct{})
	go a.SubscribeReliable(ctx, func(msg tea.Msg) {
		if event, ok := msg.(runtime.Event); ok {
			events <- event
		}
	}, app.WithSubscriptionReady(func() { close(subReady) }))
	<-subReady
	a.Start(ctx)
	// No new local turn is needed to receive the pending startup notification.
	startupTimeout := time.NewTimer(5 * time.Second)
	defer startupTimeout.Stop()
startup:
	for {
		select {
		case event := <-events:
			if warning, ok := event.(*runtime.WarningEvent); ok && warning.IsBudgetWarning() {
				require.Equal(t, warningID, warning.BudgetWarningID)
				break startup
			}
		case <-startupTimeout.C:
			t.Fatal("App did not receive pending warning after startup")
		}
	}
	turnCtx, stop := context.WithCancel(ctx)
	defer stop()
	require.True(t, awaitStreamIdle(attachment.rs, 5*time.Second))
	a.Run(turnCtx, stop, "local follow-up", nil)
	var warnings []*runtime.WarningEvent
	timeout := time.NewTimer(5 * time.Second)
	defer timeout.Stop()
loop:
	for {
		select {
		case event := <-events:
			if warning, ok := event.(*runtime.WarningEvent); ok && warning.IsBudgetWarning() {
				warnings = append(warnings, warning)
			}
			if stopped, ok := event.(*runtime.StreamStoppedEvent); ok && stopped.SessionID == sess.ID {
				break loop
			}
		case <-timeout.C:
			t.Fatal("local App turn did not finish")
		}
	}
	assert.Empty(t, warnings, "the accepted startup notification must not replay")
	require.Eventually(t, func() bool {
		entry, ok := sm.eventLogReg.logs.Load(sess.ID)
		if !ok {
			return false
		}
		entry.log.mu.Lock()
		defer entry.log.mu.Unlock()
		n := 0
		for _, item := range entry.log.backlogLocked(nil) {
			if w, ok := item.event.(*runtime.WarningEvent); ok && w.IsBudgetWarning() && w.BudgetWarningID == warningID {
				n++
			}
		}
		return n == 1
	}, 5*time.Second, time.Millisecond, "GET must record the independent retained notification")
	assert.Empty(t, requests)
}
