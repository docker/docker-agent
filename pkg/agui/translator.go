package agui

import (
	"cmp"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"uuid"

	"github.com/ag-ui-protocol/ag-ui/sdks/community/go/pkg/core/events"
	"github.com/ag-ui-protocol/ag-ui/sdks/community/go/pkg/core/types"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/tools"
)

// customEventPrefix namespaces the runtime events forwarded as AG-UI CUSTOM.
const customEventPrefix = "docker-agent."

const (
	// maxWarnings bounds the warnings about its input a run starts with.
	maxWarnings     = 32
	omittedWarnings = "%d more warning(s) omitted"
)

const (
	errorCodeCanceled = "canceled"
	errorCodeFailed   = "run_failed"
	errorCodeLength   = "length"
	errorCodeRefusal  = "refusal"

	emptyToolResult     = "(no output)"
	retractedToolResult = "(retracted: the call was not executed)"
	missingToolResult   = "(no result)"
	abandonedToolResult = "(canceled: the run ended before reporting a result)"
)

type toolCallState int

const (
	toolCallOpen toolCallState = iota + 1
	toolCallEnded
	toolCallAnswered
)

// invocation is one tool call: the runtime may reuse a call ID in a later turn
// (the XML fallback numbers calls from call_0), so each gets its own wire ID.
type invocation struct {
	key   toolCallKey
	id    string
	state toolCallState
	// running: the tool runs, or its approval was answered; a result follows.
	running bool
	// result is what the call returned after its run was parked.
	result string
	// frontend: the client runs the call and sends its result in a later run.
	// Set only at dispatch: a call the runtime drops is not the client's.
	frontend bool
	// held: a call to a frontend tool, whose arguments wait for dispatch.
	held bool
}

// toolCallKey names a runtime call: sub-agents number their calls too.
type toolCallKey struct {
	agent string
	id    string
}

// translator keeps the stream well formed: everything started is ended before
// the terminal event, and nothing follows it.
type translator struct {
	// sessionID is the session of the run: sub-sessions report events too.
	sessionID string
	threadID  string
	runID     string

	started bool
	done    bool
	// abandoning answers the inherited calls as soon as the run starts.
	abandoning bool
	// lastError is reported when the run stops: not every error ends a run.
	lastError *runtime.ErrorEvent
	// warnings are sent once the run starts: of those about the input, the
	// first maxWarnings, then the count of the others.
	warnings        []*runtime.WarningEvent
	inputWarnings   int
	omittedWarnings int

	text      streamedMessage
	reasoning streamedMessage

	// toolCalls holds the latest invocation of each runtime call.
	toolCalls map[toolCallKey]*invocation
	// calls lists the invocations in the order they started.
	calls   []*invocation
	wireIDs map[string]bool
	steps   []string

	// resolved are frontend calls of the paused run whose result the resume
	// stored: their dispatch streams nothing.
	resolved map[toolCallKey]bool
	// onStart are results the server stored before the run, streamed first.
	onStart []*invocation

	// saveCalls stores the calls of the run before its terminal event, so a
	// later run maps the wire IDs the client answers. Nil stores nothing.
	saveCalls func([]callRecord) error
	saved     bool

	// state streams the shared state's changes; nil streams none.
	state *sharedState

	// usage sums the model responses of the run, for its terminal event.
	usage runUsage
}

// callRecord is a tool call a run streamed, as the thread stores it.
type callRecord struct {
	Wire string `json:"wire"`
	// Agent and ID are the runtime call: each agent numbers its own calls.
	Agent    string `json:"agent"`
	ID       string `json:"id"`
	Frontend bool   `json:"frontend,omitempty"`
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
	return &translator{
		sessionID: sessionID,
		threadID:  threadID,
		runID:     runID,
		toolCalls: make(map[toolCallKey]*invocation),
		wireIDs:   make(map[string]bool),
	}
}

// pausedCalls is the tool call state a resumed run inherits: the calls that
// have no result yet, and the wire IDs already used.
type pausedCalls struct {
	pending []invocation
	wireIDs []string
}

// newResumeTranslator continues a run paused on an interrupt for the call
// resumed (a wire ID). Its pending tool calls were streamed by the
// interrupted run: only their results follow.
func newResumeTranslator(sessionID, threadID, runID string, paused pausedCalls, resumed string) *translator {
	t := newTranslator(sessionID, threadID, runID)
	for _, id := range paused.wireIDs {
		t.wireIDs[id] = true
	}
	t.resolved = make(map[toolCallKey]bool)
	for _, p := range paused.pending {
		if p.frontend {
			// The client answers it with the resume: no result streams.
			t.resolved[p.key] = true
			t.calls = append(t.calls, &invocation{key: p.key, id: p.id, state: toolCallAnswered, frontend: true})
			continue
		}
		call := &invocation{key: p.key, id: p.id, state: toolCallEnded, running: p.running || p.id == resumed, result: p.result}
		t.toolCalls[p.key] = call
		t.calls = append(t.calls, call)
	}
	return t
}

// newAbandonTranslator starts a run on a thread whose interrupted run ended
// without a resume: the calls it left pending are answered first.
func newAbandonTranslator(sessionID, threadID, runID string, paused pausedCalls) *translator {
	t := newResumeTranslator(sessionID, threadID, runID, paused, "")
	t.abandoning = true
	for _, call := range t.calls {
		if call.frontend {
			// Still the client's to answer, unless the run stores a result.
			call.state = toolCallEnded
		}
	}
	return t
}

// stored streams the answers stored before the run: the client's need no
// result, the calls it left get theirs.
func (t *translator) stored(a *answers) {
	for _, w := range a.warnings {
		t.warnInput(w)
	}
	for _, wire := range a.answered {
		if idx := slices.IndexFunc(t.calls, func(c *invocation) bool { return c.id == wire }); idx >= 0 {
			t.calls[idx].state = toolCallAnswered
		}
	}
	for _, p := range a.unanswered {
		t.answerOnStart(p.wire, p.agent, p.id, unansweredToolResult)
	}
	for _, p := range a.restream {
		t.answerOnStart(p.wire, p.agent, p.id, p.result)
	}
}

// answerOnStart streams content as the result of the call wire, stored before
// the run: a call of the paused run, or of an earlier run on the thread.
func (t *translator) answerOnStart(wire, agent, id, content string) {
	idx := slices.IndexFunc(t.calls, func(c *invocation) bool { return c.id == wire })
	if idx < 0 {
		// Not in toolCalls: the runtime may reuse its ID in this run.
		t.wireIDs[wire] = true
		t.calls = append(t.calls, &invocation{key: toolCallKey{agent, id}, id: wire})
		idx = len(t.calls) - 1
	}
	call := t.calls[idx]
	call.state, call.result = toolCallEnded, content
	t.onStart = append(t.onStart, call)
}

// record keeps the result of a pending call that ran, from the events of its
// parked run as it is drained.
func (p *pausedCalls) record(event runtime.Event) {
	switch e := event.(type) {
	case *runtime.ToolCallEvent:
		if call := p.call(e.AgentName, e.ToolCall.ID); call != nil {
			call.running = true
		}
	case *runtime.ToolCallResponseEvent:
		// A call that never ran only gets the runtime's cancellation.
		if call := p.call(e.AgentName, e.ToolCallID); call != nil && call.running {
			call.result = cmp.Or(e.Response, emptyToolResult)
		}
	}
}

func (p *pausedCalls) call(agent, id string) *invocation {
	for i := range p.pending {
		if call := &p.pending[i]; call.key == (toolCallKey{agent, id}) && call.result == "" {
			return call
		}
	}
	return nil
}

// paused returns what a resumed run inherits.
func (t *translator) paused() pausedCalls {
	var out pausedCalls
	for _, call := range t.calls {
		if call.state != toolCallAnswered {
			out.pending = append(out.pending, *call)
		}
	}
	for id := range t.wireIDs {
		out.wireIDs = append(out.wireIDs, id)
	}
	return out
}

// wireID returns the ID the client sees for a runtime call.
func (t *translator) wireID(agent, id string) string {
	if call := t.toolCalls[toolCallKey{agent, id}]; call != nil {
		return call.id
	}
	return id
}

// unansweredCalls counts the calls that still have a result to report:
// those that run, and those that have yet to.
func (t *translator) unansweredCalls() (running, idle int) {
	for _, call := range t.calls {
		switch {
		case call.state == toolCallAnswered, call.frontend:
		case call.running:
			running++
		default:
			idle++
		}
	}
	return running, idle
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
		call := t.invocation(e.AgentName, id)
		if call == nil {
			out, call = t.startToolCall(out, e.AgentName, id, e.ToolCall.Function.Name)
		}
		// A frontend call's arguments wait for dispatch: hooks may rewrite them.
		if e.ToolDefinition != nil && e.ToolDefinition.ClientExecuted {
			call.held = true
		}
		if call.state == toolCallOpen && !call.held && e.ToolCall.Function.Arguments != "" {
			out = append(out, events.NewToolCallArgsEvent(call.id, e.ToolCall.Function.Arguments))
		}

	case *runtime.ToolCallEvent:
		if key := (toolCallKey{e.AgentName, e.ToolCall.ID}); t.resolved[key] {
			delete(t.resolved, key)
			break
		}
		if call := t.invocation(e.AgentName, e.ToolCall.ID); call != nil && call.held && call.state == toolCallOpen {
			// The arguments the hooks let through, the only ones the client sees.
			if args := e.ToolCall.Function.Arguments; args != "" {
				out = append(out, events.NewToolCallArgsEvent(call.id, args))
			}
		}
		out = append(out, t.dispatchToolCall(e.AgentName, e.ToolCall)...)
		if call := t.invocation(e.AgentName, e.ToolCall.ID); call != nil {
			call.frontend = e.ToolDefinition.ClientExecuted
			call.running = !call.frontend
		}

	case *runtime.ToolCallConfirmationEvent:
		// The call that asks for approval is the one the client sees.
		out = t.dispatchToolCall(e.AgentName, e.ToolCall)

	case *runtime.ToolCallsRetractedEvent:
		// A client counts a call without a result as pending.
		for _, id := range e.ToolCallIDs {
			if call := t.invocation(e.AgentName, id); call != nil {
				out = t.answerToolCall(out, call, retractedToolResult)
			}
		}

	case *runtime.ToolCallResponseEvent:
		id := e.ToolCallID
		if id == "" {
			break
		}
		call := t.invocation(e.AgentName, id)
		if call == nil {
			out, call = t.startToolCall(out, e.AgentName, id, e.ToolDefinition.Name)
		}
		out = t.endToolCall(out, call)
		// A change streams before the result of the call that made it, after
		// those applied before it.
		if seq, ok := t.changeOf(id); ok {
			out = t.flushState(out, seq)
		}
		out = t.answerToolCall(out, call, cmp.Or(e.Response, emptyToolResult))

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
		t.usage.add(e)
		out = t.custom(e.Type, e)
	case *runtime.SessionSummaryEvent:
		t.usage.addCompaction(e)
	case *runtime.EvaluationUsageEvent:
		t.usage.addEvaluation(e)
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
	case runtime.TurnEndReasonNormal, runtime.TurnEndReasonClientToolCalls:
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
	out = append(out, newRunStartedEvent(t.threadID, t.runID))
	if t.omittedWarnings > 0 {
		omitted := fmt.Sprintf(omittedWarnings, t.omittedWarnings)
		t.warnings = append(t.warnings, &runtime.WarningEvent{Type: "warning", Message: omitted, SessionID: t.sessionID})
		t.omittedWarnings = 0
	}
	for _, w := range t.warnings {
		out = append(out, events.NewCustomEvent(customEventPrefix+w.Type, events.WithValue(w)))
	}
	if t.abandoning {
		for _, call := range t.calls {
			if call.frontend && call.result == "" {
				continue
			}
			out = t.answerToolCall(out, call, cmp.Or(call.result, abandonedToolResult))
		}
	}
	for _, call := range t.onStart {
		out = t.answerToolCall(out, call, call.result)
	}
	return out
}

func (t *translator) finish() []events.Event {
	out := t.flushState(t.closeMessages(t.start(nil)), math.MaxInt)
	// A successful run leaves no call for the client to answer but its own.
	var pending []string
	for _, call := range t.calls {
		if call.frontend && call.state != toolCallAnswered {
			pending = append(pending, call.id)
			continue
		}
		out = t.answerToolCall(out, call, missingToolResult)
	}
	if err := t.save(); err != nil {
		// The next run could not map the answers: the run did not succeed.
		return append(out, t.fail("failed to store the tool calls of the run", errorCodeFailed)...)
	}
	out = t.closeAll(out)
	// The run went on after this error.
	if t.lastError != nil {
		out = append(out, events.NewCustomEvent(customEventPrefix+t.lastError.Type, events.WithValue(t.lastError)))
	}
	t.done = true
	opts := []events.RunFinishedOption{events.WithUsage(t.usage.entries())}
	if len(pending) > 0 {
		opts = append(opts, events.WithOutcome(events.RunFinishedOutcome{
			Type:               events.RunFinishedOutcomeTypeSuccess,
			PendingToolCallIDs: pending,
		}))
	}
	return append(out, events.NewRunFinishedEventWithOptions(t.threadID, t.runID, opts...))
}

// save stores the calls the run streamed, if it streamed any, once.
func (t *translator) save() error {
	if t.saveCalls == nil || len(t.calls) == 0 || t.saved {
		return nil
	}
	t.saved = true
	records := make([]callRecord, len(t.calls))
	for i, call := range t.calls {
		records[i] = callRecord{Wire: call.id, Agent: call.key.agent, ID: call.key.id, Frontend: call.frontend}
	}
	return t.saveCalls(records)
}

// interrupt ends the run paused on in. Its pending tool calls are ended but
// get no result: the resumed run sends them.
func (t *translator) interrupt(interrupts []types.Interrupt) []events.Event {
	out := t.flushState(t.closeAll(t.start(nil)), math.MaxInt)
	if err := t.save(); err != nil {
		// The answers to its frontend calls could not be mapped after a restart.
		slog.Warn("Failed to store the AG-UI tool calls of an interrupted run", "thread_id", t.threadID, "error", err)
	}
	if t.lastError != nil {
		out = append(out, events.NewCustomEvent(customEventPrefix+t.lastError.Type, events.WithValue(t.lastError)))
	}
	t.done = true
	return append(out, events.NewRunFinishedEventWithOptions(t.threadID, t.runID, events.WithInterruptOutcome(interrupts), events.WithUsage(t.usage.entries())))
}

func (t *translator) fail(message, code string) []events.Event {
	// The client keeps the calls it saw, and may send their results again.
	if err := t.save(); err != nil {
		slog.Warn("Failed to store the AG-UI tool calls of a failed run", "thread_id", t.threadID, "error", err)
	}
	out := t.flushState(t.closeAll(t.start(nil)), math.MaxInt)
	t.done = true
	return append(out, events.NewRunErrorEvent(message, events.WithErrorCode(code), events.WithRunID(t.runID), events.WithErrorUsage(t.usage.entries())))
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
	for _, call := range t.calls {
		out = t.endToolCall(out, call)
	}
	for len(t.steps) > 0 {
		out = t.finishStep(out, t.steps[len(t.steps)-1])
	}
	return out
}

// changeOf returns the pending state change of the call id, if any.
func (t *translator) changeOf(id string) (int, bool) {
	if t.state == nil {
		return 0, false
	}
	return t.state.changeOf(id)
}

// flushState streams the state changes up to the change upTo, in order.
func (t *translator) flushState(out []events.Event, upTo int) []events.Event {
	if t.state == nil {
		return out
	}
	return append(out, stateEvents(t.state.take(upTo))...)
}

// delivered tells the state that ev, if it is one of its changes, was written:
// a change that was not is streamed again by the resume of a paused run.
func (t *translator) delivered(ev events.Event) {
	if t.state == nil {
		return
	}
	if kind := ev.Type(); kind == events.EventTypeStateDelta || kind == events.EventTypeStateSnapshot {
		t.state.delivered()
	}
}

// warnInput warns about the input. A client chooses how many messages and
// parts are dropped: past the bound they are counted, and leave room for the
// server's own notices.
func (t *translator) warnInput(message string) {
	if t.inputWarnings >= maxWarnings {
		t.omittedWarnings++
		return
	}
	t.inputWarnings++
	t.warn(message)
}

func (t *translator) warn(message string) {
	t.warnings = append(t.warnings, &runtime.WarningEvent{Type: "warning", Message: message, SessionID: t.sessionID})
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

// invocation returns the unanswered invocation of a runtime call, if any.
func (t *translator) invocation(agent, id string) *invocation {
	call := t.toolCalls[toolCallKey{agent, id}]
	if call == nil || call.state == toolCallAnswered {
		return nil
	}
	return call
}

func (t *translator) startToolCall(out []events.Event, agent, id, name string) ([]events.Event, *invocation) {
	out = t.closeMessages(t.start(out))
	wireID := id
	for n := 2; t.wireIDs[wireID]; n++ {
		wireID = fmt.Sprintf("%s-%d", id, n)
	}
	t.wireIDs[wireID] = true
	call := &invocation{key: toolCallKey{agent, id}, id: wireID, state: toolCallOpen}
	t.toolCalls[call.key] = call
	t.calls = append(t.calls, call)
	// The SDK rejects a tool call without a name.
	return append(out, events.NewToolCallStartEvent(wireID, cmp.Or(name, "tool"))), call
}

// dispatchToolCall streams a call the model may not have streamed, and ends it.
func (t *translator) dispatchToolCall(agent string, tc tools.ToolCall) []events.Event {
	if tc.ID == "" {
		return nil
	}
	var out []events.Event
	call := t.invocation(agent, tc.ID)
	if call == nil {
		out, call = t.startToolCall(out, agent, tc.ID, tc.Function.Name)
		if args := tc.Function.Arguments; args != "" {
			out = append(out, events.NewToolCallArgsEvent(call.id, args))
		}
	}
	return t.endToolCall(out, call)
}

func (t *translator) endToolCall(out []events.Event, call *invocation) []events.Event {
	if call.state != toolCallOpen {
		return out
	}
	call.state = toolCallEnded
	return append(out, events.NewToolCallEndEvent(call.id))
}

// answerToolCall ends the call and gives it its only result.
func (t *translator) answerToolCall(out []events.Event, call *invocation, content string) []events.Event {
	// A resumed run may begin with the result of its paused call.
	out = t.endToolCall(t.start(out), call)
	if call.state != toolCallEnded {
		return out
	}
	call.state = toolCallAnswered
	return append(out, events.NewToolCallResultEvent(call.id+"-result", call.id, content))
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
