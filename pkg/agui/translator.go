package agui

import (
	"cmp"
	"fmt"
	"slices"
	"uuid"

	"github.com/ag-ui-protocol/ag-ui/sdks/community/go/pkg/core/events"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/runtime"
)

// customEventPrefix namespaces the runtime events forwarded as AG-UI CUSTOM.
const customEventPrefix = "docker-agent."

const (
	errorCodeCanceled = "canceled"
	errorCodeFailed   = "run_failed"
	errorCodeLength   = "length"
	errorCodeRefusal  = "refusal"

	emptyToolResult     = "(no output)"
	retractedToolResult = "(retracted: the call was not executed)"
	missingToolResult   = "(no result)"
)

type toolCallState int

const (
	toolCallOpen toolCallState = iota + 1
	toolCallEnded
	toolCallAnswered
)

// translator keeps the stream well formed: everything started is ended before
// the terminal event, and nothing follows it.
type translator struct {
	// sessionID is the session of the run: sub-sessions report events too.
	sessionID string
	threadID  string
	runID     string

	started bool
	done    bool
	// lastError is reported when the run stops: not every error ends a run.
	lastError *runtime.ErrorEvent

	text      streamedMessage
	reasoning streamedMessage

	toolCalls map[string]toolCallState
	// callIDs lists the tool calls in the order they started.
	callIDs []string
	steps   []string
}

// streamedMessage tracks one kind of streamed message (text or reasoning).
type streamedMessage struct {
	open bool
	// source is the runtime message ID of the open message.
	source string
	id     string
	// opened counts wire messages per runtime message ID: a message that
	// resumes after a tool call needs a fresh wire ID.
	opened map[string]int
}

// continues reports whether source belongs to the open message.
func (m *streamedMessage) continues(source string) bool {
	return m.open && m.source == source
}

// begin opens a new wire message for source and returns its ID.
func (m *streamedMessage) begin(source, suffix string) string {
	if m.opened == nil {
		m.opened = make(map[string]int)
	}
	base := source
	if base == "" {
		base = uuid.NewV4().String()
	}
	base += suffix
	m.opened[base]++
	id := base
	if n := m.opened[base]; n > 1 {
		id = fmt.Sprintf("%s-%d", base, n)
	}
	m.open, m.source, m.id = true, source, id
	return id
}

func newTranslator(sessionID, threadID, runID string) *translator {
	return &translator{sessionID: sessionID, threadID: threadID, runID: runID, toolCalls: make(map[string]toolCallState)}
}

// terminated reports whether RUN_FINISHED or RUN_ERROR was produced.
func (t *translator) terminated() bool { return t.done }

// translate returns the AG-UI events for one runtime event.
func (t *translator) translate(event runtime.Event) []events.Event {
	if t.done {
		return nil
	}

	var out []events.Event
	switch e := event.(type) {
	case *runtime.StreamStartedEvent:
		if e.SessionID == t.sessionID {
			out = t.start(out)
		}

	case *runtime.StreamStoppedEvent:
		if e.SessionID != t.sessionID {
			break
		}
		out = t.stop(e.Reason, e.FinishReason)

	case *runtime.ErrorEvent:
		// A sub-agent failure is reported to its parent as a tool result.
		if e.SessionID != "" && e.SessionID != t.sessionID {
			break
		}
		t.lastError = e

	case *runtime.AgentChoiceEvent:
		if e.Content == "" {
			break
		}
		out = t.closeReasoning(t.start(out))
		if !t.text.continues(e.MessageID) {
			out = t.closeText(out)
			out = append(out, events.NewTextMessageStartEvent(t.text.begin(e.MessageID, ""), events.WithRole("assistant")))
		}
		out = append(out, events.NewTextMessageContentEvent(t.text.id, e.Content))

	case *runtime.AgentChoiceReasoningEvent:
		if e.Content == "" {
			break
		}
		out = t.closeText(t.start(out))
		if !t.reasoning.continues(e.MessageID) {
			out = t.closeReasoning(out)
			id := t.reasoning.begin(e.MessageID, "-reasoning")
			out = append(out,
				events.NewReasoningStartEvent(id),
				events.NewReasoningMessageStartEvent(id, "reasoning"),
			)
		}
		out = append(out, events.NewReasoningMessageContentEvent(t.reasoning.id, e.Content))

	case *runtime.AgentChoiceReasoningResetEvent:
		out = t.closeReasoning(out)

	case *runtime.PartialToolCallEvent:
		id := e.ToolCall.ID
		if id == "" {
			break
		}
		if _, known := t.toolCalls[id]; !known {
			out = t.startToolCall(out, id, e.ToolCall.Function.Name)
		}
		if t.toolCalls[id] == toolCallOpen && e.ToolCall.Function.Arguments != "" {
			out = append(out, events.NewToolCallArgsEvent(id, e.ToolCall.Function.Arguments))
		}

	case *runtime.ToolCallEvent:
		id := e.ToolCall.ID
		if id == "" {
			break
		}
		if _, known := t.toolCalls[id]; !known {
			out = t.startToolCall(out, id, e.ToolCall.Function.Name)
			if args := e.ToolCall.Function.Arguments; args != "" {
				out = append(out, events.NewToolCallArgsEvent(id, args))
			}
		}
		out = t.endToolCall(out, id)

	case *runtime.ToolCallsRetractedEvent:
		// A client counts a call without a result as pending.
		for _, id := range e.ToolCallIDs {
			if _, known := t.toolCalls[id]; known {
				out = t.answerToolCall(out, id, retractedToolResult)
			}
		}

	case *runtime.ToolCallResponseEvent:
		id := e.ToolCallID
		if id == "" {
			break
		}
		if _, known := t.toolCalls[id]; !known {
			out = t.startToolCall(out, id, e.ToolDefinition.Name)
		}
		out = t.answerToolCall(out, id, cmp.Or(e.Response, emptyToolResult))

	case *runtime.AgentSwitchingEvent:
		if e.Switching {
			if e.ToAgent == "" || slices.Contains(t.steps, e.ToAgent) {
				break
			}
			out = t.closeMessages(t.start(out))
			t.steps = append(t.steps, e.ToAgent)
			out = append(out, events.NewStepStartedEvent(e.ToAgent))
			break
		}
		out = t.finishStep(out, e.FromAgent)

	case *runtime.TokenUsageEvent:
		out = t.custom(e.Type, e)
	case *runtime.WarningEvent:
		out = t.custom(e.Type, e)
	case *runtime.SessionTitleEvent:
		out = t.custom(e.Type, e)
	case *runtime.ModelFallbackEvent:
		out = t.custom(e.Type, e)
	}
	return out
}

// end terminates a run whose event stream closed without a stop event.
func (t *translator) end(canceled bool) []events.Event {
	switch {
	case t.done:
		return nil
	case canceled:
		return t.fail("run canceled", errorCodeCanceled)
	case t.lastError != nil:
		return t.failWithLastError("", errorCodeFailed)
	}
	return t.fail("run ended without reporting its outcome", errorCodeFailed)
}

// stop terminates the run for the reason the runtime gave.
func (t *translator) stop(reason string, finish chat.FinishReason) []events.Event {
	switch reason {
	case runtime.TurnEndReasonCanceled:
		return t.fail("run canceled", errorCodeCanceled)
	case runtime.TurnEndReasonError:
		return t.failWithLastError("run failed", errorCodeFailed)
	case runtime.TurnEndReasonNormal:
		// The runtime ends a truncated or refused answer as a normal turn.
		switch finish {
		case chat.FinishReasonLength:
			return t.fail("the model reached its output token limit: the answer is incomplete", errorCodeLength)
		case chat.FinishReasonRefusal:
			return t.fail("the model refused to answer", errorCodeRefusal)
		}
		return t.finish()
	case "":
		// No turn ran: a cached answer, or a failure before the first turn.
		if t.lastError != nil {
			return t.failWithLastError("", errorCodeFailed)
		}
		return t.finish()
	}
	// The run was cut short: iteration or budget limit, hook, loop detection.
	return t.failWithLastError("run stopped: "+reason, reason)
}

func (t *translator) start(out []events.Event) []events.Event {
	if t.started {
		return out
	}
	t.started = true
	return append(out, events.NewRunStartedEvent(t.threadID, t.runID))
}

func (t *translator) finish() []events.Event {
	out := t.closeMessages(t.start(nil))
	// A successful run leaves no call for the client to answer.
	for _, id := range t.callIDs {
		out = t.answerToolCall(out, id, missingToolResult)
	}
	out = t.closeAll(out)
	// The run went on after this error.
	if t.lastError != nil {
		out = append(out, events.NewCustomEvent(customEventPrefix+t.lastError.Type, events.WithValue(t.lastError)))
	}
	t.done = true
	return append(out, events.NewRunFinishedEvent(t.threadID, t.runID))
}

func (t *translator) fail(message, code string) []events.Event {
	out := t.closeAll(t.start(nil))
	t.done = true
	return append(out, events.NewRunErrorEvent(message, events.WithErrorCode(code), events.WithRunID(t.runID)))
}

// failWithLastError prefers the runtime's own error over the defaults.
func (t *translator) failWithLastError(message, code string) []events.Event {
	if e := t.lastError; e != nil {
		message, code = cmp.Or(e.Error, message), cmp.Or(e.Code, code)
	}
	return t.fail(cmp.Or(message, "run failed"), code)
}

func (t *translator) closeAll(out []events.Event) []events.Event {
	out = t.closeMessages(out)
	for _, id := range t.callIDs {
		out = t.endToolCall(out, id)
	}
	for len(t.steps) > 0 {
		out = t.finishStep(out, t.steps[len(t.steps)-1])
	}
	return out
}

func (t *translator) custom(name string, value any) []events.Event {
	return append(t.start(nil), events.NewCustomEvent(customEventPrefix+name, events.WithValue(value)))
}

func (t *translator) closeMessages(out []events.Event) []events.Event {
	return t.closeReasoning(t.closeText(out))
}

func (t *translator) closeText(out []events.Event) []events.Event {
	if !t.text.open {
		return out
	}
	t.text.open = false
	return append(out, events.NewTextMessageEndEvent(t.text.id))
}

func (t *translator) closeReasoning(out []events.Event) []events.Event {
	if !t.reasoning.open {
		return out
	}
	t.reasoning.open = false
	return append(out,
		events.NewReasoningMessageEndEvent(t.reasoning.id),
		events.NewReasoningEndEvent(t.reasoning.id),
	)
}

func (t *translator) startToolCall(out []events.Event, id, name string) []events.Event {
	out = t.closeMessages(t.start(out))
	t.toolCalls[id] = toolCallOpen
	t.callIDs = append(t.callIDs, id)
	// The SDK rejects a tool call without a name.
	return append(out, events.NewToolCallStartEvent(id, cmp.Or(name, "tool")))
}

func (t *translator) endToolCall(out []events.Event, id string) []events.Event {
	if t.toolCalls[id] != toolCallOpen {
		return out
	}
	t.toolCalls[id] = toolCallEnded
	return append(out, events.NewToolCallEndEvent(id))
}

// answerToolCall ends the call and gives it its only result.
func (t *translator) answerToolCall(out []events.Event, id, content string) []events.Event {
	out = t.endToolCall(out, id)
	if t.toolCalls[id] != toolCallEnded {
		return out
	}
	t.toolCalls[id] = toolCallAnswered
	return append(out, events.NewToolCallResultEvent(id+"-result", id, content))
}

// finishStep ends name and the steps nested in it.
func (t *translator) finishStep(out []events.Event, name string) []events.Event {
	idx := slices.Index(t.steps, name)
	if idx < 0 {
		return out
	}
	out = t.closeMessages(out)
	for i := len(t.steps) - 1; i >= idx; i-- {
		out = append(out, events.NewStepFinishedEvent(t.steps[i]))
	}
	t.steps = t.steps[:idx]
	return out
}
