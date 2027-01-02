package server

import (
	"context"
	"fmt"
	"slices"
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

// The local App has one notification owner, even when a detached worker
// carries the generation of an earlier view of the same conversation.
func TestBudgetWarningLocalAppRevisitsOwner(t *testing.T) {
	for _, claimWhileAway := range []bool{true, false} {
		t.Run(fmt.Sprintf("claim_while_away=%v", claimWhileAway), func(t *testing.T) {
			testBudgetWarningLocalAppRevisitsOwner(t, claimWhileAway)
		})
	}
}

func testBudgetWarningLocalAppRevisitsOwner(t *testing.T, claimWhileAway bool) {
	t.Helper()
	sm, requests := newOriginBudgetManager(t, 1)
	first, err := sm.CreateSession(t.Context(), session.New(session.WithTitle("A")))
	require.NoError(t, err)
	rtAny, _, tm, err := sm.factory.Build(t.Context(), first, "agent.yaml", "root", sm.sessionElicitationSink(first.ID))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, tm.StopToolSets(context.WithoutCancel(t.Context()))) })
	rt := rtAny.(*budgetOriginRuntime)
	attachment := sm.AttachRuntime(t.Context(), first.ID, rt, first)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	a := app.New(ctx, rt, first, app.WithStreamGuard(attachment))
	events := make(chan runtime.Event, 256)
	ready := make(chan struct{})
	a.Start(ctx)
	go a.SubscribeReliable(ctx, func(msg tea.Msg) {
		if event, ok := msg.(runtime.Event); ok {
			events <- event
		}
	}, app.WithSubscriptionReady(func() { close(ready) }))
	<-ready

	run := func(sess *session.Session) []runtime.Event {
		t.Helper()
		turnCtx, cancelTurn := context.WithCancel(ctx)
		defer cancelTurn()
		a.Run(turnCtx, cancelTurn, "continue", nil)
		var collected []runtime.Event
		timeout := time.NewTimer(5 * time.Second)
		defer timeout.Stop()
		for {
			select {
			case event := <-events:
				collected = append(collected, event)
				if stopped, ok := event.(*runtime.StreamStoppedEvent); ok && stopped.SessionID == sess.ID {
					return collected
				}
			case <-timeout.C:
				t.Fatal("local App turn did not finish")
			}
		}
	}
	isWarning := func(event runtime.Event) bool {
		warning, ok := event.(*runtime.WarningEvent)
		return ok && warning.Message == foregroundBudgetWarningText
	}
	assert.Equal(t, -1, slices.IndexFunc(run(first), isWarning))
	origin := <-rt.origins
	require.True(t, awaitStreamIdle(attachment.rs, 5*time.Second))
	second, err := sm.CreateSession(t.Context(), session.New(session.WithTitle("B")))
	require.NoError(t, err)
	attachment.Detach()
	b := sm.AttachRuntimeAfter(ctx, second.ID, rt, second, attachment)
	a.SetStreamGuard(b)
	a.ReplaceSession(ctx, second)
	claim := func() {
		require.Empty(t, rt.RunAgent(origin, agenttool.RunParams{AgentName: "child", Task: "late work", ParentSession: first}).ErrMsg)
	}
	if claimWhileAway {
		claim()
		assert.Equal(t, -1, slices.IndexFunc(run(second), isWarning), "A warning must not leak into B")
		require.True(t, awaitStreamIdle(b.rs, 5*time.Second))
	}
	b.Detach()
	back := sm.AttachRuntimeAfter(ctx, first.ID, rt, first, b)
	a.SetStreamGuard(back)
	a.ReplaceSession(ctx, first)
	if !claimWhileAway {
		// Its original generation is retired, but the same logical owner
		// is active again. It should receive the real detached notification.
		claim()
	}
	// Even an idle local App must receive its resumed owner notification.
	var resumed runtime.Event
	timeout := time.NewTimer(5 * time.Second)
	defer timeout.Stop()
awaitWarning:
	for {
		select {
		case event := <-events:
			if isWarning(event) {
				resumed = event
				break awaitWarning
			}
		case <-timeout.C:
			t.Fatal("owner activation did not resume the local notification")
		}
	}
	collected := append([]runtime.Event{resumed}, run(first)...)
	warnings := 0
	for _, event := range collected {
		if isWarning(event) {
			warnings++
		}
	}
	warning := slices.IndexFunc(collected, isWarning)
	stop := slices.IndexFunc(collected, func(event runtime.Event) bool { _, ok := event.(*runtime.BudgetExceededEvent); return ok })
	require.Equal(t, 1, warnings)
	require.GreaterOrEqual(t, warning, 0)
	require.GreaterOrEqual(t, stop, 0)
	require.Less(t, warning, stop)
	require.True(t, awaitStreamIdle(back.rs, 5*time.Second))
	assert.Equal(t, -1, slices.IndexFunc(run(first), isWarning), "accepted warning must not replay")
	assert.Empty(t, requests)
}
