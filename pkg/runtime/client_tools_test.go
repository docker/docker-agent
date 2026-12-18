package runtime

import (
	"context"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/team"
	"github.com/docker/docker-agent/pkg/tools"
)

// clientToolsProvider is a queueProvider that keeps what each call was sent.
type clientToolsProvider struct {
	queueProvider

	mu       sync.Mutex
	requests [][]chat.Message
	offered  [][]tools.Tool
}

func (p *clientToolsProvider) CreateChatCompletionStream(ctx context.Context, msgs []chat.Message, ts []tools.Tool) (chat.MessageStream, error) {
	p.mu.Lock()
	p.requests = append(p.requests, msgs)
	p.offered = append(p.offered, ts)
	p.mu.Unlock()
	return p.queueProvider.CreateChatCompletionStream(ctx, msgs, ts)
}

// A turn that calls a client tool and a server tool runs the server tool,
// records no result for the client call and stops for the client to answer;
// the next run sends the model the answer it was given.
func TestRunStream_ClientToolCallsEndTheRun(t *testing.T) {
	t.Parallel()

	ran := 0
	serverTool := tools.Tool{
		Name:       "lookup",
		Parameters: map[string]any{"type": "object"},
		Handler: func(context.Context, tools.ToolCall, tools.Runtime) (*tools.ToolCallResult, error) {
			ran++
			return tools.ResultSuccess("found"), nil
		},
	}
	prov := &clientToolsProvider{queueProvider: queueProvider{id: "test/mock-model", streams: []chat.MessageStream{
		newStreamBuilder().
			AddToolCallName("c1", "pick_date").AddToolCallArguments("c1", `{}`).
			AddToolCallName("s1", "lookup").AddToolCallArguments("s1", `{}`).
			AddToolCallStopWithUsage(1, 1).Build(),
		newStreamBuilder().AddContent("done").AddStopWithUsage(1, 1).Build(),
	}}}
	root := agent.New("root", "test", agent.WithModel(prov),
		agent.WithToolSets(newStubToolSet(nil, []tools.Tool{serverTool}, nil)))
	rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root)), WithSessionCompaction(false), WithModelStore(mockModelStore{}))
	require.NoError(t, err)

	sess := session.New(session.WithUserMessage("when?"))
	sess.NonInteractive = true
	sess.ToolsApproved = true
	sess.ClientTools = []tools.Tool{
		{Name: "pick_date", Description: "Ask the user for a date"},
		{Name: "lookup", Description: "shadowed by the agent tool"},
	}

	var stopped *StreamStoppedEvent
	var clientCalls []string
	for ev := range rt.RunStream(t.Context(), sess) {
		switch e := ev.(type) {
		case *ErrorEvent:
			t.Fatalf("unexpected error event: %s", e.Error)
		case *ToolCallEvent:
			if e.ToolDefinition.ClientExecuted {
				clientCalls = append(clientCalls, e.ToolCall.ID)
			}
		case *ToolCallResponseEvent:
			assert.NotEqual(t, "c1", e.ToolCallID, "the client answers its call")
		case *StreamStoppedEvent:
			stopped = e
		}
	}

	require.NotNil(t, stopped)
	assert.Equal(t, TurnEndReasonClientToolCalls, stopped.Reason)
	assert.Equal(t, []string{"c1"}, clientCalls)
	assert.Equal(t, 1, ran, "the server tool of the batch runs")
	require.Len(t, prov.offered, 1)
	assert.Equal(t, []string{"lookup", "pick_date"}, toolNames(prov.offered[0]))
	assert.NotNil(t, prov.offered[0][0].Handler, "the agent tool keeps its name")
	assert.Equal(t, map[string]any{"type": "object", "properties": map[string]any{}}, prov.offered[0][1].Parameters)

	var results []string
	for _, m := range sess.GetAllMessages() {
		if m.Message.Role == chat.MessageRoleTool {
			results = append(results, m.Message.ToolCallID)
		}
	}
	assert.Equal(t, []string{"s1"}, results)

	sess.AddMessage(session.NewAgentMessage("root", &chat.Message{
		Role: chat.MessageRoleTool, ToolCallID: "c1", Content: "2026-12-25",
	}))
	for ev := range rt.RunStream(t.Context(), sess) {
		if e, ok := ev.(*StreamStoppedEvent); ok {
			stopped = e
		}
	}
	assert.Equal(t, TurnEndReasonNormal, stopped.Reason)
	require.Len(t, prov.requests, 2)
	var answer *chat.Message
	for i, m := range prov.requests[1] {
		if m.Role == chat.MessageRoleTool && m.ToolCallID == "c1" {
			answer = &prov.requests[1][i]
		}
		assert.NotEqual(t, "No result provided", m.Content)
	}
	require.NotNil(t, answer)
	assert.Equal(t, "2026-12-25", answer.Content)
}

// Client tools are offered to the session they were given to only.
func TestClientTools_NotOfferedToSubSessions(t *testing.T) {
	t.Parallel()

	parent := session.New()
	parent.ClientTools = []tools.Tool{{Name: "pick_date"}}
	child := session.New(session.WithParentID(parent.ID))
	assert.Empty(t, child.ClientTools)
	assert.Empty(t, appendClientTools(nil, child.ClientTools))
}
