package session

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
)

func TestSessionNumHistoryItems(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name                     string
		numHistoryItems          int
		messageCount             int
		expectedConversationMsgs int
	}{
		{
			name:            "limit to 3 conversation messages — user messages protected",
			numHistoryItems: 3,
			messageCount:    10,
			// 10 user (all protected) + 10 assistant. Need to remove 17, but only 10 removable.
			// Result: 10 users + 0 assistants = 10
			expectedConversationMsgs: 10,
		},
		{
			name:            "limit to 5 conversation messages — user messages protected",
			numHistoryItems: 5,
			messageCount:    8,
			// 8 user (all protected) + 8 assistant. Need to remove 11, but only 8 removable.
			// Result: 8 users + 0 assistants = 8
			expectedConversationMsgs: 8,
		},
		{
			name:                     "fewer messages than limit",
			numHistoryItems:          10,
			messageCount:             5,
			expectedConversationMsgs: 10, // 5 user + 5 assistant = 10 total conversation messages
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			testAgent := agent.New("test-agent", "test instruction",
				agent.WithNumHistoryItems(tt.numHistoryItems))

			s := New()
			for i := range tt.messageCount {
				s.AddMessage(UserMessage(fmt.Sprintf("Message %d", i)))
				s.AddMessage(&Message{
					AgentName: "test-agent",
					Message: chat.Message{
						Role:    chat.MessageRoleAssistant,
						Content: fmt.Sprintf("Response %d", i),
					},
				})
			}

			messages := s.GetMessages(testAgent)

			// Count conversation messages (non-system)
			conversationCount := 0
			systemCount := 0
			for _, msg := range messages {
				if msg.Role == chat.MessageRoleSystem {
					systemCount++
				} else {
					conversationCount++
				}
			}

			// System messages should always be present (at least the instruction)
			assert.Positive(t, systemCount, "Should have system messages")

			assert.Equal(t, tt.expectedConversationMsgs, conversationCount,
				"Conversation messages should match expected count")
		})
	}
}
