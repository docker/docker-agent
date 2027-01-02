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
	"github.com/docker/docker-agent/pkg/testutil/budget"
)

func TestForegroundBudgetWarningSurvivesAppRetirement(t *testing.T) {
	for _, mode := range []string{"control", "replace-and-return"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				rt, err := budget.NewRuntime(ctx, false)
				require.NoError(t, err)
				defer func() { require.NoError(t, rt.Close()) }()
				owner := session.New(session.WithID("owner"), session.WithTitle("owner"), session.WithUserMessage("seed"))
				a := New(ctx, rt, owner)
				ready, busy, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
				releaseOnce := sync.OnceFunc(func() { close(release) })
				defer releaseOnce()
				var shown int
				go a.SubscribeReliable(ctx, func(msg tea.Msg) {
					switch e := msg.(type) {
					case string:
						if e == "busy" {
							close(busy)
							<-release
						}
					case *runtime.WarningEvent:
						if e.IsBudgetWarning() && e.AcknowledgeAppBudgetWarning() {
							shown++
						}
					}
				}, WithSubscriptionReady(func() { close(ready) }), WithExplicitBudgetWarningAck())
				<-ready
				a.Start(ctx)
				for ev := range rt.RunStream(ctx, owner) {
					if e, ok := ev.(*runtime.WarningEvent); ok {
						require.False(t, e.IsBudgetWarning(), "seed spends 80 of 100; warning belongs to the next model call")
					}
				}
				a.sendEvent(ctx, "busy")
				<-busy
				runCtx, cancelRun := context.WithCancel(ctx)
				defer cancelRun()
				a.Run(runCtx, cancelRun, "ordinary foreground user turn", nil)
				synctest.Wait()
				// Prove the foreground App turn spent over the limit before the user
				// switches page, while the actual reliable subscriber is still busy.
				if mode == "replace-and-return" {
					a.ReplaceSession(ctx, session.New(session.WithID("other")))
					a.ReplaceSession(ctx, owner)
				}
				releaseOnce()
				synctest.Wait()
				owner.AddMessage(session.UserMessage("next turn"))
				var replayed, stops int
				for ev := range rt.RunStream(ctx, owner) {
					switch e := ev.(type) {
					case *runtime.WarningEvent:
						if e.IsBudgetWarning() {
							replayed++
						}
					case *runtime.BudgetExceededEvent:
						stops++
					}
				}
				t.Logf("App foreground leaf=%d next runtime warning=%d hard stop=%d", shown, replayed, stops)
				require.Equal(t, 1, stops)
				require.Equal(t, 1, shown+replayed, "ordinary foreground stream must not lose the only warning between App routing and consumption")
			})
		})
	}
}
