package agui

import (
	"encoding/json"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ag-ui-protocol/ag-ui/sdks/community/go/pkg/client/sse"
	"github.com/ag-ui-protocol/ag-ui/sdks/community/go/pkg/core/events"
	"github.com/ag-ui-protocol/ag-ui/sdks/community/go/pkg/core/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	dagent "github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/team"
	"github.com/docker/docker-agent/pkg/tools/builtin/transfertask"
)

// The stream must be consumable by a client we did not write: the AG-UI Go
// SDK client sends the request, its decoder parses every event and its
// validator checks the sequence against the protocol rules.
func TestInterop_SDKClientConsumesStream(t *testing.T) {
	t.Parallel()

	childStream := append([]chat.MessageStreamResponse{delta(chat.MessageDelta{ReasoningContent: "hmm"})}, text("found it")...)
	child := dagent.New("researcher", "You research", dagent.WithModel(script(childStream)))
	root := dagent.New("root", "You delegate",
		dagent.WithModel(script(toolCall("transfer_task", `{"agent":"researcher",`, `"task":"dig"}`), text("all ", "done"))),
		dagent.WithSubAgents(child),
		dagent.WithToolSets(transfertask.New()),
	)
	server := startServer(t, team.New(team.WithAgents(root, child)), session.NewInMemorySessionStore(), RunOptions{AuthToken: "secret"})

	client := sse.NewClient(sse.Config{Endpoint: server.url, APIKey: "secret", ReadTimeout: 30 * time.Second})
	t.Cleanup(func() { _ = client.Close() })
	frames, errs, err := client.Stream(sse.StreamOptions{
		Context: t.Context(),
		Payload: sdkInput(types.RunAgentInput{
			ThreadID: "thread-1",
			RunID:    "run-1",
			Messages: []types.Message{{ID: "u1", Role: types.RoleUser, Content: "Research this"}},
		}),
	})
	require.NoError(t, err)

	decoder := events.NewEventDecoder(nil)
	var decoded []events.Event
	var kinds []events.EventType
	for frame := range frames {
		var envelope struct {
			Type string `json:"type"`
		}
		require.NoError(t, json.Unmarshal(frame.Data, &envelope))
		event, err := decoder.DecodeEvent(envelope.Type, frame.Data)
		require.NoError(t, err, "frame %s", frame.Data)
		decoded = append(decoded, event)
		kinds = append(kinds, event.Type())
	}
	require.NoError(t, <-errs)

	require.NoError(t, events.ValidateSequence(decoded))
	require.NotEmpty(t, kinds)
	assert.Equal(t, events.EventTypeRunStarted, kinds[0])
	assert.Equal(t, events.EventTypeRunFinished, kinds[len(kinds)-1])
	for _, want := range []events.EventType{
		events.EventTypeToolCallStart, events.EventTypeToolCallArgs, events.EventTypeToolCallEnd, events.EventTypeToolCallResult,
		events.EventTypeStepStarted, events.EventTypeStepFinished,
		events.EventTypeReasoningStart, events.EventTypeReasoningMessageContent, events.EventTypeReasoningEnd,
		events.EventTypeTextMessageStart, events.EventTypeTextMessageContent, events.EventTypeTextMessageEnd,
		events.EventTypeCustom,
	} {
		assert.Contains(t, kinds, want)
	}
}

// An SDK client drives the interrupt round trip: it reads the interrupt from
// the decoded RUN_FINISHED and resolves it with a typed resume.
func TestInterop_SDKClientResolvesInterrupt(t *testing.T) {
	t.Parallel()

	var executions atomic.Int32
	prov := script(toolCall("lookup", `{"city":"Paris"}`), text("It is sunny"))
	server := approvalServer(t, prov, session.NewInMemorySessionStore(), echoTool(&executions))

	client := sse.NewClient(sse.Config{Endpoint: server.url, ReadTimeout: 30 * time.Second})
	t.Cleanup(func() { _ = client.Close() })
	stream := func(input types.RunAgentInput) []events.Event {
		t.Helper()
		frames, errs, err := client.Stream(sse.StreamOptions{Context: t.Context(), Payload: sdkInput(input)})
		require.NoError(t, err)
		decoder := events.NewEventDecoder(nil)
		var decoded []events.Event
		for frame := range frames {
			var envelope struct {
				Type string `json:"type"`
			}
			require.NoError(t, json.Unmarshal(frame.Data, &envelope))
			event, err := decoder.DecodeEvent(envelope.Type, frame.Data)
			require.NoError(t, err, "frame %s", frame.Data)
			decoded = append(decoded, event)
		}
		require.NoError(t, <-errs)
		require.NoError(t, events.ValidateSequence(decoded))
		return decoded
	}

	history := []types.Message{{ID: "u1", Role: types.RoleUser, Content: "Weather?"}}
	paused := stream(types.RunAgentInput{ThreadID: "thread-1", RunID: "run-1", Messages: history})
	finished, ok := paused[len(paused)-1].(*events.RunFinishedEvent)
	require.True(t, ok)
	require.NotNil(t, finished.Outcome)
	require.Equal(t, events.RunFinishedOutcomeTypeInterrupt, finished.Outcome.Type)
	require.Len(t, finished.Outcome.Interrupts, 1)
	interrupt := finished.Outcome.Interrupts[0]
	assert.Equal(t, "call-1", interrupt.ToolCallID)
	assert.Zero(t, executions.Load())

	history = append(history, types.Message{ID: "a1", Role: types.RoleAssistant, ToolCalls: []types.ToolCall{{
		ID: "call-1", Type: "function", Function: types.FunctionCall{Name: "lookup", Arguments: `{"city":"Paris"}`},
	}}})
	resumed := stream(types.RunAgentInput{
		ThreadID: "thread-1", RunID: "run-2", Messages: history,
		Resume: []types.ResumeEntry{{InterruptID: interrupt.ID, Status: types.ResumeStatusResolved, Payload: map[string]any{"decision": "approve"}}},
	})
	result, ok := resumed[1].(*events.ToolCallResultEvent)
	require.True(t, ok, "%T", resumed[1])
	assert.Equal(t, "call-1", result.ToolCallID)
	assert.Equal(t, "sunny", result.Content)
	done, ok := resumed[len(resumed)-1].(*events.RunFinishedEvent)
	require.True(t, ok)
	assert.Nil(t, done.Outcome)
	assert.EqualValues(t, 1, executions.Load())
}

// referenceClient follows the resume rules of the reference @ag-ui/client
// (AbstractAgent.onInitialize): the thread's pending interrupts must all be
// covered, and an expired one only by a cancelled entry. It derives pending
// tool calls across runs as that client does: those RUN_FINISHED lists, else
// started without a result. It builds the history as its default apply does.
type referenceClient struct {
	t      *testing.T
	client *sse.Client
	// now is the client's clock, which judges expiresAt.
	now               time.Time
	pendingInterrupts []types.Interrupt
	started           []string
	answered          map[string]bool
	listed            []string
	messages          []types.Message
}

// sdkInput is input as AG-UI 1.0 allows it: the SDK writes an unset context
// as null, which is not an array.
func sdkInput(input types.RunAgentInput) types.RunAgentInput {
	if input.Context == nil {
		input.Context = []types.Context{}
	}
	return input
}

func newReferenceClient(t *testing.T, url string) *referenceClient {
	t.Helper()
	client := sse.NewClient(sse.Config{Endpoint: url, ReadTimeout: 30 * time.Second})
	t.Cleanup(func() { _ = client.Close() })
	return &referenceClient{t: t, client: client, now: time.Now(), answered: map[string]bool{}}
}

func (c *referenceClient) checkCoverage(resume []types.ResumeEntry) error {
	for _, i := range c.pendingInterrupts {
		idx := slices.IndexFunc(resume, func(r types.ResumeEntry) bool { return r.InterruptID == i.ID })
		if idx < 0 {
			return fmt.Errorf("pending interrupt %s not addressed by resume", i.ID)
		}
		expiresAt, err := time.Parse(time.RFC3339, i.ExpiresAt)
		if err == nil && !expiresAt.After(c.now) && resume[idx].Status != types.ResumeStatusCancelled {
			return fmt.Errorf("interrupt %s expired and can no longer be answered: cancel it", i.ID)
		}
	}
	return nil
}

func (c *referenceClient) run(input types.RunAgentInput) ([]events.Event, error) {
	t := c.t
	t.Helper()
	if err := c.checkCoverage(input.Resume); err != nil {
		return nil, err
	}
	frames, errs, err := c.client.Stream(sse.StreamOptions{Context: t.Context(), Payload: sdkInput(input)})
	if err != nil {
		return nil, err
	}
	decoder := events.NewEventDecoder(nil)
	var decoded []events.Event
	for frame := range frames {
		var envelope struct {
			Type string `json:"type"`
		}
		require.NoError(t, json.Unmarshal(frame.Data, &envelope))
		event, err := decoder.DecodeEvent(envelope.Type, frame.Data)
		require.NoError(t, err, "frame %s", frame.Data)
		decoded = append(decoded, event)
	}
	if err := <-errs; err != nil {
		return nil, err
	}
	require.NoError(t, events.ValidateSequence(decoded))
	c.messages = input.Messages
	for _, event := range decoded {
		c.apply(event)
	}
	return decoded, nil
}

// apply updates the client's state as the reference client does.
func (c *referenceClient) apply(event events.Event) {
	switch e := event.(type) {
	case *events.TextMessageStartEvent:
		c.messages = append(c.messages, types.Message{ID: e.MessageID, Role: types.RoleAssistant})
	case *events.TextMessageContentEvent:
		if i := c.message(e.MessageID); i >= 0 {
			content, _ := c.messages[i].ContentString()
			c.messages[i].Content = content + e.Delta
		}
	case *events.ToolCallStartEvent:
		c.started = append(c.started, e.ToolCallID)
		// Without a parent, the call gets an assistant message of its own.
		c.messages = append(c.messages, types.Message{ID: e.ToolCallID, Role: types.RoleAssistant, ToolCalls: []types.ToolCall{{
			ID: e.ToolCallID, Type: "function", Function: types.FunctionCall{Name: e.ToolCallName},
		}}})
	case *events.ToolCallArgsEvent:
		if i := c.message(e.ToolCallID); i >= 0 {
			c.messages[i].ToolCalls[0].Function.Arguments += e.Delta
		}
	case *events.ToolCallResultEvent:
		c.addResult(types.Message{ID: e.MessageID, Role: types.RoleTool, Content: e.Content, ToolCallID: e.ToolCallID})
	case *events.RunFinishedEvent:
		c.pendingInterrupts, c.listed = nil, nil
		if e.Outcome != nil && e.Outcome.Type == events.RunFinishedOutcomeTypeInterrupt {
			c.pendingInterrupts = e.Outcome.Interrupts
		}
		if e.Outcome != nil {
			c.listed = e.Outcome.PendingToolCallIDs
		}
	}
}

func (c *referenceClient) message(id string) int {
	return slices.IndexFunc(c.messages, func(m types.Message) bool { return m.ID == id })
}

// answer adds the application's result of a frontend call.
func (c *referenceClient) answer(toolCallID, content string) {
	c.addResult(types.Message{ID: toolCallID + "-answer", Role: types.RoleTool, Content: content, ToolCallID: toolCallID})
}

// addResult places a tool result after the message of its call, as
// @ag-ui/client does: not necessarily at the end of the history.
func (c *referenceClient) addResult(result types.Message) {
	c.answered[result.ToolCallID] = true
	at := len(c.messages)
	if i := slices.IndexFunc(c.messages, func(m types.Message) bool {
		return slices.ContainsFunc(m.ToolCalls, func(tc types.ToolCall) bool { return tc.ID == result.ToolCallID })
	}); i >= 0 {
		at = i + 1
	}
	c.messages = slices.Insert(c.messages, at, result)
}

func (c *referenceClient) pendingToolCalls() []string {
	if len(c.listed) > 0 {
		return slices.DeleteFunc(slices.Clone(c.listed), func(id string) bool { return c.answered[id] })
	}
	var pending []string
	for _, id := range c.started {
		if !c.answered[id] {
			pending = append(pending, id)
		}
	}
	return pending
}

// Past expiresAt the reference client can only cancel the interrupt: the
// server must accept that, answer the call it left pending and take the new
// message, or the thread is stuck for that client.
func TestInterop_ReferenceClientMovesPastAnExpiredInterrupt(t *testing.T) {
	t.Parallel()

	var executions atomic.Int32
	prov := script(toolCall("lookup", `{"city":"Paris"}`), text("Still here"))
	server := approvalServer(t, prov, session.NewInMemorySessionStore(), echoTool(&executions))
	client := newReferenceClient(t, server.url)

	history := []types.Message{{ID: "u1", Role: types.RoleUser, Content: "Weather?"}}
	_, err := client.run(types.RunAgentInput{ThreadID: "thread-1", RunID: "run-1", Messages: history})
	require.NoError(t, err)
	require.Len(t, client.pendingInterrupts, 1)
	id := client.pendingInterrupts[0].ID
	assert.Equal(t, "server", client.pendingInterrupts[0].Metadata[toolExecutionKey])

	later := time.Now().Add(defaultApprovalTTL + time.Minute)
	server.srv.approvals.evictExpired(later)
	client.now = later

	history = append(history,
		types.Message{ID: "a1", Role: types.RoleAssistant, ToolCalls: []types.ToolCall{{
			ID: "call-1", Type: "function", Function: types.FunctionCall{Name: "lookup", Arguments: `{"city":"Paris"}`},
		}}},
		types.Message{ID: "u2", Role: types.RoleUser, Content: "Still there?"},
	)
	_, err = client.run(types.RunAgentInput{ThreadID: "thread-1", RunID: "run-2", Messages: history})
	require.Error(t, err, "the client sends nothing that leaves the interrupt uncovered")
	_, err = client.run(types.RunAgentInput{
		ThreadID: "thread-1", RunID: "run-2", Messages: history,
		Resume: []types.ResumeEntry{{InterruptID: id, Status: types.ResumeStatusResolved, Payload: map[string]any{"decision": "approve"}}},
	})
	require.Error(t, err, "the client does not answer an expired interrupt")

	resumed, err := client.run(types.RunAgentInput{
		ThreadID: "thread-1", RunID: "run-2", Messages: history,
		Resume: []types.ResumeEntry{{InterruptID: id, Status: types.ResumeStatusCancelled}},
	})
	require.NoError(t, err)
	result, ok := resumed[1].(*events.ToolCallResultEvent)
	require.True(t, ok, "%T", resumed[1])
	assert.Equal(t, "call-1", result.ToolCallID)
	assert.Equal(t, abandonedToolResult, result.Content)
	done, ok := resumed[len(resumed)-1].(*events.RunFinishedEvent)
	require.True(t, ok)
	assert.Nil(t, done.Outcome)

	assert.Empty(t, client.pendingInterrupts)
	assert.Empty(t, client.pendingToolCalls())
	assert.Zero(t, executions.Load())
	assert.Equal(t, 2, prov.callCount())
	assert.Equal(t, "assistant: Still here", server.transcript(t)[len(server.transcript(t))-1])
}

var sdkPickDate = types.Tool{
	Name:        "pick_date",
	Description: "Ask the user for a date",
	Parameters:  map[string]any{"type": "object", "properties": map[string]any{"after": map[string]any{"type": "string"}}},
}

// The reference client runs a frontend call next to a server call: it
// learns which call is its own from RUN_FINISHED, and the history it builds
// with the answer is accepted as is.
func TestInterop_ReferenceClientAnswersAFrontendCall(t *testing.T) {
	t.Parallel()

	var executions atomic.Int32
	prov := script(calls(call("c1", "pick_date", `{}`), call("c2", "lookup", `{}`)), text("Booked"))
	server := startServer(t, singleAgentTeam(prov, dagent.WithTools(echoTool(&executions))), session.NewInMemorySessionStore(), RunOptions{})
	client := newReferenceClient(t, server.url)

	offered := []types.Tool{sdkPickDate}
	history := []types.Message{{ID: "u1", Role: types.RoleUser, Content: "Book"}}
	_, err := client.run(types.RunAgentInput{ThreadID: "thread-1", RunID: "run-1", Messages: history, Tools: offered})
	require.NoError(t, err)
	assert.Equal(t, []string{"c1"}, client.pendingToolCalls())
	assert.EqualValues(t, 1, executions.Load())

	client.answer("c1", "2026-12-25")
	assert.Empty(t, client.pendingToolCalls())
	_, err = client.run(types.RunAgentInput{ThreadID: "thread-1", RunID: "run-2", Messages: client.messages, Tools: offered})
	require.NoError(t, err)
	assert.Empty(t, client.pendingToolCalls())
	assert.ElementsMatch(t, []string{"c1: 2026-12-25", "c2: sunny"}, prov.toolResults(1))
	assert.Equal(t, "Booked", lastContent(t, client.messages))
	assert.EqualValues(t, 1, executions.Load())

	// The whole history again has nothing new.
	_, err = client.run(types.RunAgentInput{ThreadID: "thread-1", RunID: "run-3", Messages: client.messages, Tools: offered})
	require.ErrorContains(t, err, "400")
	assert.Equal(t, 2, prov.callCount())
}

// The model reuses a call ID in later runs: @ag-ui/client merges a call into
// an earlier message with the same ID, so wire IDs are unique on the thread.
func TestInterop_ReusedCallIDAcrossRuns(t *testing.T) {
	t.Parallel()

	pick := calls(call("c1", "pick_date", `{}`))
	for name, tc := range map[string]struct {
		prov     *scriptedProvider
		newTurns bool
	}{
		"same turn": {script(pick, pick, pick, text("Booked")), false},
		"new turns": {script(pick, text("Booked"), pick, text("Booked"), pick, text("Booked")), true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			server := startServer(t, singleAgentTeam(tc.prov), session.NewInMemorySessionStore(), RunOptions{})
			client := newReferenceClient(t, server.url)
			offered := []types.Tool{sdkPickDate}
			client.messages = []types.Message{{ID: "u1", Role: types.RoleUser, Content: "Book"}}

			var pending, answers []string
			for run := 1; len(answers) < 3; run++ {
				require.LessOrEqual(t, run, 6, "pending %v", pending)
				_, err := client.run(types.RunAgentInput{ThreadID: "thread-1", RunID: fmt.Sprintf("run-%d", run), Messages: client.messages, Tools: offered})
				require.NoError(t, err)
				ids := client.pendingToolCalls()
				if len(ids) == 0 {
					require.True(t, tc.newTurns)
					client.messages = append(client.messages, types.Message{ID: fmt.Sprintf("u%d", run+1), Role: types.RoleUser, Content: "Again"})
					continue
				}
				require.Len(t, ids, 1)
				pending = append(pending, ids[0])
				answers = append(answers, fmt.Sprintf("c1: answer-%d", len(answers)+1))
				client.answer(ids[0], fmt.Sprintf("answer-%d", len(answers)))
			}
			_, err := client.run(types.RunAgentInput{ThreadID: "thread-1", RunID: "run-last", Messages: client.messages, Tools: offered})
			require.NoError(t, err)

			assert.Equal(t, []string{"c1", "c1-2", "c1-3"}, pending)
			assert.Equal(t, answers, tc.prov.toolResults(tc.prov.callCount()-1))
			assert.Equal(t, "Booked", lastContent(t, client.messages))
		})
	}
}

func lastContent(t *testing.T, messages []types.Message) string {
	t.Helper()
	require.NotEmpty(t, messages)
	content, _ := messages[len(messages)-1].ContentString()
	return content
}

// The SDK decodes the outcome a frontend call ends a run with, and the
// sequence passes its validator.
func TestInterop_SDKClientDecodesPendingToolCalls(t *testing.T) {
	t.Parallel()

	prov := script(toolCall("pick_date", `{"after":"today"}`), text("Booked"))
	server := startServer(t, singleAgentTeam(prov), session.NewInMemorySessionStore(), RunOptions{})
	client := newReferenceClient(t, server.url)

	decoded, err := client.run(types.RunAgentInput{
		ThreadID: "thread-1", RunID: "run-1", Tools: []types.Tool{sdkPickDate},
		Messages: []types.Message{{ID: "u1", Role: types.RoleUser, Content: "Book"}},
	})
	require.NoError(t, err)
	finished, ok := decoded[len(decoded)-1].(*events.RunFinishedEvent)
	require.True(t, ok)
	require.NotNil(t, finished.Outcome)
	assert.Equal(t, events.RunFinishedOutcomeTypeSuccess, finished.Outcome.Type)
	assert.Equal(t, []string{"call-1"}, finished.Outcome.PendingToolCallIDs)
	assert.False(t, slices.ContainsFunc(decoded, func(e events.Event) bool { return e.Type() == events.EventTypeToolCallResult }))
}
