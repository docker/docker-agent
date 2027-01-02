package app

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
)

func TestBudgetWarningRetirementDoesNotLockSubscriberMapper(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		rt := &contextualEventsRuntime{}
		a := New(ctx, rt, session.New())
		a.Start(ctx)
		// Same lock order as Supervisor.subscribeWithRouting + RetirePage:
		// mapper takes supervisor.mu.RLock; RetirePage takes supervisor.mu.Lock,
		// then calls App.RetireEvents.
		var supervisorMu sync.RWMutex
		mapping, ready := make(chan struct{}), make(chan struct{})
		go a.SubscribeReliable(ctx, func(tea.Msg) {},
			WithSubscriptionReady(func() { close(ready) }),
			WithGenerationEventMapper(func(msg tea.Msg, _ uint64) tea.Msg {
				if _, ok := msg.(*runtime.WarningEvent); ok {
					close(mapping)
					supervisorMu.RLock()
					defer supervisorMu.RUnlock()
				}
				return msg
			}))
		<-ready
		supervisorMu.Lock()
		complete := make(chan bool, 1)
		go func() {
			complete <- rt.warning(ctx, runtime.WarningForSession(a.session.ID, "budget warning", "worker").(*runtime.WarningEvent))
		}()
		<-mapping
		// If RetirePage called RetireEvents now, its write lock would fail to
		// acquire. Mapper is blocked on the supervisor lock we hold. Probe
		// that very lock without permanently deadlocking the test.
		blocked := !a.events.budgetWarningMu.TryLock()
		if !blocked {
			a.events.budgetWarningMu.Unlock()
			// The production RetirePage body can complete while supervisorMu held.
			a.RetireEvents()
		}
		supervisorMu.Unlock()
		accepted := <-complete
		if !blocked {
			require.False(t, accepted, "retired generation must not accept warning")
		}
		t.Logf("retirement blocked while mapper waited on Supervisor.mu: %v", blocked)
		require.False(t, blocked, "Supervisor.RetirePage cannot complete while subscriber mapping waits on the very lock it holds")
	})
}
