package agui

import (
	"encoding/json"
	"testing"

	"github.com/ag-ui-protocol/ag-ui/sdks/community/go/pkg/core/events"
	"github.com/ag-ui-protocol/ag-ui/sdks/community/go/pkg/core/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/tools"
)

// validateSequence checks out with the SDK, which knows RUN_STARTED by its
// Go type.
func validateSequence(t *testing.T, out []events.Event) {
	t.Helper()

	sdk := make([]events.Event, len(out))
	for i, ev := range out {
		sdk[i] = ev
		if started, ok := ev.(*runStartedEvent); ok {
			sdk[i] = started.RunStartedEvent
		}
	}
	require.NoError(t, events.ValidateSequence(sdk))
}

// translateAll renders the AG-UI events produced for a run's runtime events.
func translateAll(t *testing.T, tr *translator, in ...runtime.Event) []string {
	t.Helper()

	var out []events.Event
	for _, event := range in {
		out = append(out, tr.translate(event)...)
	}
	validateSequence(t, out)

	wire := make([]wireEvent, 0, len(out))
	for _, event := range out {
		data, err := event.ToJSON()
		require.NoError(t, err)
		var decoded wireEvent
		require.NoError(t, json.Unmarshal(data, &decoded))
		wire = append(wire, decoded)
	}
	return render(wire)
}

func partial(id, name, args string) runtime.Event {
	return runtime.PartialToolCall(tools.ToolCall{ID: id, Function: tools.FunctionCall{Name: name, Arguments: args}}, tools.Tool{}, "root")
}

func TestTranslator_MessageBoundariesFollowMessageID(t *testing.T) {
	t.Parallel()

	got := translateAll(t, newTranslator("session", "thread", "run"),
		runtime.StreamStarted("session", "root"),
		runtime.AgentChoice("root", "session", "a", "msg-1"),
		runtime.AgentChoice("root", "session", "", "msg-1"),
		runtime.AgentChoice("root", "session", "b", "msg-2"),
		// Text of the same message after a tool call needs a new wire message.
		partial("call-1", "lookup", ""),
		runtime.AgentChoice("root", "session", "c", "msg-2"),
		runtime.StreamStopped("session", "root", runtime.TurnEndReasonNormal),
		runtime.AgentChoice("root", "session", "late", "msg-3"),
	)

	assert.Equal(t, []string{
		"RUN_STARTED runId=run threadId=thread",
		"TEXT_MESSAGE_START messageId=m1 role=assistant",
		"TEXT_MESSAGE_CONTENT delta=a messageId=m1",
		"TEXT_MESSAGE_END messageId=m1",
		"TEXT_MESSAGE_START messageId=m2 role=assistant",
		"TEXT_MESSAGE_CONTENT delta=b messageId=m2",
		"TEXT_MESSAGE_END messageId=m2",
		"TOOL_CALL_START toolCallId=call-1 toolCallName=lookup",
		"TEXT_MESSAGE_START messageId=m3 role=assistant",
		"TEXT_MESSAGE_CONTENT delta=c messageId=m3",
		"TEXT_MESSAGE_END messageId=m3",
		"TOOL_CALL_END toolCallId=call-1",
		"TOOL_CALL_RESULT content=(no result) messageId=call-1-result role=tool toolCallId=call-1",
		"RUN_FINISHED runId=run threadId=thread",
	}, got)
}

func TestTranslator_ToolCallVariants(t *testing.T) {
	t.Parallel()

	got := translateAll(t, newTranslator("session", "thread", "run"),
		// A provider that does not stream tool calls.
		runtime.ToolCall(tools.ToolCall{ID: "whole", Function: tools.FunctionCall{Name: "lookup", Arguments: `{"a":1}`}}, tools.Tool{}, "root"),
		runtime.ToolCallResponse("whole", tools.Tool{}, nil, "", "root"),
		// A streamed call the model then retracts.
		partial("retracted", "lookup", "{"),
		runtime.ToolCallsRetracted([]string{"retracted", "unknown"}, "root"),
		// The runtime drops a retracted call: its ID now names a new call.
		partial("retracted", "lookup", "{}"),
		runtime.ToolCallResponse("retracted", tools.Tool{Name: "lookup"}, nil, "done", "root"),
		// A result without any announced call.
		runtime.ToolCallResponse("orphan", tools.Tool{Name: "lookup"}, nil, "ok", "root"),
		runtime.StreamStopped("session", "root", runtime.TurnEndReasonNormal),
	)

	assert.Equal(t, []string{
		"RUN_STARTED runId=run threadId=thread",
		"TOOL_CALL_START toolCallId=whole toolCallName=lookup",
		`TOOL_CALL_ARGS delta={"a":1} toolCallId=whole`,
		"TOOL_CALL_END toolCallId=whole",
		"TOOL_CALL_RESULT content=(no output) messageId=whole-result role=tool toolCallId=whole",
		"TOOL_CALL_START toolCallId=retracted toolCallName=lookup",
		"TOOL_CALL_ARGS delta={ toolCallId=retracted",
		"TOOL_CALL_END toolCallId=retracted",
		"TOOL_CALL_RESULT content=(retracted: the call was not executed) messageId=retracted-result role=tool toolCallId=retracted",
		"TOOL_CALL_START toolCallId=retracted-2 toolCallName=lookup",
		"TOOL_CALL_ARGS delta={} toolCallId=retracted-2",
		"TOOL_CALL_END toolCallId=retracted-2",
		"TOOL_CALL_RESULT content=done messageId=retracted-2-result role=tool toolCallId=retracted-2",
		"TOOL_CALL_START toolCallId=orphan toolCallName=lookup",
		"TOOL_CALL_END toolCallId=orphan",
		"TOOL_CALL_RESULT content=ok messageId=orphan-result role=tool toolCallId=orphan",
		"RUN_FINISHED runId=run threadId=thread",
	}, got)
}

// Agents number their calls independently: a sub-agent can reuse the ID of
// the parent call that is still waiting for it.
func TestTranslator_SubAgentReusesAnOpenCallID(t *testing.T) {
	t.Parallel()

	got := translateAll(t, newTranslator("session", "thread", "run"),
		runtime.ToolCall(tools.ToolCall{ID: "call_0", Function: tools.FunctionCall{Name: "transfer_task"}}, tools.Tool{}, "root"),
		runtime.ToolCall(tools.ToolCall{ID: "call_0", Function: tools.FunctionCall{Name: "lookup"}}, tools.Tool{}, "helper"),
		runtime.ToolCallResponse("call_0", tools.Tool{Name: "lookup"}, nil, "sunny", "helper"),
		runtime.ToolCallResponse("call_0", tools.Tool{Name: "transfer_task"}, nil, "done", "root"),
		runtime.StreamStopped("session", "root", runtime.TurnEndReasonNormal),
	)

	assert.Equal(t, []string{
		"RUN_STARTED runId=run threadId=thread",
		"TOOL_CALL_START toolCallId=call_0 toolCallName=transfer_task",
		"TOOL_CALL_END toolCallId=call_0",
		"TOOL_CALL_START toolCallId=call_0-2 toolCallName=lookup",
		"TOOL_CALL_END toolCallId=call_0-2",
		"TOOL_CALL_RESULT content=sunny messageId=call_0-2-result role=tool toolCallId=call_0-2",
		"TOOL_CALL_RESULT content=done messageId=call_0-result role=tool toolCallId=call_0",
		"RUN_FINISHED runId=run threadId=thread",
	}, got)
}

// A client reports every call without a result as pending when a run succeeds.
func TestTranslator_FinishedRunLeavesNoPendingToolCall(t *testing.T) {
	t.Parallel()

	got := translateAll(t, newTranslator("session", "thread", "run"),
		partial("open", "lookup", "{}"),
		runtime.ToolCall(tools.ToolCall{ID: "dispatched", Function: tools.FunctionCall{Name: "lookup"}}, tools.Tool{}, "root"),
		partial("retracted", "lookup", "{}"),
		runtime.ToolCallsRetracted([]string{"retracted"}, "root"),
		runtime.StreamStopped("session", "root", runtime.TurnEndReasonNormal),
	)

	assert.Equal(t, []string{
		"RUN_STARTED runId=run threadId=thread",
		"TOOL_CALL_START toolCallId=open toolCallName=lookup",
		"TOOL_CALL_ARGS delta={} toolCallId=open",
		"TOOL_CALL_START toolCallId=dispatched toolCallName=lookup",
		"TOOL_CALL_END toolCallId=dispatched",
		"TOOL_CALL_START toolCallId=retracted toolCallName=lookup",
		"TOOL_CALL_ARGS delta={} toolCallId=retracted",
		"TOOL_CALL_END toolCallId=retracted",
		"TOOL_CALL_RESULT content=(retracted: the call was not executed) messageId=retracted-result role=tool toolCallId=retracted",
		"TOOL_CALL_END toolCallId=open",
		"TOOL_CALL_RESULT content=(no result) messageId=open-result role=tool toolCallId=open",
		"TOOL_CALL_RESULT content=(no result) messageId=dispatched-result role=tool toolCallId=dispatched",
		"RUN_FINISHED runId=run threadId=thread",
	}, got)
}

func TestTranslator_SubSessionEventsDoNotEndTheRun(t *testing.T) {
	t.Parallel()

	got := translateAll(t, newTranslator("session", "thread", "run"),
		runtime.StreamStarted("session", "root"),
		runtime.AgentSwitching(true, "root", "child"),
		runtime.AgentSwitching(true, "root", "child"),
		runtime.StreamStarted("sub", "child"),
		runtime.AgentChoiceReasoning("child", "sub", "thinking", "msg-1"),
		runtime.AgentChoiceReasoningReset("child", "sub", "msg-1"),
		runtime.ErrorForSession("sub", "child failed"),
		runtime.StreamStopped("sub", "child", runtime.TurnEndReasonError),
		// The run ends with the step still open.
		runtime.StreamStopped("session", "root", runtime.TurnEndReasonNormal),
		runtime.AgentSwitching(false, "child", "root"),
	)

	assert.Equal(t, []string{
		"RUN_STARTED runId=run threadId=thread",
		"STEP_STARTED stepName=child",
		"REASONING_START messageId=m1-reasoning",
		"REASONING_MESSAGE_START messageId=m1-reasoning role=reasoning",
		"REASONING_MESSAGE_CONTENT delta=thinking messageId=m1-reasoning",
		"REASONING_MESSAGE_END messageId=m1-reasoning",
		"REASONING_END messageId=m1-reasoning",
		"STEP_FINISHED stepName=child",
		"RUN_FINISHED runId=run threadId=thread",
	}, got)
}

func TestTranslator_TerminalEvents(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		events []runtime.Event
		end    bool
		cancel bool
		want   []string
	}{
		"root error": {
			events: []runtime.Event{
				runtime.AgentChoice("root", "session", "partial", "msg-1"),
				runtime.ErrorWithCodeForSession("session", "rate_limited", "slow down"),
				runtime.StreamStopped("session", "root", runtime.TurnEndReasonError),
			},
			want: []string{
				"RUN_STARTED runId=run threadId=thread",
				"TEXT_MESSAGE_START messageId=m1 role=assistant",
				"TEXT_MESSAGE_CONTENT delta=partial messageId=m1",
				"TEXT_MESSAGE_END messageId=m1",
				"RUN_ERROR code=rate_limited message=slow down runId=run",
			},
		},
		"error without a stop event": {
			events: []runtime.Event{runtime.Error("no model")},
			end:    true,
			want: []string{
				"RUN_STARTED runId=run threadId=thread",
				"RUN_ERROR code=run_failed message=no model runId=run",
			},
		},
		"stopped on error without an error event": {
			events: []runtime.Event{runtime.StreamStopped("session", "root", runtime.TurnEndReasonError)},
			want: []string{
				"RUN_STARTED runId=run threadId=thread",
				"RUN_ERROR code=run_failed message=run failed runId=run",
			},
		},
		"canceled": {
			events: []runtime.Event{runtime.StreamStopped("session", "root", runtime.TurnEndReasonCanceled)},
			want: []string{
				"RUN_STARTED runId=run threadId=thread",
				"RUN_ERROR code=canceled message=run canceled runId=run",
			},
		},
		"stream closed without a stop event": {
			events: []runtime.Event{runtime.AgentChoice("root", "session", "partial", "msg-1")},
			end:    true,
			want: []string{
				"RUN_STARTED runId=run threadId=thread",
				"TEXT_MESSAGE_START messageId=m1 role=assistant",
				"TEXT_MESSAGE_CONTENT delta=partial messageId=m1",
				"TEXT_MESSAGE_END messageId=m1",
				"RUN_ERROR code=run_failed message=run ended without reporting its outcome runId=run",
			},
		},
		"failed before the first turn": {
			events: []runtime.Event{
				runtime.ErrorForSession("session", "tool setup failed"),
				runtime.StreamStopped("session", "root", ""),
			},
			want: []string{
				"RUN_STARTED runId=run threadId=thread",
				"RUN_ERROR code=run_failed message=tool setup failed runId=run",
			},
		},
		"no turn ran": {
			events: []runtime.Event{runtime.StreamStopped("session", "root", "")},
			want: []string{
				"RUN_STARTED runId=run threadId=thread",
				"RUN_FINISHED runId=run threadId=thread",
			},
		},
		"iteration limit": {
			events: []runtime.Event{
				partial("call-1", "lookup", "{}"),
				runtime.StreamStopped("session", "root", runtime.StreamStopReasonMaxIterations),
			},
			want: []string{
				"RUN_STARTED runId=run threadId=thread",
				"TOOL_CALL_START toolCallId=call-1 toolCallName=lookup",
				"TOOL_CALL_ARGS delta={} toolCallId=call-1",
				"TOOL_CALL_END toolCallId=call-1",
				"RUN_ERROR code=max_iterations message=run stopped: max_iterations runId=run",
			},
		},
		"token limit": {
			events: []runtime.Event{
				runtime.AgentChoice("root", "session", "partial", "msg-1"),
				&runtime.StreamStoppedEvent{SessionID: "session", Reason: runtime.TurnEndReasonNormal, FinishReason: chat.FinishReasonLength},
			},
			want: []string{
				"RUN_STARTED runId=run threadId=thread",
				"TEXT_MESSAGE_START messageId=m1 role=assistant",
				"TEXT_MESSAGE_CONTENT delta=partial messageId=m1",
				"TEXT_MESSAGE_END messageId=m1",
				"RUN_ERROR code=length message=the model reached its output token limit: the answer is incomplete runId=run",
			},
		},
		"refusal": {
			events: []runtime.Event{
				&runtime.StreamStoppedEvent{SessionID: "session", Reason: runtime.TurnEndReasonNormal, FinishReason: chat.FinishReasonRefusal},
			},
			want: []string{
				"RUN_STARTED runId=run threadId=thread",
				"RUN_ERROR code=refusal message=the model refused to answer runId=run",
			},
		},
		"budget exceeded": {
			events: []runtime.Event{runtime.StreamStopped("session", "root", "budget_exceeded")},
			want: []string{
				"RUN_STARTED runId=run threadId=thread",
				"RUN_ERROR code=budget_exceeded message=run stopped: budget_exceeded runId=run",
			},
		},
		"hook blocked": {
			events: []runtime.Event{
				runtime.ErrorWithCodeForSession("session", runtime.ErrorCodeHookBlocked, "denied by policy"),
				runtime.StreamStopped("session", "root", "hook_blocked"),
			},
			want: []string{
				"RUN_STARTED runId=run threadId=thread",
				"RUN_ERROR code=" + runtime.ErrorCodeHookBlocked + " message=denied by policy runId=run",
			},
		},
		"stream closed by a cancellation": {
			end:    true,
			cancel: true,
			want: []string{
				"RUN_STARTED runId=run threadId=thread",
				"RUN_ERROR code=canceled message=run canceled runId=run",
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			tr := newTranslator("session", "thread", "run")
			got := translateAll(t, tr, tc.events...)
			if tc.end {
				require.False(t, tr.terminated())
				for _, event := range tr.end(tc.cancel) {
					data, err := event.ToJSON()
					require.NoError(t, err)
					var decoded wireEvent
					require.NoError(t, json.Unmarshal(data, &decoded))
					got = append(got, render([]wireEvent{decoded})...)
				}
			}
			assert.Equal(t, tc.want, got)
			assert.True(t, tr.terminated())
			assert.Empty(t, tr.end(false))
		})
	}
}

func TestTranslator_CustomEvents(t *testing.T) {
	t.Parallel()

	tr := newTranslator("session", "thread", "run")
	var names []string
	for _, event := range []runtime.Event{
		runtime.Warning("careful", "root"),
		runtime.SessionTitle("session", "A title"),
		runtime.ModelFallback("root", "a", "b", "overloaded", 1, 3),
	} {
		for _, out := range tr.translate(event) {
			if custom, ok := out.(*events.CustomEvent); ok {
				require.NoError(t, custom.Validate())
				assert.Same(t, event, custom.Value)
				names = append(names, custom.Name)
			}
		}
	}
	assert.Equal(t, []string{"docker-agent.warning", "docker-agent.session_title", "docker-agent.model_fallback"}, names)
}

// A failed compaction reports an error and the run goes on.
func TestTranslator_ErrorDoesNotEndTheRun(t *testing.T) {
	t.Parallel()

	tr := newTranslator("session", "thread", "run")
	compaction := runtime.ErrorForSession("session", "compaction failed")
	var out []events.Event
	for _, event := range []runtime.Event{
		runtime.StreamStarted("session", "root"),
		compaction,
		runtime.AgentChoice("root", "session", "answer", "msg-1"),
		runtime.StreamStopped("session", "root", runtime.TurnEndReasonNormal),
	} {
		out = append(out, tr.translate(event)...)
	}
	validateSequence(t, out)

	kinds := make([]events.EventType, 0, len(out))
	for _, event := range out {
		kinds = append(kinds, event.Type())
	}
	require.Equal(t, []events.EventType{
		events.EventTypeRunStarted,
		events.EventTypeTextMessageStart,
		events.EventTypeTextMessageContent,
		events.EventTypeTextMessageEnd,
		events.EventTypeCustom,
		events.EventTypeRunFinished,
	}, kinds)
	custom, ok := out[4].(*events.CustomEvent)
	require.True(t, ok)
	assert.Equal(t, "docker-agent.error", custom.Name)
	assert.Same(t, compaction, custom.Value)
}

// The SDK encoder rejects a tool call without a name, which would end the stream.
func TestTranslator_UnnamedToolCallIsValid(t *testing.T) {
	t.Parallel()

	tr := newTranslator("session", "thread", "run")
	for _, event := range []runtime.Event{
		runtime.ToolCall(tools.ToolCall{ID: "whole"}, tools.Tool{}, "root"),
		partial("streamed", "", "{}"),
		runtime.ToolCallResponse("orphan", tools.Tool{}, nil, "ok", "root"),
	} {
		for _, out := range tr.translate(event) {
			require.NoError(t, out.Validate(), out.Type())
		}
	}
}

// An interrupt ends everything the run started but leaves the paused call
// without a result; the resumed run sends only that result.
func TestTranslator_InterruptAndResume(t *testing.T) {
	t.Parallel()

	call := tools.ToolCall{ID: "call-1", Function: tools.FunctionCall{Name: "lookup", Arguments: `{"city":"Paris"}`}}
	tr := newTranslator("session", "thread", "run-1")
	var out []events.Event
	for _, event := range []runtime.Event{
		runtime.StreamStarted("session", "root"),
		runtime.AgentSwitching(true, "root", "helper"),
		runtime.AgentChoice("helper", "session", "Let me check", "msg-1"),
		runtime.ToolCallConfirmation(call, tools.Tool{Name: "lookup"}, "helper", nil),
	} {
		out = append(out, tr.translate(event)...)
	}
	paused := tr.paused()
	require.Len(t, paused.pending, 1)
	assert.Equal(t, "call-1", paused.pending[0].id)
	out = append(out, tr.interrupt([]types.Interrupt{{ID: "interrupt-1", Reason: "tool_call", ToolCallID: "call-1"}})...)
	validateSequence(t, out)
	assert.Nil(t, tr.translate(runtime.AgentChoice("helper", "session", "late", "msg-2")))

	var kinds []events.EventType
	for _, event := range out {
		kinds = append(kinds, event.Type())
	}
	assert.Equal(t, []events.EventType{
		events.EventTypeRunStarted,
		events.EventTypeStepStarted,
		events.EventTypeTextMessageStart, events.EventTypeTextMessageContent, events.EventTypeTextMessageEnd,
		events.EventTypeToolCallStart, events.EventTypeToolCallArgs, events.EventTypeToolCallEnd,
		events.EventTypeStepFinished,
		events.EventTypeRunFinished,
	}, kinds)
	finished := out[len(out)-1].(*events.RunFinishedEvent)
	require.NotNil(t, finished.Outcome)
	assert.Equal(t, events.RunFinishedOutcomeTypeInterrupt, finished.Outcome.Type)

	resumed := newResumeTranslator("session", "thread", "run-2", paused, "call-1")
	got := translateAll(t, resumed,
		runtime.ToolCall(call, tools.Tool{Name: "lookup"}, "helper"),
		runtime.ToolCallResponse("call-1", tools.Tool{Name: "lookup"}, tools.ResultSuccess("sunny"), "sunny", "helper"),
		runtime.StreamStopped("session", "root", runtime.TurnEndReasonNormal),
	)
	assert.Equal(t, []string{
		"RUN_STARTED runId=run-2 threadId=thread",
		"TOOL_CALL_RESULT content=sunny messageId=call-1-result role=tool toolCallId=call-1",
		"RUN_FINISHED runId=run-2 threadId=thread",
	}, got)
}

// A resumed run keeps the wire IDs of the paused one: a reused call ID never
// names two calls the client has seen.
func TestTranslator_ResumeKeepsWireIDs(t *testing.T) {
	t.Parallel()

	call := tools.ToolCall{ID: "call_0", Function: tools.FunctionCall{Name: "lookup", Arguments: "{}"}}
	tr := newTranslator("session", "thread", "run-1")
	translateAll(t, tr,
		runtime.ToolCall(call, tools.Tool{}, "root"),
		runtime.ToolCallResponse("call_0", tools.Tool{Name: "lookup"}, nil, "first", "root"),
		runtime.ToolCallConfirmation(call, tools.Tool{Name: "lookup"}, "root", nil),
	)
	assert.Equal(t, "call_0-2", tr.wireID("root", "call_0"))

	resumed := newResumeTranslator("session", "thread", "run-2", tr.paused(), "call_0-2")
	got := translateAll(t, resumed,
		runtime.ToolCall(call, tools.Tool{Name: "lookup"}, "root"),
		runtime.ToolCallResponse("call_0", tools.Tool{Name: "lookup"}, nil, "second", "root"),
		runtime.ToolCall(call, tools.Tool{}, "root"),
		runtime.ToolCallResponse("call_0", tools.Tool{Name: "lookup"}, nil, "third", "root"),
		runtime.StreamStopped("session", "root", runtime.TurnEndReasonNormal),
	)
	assert.Equal(t, []string{
		"RUN_STARTED runId=run-2 threadId=thread",
		"TOOL_CALL_RESULT content=second messageId=call_0-2-result role=tool toolCallId=call_0-2",
		"TOOL_CALL_START toolCallId=call_0-3 toolCallName=lookup",
		"TOOL_CALL_ARGS delta={} toolCallId=call_0-3",
		"TOOL_CALL_END toolCallId=call_0-3",
		"TOOL_CALL_RESULT content=third messageId=call_0-3-result role=tool toolCallId=call_0-3",
		"RUN_FINISHED runId=run-2 threadId=thread",
	}, got)
}

// A parked run drained on expiry: a pending call that ran keeps its result
// for the run that abandons the interrupt; one that never ran is canceled.
func TestTranslator_AbandonKeepsResultsOfCallsThatRan(t *testing.T) {
	t.Parallel()

	lookup := tools.Tool{Name: "lookup"}
	stream := make(chan runtime.Event, 3)
	stream <- runtime.ToolCall(tools.ToolCall{ID: "call-2", Function: tools.FunctionCall{Name: "lookup"}}, lookup, "root")
	stream <- runtime.ToolCallResponse("call-2", lookup, tools.ResultSuccess("sunny"), "sunny", "root")
	stream <- runtime.ToolCallResponse("call-1", lookup, tools.ResultError("canceled"), "canceled", "root")
	close(stream)
	var released bool
	run := &parkedRun{
		liveRun: &liveRun{cancel: func() {}, events: stream, elicitations: newElicitations(), release: func() { released = true }},
		pendingCalls: &pausedCalls{pending: []invocation{
			{key: toolCallKey{"root", "call-1"}, id: "call-1", state: toolCallEnded},
			{key: toolCallKey{"root", "call-2"}, id: "call-2", state: toolCallEnded},
		}},
	}
	run.cancelAndDrain()
	require.True(t, released)

	tr := newAbandonTranslator("session", "thread", "run-2", *run.pendingCalls)
	out := append(tr.start(nil), tr.finish()...)
	var results []string
	for _, ev := range out {
		if r, ok := ev.(*events.ToolCallResultEvent); ok {
			results = append(results, r.ToolCallID+"="+r.Content)
		}
	}
	assert.Equal(t, []string{"call-1=" + abandonedToolResult, "call-2=sunny"}, results)
}
