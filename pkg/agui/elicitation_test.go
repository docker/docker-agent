package agui

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/labstack/echo/v4"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	dagent "github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/hooks"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/team"
	"github.com/docker/docker-agent/pkg/tools"
	agenttool "github.com/docker/docker-agent/pkg/tools/builtin/agent"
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

// resolveSchema compiles a responseSchema as a client would.
func resolveSchema(t *testing.T, raw any) *jsonschema.Resolved {
	t.Helper()

	data, err := json.Marshal(raw)
	require.NoError(t, err)
	var schema jsonschema.Schema
	require.NoError(t, json.Unmarshal(data, &schema))
	resolved, err := schema.Resolve(nil)
	require.NoError(t, err)
	return resolved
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
	status, events, body := server.post(t, userInput("thread-1", "run-1", "u1:Hi"))
	require.Equal(t, http.StatusOK, status, body)
	interrupt := interruptOf(t, events)
	id := interrupt["id"].(string)
	advertised := resolveSchema(t, interrupt["responseSchema"])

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
		// What the server refuses, the advertised schema refuses too.
		require.Error(t, advertised.Validate(payload), name)
		status, _, body := server.post(t, resumeInput("thread-1", "run-2", resolved(id, payload)))
		assert.Equal(t, http.StatusBadRequest, status, "%s: %s", name, body)
	}
	assert.Equal(t, 1, prov.callCount())

	valid := elicitationAnswerOf("accept", map[string]any{"name": "Ada"})
	require.NoError(t, advertised.Validate(valid))
	lines := server.run(t, resumeInput("thread-1", "run-2", resolved(id, valid)))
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

// abortingAskTool elicits like askTool, but the request of a call in abort
// stops waiting once abort tells it to.
func abortingAskTool(abort func(call tools.ToolCall) <-chan struct{}) tools.Tool {
	tool := askTool(formParams())
	handler := tool.Handler
	tool.Handler = func(ctx context.Context, call tools.ToolCall, rt tools.Runtime) (*tools.ToolCallResult, error) {
		if stop := abort(call); stop != nil {
			var cancel context.CancelFunc
			ctx, cancel = context.WithCancel(ctx)
			defer cancel()
			go func() {
				select {
				case <-stop:
					cancel()
				case <-ctx.Done():
				}
			}()
		}
		return handler(ctx, call, rt)
	}
	return tool
}

// A request whose tool stops waiting before the run parks raises no
// interrupt: the run parks on the requests still pending only.
func TestElicitation_RetiredBeforeThePause(t *testing.T) {
	t.Parallel()

	firstDone := make(chan struct{})
	tool := abortingAskTool(func(call tools.ToolCall) <-chan struct{} {
		if call.ID != "call-1" {
			return nil
		}
		abort := make(chan struct{})
		time.AfterFunc(50*time.Millisecond, func() { close(abort) })
		return abort
	})
	handler := tool.Handler
	tool.Handler = func(ctx context.Context, call tools.ToolCall, rt tools.Runtime) (*tools.ToolCallResult, error) {
		if call.ID == "call-1" {
			defer close(firstDone)
		} else {
			// Running without asking holds the interrupt until call-1 is retired.
			<-firstDone
		}
		return handler(ctx, call, rt)
	}
	prov := script(toolCalls("ask", "call-1", "call-2"), text("ok"))
	server := elicitationServer(t, prov, true, tool)

	start := time.Now()
	status, events, body := server.post(t, userInput("thread-1", "run-1", "u1:Hi"))
	require.Equal(t, http.StatusOK, status, body)
	assert.Less(t, time.Since(start), defaultInterruptHold, "a retired request must not hold the interrupt")
	interrupts := interruptsOf(t, events)
	require.Len(t, interrupts, 1, "only call-2 still waits for an answer")
	assert.Contains(t, toolResult(t, render(events)), "toolCallId=call-1")

	lines := server.run(t, resumeInput("thread-1", "run-2", resolved(interrupts[0]["id"].(string), elicitationAnswerOf("decline", nil))))
	assert.Contains(t, lines, "TOOL_CALL_RESULT content=decline messageId=call-2-result role=tool toolCallId=call-2")
	assert.Equal(t, "RUN_FINISHED runId=run-2 threadId=thread-1", lines[len(lines)-1])
}

// An answer to a request whose tool stopped waiting while the run was parked
// is refused, not lost: the client cancels it and the resumed run streams the
// tool's own result.
func TestElicitation_RetiredWhileParked(t *testing.T) {
	t.Parallel()

	abort := make(chan struct{})
	returned := make(chan struct{})
	tool := abortingAskTool(func(tools.ToolCall) <-chan struct{} { return abort })
	handler := tool.Handler
	tool.Handler = func(ctx context.Context, call tools.ToolCall, rt tools.Runtime) (*tools.ToolCallResult, error) {
		// The runtime retires the request before the tool returns.
		defer close(returned)
		return handler(ctx, call, rt)
	}
	prov := script(toolCall("ask", "{}"), text("ok"))
	server := elicitationServer(t, prov, true, tool)

	status, events, body := server.post(t, userInput("thread-1", "run-1", "u1:Hi"))
	require.Equal(t, http.StatusOK, status, body)
	id := interruptOf(t, events)["id"].(string)

	close(abort)
	select {
	case <-returned:
	case <-time.After(5 * time.Second):
		t.Fatal("the tool did not stop waiting")
	}
	// The client still sees the run paused: it must not go on unseen.
	assert.Never(t, func() bool { return prov.callCount() > 1 }, 500*time.Millisecond, 10*time.Millisecond, "the parked run called the model")

	status, _, body = server.post(t, resumeInput("thread-1", "run-2", resolved(id, elicitationAnswerOf("accept", map[string]any{"name": "Ada"}))))
	assert.Equal(t, http.StatusBadRequest, status)
	assert.Contains(t, body, "its tool stopped waiting")
	assert.Equal(t, 1, prov.callCount())

	lines := server.run(t, resumeInput("thread-1", "run-2", cancelled(id)))
	assert.Contains(t, toolResult(t, lines), "context canceled")
	assert.Contains(t, lines, "TEXT_MESSAGE_CONTENT delta=ok messageId=m1")
	assert.Equal(t, "RUN_FINISHED runId=run-2 threadId=thread-1", lines[len(lines)-1])
	assert.Equal(t, 2, prov.callCount())
}

// A run held after its tool stopped waiting still expires: it drains without
// calling the model, and abandoning the interrupt reports the tool's result.
func TestElicitation_RetiredWhileParkedThenExpired(t *testing.T) {
	t.Parallel()

	abort := make(chan struct{})
	returned := make(chan struct{})
	tool := abortingAskTool(func(tools.ToolCall) <-chan struct{} { return abort })
	handler := tool.Handler
	tool.Handler = func(ctx context.Context, call tools.ToolCall, rt tools.Runtime) (*tools.ToolCallResult, error) {
		defer close(returned)
		return handler(ctx, call, rt)
	}
	prov := script(toolCall("ask", "{}"), text("ok"))
	server := elicitationServer(t, prov, true, tool)
	id := pause(t, server)
	close(abort)
	waitClosed(t, returned, "the tool did not stop waiting")
	// The runtime has the tool's result: it is held before the model call.
	require.Eventually(t, func() bool {
		sess, err := server.store.GetSession(t.Context(), sessionIDFor("thread-1"))
		return err == nil && slices.ContainsFunc(sess.GetAllMessages(), func(m session.Message) bool {
			return m.Message.ToolCallID == "call-1"
		})
	}, 5*time.Second, 10*time.Millisecond)

	evicted := make(chan struct{})
	go func() {
		defer close(evicted)
		server.srv.approvals.evictExpired(time.Now().Add(defaultApprovalTTL + time.Minute))
	}()
	waitClosed(t, evicted, "the held run does not drain on expiry")
	assert.Equal(t, 1, prov.callCount())

	lines := server.run(t, resumeInput("thread-1", "run-2", cancelled(id)))
	assert.Contains(t, toolResult(t, lines), "context canceled")
	assert.Equal(t, "RUN_FINISHED runId=run-2 threadId=thread-1", lines[len(lines)-1])
}

// backgroundRootProvider starts the worker in the background, waits for it
// and stops.
type backgroundRootProvider struct{ scriptedProvider }

func (p *backgroundRootProvider) CreateChatCompletionStream(_ context.Context, messages []chat.Message, _ []tools.Tool) (chat.MessageStream, error) {
	call := func(id, name, args string) chat.MessageStream {
		return &mockStream{responses: []chat.MessageStreamResponse{
			delta(chat.MessageDelta{ToolCalls: []tools.ToolCall{{ID: id, Type: "function", Function: tools.FunctionCall{Name: name, Arguments: args}}}}),
			{Choices: []chat.MessageStreamChoice{{Index: 0, FinishReason: chat.FinishReasonToolCalls}}},
		}}
	}
	last := messages[len(messages)-1]
	if last.Role != chat.MessageRoleTool {
		return call("call-run", "run_background_agent", `{"agent":"worker","task":"ask the user"}`), nil
	}
	if taskID, ok := strings.CutPrefix(last.Content, "Background agent task started with ID: "); ok {
		taskID, _, _ = strings.Cut(taskID, "\n")
		return call("call-wait", "wait_background_agents", `{"task_ids":["`+taskID+`"]}`), nil
	}
	return &mockStream{responses: text("done")}, nil
}

// A background agent's request never reaches the client, and the model learns
// why: the runtime declines it with a note, as before elicitation support.
func TestElicitation_BackgroundAgentDeclinedWithNote(t *testing.T) {
	t.Parallel()

	worker := dagent.New("worker", "Worker agent", dagent.WithModel(script(toolCall("ask", "{}"), text("worker done"))), dagent.WithTools(askTool(formParams())))
	root := dagent.New("root", "Root agent", dagent.WithModel(&backgroundRootProvider{}), dagent.WithSubAgents(worker), dagent.WithToolSets(agenttool.New()))
	server := startServer(t, team.New(team.WithAgents(root, worker)), session.NewInMemorySessionStore(), RunOptions{Elicitation: true})

	status, events, body := server.post(t, userInput("thread-1", "run-1", "u1:Hi"))
	require.Equal(t, http.StatusOK, status, body)
	assert.Nil(t, events[len(events)-1]["outcome"], "a background agent's request must not raise an interrupt")
	var waited string
	for _, line := range render(events) {
		if strings.HasPrefix(line, "TOOL_CALL_RESULT") && strings.Contains(line, "toolCallId=call-wait") {
			waited = line
		}
	}
	assert.Contains(t, waited, "worker done")
	assert.Contains(t, waited, "while running as a background task", "the model must learn why the tool got no answer")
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

// lateAnswers runs before just before the n-th elicitation answer reaches the
// runtime: a tool that stops waiting after the resume was checked.
type lateAnswers struct {
	runner

	n      int32
	calls  atomic.Int32
	before func()
}

func (r *lateAnswers) ResumeElicitation(ctx context.Context, action tools.ElicitationAction, content map[string]any, ids ...string) error {
	if r.calls.Add(1) == r.n {
		r.before()
	}
	return r.runner.ResumeElicitation(ctx, action, content, ids...)
}

// answerLate makes the run parked on thread-1 answer its elicitations late.
func answerLate(t *testing.T, srv *server, n int32, before func()) {
	t.Helper()

	srv.approvals.mu.Lock()
	defer srv.approvals.mu.Unlock()
	run, parked := srv.approvals.runs["thread-1"]
	require.True(t, parked)
	run.rt = &lateAnswers{runner: run.rt, n: n, before: before}
}

func waitClosed(t *testing.T, done <-chan struct{}, what string) {
	t.Helper()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal(what)
	}
}

// A tool that stops waiting between the check of a resume and its answer
// rejects the resume as a whole: nothing was delivered, the run stays
// parked, and cancelling the interrupt then resumes it.
func TestElicitation_RetiredWhileResuming(t *testing.T) {
	t.Parallel()

	abort := make(chan struct{})
	returned := make(chan struct{})
	tool := abortingAskTool(func(tools.ToolCall) <-chan struct{} { return abort })
	handler := tool.Handler
	tool.Handler = func(ctx context.Context, call tools.ToolCall, rt tools.Runtime) (*tools.ToolCallResult, error) {
		defer close(returned)
		return handler(ctx, call, rt)
	}
	prov := script(toolCall("ask", "{}"), text("ok"))
	server := elicitationServer(t, prov, true, tool)

	status, events, body := server.post(t, userInput("thread-1", "run-1", "u1:Hi"))
	require.Equal(t, http.StatusOK, status, body)
	id := interruptOf(t, events)["id"].(string)
	answerLate(t, server.srv, 1, func() {
		close(abort)
		waitClosed(t, returned, "the tool did not stop waiting")
	})

	status, _, body = server.post(t, resumeInput("thread-1", "run-2", resolved(id, elicitationAnswerOf("accept", map[string]any{"name": "Ada"}))))
	assert.Equal(t, http.StatusBadRequest, status)
	assert.Contains(t, body, "its tool stopped waiting")
	run, parked := server.srv.approvals.pending("thread-1")
	require.True(t, parked)
	assert.Equal(t, []string{id}, run.interruptIDs())

	status, events, body = server.post(t, resumeInput("thread-1", "run-2", cancelled(id)))
	require.Equal(t, http.StatusOK, status, body)
	lines := render(events)
	assert.Contains(t, toolResult(t, lines), "context canceled")
	assert.Equal(t, "RUN_FINISHED runId=run-2 threadId=thread-1", lines[len(lines)-1])
	assert.Empty(t, warningsOf(events))
}

// Once an answer was delivered, a later one whose tool stopped waiting
// cannot reject the resume: the run goes on and the client is warned.
func TestElicitation_RetiredAfterAnotherAnswer(t *testing.T) {
	t.Parallel()

	abort := make(chan struct{})
	var returned sync.WaitGroup
	returned.Add(2)
	tool := abortingAskTool(func(tools.ToolCall) <-chan struct{} { return abort })
	handler := tool.Handler
	tool.Handler = func(ctx context.Context, call tools.ToolCall, rt tools.Runtime) (*tools.ToolCallResult, error) {
		defer returned.Done()
		return handler(ctx, call, rt)
	}
	prov := script(toolCalls("ask", "call-1", "call-2"), text("ok"))
	server := elicitationServer(t, prov, true, tool)

	status, events, body := server.post(t, userInput("thread-1", "run-1", "u1:Hi"))
	require.Equal(t, http.StatusOK, status, body)
	interrupts := interruptsOf(t, events)
	require.Len(t, interrupts, 2)
	first, second := interrupts[0]["id"].(string), interrupts[1]["id"].(string)
	answerLate(t, server.srv, 2, func() {
		// The first answer already won: only the second tool stops waiting.
		close(abort)
		both := make(chan struct{})
		go func() {
			returned.Wait()
			close(both)
		}()
		waitClosed(t, both, "the tools did not return")
	})

	status, events, body = server.post(t, resumeInput("thread-1", "run-2",
		resolved(first, elicitationAnswerOf("accept", map[string]any{"name": "Ada"})),
		resolved(second, elicitationAnswerOf("accept", map[string]any{"name": "Bob"}))))
	require.Equal(t, http.StatusOK, status, body)
	lines := render(events)
	var results []string
	for _, line := range lines {
		if strings.HasPrefix(line, "TOOL_CALL_RESULT") {
			results = append(results, line)
		}
	}
	require.Len(t, results, 2)
	joined := strings.Join(results, "\n")
	assert.Contains(t, joined, `accept {"name":"Ada"}`)
	assert.Contains(t, joined, "context canceled")
	assert.NotContains(t, joined, "Bob")
	warnings := warningsOf(events)
	require.Len(t, warnings, 1)
	assert.Contains(t, warnings[0], second)
	assert.Contains(t, warnings[0], "the answer was dropped")
	assert.Equal(t, "RUN_FINISHED runId=run-2 threadId=thread-1", lines[len(lines)-1])
}

// warningsOf returns the messages of the warnings in events.
func warningsOf(events []wireEvent) []string {
	var out []string
	for _, event := range events {
		if event.kind() != "CUSTOM" || event["name"] != customEventPrefix+"warning" {
			continue
		}
		if value, ok := event["value"].(map[string]any); ok {
			out = append(out, fmt.Sprint(value["message"]))
		}
	}
	return out
}

// A retried resume, e.g. after its grant failed to store, does not answer
// again an elicitation it already answered, and its closure does not make it
// look unanswerable.
func TestElicitation_AnswerDeliveredOnce(t *testing.T) {
	t.Parallel()

	answers := make(chan tools.ElicitationAction, 4)
	run := &liveRun{ctx: t.Context(), rt: &elicitationRecorder{answers: answers}, sess: session.New(), elicitations: newElicitations()}
	e := newPendingElicitation(&runtime.ElicitationRequestEvent{SessionID: run.sess.ID, Message: "Who are you?", Schema: nameForm, ElicitationID: "e-1"})
	require.NotNil(t, e)
	require.True(t, run.elicitations.add(e))
	parked := &parkedRun{liveRun: run, elicitations: []*pendingElicitation{e}}
	entries := []resumeEntry{{interruptID: e.interruptID, elicitation: &elicitationAnswer{action: "decline"}}}

	lost, delivered := parked.answerElicitations(entries)
	assert.Empty(t, lost)
	assert.True(t, delivered)
	run.elicitations.retire("e-1")
	assert.False(t, run.elicitations.isRetired(e))

	require.NoError(t, checkResume(parked, entries))
	lost, delivered = parked.answerElicitations(entries)
	assert.Empty(t, lost)
	assert.False(t, delivered)
	assert.Len(t, answers, 1)
}

// The first answer refused stops the resume before any other is delivered:
// the client can still cancel that interrupt and answer the others.
func TestElicitation_RetiredBeforeTheOtherAnswers(t *testing.T) {
	t.Parallel()

	aborts := map[string]chan struct{}{"call-1": make(chan struct{}), "call-2": make(chan struct{})}
	returned := map[string]chan struct{}{"call-1": make(chan struct{}), "call-2": make(chan struct{})}
	tool := askTool(formParams())
	tool.Handler = func(ctx context.Context, call tools.ToolCall, rt tools.Runtime) (*tools.ToolCallResult, error) {
		defer close(returned[call.ID])
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		go func() {
			select {
			case <-aborts[call.ID]:
				cancel()
			case <-ctx.Done():
			}
		}()
		return askTool(&mcp.ElicitParams{Message: "Who is " + call.ID + "?", RequestedSchema: nameForm}).Handler(ctx, call, rt)
	}
	prov := script(toolCalls("ask", "call-1", "call-2"), text("ok"))
	server := elicitationServer(t, prov, true, tool)

	status, events, body := server.post(t, userInput("thread-1", "run-1", "u1:Hi"))
	require.Equal(t, http.StatusOK, status, body)
	ids := map[string]string{}
	for _, interrupt := range interruptsOf(t, events) {
		ids[interrupt["message"].(string)] = interrupt["id"].(string)
	}
	late, other := ids["Who is call-1?"], ids["Who is call-2?"]
	require.NotEmpty(t, late)
	require.NotEmpty(t, other)
	answerLate(t, server.srv, 1, func() {
		close(aborts["call-1"])
		waitClosed(t, returned["call-1"], "the tool did not stop waiting")
	})

	status, _, body = server.post(t, resumeInput("thread-1", "run-2",
		resolved(late, elicitationAnswerOf("accept", map[string]any{"name": "Ada"})),
		resolved(other, elicitationAnswerOf("accept", map[string]any{"name": "Bob"}))))
	assert.Equal(t, http.StatusBadRequest, status)
	assert.Contains(t, body, late)
	run, parked := server.srv.approvals.pending("thread-1")
	require.True(t, parked)
	assert.ElementsMatch(t, []string{late, other}, run.interruptIDs())
	select {
	case <-returned["call-2"]:
		t.Fatal("the other tool got an answer from the rejected resume")
	default:
	}

	status, events, body = server.post(t, resumeInput("thread-1", "run-2",
		cancelled(late),
		resolved(other, elicitationAnswerOf("accept", map[string]any{"name": "Bob"}))))
	require.Equal(t, http.StatusOK, status, body)
	lines := render(events)
	assert.Contains(t, lines, `TOOL_CALL_RESULT content=accept {"name":"Bob"} messageId=call-2-result role=tool toolCallId=call-2`)
	assert.Contains(t, strings.Join(lines, "\n"), "context canceled")
	assert.Empty(t, warningsOf(events))
	assert.Equal(t, "RUN_FINISHED runId=run-2 threadId=thread-1", lines[len(lines)-1])
}

// sinkFirstRunner delivers its elicitation through the sink before its stream
// reports anything: the stream lags behind the sink.
type sinkFirstRunner struct {
	openRunner

	request *runtime.ElicitationRequestEvent
}

func (r *sinkFirstRunner) RunStream(ctx context.Context, sess *session.Session) <-chan runtime.Event {
	r.sink(r.request)
	return r.openRunner.RunStream(ctx, sess)
}

// An elicitation the sink queued before a confirmation joins its interrupt
// round, whichever the stream loop reads first.
func TestStream_QueuedElicitationJoinsTheApprovalRound(t *testing.T) {
	t.Parallel()

	lookup := tools.ToolCall{ID: "call-2", Type: "function", Function: tools.FunctionCall{Name: "lookup", Arguments: "{}"}}
	// The loop picks the confirmation before the queue half of the time.
	for i := range 40 {
		rt := &sinkFirstRunner{
			openRunner: openRunner{stubRunner{events: []runtime.Event{
				runtime.ToolCallConfirmation(lookup, tools.Tool{Name: "lookup"}, "root", nil),
			}}},
			request: &runtime.ElicitationRequestEvent{Message: "Who are you?", Schema: nameForm, ElicitationID: "elicitation-1", SessionID: "thread-1"},
		}
		rec := httptest.NewRecorder()
		c := echo.New().NewContext(httptest.NewRequestWithContext(t.Context(), http.MethodPost, Path, http.NoBody), rec)

		srv := newServer(nil, "root", nil, autonomous, testWorkspaceRoot)
		srv.approvals = newApprovals(true)
		srv.approvals.elicitation = true
		srv.approvals.hold = 20 * time.Millisecond
		sess := session.New(session.WithID("thread-1"))
		run := srv.startRun(t.Context(), rt, sess, func() {})
		t.Cleanup(run.cancel)

		done := make(chan struct{})
		go func() {
			defer close(done)
			srv.stream(c, run, newTranslator(sess.ID, "thread-1", "run-1"), &runInput{threadID: "thread-1", runID: "run-1"})
		}()
		waitClosed(t, done, "the stream does not park")

		events, err := readEvents(rec.Body, nil)
		require.NoError(t, err)
		var reasons []string
		for _, interrupt := range interruptsOf(t, events) {
			reasons = append(reasons, interrupt["reason"].(string))
		}
		require.ElementsMatch(t, []string{"tool_call", "input_required"}, reasons, "attempt %d", i)
	}
}

// A parked run holds the model calls of its own session only, until it is
// resumed or canceled: background agents go on.
func TestPauseGate_HoldsOnlyTheRunSession(t *testing.T) {
	t.Parallel()

	gate := &pauseGate{sessionID: "thread-session"}
	held := func(ctx context.Context, sessionID string) <-chan struct{} {
		done := make(chan struct{})
		go func() {
			defer close(done)
			_, _ = gate.hold(ctx, &hooks.Input{SessionID: sessionID}, nil)
		}()
		return done
	}

	waitClosed(t, held(t.Context(), "thread-session"), "a streaming run is held")

	gate.pause()
	waitClosed(t, held(t.Context(), "background-session"), "another session is held")
	own := held(t.Context(), "thread-session")
	ctx, cancel := context.WithCancel(t.Context())
	canceled := held(ctx, "thread-session")
	select {
	case <-own:
		t.Fatal("the parked run's session is not held")
	case <-time.After(50 * time.Millisecond):
	}
	cancel()
	waitClosed(t, canceled, "a canceled run stays held")
	gate.resume()
	waitClosed(t, own, "a resumed run stays held")
}
