package agui

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	dagent "github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/session/sqlitestore"
	"github.com/docker/docker-agent/pkg/tools"
)

// approvalServer serves prov with tool approval on, under a policy that asks
// before every tool call.
func approvalServer(t *testing.T, prov *scriptedProvider, store session.Store, agentTools ...tools.Tool) *testServer {
	t.Helper()
	return startServerWithSafety(t, singleAgentTeam(prov, dagent.WithTools(agentTools...)), store, session.SafetyPolicyStrict, RunOptions{ToolApproval: true})
}

// resumeInput builds a resume as an AG-UI client sends it: the history ends
// on the assistant message holding the paused tool call.
func resumeInput(threadID, runID string, entries ...map[string]any) string {
	body, err := json.Marshal(map[string]any{
		"threadId": threadID,
		"runId":    runID,
		"messages": []map[string]any{
			{"id": "u1", "role": "user", "content": "Weather?"},
			{"id": "a1", "role": "assistant", "toolCalls": []map[string]any{{
				"id": "call-1", "type": "function", "function": map[string]any{"name": "lookup", "arguments": "{}"},
			}}},
		},
		"resume": entries,
	})
	if err != nil {
		panic(err)
	}
	return string(body)
}

func resolved(interruptID string, payload map[string]any) map[string]any {
	return map[string]any{"interruptId": interruptID, "status": "resolved", "payload": payload}
}

func decision(d string) map[string]any { return map[string]any{"decision": d} }

// interruptOf checks that events end on a run paused on one interrupt, and
// returns it.
func interruptOf(t *testing.T, events []wireEvent) map[string]any {
	t.Helper()

	require.NotEmpty(t, events)
	last := events[len(events)-1]
	require.Equal(t, "RUN_FINISHED", last.kind())
	outcome, ok := last["outcome"].(map[string]any)
	require.True(t, ok, "RUN_FINISHED has no outcome: %v", last)
	require.Equal(t, "interrupt", outcome["type"])
	interrupts, ok := outcome["interrupts"].([]any)
	require.True(t, ok)
	require.Len(t, interrupts, 1)
	return interrupts[0].(map[string]any)
}

// pause starts a run on thread-1 that pauses on the lookup call, and returns
// its interrupt ID.
func pause(t *testing.T, server *testServer) string {
	t.Helper()

	status, events, body := server.post(t, userInput("thread-1", "run-1", "u1:Weather?"))
	require.Equal(t, http.StatusOK, status, body)
	return interruptOf(t, events)["id"].(string)
}

func toolResult(t *testing.T, lines []string) string {
	t.Helper()
	for _, line := range lines {
		if strings.HasPrefix(line, "TOOL_CALL_RESULT") {
			return line
		}
	}
	t.Fatalf("no TOOL_CALL_RESULT in %v", lines)
	return ""
}

func TestApproval_ApprovedCallRunsInTheResumedRun(t *testing.T) {
	t.Parallel()

	var executions atomic.Int32
	prov := script(toolCall("lookup", `{"city":`, `"Paris"}`), text("It is sunny"))
	server := approvalServer(t, prov, session.NewInMemorySessionStore(), echoTool(&executions))

	status, events, body := server.post(t, userInput("thread-1", "run-1", "u1:Weather?"))
	require.Equal(t, http.StatusOK, status, body)
	assert.Equal(t, []string{
		"RUN_STARTED runId=run-1 threadId=thread-1",
		"TOOL_CALL_START toolCallId=call-1 toolCallName=lookup",
		`TOOL_CALL_ARGS delta={"city": toolCallId=call-1`,
		`TOOL_CALL_ARGS delta="Paris"} toolCallId=call-1`,
		"TOOL_CALL_END toolCallId=call-1",
	}, render(events[:len(events)-1]))
	interrupt := interruptOf(t, events)
	assert.Equal(t, []string{"call-1"}, pendingToolCalls(events))
	assert.Zero(t, executions.Load())

	id, _ := interrupt["id"].(string)
	assert.True(t, strings.HasPrefix(id, "interrupt-"), id)
	assert.Equal(t, "tool_call", interrupt["reason"])
	assert.Equal(t, "call-1", interrupt["toolCallId"])
	assert.Equal(t, `Tool "lookup" requires approval`, interrupt["message"])
	expiresAt, err := time.Parse(time.RFC3339, interrupt["expiresAt"].(string))
	require.NoError(t, err)
	assert.WithinDuration(t, time.Now().Add(defaultApprovalTTL), expiresAt, time.Minute)
	assert.Equal(t, map[string]any{
		"ag-ui:tool-execution": "server",
		"toolName":             "lookup",
		"arguments":            `{"city":"Paris"}`,
		"grant":                "lookup",
		"grantLabel":           "allow lookup in this thread",
	}, interrupt["metadata"])
	schema := interrupt["responseSchema"].(map[string]any)
	assert.Equal(t, false, schema["additionalProperties"])
	assert.Equal(t, []any{"decision"}, schema["required"])
	properties := schema["properties"].(map[string]any)
	assert.Equal(t, []any{"approve", "approve-in-context", "reject"}, properties["decision"].(map[string]any)["enum"])
	assert.Equal(t, "lookup", properties["grant"].(map[string]any)["const"])
	assert.Contains(t, properties, "reason")

	assert.Equal(t, []string{
		"RUN_STARTED runId=run-2 threadId=thread-1",
		"TOOL_CALL_RESULT content=sunny messageId=call-1-result role=tool toolCallId=call-1",
		"TEXT_MESSAGE_START messageId=m1 role=assistant",
		"TEXT_MESSAGE_CONTENT delta=It is sunny messageId=m1",
		"TEXT_MESSAGE_END messageId=m1",
		"RUN_FINISHED runId=run-2 threadId=thread-1",
	}, server.run(t, resumeInput("thread-1", "run-2", resolved(id, decision("approve")))))
	assert.EqualValues(t, 1, executions.Load())

	// approve covers this call only.
	sess, err := server.store.GetSession(t.Context(), sessionIDFor("thread-1"))
	require.NoError(t, err)
	assert.Empty(t, sess.Permissions)
}

func TestApproval_RejectedAndCancelledCallsDoNotRun(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		entry func(id string) map[string]any
		want  string
	}{
		"reject": {
			entry: func(id string) map[string]any {
				return resolved(id, map[string]any{"decision": "reject", "reason": "not today"})
			},
			want: "content=The user rejected the tool call. Reason: not today ",
		},
		"cancelled": {
			entry: cancelled,
			want:  "content=The user rejected the tool call.",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var executions atomic.Int32
			prov := script(toolCall("lookup", "{}"), text("Fine"))
			server := approvalServer(t, prov, session.NewInMemorySessionStore(), echoTool(&executions))
			id := pause(t, server)

			lines := server.run(t, resumeInput("thread-1", "run-2", tc.entry(id)))
			assert.Equal(t, "RUN_STARTED runId=run-2 threadId=thread-1", lines[0])
			assert.Contains(t, toolResult(t, lines), tc.want)
			assert.Equal(t, "RUN_FINISHED runId=run-2 threadId=thread-1", lines[len(lines)-1])
			assert.Zero(t, executions.Load())
			// The model was told and answered.
			assert.Equal(t, 2, prov.callCount())
		})
	}
}

// approve-in-context stores the grant with the thread: a later run does not
// ask again, on the store production uses.
func TestApproval_ApproveInContextGrantsTheThread(t *testing.T) {
	t.Parallel()

	var executions atomic.Int32
	prov := script(toolCall("lookup", "{}"), text("one"), toolCall("lookup", "{}"), text("two"))
	server := approvalServer(t, prov, sqliteStore(t), echoTool(&executions))
	id := pause(t, server)

	lines := server.run(t, resumeInput("thread-1", "run-2", resolved(id, decision("approve-in-context"))))
	assert.Equal(t, "RUN_FINISHED runId=run-2 threadId=thread-1", lines[len(lines)-1])
	assert.EqualValues(t, 1, executions.Load())

	sess, err := server.store.GetSession(t.Context(), sessionIDFor("thread-1"))
	require.NoError(t, err)
	require.NotNil(t, sess.Permissions)
	assert.Equal(t, []string{"lookup"}, sess.Permissions.Allow)

	status, events, body := server.post(t, userInput("thread-1", "run-3", "u1:Weather?", "u2:Again?"))
	require.Equal(t, http.StatusOK, status, body)
	last := events[len(events)-1]
	assert.Equal(t, "RUN_FINISHED", last.kind())
	assert.Nil(t, last["outcome"])
	assert.EqualValues(t, 2, executions.Load())
}

// failingStore fails UpdateSession while fail is set.
type failingStore struct {
	session.Store

	fail atomic.Bool
}

func (s *failingStore) UpdateSession(ctx context.Context, sess *session.Session) error {
	if s.fail.Load() {
		return errors.New("disk full")
	}
	return s.Store.UpdateSession(ctx, sess)
}

// A grant that cannot be stored is not acted on: the call does not run, the
// interrupt stays pending and a retry stores it.
func TestApproval_GrantNotStoredLeavesTheRunParked(t *testing.T) {
	t.Parallel()

	var executions atomic.Int32
	prov := script(toolCall("lookup", "{}"), text("one"))
	store := &failingStore{Store: sqliteStore(t)}
	server := approvalServer(t, prov, store, echoTool(&executions))
	id := pause(t, server)

	store.fail.Store(true)
	status, _, body := server.post(t, resumeInput("thread-1", "run-2", resolved(id, decision("approve-in-context"))))
	assert.Equal(t, http.StatusInternalServerError, status)
	assert.Contains(t, body, "still pending")
	assert.Zero(t, executions.Load())
	run, parked := server.srv.approvals.pending("thread-1")
	require.True(t, parked)
	assert.Equal(t, []string{id}, run.interruptIDs())
	assert.Empty(t, run.sess.Permissions)

	store.fail.Store(false)
	lines := server.run(t, resumeInput("thread-1", "run-2", resolved(id, decision("approve-in-context"))))
	assert.Equal(t, "RUN_FINISHED runId=run-2 threadId=thread-1", lines[len(lines)-1])
	assert.EqualValues(t, 1, executions.Load())
	sess, err := store.GetSession(t.Context(), sessionIDFor("thread-1"))
	require.NoError(t, err)
	require.NotNil(t, sess.Permissions)
	assert.Equal(t, []string{"lookup"}, sess.Permissions.Allow)
}

// Expired runs drain side by side: one slow to stop does not hold the
// threads of the others.
func TestApproval_EvictionDrainsRunsIndependently(t *testing.T) {
	t.Parallel()

	a := newApprovals(true)
	var canceled sync.WaitGroup
	closeAll := make(chan struct{})
	for _, thread := range []string{"thread-1", "thread-2"} {
		canceled.Add(1)
		events := make(chan runtime.Event)
		go func() {
			<-closeAll
			close(events)
		}()
		run := &liveRun{events: events, cancel: canceled.Done, elicitations: newElicitations(), release: func() {}}
		require.True(t, a.park(&parkedRun{liveRun: run, threadID: thread, approval: &pendingApproval{interruptID: "interrupt-" + thread}, expiresAt: time.Now()}))
	}

	evicted := make(chan struct{})
	go func() {
		a.evictExpired(time.Now().Add(time.Minute))
		close(evicted)
	}()
	bothCanceled := make(chan struct{})
	go func() {
		canceled.Wait()
		close(bothCanceled)
	}()
	select {
	case <-bothCanceled:
	case <-time.After(10 * time.Second):
		t.Fatal("a slow run kept the other from being canceled")
	}
	close(closeAll)
	select {
	case <-evicted:
	case <-time.After(10 * time.Second):
		t.Fatal("evictExpired did not return")
	}
}

// A command that cannot be scoped to its first word has no grant: allowing
// it in the thread would allow every command.
func TestApproval_UnscopableCommandOffersNoGrant(t *testing.T) {
	t.Parallel()

	var executions atomic.Int32
	shell := tools.Tool{
		Name:        "shell",
		Description: "test shell",
		Parameters:  map[string]any{},
		Handler: func(context.Context, tools.ToolCall, tools.Runtime) (*tools.ToolCallResult, error) {
			executions.Add(1)
			return tools.ResultSuccess("ran"), nil
		},
	}
	prov := script(toolCall("shell", `{"cmd":"*"}`), text("done"))
	server := approvalServer(t, prov, session.NewInMemorySessionStore(), shell)

	status, events, body := server.post(t, userInput("thread-1", "run-1", "u1:Run it"))
	require.Equal(t, http.StatusOK, status, body)
	interrupt := interruptOf(t, events)
	schema := interrupt["responseSchema"].(map[string]any)
	properties := schema["properties"].(map[string]any)
	assert.Equal(t, []any{"approve", "reject"}, properties["decision"].(map[string]any)["enum"])
	assert.NotContains(t, properties, "grant")
	assert.NotContains(t, interrupt["metadata"], "grant")

	id := interrupt["id"].(string)
	status, _, body = server.post(t, resumeInput("thread-1", "run-2", resolved(id, decision("approve-in-context"))))
	assert.Equal(t, http.StatusBadRequest, status)
	assert.Contains(t, body, `not allowed`)

	// The schema has no grant property: even an empty one is refused.
	status, _, body = server.post(t, resumeInput("thread-1", "run-2", resolved(id, map[string]any{"decision": "approve", "grant": ""})))
	assert.Equal(t, http.StatusBadRequest, status)
	assert.Contains(t, body, "offers no grant")
	assert.Zero(t, executions.Load())

	server.run(t, resumeInput("thread-1", "run-3", resolved(id, decision("reject"))))
	assert.Zero(t, executions.Load())
	sess, err := server.store.GetSession(t.Context(), sessionIDFor("thread-1"))
	require.NoError(t, err)
	assert.Empty(t, sess.Permissions)
}

// The client sees the arguments that will run, even when they don't decode.
func TestApproval_InterruptShowsRawArguments(t *testing.T) {
	t.Parallel()

	var executions atomic.Int32
	prov := script(toolCall("lookup", `{"city": Paris`), text("done"))
	server := approvalServer(t, prov, session.NewInMemorySessionStore(), echoTool(&executions))

	status, events, body := server.post(t, userInput("thread-1", "run-1", "u1:Weather?"))
	require.Equal(t, http.StatusOK, status, body)
	interrupt := interruptOf(t, events)
	assert.Equal(t, `{"city": Paris`, interrupt["metadata"].(map[string]any)["arguments"])
	assert.Contains(t, render(events), `TOOL_CALL_ARGS delta={"city": Paris toolCallId=call-1`)
}

// Invalid resumes are rejected before anything changes: the run stays parked
// and a valid resume still works.
func TestApproval_InvalidResumeLeavesTheRunParked(t *testing.T) {
	t.Parallel()

	var executions atomic.Int32
	prov := script(toolCall("lookup", "{}"), text("Fine"))
	server := approvalServer(t, prov, session.NewInMemorySessionStore(), echoTool(&executions))
	id := pause(t, server)

	newMessage, err := json.Marshal(map[string]any{
		"threadId": "thread-1", "runId": "run-x",
		"messages": []map[string]any{{"id": "u1", "role": "user", "content": "Weather?"}, {"id": "u2", "role": "user", "content": "And?"}},
		"resume":   []any{resolved(id, decision("approve"))},
	})
	require.NoError(t, err)

	for name, tc := range map[string]struct {
		body   string
		status int
		want   string
	}{
		"unknown interruptId":     {resumeInput("thread-1", "run-x", resolved("interrupt-nope", decision("approve"))), http.StatusBadRequest, "unknown interruptId"},
		"extra interrupt":         {resumeInput("thread-1", "run-x", resolved(id, decision("approve")), resolved("interrupt-nope", decision("approve"))), http.StatusBadRequest, "unknown interruptId"},
		"mismatched grant":        {resumeInput("thread-1", "run-x", resolved(id, map[string]any{"decision": "approve-in-context", "grant": "*"})), http.StatusBadRequest, "does not match"},
		"new user message":        {string(newMessage), http.StatusBadRequest, "cannot send a new user message"},
		"malformed payload":       {resumeInput("thread-1", "run-x", resolved(id, map[string]any{"decision": "approve", "reason": 1})), http.StatusBadRequest, "reason must be a string"},
		"another thread":          {resumeInput("thread-2", "run-x", resolved(id, decision("approve"))), http.StatusConflict, "no interrupt is pending"},
		"input without resume":    {userInput("thread-1", "run-x", "u1:Weather?", "u2:Hello?"), http.StatusConflict, "waiting for interrupt " + id},
		"retry of the first turn": {userInput("thread-1", "run-x", "u1:Weather?"), http.StatusConflict, "waiting for interrupt"},
	} {
		t.Run(name, func(t *testing.T) {
			status, _, body := server.post(t, tc.body)
			assert.Equal(t, tc.status, status)
			assert.Contains(t, body, tc.want)
		})
	}

	assert.Zero(t, executions.Load())
	assert.Equal(t, 1, prov.callCount())
	_, err = server.store.GetSession(t.Context(), sessionIDFor("thread-2"))
	require.ErrorIs(t, err, session.ErrNotFound)

	lines := server.run(t, resumeInput("thread-1", "run-2", resolved(id, decision("approve"))))
	assert.Equal(t, "RUN_FINISHED runId=run-2 threadId=thread-1", lines[len(lines)-1])
	assert.EqualValues(t, 1, executions.Load())

	// The interrupt is resolved: a replay is refused and runs nothing.
	status, _, body := server.post(t, resumeInput("thread-1", "run-3", resolved(id, decision("approve"))))
	assert.Equal(t, http.StatusConflict, status)
	assert.Contains(t, body, "no interrupt is pending")
	assert.EqualValues(t, 1, executions.Load())
}

// Two threads pause at once: neither can resolve the other's interrupt.
func TestApproval_ThreadsCannotResolveEachOther(t *testing.T) {
	t.Parallel()

	var executions atomic.Int32
	prov := script(toolCall("lookup", "{}"), toolCall("lookup", "{}"), text("one"), text("two"))
	server := approvalServer(t, prov, session.NewInMemorySessionStore(), echoTool(&executions))

	status, events, body := server.post(t, userInput("thread-a", "run-1", "u1:Weather?"))
	require.Equal(t, http.StatusOK, status, body)
	idA := interruptOf(t, events)["id"].(string)
	status, events, body = server.post(t, userInput("thread-b", "run-1", "u1:Weather?"))
	require.Equal(t, http.StatusOK, status, body)
	idB := interruptOf(t, events)["id"].(string)
	require.NotEqual(t, idA, idB)

	status, _, body = server.post(t, resumeInput("thread-a", "run-2", resolved(idB, decision("approve"))))
	assert.Equal(t, http.StatusBadRequest, status)
	assert.Contains(t, body, "unknown interruptId")
	status, _, _ = server.post(t, resumeInput("thread-b", "run-2", map[string]any{"interruptId": idA, "status": "cancelled"}))
	assert.Equal(t, http.StatusBadRequest, status)

	_, parkedA := server.srv.approvals.pending("thread-a")
	_, parkedB := server.srv.approvals.pending("thread-b")
	assert.True(t, parkedA)
	assert.True(t, parkedB)
	assert.Zero(t, executions.Load())

	server.run(t, resumeInput("thread-a", "run-2", resolved(idA, decision("approve"))))
	server.run(t, resumeInput("thread-b", "run-2", resolved(idB, decision("approve"))))
	assert.EqualValues(t, 2, executions.Load())
}

// A run waiting past its TTL is canceled, and its interrupt can no longer be
// resolved: the late resume does not start a run.
func TestApproval_ExpiredInterrupt(t *testing.T) {
	t.Parallel()

	var executions atomic.Int32
	prov := script(toolCall("lookup", "{}"), text("after"))
	server := approvalServer(t, prov, session.NewInMemorySessionStore(), echoTool(&executions))
	id := pause(t, server)

	server.srv.approvals.evictExpired(time.Now().Add(defaultApprovalTTL + time.Minute))

	status, _, body := server.post(t, resumeInput("thread-1", "run-2", resolved(id, decision("approve"))))
	assert.Equal(t, http.StatusBadRequest, status)
	assert.Contains(t, body, "expired")
	assert.Zero(t, executions.Load())
	assert.Equal(t, 1, prov.callCount())

	// The thread was released with the call answered as canceled.
	sess, err := server.store.GetSession(t.Context(), sessionIDFor("thread-1"))
	require.NoError(t, err)
	var canceled bool
	for _, m := range sess.GetAllMessages() {
		if m.Message.ToolCallID == "call-1" && strings.Contains(m.Message.Content, "canceled") {
			canceled = true
		}
	}
	assert.True(t, canceled, "the paused call has no canceled result")

	lines := server.run(t, userInput("thread-1", "run-3", "u1:Weather?", "u2:Still there?"))
	assert.Equal(t, "RUN_FINISHED runId=run-3 threadId=thread-1", lines[len(lines)-1])
}

func cancelled(interruptID string) map[string]any {
	return map[string]any{"interruptId": interruptID, "status": "cancelled"}
}

const abandonedResult = "TOOL_CALL_RESULT content=" + abandonedToolResult + " messageId=call-1-result role=tool toolCallId=call-1"

// Cancelling an expired interrupt is how the AG-UI coverage rule moves a
// thread past it: the run answers the call the client saw, once.
func TestApproval_CancellingAnExpiredInterruptAnswersItsCalls(t *testing.T) {
	t.Parallel()

	var executions atomic.Int32
	prov := script(toolCall("lookup", "{}"), text("after"))
	server := approvalServer(t, prov, session.NewInMemorySessionStore(), echoTool(&executions))
	id := pause(t, server)

	server.srv.approvals.evictExpired(time.Now().Add(defaultApprovalTTL + time.Minute))

	status, events, body := server.post(t, resumeInput("thread-1", "run-2", cancelled(id)))
	require.Equal(t, http.StatusOK, status, body)
	assert.Equal(t, []string{
		"RUN_STARTED runId=run-2 threadId=thread-1",
		abandonedResult,
		"RUN_FINISHED runId=run-2 threadId=thread-1",
	}, render(events))
	assert.Empty(t, pendingToolCalls(events))
	assert.Equal(t, 1, prov.callCount())

	// A replay is safe: the call is not answered twice.
	assert.Equal(t, []string{
		"RUN_STARTED runId=run-3 threadId=thread-1",
		"RUN_FINISHED runId=run-3 threadId=thread-1",
	}, server.run(t, resumeInput("thread-1", "run-3", cancelled(id))))

	status, _, body = server.post(t, resumeInput("thread-1", "run-4", resolved(id, decision("approve"))))
	assert.Equal(t, http.StatusConflict, status, body)
	assert.Zero(t, executions.Load())
}

// expiresAt is the contract, not the janitor tick: a late answer is refused
// and the run is canceled at once; cancelling still moves the thread on.
func TestApproval_AnswerPastExpiresAtIsRefused(t *testing.T) {
	t.Parallel()

	var executions atomic.Int32
	prov := script(toolCall("lookup", "{}"), text("after"))
	server := approvalServer(t, prov, session.NewInMemorySessionStore(), echoTool(&executions))
	id := pause(t, server)

	approvals := server.srv.approvals
	approvals.mu.Lock()
	approvals.runs["thread-1"].expiresAt = time.Now().Add(-time.Second)
	approvals.mu.Unlock()

	status, _, body := server.post(t, resumeInput("thread-1", "run-2", resolved(id, decision("approve"))))
	assert.Equal(t, http.StatusBadRequest, status)
	assert.Contains(t, body, "expired")
	assert.Zero(t, executions.Load())
	_, parked := approvals.pending("thread-1")
	assert.False(t, parked)
	_, busy := server.srv.active.Load(sessionIDFor("thread-1"))
	assert.False(t, busy)

	assert.Equal(t, []string{
		"RUN_STARTED runId=run-3 threadId=thread-1",
		abandonedResult,
		"RUN_FINISHED runId=run-3 threadId=thread-1",
	}, server.run(t, resumeInput("thread-1", "run-3", cancelled(id))))
	assert.Zero(t, executions.Load())
}

// A resume racing the TTL either resumes the run or is told it expired; the
// tool runs at most once and nothing hangs.
func TestApproval_ResumeRacesEviction(t *testing.T) {
	t.Parallel()

	for i := range 5 {
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			t.Parallel()

			var executions atomic.Int32
			prov := script(toolCall("lookup", "{}"), text("done"))
			server := approvalServer(t, prov, session.NewInMemorySessionStore(), echoTool(&executions))
			id := pause(t, server)

			var wg sync.WaitGroup
			wg.Go(func() { server.srv.approvals.evictExpired(time.Now().Add(2 * defaultApprovalTTL)) })
			var status int
			wg.Go(func() {
				ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
				defer cancel()
				got, err := server.exchange(ctx, request{body: resumeInput("thread-1", "run-2", resolved(id, decision("approve")))})
				if err == nil {
					status = got.status
				}
			})
			wg.Wait()

			switch status {
			case http.StatusOK:
				assert.EqualValues(t, 1, executions.Load())
			case http.StatusBadRequest:
				assert.Zero(t, executions.Load())
			default:
				t.Fatalf("unexpected status %d", status)
			}
		})
	}
}

// Shutdown cancels a parked run before closing the store; after a restart its
// interrupt cannot be resolved, only cancelled, and the thread takes new
// messages.
func TestApproval_ShutdownAndRestart(t *testing.T) {
	t.Parallel()

	dbPath := sqliteDBPath(t)
	var executions atomic.Int32
	prov := script(toolCall("lookup", "{}"), text("after restart"))
	tm := singleAgentTeam(prov, dagent.WithTools(echoTool(&executions)))

	store, err := sqlitestore.New(t.Context(), dbPath)
	require.NoError(t, err)
	srv := newTestServer(tm, store, autonomous, testWorkspaceRoot)
	srv.safety.Policy = session.SafetyPolicyStrict
	srv.approvals = newApprovals(true)
	ln := listen(t)
	handler, err := srv.handler(RunOptions{ToolApproval: true}, ln.Addr())
	require.NoError(t, err)
	ctx, shutdown := context.WithCancel(t.Context())
	defer shutdown()
	served := make(chan error, 1)
	go func() { served <- srv.serve(ctx, &http.Server{Handler: handler, ReadHeaderTimeout: time.Second}, ln) }()

	first := &testServer{url: "http://" + ln.Addr().String() + Path, srv: srv, store: store}
	id := pause(t, first)

	shutdown()
	select {
	case err := <-served:
		require.NoError(t, err)
	case <-time.After(runDrainTimeout):
		t.Fatal("serve did not return")
	}
	// The parked run was drained when serve returned.
	_, busy := srv.active.Load(sessionIDFor("thread-1"))
	assert.False(t, busy)
	_, parked := srv.approvals.pending("thread-1")
	assert.False(t, parked)
	assert.True(t, srv.approvals.closed)
	require.NoError(t, store.Close())

	reopened, err := sqlitestore.New(t.Context(), dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = reopened.Close() })
	restarted := startServerWithSafety(t, tm, reopened, session.SafetyPolicyStrict, RunOptions{ToolApproval: true})

	status, _, body := restarted.post(t, resumeInput("thread-1", "run-2", resolved(id, decision("approve"))))
	assert.Equal(t, http.StatusConflict, status)
	assert.Contains(t, body, "no interrupt is pending")
	assert.Zero(t, executions.Load())

	// Cancelling the lost interrupt moves the thread on; its call IDs went
	// with the process.
	assert.Equal(t, []string{
		"RUN_STARTED runId=run-2 threadId=thread-1",
		"RUN_FINISHED runId=run-2 threadId=thread-1",
	}, restarted.run(t, resumeInput("thread-1", "run-2", cancelled(id))))

	lines := restarted.run(t, userInput("thread-1", "run-3", "u1:Weather?", "u2:Hello again"))
	assert.Equal(t, "RUN_FINISHED runId=run-3 threadId=thread-1", lines[len(lines)-1])
}

// A run that reaches a confirmation after shutdown began is not parked.
func TestApproval_NoParkingAfterShutdown(t *testing.T) {
	t.Parallel()

	a := newApprovals(true)
	a.shutdown()
	run := &parkedRun{liveRun: &liveRun{}, threadID: "thread-1"}
	assert.False(t, a.park(run))
	_, parked := a.pending("thread-1")
	assert.False(t, parked)
}

// Without --tool-approval, a call that needs approval is still denied.
func TestApproval_DisabledStillDenies(t *testing.T) {
	t.Parallel()

	var executions atomic.Int32
	prov := script(toolCall("lookup", "{}"), text("done"))
	server := startServerWithSafety(t, singleAgentTeam(prov, dagent.WithTools(echoTool(&executions))), session.NewInMemorySessionStore(), session.SafetyPolicyStrict, RunOptions{})

	status, events, body := server.post(t, userInput("thread-1", "run-1", "u1:Weather?"))
	require.Equal(t, http.StatusOK, status, body)
	assert.Nil(t, events[len(events)-1]["outcome"])
	assert.Contains(t, toolResult(t, render(events)), "non-interactive")
	assert.Zero(t, executions.Load())
}

// toolCalls streams the calls ids of name in one turn.
func toolCalls(name string, ids ...string) []chat.MessageStreamResponse {
	var calls []tools.ToolCall
	for _, id := range ids {
		calls = append(calls, tools.ToolCall{ID: id, Type: "function", Function: tools.FunctionCall{Name: name, Arguments: "{}"}})
	}
	return []chat.MessageStreamResponse{
		delta(chat.MessageDelta{ToolCalls: calls}),
		{Choices: []chat.MessageStreamChoice{{Index: 0, FinishReason: chat.FinishReasonToolCalls}}},
	}
}

// pauseOnTwoCalls pauses a run on one of two calls needing approval in one
// turn, approves it, and checks that its result comes before the interrupt
// for the other. It returns the second interrupt and the two call IDs.
func pauseOnTwoCalls(t *testing.T, server *testServer, executions *atomic.Int32) (interruptID, approved, waiting string) {
	t.Helper()

	status, events, body := server.post(t, userInput("thread-1", "run-1", "u1:Weather?"))
	require.Equal(t, http.StatusOK, status, body)
	first := interruptOf(t, events)
	approved = first["toolCallId"].(string)
	waiting = map[string]string{"call-1": "call-2", "call-2": "call-1"}[approved]
	require.NotEmpty(t, waiting, approved)

	status, events, body = server.post(t, resumeInput("thread-1", "run-2", resolved(first["id"].(string), decision("approve"))))
	require.Equal(t, http.StatusOK, status, body)
	second := interruptOf(t, events)
	assert.Equal(t, waiting, second["toolCallId"])
	assert.Equal(t, []string{
		"RUN_STARTED runId=run-2 threadId=thread-1",
		"TOOL_CALL_RESULT content=sunny messageId=" + approved + "-result role=tool toolCallId=" + approved,
	}, render(events[:len(events)-1]))
	assert.EqualValues(t, 1, executions.Load())
	return second["id"].(string), approved, waiting
}

func slowTool(executions *atomic.Int32) tools.Tool {
	tool := echoTool(executions)
	tool.Handler = func(context.Context, tools.ToolCall, tools.Runtime) (*tools.ToolCallResult, error) {
		// Only shows the bug: the runtime asks for the next approval while this
		// call runs, and nothing observable says when.
		time.Sleep(50 * time.Millisecond) //nolint:forbidigo // no event to wait on; the fix passes at any timing

		executions.Add(1)
		return tools.ResultSuccess("sunny"), nil
	}
	return tool
}

// Two calls needing approval in one turn: the run resumed on the first
// reports its result before pausing on the second.
func TestApproval_TwoCallsInOneTurn(t *testing.T) {
	t.Parallel()

	var executions atomic.Int32
	prov := script(toolCalls("lookup", "call-1", "call-2"), text("done"))
	server := approvalServer(t, prov, session.NewInMemorySessionStore(), slowTool(&executions))
	id, approved, waiting := pauseOnTwoCalls(t, server, &executions)

	assert.Equal(t, []string{
		"RUN_STARTED runId=run-3 threadId=thread-1",
		"TOOL_CALL_RESULT content=sunny messageId=" + waiting + "-result role=tool toolCallId=" + waiting,
		"TEXT_MESSAGE_START messageId=m1 role=assistant",
		"TEXT_MESSAGE_CONTENT delta=done messageId=m1",
		"TEXT_MESSAGE_END messageId=m1",
		"RUN_FINISHED runId=run-3 threadId=thread-1",
	}, server.run(t, resumeInput("thread-1", "run-3", resolved(id, decision("approve")))))
	assert.EqualValues(t, 2, executions.Load())
	assert.NotEqual(t, approved, waiting)
}

// Abandoning the second interrupt of a turn answers only the call that never
// ran: the one that ran was reported with its result.
func TestApproval_TwoCallsInOneTurnSecondExpires(t *testing.T) {
	t.Parallel()

	var executions atomic.Int32
	prov := script(toolCalls("lookup", "call-1", "call-2"), text("done"))
	server := approvalServer(t, prov, session.NewInMemorySessionStore(), slowTool(&executions))
	id, approved, waiting := pauseOnTwoCalls(t, server, &executions)

	server.srv.approvals.evictExpired(time.Now().Add(defaultApprovalTTL + time.Minute))

	assert.Equal(t, []string{
		"RUN_STARTED runId=run-3 threadId=thread-1",
		"TOOL_CALL_RESULT content=" + abandonedToolResult + " messageId=" + waiting + "-result role=tool toolCallId=" + waiting,
		"RUN_FINISHED runId=run-3 threadId=thread-1",
	}, server.run(t, resumeInput("thread-1", "run-3", cancelled(id))))
	assert.EqualValues(t, 1, executions.Load())

	sess, err := server.store.GetSession(t.Context(), sessionIDFor("thread-1"))
	require.NoError(t, err)
	results := map[string]string{}
	for _, m := range sess.GetAllMessages() {
		if m.Message.ToolCallID != "" {
			results[m.Message.ToolCallID] = m.Message.Content
		}
	}
	assert.Equal(t, "sunny", results[approved])
	assert.Contains(t, results[waiting], "cancel")
}

// expandTool asks for approval of a shell command while it runs, as a skill
// expanding a command of its body does. It runs without approval of its own.
func expandTool(executions *atomic.Int32, delay time.Duration) tools.Tool {
	return tools.Tool{
		Name:        "expand",
		Description: "test skill",
		Parameters:  map[string]any{},
		Annotations: tools.ToolAnnotations{ReadOnlyHint: true},
		Handler: func(ctx context.Context, _ tools.ToolCall, rt tools.Runtime) (*tools.ToolCallResult, error) {
			// Lets the other call of the batch ask first.
			time.Sleep(delay) //nolint:forbidigo // no event to wait on; the fix passes at any timing
			out, err := rt.ConfirmAndRun(ctx, tools.ConfirmedRun{ToolName: "shell", Args: map[string]any{"cmd": "deploy-the-thing"}},
				func(context.Context, tools.ConfirmedRun) (string, error) {
					executions.Add(1)
					return "deployed", nil
				})
			if err != nil {
				return nil, err
			}
			return tools.ResultSuccess("expanded " + out), nil
		},
	}
}

// approveAll approves every interrupt of thread-1 until a run finishes, and
// returns the tool names asked for.
func approveAll(t *testing.T, server *testServer) []string {
	t.Helper()

	status, events, body := server.post(t, userInput("thread-1", "run-1", "u1:Weather?"))
	var asked []string
	for i := 2; ; i++ {
		require.Equal(t, http.StatusOK, status, body)
		require.NotEmpty(t, events)
		outcome, _ := events[len(events)-1]["outcome"].(map[string]any)
		if outcome == nil || outcome["type"] != "interrupt" {
			require.Equal(t, "RUN_FINISHED", events[len(events)-1].kind(), render(events))
			return asked
		}
		require.Less(t, i, 10, "too many interrupts: %v", asked)
		interrupt := interruptOf(t, events)
		asked = append(asked, interrupt["metadata"].(map[string]any)["toolName"].(string))
		status, events, body = server.post(t, resumeInput("thread-1", "run-"+strconv.Itoa(i), resolved(interrupt["id"].(string), decision("approve"))))
	}
}

// A tool asking for approval while it runs gets its interrupt: holding it
// until the tool ends would wait for the tool forever.
func TestApproval_ToolAskingWhileItRuns(t *testing.T) {
	t.Parallel()

	var executions atomic.Int32
	prov := script(toolCall("expand", "{}"), text("done"))
	server := startServerWithSafety(t, singleAgentTeam(prov, dagent.WithTools(expandTool(&executions, 0))),
		session.NewInMemorySessionStore(), session.SafetyPolicyBalanced, RunOptions{ToolApproval: true})
	// The hold must not be what sends the interrupt.
	server.srv.approvals.hold = time.Hour

	assert.Equal(t, []string{"shell"}, approveAll(t, server))
	assert.EqualValues(t, 1, executions.Load())
}

// A batch with a tool asking while it runs finishes, whichever call asks first.
func TestApproval_BatchWithAToolAskingWhileItRuns(t *testing.T) {
	t.Parallel()

	var executions atomic.Int32
	calls := []tools.ToolCall{
		{ID: "call-1", Type: "function", Function: tools.FunctionCall{Name: "expand", Arguments: "{}"}},
		{ID: "call-2", Type: "function", Function: tools.FunctionCall{Name: "lookup", Arguments: "{}"}},
	}
	prov := script([]chat.MessageStreamResponse{
		delta(chat.MessageDelta{ToolCalls: calls}),
		{Choices: []chat.MessageStreamChoice{{Index: 0, FinishReason: chat.FinishReasonToolCalls}}},
	}, text("done"))
	server := startServerWithSafety(t, singleAgentTeam(prov, dagent.WithTools(expandTool(&executions, 50*time.Millisecond), echoTool(&executions))),
		session.NewInMemorySessionStore(), session.SafetyPolicyBalanced, RunOptions{ToolApproval: true})
	server.srv.approvals.hold = 100 * time.Millisecond

	assert.ElementsMatch(t, []string{"lookup", "shell"}, approveAll(t, server))
	assert.EqualValues(t, 2, executions.Load())
}

// openRunner replays fixed runtime events, then blocks like a runtime waiting
// for an answer.
type openRunner struct{ stubRunner }

func (r *openRunner) RunStream(ctx context.Context, _ *session.Session) <-chan runtime.Event {
	ch := make(chan runtime.Event, len(r.events))
	for _, event := range r.events {
		ch <- event
	}
	context.AfterFunc(ctx, func() { close(ch) })
	return ch
}

func streamApprovalEvents(t *testing.T, hold time.Duration, runtimeEvents []runtime.Event, timeoutMsg string) []wireEvent {
	t.Helper()

	rt := &openRunner{stubRunner{events: runtimeEvents}}
	rec := httptest.NewRecorder()
	c := echo.New().NewContext(httptest.NewRequestWithContext(t.Context(), http.MethodPost, Path, http.NoBody), rec)

	srv := newServer(nil, "root", nil, autonomous, testWorkspaceRoot)
	srv.approvals = newApprovals(true)
	srv.approvals.hold = hold
	sess := session.New(session.WithID("thread-1"))
	run := srv.startRun(t.Context(), rt, sess, func() {})
	t.Cleanup(run.cancel)

	done := make(chan struct{})
	go func() {
		defer close(done)
		srv.stream(c, run, newTranslator(sess.ID, "thread-1", "run-1"), &runInput{threadID: "thread-1", runID: "run-1"})
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal(timeoutMsg)
	}

	events, err := readEvents(rec.Body, nil)
	require.NoError(t, err)
	return events
}

// An interrupt held for a running call of its batch is sent once the hold
// ends: that call may be a tool waiting to ask its own approval.
func TestStream_HeldInterruptDoesNotWaitForAToolAsking(t *testing.T) {
	t.Parallel()

	expand := tools.ToolCall{ID: "call-1", Type: "function", Function: tools.FunctionCall{Name: "expand", Arguments: "{}"}}
	lookup := tools.ToolCall{ID: "call-2", Type: "function", Function: tools.FunctionCall{Name: "lookup", Arguments: "{}"}}
	events := streamApprovalEvents(t, 50*time.Millisecond, []runtime.Event{
		runtime.StreamStarted("thread-1", "root"),
		runtime.PartialToolCall(expand, tools.Tool{Name: "expand"}, "root"),
		runtime.PartialToolCall(lookup, tools.Tool{Name: "lookup"}, "root"),
		runtime.ToolCall(expand, tools.Tool{Name: "expand"}, "root"),
		runtime.ToolCallConfirmation(lookup, tools.Tool{Name: "lookup"}, "root", nil),
	}, "the interrupt waits for the running call")

	assert.Equal(t, "call-2", interruptOf(t, events)["toolCallId"])
}

// An interrupt arriving while another call of its batch is still running waits
// for that call's result before parking the run.
func TestStream_HeldInterruptFollowsRunningCallResult(t *testing.T) {
	t.Parallel()

	lookup := tools.Tool{Name: "lookup"}
	call1 := tools.ToolCall{ID: "call-1", Type: "function", Function: tools.FunctionCall{Name: "lookup", Arguments: "{}"}}
	call2 := tools.ToolCall{ID: "call-2", Type: "function", Function: tools.FunctionCall{Name: "lookup", Arguments: "{}"}}
	events := streamApprovalEvents(t, time.Hour, []runtime.Event{
		runtime.StreamStarted("thread-1", "root"),
		runtime.PartialToolCall(call1, lookup, "root"),
		runtime.PartialToolCall(call2, lookup, "root"),
		runtime.ToolCall(call1, lookup, "root"),
		runtime.ToolCallConfirmation(call2, lookup, "root", nil),
		runtime.ToolCallResponse("call-1", lookup, tools.ResultSuccess("sunny"), "sunny", "root"),
	}, "the held interrupt waits past the running call's result")

	interrupt := interruptOf(t, events)
	assert.Equal(t, "call-2", interrupt["toolCallId"])
	assert.Contains(t, render(events[:len(events)-1]), "TOOL_CALL_RESULT content=sunny messageId=call-1-result role=tool toolCallId=call-1")
}
