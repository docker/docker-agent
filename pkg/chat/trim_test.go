package chat

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/docker/docker-agent/pkg/tools"
)

func TestTrimMessagesPreservesSystemMessages(t *testing.T) {
	t.Parallel()

	messages := []Message{
		{Role: MessageRoleSystem, Content: "System instruction 1"},
		{Role: MessageRoleSystem, Content: "System instruction 2"},
		{Role: MessageRoleUser, Content: "User message 1"},
		{Role: MessageRoleAssistant, Content: "Assistant response 1"},
		{Role: MessageRoleSystem, Content: "Tool instruction"},
		{Role: MessageRoleUser, Content: "User message 2"},
		{Role: MessageRoleAssistant, Content: "Assistant response 2"},
		{Role: MessageRoleUser, Content: "User message 3"},
		{Role: MessageRoleAssistant, Content: "Assistant response 3"},
	}

	trimmed := TrimMessages(messages, 1)

	// Count message types
	systemCount := 0
	userCount := 0
	for _, msg := range trimmed {
		if msg.Role == MessageRoleSystem {
			systemCount++
		}
		if msg.Role == MessageRoleUser {
			userCount++
		}
	}

	// All system messages should be preserved
	assert.Equal(t, 3, systemCount, "All system messages should be preserved")
	// All user messages should be preserved even with maxItems=1
	assert.Equal(t, 3, userCount, "All user messages should be preserved")
}

func TestTrimMessagesConversationLimit(t *testing.T) {
	t.Parallel()

	messages := []Message{
		{Role: MessageRoleSystem, Content: "System prompt"},
		{Role: MessageRoleUser, Content: "Message 1"},
		{Role: MessageRoleAssistant, Content: "Response 1"},
		{Role: MessageRoleUser, Content: "Message 2"},
		{Role: MessageRoleAssistant, Content: "Response 2"},
		{Role: MessageRoleUser, Content: "Message 3"},
		{Role: MessageRoleAssistant, Content: "Response 3"},
		{Role: MessageRoleUser, Content: "Message 4"},
		{Role: MessageRoleAssistant, Content: "Response 4"},
	}

	// 8 conversation messages: 4 user + 4 assistant
	// User messages are always protected, so only assistant messages can be trimmed.
	testCases := []struct {
		limit                int
		expectedSystem       int
		expectedUser         int
		expectedConversation int // total non-system
	}{
		// limit=2: need to remove 6 of 8, but 4 are protected users → only 4 assistants removable → remove 4
		{limit: 2, expectedSystem: 1, expectedUser: 4, expectedConversation: 4},
		// limit=4: need to remove 4 of 8, 4 are protected → remove all 4 assistants
		{limit: 4, expectedSystem: 1, expectedUser: 4, expectedConversation: 4},
		// limit=8: no trimming needed (8 <= 8)
		{limit: 8, expectedSystem: 1, expectedUser: 4, expectedConversation: 8},
		// limit=100: no trimming needed
		{limit: 100, expectedSystem: 1, expectedUser: 4, expectedConversation: 8},
	}

	for _, tc := range testCases {
		t.Run(fmt.Sprintf("limit_%d", tc.limit), func(t *testing.T) {
			trimmed := TrimMessages(messages, tc.limit)

			systemCount := 0
			userCount := 0
			conversationCount := 0
			for _, msg := range trimmed {
				switch msg.Role {
				case MessageRoleSystem:
					systemCount++
				case MessageRoleUser:
					userCount++
					conversationCount++
				default:
					conversationCount++
				}
			}

			assert.Equal(t, tc.expectedSystem, systemCount, "System message count")
			assert.Equal(t, tc.expectedUser, userCount, "User messages should always be preserved")
			assert.Equal(t, tc.expectedConversation, conversationCount, "Conversation message count")
		})
	}
}

func TestTrimMessagesWithToolCallsPreservation(t *testing.T) {
	t.Parallel()

	messages := []Message{
		{Role: MessageRoleSystem, Content: "System prompt"},
		{Role: MessageRoleUser, Content: "Old message"},
		{
			Role:    MessageRoleAssistant,
			Content: "Old response with tool",
			ToolCalls: []tools.ToolCall{
				{ID: "old_tool_1", Function: tools.FunctionCall{Name: "test"}},
			},
		},
		{
			Role:       MessageRoleTool,
			Content:    "Old tool result",
			ToolCallID: "old_tool_1",
		},
		{Role: MessageRoleUser, Content: "Recent message"},
		{
			Role:    MessageRoleAssistant,
			Content: "Recent response with tool",
			ToolCalls: []tools.ToolCall{
				{ID: "recent_tool_1", Function: tools.FunctionCall{Name: "test"}},
			},
		},
		{
			Role:       MessageRoleTool,
			Content:    "Recent tool result",
			ToolCallID: "recent_tool_1",
		},
	}

	// Limit to 3 conversation messages
	trimmed := TrimMessages(messages, 3)

	toolCallIDs := make(map[string]bool)
	for _, msg := range trimmed {
		if msg.Role == MessageRoleAssistant {
			for _, tc := range msg.ToolCalls {
				toolCallIDs[tc.ID] = true
			}
		}
	}

	for _, msg := range trimmed {
		if msg.Role == MessageRoleTool {
			assert.True(t, toolCallIDs[msg.ToolCallID],
				"Tool result should have a corresponding tool call")
		}
	}

	// Both user messages should be preserved
	userMessages := 0
	for _, msg := range trimmed {
		if msg.Role == MessageRoleUser {
			userMessages++
		}
	}
	assert.Equal(t, 2, userMessages, "Both user messages should be preserved")
}

func TestTrimMessagesPreservesUserMessagesInAgenticLoop(t *testing.T) {
	t.Parallel()

	// Simulate a single-turn agentic loop: one user message followed by many tool calls
	messages := []Message{
		{Role: MessageRoleSystem, Content: "System prompt"},
		{Role: MessageRoleUser, Content: "Analyze MR #123 and build an integration plan"},
	}

	for i := range 30 {
		toolID := fmt.Sprintf("tool_%d", i)
		messages = append(messages, Message{
			Role:    MessageRoleAssistant,
			Content: fmt.Sprintf("Calling tool %d", i),
			ToolCalls: []tools.ToolCall{
				{ID: toolID, Function: tools.FunctionCall{Name: "shell"}},
			},
		}, Message{
			Role:       MessageRoleTool,
			Content:    fmt.Sprintf("Tool result %d", i),
			ToolCallID: toolID,
		})
	}

	// 61 conversation messages (1 user + 30 assistant + 30 tool), limit to 30
	trimmed := TrimMessages(messages, 30)

	// The user message must survive
	var userMessages []string
	for _, msg := range trimmed {
		if msg.Role == MessageRoleUser {
			userMessages = append(userMessages, msg.Content)
		}
	}

	assert.Len(t, userMessages, 1, "User message must be preserved")
	assert.Equal(t, "Analyze MR #123 and build an integration plan", userMessages[0])

	// Tool call consistency: every tool result must have a matching assistant tool call
	toolCallIDs := make(map[string]bool)
	for _, msg := range trimmed {
		if msg.Role == MessageRoleAssistant {
			for _, tc := range msg.ToolCalls {
				toolCallIDs[tc.ID] = true
			}
		}
	}
	for _, msg := range trimmed {
		if msg.Role == MessageRoleTool {
			assert.True(t, toolCallIDs[msg.ToolCallID],
				"Tool result %s should have a corresponding assistant tool call", msg.ToolCallID)
		}
	}
}

func TestTrimMessagesPreservesAllUserMessages(t *testing.T) {
	t.Parallel()

	// Multiple user messages interspersed with tool calls
	messages := []Message{
		{Role: MessageRoleSystem, Content: "System prompt"},
		{Role: MessageRoleUser, Content: "First request"},
	}

	for i := range 10 {
		toolID := fmt.Sprintf("tool_%d", i)
		messages = append(messages, Message{
			Role:      MessageRoleAssistant,
			ToolCalls: []tools.ToolCall{{ID: toolID}},
		}, Message{
			Role:       MessageRoleTool,
			Content:    fmt.Sprintf("result %d", i),
			ToolCallID: toolID,
		})
	}

	messages = append(messages, Message{Role: MessageRoleUser, Content: "Follow-up request"})

	for i := 10; i < 20; i++ {
		toolID := fmt.Sprintf("tool_%d", i)
		messages = append(messages, Message{
			Role:      MessageRoleAssistant,
			ToolCalls: []tools.ToolCall{{ID: toolID}},
		}, Message{
			Role:       MessageRoleTool,
			Content:    fmt.Sprintf("result %d", i),
			ToolCallID: toolID,
		})
	}

	// 42 conversation messages (2 user + 20 assistant + 20 tool), limit to 10
	trimmed := TrimMessages(messages, 10)

	var userContents []string
	for _, msg := range trimmed {
		if msg.Role == MessageRoleUser {
			userContents = append(userContents, msg.Content)
		}
	}

	assert.Len(t, userContents, 2, "Both user messages must be preserved")
	assert.Equal(t, "First request", userContents[0])
	assert.Equal(t, "Follow-up request", userContents[1])
}
