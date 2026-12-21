package chats

import (
	"context"
	"io"
	"sync"
	"testing"

	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/model/provider/base"
	"github.com/docker/docker-agent/pkg/modelsdev"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/runtime/toolexec"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/team"
	"github.com/docker/docker-agent/pkg/tools"
)

// A client tool with no safety annotations goes through the real runtime
// under the serve default policy: the client gets the call, and the agent
// gets its result.
func TestClientToolRunsUnderTheDefaultPolicy(t *testing.T) {
	clients := []ahptypes.SessionActiveClient{{ClientId: clientID, Tools: []ahptypes.ToolDefinition{{Name: "pick_color"}}}}
	var calls clientCalls
	calls.setActive(clients)

	model := &toolCallModel{tool: "pick_color"}
	rt, err := runtime.NewLocalRuntime(t.Context(), team.New(team.WithAgents(agent.New("root", "test", agent.WithModel(model)))),
		runtime.WithSessionCompaction(false), runtime.WithModelStore(unpriced{}),
		runtime.WithToolApproval(toolexec.ClientExecutedApproval))
	require.NoError(t, err)
	t.Cleanup(func() { _ = rt.Close() })

	sess := session.New(session.WithUserMessage("pick one"), session.WithSafetyPolicy(session.SafetyPolicyRestricted))
	sess.ClientTools = clientToolList(clients, &calls)
	sess.NonInteractive, sess.ToolApproval = true, true

	var output string
	var stopped *runtime.StreamStoppedEvent
	for event := range rt.RunStream(t.Context(), sess) {
		switch e := event.(type) {
		case *runtime.ToolCallEvent:
			calls.deliver(e.ToolCall.ID, &tools.ToolCallResult{Output: "blue"})
		case *runtime.ToolCallResponseEvent:
			assert.False(t, e.Result.IsError, e.Response)
			output = e.Response
		case *runtime.StreamStoppedEvent:
			stopped = e
		case *runtime.ErrorEvent:
			t.Fatal(e.Error)
		}
	}

	assert.Equal(t, "blue", output)
	require.NotNil(t, stopped)
	assert.Equal(t, runtime.TurnEndReasonNormal, stopped.Reason)
	assert.Equal(t, "blue", model.toolResult())
}

type unpriced struct{ runtime.ModelStore }

func (unpriced) GetModel(context.Context, modelsdev.ID) (*modelsdev.Model, error) { return nil, nil }

// toolCallModel calls tool, then ends the turn once it has the result.
type toolCallModel struct {
	tool string

	mu     sync.Mutex
	result *string
}

func (m *toolCallModel) ID() modelsdev.ID        { return modelsdev.NewID("test", "mock-model") }
func (m *toolCallModel) BaseConfig() base.Config { return base.Config{} }
func (m *toolCallModel) MaxTokens() int          { return 0 }

func (m *toolCallModel) toolResult() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.result == nil {
		return ""
	}
	return *m.result
}

func (m *toolCallModel) CreateChatCompletionStream(_ context.Context, messages []chat.Message, _ []tools.Tool) (chat.MessageStream, error) {
	for _, msg := range messages {
		if msg.Role == chat.MessageRoleTool {
			m.mu.Lock()
			m.result = &msg.Content
			m.mu.Unlock()
			return &modelStream{responses: []chat.MessageStreamResponse{
				{Choices: []chat.MessageStreamChoice{{Delta: chat.MessageDelta{Content: "done"}}}},
				{Choices: []chat.MessageStreamChoice{{FinishReason: chat.FinishReasonStop}}, Usage: &chat.Usage{InputTokens: 1, OutputTokens: 1}},
			}}, nil
		}
	}
	return &modelStream{responses: []chat.MessageStreamResponse{
		{Choices: []chat.MessageStreamChoice{{Delta: chat.MessageDelta{ToolCalls: []tools.ToolCall{{
			ID: "c1", Type: "function", Function: tools.FunctionCall{Name: m.tool, Arguments: "{}"},
		}}}}}},
		{Choices: []chat.MessageStreamChoice{{FinishReason: chat.FinishReasonToolCalls}}, Usage: &chat.Usage{InputTokens: 1, OutputTokens: 1}},
	}}, nil
}

type modelStream struct{ responses []chat.MessageStreamResponse }

func (s *modelStream) Recv() (chat.MessageStreamResponse, error) {
	if len(s.responses) == 0 {
		return chat.MessageStreamResponse{}, io.EOF
	}
	r := s.responses[0]
	s.responses = s.responses[1:]
	return r, nil
}

func (s *modelStream) Close() {}
