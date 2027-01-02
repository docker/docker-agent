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
	agenttool "github.com/docker/docker-agent/pkg/tools/builtin/agent"
)

func TestDetachedBudgetWarningSurvivesAppReplacement(t *testing.T) {
	for _, mode := range []string{"retire-reopen", "no-retirement", "explicit-routed", "cancel-subscriber", "retire-without-reopen"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				rt, err := budget.NewRuntime(ctx, true)
				require.NoError(t, err)
				defer func() { require.NoError(t, rt.Close()) }()
				owner := session.New(session.WithID("owning-session"), session.WithTitle("owning-session"), session.WithUserMessage("go"))
				a := New(ctx, rt, owner)
				a.Start(ctx)
				ready := make(chan struct{})
				processingOldEvent := make(chan struct{})
				releaseSubscriber := make(chan struct{})
				release := sync.OnceFunc(func() { close(releaseSubscriber) })
				defer release()
				var displayed int
				subCtx, cancelSub := context.WithCancel(ctx)
				defer cancelSub()
				routed := make(chan *runtime.WarningEvent, 4)
				opts := []SubscribeOption{WithSubscriptionReady(func() { close(ready) })}
				if mode == "explicit-routed" {
					opts = append(opts, WithExplicitBudgetWarningAck())
				}
				go a.SubscribeReliable(subCtx, func(msg tea.Msg) {
					switch msg := msg.(type) {
					case string:
						if msg == "preceding event" {
							close(processingOldEvent)
							<-releaseSubscriber
						}
					case *runtime.WarningEvent:
						if msg.IsBudgetWarning() {
							if mode == "explicit-routed" {
								routed <- msg
							} else {
								displayed++
							}
						}
					}
				}, opts...)
				<-ready
				for event := range rt.RunStream(ctx, owner) {
					if warning, ok := event.(*runtime.WarningEvent); ok {
						require.False(t, warning.IsBudgetWarning())
					}
				}
				if mode != "explicit-routed" {
					a.sendEvent(ctx, "preceding event")
					<-processingOldEvent
				}
				result := rt.RunAgent(ctx, agenttool.RunParams{AgentName: "worker", Task: "claim and spend", ParentSession: owner})
				require.Empty(t, result.ErrMsg)
				switch mode {
				case "retire-reopen":
					a.ReplaceSession(ctx, session.New(session.WithID("other-session")))
					a.ReplaceSession(ctx, owner)
				case "explicit-routed":
					synctest.Wait()
					require.Len(t, routed, 1)
					stale := <-routed
					a.ReplaceSession(ctx, session.New(session.WithID("other-session")))
					synctest.Wait()
					require.Empty(t, routed, "a warning must not be routed to the replacement conversation")
					require.False(t, stale.AcknowledgeAppBudgetWarning())
					a.ReplaceSession(ctx, owner)
					synctest.Wait()
					require.Len(t, routed, 1)
					current := <-routed
					require.Equal(t, owner.ID, current.BudgetWarningOwner())
					require.True(t, current.AcknowledgeAppBudgetWarning())
					require.False(t, current.AcknowledgeAppBudgetWarning(), "same leaf receipt cannot be consumed twice")
					displayed++
				case "cancel-subscriber":
					cancelSub()
					synctest.Wait()
				case "retire-without-reopen":
					a.ReplaceSession(ctx, session.New(session.WithID("other-session")))
				}
				release()
				synctest.Wait()
				owner.AddMessage(session.UserMessage("continue"))
				var streamWarnings, stops int
				for event := range rt.RunStream(ctx, owner) {
					switch e := event.(type) {
					case *runtime.WarningEvent:
						if e.IsBudgetWarning() {
							streamWarnings++
						}
					case *runtime.BudgetExceededEvent:
						stops++
					}
				}
				t.Logf("App displayed warnings: %d; owning runtime replay warnings: %d; hard stops: %d", displayed, streamWarnings, stops)
				require.Equal(t, 1, stops)
				require.Equal(t, 1, displayed+streamWarnings, "one warning copy must survive ordinary retirement and be visible by the hard stop")
				if mode == "cancel-subscriber" || mode == "retire-without-reopen" {
					require.Zero(t, displayed)
					require.Equal(t, 1, streamWarnings)
				} else {
					require.Equal(t, 1, displayed)
					require.Zero(t, streamWarnings)
				}
			})
		})
	}
}
