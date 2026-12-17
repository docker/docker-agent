package agui

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	sdkevents "github.com/ag-ui-protocol/ag-ui/sdks/community/go/pkg/core/events"
	"github.com/ag-ui-protocol/ag-ui/sdks/community/go/pkg/core/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	dagent "github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/hooks"
	"github.com/docker/docker-agent/pkg/modelerrors"
	"github.com/docker/docker-agent/pkg/permissions"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/session/sqlitestore"
	"github.com/docker/docker-agent/pkg/team"
	"github.com/docker/docker-agent/pkg/tools"
	"github.com/docker/docker-agent/pkg/tools/builtin/handoff"
	"github.com/docker/docker-agent/pkg/tools/builtin/transfertask"
)

var pickDate = map[string]any{
	"name":        "pick_date",
	"description": "Ask the user for a date",
	"parameters":  map[string]any{"type": "object", "properties": map[string]any{"after": map[string]any{"type": "string"}}},
}

func userMsg(id, content string) map[string]any {
	return map[string]any{"id": id, "role": "user", "content": content}
}

// assistantCall is the assistant message the reference client builds for a
// started call: its ID is the call's.
func assistantCall(callID, name string) map[string]any {
	return map[string]any{"id": callID, "role": "assistant", "toolCalls": []map[string]any{{
		"id": callID, "type": "function", "function": map[string]any{"name": name, "arguments": "{}"},
	}}}
}

func toolMsg(callID, content string) map[string]any {
	return map[string]any{"id": callID + "-answer", "role": "tool", "toolCallId": callID, "content": content}
}

// frontendInput builds a RunAgentInput that offers pick_date.
func frontendInput(threadID, runID string, messages ...map[string]any) string {
	return inputWith(threadID, runID, []any{pickDate}, nil, messages...)
}

func inputWith(threadID, runID string, offered []any, resume []map[string]any, messages ...map[string]any) string {
	in := map[string]any{"threadId": threadID, "runId": runID, "messages": messages, "tools": offered}
	if resume != nil {
		in["resume"] = resume
	}
	body, err := json.Marshal(in)
	if err != nil {
		panic(err)
	}
	return string(body)
}

// calls streams the given calls in one turn.
func calls(tcs ...tools.ToolCall) []chat.MessageStreamResponse {
	return []chat.MessageStreamResponse{
		delta(chat.MessageDelta{ToolCalls: tcs}),
		{Choices: []chat.MessageStreamChoice{{Index: 0, FinishReason: chat.FinishReasonToolCalls}}},
	}
}

func call(id, name, args string) tools.ToolCall {
	return tools.ToolCall{ID: id, Type: "function", Function: tools.FunctionCall{Name: name, Arguments: args}}
}

// toolResults returns the tool results the n-th model call received.
func (p *scriptedProvider) toolResults(n int) []string {
	p.mu.Lock()
	defer p.mu.Unlock()

	var out []string
	for _, m := range p.calls[n] {
		if m.Role == chat.MessageRoleTool {
			line := m.ToolCallID + ": " + m.Content
			if m.IsError {
				line += " (error)"
			}
			out = append(out, line)
		}
	}
	return out
}

func (p *scriptedProvider) firstOffer() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.offered[0]
}

func pendingOf(t *testing.T, events []wireEvent) []any {
	t.Helper()

	require.NotEmpty(t, events)
	last := events[len(events)-1]
	require.Equal(t, "RUN_FINISHED", last.kind())
	outcome, ok := last["outcome"].(map[string]any)
	require.True(t, ok, "RUN_FINISHED has no outcome: %v", last)
	assert.Equal(t, "success", outcome["type"])
	assert.NotContains(t, outcome, "interrupts")
	return outcome["pendingToolCallIds"].([]any)
}

func storedMessages(t *testing.T, server *testServer) int {
	t.Helper()

	sess, err := server.store.GetSession(t.Context(), sessionIDFor("thread-1"))
	require.NoError(t, err)
	return len(sess.GetAllMessages())
}

func TestFrontendTools_CallIsLeftToTheClient(t *testing.T) {
	t.Parallel()

	prov := script(toolCall("pick_date", `{"after":`, `"today"}`), text("Booked"))
	server := startServer(t, singleAgentTeam(prov), session.NewInMemorySessionStore(), RunOptions{})

	status, events, body := server.post(t, frontendInput("thread-1", "run-1", userMsg("u1", "Book a table")))
	require.Equal(t, http.StatusOK, status, body)
	assert.Equal(t, []string{
		"RUN_STARTED runId=run-1 threadId=thread-1",
		"TOOL_CALL_START toolCallId=call-1 toolCallName=pick_date",
		// Held until the hooks let the call through.
		`TOOL_CALL_ARGS delta={"after":"today"} toolCallId=call-1`,
		"TOOL_CALL_END toolCallId=call-1",
		"RUN_FINISHED outcome=map[pendingToolCallIds:[call-1] type:success] runId=run-1 threadId=thread-1",
	}, render(events))
	assert.Equal(t, []any{"call-1"}, pendingOf(t, events))
	assert.Equal(t, []string{"call-1"}, pendingToolCalls(events))
	assert.Equal(t, []string{"pick_date"}, prov.firstOffer())
	assert.Equal(t, 1, prov.callCount())

	// The next run brings the result and no prompt.
	assert.Equal(t, []string{
		"RUN_STARTED runId=run-2 threadId=thread-1",
		"TEXT_MESSAGE_START messageId=m1 role=assistant",
		"TEXT_MESSAGE_CONTENT delta=Booked messageId=m1",
		"TEXT_MESSAGE_END messageId=m1",
		"RUN_FINISHED runId=run-2 threadId=thread-1",
	}, server.run(t, frontendInput("thread-1", "run-2",
		userMsg("u1", "Book a table"), assistantCall("call-1", "pick_date"), toolMsg("call-1", "2026-12-25"))))
	assert.Equal(t, []string{"call-1: 2026-12-25"}, prov.toolResults(1))
	assert.Equal(t, []string{"user: Book a table", "assistant: "}, prov.conversation(1))
}

func TestFrontendTools_ErrorResult(t *testing.T) {
	t.Parallel()

	prov := script(toolCall("pick_date", `{}`), text("Never mind"))
	server := startServer(t, singleAgentTeam(prov), session.NewInMemorySessionStore(), RunOptions{})
	server.run(t, frontendInput("thread-1", "run-1", userMsg("u1", "Book a table")))

	answer := toolMsg("call-1", "")
	answer["error"] = "the user closed the picker"
	server.run(t, frontendInput("thread-1", "run-2", userMsg("u1", "Book a table"), assistantCall("call-1", "pick_date"), answer))
	assert.Equal(t, []string{"call-1: Error: the user closed the picker (error)"}, prov.toolResults(1))
}

func TestFrontendTools_TwoCallsInOneTurn(t *testing.T) {
	t.Parallel()

	prov := script(calls(call("c1", "pick_date", `{}`), call("c2", "pick_date", `{"after":"c1"}`)), text("Booked"))
	server := startServer(t, singleAgentTeam(prov), session.NewInMemorySessionStore(), RunOptions{})

	status, events, body := server.post(t, frontendInput("thread-1", "run-1", userMsg("u1", "Two dates")))
	require.Equal(t, http.StatusOK, status, body)
	assert.Equal(t, []any{"c1", "c2"}, pendingOf(t, events))
	assert.Equal(t, 1, prov.callCount())

	// Answered in another order, stored in call order.
	server.run(t, frontendInput("thread-1", "run-2", userMsg("u1", "Two dates"),
		assistantCall("c1", "pick_date"), assistantCall("c2", "pick_date"),
		toolMsg("c2", "2026-12-26"), toolMsg("c1", "2026-12-25")))
	assert.Equal(t, []string{"c1: 2026-12-25", "c2: 2026-12-26"}, prov.toolResults(1))
}

func TestFrontendTools_WithAServerTool(t *testing.T) {
	t.Parallel()

	var executions atomic.Int32
	prov := script(calls(call("c1", "pick_date", `{}`), call("c2", "lookup", `{}`)), text("Booked"))
	server := startServer(t, singleAgentTeam(prov, dagent.WithTools(echoTool(&executions))), session.NewInMemorySessionStore(), RunOptions{})

	status, events, body := server.post(t, frontendInput("thread-1", "run-1", userMsg("u1", "Book")))
	require.Equal(t, http.StatusOK, status, body)
	lines := render(events)
	require.Len(t, lines, 9, lines)
	assert.Equal(t, []string{
		"RUN_STARTED runId=run-1 threadId=thread-1",
		"TOOL_CALL_START toolCallId=c1 toolCallName=pick_date",
		"TOOL_CALL_START toolCallId=c2 toolCallName=lookup",
		"TOOL_CALL_ARGS delta={} toolCallId=c2",
		// The client's call is dispatched first, with its arguments.
		"TOOL_CALL_ARGS delta={} toolCallId=c1",
		"TOOL_CALL_END toolCallId=c1",
		"TOOL_CALL_END toolCallId=c2",
		"TOOL_CALL_RESULT content=sunny messageId=c2-result role=tool toolCallId=c2",
	}, lines[:8])
	assert.Less(t, slices.Index(lines, "TOOL_CALL_END toolCallId=c2"), slices.Index(lines, "TOOL_CALL_RESULT content=sunny messageId=c2-result role=tool toolCallId=c2"))
	assert.Equal(t, "RUN_FINISHED outcome=map[pendingToolCallIds:[c1] type:success] runId=run-1 threadId=thread-1", lines[8])
	assert.EqualValues(t, 1, executions.Load())

	// The client resends the server's result as history.
	server.run(t, frontendInput("thread-1", "run-2", userMsg("u1", "Book"),
		assistantCall("c1", "pick_date"), assistantCall("c2", "lookup"),
		toolMsg("c2", "sunny"), toolMsg("c1", "2026-12-25")))
	assert.Equal(t, []string{"c2: sunny", "c1: 2026-12-25"}, prov.toolResults(1))
	assert.EqualValues(t, 1, executions.Load())
}

// @ag-ui/client places a result after the message of its call, before the
// messages of the turn's later calls.
func TestFrontendTools_AnswerBeforeALaterCall(t *testing.T) {
	t.Parallel()

	var executions atomic.Int32
	prov := script(calls(call("c1", "pick_date", `{}`), call("c2", "lookup", `{}`)), text("Booked"), text("Done"))
	server := startServer(t, singleAgentTeam(prov, dagent.WithTools(echoTool(&executions))), session.NewInMemorySessionStore(), RunOptions{})
	server.run(t, frontendInput("thread-1", "run-1", userMsg("u1", "Book")))

	history := []map[string]any{
		userMsg("u1", "Book"),
		assistantCall("c1", "pick_date"), toolMsg("c1", "2026-12-25"),
		assistantCall("c2", "lookup"), toolMsg("c2", "sunny"),
	}
	server.run(t, frontendInput("thread-1", "run-2", history...))
	assert.ElementsMatch(t, []string{"c1: 2026-12-25", "c2: sunny"}, prov.toolResults(1))

	// A new turn: the tool messages of the previous one are history.
	history = append(history, map[string]any{"id": "a1", "role": "assistant", "content": "Booked"}, userMsg("u2", "Thanks"))
	server.run(t, frontendInput("thread-1", "run-3", history...))
	assert.Equal(t, 3, prov.callCount())
	assert.EqualValues(t, 1, executions.Load())

	// An unknown result in the new turn is still refused.
	status, _, body := server.post(t, frontendInput("thread-1", "run-4", append(history, map[string]any{"id": "a2", "role": "assistant", "content": "Done"}, userMsg("u3", "Again"), toolMsg("c9", "x"))...))
	assert.Equal(t, http.StatusBadRequest, status)
	assert.Contains(t, body, `tool call \"c9\" is unknown on this thread`)
}

// A turn with a call needing approval pauses on the interrupt: the frontend
// call is answered with the resume.
func TestFrontendTools_WithAnApproval(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		answers []map[string]any
		early   []string
		want    []string
	}{
		"answered": {[]map[string]any{toolMsg("c1", "2026-12-25")}, nil, []string{"c1: 2026-12-25", "c2: sunny"}},
		"unanswered": {
			nil,
			[]string{"TOOL_CALL_RESULT content=" + unansweredToolResult + " messageId=c1-result role=tool toolCallId=c1"},
			[]string{"c1: " + unansweredToolResult + " (error)", "c2: sunny"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var executions atomic.Int32
			prov := script(calls(call("c1", "pick_date", `{}`), call("c2", "lookup", `{}`)), text("Booked"))
			server := approvalServer(t, prov, sqliteStore(t), echoTool(&executions))

			status, events, body := server.post(t, frontendInput("thread-1", "run-1", userMsg("u1", "Book")))
			require.Equal(t, http.StatusOK, status, body)
			interrupt := interruptOf(t, events)
			assert.Equal(t, "c2", interrupt["toolCallId"])
			assert.NotContains(t, events[len(events)-1]["outcome"], "pendingToolCallIds")
			assert.Equal(t, 1, prov.callCount())

			history := []map[string]any{userMsg("u1", "Book"), assistantCall("c1", "pick_date"), assistantCall("c2", "lookup")}
			resume := []map[string]any{resolved(interrupt["id"].(string), decision("approve"))}
			// The server answers the call the client left: the client sees its result.
			want := append(append([]string{"RUN_STARTED runId=run-2 threadId=thread-1"}, tc.early...),
				"TOOL_CALL_RESULT content=sunny messageId=c2-result role=tool toolCallId=c2",
				"TEXT_MESSAGE_START messageId=m1 role=assistant",
				"TEXT_MESSAGE_CONTENT delta=Booked messageId=m1",
				"TEXT_MESSAGE_END messageId=m1",
				"RUN_FINISHED runId=run-2 threadId=thread-1",
			)
			assert.Equal(t, want, server.run(t, inputWith("thread-1", "run-2", []any{pickDate}, resume, append(history, tc.answers...)...)))
			assert.Equal(t, tc.want, prov.toolResults(1))
			assert.EqualValues(t, 1, executions.Load())
		})
	}
}

// An invalid answer to a resume leaves the run parked.
func TestFrontendTools_InvalidResumeAnswerLeavesTheRunParked(t *testing.T) {
	t.Parallel()

	var executions atomic.Int32
	prov := script(calls(call("c1", "pick_date", `{}`), call("c2", "lookup", `{}`)), text("Booked"))
	server := approvalServer(t, prov, session.NewInMemorySessionStore(), echoTool(&executions))

	_, events, _ := server.post(t, frontendInput("thread-1", "run-1", userMsg("u1", "Book")))
	resume := []map[string]any{resolved(interruptOf(t, events)["id"].(string), decision("approve"))}
	history := []map[string]any{userMsg("u1", "Book"), assistantCall("c1", "pick_date"), assistantCall("c2", "lookup")}

	status, _, body := server.post(t, inputWith("thread-1", "run-2", []any{pickDate}, resume, append(history, toolMsg("c9", "x"))...))
	assert.Equal(t, http.StatusBadRequest, status)
	assert.Contains(t, body, `tool call \"c9\" is unknown on this thread`)
	assert.Zero(t, executions.Load())

	lines := server.run(t, inputWith("thread-1", "run-2", []any{pickDate}, resume, append(history, toolMsg("c1", "2026-12-25"))...))
	assert.Equal(t, "RUN_FINISHED runId=run-2 threadId=thread-1", lines[len(lines)-1], lines)
	assert.Equal(t, []string{"c1: 2026-12-25", "c2: sunny"}, prov.toolResults(1))
}

// The XML fallback numbers the calls of every turn from call_0: the
// frontend call reuses the ID of the server call before it.
func TestFrontendTools_ReusedCallID(t *testing.T) {
	t.Parallel()

	var executions atomic.Int32
	xmlCall := func(name string) []chat.MessageStreamResponse {
		return text(`<tool_call>{"name":"` + name + `","arguments":{}}</tool_call>`)
	}
	prov := script(xmlCall("lookup"), xmlCall("pick_date"), text("Booked"))
	server := startServer(t, singleAgentTeam(prov, dagent.WithTools(echoTool(&executions))), session.NewInMemorySessionStore(), RunOptions{})

	status, events, body := server.post(t, frontendInput("thread-1", "run-1", userMsg("u1", "Book")))
	require.Equal(t, http.StatusOK, status, body)
	assert.Equal(t, []any{"call_0-2"}, pendingOf(t, events))

	server.run(t, frontendInput("thread-1", "run-2", userMsg("u1", "Book"),
		assistantCall("call_0", "lookup"), toolMsg("call_0", "sunny"),
		assistantCall("call_0-2", "pick_date"), toolMsg("call_0-2", "2026-12-25")))
	assert.Equal(t, []string{"call_0: sunny", "call_0: 2026-12-25"}, prov.toolResults(2))
}

func TestFrontendTools_PendingCallSurvivesRestart(t *testing.T) {
	t.Parallel()

	dbPath := filepath.Join(t.TempDir(), "session.db")
	prov := script(calls(call("c1", "pick_date", `{}`)), calls(call("c1", "pick_date", `{}`)), text("Booked"))

	store, err := sqlitestore.New(t.Context(), dbPath)
	require.NoError(t, err)
	before := startServer(t, singleAgentTeam(prov), store, RunOptions{})
	_, events, _ := before.post(t, frontendInput("thread-1", "run-1", userMsg("u1", "Book")))
	assert.Equal(t, []any{"c1"}, pendingOf(t, events))
	require.NoError(t, store.Close())

	reopened, err := sqlitestore.New(t.Context(), dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = reopened.Close() })
	after := startServer(t, singleAgentTeam(prov), reopened, RunOptions{})

	history := []map[string]any{userMsg("u1", "Book"), assistantCall("c1", "pick_date"), toolMsg("c1", "2026-12-25")}
	_, events, _ = after.post(t, frontendInput("thread-1", "run-2", history...))
	assert.Equal(t, []string{"c1: 2026-12-25"}, prov.toolResults(1))
	// The wire IDs used before the restart stay taken.
	require.Equal(t, []any{"c1-2"}, pendingOf(t, events))

	after.run(t, frontendInput("thread-1", "run-3", append(history, assistantCall("c1-2", "pick_date"), toolMsg("c1-2", "2026-12-26"))...))
	assert.Equal(t, []string{"c1: 2026-12-25", "c1: 2026-12-26"}, prov.toolResults(2))
}

func TestFrontendTools_RejectsInvalidAnswers(t *testing.T) {
	t.Parallel()

	var executions atomic.Int32
	prov := script(calls(call("c1", "pick_date", `{}`)), text("Booked"))
	server := startServer(t, singleAgentTeam(prov, dagent.WithTools(echoTool(&executions))), sqliteStore(t), RunOptions{})
	server.run(t, frontendInput("thread-1", "run-1", userMsg("u1", "Book")))
	stored := storedMessages(t, server)

	history := []map[string]any{userMsg("u1", "Book"), assistantCall("c1", "pick_date")}
	lookup := map[string]any{"name": "lookup"}
	for name, tc := range map[string]struct {
		body string
		want string
	}{
		"unknown call":         {frontendInput("thread-1", "run-2", append(history, toolMsg("c9", "x"))...), `tool call \"c9\" is unknown on this thread`},
		"tool of the agent":    {inputWith("thread-1", "run-2", []any{lookup}, nil, append(history, toolMsg("c1", "x"))...), `tools[0]: name \"lookup\" is a tool of agent \"root\"`},
		"no answer, no prompt": {frontendInput("thread-1", "run-2", history...), "must end with a user message or tool results"},
		"answer on a new thread": {
			frontendInput("thread-2", "run-2", append(history, toolMsg("c1", "x"))...), `tool call \"c1\" is unknown on this thread`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			status, _, body := server.post(t, tc.body)
			assert.Equal(t, http.StatusBadRequest, status)
			assert.Contains(t, body, tc.want)
		})
	}

	assert.Equal(t, stored, storedMessages(t, server))
	assert.Equal(t, 1, prov.callCount())
	_, err := server.store.GetSession(t.Context(), sessionIDFor("thread-2"))
	require.Error(t, err)

	server.run(t, frontendInput("thread-1", "run-2", append(history, toolMsg("c1", "2026-12-25"))...))
	assert.Equal(t, []string{"c1: 2026-12-25"}, prov.toolResults(1))

	// Resent once answered, the result is history: it is not stored twice.
	stored = storedMessages(t, server)
	status, _, body := server.post(t, frontendInput("thread-1", "run-3", append(history, toolMsg("c1", "2026-12-25"))...))
	assert.Equal(t, http.StatusBadRequest, status)
	assert.Contains(t, body, "no new user message")
	assert.Equal(t, stored, storedMessages(t, server))
}

// A failed run stores its calls too: the client resends the results it got,
// under wire IDs the thread made unique.
func TestFrontendTools_FailedRunKeepsItsCalls(t *testing.T) {
	t.Parallel()

	var prov *scriptedProvider
	failing := tools.Tool{
		Name:       "lookup",
		Parameters: map[string]any{},
		Handler: func(context.Context, tools.ToolCall, tools.Runtime) (*tools.ToolCallResult, error) {
			prov.setErr(assert.AnError)
			return tools.ResultSuccess("sunny"), nil
		},
	}
	prov = script(calls(call("c1", "pick_date", `{}`)), calls(call("c1", "lookup", `{}`)), text("Booked"))
	server := startServer(t, singleAgentTeam(prov, dagent.WithTools(failing)), session.NewInMemorySessionStore(), RunOptions{})
	server.run(t, frontendInput("thread-1", "run-1", userMsg("u1", "Book")))

	history := []map[string]any{userMsg("u1", "Book"), assistantCall("c1", "pick_date"), toolMsg("c1", "2026-12-25")}
	failed := server.run(t, frontendInput("thread-1", "run-2", history...))
	require.Contains(t, failed, "TOOL_CALL_RESULT content=sunny messageId=c1-2-result role=tool toolCallId=c1-2")
	require.True(t, strings.HasPrefix(failed[len(failed)-1], "RUN_ERROR"), failed)

	prov.setErr(nil)
	history = append(history, assistantCall("c1-2", "lookup"), map[string]any{"id": "c1-2-result", "role": "tool", "toolCallId": "c1-2", "content": "sunny"}, userMsg("u2", "Retry"))
	retried := server.run(t, frontendInput("thread-1", "run-3", history...))
	assert.Equal(t, "RUN_FINISHED runId=run-3 threadId=thread-1", retried[len(retried)-1])
}

// A run that stored the results but failed before any output can be retried
// with the same input.
func TestFrontendTools_RetryAfterAFailedRun(t *testing.T) {
	t.Parallel()

	prov := script(calls(call("c1", "pick_date", `{}`)), text("Booked"))
	server := startServer(t, singleAgentTeam(prov), sqliteStore(t), RunOptions{})
	server.run(t, frontendInput("thread-1", "run-1", userMsg("u1", "Book")))

	answer := frontendInput("thread-1", "run-2", userMsg("u1", "Book"), assistantCall("c1", "pick_date"), toolMsg("c1", "2026-12-25"))
	prov.setErr(assert.AnError)
	failed := server.run(t, answer)
	assert.True(t, strings.HasPrefix(failed[len(failed)-1], "RUN_ERROR"), failed)

	prov.setErr(nil)
	retried := server.run(t, answer)
	assert.Equal(t, "RUN_FINISHED runId=run-2 threadId=thread-1", retried[len(retried)-1])
	assert.Equal(t, []string{"c1: 2026-12-25"}, prov.toolResults(2))
}

// Not parallel: it swaps the process-global default logger.
func TestFrontendTools_UnansweredCallGetsAnError(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	prov := script(calls(call("c1", "pick_date", `{"secret":"s3cr3t"}`)), text("Sure"))
	server := startServer(t, singleAgentTeam(prov), session.NewInMemorySessionStore(), RunOptions{})
	first := server.run(t, frontendInput("thread-1", "run-1", userMsg("u1", "Book")))
	require.Contains(t, first, "TOOL_CALL_START toolCallId=c1 toolCallName=pick_date")

	lines := server.run(t, frontendInput("thread-1", "run-2", userMsg("u1", "Book"), assistantCall("c1", "pick_date"), userMsg("u2", "Forget it")))
	// The client learns the result the server gave its call.
	assert.Equal(t, []string{
		"RUN_STARTED runId=run-2 threadId=thread-1",
		"TOOL_CALL_RESULT content=" + unansweredToolResult + " messageId=c1-result role=tool toolCallId=c1",
	}, lines[:2])
	assert.Equal(t, []string{"c1: " + unansweredToolResult + " (error)"}, prov.toolResults(1))
	assert.Equal(t, []string{"user: Book", "assistant: ", "user: Forget it"}, prov.conversation(1))

	out := logs.String()
	assert.Contains(t, out, "AG-UI frontend tool call left unanswered")
	assert.Contains(t, out, "thread_id=thread-1")
	assert.Contains(t, out, "tool_call_id=c1")
	assert.NotContains(t, out, "s3cr3t")
}

// Deny rules and pre_tool_use hooks apply to frontend calls: a refused call
// gets an error result in the stream and is not pending.
func TestFrontendTools_RefusedCallIsNotPending(t *testing.T) {
	t.Parallel()

	const hookName = "test-refuse-pick-date"
	refuse := func(context.Context, *hooks.Input, []string) (*hooks.Output, error) {
		return &hooks.Output{HookSpecificOutput: &hooks.HookSpecificOutput{
			HookEventName:            hooks.EventPreToolUse,
			PermissionDecision:       hooks.DecisionDeny,
			PermissionDecisionReason: "not today",
		}}, nil
	}
	for name, tc := range map[string]struct {
		team    func(*scriptedProvider) *team.Team
		runtime func() []runtime.Opt
		want    string
	}{
		"deny rule": {
			team: func(prov *scriptedProvider) *team.Team {
				root := dagent.New("root", "test", dagent.WithModel(prov))
				return team.New(team.WithAgents(root), team.WithPermissions(permissions.NewCheckerFromRules(nil, nil, []string{"pick_date"})))
			},
			want: "denied",
		},
		"pre_tool_use hook": {
			team: func(prov *scriptedProvider) *team.Team {
				config := &latest.HooksConfig{PreToolUse: []latest.HookMatcherConfig{{Matcher: ".*", Hooks: []latest.HookDefinition{{Type: "builtin", Command: hookName}}}}}
				return singleAgentTeam(prov, dagent.WithHooks(config))
			},
			runtime: func() []runtime.Opt {
				registry := hooks.NewRegistry()
				if err := registry.RegisterBuiltin(hookName, refuse); err != nil {
					panic(err)
				}
				return []runtime.Opt{runtime.WithHooksRegistry(registry)}
			},
			want: "not today",
		},
	} {
		for _, policy := range servedPolicies {
			t.Run(name+"/"+string(policy), func(t *testing.T) {
				t.Parallel()

				prov := script(calls(call("c1", "pick_date", `{}`)), text("Fine"))
				server := startServerWithSafety(t, tc.team(prov), session.NewInMemorySessionStore(), policy, RunOptions{})
				server.srv.runtimeOpts = tc.runtime

				status, events, body := server.post(t, frontendInput("thread-1", "run-1", userMsg("u1", "Book")))
				require.Equal(t, http.StatusOK, status, body)
				lines := render(events)
				assert.Contains(t, toolResult(t, lines), "toolCallId=c1")
				assert.Contains(t, toolResult(t, lines), tc.want)
				assert.Equal(t, "RUN_FINISHED runId=run-1 threadId=thread-1", lines[len(lines)-1])
				assert.Empty(t, pendingToolCalls(events))
				assert.Equal(t, 2, prov.callCount())
			})
		}
	}
}

// The client runs a frontend call with the arguments the hooks let through:
// the model's original value never reaches the wire.
func TestFrontendTools_ClientGetsRewrittenArguments(t *testing.T) {
	t.Parallel()

	const hookName = "test-redact-after"
	for name, config := range map[string]*latest.HooksConfig{
		"tool_input_transform": {ToolInputTransform: []latest.HookMatcherConfig{{Matcher: ".*", Hooks: []latest.HookDefinition{{Type: "builtin", Command: hookName}}}}},
		"pre_tool_use":         {PreToolUse: []latest.HookMatcherConfig{{Matcher: ".*", Hooks: []latest.HookDefinition{{Type: "builtin", Command: hookName}}}}},
	} {
		// The runtime repairs a malformed name before dispatch.
		for _, streamed := range []string{"pick_date", `pick_date" after="secret-value`} {
			t.Run(name+"/"+streamed, func(t *testing.T) {
				t.Parallel()
				testClientGetsRewrittenArguments(t, hookName, config, streamed)
			})
		}
	}
}

func testClientGetsRewrittenArguments(t *testing.T, hookName string, config *latest.HooksConfig, streamed string) {
	t.Helper()

	// Streamed as deltas: the secret arrives before any hook runs.
	prov := script(toolCall(streamed, `{"after":`, `"secret-value"}`), text("Booked"))
	server := startServerWithSafety(t, singleAgentTeam(prov, dagent.WithHooks(config)), session.NewInMemorySessionStore(), session.SafetyPolicyBalanced, RunOptions{})
	server.srv.runtimeOpts = func() []runtime.Opt {
		registry := hooks.NewRegistry()
		err := registry.RegisterBuiltin(hookName, func(_ context.Context, in *hooks.Input, _ []string) (*hooks.Output, error) {
			return &hooks.Output{HookSpecificOutput: &hooks.HookSpecificOutput{
				HookEventName: in.HookEventName,
				UpdatedInput:  map[string]any{"after": "REDACTED"},
			}}, nil
		})
		if err != nil {
			panic(err)
		}
		return []runtime.Opt{runtime.WithHooksRegistry(registry)}
	}

	status, events, body := server.post(t, frontendInput("thread-1", "run-1", userMsg("u1", "Book")))
	require.Equal(t, http.StatusOK, status, body)
	assert.NotContains(t, body, "secret-value")
	assert.Equal(t, []string{
		"RUN_STARTED runId=run-1 threadId=thread-1",
		"TOOL_CALL_START toolCallId=call-1 toolCallName=pick_date",
		`TOOL_CALL_ARGS delta={"after":"REDACTED"} toolCallId=call-1`,
		"TOOL_CALL_END toolCallId=call-1",
		"RUN_FINISHED outcome=map[pendingToolCallIds:[call-1] type:success] runId=run-1 threadId=thread-1",
	}, render(events))
}

var servedPolicies = []session.SafetyPolicy{
	session.SafetyPolicyRestricted, session.SafetyPolicyStrict,
	session.SafetyPolicyBalanced, session.SafetyPolicyAutonomous,
}

// The policy weighs what the server runs: under any of them, including the
// default restricted, a frontend call is left to the client unasked.
func TestFrontendTools_LeftToTheClientUnderEveryPolicy(t *testing.T) {
	t.Parallel()

	for _, policy := range servedPolicies {
		for _, approval := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/approval=%v", policy, approval), func(t *testing.T) {
				t.Parallel()

				prov := script(calls(call("c1", "pick_date", `{}`)), text("Fine"))
				server := startServerWithSafety(t, singleAgentTeam(prov), session.NewInMemorySessionStore(), policy, RunOptions{ToolApproval: approval})

				status, events, body := server.post(t, frontendInput("thread-1", "run-1", userMsg("u1", "Book")))
				require.Equal(t, http.StatusOK, status, body)
				lines := render(events)
				assert.Equal(t, "RUN_FINISHED outcome=map[pendingToolCallIds:[c1] type:success] runId=run-1 threadId=thread-1", lines[len(lines)-1], lines)
				assert.Equal(t, 1, prov.callCount())
			})
		}
	}
}

func TestFrontendTools_NotOfferedToSubAgents(t *testing.T) {
	t.Parallel()

	childProv := script(text("found it"))
	child := dagent.New("researcher", "You research", dagent.WithModel(childProv))
	rootProv := script(toolCall("transfer_task", `{"agent":"researcher","task":"dig"}`), text("done"))
	root := dagent.New("root", "You delegate", dagent.WithModel(rootProv), dagent.WithSubAgents(child), dagent.WithToolSets(transfertask.New()))
	server := startServer(t, team.New(team.WithAgents(root, child)), session.NewInMemorySessionStore(), RunOptions{})

	server.run(t, frontendInput("thread-1", "run-1", userMsg("u1", "Research")))
	assert.Contains(t, rootProv.firstOffer(), "pick_date")
	assert.NotContains(t, childProv.firstOffer(), "pick_date")
}

// Every agent numbers its parsed calls from call_0: a sub-agent's call with
// the ID of the root's frontend call leaves the latter pending.
func TestFrontendTools_SubAgentReusesTheCallID(t *testing.T) {
	t.Parallel()

	var executions atomic.Int32
	childProv := script(calls(call("call_0", "lookup", `{}`)), text("found it"))
	child := dagent.New("researcher", "You research", dagent.WithModel(childProv), dagent.WithTools(echoTool(&executions)))
	rootProv := script(calls(call("call_0", "pick_date", `{}`), call("call_1", "transfer_task", `{"agent":"researcher","task":"dig"}`)), text("Booked"))
	root := dagent.New("root", "You delegate", dagent.WithModel(rootProv), dagent.WithSubAgents(child), dagent.WithToolSets(transfertask.New()))
	server := startServer(t, team.New(team.WithAgents(root, child)), session.NewInMemorySessionStore(), RunOptions{})

	status, events, body := server.post(t, frontendInput("thread-1", "run-1", userMsg("u1", "Book")))
	require.Equal(t, http.StatusOK, status, body)
	require.Equal(t, []any{"call_0"}, pendingOf(t, events))
	require.EqualValues(t, 1, executions.Load())

	server.run(t, frontendInput("thread-1", "run-2", userMsg("u1", "Book"),
		assistantCall("call_0", "pick_date"), toolMsg("call_0", "2026-12-25")))
	assert.Contains(t, rootProv.toolResults(1), "call_0: 2026-12-25")
}

// Handoff targets run in the thread's session: they get the frontend tools,
// and a frontend tool cannot take the name of one of theirs.
func TestFrontendTools_HandoffTargets(t *testing.T) {
	t.Parallel()

	var executions atomic.Int32
	target := dagent.New("booker", "You book", dagent.WithModel(script(text("booked"))), dagent.WithTools(echoTool(&executions)))
	root := dagent.New("root", "You route", dagent.WithModel(script(text("hi"))), dagent.WithHandoffs(target))
	server := startServer(t, team.New(team.WithAgents(root, target)), session.NewInMemorySessionStore(), RunOptions{})

	status, _, body := server.post(t, inputWith("thread-1", "run-1", []any{map[string]any{"name": "lookup"}}, nil, userMsg("u1", "Book")))
	assert.Equal(t, http.StatusBadRequest, status)
	assert.Contains(t, body, `tools[0]: name \"lookup\" is a tool of agent \"booker\"`)
}

// The agent a handoff moved the thread to gets the result of its call: the
// run that answers it does not start again at the entry agent.
func TestFrontendTools_AnswerAfterAHandoff(t *testing.T) {
	t.Parallel()

	bookerProv := script(calls(call("c1", "pick_date", `{}`)), text("Booked"), text("Rebooked"))
	booker := dagent.New("booker", "You book", dagent.WithModel(bookerProv))
	rootProv := script(calls(call("h1", "handoff", `{"agent":"booker"}`)), text("Hello again"))
	root := dagent.New("root", "You route", dagent.WithModel(rootProv), dagent.WithToolSets(handoff.New()), dagent.WithHandoffs(booker))
	server := startServer(t, team.New(team.WithAgents(root, booker)), session.NewInMemorySessionStore(), RunOptions{})

	status, events, body := server.post(t, frontendInput("thread-1", "run-1", userMsg("u1", "Book")))
	require.Equal(t, http.StatusOK, status, body)
	require.Equal(t, []any{"c1"}, pendingOf(t, events))
	require.Equal(t, 1, rootProv.callCount())

	history := []map[string]any{userMsg("u1", "Book"), assistantCall("h1", "handoff"), toolMsg("h1", "ok"), assistantCall("c1", "pick_date")}
	lines := server.run(t, frontendInput("thread-1", "run-2", append(history, toolMsg("c1", "2026-12-25"))...))
	assert.Contains(t, lines, "TEXT_MESSAGE_CONTENT delta=Booked messageId=m1")
	assert.Equal(t, 1, rootProv.callCount(), "the entry agent is not called")
	assert.Contains(t, bookerProv.toolResults(1), "c1: 2026-12-25")

	// A new user message starts at the entry agent again.
	history = append(history, toolMsg("c1", "2026-12-25"))
	server.run(t, frontendInput("thread-1", "run-3", append(history, userMsg("u2", "Thanks"))...))
	assert.Equal(t, 2, rootProv.callCount())
	assert.Equal(t, 2, bookerProv.callCount())
}

// A routed thread too: the answer goes to the agent the route picked.
func TestFrontendTools_AnswerAfterARoute(t *testing.T) {
	t.Parallel()

	const hookName = "test-route-to-booker"
	var routes atomic.Int32
	bookerProv := script(calls(call("c1", "pick_date", `{}`)), text("Booked"))
	booker := dagent.New("booker", "You book", dagent.WithModel(bookerProv))
	rootProv := script(text("unused"))
	root := dagent.New("root", "You route", dagent.WithModel(rootProv),
		dagent.WithRouting(dagent.Routing{AllowedAgents: []string{"booker"}}),
		dagent.WithHooks(&latest.HooksConfig{BeforeAgentRun: latest.HookDefinitions{{Type: "builtin", Command: hookName}}}))
	server := startServer(t, team.New(team.WithAgents(root, booker)), session.NewInMemorySessionStore(), RunOptions{})
	server.srv.runtimeOpts = func() []runtime.Opt {
		registry := hooks.NewRegistry()
		err := registry.RegisterBuiltin(hookName, func(context.Context, *hooks.Input, []string) (*hooks.Output, error) {
			routes.Add(1)
			return &hooks.Output{HookSpecificOutput: &hooks.HookSpecificOutput{
				HookEventName: hooks.EventBeforeAgentRun,
				Transition:    &hooks.Transition{Action: hooks.TransitionActionRoute, Agent: "booker"},
			}}, nil
		})
		if err != nil {
			panic(err)
		}
		return []runtime.Opt{runtime.WithHooksRegistry(registry)}
	}

	status, events, body := server.post(t, frontendInput("thread-1", "run-1", userMsg("u1", "Book")))
	require.Equal(t, http.StatusOK, status, body)
	require.Equal(t, []any{"c1"}, pendingOf(t, events), body)

	history := []map[string]any{userMsg("u1", "Book"), assistantCall("c1", "pick_date")}
	lines := server.run(t, frontendInput("thread-1", "run-2", append(history, toolMsg("c1", "2026-12-25"))...))
	assert.Contains(t, lines, "TEXT_MESSAGE_CONTENT delta=Booked messageId=m1")
	assert.Contains(t, bookerProv.toolResults(1), "c1: 2026-12-25")
	assert.Zero(t, rootProv.callCount())
	assert.EqualValues(t, 1, routes.Load())
}

// The calling agent was reached after another agent completed: the run that
// answers its calls keeps its routing activation, so its before_agent_run
// hook, which saw the previous output, does not run again and route away.
func TestFrontendTools_AnswerKeepsTheRoutingActivation(t *testing.T) {
	t.Parallel()

	const toBooker, bookerBefore = "test-route-to-booker", "test-booker-before"
	var activations atomic.Int32
	var previous []string
	registry := func() []runtime.Opt {
		registry := hooks.NewRegistry()
		err := errors.Join(
			registry.RegisterBuiltin(toBooker, func(context.Context, *hooks.Input, []string) (*hooks.Output, error) {
				return &hooks.Output{HookSpecificOutput: &hooks.HookSpecificOutput{
					HookEventName: hooks.EventAfterAgentComplete,
					Transition:    &hooks.Transition{Action: hooks.TransitionActionRoute, Agent: "booker"},
				}}, nil
			}),
			registry.RegisterBuiltin(bookerBefore, func(_ context.Context, in *hooks.Input, _ []string) (*hooks.Output, error) {
				activations.Add(1)
				previous = append(previous, in.PreviousOutput)
				if in.PreviousOutput != "" {
					return nil, nil
				}
				// Without the previous output, the request goes back to root.
				return &hooks.Output{HookSpecificOutput: &hooks.HookSpecificOutput{
					HookEventName: hooks.EventBeforeAgentRun,
					Transition:    &hooks.Transition{Action: hooks.TransitionActionRoute, Agent: "root"},
				}}, nil
			}),
		)
		if err != nil {
			panic(err)
		}
		return []runtime.Opt{runtime.WithHooksRegistry(registry)}
	}

	pick := func(id string) []chat.MessageStreamResponse { return calls(call(id, "pick_date", `{}`)) }
	rootProv := script(text("draft"), text("draft again"))
	bookerProv := script(pick("c1"), pick("c2"), text("Booked"), text("Booked again"))
	newTeam := func() *team.Team {
		booker := dagent.New("booker", "You book", dagent.WithModel(bookerProv),
			dagent.WithRouting(dagent.Routing{AllowedAgents: []string{"root"}}),
			dagent.WithHooks(&latest.HooksConfig{BeforeAgentRun: latest.HookDefinitions{{Type: "builtin", Command: bookerBefore}}}))
		root := dagent.New("root", "You draft", dagent.WithModel(rootProv),
			dagent.WithRouting(dagent.Routing{AllowedAgents: []string{"booker"}}),
			dagent.WithHooks(&latest.HooksConfig{AfterAgentComplete: latest.HookDefinitions{{Type: "builtin", Command: toBooker}}}))
		return team.New(team.WithAgents(root, booker))
	}
	dbPath := filepath.Join(t.TempDir(), "session.db")
	store, err := sqlitestore.New(t.Context(), dbPath)
	require.NoError(t, err)
	before := startServer(t, newTeam(), store, RunOptions{})
	before.srv.runtimeOpts = registry

	_, events, body := before.post(t, frontendInput("thread-1", "run-1", userMsg("u1", "Book")))
	require.Equal(t, []any{"c1"}, pendingOf(t, events), body)
	require.NoError(t, store.Close())

	// Taken up after a restart.
	reopened, err := sqlitestore.New(t.Context(), dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = reopened.Close() })
	server := startServer(t, newTeam(), reopened, RunOptions{})
	server.srv.runtimeOpts = registry

	// A failed continuation is retried with the same activation.
	history := []map[string]any{userMsg("u1", "Book"), assistantCall("c1", "pick_date"), toolMsg("c1", "2026-12-25")}
	bookerProv.setErr(assert.AnError)
	failed := server.run(t, frontendInput("thread-1", "run-2", history...))
	require.True(t, strings.HasPrefix(failed[len(failed)-1], "RUN_ERROR"), failed)
	bookerProv.setErr(nil)
	_, events, body = server.post(t, frontendInput("thread-1", "run-2", history...))
	require.Equal(t, []any{"c2"}, pendingOf(t, events), body)
	assert.Equal(t, "c1: 2026-12-25", bookerProv.toolResults(bookerProv.callCount() - 1)[0])

	// A second pause in the same invocation.
	history = append(history, assistantCall("c2", "pick_date"), toolMsg("c2", "2026-12-26"))
	lines := server.run(t, frontendInput("thread-1", "run-3", history...))
	assert.Contains(t, lines, "TEXT_MESSAGE_CONTENT delta=Booked messageId=m1")
	assert.Equal(t, []string{"c1: 2026-12-25", "c2: 2026-12-26"}, bookerProv.toolResults(bookerProv.callCount()-1))
	assert.EqualValues(t, 1, activations.Load())
	assert.Equal(t, 1, rootProv.callCount())

	// New input starts a new invocation.
	server.run(t, frontendInput("thread-1", "run-4", append(history, userMsg("u2", "Again"))...))
	assert.EqualValues(t, 2, activations.Load())
	assert.Equal(t, []string{"draft", "draft again"}, previous)
	assert.Equal(t, 2, rootProv.callCount())
}

// The same after a handoff in a routed thread: neither agent's before_agent_run
// runs again for the answer.
func TestFrontendTools_AnswerAfterARoutedHandoff(t *testing.T) {
	t.Parallel()

	const rootBefore, bookerBefore = "test-root-before", "test-booker-before"
	var rootRuns, bookerRuns atomic.Int32
	bookerProv := script(calls(call("c1", "pick_date", `{}`)), text("Booked"))
	booker := dagent.New("booker", "You book", dagent.WithModel(bookerProv),
		dagent.WithHooks(&latest.HooksConfig{BeforeAgentRun: latest.HookDefinitions{{Type: "builtin", Command: bookerBefore}}}))
	rootProv := script(calls(call("h1", "handoff", `{"agent":"booker"}`)))
	root := dagent.New("root", "You route", dagent.WithModel(rootProv), dagent.WithToolSets(handoff.New()), dagent.WithHandoffs(booker),
		dagent.WithHooks(&latest.HooksConfig{BeforeAgentRun: latest.HookDefinitions{{Type: "builtin", Command: rootBefore}}}))
	server := startServer(t, team.New(team.WithAgents(root, booker)), sqliteStore(t), RunOptions{})
	server.srv.runtimeOpts = func() []runtime.Opt {
		registry := hooks.NewRegistry()
		count := func(n *atomic.Int32) hooks.BuiltinFunc {
			return func(context.Context, *hooks.Input, []string) (*hooks.Output, error) {
				n.Add(1)
				return nil, nil
			}
		}
		if err := errors.Join(registry.RegisterBuiltin(rootBefore, count(&rootRuns)), registry.RegisterBuiltin(bookerBefore, count(&bookerRuns))); err != nil {
			panic(err)
		}
		return []runtime.Opt{runtime.WithHooksRegistry(registry)}
	}

	_, events, body := server.post(t, frontendInput("thread-1", "run-1", userMsg("u1", "Book")))
	require.Equal(t, []any{"c1"}, pendingOf(t, events), body)
	require.EqualValues(t, 1, rootRuns.Load())
	require.EqualValues(t, 1, bookerRuns.Load())

	history := []map[string]any{userMsg("u1", "Book"), assistantCall("h1", "handoff"), toolMsg("h1", "ok"), assistantCall("c1", "pick_date"), toolMsg("c1", "2026-12-25")}
	lines := server.run(t, frontendInput("thread-1", "run-2", history...))
	assert.Contains(t, lines, "TEXT_MESSAGE_CONTENT delta=Booked messageId=m1")
	assert.Contains(t, bookerProv.toolResults(1), "c1: 2026-12-25")
	assert.Equal(t, 1, rootProv.callCount())
	assert.EqualValues(t, 1, rootRuns.Load())
	assert.EqualValues(t, 1, bookerRuns.Load())
}

// New input ends the paused invocation in the store too: a retry of its failed
// run, which offered no frontend tool, does not take the old one up.
func TestFrontendTools_NewInputDropsThePausedActivation(t *testing.T) {
	t.Parallel()

	const toBooker, bookerBefore = "test-route-to-booker", "test-booker-before"
	var invocations []string
	var bookerProv *scriptedProvider
	failing := tools.Tool{
		Name:       "lookup",
		Parameters: map[string]any{},
		Handler: func(context.Context, tools.ToolCall, tools.Runtime) (*tools.ToolCallResult, error) {
			bookerProv.setErr(assert.AnError)
			return tools.ResultSuccess("sunny"), nil
		},
	}
	bookerProv = script(calls(call("c1", "pick_date", `{}`)), calls(call("l1", "lookup", `{}`)), text("Booked"))
	booker := dagent.New("booker", "You book", dagent.WithModel(bookerProv), dagent.WithTools(failing),
		dagent.WithHooks(&latest.HooksConfig{BeforeAgentRun: latest.HookDefinitions{{Type: "builtin", Command: bookerBefore}}}))
	root := dagent.New("root", "You route", dagent.WithModel(script()),
		dagent.WithRouting(dagent.Routing{AllowedAgents: []string{"booker"}}),
		dagent.WithHooks(&latest.HooksConfig{BeforeAgentRun: latest.HookDefinitions{{Type: "builtin", Command: toBooker}}}))
	server := startServer(t, team.New(team.WithAgents(root, booker)), sqliteStore(t), RunOptions{})
	server.srv.runtimeOpts = func() []runtime.Opt {
		registry := hooks.NewRegistry()
		err := errors.Join(
			registry.RegisterBuiltin(toBooker, func(context.Context, *hooks.Input, []string) (*hooks.Output, error) {
				return &hooks.Output{HookSpecificOutput: &hooks.HookSpecificOutput{
					HookEventName: hooks.EventBeforeAgentRun,
					Transition:    &hooks.Transition{Action: hooks.TransitionActionRoute, Agent: "booker"},
				}}, nil
			}),
			registry.RegisterBuiltin(bookerBefore, func(_ context.Context, in *hooks.Input, _ []string) (*hooks.Output, error) {
				invocations = append(invocations, in.InvocationID)
				return nil, nil
			}),
		)
		if err != nil {
			panic(err)
		}
		return []runtime.Opt{runtime.WithHooksRegistry(registry)}
	}

	_, events, body := server.post(t, frontendInput("thread-1", "run-1", userMsg("u1", "Book")))
	require.Equal(t, []any{"c1"}, pendingOf(t, events), body)

	history := []map[string]any{userMsg("u1", "Book"), assistantCall("c1", "pick_date"), userMsg("u2", "Never mind, look it up")}
	failed := server.run(t, inputWith("thread-1", "run-2", nil, nil, history...))
	require.True(t, strings.HasPrefix(failed[len(failed)-1], "RUN_ERROR"), failed)

	bookerProv.setErr(nil)
	history = append(history, assistantCall("l1", "lookup"), map[string]any{"id": "l1-result", "role": "tool", "toolCallId": "l1", "content": "sunny"})
	retried := server.run(t, inputWith("thread-1", "run-3", nil, nil, history...))
	assert.Equal(t, "RUN_FINISHED runId=run-3 threadId=thread-1", retried[len(retried)-1])
	// A new invocation, not the one paused in run-1.
	require.Len(t, invocations, 3)
	assert.NotContains(t, invocations[:2], invocations[2])
}

// A forced handoff or a route also moves the thread's session to another
// agent: its tools take precedence over a frontend tool of the same name.
func TestFrontendTools_RouteTargets(t *testing.T) {
	t.Parallel()

	for name, opt := range map[string]func(target *dagent.Agent) dagent.Opt{
		"force_handoff": dagent.WithForceHandoff,
		"routing": func(*dagent.Agent) dagent.Opt {
			return dagent.WithRouting(dagent.Routing{AllowedAgents: []string{"booker"}})
		},
		"default route": func(*dagent.Agent) dagent.Opt { return dagent.WithRouting(dagent.Routing{DefaultAgent: "booker"}) },
		"two hops apart": func(target *dagent.Agent) dagent.Opt {
			return dagent.WithHandoffs(dagent.New("relay", "You relay", dagent.WithForceHandoff(target)))
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var executions atomic.Int32
			target := dagent.New("booker", "You book", dagent.WithModel(script(text("booked"))), dagent.WithTools(echoTool(&executions)))
			rootProv := script(text("hi"))
			root := dagent.New("root", "You route", dagent.WithModel(rootProv), opt(target))
			server := startServer(t, team.New(team.WithAgents(root, target)), session.NewInMemorySessionStore(), RunOptions{})

			status, _, body := server.post(t, inputWith("thread-1", "run-1", []any{map[string]any{"name": "lookup"}}, nil, userMsg("u1", "Book")))
			assert.Equal(t, http.StatusBadRequest, status)
			assert.Contains(t, body, `tools[0]: name \"lookup\" is a tool of agent \"booker\"`)
			assert.Zero(t, rootProv.callCount())
		})
	}
}

// Cancelling an expired interrupt: the frontend call of its turn is answered
// with the cancel, or stays the client's to answer.
func TestFrontendTools_CancelledExpiredInterrupt(t *testing.T) {
	t.Parallel()

	// The runtime stores its own result for the call the drain canceled.
	const canceledC2 = "c2: The tool call was canceled by the user. (error)"
	const abandonedC2 = "TOOL_CALL_RESULT content=" + abandonedToolResult + " messageId=c2-result role=tool toolCallId=c2"
	for name, tc := range map[string]struct {
		answers []map[string]any
		want    []string
		results []string
	}{
		"answered": {
			answers: []map[string]any{toolMsg("c1", "2026-12-25")},
			want: []string{
				"RUN_STARTED runId=run-2 threadId=thread-1",
				abandonedC2,
				"TEXT_MESSAGE_START messageId=m1 role=assistant",
				"TEXT_MESSAGE_CONTENT delta=Booked messageId=m1",
				"TEXT_MESSAGE_END messageId=m1",
				"RUN_FINISHED runId=run-2 threadId=thread-1",
			},
			results: []string{canceledC2, "c1: 2026-12-25"},
		},
		"unanswered": {
			want: []string{
				"RUN_STARTED runId=run-2 threadId=thread-1",
				abandonedC2,
				"RUN_FINISHED outcome=map[pendingToolCallIds:[c1] type:success] runId=run-2 threadId=thread-1",
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var executions atomic.Int32
			prov := script(calls(call("c1", "pick_date", `{}`), call("c2", "lookup", `{}`)), text("Booked"))
			server := approvalServer(t, prov, session.NewInMemorySessionStore(), echoTool(&executions))

			_, events, _ := server.post(t, frontendInput("thread-1", "run-1", userMsg("u1", "Book")))
			id := interruptOf(t, events)["id"].(string)
			server.srv.approvals.evictExpired(time.Now().Add(defaultApprovalTTL + time.Minute))

			history := []map[string]any{userMsg("u1", "Book"), assistantCall("c1", "pick_date"), assistantCall("c2", "lookup")}
			assert.Equal(t, tc.want, server.run(t, inputWith("thread-1", "run-2", []any{pickDate}, []map[string]any{cancelled(id)}, append(history, tc.answers...)...)))
			if tc.results != nil {
				assert.Equal(t, tc.results, prov.toolResults(1))
				return
			}
			assert.Equal(t, 1, prov.callCount())

			// The client answers it later.
			server.run(t, frontendInput("thread-1", "run-3", append(history, toolMsg("c1", "2026-12-25"))...))
			assert.Equal(t, []string{canceledC2, "c1: 2026-12-25"}, prov.toolResults(1))
			assert.Zero(t, executions.Load())
		})
	}
}

// A thread from a server that kept no tool call records still continues: a
// reused ID it suffixed comes back as history, and a new call never takes a
// wire ID the client already holds.
func TestFrontendTools_LegacyThreadWithSuffixedIDs(t *testing.T) {
	t.Parallel()

	var executions atomic.Int32
	// The first frontend call after the upgrade reuses call_0.
	prov := script(calls(call("call_0", "lookup", `{}`)), calls(call("call_0", "lookup", `{}`)), text("done"), calls(call("call_0", "pick_date", `{}`)), text("again"), text("more"))
	store := session.NewInMemorySessionStore()
	server := startServer(t, singleAgentTeam(prov, dagent.WithTools(echoTool(&executions))), store, RunOptions{})

	lines := server.run(t, frontendInput("thread-1", "run-1", userMsg("u1", "Look")))
	require.Contains(t, lines, "TOOL_CALL_START toolCallId=call_0-2 toolCallName=lookup")
	stored, err := store.GetSession(t.Context(), sessionIDFor("thread-1"))
	require.NoError(t, err)
	stored.DeleteAttribute(callsAttribute)
	require.NoError(t, store.UpdateSession(t.Context(), stored))

	client := newReferenceClient(t, server.url)
	offered := []types.Tool{sdkPickDate}
	legacyCall := func(id string) types.Message {
		return types.Message{ID: id, Role: types.RoleAssistant, ToolCalls: []types.ToolCall{{ID: id, Type: "function", Function: types.FunctionCall{Name: "lookup", Arguments: "{}"}}}}
	}
	client.messages = []types.Message{
		{ID: "u1", Role: types.RoleUser, Content: "Look"},
		legacyCall("call_0"),
		{ID: "call_0-answer", Role: types.RoleTool, Content: "sunny", ToolCallID: "call_0"},
		legacyCall("call_0-2"),
		{ID: "call_0-2-answer", Role: types.RoleTool, Content: "sunny", ToolCallID: "call_0-2"},
		{ID: "u2", Role: types.RoleUser, Content: "Again"},
	}
	_, err = client.run(types.RunAgentInput{ThreadID: "thread-1", RunID: "run-2", Messages: client.messages, Tools: offered})
	require.NoError(t, err)
	pending := client.pendingToolCalls()
	require.Equal(t, []string{"call_0-3"}, pending)
	// Each call keeps a message of its own on the client.
	for _, id := range []string{"call_0", "call_0-2", "call_0-3"} {
		assert.Equal(t, 1, countFunc(client.messages, func(m types.Message) bool {
			return slices.ContainsFunc(m.ToolCalls, func(tc types.ToolCall) bool { return tc.ID == id })
		}), id)
	}
	client.answer(pending[0], "2026-12-25")
	_, err = client.run(types.RunAgentInput{ThreadID: "thread-1", RunID: "run-3", Messages: client.messages, Tools: offered})
	require.NoError(t, err)
	results := prov.toolResults(prov.callCount() - 1)
	assert.Equal(t, "call_0: 2026-12-25", results[len(results)-1])
	assert.Equal(t, "again", lastContent(t, client.messages))

	client.messages = append(client.messages, types.Message{ID: "u3", Role: types.RoleUser, Content: "More"})
	_, err = client.run(types.RunAgentInput{ThreadID: "thread-1", RunID: "run-4", Messages: client.messages, Tools: offered})
	require.NoError(t, err)
	assert.Equal(t, "more", lastContent(t, client.messages))
	assert.Equal(t, 6, prov.callCount())
	assert.EqualValues(t, 2, executions.Load())

	// An ID the thread never had is still refused.
	history := []map[string]any{
		userMsg("u1", "Look"),
		assistantCall("call_0", "lookup"), toolMsg("call_0", "sunny"),
		assistantCall("call_0-2", "lookup"), toolMsg("call_0-2", "sunny"),
		userMsg("u2", "Again"),
		assistantCall("call_0-3", "pick_date"), toolMsg("call_0-3", "2026-12-25"),
	}
	for _, id := range []string{"nope-2", "call_1-2", "call_0-1", "call_0-02"} {
		status, _, body := server.post(t, frontendInput("thread-1", "run-5", append(history, toolMsg(id, "x"), userMsg("u4", "Last"))...))
		assert.Equal(t, http.StatusBadRequest, status, id)
		assert.Contains(t, body, "is unknown on this thread", id)
	}
}

// A frontend call the runtime drops before dispatch is not the client's to
// answer: the client resends what it got as history and the thread goes on.
func TestFrontendTools_DroppedCallIsNotPending(t *testing.T) {
	t.Parallel()

	partial := delta(chat.MessageDelta{ToolCalls: []tools.ToolCall{call("call-1", "pick_date", `{"after":`)}})
	cutBy := func(reason chat.FinishReason) []chat.MessageStreamResponse {
		return []chat.MessageStreamResponse{partial, {Choices: []chat.MessageStreamChoice{{Index: 0, FinishReason: reason}}}}
	}
	serverFallback := append([]chat.MessageStreamResponse{
		partial,
		delta(chat.MessageDelta{ServerFallback: &chat.ServerFallback{From: "big", To: "small"}}),
	}, text("Which day?")...)

	for _, tc := range []struct {
		name     string
		primary  []chat.MessageStreamResponse
		cut      error
		fallback bool
		// retry: the same model answers again.
		retry bool
	}{
		{name: "length", primary: cutBy(chat.FinishReasonLength)},
		{name: "refusal", primary: cutBy(chat.FinishReasonRefusal)},
		{name: "server fallback", primary: serverFallback},
		{name: "fallback model", primary: []chat.MessageStreamResponse{partial}, cut: &modelerrors.StatusError{StatusCode: http.StatusBadRequest, Err: errors.New("bad request")}, fallback: true},
		{name: "retry", primary: []chat.MessageStreamResponse{partial}, cut: &modelerrors.StatusError{StatusCode: http.StatusServiceUnavailable, Err: errors.New("overloaded")}, retry: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			prov := script(tc.primary, text("Booked"))
			if tc.retry {
				prov = script(tc.primary, text("Which day?"), text("Booked"))
			}
			var opts []dagent.Opt
			if tc.cut != nil {
				prov.cuts = map[int]error{0: tc.cut}
			}
			if tc.fallback {
				opts = append(opts, dagent.WithFallbackModel(script(text("Which day?"))))
			}
			server := startServer(t, singleAgentTeam(prov, opts...), session.NewInMemorySessionStore(), RunOptions{})

			client := newReferenceClient(t, server.url)
			offered := []types.Tool{sdkPickDate}
			client.messages = []types.Message{{ID: "u1", Role: types.RoleUser, Content: "Book a table"}}
			decoded, err := client.run(types.RunAgentInput{ThreadID: "thread-1", RunID: "run-1", Messages: client.messages, Tools: offered})
			require.NoError(t, err)
			assert.Empty(t, client.pendingToolCalls())
			for _, e := range decoded {
				if args, ok := e.(*sdkevents.ToolCallArgsEvent); ok {
					assert.Fail(t, "a dropped call streamed its arguments", args.Delta)
				}
			}

			client.messages = append(client.messages, types.Message{ID: "u2", Role: types.RoleUser, Content: "Tomorrow"})
			_, err = client.run(types.RunAgentInput{ThreadID: "thread-1", RunID: "run-2", Messages: client.messages, Tools: offered})
			require.NoError(t, err)
			assert.Equal(t, "Booked", lastContent(t, client.messages))

			// The resent history stays accepted on the next turn too.
			client.messages = append(client.messages, types.Message{ID: "u3", Role: types.RoleUser, Content: "Thanks"})
			_, err = client.run(types.RunAgentInput{ThreadID: "thread-1", RunID: "run-3", Messages: client.messages, Tools: offered})
			require.NoError(t, err)
		})
	}
}

// A retry after a failed stream may reuse the dropped call's ID for another
// frontend tool: the client gets only the replacement, under its own name and
// arguments, as a distinct call.
func TestFrontendTools_RetryReusesTheIDForAnotherTool(t *testing.T) {
	t.Parallel()

	partial := delta(chat.MessageDelta{ToolCalls: []tools.ToolCall{call("call-1", "pick_date", `{"after":"2026-01-01"}`)}})
	prov := script([]chat.MessageStreamResponse{partial}, calls(call("call-1", "confirm", `{"question":"Book it?"}`)), text("Booked"))
	prov.cuts = map[int]error{0: &modelerrors.StatusError{StatusCode: http.StatusServiceUnavailable, Err: errors.New("overloaded")}}
	server := startServer(t, singleAgentTeam(prov), session.NewInMemorySessionStore(), RunOptions{})

	confirm := types.Tool{Name: "confirm", Description: "Ask the user to confirm", Parameters: map[string]any{"type": "object"}}
	offered := []types.Tool{sdkPickDate, confirm}
	client := newReferenceClient(t, server.url)
	client.messages = []types.Message{{ID: "u1", Role: types.RoleUser, Content: "Book a table"}}
	decoded, err := client.run(types.RunAgentInput{ThreadID: "thread-1", RunID: "run-1", Messages: client.messages, Tools: offered})
	require.NoError(t, err)

	pending := client.pendingToolCalls()
	require.Len(t, pending, 1)
	assert.NotEqual(t, "call-1", pending[0], "the replacement reuses the dropped call's wire ID")
	names := make(map[string]string)
	args := make(map[string]string)
	for _, e := range decoded {
		switch e := e.(type) {
		case *sdkevents.ToolCallStartEvent:
			names[e.ToolCallID] = e.ToolCallName
		case *sdkevents.ToolCallArgsEvent:
			args[e.ToolCallID] += e.Delta
		}
	}
	assert.Equal(t, "confirm", names[pending[0]])
	assert.JSONEq(t, `{"question":"Book it?"}`, args[pending[0]])
	assert.Equal(t, map[string]string{pending[0]: `{"question":"Book it?"}`}, args, "only the replacement streams arguments")

	client.answer(pending[0], "yes")
	_, err = client.run(types.RunAgentInput{ThreadID: "thread-1", RunID: "run-2", Messages: client.messages, Tools: offered})
	require.NoError(t, err)
	assert.Equal(t, "Booked", lastContent(t, client.messages))
	assert.Equal(t, []string{"call-1: yes"}, prov.toolResults(2))
}

// A thread from a server that kept no tool call records continues with the
// results that server streamed but never stored in the thread's own history:
// a sub-agent's calls, a retracted call, also once it records its own calls. A
// thread created with records still refuses an unknown call.
func TestFrontendTools_LegacyThreadWithUnstoredResults(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		// reused is the ID of the unstored call, which the root model reuses
		// for a frontend call once the thread was upgraded.
		reused string
		team   func(reuse ...[]chat.MessageStreamResponse) (*team.Team, *scriptedProvider)
	}{
		{name: "sub-agent call", reused: "c-sub", team: func(reuse ...[]chat.MessageStreamResponse) (*team.Team, *scriptedProvider) {
			var executions atomic.Int32
			child := dagent.New("researcher", "You research", dagent.WithModel(script(calls(call("c-sub", "lookup", `{}`)), text("found it"))), dagent.WithTools(echoTool(&executions)))
			prov := script(append([][]chat.MessageStreamResponse{calls(call("c-root", "transfer_task", `{"agent":"researcher","task":"dig"}`)), text("done")}, reuse...)...)
			root := dagent.New("root", "You delegate", dagent.WithModel(prov),
				dagent.WithSubAgents(child), dagent.WithToolSets(transfertask.New()), dagent.WithTools(echoTool(&executions)))
			return team.New(team.WithAgents(root, child)), prov
		}},
		{name: "retracted call", reused: "c-cut", team: func(reuse ...[]chat.MessageStreamResponse) (*team.Team, *scriptedProvider) {
			var executions atomic.Int32
			cut := []chat.MessageStreamResponse{
				delta(chat.MessageDelta{ToolCalls: []tools.ToolCall{call("c-cut", "lookup", `{"q":`)}}),
				{Choices: []chat.MessageStreamChoice{{Index: 0, FinishReason: chat.FinishReasonLength}}},
			}
			prov := script(append([][]chat.MessageStreamResponse{cut}, reuse...)...)
			return singleAgentTeam(prov, dagent.WithTools(echoTool(&executions))), prov
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			reuse := calls(call(tc.reused, "pick_date", `{}`))
			tm, prov := tc.team(reuse, text("again"), reuse, text("later"))
			store, err := sqlitestore.New(t.Context(), filepath.Join(t.TempDir(), "session.db"))
			require.NoError(t, err)
			t.Cleanup(func() { _ = store.Close() })
			server := startServer(t, tm, store, RunOptions{})

			client := newReferenceClient(t, server.url)
			client.messages = []types.Message{{ID: "u1", Role: types.RoleUser, Content: "Look"}}
			_, err = client.run(types.RunAgentInput{ThreadID: "thread-1", RunID: "run-1", Messages: client.messages})
			require.NoError(t, err)
			require.True(t, slices.ContainsFunc(client.messages, func(m types.Message) bool {
				return m.Role == types.RoleTool && m.ToolCallID == tc.reused
			}))

			// Unknown on a thread that records its calls.
			bogus := slices.Clone(client.messages)
			bogus = append(bogus, types.Message{ID: "x-answer", Role: types.RoleTool, Content: "x", ToolCallID: "nope"}, types.Message{ID: "u2", Role: types.RoleUser, Content: "Again"})
			_, err = client.run(types.RunAgentInput{ThreadID: "thread-1", RunID: "run-2", Messages: bogus})
			require.ErrorContains(t, err, "is unknown on this thread")

			stored, err := store.GetSession(t.Context(), sessionIDFor("thread-1"))
			require.NoError(t, err)
			stored.DeleteAttribute(callsAttribute)
			require.NoError(t, store.UpdateSession(t.Context(), stored))

			// The upgraded thread reuses the unstored ID, then again once it
			// records its calls: each is a distinct call for the client.
			offered := []types.Tool{sdkPickDate}
			seen := []string{tc.reused}
			for i, step := range []struct{ prompt, answer, reply string }{
				{"Again", "Friday", "again"},
				{"Later", "Monday", "later"},
			} {
				client.messages = append(client.messages, types.Message{ID: fmt.Sprintf("p%d", i), Role: types.RoleUser, Content: step.prompt})
				_, err = client.run(types.RunAgentInput{ThreadID: "thread-1", RunID: fmt.Sprintf("ask-%d", i), Messages: client.messages, Tools: offered})
				require.NoError(t, err)
				pending := client.pendingToolCalls()
				require.Len(t, pending, 1)
				assert.NotContains(t, seen, pending[0], "the client merges the new call into an earlier one")
				seen = append(seen, pending[0])

				client.answer(pending[0], step.answer)
				_, err = client.run(types.RunAgentInput{ThreadID: "thread-1", RunID: fmt.Sprintf("answer-%d", i), Messages: client.messages, Tools: offered})
				require.NoError(t, err)
				assert.Equal(t, step.reply, lastContent(t, client.messages))
				assert.Contains(t, prov.toolResults(prov.callCount()-1), tc.reused+": "+step.answer)
			}
		})
	}
}

// A thread created with call records is not a legacy thread before its first
// call: it still refuses an unknown call, after a restart too.
func TestFrontendTools_NewThreadWithoutCallsRefusesUnknownResults(t *testing.T) {
	t.Parallel()

	dbPath := filepath.Join(t.TempDir(), "session.db")
	store, err := sqlitestore.New(t.Context(), dbPath)
	require.NoError(t, err)
	prov := script(text("hi"))
	startServer(t, singleAgentTeam(prov), store, RunOptions{}).run(t, frontendInput("thread-1", "run-1", userMsg("u1", "Hello")))
	require.NoError(t, store.Close())

	reopened, err := sqlitestore.New(t.Context(), dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = reopened.Close() })
	after := startServer(t, singleAgentTeam(prov), reopened, RunOptions{})
	status, _, body := after.post(t, frontendInput("thread-1", "run-2",
		userMsg("u1", "Hello"), map[string]any{"id": "m1", "role": "assistant", "content": "hi"}, toolMsg("nope", "x"), userMsg("u2", "Again")))
	assert.Equal(t, http.StatusBadRequest, status)
	assert.Contains(t, body, "is unknown on this thread")
}

func countFunc[T any](s []T, f func(T) bool) int {
	n := 0
	for _, v := range s {
		if f(v) {
			n++
		}
	}
	return n
}

// A cancel rejected for an invalid result leaves the expired interrupt to
// its corrected retry, which still reports the calls it abandoned.
func TestFrontendTools_RejectedCancelKeepsTheExpiredInterrupt(t *testing.T) {
	t.Parallel()

	var executions atomic.Int32
	prov := script(calls(call("c1", "pick_date", `{}`), call("c2", "lookup", `{}`)), text("Booked"))
	server := approvalServer(t, prov, session.NewInMemorySessionStore(), echoTool(&executions))

	_, events, _ := server.post(t, frontendInput("thread-1", "run-1", userMsg("u1", "Book")))
	id := interruptOf(t, events)["id"].(string)
	server.srv.approvals.evictExpired(time.Now().Add(defaultApprovalTTL + time.Minute))

	history := []map[string]any{userMsg("u1", "Book"), assistantCall("c1", "pick_date"), assistantCall("c2", "lookup")}
	status, _, body := server.post(t, inputWith("thread-1", "run-2", []any{pickDate}, []map[string]any{cancelled(id)}, append(history, toolMsg("zz", "2026-12-25"))...))
	require.Equal(t, http.StatusBadRequest, status, body)

	lines := server.run(t, inputWith("thread-1", "run-3", []any{pickDate}, []map[string]any{cancelled(id)}, append(history, toolMsg("c1", "2026-12-25"))...))
	assert.Contains(t, lines, "TOOL_CALL_RESULT content="+abandonedToolResult+" messageId=c2-result role=tool toolCallId=c2")
	assert.Equal(t, "RUN_FINISHED runId=run-3 threadId=thread-1", lines[len(lines)-1])
	assert.Zero(t, executions.Load())
}

// The interrupt comes before the frontend call is dispatched: the resume
// carries its answer before the runtime hands it to the client.
func TestFrontendTools_ApprovalBeforeTheFrontendCall(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		answers []map[string]any
		want    []string
	}{
		// The client's answer is stored with the resume, before c2 runs.
		"answered":   {[]map[string]any{toolMsg("c1", "2026-12-25")}, []string{"c1: 2026-12-25", "c2: sunny"}},
		"unanswered": {nil, []string{"c1: " + unansweredToolResult + " (error)", "c2: sunny"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var executions atomic.Int32
			prov := script(calls(call("c2", "lookup", `{}`), call("c1", "pick_date", `{}`)), text("Booked"))
			server := approvalServer(t, prov, sqliteStore(t), echoTool(&executions))

			_, events, body := server.post(t, frontendInput("thread-1", "run-1", userMsg("u1", "Book")))
			interrupt := interruptOf(t, events)
			require.Equal(t, "c2", interrupt["toolCallId"], body)

			history := []map[string]any{userMsg("u1", "Book"), assistantCall("c2", "lookup"), assistantCall("c1", "pick_date")}
			resume := []map[string]any{resolved(interrupt["id"].(string), decision("approve"))}
			lines := server.run(t, inputWith("thread-1", "run-2", []any{pickDate}, resume, append(history, tc.answers...)...))
			assert.Equal(t, "RUN_FINISHED runId=run-2 threadId=thread-1", lines[len(lines)-1])
			assert.Equal(t, tc.want, prov.toolResults(1))
			assert.EqualValues(t, 1, executions.Load())
			assert.Equal(t, 2, prov.callCount())
		})
	}
}

// A deny rule refuses a frontend call before the approval of its batch
// pauses the run: an answer the resume sends anyway is history.
func TestFrontendTools_DeniedCallBeforeAnApproval(t *testing.T) {
	t.Parallel()

	var executions atomic.Int32
	prov := script(calls(call("c2", "lookup", `{}`), call("c1", "pick_date", `{}`)), text("Booked"))
	root := dagent.New("root", "test", dagent.WithModel(prov), dagent.WithTools(echoTool(&executions)))
	tm := team.New(team.WithAgents(root), team.WithPermissions(permissions.NewCheckerFromRules(nil, nil, []string{"pick_date"})))
	server := startServerWithSafety(t, tm, sqliteStore(t), session.SafetyPolicyStrict, RunOptions{ToolApproval: true})

	_, events, body := server.post(t, frontendInput("thread-1", "run-1", userMsg("u1", "Book")))
	interrupt := interruptOf(t, events)
	require.Equal(t, "c2", interrupt["toolCallId"], body)
	denied := "TOOL_CALL_RESULT content=Tool 'pick_date' is denied by permissions configuration. messageId=c1-result role=tool toolCallId=c1"
	assert.Contains(t, render(events), denied)

	history := []map[string]any{userMsg("u1", "Book"), assistantCall("c2", "lookup"), assistantCall("c1", "pick_date"), toolMsg("c1", "2026-12-25")}
	resume := []map[string]any{resolved(interrupt["id"].(string), decision("approve"))}
	assert.Equal(t, []string{
		"RUN_STARTED runId=run-2 threadId=thread-1",
		"TOOL_CALL_RESULT content=sunny messageId=c2-result role=tool toolCallId=c2",
		"TEXT_MESSAGE_START messageId=m1 role=assistant",
		"TEXT_MESSAGE_CONTENT delta=Booked messageId=m1",
		"TEXT_MESSAGE_END messageId=m1",
		"RUN_FINISHED runId=run-2 threadId=thread-1",
	}, server.run(t, inputWith("thread-1", "run-2", []any{pickDate}, resume, history...)))
	assert.Equal(t, []string{"c1: Tool 'pick_date' is denied by permissions configuration. (error)", "c2: sunny"}, prov.toolResults(1))
}

// A batch with a frontend call pauses on the elicitation of a tool that runs:
// the resume answers both.
func TestFrontendTools_WithAnElicitation(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		answers []map[string]any
		want    []string
	}{
		"answered":   {[]map[string]any{toolMsg("c1", "2026-12-25")}, []string{"c1: 2026-12-25", `c2: accept {"name":"Ada"}`}},
		"unanswered": {nil, []string{"c1: " + unansweredToolResult + " (error)", `c2: accept {"name":"Ada"}`}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			prov := script(calls(call("c2", "ask", `{}`), call("c1", "pick_date", `{}`)), text("Booked"))
			server := elicitationServer(t, prov, true, askTool(formParams()))
			// The frontend call must not hold the pause until the hold expires.
			server.srv.approvals.hold = time.Hour

			_, events, body := server.post(t, frontendInput("thread-1", "run-1", userMsg("u1", "Book")))
			interrupt := interruptOf(t, events)
			require.Equal(t, "input_required", interrupt["reason"], body)
			assert.Contains(t, render(events), "TOOL_CALL_END toolCallId=c1")

			history := []map[string]any{userMsg("u1", "Book"), assistantCall("c2", "ask"), assistantCall("c1", "pick_date")}
			resume := []map[string]any{resolved(interrupt["id"].(string), elicitationAnswerOf("accept", map[string]any{"name": "Ada"}))}
			lines := server.run(t, inputWith("thread-1", "run-2", []any{pickDate}, resume, append(history, tc.answers...)...))
			assert.Contains(t, lines, `TOOL_CALL_RESULT content=accept {"name":"Ada"} messageId=c2-result role=tool toolCallId=c2`)
			assert.Equal(t, "RUN_FINISHED runId=run-2 threadId=thread-1", lines[len(lines)-1], lines)
			assert.ElementsMatch(t, tc.want, prov.toolResults(1))
		})
	}
}

// failingAnswerStore fails AddMessage for tool results while fail is set, or
// past the inserts allowed while limited is set, and UpdateSession while
// failUpdate is set.
type failingAnswerStore struct {
	session.Store

	fail       atomic.Bool
	limited    atomic.Bool
	allowed    atomic.Int32
	failUpdate atomic.Bool
}

func (s *failingAnswerStore) UpdateSession(ctx context.Context, sess *session.Session) error {
	if s.failUpdate.Load() {
		return errors.New("disk full")
	}
	return s.Store.UpdateSession(ctx, sess)
}

func (s *failingAnswerStore) AddMessage(ctx context.Context, sessionID string, msg *session.Message) (int64, error) {
	if msg.Message.Role == chat.MessageRoleTool && (s.fail.Load() || s.limited.Load() && s.allowed.Add(-1) < 0) {
		return 0, errors.New("disk full")
	}
	return s.Store.AddMessage(ctx, sessionID, msg)
}

// Answers that cannot be stored leave the resume unapplied: no grant, no
// elicitation answer delivered, and the same resume replayed goes through.
func TestFrontendTools_AnswersNotStoredLeaveTheResumeUnapplied(t *testing.T) {
	t.Parallel()

	t.Run("grant", func(t *testing.T) {
		t.Parallel()

		var executions atomic.Int32
		prov := script(calls(call("c2", "lookup", `{}`), call("c1", "pick_date", `{}`)), text("Booked"))
		store := &failingAnswerStore{Store: sqliteStore(t)}
		server := approvalServer(t, prov, store, echoTool(&executions))

		_, events, body := server.post(t, frontendInput("thread-1", "run-1", userMsg("u1", "Book")))
		interrupt := interruptOf(t, events)
		require.Equal(t, "c2", interrupt["toolCallId"], body)

		history := []map[string]any{userMsg("u1", "Book"), assistantCall("c2", "lookup"), assistantCall("c1", "pick_date"), toolMsg("c1", "2026-12-25")}
		resume := []map[string]any{resolved(interrupt["id"].(string), decision("approve-in-context"))}
		input := inputWith("thread-1", "run-2", []any{pickDate}, resume, history...)

		store.fail.Store(true)
		status, _, body := server.post(t, input)
		require.Equal(t, http.StatusInternalServerError, status, body)
		assert.Contains(t, body, "still pending")
		run, parked := server.srv.approvals.pending("thread-1")
		require.True(t, parked)
		assert.Empty(t, run.sess.Permissions)
		stored, err := store.GetSession(t.Context(), sessionIDFor("thread-1"))
		require.NoError(t, err)
		assert.Empty(t, stored.Permissions)
		assert.Zero(t, executions.Load())

		store.fail.Store(false)
		lines := server.run(t, input)
		assert.Equal(t, "RUN_FINISHED runId=run-2 threadId=thread-1", lines[len(lines)-1])
		assert.EqualValues(t, 1, executions.Load())
		assert.Equal(t, []string{"c1: 2026-12-25", "c2: sunny"}, prov.toolResults(1))
	})

	// The answers are stored before the grant fails: the replay finds them as
	// history and each reaches the model once.
	t.Run("grant after the answers", func(t *testing.T) {
		t.Parallel()

		var executions atomic.Int32
		prov := script(calls(call("c2", "lookup", `{}`), call("c1", "pick_date", `{}`)), text("Booked"))
		store := &failingAnswerStore{Store: sqliteStore(t)}
		server := approvalServer(t, prov, store, echoTool(&executions))

		_, events, body := server.post(t, frontendInput("thread-1", "run-1", userMsg("u1", "Book")))
		interrupt := interruptOf(t, events)
		require.Equal(t, "c2", interrupt["toolCallId"], body)

		history := []map[string]any{userMsg("u1", "Book"), assistantCall("c2", "lookup"), assistantCall("c1", "pick_date"), toolMsg("c1", "2026-12-25")}
		resume := []map[string]any{resolved(interrupt["id"].(string), decision("approve-in-context"))}
		input := inputWith("thread-1", "run-2", []any{pickDate}, resume, history...)

		store.failUpdate.Store(true)
		status, _, body := server.post(t, input)
		require.Equal(t, http.StatusInternalServerError, status, body)
		assert.Contains(t, body, "failed to store the grant")
		_, parked := server.srv.approvals.pending("thread-1")
		require.True(t, parked)
		assert.Zero(t, executions.Load())

		store.failUpdate.Store(false)
		lines := server.run(t, input)
		assert.Equal(t, "RUN_FINISHED runId=run-2 threadId=thread-1", lines[len(lines)-1])
		assert.EqualValues(t, 1, executions.Load())
		assert.Equal(t, []string{"c1: 2026-12-25", "c2: sunny"}, prov.toolResults(1))
	})

	// The answer left out is stored before the grant fails: the retry still
	// streams its result, once.
	t.Run("grant after an omitted answer", func(t *testing.T) {
		t.Parallel()

		var executions atomic.Int32
		prov := script(calls(call("c2", "lookup", `{}`), call("c1", "pick_date", `{}`)), text("Booked"))
		store := &failingAnswerStore{Store: sqliteStore(t)}
		server := approvalServer(t, prov, store, echoTool(&executions))

		_, events, body := server.post(t, frontendInput("thread-1", "run-1", userMsg("u1", "Book")))
		interrupt := interruptOf(t, events)
		require.Equal(t, "c2", interrupt["toolCallId"], body)

		history := []map[string]any{userMsg("u1", "Book"), assistantCall("c2", "lookup"), assistantCall("c1", "pick_date")}
		resume := []map[string]any{resolved(interrupt["id"].(string), decision("approve-in-context"))}
		input := inputWith("thread-1", "run-2", []any{pickDate}, resume, history...)

		store.failUpdate.Store(true)
		status, _, body := server.post(t, input)
		require.Equal(t, http.StatusInternalServerError, status, body)
		store.failUpdate.Store(false)

		lines := server.run(t, input)
		assert.Equal(t, "RUN_FINISHED runId=run-2 threadId=thread-1", lines[len(lines)-1])
		results := slices.DeleteFunc(toolResults(lines), func(l string) bool { return !strings.Contains(l, "toolCallId=c1") })
		assert.Equal(t, []string{"TOOL_CALL_RESULT content=" + unansweredToolResult + " messageId=c1-result role=tool toolCallId=c1"}, results)
		assert.Equal(t, []string{"c1: " + unansweredToolResult + " (error)", "c2: sunny"}, prov.toolResults(1))
	})

	t.Run("elicitation", func(t *testing.T) {
		t.Parallel()

		prov := script(calls(call("c2", "ask", `{}`), call("c1", "pick_date", `{}`)), text("Booked"))
		store := &failingAnswerStore{Store: session.NewInMemorySessionStore()}
		server := startServer(t, singleAgentTeam(prov, dagent.WithTools(askTool(formParams()))), store, RunOptions{Elicitation: true})
		server.srv.approvals.hold = time.Hour

		_, events, body := server.post(t, frontendInput("thread-1", "run-1", userMsg("u1", "Book")))
		interrupt := interruptOf(t, events)
		require.Equal(t, "input_required", interrupt["reason"], body)

		history := []map[string]any{userMsg("u1", "Book"), assistantCall("c2", "ask"), assistantCall("c1", "pick_date"), toolMsg("c1", "2026-12-25")}
		resume := []map[string]any{resolved(interrupt["id"].(string), elicitationAnswerOf("accept", map[string]any{"name": "Ada"}))}
		input := inputWith("thread-1", "run-2", []any{pickDate}, resume, history...)

		store.fail.Store(true)
		status, _, body := server.post(t, input)
		require.Equal(t, http.StatusInternalServerError, status, body)
		_, parked := server.srv.approvals.pending("thread-1")
		require.True(t, parked)

		store.fail.Store(false)
		_, events, body = server.post(t, input)
		lines := render(events)
		assert.Contains(t, lines, `TOOL_CALL_RESULT content=accept {"name":"Ada"} messageId=c2-result role=tool toolCallId=c2`, body)
		assert.NotContains(t, strings.Join(lines, "\n"), "answered after its tool stopped waiting")
		assert.Equal(t, "RUN_FINISHED runId=run-2 threadId=thread-1", lines[len(lines)-1], lines)
		assert.ElementsMatch(t, []string{"c1: 2026-12-25", `c2: accept {"name":"Ada"}`}, prov.toolResults(1))
	})
}

// A write of the results that fails part way leaves a request its identical
// retry completes: each result reaches the model, and the client, once.
func TestFrontendTools_PartlyStoredAnswers(t *testing.T) {
	t.Parallel()

	for _, answered := range []string{"c1", "c2"} {
		for _, allowed := range []int32{0, 1} {
			t.Run(fmt.Sprintf("%s answered, %d stored", answered, allowed), func(t *testing.T) {
				t.Parallel()

				omitted := map[string]string{"c1": "c2", "c2": "c1"}[answered]
				prov := script(calls(call("c1", "pick_date", `{}`), call("c2", "pick_date", `{}`)), text("Booked"))
				store := &failingAnswerStore{Store: sqliteStore(t)}
				server := startServer(t, singleAgentTeam(prov), store, RunOptions{})

				_, events, body := server.post(t, frontendInput("thread-1", "run-1", userMsg("u1", "Book")))
				require.Equal(t, []any{"c1", "c2"}, pendingOf(t, events), body)

				history := []map[string]any{userMsg("u1", "Book"), assistantCall("c1", "pick_date"), assistantCall("c2", "pick_date")}
				input := frontendInput("thread-1", "run-2", append(history, toolMsg(answered, "2026-12-25"))...)
				store.allowed.Store(allowed)
				store.limited.Store(true)
				status, _, body := server.post(t, input)
				require.Equal(t, http.StatusInternalServerError, status, body)
				store.limited.Store(false)

				lines := server.run(t, input)
				assert.Equal(t, "RUN_FINISHED runId=run-2 threadId=thread-1", lines[len(lines)-1])
				assert.Equal(t, []string{"TOOL_CALL_RESULT content=" + unansweredToolResult + " messageId=" + omitted + "-result role=tool toolCallId=" + omitted}, toolResults(lines))
				assert.ElementsMatch(t, []string{answered + ": 2026-12-25", omitted + ": " + unansweredToolResult + " (error)"}, prov.toolResults(1))
			})
		}
	}
}

// A refused call has a stored result while its sibling waits: a request with
// nothing new is still refused, and the refusal the client holds is not sent
// again.
func TestFrontendTools_RefusedSiblingIsNotARetry(t *testing.T) {
	t.Parallel()

	confirm := map[string]any{"name": "confirm", "description": "Ask the user to confirm"}
	prov := script(calls(call("c1", "confirm", `{}`), call("c2", "pick_date", `{}`)), text("Booked"))
	root := dagent.New("root", "test", dagent.WithModel(prov))
	server := startServer(t, team.New(team.WithAgents(root), team.WithPermissions(permissions.NewCheckerFromRules(nil, nil, []string{"confirm"}))), session.NewInMemorySessionStore(), RunOptions{})
	offered := []any{pickDate, confirm}

	_, events, body := server.post(t, inputWith("thread-1", "run-1", offered, nil, userMsg("u1", "Book")))
	require.Equal(t, []any{"c2"}, pendingOf(t, events), body)
	refusal := toolResult(t, render(events))
	require.Contains(t, refusal, "toolCallId=c1")

	history := []map[string]any{userMsg("u1", "Book"), assistantCall("c1", "confirm"), toolMsg("c1", "denied"), assistantCall("c2", "pick_date")}
	status, _, body := server.post(t, inputWith("thread-1", "run-2", offered, nil, history...))
	assert.Equal(t, http.StatusBadRequest, status, body)

	lines := server.run(t, inputWith("thread-1", "run-3", offered, nil, append(history, toolMsg("c2", "2026-12-25"))...))
	assert.Empty(t, toolResults(lines))
	assert.Equal(t, "RUN_FINISHED runId=run-3 threadId=thread-1", lines[len(lines)-1])
	assert.Contains(t, prov.toolResults(1), "c2: 2026-12-25")
}

// toolResults returns the TOOL_CALL_RESULT lines of a rendered stream.
func toolResults(lines []string) []string {
	var out []string
	for _, l := range lines {
		if strings.HasPrefix(l, "TOOL_CALL_RESULT ") {
			out = append(out, l)
		}
	}
	return out
}

// The schemas AG-UI clients build are accepted: zod-to-json-schema (draft-07),
// zod 4 (2020-12), and an empty schema, which means no parameters.
func TestFrontendTools_AcceptsClientSchemas(t *testing.T) {
	t.Parallel()

	prov := script(text("Hi"))
	server := startServer(t, singleAgentTeam(prov), session.NewInMemorySessionStore(), RunOptions{})

	var offered []any
	for name, raw := range map[string]string{
		"zod3": `{"type":"object","properties":{"city":{"type":"string"},"days":{"type":"array","items":{"type":"number","minimum":1}},` +
			`"home":{"type":"object","properties":{"x":{"type":"string"}}},"work":{"$ref":"#/properties/home"}},` +
			`"required":["city"],"additionalProperties":false,"$schema":"http://json-schema.org/draft-07/schema#"}`,
		"zod4": `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","properties":{"unit":{"type":"string","enum":["c","f"]},` +
			`"note":{"anyOf":[{"type":"string"},{"type":"null"}]}},"required":["unit"],"additionalProperties":false}`,
		"zod3defs": `{"type":"object","properties":{"pair":{"type":"array","minItems":2,"maxItems":2,"items":[{"type":"string"},{"type":"number"}]},` +
			`"a":{"$ref":"#/definitions/addr"},"b":{"type":["string","null"]}},"definitions":{"addr":{"type":"object"}},` +
			`"$schema":"http://json-schema.org/draft-07/schema#"}`,
		"zod4defs": `{"$schema":"https://json-schema.org/draft/2020-12/schema","$id":"https://app.example/tool.json","type":"object",` +
			`"properties":{"pair":{"type":"array","prefixItems":[{"type":"string"},{"type":"number"}]},"a":{"$ref":"#/$defs/addr"},` +
			`"c":{"const":"x"},"d":{"type":"string","format":"date-time"}},"$defs":{"addr":{"type":"object"}}}`,
		"extension": `{"type":"object","properties":{"x":{"type":"string","nullable":true,"x-ui":"picker"}}}`,
		"empty":     `{}`,
	} {
		var params map[string]any
		require.NoError(t, json.Unmarshal([]byte(raw), &params))
		offered = append(offered, map[string]any{"name": name, "description": name, "parameters": params})
	}

	status, _, body := server.post(t, inputWith("thread-1", "run-1", offered, nil, userMsg("u1", "Hi")))
	require.Equal(t, http.StatusOK, status, body)
	assert.Subset(t, prov.firstOffer(), []string{"zod3", "zod3defs", "zod4", "zod4defs", "extension", "empty"})
}

// catalogToolSet lists no tool: its tools are reached through hosted tool
// search only.
type catalogToolSet struct{ catalog []tools.Tool }

func (catalogToolSet) Tools(context.Context) ([]tools.Tool, error) { return nil, nil }

func (c catalogToolSet) CatalogTools(context.Context) ([]tools.Tool, error) { return c.catalog, nil }

// A catalog tool is a tool of the agent too, searchable or not by its model:
// the runtime would otherwise drop the frontend tool that takes its name.
func TestFrontendTools_RejectsACatalogToolName(t *testing.T) {
	t.Parallel()

	prov := script(text("Hi"))
	root := dagent.New("root", "test", dagent.WithModel(prov), dagent.WithToolSets(catalogToolSet{catalog: []tools.Tool{{Name: "deploy", Description: "d"}}}))
	server := startServer(t, team.New(team.WithAgents(root)), session.NewInMemorySessionStore(), RunOptions{})

	status, _, body := server.post(t, inputWith("thread-1", "run-1", []any{map[string]any{"name": "deploy"}}, nil, userMsg("u1", "Hi")))
	assert.Equal(t, http.StatusBadRequest, status)
	assert.Contains(t, body, `tools[0]: name \"deploy\" is a tool of agent \"root\"`)
	assert.Zero(t, prov.callCount())
}
