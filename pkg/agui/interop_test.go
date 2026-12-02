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
		Payload: types.RunAgentInput{
			ThreadID: "thread-1",
			RunID:    "run-1",
			Messages: []types.Message{{ID: "u1", Role: types.RoleUser, Content: "Research this"}},
		},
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
		frames, errs, err := client.Stream(sse.StreamOptions{Context: t.Context(), Payload: input})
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
// tool calls across runs as that client does: started without a result.
type referenceClient struct {
	t      *testing.T
	client *sse.Client
	// now is the client's clock, which judges expiresAt.
	now               time.Time
	pendingInterrupts []types.Interrupt
	started           []string
	answered          map[string]bool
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
	frames, errs, err := c.client.Stream(sse.StreamOptions{Context: t.Context(), Payload: input})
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
	if err := <-errs; err != nil {
		return nil, err
	}
	require.NoError(t, events.ValidateSequence(decoded))
	for _, event := range decoded {
		switch e := event.(type) {
		case *events.ToolCallStartEvent:
			c.started = append(c.started, e.ToolCallID)
		case *events.ToolCallResultEvent:
			c.answered[e.ToolCallID] = true
		case *events.RunFinishedEvent:
			c.pendingInterrupts = nil
			if e.Outcome != nil && e.Outcome.Type == events.RunFinishedOutcomeTypeInterrupt {
				c.pendingInterrupts = e.Outcome.Interrupts
			}
		}
	}
	return decoded, nil
}

func (c *referenceClient) pendingToolCalls() []string {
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
