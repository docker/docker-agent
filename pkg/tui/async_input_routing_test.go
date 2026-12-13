package tui

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/app"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tui/messages"
)

type asyncQueueRuntime struct {
	stubRuntime

	started chan struct{}
	release chan struct{}
	runs    chan string
	err     error
	store   session.Store
}

func (r *asyncQueueRuntime) SessionStore() session.Store { return r.store }
func (r *asyncQueueRuntime) enqueue() error              { close(r.started); <-r.release; return r.err }

func (r *asyncQueueRuntime) Steer(context.Context, runtime.QueuedMessage) error { return r.enqueue() }

func (r *asyncQueueRuntime) FollowUp(context.Context, runtime.QueuedMessage) error {
	return r.enqueue()
}

func (r *asyncQueueRuntime) RunStream(_ context.Context, sess *session.Session) <-chan runtime.Event {
	r.runs <- sess.ID
	ch := make(chan runtime.Event)
	close(ch)
	return ch
}

type failingTitlePersistRuntime struct {
	stubRuntime

	started chan struct{}
	release chan struct{}
	err     error
}

func (r *failingTitlePersistRuntime) UpdateSessionTitle(context.Context, *session.Session, string) error {
	close(r.started)
	<-r.release
	return r.err
}

func TestFailedTitlePersistRollsBackOriginTabAfterTabSwitch(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		m := newTabLifecycleModel(t)
		rt := &failingTitlePersistRuntime{
			started: make(chan struct{}),
			release: make(chan struct{}),
			err:     errors.New("persist failed"),
		}
		sess := session.New(session.WithWorkingDir("/initial"))
		a := app.New(t.Context(), rt, sess)
		tabID := m.supervisor.ActiveID()
		m.supervisor.ReplaceRunnerApp(t.Context(), tabID, a, "/initial", nil)
		m.application = a
		m.bindTabSession(tabID, sess.ID)
		m.initSessionComponents(tabID, a, sess)
		m.handleWindowResize(140, 40)
		origin := m.activeTab

		// Seed automatic v1 title on the origin tab.
		_, _ = m.Update(messages.RoutedMsg{
			SessionID: tabID,
			Inner:     runtime.SessionTitleVersioned(sess.ID, "Auto Origin V1", 1, session.TitleSourceAuto),
		})
		require.Contains(t, origin.chatPage.View(), "Auto Origin V1")

		// Double-click the rendered sidebar title to start inline editing.
		titleX, titleY := -1, -1
		for y, line := range strings.Split(ansi.Strip(origin.chatPage.View()), "\n") {
			if x := strings.Index(line, "Auto Origin V1"); x >= 0 {
				titleX, titleY = x+1, y
				break
			}
		}
		require.GreaterOrEqual(t, titleX, 0, "sidebar title must be rendered in chatPage view")
		click := tea.MouseClickMsg{X: titleX, Y: titleY, Button: tea.MouseLeft}
		_, _ = origin.chatPage.Update(click)
		_, _ = origin.chatPage.Update(click)
		for _, r := range " - Unsaved" {
			_, _ = origin.chatPage.Update(tea.KeyPressMsg{Code: r, Text: string(r)})
		}
		_, enterCmd := origin.chatPage.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
		require.NotNil(t, enterCmd)
		require.Contains(t, origin.chatPage.View(), "Auto Origin V1 - Unsaved")

		// Run the batch command asynchronously so UpdateSessionTitle blocks on rt.release.
		done := make(chan tea.Msg, 4)
		var runCmd func(tea.Cmd)
		runCmd = func(c tea.Cmd) {
			if c == nil {
				return
			}
			msg := c()
			if batch, ok := msg.(tea.BatchMsg); ok {
				for _, sub := range batch {
					go runCmd(sub)
				}
				return
			}
			if msg != nil {
				done <- msg
			}
		}
		go runCmd(enterCmd)

		select {
		case <-rt.started:
		case <-time.After(5 * time.Second):
			t.Fatal("UpdateSessionTitle never started")
		}

		// Switch to a different tab BEFORE the failing save returns.
		_, _ = m.handleSpawnSession("/other")
		require.NotEqual(t, tabID, m.supervisor.ActiveID())

		// Release the failing save and deliver its routed result through root Update.
		close(rt.release)
		var routedResult tea.Msg
		deadline := time.After(5 * time.Second)
		for routedResult == nil {
			select {
			case msg := <-done:
				if _, ok := msg.(messages.RoutedMsg); ok {
					routedResult = msg
				}
			case <-deadline:
				t.Fatal("timed out waiting for routed titlePersistFailedMsg")
			}
		}

		_, _ = m.Update(routedResult)

		// Origin tab's sidebar must have rolled back to "Auto Origin V1" and unpinned manual.
		assert.Contains(t, origin.chatPage.View(), "Auto Origin V1")
		assert.NotContains(t, origin.chatPage.View(), "Auto Origin V1 - Unsaved")

		// Subsequent valid automatic refinement v2 delivered to the origin tab must be accepted.
		_, _ = m.Update(messages.RoutedMsg{
			SessionID: tabID,
			Inner:     runtime.SessionTitleVersioned(sess.ID, "Refined Origin V2", 2, session.TitleSourceAuto),
		})
		assert.Contains(t, origin.chatPage.View(), "Refined Origin V2")
	})
}

func TestAsyncInputResultStaysOnOriginTab(t *testing.T) {
	t.Parallel()
	for _, followUp := range []bool{false, true} {
		for _, outcome := range []string{"success", "failure-busy", "failure-idle"} {
			name := "steer/" + outcome
			if followUp {
				name = "follow-up/" + outcome
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				synctest.Test(t, func(t *testing.T) {
					m := newTabLifecycleModel(t)
					rt := &asyncQueueRuntime{started: make(chan struct{}), release: make(chan struct{}), runs: make(chan string, 1)}
					if outcome != "success" {
						rt.err = errors.New("queue rejected")
					}
					sess := session.New(session.WithWorkingDir("/initial"))
					a := app.New(t.Context(), rt, sess)
					tabID := m.supervisor.ActiveID()
					m.supervisor.ReplaceRunnerApp(t.Context(), tabID, a, "/initial", nil)
					m.application = a
					m.bindTabSession(tabID, sess.ID)
					m.initSessionComponents(tabID, a, sess)
					origin := m.activeTab
					_, _ = origin.chatPage.Update(&runtime.StreamStartedEvent{SessionID: sess.ID})
					_, cmd := m.Update(messages.SendMsg{Content: "original input", FollowUp: followUp})
					done := make(chan tea.Msg, 1)
					go func() { done <- cmd() }()
					select {
					case <-rt.started:
					case <-time.After(5 * time.Second):
						t.Fatal("enqueue never started")
					}
					_, _ = m.handleSpawnSession("/other")
					other := m.activeTab
					if outcome == "failure-idle" {
						_, _ = origin.chatPage.Update(&runtime.StreamStoppedEvent{SessionID: sess.ID})
					}
					close(rt.release)
					result := <-done
					_, effects := m.Update(result)
					assert.Nil(t, effects, "hidden input results must not affect active chrome")
					assert.Zero(t, other.chatPage.QueueLength())
					assert.False(t, other.chatPage.IsWorking())
					if outcome == "failure-busy" {
						assert.Equal(t, 1, origin.chatPage.QueueLength())
					}
					if outcome == "failure-idle" {
						select {
						case got := <-rt.runs:
							assert.Equal(t, sess.ID, got)
						case <-time.After(5 * time.Second):
							t.Fatal("hidden fallback did not run")
						}
					}
				})
			})
		}
	}
}

func TestAsyncInputResultAfterTabLifecycleChange(t *testing.T) {
	t.Parallel()
	for _, change := range []string{"close", "clear", "restore", "reload-same", "restore-back", "branch", "switch-back"} {
		t.Run(change, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				m := newTabLifecycleModel(t)
				rt := &asyncQueueRuntime{started: make(chan struct{}), release: make(chan struct{}), runs: make(chan string, 1), err: errors.New("rejected")}
				original := session.New(session.WithWorkingDir("/initial"))
				rt.store = session.NewInMemorySessionStore()
				require.NoError(t, rt.store.AddSession(t.Context(), original))
				a := app.New(t.Context(), rt, original)
				id := m.supervisor.ActiveID()
				m.supervisor.ReplaceRunnerApp(t.Context(), id, a, "/initial", nil)
				m.application = a
				m.bindTabSession(id, original.ID)
				m.initSessionComponents(id, a, original)
				_, _ = m.activeTab.chatPage.Update(&runtime.StreamStartedEvent{SessionID: original.ID})
				_, cmd := m.Update(messages.SendMsg{Content: "old input"})
				done := make(chan tea.Msg, 1)
				go func() { done <- cmd() }()
				<-rt.started
				close(rt.release)
				result := <-done // completed, but not yet applied by Update
				switch change {
				case "close":
					_, _ = m.handleSpawnSession("/other")
					_, _ = m.handleCloseTab(id)
				case "clear":
					_, _ = m.handleClearSession()
				case "restore":
					_, _ = m.replaceActiveSession(t.Context(), session.New(session.WithWorkingDir("/initial")))
				case "reload-same":
					_, _ = m.replaceActiveSession(t.Context(), original)
				case "restore-back":
					_, _ = m.replaceActiveSession(t.Context(), session.New(session.WithWorkingDir("/initial")))
					_, _ = m.replaceActiveSession(t.Context(), original)
				case "branch":
					_, _ = m.handleBranchFromEdit(messages.BranchFromEditMsg{ParentSessionID: original.ID, BranchAtPosition: 0, Content: "branched"})
				case "switch-back":
					_, _ = m.handleSpawnSession("/other")
					_, _ = m.handleSwitchTab(id)
				}
				_, effects := m.Update(result)
				if change == "switch-back" {
					assert.Equal(t, 1, m.activeTab.chatPage.QueueLength())
					require.NotNil(t, effects)
				} else {
					assert.Zero(t, m.activeTab.chatPage.QueueLength())
					assert.False(t, m.activeTab.chatPage.IsWorking())
					assert.Nil(t, effects)
				}
			})
		})
	}
}

func TestHiddenTabDispatchesAsyncSubmission(t *testing.T) {
	t.Parallel()
	for _, followUp := range []bool{false, true} {
		t.Run(map[bool]string{false: "steer", true: "follow-up"}[followUp], func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				m := newTabLifecycleModel(t)
				rt := &asyncQueueRuntime{started: make(chan struct{}), release: make(chan struct{}), runs: make(chan string, 1)}
				sess := session.New(session.WithWorkingDir("/initial"))
				a := app.New(t.Context(), rt, sess)
				id := m.supervisor.ActiveID()
				m.supervisor.ReplaceRunnerApp(t.Context(), id, a, "/initial", nil)
				m.application = a
				m.bindTabSession(id, sess.ID)
				m.initSessionComponents(id, a, sess)
				origin := m.activeTab
				_, _ = origin.chatPage.Update(&runtime.StreamStartedEvent{SessionID: sess.ID})
				_, _ = m.handleSpawnSession("/other")

				_, cmd := m.Update(messages.RoutedMsg{SessionID: id, Inner: messages.SendMsg{Content: "hidden input", FollowUp: followUp}})
				require.NotNil(t, cmd, "submission is local work, not a visible UI effect")
				close(rt.release)
				result := cmd()
				select {
				case <-rt.started:
				default:
					t.Fatal("hidden submission was discarded")
				}
				_, effects := m.Update(result)
				assert.Nil(t, effects, "submission feedback must not affect the visible tab")
				assert.False(t, m.activeTab.chatPage.IsWorking())
				assert.Zero(t, m.activeTab.chatPage.QueueLength())
			})
		})
	}
}
