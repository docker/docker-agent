package prompt_test

import (
	"testing"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/prompt"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tools"
)

func assertToolPairingInvariant(t *testing.T, messages []chat.Message) {
	t.Helper()
	seen := map[string]bool{}
	for i, m := range messages {
		if m.Role == chat.MessageRoleAssistant {
			for _, tc := range m.ToolCalls {
				seen[tc.ID] = true
			}
		}
		if m.Role == chat.MessageRoleTool {
			if !seen[m.ToolCallID] {
				t.Errorf("orphaned tool result at index %d: tool_call_id %q has no preceding toolUse (Bedrock would reject this)",
					i, m.ToolCallID)
			}
		}
	}
}

func TestSanitizeToolCalls_DropsOrphanedToolResult(t *testing.T) {
	t.Parallel()
	reconstructed := []chat.Message{
		{Role: chat.MessageRoleUser, Content: "Session Summary: ..."},
		{Role: chat.MessageRoleTool, ToolCallID: "tc1", Content: "file contents"},
		{Role: chat.MessageRoleAssistant, Content: "Here is the file."},
		{Role: chat.MessageRoleUser, Content: "thanks, now resume"},
	}

	out := chat.SanitizeToolCalls(reconstructed)

	assertToolPairingInvariant(t, out)
	for i, m := range out {
		if m.Role == chat.MessageRoleTool && m.ToolCallID == "tc1" {
			t.Fatalf("orphaned tool result tc1 should have been dropped, still present at index %d", i)
		}
	}
}

func TestSanitizeToolCalls_KeepsMissingResultBalanced(t *testing.T) {
	t.Parallel()
	messages := []chat.Message{
		{Role: chat.MessageRoleUser, Content: "hi"},
		{Role: chat.MessageRoleAssistant, ToolCalls: []tools.ToolCall{{ID: "tc1"}}},
		{Role: chat.MessageRoleUser, Content: "next"},
	}
	out := chat.SanitizeToolCalls(messages)
	assertToolPairingInvariant(t, out)
}

func TestSanitizeToolCalls_DropsDuplicateToolResult(t *testing.T) {
	t.Parallel()
	messages := []chat.Message{
		{Role: chat.MessageRoleUser, Content: "hi"},
		{Role: chat.MessageRoleAssistant, ToolCalls: []tools.ToolCall{{ID: "tc1"}}},
		{Role: chat.MessageRoleTool, ToolCallID: "tc1", Content: "result"},
		{Role: chat.MessageRoleTool, ToolCallID: "tc1", Content: "duplicate result"},
		{Role: chat.MessageRoleUser, Content: "next"},
	}

	out := chat.SanitizeToolCalls(messages)

	assertToolPairingInvariant(t, out)

	var count int
	for _, m := range out {
		if m.Role == chat.MessageRoleTool && m.ToolCallID == "tc1" {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("expected exactly one tool result for tc1 after dedup, got %d", count)
	}
}

func TestMessages_ResumeAfterCompaction_NoOrphanedToolResult(t *testing.T) {
	t.Parallel()
	testAgent := &agent.Agent{}
	s := session.New()

	s.AddMessage(session.NewAgentMessage("", &chat.Message{Role: chat.MessageRoleUser, Content: "old question"}))
	s.AddMessage(session.NewAgentMessage("", &chat.Message{
		Role:      chat.MessageRoleAssistant,
		Content:   "calling tool",
		ToolCalls: []tools.ToolCall{{ID: "tc1"}},
	}))
	s.AddMessage(session.NewAgentMessage("", &chat.Message{
		Role:       chat.MessageRoleTool,
		ToolCallID: "tc1",
		Content:    "tool output",
	}))
	s.AddMessage(session.NewAgentMessage("", &chat.Message{Role: chat.MessageRoleAssistant, Content: "answer"}))
	s.Messages = append(s.Messages, session.Item{Summary: "summary", FirstKeptEntry: 2})

	messages := prompt.Messages(s, testAgent)

	assertToolPairingInvariant(t, messages)
}
