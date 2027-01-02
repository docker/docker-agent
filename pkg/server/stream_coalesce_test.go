package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"

	"github.com/docker/docker-agent/pkg/api"
	"github.com/docker/docker-agent/pkg/config"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tools"
)

// deltaScript is a turn whose deltas all arrive faster than any window: the
// first delta goes out at once, the rest are held until stream_stopped
// flushes them.
func deltaScript(sessionID string) []runtime.Event {
	return []runtime.Event{
		runtime.StreamStarted(sessionID, "root"),
		runtime.AgentChoice("root", sessionID, "a", "m1"),
		runtime.AgentChoice("root", sessionID, "b", "m1"),
		runtime.AgentChoice("root", sessionID, "c", "m1"),
		runtime.ToolCallOutput("call-1", tools.Tool{Name: "shell"}, "1", "root"),
		runtime.ToolCallOutput("call-1", tools.Tool{Name: "shell"}, "2", "root"),
		runtime.StreamStopped(sessionID, "root", "normal"),
	}
}

func TestRunAgent_CoalescesStreamingDeltas(t *testing.T) {
	t.Parallel()

	// An hour-long window makes the merge deterministic: nothing but
	// stream_stopped can flush the held deltas.
	frames := runAgentFrames(t, WithStreamCoalesceWindow(time.Hour))

	assert.Equal(t, []string{
		"stream_started",
		"agent_choice:a",
		"agent_choice:bc",
		"tool_call_output:12",
		"stream_stopped",
	}, frames)
}

func TestRunAgent_StreamCoalescingCanBeDisabled(t *testing.T) {
	t.Parallel()

	frames := runAgentFrames(t, WithStreamCoalesceWindow(0))

	assert.Equal(t, []string{
		"stream_started",
		"agent_choice:a",
		"agent_choice:b",
		"agent_choice:c",
		"tool_call_output:1",
		"tool_call_output:2",
		"stream_stopped",
	}, frames)
}

func TestRecallSession_CoalescesStreamingDeltasBeforeSequencing(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		sess := session.New()
		sm := newTestSessionManager(t, sess, &scriptedStreamRuntime{events: deltaScript(sess.ID)})
		sm.streamCoalesceWindow = time.Hour

		require.NoError(t, sm.recallSession(t.Context(), sess.ID, runtime.QueuedMessage{Content: "wake up"}))
		waitSessionIdle(t, sm, sess.ID)

		seq, ok := sm.LastEventSeq(sess.ID)
		require.True(t, ok)
		require.Equal(t, uint64(5), seq, "merged deltas must take one sequence number each")

		replayed := replaySessionEvents(t, sm, sess.ID, 5)
		assert.Equal(t, "a", replayed[1].(*runtime.AgentChoiceEvent).Content)
		assert.Equal(t, "bc", replayed[2].(*runtime.AgentChoiceEvent).Content)
		assert.Equal(t, "12", replayed[3].(*runtime.ToolCallOutputEvent).Output)
		assert.IsType(t, &runtime.StreamStoppedEvent{}, replayed[4])
	})
}

// runAgentFrames runs one turn of deltaScript through POST
// /api/sessions/:id/agent/:agent and summarises each SSE frame as
// "type[:content]".
func runAgentFrames(t *testing.T, opts ...SessionManagerOpt) []string {
	t.Helper()

	ctx := t.Context()
	store := session.NewInMemorySessionStore()
	sess := session.New()
	require.NoError(t, store.AddSession(ctx, sess))

	sm := NewSessionManager(ctx, config.Sources{}, store, 0, &config.RuntimeConfig{}, opts...)
	sm.AttachRuntime(ctx, sess.ID, &scriptedStreamRuntime{events: deltaScript(sess.ID)}, sess)
	addr := startAttachedServer(t, ctx, sm)

	body := httpDoTCP(t, ctx, http.MethodPost, addr+"/api/sessions/"+sess.ID+"/agent/agent.yaml/root",
		api.RunAgentRequest{Messages: []api.Message{{Content: "hi"}}})

	var frames []string
	for frame := range strings.SplitSeq(strings.TrimSpace(string(body)), "\n\n") {
		var event struct {
			Type    string `json:"type"`
			Content string `json:"content"`
			Output  string `json:"output"`
		}
		require.NoError(t, json.Unmarshal([]byte(strings.TrimPrefix(frame, "data: ")), &event))
		summary := event.Type
		if text := event.Content + event.Output; text != "" {
			summary += ":" + text
		}
		frames = append(frames, summary)
	}
	return frames
}

type budgetWarningSSEWriter struct {
	*httptest.ResponseRecorder

	cancel           context.CancelFunc
	failOnMerged     bool
	failOnFlush      bool
	cancelAfterFlush bool
	warningWritten   bool
	triggered        bool
}

func (w *budgetWarningSSEWriter) Write(p []byte) (int, error) {
	if w.failOnMerged && strings.Contains(string(p), `"content":"bc"`) {
		// Coalesce has accepted the warning, and is flushing earlier deltas.
		synctest.Wait()
		w.triggered = true
		w.cancel()
		return 0, context.Canceled
	}
	w.warningWritten = strings.Contains(string(p), `"budget_warning_id":"warning-id"`)
	return w.ResponseRecorder.Write(p)
}

func (w *budgetWarningSSEWriter) FlushError() error {
	if w.failOnFlush && w.warningWritten {
		w.triggered = true
		return io.ErrUnexpectedEOF
	}
	w.Flush()
	if w.cancelAfterFlush && w.warningWritten {
		w.triggered = true
		w.cancel()
	}
	return nil
}

func TestRunAgentRetainsBudgetWarningUntilSSEFlush(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name             string
		queued           bool
		failOnMerged     bool
		cancelAfterFlush bool
	}{
		{name: "coalesced_cancel_before_write", failOnMerged: true},
		{name: "mirrored_flush_failure"},
		{name: "queued_flush_failure", queued: true},
		{name: "cancel_after_successful_flush", cancelAfterFlush: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				sess := session.New(session.WithTitle("budget warning delivery"))
				const warningText = "Approaching configured budget limit"
				warning := &runtime.WarningEvent{Type: "warning", SessionID: sess.ID, Message: warningText, BudgetWarningID: "warning-id"}
				stop := &runtime.BudgetExceededEvent{Type: "budget_exceeded", SessionID: sess.ID}
				fake := &scriptedStreamRuntime{events: []runtime.Event{
					runtime.StreamStarted(sess.ID, "root"),
					runtime.AgentChoice("root", sess.ID, "a", "m1"),
					runtime.AgentChoice("root", sess.ID, "b", "m1"),
					runtime.AgentChoice("root", sess.ID, "c", "m1"),
				}}
				sm := newTestSessionManager(t, sess, fake)
				sm.streamCoalesceWindow = time.Hour
				rs, ok := sm.runtimeSessions.Load(sess.ID)
				require.True(t, ok)
				rs.budgetWarningMirrored = true
				if tc.queued {
					sm.retainPOSTWarningFor(sess.ID, nil, warning)
				} else {
					fake.events = append(fake.events, warning)
				}
				fake.events = append(fake.events, stop)
				srv := NewWithManager(sm, "")
				handler := otelhttp.NewHandler(srv.e, "agent-api")
				post := func(ctx context.Context, writer http.ResponseWriter) {
					req := budgetPostRequest(ctx, sess.ID, "continue")
					handler.ServeHTTP(writer, req)
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				first := &budgetWarningSSEWriter{ResponseRecorder: httptest.NewRecorder(), cancel: cancel, failOnMerged: tc.failOnMerged, failOnFlush: !tc.failOnMerged && !tc.cancelAfterFlush, cancelAfterFlush: tc.cancelAfterFlush}
				post(ctx, first)
				require.True(t, first.triggered, "the intended write/flush condition must be reached")
				if tc.failOnMerged {
					assert.NotContains(t, first.Body.String(), warningText)
				}
				cancel()
				waitSessionIdle(t, sm, sess.ID)
				fake.events = []runtime.Event{stop}
				second := httptest.NewRecorder()
				post(t.Context(), second)
				require.Equal(t, http.StatusOK, second.Code)
				body := second.Body.String()
				require.Contains(t, body, `"type":"budget_exceeded"`)
				if tc.cancelAfterFlush {
					assert.Contains(t, first.Body.String(), warningText)
					assert.NotContains(t, body, warningText)
				} else {
					require.Equal(t, 1, strings.Count(body, warningText), body)
					assert.Less(t, strings.Index(body, warningText), strings.Index(body, `"type":"budget_exceeded"`))
				}
				waitSessionIdle(t, sm, sess.ID)
				third := httptest.NewRecorder()
				post(t.Context(), third)
				assert.NotContains(t, third.Body.String(), warningText)
			})
		})
	}
}
