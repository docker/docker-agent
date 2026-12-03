package agui

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	dagent "github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tools"
)

var nameForm = map[string]any{
	"type":       "object",
	"properties": map[string]any{"name": map[string]any{"type": "string"}},
	"required":   []any{"name"},
}

// askTool elicits params while it runs and returns the answer as
// "action content".
func askTool(params *mcp.ElicitParams) tools.Tool {
	return tools.Tool{
		Name:        "ask",
		Description: "asks the user",
		Parameters:  map[string]any{},
		Annotations: tools.ToolAnnotations{ReadOnlyHint: true},
		Handler: func(ctx context.Context, _ tools.ToolCall, _ tools.Runtime) (*tools.ToolCallResult, error) {
			result, err := tools.ScopedElicitationHandler(ctx, params)
			if err != nil {
				return tools.ResultError(err.Error()), nil
			}
			out := string(result.Action)
			if result.Content != nil {
				content, err := json.Marshal(result.Content)
				if err != nil {
					return nil, err
				}
				out += " " + string(content)
			}
			return tools.ResultSuccess(out), nil
		},
	}
}

func formParams() *mcp.ElicitParams {
	return &mcp.ElicitParams{Message: "Who are you?", RequestedSchema: nameForm}
}

func elicitationServer(t *testing.T, prov *scriptedProvider, enabled bool, agentTools ...tools.Tool) *testServer {
	t.Helper()
	return startServer(t, singleAgentTeam(prov, dagent.WithTools(agentTools...)), session.NewInMemorySessionStore(), RunOptions{Elicitation: enabled})
}

func elicitationAnswerOf(action string, content map[string]any) map[string]any {
	payload := map[string]any{"action": action}
	if content != nil {
		payload["content"] = content
	}
	return payload
}

// interruptsOf checks that events end on a run paused on interrupts, and
// returns them.
func interruptsOf(t *testing.T, events []wireEvent) []map[string]any {
	t.Helper()

	require.NotEmpty(t, events)
	last := events[len(events)-1]
	require.Equal(t, "RUN_FINISHED", last.kind())
	outcome, ok := last["outcome"].(map[string]any)
	require.True(t, ok, "RUN_FINISHED has no outcome: %v", last)
	require.Equal(t, "interrupt", outcome["type"])
	raw, ok := outcome["interrupts"].([]any)
	require.True(t, ok)
	out := make([]map[string]any, 0, len(raw))
	for _, i := range raw {
		out = append(out, i.(map[string]any))
	}
	return out
}

func TestElicitation_FormAnswered(t *testing.T) {
	t.Parallel()

	prov := script(toolCall("ask", "{}"), text("Hello Ada"))
	server := elicitationServer(t, prov, true, askTool(formParams()))

	status, events, body := server.post(t, userInput("thread-1", "run-1", "u1:Hi"))
	require.Equal(t, http.StatusOK, status, body)
	assert.Equal(t, []string{
		"RUN_STARTED runId=run-1 threadId=thread-1",
		"TOOL_CALL_START toolCallId=call-1 toolCallName=ask",
		"TOOL_CALL_ARGS delta={} toolCallId=call-1",
		"TOOL_CALL_END toolCallId=call-1",
	}, render(events[:len(events)-1]))
	interrupt := interruptOf(t, events)
	id, _ := interrupt["id"].(string)
	assert.True(t, strings.HasPrefix(id, "interrupt-"), id)
	assert.Equal(t, "input_required", interrupt["reason"])
	assert.Equal(t, "Who are you?", interrupt["message"])
	assert.Equal(t, map[string]any{"mode": "form"}, interrupt["metadata"])
	expiresAt, err := time.Parse(time.RFC3339, interrupt["expiresAt"].(string))
	require.NoError(t, err)
	assert.WithinDuration(t, time.Now().Add(defaultApprovalTTL), expiresAt, time.Minute)
	schema := interrupt["responseSchema"].(map[string]any)
	assert.Equal(t, false, schema["additionalProperties"])
	assert.Equal(t, []any{"action"}, schema["required"])
	properties := schema["properties"].(map[string]any)
	assert.Equal(t, []any{"accept", "decline"}, properties["action"].(map[string]any)["enum"])
	assert.Equal(t, "object", properties["content"].(map[string]any)["type"])
	assert.Contains(t, properties["content"].(map[string]any)["properties"], "name")
	assert.Equal(t, []any{
		map[string]any{
			"if":   map[string]any{"properties": map[string]any{"action": map[string]any{"const": "decline"}}},
			"then": map[string]any{"not": map[string]any{"required": []any{"content"}}},
		},
		map[string]any{
			"if":   map[string]any{"properties": map[string]any{"action": map[string]any{"const": "accept"}}},
			"then": map[string]any{"required": []any{"content"}},
		},
	}, schema["allOf"])

	assert.Equal(t, []string{
		"RUN_STARTED runId=run-2 threadId=thread-1",
		`TOOL_CALL_RESULT content=accept {"name":"Ada"} messageId=call-1-result role=tool toolCallId=call-1`,
		"TEXT_MESSAGE_START messageId=m1 role=assistant",
		"TEXT_MESSAGE_CONTENT delta=Hello Ada messageId=m1",
		"TEXT_MESSAGE_END messageId=m1",
		"RUN_FINISHED runId=run-2 threadId=thread-1",
	}, server.run(t, resumeInput("thread-1", "run-2", resolved(id, elicitationAnswerOf("accept", map[string]any{"name": "Ada"})))))
}

func TestElicitation_DeclinedAndCancelled(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		answer func(id string) map[string]any
		result string
	}{
		{"decline", func(id string) map[string]any { return resolved(id, elicitationAnswerOf("decline", nil)) }, "decline"},
		{"cancelled", cancelled, "cancel"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			prov := script(toolCall("ask", "{}"), text("ok"))
			server := elicitationServer(t, prov, true, askTool(formParams()))
			id := pause(t, server)

			lines := server.run(t, resumeInput("thread-1", "run-2", tc.answer(id)))
			assert.Equal(t, "TOOL_CALL_RESULT content="+tc.result+" messageId=call-1-result role=tool toolCallId=call-1", toolResult(t, lines))
			assert.Equal(t, "RUN_FINISHED runId=run-2 threadId=thread-1", lines[len(lines)-1])
		})
	}
}

func TestElicitation_URLMode(t *testing.T) {
	t.Parallel()

	prov := script(toolCall("ask", "{}"), text("ok"))
	server := elicitationServer(t, prov, true, askTool(&mcp.ElicitParams{
		Mode: "url", Message: "Open the page", URL: "https://example.com/consent", ElicitationID: "e-1",
	}))

	status, events, body := server.post(t, userInput("thread-1", "run-1", "u1:Hi"))
	require.Equal(t, http.StatusOK, status, body)
	interrupt := interruptOf(t, events)
	assert.Equal(t, map[string]any{"mode": "url", "url": "https://example.com/consent"}, interrupt["metadata"])
	properties := interrupt["responseSchema"].(map[string]any)["properties"].(map[string]any)
	assert.NotContains(t, properties, "content")

	id := interrupt["id"].(string)
	status, _, body = server.post(t, resumeInput("thread-1", "run-2", resolved(id, elicitationAnswerOf("accept", map[string]any{"name": "Ada"}))))
	assert.Equal(t, http.StatusBadRequest, status, body)

	lines := server.run(t, resumeInput("thread-1", "run-2", resolved(id, elicitationAnswerOf("accept", nil))))
	assert.Equal(t, "TOOL_CALL_RESULT content=accept messageId=call-1-result role=tool toolCallId=call-1", toolResult(t, lines))
}

// Invalid answers are refused at the boundary: the run stays parked and a
// valid retry still resumes it.
func TestElicitation_InvalidAnswerLeavesTheRunParked(t *testing.T) {
	t.Parallel()

	prov := script(toolCall("ask", "{}"), text("ok"))
	server := elicitationServer(t, prov, true, askTool(formParams()))
	id := pause(t, server)

	for name, payload := range map[string]map[string]any{
		"unknown action":     {"action": "maybe"},
		"action not string":  {"action": 1},
		"extra field":        {"action": "accept", "content": map[string]any{"name": "Ada"}, "note": "x"},
		"content type":       {"action": "accept", "content": "Ada"},
		"missing required":   {"action": "accept", "content": map[string]any{}},
		"missing content":    {"action": "accept"},
		"wrong field type":   {"action": "accept", "content": map[string]any{"name": 3}},
		"undeclared field":   {"action": "accept", "content": map[string]any{"name": "Ada", "age": "3"}},
		"content on decline": {"action": "decline", "content": map[string]any{"name": "Ada"}},
		"approval decision":  decision("approve"),
	} {
		status, _, body := server.post(t, resumeInput("thread-1", "run-2", resolved(id, payload)))
		assert.Equal(t, http.StatusBadRequest, status, "%s: %s", name, body)
	}
	assert.Equal(t, 1, prov.callCount())

	lines := server.run(t, resumeInput("thread-1", "run-2", resolved(id, elicitationAnswerOf("accept", map[string]any{"name": "Ada"}))))
	assert.Equal(t, `TOOL_CALL_RESULT content=accept {"name":"Ada"} messageId=call-1-result role=tool toolCallId=call-1`, toolResult(t, lines))
}

// Two calls of one turn eliciting in parallel pause the run once, on both;
// the resume must address both.
func TestElicitation_ParallelCalls(t *testing.T) {
	t.Parallel()

	prov := script(toolCalls("ask", "call-1", "call-2"), text("ok"))
	server := elicitationServer(t, prov, true, askTool(formParams()))

	status, events, body := server.post(t, userInput("thread-1", "run-1", "u1:Hi"))
	require.Equal(t, http.StatusOK, status, body)
	interrupts := interruptsOf(t, events)
	require.Len(t, interrupts, 2)
	first, second := interrupts[0]["id"].(string), interrupts[1]["id"].(string)
	assert.NotEqual(t, first, second)

	status, _, body = server.post(t, resumeInput("thread-1", "run-2", resolved(first, elicitationAnswerOf("decline", nil))))
	assert.Equal(t, http.StatusBadRequest, status)
	assert.Contains(t, body, "is not addressed")

	status, events, body = server.post(t, resumeInput("thread-1", "run-2",
		resolved(first, elicitationAnswerOf("accept", map[string]any{"name": "Ada"})),
		resolved(second, elicitationAnswerOf("decline", nil))))
	require.Equal(t, http.StatusOK, status, body)
	results := map[string]bool{}
	for _, line := range render(events) {
		if strings.HasPrefix(line, "TOOL_CALL_RESULT") {
			results[line] = true
		}
	}
	assert.Len(t, results, 2)
	lines := render(events)
	assert.Equal(t, "RUN_FINISHED runId=run-2 threadId=thread-1", lines[len(lines)-1])
}

// A call that needs approval and a call that elicits in the same turn pause
// the run once, on both interrupts.
func TestElicitation_WithToolApproval(t *testing.T) {
	t.Parallel()

	var executions atomic.Int32
	prov := script([]chat.MessageStreamResponse{
		delta(chat.MessageDelta{ToolCalls: []tools.ToolCall{
			{ID: "call-1", Type: "function", Function: tools.FunctionCall{Name: "ask", Arguments: "{}"}},
			{ID: "call-2", Type: "function", Function: tools.FunctionCall{Name: "lookup", Arguments: "{}"}},
		}}),
		{Choices: []chat.MessageStreamChoice{{Index: 0, FinishReason: chat.FinishReasonToolCalls}}},
	}, text("ok"))
	tm := singleAgentTeam(prov, dagent.WithTools(askTool(formParams()), echoTool(&executions)))
	server := startServerWithSafety(t, tm, session.NewInMemorySessionStore(), session.SafetyPolicyBalanced, RunOptions{ToolApproval: true, Elicitation: true})

	// The approval and the elicitation are raised together or one run apart,
	// as the runtime orders them: answer each by its kind until the run ends.
	body := userInput("thread-1", "run-1", "u1:Hi")
	kinds := map[string]bool{}
	var lines []string
	for round := 2; ; round++ {
		status, events, errBody := server.post(t, body)
		require.Equal(t, http.StatusOK, status, errBody)
		lines = append(lines, render(events)...)
		if events[len(events)-1]["outcome"] == nil {
			break
		}
		require.Less(t, round, 5, "the run does not end")
		runID := "run-" + strconv.Itoa(round)
		var right, wrong []map[string]any
		for _, interrupt := range interruptsOf(t, events) {
			id := interrupt["id"].(string)
			kinds[interrupt["reason"].(string)] = true
			switch interrupt["reason"] {
			case "tool_call":
				assert.Equal(t, "call-2", interrupt["toolCallId"])
				right = append(right, resolved(id, decision("approve")))
				wrong = append(wrong, resolved(id, elicitationAnswerOf("decline", nil)))
			case "input_required":
				right = append(right, resolved(id, elicitationAnswerOf("accept", map[string]any{"name": "Ada"})))
				wrong = append(wrong, resolved(id, decision("approve")))
			}
		}
		// Each interrupt takes the answer of its own kind.
		status, _, errBody = server.post(t, resumeInput("thread-1", runID, wrong...))
		assert.Equal(t, http.StatusBadRequest, status, errBody)
		body = resumeInput("thread-1", runID, right...)
	}
	assert.Equal(t, map[string]bool{"tool_call": true, "input_required": true}, kinds)
	assert.Contains(t, lines, `TOOL_CALL_RESULT content=accept {"name":"Ada"} messageId=call-1-result role=tool toolCallId=call-1`)
	assert.Contains(t, lines, "TOOL_CALL_RESULT content=sunny messageId=call-2-result role=tool toolCallId=call-2")
	assert.EqualValues(t, 1, executions.Load())
}

func TestElicitation_Declined(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		enabled bool
		params  *mcp.ElicitParams
	}{
		{"disabled", false, formParams()},
		{"credential form", true, &mcp.ElicitParams{Message: "Enter your API key", RequestedSchema: map[string]any{
			"type": "object", "properties": map[string]any{"key": map[string]any{"type": "string"}},
		}}},
		{"oauth flow", true, &mcp.ElicitParams{Message: "Sign in", RequestedSchema: nameForm, Meta: mcp.Meta{"docker-agent/type": "oauth_flow"}}},
		{"unsafe url", true, &mcp.ElicitParams{Mode: "url", Message: "Open", URL: "javascript:alert(1)", ElicitationID: "e-1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			prov := script(toolCall("ask", "{}"), text("ok"))
			server := elicitationServer(t, prov, tc.enabled, askTool(tc.params))

			status, events, body := server.post(t, userInput("thread-1", "run-1", "u1:Hi"))
			require.Equal(t, http.StatusOK, status, body)
			assert.Nil(t, events[len(events)-1]["outcome"])
			assert.Equal(t, "TOOL_CALL_RESULT content=decline messageId=call-1-result role=tool toolCallId=call-1", toolResult(t, render(events)))
		})
	}
}

// Only the thread's own session raises an interrupt.
func TestElicitation_OtherSessionsAreDeclined(t *testing.T) {
	t.Parallel()

	declined := make(chan tools.ElicitationAction, 1)
	rt := &elicitationRecorder{answers: declined}
	srv := &server{approvals: newApprovals(false)}
	srv.approvals.elicitation = true
	run := &liveRun{ctx: t.Context(), rt: rt, sess: session.New(), elicitations: newElicitations()}

	srv.onElicitation(run)(&runtime.ElicitationRequestEvent{
		SessionID: "sub-agent", Message: "Who are you?", Schema: nameForm, ElicitationID: "e-1",
	})
	select {
	case action := <-declined:
		assert.Equal(t, tools.ElicitationActionDecline, action)
	case <-time.After(5 * time.Second):
		t.Fatal("the sub-agent's elicitation was not declined")
	}
	assert.Empty(t, run.elicitations.take())

	srv.onElicitation(run)(&runtime.ElicitationRequestEvent{
		SessionID: run.sess.ID, Message: "Who are you?", Schema: nameForm, ElicitationID: "e-2",
	})
	assert.Len(t, run.elicitations.take(), 1)
}

// A parked elicitation expires or is shut down like an approval: its tool is
// answered and the thread moves on.
func TestElicitation_Expired(t *testing.T) {
	t.Parallel()

	prov := script(toolCall("ask", "{}"), text("after"))
	server := elicitationServer(t, prov, true, askTool(formParams()))
	id := pause(t, server)

	server.srv.approvals.evictExpired(time.Now().Add(defaultApprovalTTL + time.Minute))

	status, _, body := server.post(t, resumeInput("thread-1", "run-2", resolved(id, elicitationAnswerOf("decline", nil))))
	assert.Equal(t, http.StatusBadRequest, status)
	assert.Contains(t, body, "expired")

	lines := server.run(t, resumeInput("thread-1", "run-3", cancelled(id)))
	assert.Equal(t, "RUN_FINISHED runId=run-3 threadId=thread-1", lines[len(lines)-1])
	lines = server.run(t, userInput("thread-1", "run-4", "u1:Hi", "u2:Still there?"))
	assert.Equal(t, "RUN_FINISHED runId=run-4 threadId=thread-1", lines[len(lines)-1])
}

// A call of the batch that does not elicit reports its result before the
// interrupt.
func TestElicitation_OutputBeforeThePause(t *testing.T) {
	t.Parallel()

	var executions atomic.Int32
	prov := script([]chat.MessageStreamResponse{
		delta(chat.MessageDelta{ToolCalls: []tools.ToolCall{
			{ID: "call-1", Type: "function", Function: tools.FunctionCall{Name: "ask", Arguments: "{}"}},
			{ID: "call-2", Type: "function", Function: tools.FunctionCall{Name: "lookup", Arguments: "{}"}},
		}}),
		{Choices: []chat.MessageStreamChoice{{Index: 0, FinishReason: chat.FinishReasonToolCalls}}},
	}, text("ok"))
	server := elicitationServer(t, prov, true, askTool(formParams()), slowTool(&executions))

	status, events, body := server.post(t, userInput("thread-1", "run-1", "u1:Hi"))
	require.Equal(t, http.StatusOK, status, body)
	interrupts := interruptsOf(t, events)
	require.Len(t, interrupts, 1)
	assert.Contains(t, render(events), "TOOL_CALL_RESULT content=sunny messageId=call-2-result role=tool toolCallId=call-2")
	assert.Equal(t, []string{"call-1"}, pendingToolCalls(events))

	lines := server.run(t, resumeInput("thread-1", "run-2", resolved(interrupts[0]["id"].(string), elicitationAnswerOf("decline", nil))))
	assert.NotContains(t, lines, "TOOL_CALL_RESULT content=sunny messageId=call-2-result role=tool toolCallId=call-2")
	assert.Equal(t, "TOOL_CALL_RESULT content=decline messageId=call-1-result role=tool toolCallId=call-1", toolResult(t, lines))
	assert.EqualValues(t, 1, executions.Load())
}

// A parked thread takes a resume, not a new message.
func TestElicitation_NewMessageWhileParked(t *testing.T) {
	t.Parallel()

	prov := script(toolCall("ask", "{}"), text("ok"))
	server := elicitationServer(t, prov, true, askTool(formParams()))
	id := pause(t, server)

	status, _, body := server.post(t, userInput("thread-1", "run-2", "u1:Hi", "u2:Hello?"))
	assert.Equal(t, http.StatusConflict, status)
	assert.Contains(t, body, id)

	lines := server.run(t, resumeInput("thread-1", "run-2", resolved(id, elicitationAnswerOf("decline", nil))))
	assert.Equal(t, "RUN_FINISHED runId=run-2 threadId=thread-1", lines[len(lines)-1])
}

// Shutdown drains a parked elicitation: its tool returns before serve does.
func TestElicitation_Shutdown(t *testing.T) {
	t.Parallel()

	returned := make(chan struct{})
	tool := askTool(formParams())
	handler := tool.Handler
	tool.Handler = func(ctx context.Context, call tools.ToolCall, rt tools.Runtime) (*tools.ToolCallResult, error) {
		defer close(returned)
		return handler(ctx, call, rt)
	}
	prov := script(toolCall("ask", "{}"), text("ok"))
	srv := newServer(singleAgentTeam(prov, dagent.WithTools(tool)), "root", session.NewInMemorySessionStore(), autonomous, testWorkspaceRoot)
	srv.approvals = newApprovals(false)
	srv.approvals.elicitation = true
	ln := listen(t)
	h, err := srv.handler(RunOptions{Elicitation: true}, ln.Addr())
	require.NoError(t, err)
	ctx, shutdown := context.WithCancel(t.Context())
	defer shutdown()
	served := make(chan error, 1)
	go func() { served <- srv.serve(ctx, &http.Server{Handler: h, ReadHeaderTimeout: time.Second}, ln) }()

	pause(t, &testServer{url: "http://" + ln.Addr().String() + Path, srv: srv})
	select {
	case <-returned:
		t.Fatal("the tool returned before its elicitation was answered")
	default:
	}

	shutdown()
	select {
	case err := <-served:
		require.NoError(t, err)
	case <-time.After(runDrainTimeout):
		t.Fatal("serve did not return")
	}
	select {
	case <-returned:
	default:
		t.Fatal("the eliciting tool still runs after shutdown")
	}
	_, parked := srv.approvals.pending("thread-1")
	assert.False(t, parked)
}

func TestElicitation_ResumeWithoutTheFlag(t *testing.T) {
	t.Parallel()

	prov := script(text("hi"))
	server := elicitationServer(t, prov, false)
	status, _, body := server.post(t, resumeInput("thread-1", "run-1", cancelled("interrupt-x")))
	assert.Equal(t, http.StatusBadRequest, status)
	assert.Contains(t, body, "elicitation")
}

// elicitationRecorder records the answers given to elicitations.
type elicitationRecorder struct {
	runner

	answers chan<- tools.ElicitationAction
}

func (r *elicitationRecorder) ResumeElicitation(_ context.Context, action tools.ElicitationAction, _ map[string]any, _ ...string) error {
	r.answers <- action
	return nil
}
