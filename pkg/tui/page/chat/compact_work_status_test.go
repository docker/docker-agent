package chat

import (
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
	"github.com/docker/docker-agent/pkg/tools"
	"github.com/docker/docker-agent/pkg/tui/animation"
	"github.com/docker/docker-agent/pkg/tui/components/messages"
	tooldefaults "github.com/docker/docker-agent/pkg/tui/components/tool/defaults"
	"github.com/docker/docker-agent/pkg/tui/service"
	"github.com/docker/docker-agent/pkg/tui/types"
)

// Work headers come from the chat turn state: "Working" while a turn runs and
// the settled duration of each finished exchange afterwards, never a stale
// placeholder.
func TestCompactWorkStatusFollowsTurnStateForEachExchange(t *testing.T) {
	t.Parallel()

	ar := animation.NewRuntime()
	sessionState := &service.SessionState{}
	registry := tooldefaults.NewRegistry()
	p := &chatPage{
		toolRenderers: registry,
		ar:            ar,
		sessionState:  sessionState,
		messages:      messages.New(ar, sessionState, messages.WithToolRenderers(registry)),
	}
	p.messages.SetSize(120, 40)
	p.SetCompactWorkLog(true)

	runTurn := func(id string, elapsed time.Duration) {
		p.messages.AddUserMessage("question " + id)
		p.messages.AddOrUpdateToolCall("root", tools.ToolCall{ID: id, Function: tools.FunctionCall{Name: "read_file"}}, tools.Tool{}, types.ToolStatusPending)
		p.messages.AddToolResult(&runtime.ToolCallResponseEvent{ToolCallID: id, Response: "ok"}, types.ToolStatusCompleted)

		_ = p.setWorking(true)
		assert.Contains(t, ansi.Strip(p.messages.View()), "Working", "a running turn shows the live header")

		p.stream.workStartedAt = time.Now().Add(-elapsed)
		_ = p.finishWorkTurn()
		view := ansi.Strip(p.messages.View())
		assert.NotContains(t, view, "Working", "a finished turn must not keep the live header")
	}

	runTurn("first", 3*time.Second)
	require.Contains(t, ansi.Strip(p.messages.View()), "· 3s")

	runTurn("second", 7*time.Second)
	view := ansi.Strip(p.messages.View())
	assert.Contains(t, view, "· 3s", "the earlier exchange keeps its own duration")
	assert.Contains(t, view, "· 7s", "the latest exchange shows its settled duration")
}

func TestCompactWorkDurationIncludesAttentionPause(t *testing.T) {
	t.Parallel()

	toolCall := tools.ToolCall{ID: "read", Function: tools.FunctionCall{Name: "read_file"}}
	for _, tc := range []struct {
		name   string
		pause  tea.Msg
		resume bool
	}{
		{"tool confirmation", runtime.ToolCallConfirmation(toolCall, tools.Tool{Name: "read_file"}, "root", nil), true},
		{"elicitation", &runtime.ElicitationRequestEvent{ElicitationID: "form"}, true},
		{"iteration limit continued", &runtime.MaxIterationsReachedEvent{MaxIterations: 10}, true},
		{"iteration limit declined", &runtime.MaxIterationsReachedEvent{MaxIterations: 10}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				sess := session.New()
				p := New(animation.NewRuntime(), t.Context(), app.New(t.Context(), queueTestRuntime{}, sess), service.NewSessionState(sess)).(*chatPage)
				t.Cleanup(func() { Cleanup(p) })
				p.messages.SetSize(120, 40)
				p.SetCompactWorkLog(true)
				p.messages.AddUserMessage("question")
				p.messages.AddOrUpdateToolCall("root", toolCall, tools.Tool{}, types.ToolStatusPending)
				p.messages.AddToolResult(&runtime.ToolCallResponseEvent{ToolCallID: toolCall.ID, Response: "ok"}, types.ToolStatusCompleted)

				_, _ = p.handleRuntimeEvent(runtime.StreamStarted(sess.ID, "root"))
				time.Sleep(3 * time.Second) //nolint:forbidigo // inside synctest bubble: Sleep advances fake time
				_, _ = p.handleRuntimeEvent(tc.pause)
				assert.False(t, p.stream.working, "attention still pauses the working indicator")
				assert.NotContains(t, ansi.Strip(p.messages.View()), "· 3s", "attention must not settle the turn's duration")
				time.Sleep(4 * time.Second) //nolint:forbidigo // inside synctest bubble: Sleep advances fake time

				if tc.resume {
					_, _ = p.handleRuntimeEvent(&runtime.ToolCallResponseEvent{
						ToolCallID: toolCall.ID,
						AgentName:  "root",
						Response:   "ok",
						Result:     &tools.ToolCallResult{Output: "ok"},
					})
					time.Sleep(2 * time.Second) //nolint:forbidigo // inside synctest bubble: Sleep advances fake time
				}
				_, _ = p.handleRuntimeEvent(runtime.StreamStopped(sess.ID, "root", "normal"))
				view := ansi.Strip(p.messages.View())
				assert.NotContains(t, view, "Working")
				if tc.resume {
					assert.Contains(t, view, "· 9s", "duration includes the work before the pause, the wait, and work after resuming")
				} else {
					assert.Contains(t, view, "· 7s", "the outer stop still settles the duration when the work never resumed")
				}
			})
		})
	}
}
