package tui

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/app"
	"github.com/docker/docker-agent/pkg/config"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/server"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/testutil/budget"
	agenttool "github.com/docker/docker-agent/pkg/tools/builtin/agent"
	"github.com/docker/docker-agent/pkg/tui/animation"
	"github.com/docker/docker-agent/pkg/tui/components/statusbar"
	"github.com/docker/docker-agent/pkg/tui/components/tabbar"
	"github.com/docker/docker-agent/pkg/tui/messages"
	chatpage "github.com/docker/docker-agent/pkg/tui/page/chat"
)

func TestDetachedBudgetWarningHiddenOwner(t *testing.T) {
	for _, mode := range []string{"visible", "hidden-fallback", "hidden-reveal", "hidden-reveal-get", "hidden-reveal-get-hook", "hidden-reveal-before-get", "hidden-get-no-reveal"} {
		lateGET := mode == "hidden-reveal-before-get" || mode == "hidden-get-no-reveal"
		run := func(t *testing.T) {
			t.Helper()
			hidden := mode != "visible"
			owners := map[string]*session.Session{}
			m, active, bg := newRoutedTestModel(t, func(s *session.Session, id string) chatpage.Page { owners[id] = s; return newRealChatPage(t, s, id) })
			id := active
			if hidden {
				id = bg
			}
			owner := owners[id]
			owner.AddMessage(session.UserMessage("go"))
			owner.Title = "owner"
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			rt, err := budget.NewRuntime(ctx, true)
			require.NoError(t, err)
			defer rt.Close()
			a := app.New(ctx, rt, owner)
			a.Start(ctx)
			m.supervisor.GetRunner(id).App = a
			if hidden {
				m.supervisor.GetRunner(active).App = app.New(ctx, stubRuntime{}, owners[active])
			}
			m.application = m.supervisor.GetRunner(active).App
			m.tabs[active].editor = &mockEditor{}
			m.tabs[bg].editor = &mockEditor{}
			m.ar = animation.NewRuntime()
			m.workingSpinner = newWorkingSpinner(m.ar)
			m.tabBar = tabbar.New(m.ar, 0)
			m.statusBar = statusbar.New(m)
			m.layout.width, m.layout.height = 120, 40
			ready := make(chan struct{})
			leaf := make(chan *runtime.WarningEvent, 4)
			go a.SubscribeReliable(ctx, func(msg tea.Msg) {
				if w, ok := msg.(*runtime.WarningEvent); ok && w.IsBudgetWarning() {
					leaf <- w
				}
			}, app.WithExplicitBudgetWarningAck(), app.WithSubscriptionReady(func() { close(ready) }))
			<-ready
			var sm *server.SessionManager
			var logged, stopped, hookWarnings, hookStopped chan struct{}
			getEntered, getRelease := make(chan struct{}, 1), make(chan struct{})
			if mode == "hidden-reveal-get-hook" || lateGET {
				hookReady := make(chan struct{})
				hookWarnings, hookStopped = make(chan struct{}, 4), make(chan struct{}, 4)
				afterReveal := false
				go a.SubscribeObserver(ctx, func(msg tea.Msg) {
					switch ev := msg.(type) {
					case *runtime.WarningEvent:
						if ev.IsBudgetWarning() {
							// A hook with a different event-type filter ignores the warning.
							hookWarnings <- struct{}{}
						}
					case *runtime.UserMessageEvent:
						afterReveal = afterReveal || ev.Message == "after reveal"
					case *runtime.StreamStoppedEvent:
						if afterReveal {
							hookStopped <- struct{}{}
						}
					}
				}, func() { close(hookReady) })
				<-hookReady
			}
			if mode == "hidden-reveal-get" || mode == "hidden-reveal-get-hook" || lateGET {
				rt.SetBackgroundBudgetWarningMirroring(true)
				sm = server.NewSessionManager(ctx, nil, session.NewInMemorySessionStore(), 0, &config.RuntimeConfig{})
				logged, stopped = make(chan struct{}, 4), make(chan struct{}, 1)
				sourceReady := make(chan struct{})
				sm.RegisterEventSource(owner.ID, func(ctx context.Context, send func(any)) {
					a.SubscribeReliable(ctx, func(msg tea.Msg) {
						if ev, ok := msg.(runtime.Event); ok {
							if w, ok := ev.(*runtime.WarningEvent); lateGET && ok && w.IsBudgetWarning() {
								getEntered <- struct{}{}
								select {
								case <-getRelease:
								case <-ctx.Done():
									return
								}
							}
							send(ev)
							switch w := ev.(type) {
							case *runtime.WarningEvent:
								if w.IsBudgetWarning() {
									logged <- struct{}{}
								}
							case *runtime.StreamStoppedEvent:
								stopped <- struct{}{}
							}
						}
					}, app.WithEventLogBudgetWarningAck(), app.WithSubscriptionReady(func() { close(sourceReady) }))
				})
				<-sourceReady
			}
			for range rt.RunStream(ctx, owner) {
			}
			result := rt.RunAgent(ctx, agenttool.RunParams{AgentName: "worker", Task: "finish", ParentSession: owner})
			require.Empty(t, result.ErrMsg)
			var w *runtime.WarningEvent
			select {
			case w = <-leaf:
			case <-time.After(4 * time.Second):
				t.Fatal("no runtime warning")
			}
			_, _ = m.Update(messages.RoutedMsg{SessionID: id, Inner: w})
			require.Equal(t, !hidden, m.notification.Open(), "only the visible owner may receive the toast")
			shown := 0
			if !hidden {
				shown = 1
			}
			if sm != nil {
				initialGET := logged
				if lateGET {
					initialGET = getEntered
				}
				select {
				case <-initialGET:
				case <-time.After(4 * time.Second):
					t.Fatal("GET log did not receive initial warning")
				}
			}
			if hookWarnings != nil {
				select {
				case <-hookWarnings:
				case <-time.After(4 * time.Second):
					t.Fatal("passive hook did not observe the initial warning")
				}
			}
			reveal := mode == "hidden-reveal" || (sm != nil && mode != "hidden-get-no-reveal")
			if reveal {
				_, _ = m.handleSwitchTab(id)
			}
			if lateGET {
				// Drain the reveal's retry attempt before completing the GET receipt.
				synctest.Wait()
				close(getRelease)
				<-logged
				synctest.Wait()
				if reveal {
					require.Len(t, leaf, 1, "reveal must replay exactly one warning after GET completes")
				} else {
					require.Empty(t, leaf, "a hidden rejection without reveal must not retry")
				}
			}
			if reveal {
				select {
				case next := <-leaf:
					require.Equal(t, w.Message, next.Message)
					_, _ = m.Update(messages.RoutedMsg{SessionID: id, Inner: next})
					require.True(t, m.notification.Open())
					shown = 1
				case <-time.After(4 * time.Second):
					t.Fatal("hidden warning not replayed on tab reveal")
				}
			}
			require.False(t, w.AcknowledgeAppBudgetWarning(), "a retired or consumed receipt cannot be reused")
			owner.AddMessage(session.UserMessage("continue"))
			replay, stops := 0, 0
			for ev := range rt.RunStream(ctx, owner) {
				switch v := ev.(type) {
				case *runtime.WarningEvent:
					if v.IsBudgetWarning() {
						replay++
					}
				case *runtime.BudgetExceededEvent:
					stops++
				}
			}
			t.Logf("visible_notice=%d replay=%d hard_stop=%d", shown, replay, stops)
			require.Equal(t, 1, stops)
			require.Equal(t, 1, shown+replay, "owner must receive exactly one budget warning")
			if sm != nil {
				// A subsequent App turn is the GET subscriber's FIFO barrier.
				runCtx, runCancel := context.WithCancel(ctx)
				defer runCancel()
				a.Run(runCtx, runCancel, "after reveal", nil)
				select {
				case <-stopped:
				case <-time.After(4 * time.Second):
					t.Fatal("GET log did not reach barrier")
				}
				last, ok := sm.LastEventSeq(owner.ID)
				require.True(t, ok)
				count := 0
				replayCtx, replayCancel := context.WithTimeout(ctx, 4*time.Second)
				defer replayCancel()
				require.True(t, sm.StreamEvents(replayCtx, owner.ID, nil, func(seq uint64, ev any) {
					if warning, ok := ev.(*runtime.WarningEvent); ok && warning.IsBudgetWarning() {
						count++
					}
					if seq == last {
						replayCancel()
					}
				}))
				require.Equal(t, 1, count, "one GET record even after owner reveal")
				if hookWarnings != nil {
					select {
					case <-hookStopped:
					case <-time.After(4 * time.Second):
						t.Fatal("passive hook did not reach turn barrier")
					}
					require.Empty(t, hookWarnings, "passive hooks do not receive a duplicate warning on owner reveal")
				}
			}
		}
		if lateGET {
			t.Run(mode, func(t *testing.T) { synctest.Test(t, run) })
		} else {
			t.Run(mode, run)
		}
	}
}
