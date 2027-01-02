package app

import (
	"context"
	"testing"
	"testing/synctest"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tools"
)

func TestReplacementDiscardsOldThrottledContentAndLateStop(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		a := New(ctx, &mockRuntime{}, session.New())
		var got []tea.Msg
		ready := make(chan struct{})
		go a.SubscribeReliable(ctx, func(msg tea.Msg) { got = append(got, msg) }, WithSubscriptionReady(func() { close(ready) }))
		<-ready
		oldCtx := a.events.eventContext(ctx)
		a.sendEvent(oldCtx, runtime.AgentChoice("root", a.session.ID, "OLD-ANSWER", "old"))
		synctest.Wait()
		require.Empty(t, got, "fixture must leave text in the throttle buffer")
		a.ReplaceSession(ctx, session.New())
		a.sendEvent(context.WithoutCancel(oldCtx), runtime.StreamStopped("old-session", "root", "canceled"))
		want := runtime.AgentChoice("root", a.session.ID, "NEW-ANSWER", "new")
		a.sendEvent(ctx, want)
		a.sendEvent(ctx, runtime.StreamStopped(a.session.ID, "root", "normal"))
		synctest.Wait()
		require.Len(t, got, 2)
		require.Same(t, want, got[0])
		require.Equal(t, "normal", got[1].(*runtime.StreamStoppedEvent).Reason)
	})
}

func TestRetireEventsDiscardsRawAndThrottledDeliveries(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		a := New(ctx, &mockRuntime{}, session.New())
		oldCtx := a.events.eventContext(ctx)
		a.sendEvent(oldCtx, runtime.AgentChoice("root", a.session.ID, "RAW-OLD-ANSWER", "old"))
		a.RetireEvents()
		var got []tea.Msg
		ready := make(chan struct{})
		go a.SubscribeReliable(ctx, func(msg tea.Msg) { got = append(got, msg) }, WithSubscriptionReady(func() { close(ready) }))
		<-ready
		synctest.Wait()
		marker := runtime.StreamStopped(a.session.ID, "root", "normal")
		a.sendEvent(ctx, marker)
		synctest.Wait()
		require.Equal(t, []tea.Msg{marker}, got)
	})
}

func TestRoutingRetainsOriginWhenRetirementRacesMapping(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		a := New(ctx, &mockRuntime{}, session.New())
		mapping := make(chan struct{})
		resume := make(chan struct{})
		ready := make(chan struct{})
		type delivery struct{ generation uint64 }
		var got []tea.Msg
		go a.SubscribeReliable(ctx, func(msg tea.Msg) { got = append(got, msg) }, WithSubscriptionReady(func() { close(ready) }), WithGenerationEventMapper(func(_ tea.Msg, generation uint64) tea.Msg {
			close(mapping)
			select {
			case <-resume:
			case <-ctx.Done():
				return nil
			}
			return delivery{generation: generation}
		}))
		<-ready
		a.sendEvent(ctx, runtime.StreamStopped(a.session.ID, "root", "normal"))
		<-mapping
		a.RetireEvents()
		close(resume)
		synctest.Wait()
		require.Len(t, got, 1)
		require.False(t, a.IsEventGeneration(got[0].(delivery).generation), "the consumer must reject an event accepted just before retirement")
	})
}

type contextualEventsRuntime struct {
	mockRuntime

	background  func(context.Context, runtime.Event)
	elicitation func(context.Context, runtime.Event)
	warning     func(context.Context, *runtime.WarningEvent) bool
}

func (r *contextualEventsRuntime) OnBackgroundEventWithContext(handler func(context.Context, runtime.Event)) {
	r.background = handler
}

func (r *contextualEventsRuntime) OnBackgroundBudgetWarning(handler func(context.Context, *runtime.WarningEvent) bool) {
	r.warning = handler
}

func (r *contextualEventsRuntime) OnElicitationRequestWithContext(handler func(context.Context, runtime.Event)) {
	r.elicitation = handler
}

func TestDetachedCallbacksKeepOriginAcrossReplacement(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		rt := &contextualEventsRuntime{}
		a := New(ctx, rt, session.New(session.WithID("old")))
		a.Start(ctx)
		var got []tea.Msg
		ready := make(chan struct{})
		go a.SubscribeReliable(ctx, func(msg tea.Msg) { got = append(got, msg) }, WithSubscriptionReady(func() { close(ready) }))
		<-ready
		old := a.events.eventContext(ctx)
		a.ReplaceSession(ctx, session.New(session.WithID("new")))
		rt.background(old, runtime.StreamStopped("old-child", "root", "normal"))
		require.False(t, rt.warning(old, runtime.WarningForSession("old", "old budget warning", "worker").(*runtime.WarningEvent)))
		rt.elicitation(old, runtime.ElicitationRequest("OLD REQUEST", "form", nil, "", "old", "", "old-child", nil, "root"))
		current := a.events.eventContext(ctx)
		request := runtime.ElicitationRequest("CURRENT REQUEST", "form", nil, "", "new", "", "new-child", nil, "root")
		rt.elicitation(current, request)
		warning := runtime.WarningForSession("new", "current budget warning", "worker").(*runtime.WarningEvent)
		require.True(t, rt.warning(current, warning))
		synctest.Wait()
		require.Equal(t, []tea.Msg{request, warning}, got)
	})
}

func TestCanceledDetachedAccountingStillDeliversWithOriginalGeneration(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		rt := &contextualEventsRuntime{}
		a := New(ctx, rt, session.New())
		a.Start(ctx)
		var got []tea.Msg
		ready := make(chan struct{})
		go a.SubscribeReliable(ctx, func(msg tea.Msg) { got = append(got, msg) }, WithSubscriptionReady(func() { close(ready) }))
		<-ready
		origin, stop := context.WithCancel(a.events.eventContext(ctx))
		stop()
		for range 100 {
			rt.background(origin, runtime.NewTokenUsageEvent("child", "root", &runtime.Usage{}))
		}
		synctest.Wait()
		require.Len(t, got, 100)
		a.RetireEvents()
		rt.background(origin, runtime.NewTokenUsageEvent("child", "root", &runtime.Usage{}))
		synctest.Wait()
		require.Len(t, got, 100)
	})
}

type cancelingElicitationRuntime struct {
	elicitationRequestMockRuntime

	cancelAll int
}

func (m *cancelingElicitationRuntime) CancelElicitations() { m.cancelAll++ }

func TestRetireEventsCancelsPendingElicitations(t *testing.T) {
	t.Parallel()
	rt := &cancelingElicitationRuntime{}
	a := &App{runtime: rt, events: eventHub{events: make(chan tea.Msg, 16)}}

	a.RetireEvents()

	require.Equal(t, 1, rt.cancelAll)
}

func TestRetiredConversationElicitationIsCancelledNotDelivered(t *testing.T) {
	t.Parallel()
	rt := &cancelingElicitationRuntime{}
	events := make(chan tea.Msg, 16)
	a := &App{runtime: rt, events: eventHub{events: events}}
	oldCtx := a.events.eventContext(t.Context())
	a.RetireEvents()

	a.sendEvent(oldCtx, runtime.ElicitationRequest("late", "form", nil, "", "old", "", "bg", nil, "worker"))
	require.Empty(t, events)
	require.Equal(t, []string{"old"}, rt.resumedIDs)
	require.Equal(t, []tools.ElicitationAction{tools.ElicitationActionCancel}, rt.resumedActions)

	a.sendEvent(a.events.eventContext(t.Context()), runtime.ElicitationRequest("fresh", "form", nil, "", "new", "", "root", nil, "root"))
	require.Len(t, events, 1)
	require.Equal(t, []string{"old"}, rt.resumedIDs)
}

type retiringRecallRuntime struct {
	mockRuntime

	retired int
}

func (m *retiringRecallRuntime) RetireRecalls() { m.retired++ }

func TestApp_RetireEvents_RetiresRuntimeRecalls(t *testing.T) {
	t.Parallel()
	rt := &retiringRecallRuntime{}
	a := &App{runtime: rt, events: eventHub{events: make(chan tea.Msg, 16)}}

	a.RetireEvents()

	require.Equal(t, 1, rt.retired)
}

// The old event source remains registered while the session-change hook
// wires the new attachment. Reject a notification during that handoff;
// the runtime will retain it for its actual owner.
func TestBudgetWarningWaitsForOwnerRebind(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		rt := &contextualEventsRuntime{}
		warning := runtime.WarningForSession("new", "budget warning", "worker").(*runtime.WarningEvent)
		a := New(ctx, rt, session.New(session.WithID("old")), WithOnSessionChange(func(ctx context.Context, _ *App, _ *session.Session) {
			require.False(t, rt.warning(ctx, warning), "new warning cannot reach old event source during the rebind")
		}))
		a.Start(ctx)
		var got []tea.Msg
		ready := make(chan struct{})
		go a.SubscribeReliable(ctx, func(msg tea.Msg) { got = append(got, msg) }, WithSubscriptionReady(func() { close(ready) }))
		<-ready
		a.ReplaceSession(ctx, session.New(session.WithID("new")))
		require.True(t, rt.warning(ctx, warning))
		synctest.Wait()
		require.Equal(t, []tea.Msg{warning}, got)
	})
}
