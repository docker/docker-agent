package messages

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tools"
	filesystem "github.com/docker/docker-agent/pkg/tools/builtin/filesystem/types"
	"github.com/docker/docker-agent/pkg/tui/animation"
	"github.com/docker/docker-agent/pkg/tui/components/reasoningblock"
	"github.com/docker/docker-agent/pkg/tui/components/tool"
	"github.com/docker/docker-agent/pkg/tui/components/tool/editfile"
	"github.com/docker/docker-agent/pkg/tui/core/layout"
	"github.com/docker/docker-agent/pkg/tui/service"
	"github.com/docker/docker-agent/pkg/tui/types"
)

func TestLoadFromSessionReusedToolID(t *testing.T) {
	t.Parallel()
	for _, reasoning := range []string{"", "thinking"} {
		t.Run("reasoning="+reasoning, func(t *testing.T) {
			t.Parallel()
			sess := session.New()
			sess.AddMessage(session.UserMessage("Look up both cities"))
			addLookup := func(city, output string, failed bool) {
				sess.AddMessage(session.NewAgentMessage("root", &chat.Message{
					Role: chat.MessageRoleAssistant, ReasoningContent: reasoning,
					ToolCalls:       []tools.ToolCall{{ID: "call_0", Function: tools.FunctionCall{Name: "lookup", Arguments: `{"city":"` + city + `"}`}}},
					ToolDefinitions: []tools.Tool{{Name: "lookup"}},
				}))
				sess.AddMessage(session.NewAgentMessage("root", &chat.Message{
					Role: chat.MessageRoleTool, ToolCallID: "call_0", IsError: failed,
					Content: output, ToolResultMeta: city,
				}))
			}
			addLookup("A", "ACTUAL1", true)
			addLookup("B", "ACTUAL2", false)

			calls := make(map[string]*types.Message)
			registry := tool.NewRegistry()
			registry.Register("lookup", func(_ *animation.Runtime, msg *types.Message, _ service.SessionStateReader) layout.Model {
				calls[msg.ToolCall.Function.Arguments] = msg
				return nil
			})
			state := &service.SessionState{}
			state.SetExpandThinking(true)
			m := NewScrollableView(animation.NewRuntime(), 80, 24, state, WithToolRenderers(registry)).(*model)
			m.LoadFromSession(sess, nil)
			if reasoning != "" {
				require.Len(t, m.views, 2)
				assert.Equal(t, 2, m.views[1].(*reasoningblock.Model).ToolCount())
			} else {
				assert.Equal(t, 2, m.MessageTypeCount(types.MessageTypeToolCall))
			}
			requireWorkBefore(t, m, "city=A", "ACTUAL1", "city=B", "ACTUAL2")

			m.AddUserMessage("Look up another city")
			call := tools.ToolCall{ID: "call_0", Function: tools.FunctionCall{Name: "lookup", Arguments: `{"city":"C"}`}}
			m.AddOrUpdateToolCall("root", call, tools.Tool{Name: "lookup"}, types.ToolStatusRunning)
			m.AppendToolOutput(&runtime.ToolCallOutputEvent{ToolCallID: call.ID, Output: "progress"})
			assert.Equal(t, "progress", m.lastMessage().Content)
			m.AddToolResult(&runtime.ToolCallResponseEvent{
				ToolCallID: call.ID, Response: "ACTUAL3", Result: tools.ResultSuccess("ACTUAL3"),
			}, types.ToolStatusCompleted)
			requireWorkBefore(t, m, "city=A", "ACTUAL1", "city=B", "ACTUAL2", "city=C", "ACTUAL3")

			first, second := calls[`{"city":"A"}`], calls[`{"city":"B"}`]
			require.NotNil(t, first)
			require.NotNil(t, second)
			assert.Equal(t, "call_0", first.ToolCall.ID)
			assert.Equal(t, "call_0", second.ToolCall.ID)
			assert.Equal(t, types.ToolStatusError, first.ToolStatus)
			assert.Equal(t, types.ToolStatusCompleted, second.ToolStatus)
			assert.Equal(t, &tools.ToolCallResult{IsError: true, Meta: "A"}, first.ToolResult)
			assert.Equal(t, &tools.ToolCallResult{Meta: "B"}, second.ToolResult)
		})
	}
}

func TestLoadFromSessionToolResultBoundaries(t *testing.T) {
	t.Parallel()
	sess := session.New()
	result := func(id, content string) *session.Message {
		return session.NewAgentMessage("root", &chat.Message{Role: chat.MessageRoleTool, ToolCallID: id, Content: content})
	}
	sess.AddMessage(result("missing", "orphan"))
	sess.AddMessage(session.NewAgentMessage("root", &chat.Message{
		Role: chat.MessageRoleAssistant, ToolCalls: []tools.ToolCall{{ID: "missing"}, {ID: "reused"}},
	}))
	child := session.New()
	child.AddMessage(result("missing", "child result"))
	sess.AddSubSession(child)
	sess.AddMessage(session.UserMessage("next turn"))
	sess.AddMessage(result("missing", "late orphan"))
	sess.AddMessage(session.NewAgentMessage("root", &chat.Message{
		Role: chat.MessageRoleAssistant, ToolCalls: []tools.ToolCall{{ID: "other"}},
	}))
	sess.AddMessage(session.NewAgentMessage("root", &chat.Message{
		Role: chat.MessageRoleAssistant, ToolCalls: []tools.ToolCall{{ID: "reused"}, {ID: "other"}, {ID: "reused"}},
	}))
	sess.AddMessage(result("other", "other result"))
	sess.AddMessage(result("reused", "first"))
	sess.AddMessage(result("reused", "second"))
	sess.AddMessage(result("reused", "extra"))

	m := newCompactParityModel(t)
	m.LoadFromSession(sess, nil)
	require.Len(t, m.messages, 7)
	assert.Nil(t, m.messages[0].ToolResult)
	assert.Nil(t, m.messages[1].ToolResult)
	assert.Nil(t, m.messages[3].ToolResult)
	assert.Equal(t, "first", m.messages[4].Content)
	assert.Equal(t, "other result", m.messages[5].Content)
	assert.Equal(t, "second", m.messages[6].Content)
}

func TestLoadFromSessionRestoresToolResultMeta(t *testing.T) {
	t.Parallel()
	for _, reasoning := range []string{"", "thinking"} {
		t.Run("reasoning="+reasoning, func(t *testing.T) {
			t.Parallel()
			meta, err := filesystem.NewEditFileMeta("gone.txt", "before\n", "after\n")
			require.NoError(t, err)
			sess := &session.Session{Messages: []session.Item{
				session.NewMessageItem(&session.Message{AgentName: "root", Message: chat.Message{
					Role:             chat.MessageRoleAssistant,
					ReasoningContent: reasoning,
					ToolCalls:        []tools.ToolCall{{ID: "edit", Function: tools.FunctionCall{Name: "edit_file", Arguments: `{"path":"gone.txt"}`}}},
					ToolDefinitions:  []tools.Tool{{Name: "edit_file"}},
				}}),
				session.NewMessageItem(&session.Message{AgentName: "root", Message: chat.Message{
					Role: chat.MessageRoleTool, ToolCallID: "edit", Content: "post-edit failed", IsError: true, ToolResultMeta: meta,
				}}),
			}}
			data, err := json.Marshal(sess)
			require.NoError(t, err)
			var restored session.Session
			require.NoError(t, json.Unmarshal(data, &restored))
			registry := tool.NewRegistry()
			var captured *types.Message
			registry.Register("edit_file", func(_ *animation.Runtime, msg *types.Message, _ service.SessionStateReader) layout.Model {
				captured = msg
				return editfile.New(animation.NewRuntime(), msg, service.StaticSessionState{})
			})
			m := NewScrollableView(animation.NewRuntime(), 120, 30, &service.SessionState{}, WithToolRenderers(registry)).(*model)
			m.LoadFromSession(&restored, nil)
			if reasoning != "" {
				// Restored reasoning blocks create tool views lazily.
				block := m.views[0].(*reasoningblock.Model)
				block.View()
			}
			require.NotNil(t, captured)
			require.NotNil(t, captured.ToolResult)
			decoded, ok := filesystem.DecodeEditFileMeta(captured.ToolResult.Meta)
			require.True(t, ok)
			assert.Equal(t, meta, decoded)
			assert.Equal(t, types.ToolStatusError, captured.ToolStatus)
		})
	}
}
