package prompt_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/prompt"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tools"
	"github.com/docker/docker-agent/pkg/tools/builtin/todo"
)

func todoToolSet(t *testing.T) tools.ToolSet {
	t.Helper()
	toolSet, err := todo.CreateToolSet(latest.Toolset{})
	require.NoError(t, err)
	return toolSet
}

func TestMessagesWithToolCalls(t *testing.T) {
	t.Parallel()

	testAgent := &agent.Agent{}
	s := session.New()
	s.AddMessage(session.NewAgentMessage("", &chat.Message{
		Role:    chat.MessageRoleUser,
		Content: "test message",
	}))
	s.AddMessage(session.NewAgentMessage("", &chat.Message{
		Role:      chat.MessageRoleAssistant,
		Content:   "using tool",
		ToolCalls: []tools.ToolCall{{ID: "test-tool"}},
	}))
	s.AddMessage(session.NewAgentMessage("", &chat.Message{
		Role:       chat.MessageRoleTool,
		ToolCallID: "test-tool",
		Content:    "tool result",
	}))

	messages := prompt.Messages(s, testAgent)

	toolCalls := make(map[string]bool)
	for _, msg := range messages {
		if msg.Role == chat.MessageRoleAssistant {
			for _, tool := range msg.ToolCalls {
				toolCalls[tool.ID] = true
			}
		}
		if msg.Role == chat.MessageRoleTool {
			assert.True(t, toolCalls[msg.ToolCallID], "tool result should have corresponding assistant message")
		}
	}
}

func TestMessagesWithSummary(t *testing.T) {
	t.Parallel()

	testAgent := &agent.Agent{}
	s := session.New()
	s.AddMessage(session.NewAgentMessage("", &chat.Message{Role: chat.MessageRoleUser, Content: "first message"}))
	s.AddMessage(session.NewAgentMessage("", &chat.Message{Role: chat.MessageRoleAssistant, Content: "first response"}))
	s.Messages = append(s.Messages, session.Item{Summary: "This is a summary of the conversation so far"})
	s.AddMessage(session.NewAgentMessage("", &chat.Message{Role: chat.MessageRoleUser, Content: "message after summary"}))
	s.AddMessage(session.NewAgentMessage("", &chat.Message{Role: chat.MessageRoleAssistant, Content: "response after summary"}))

	messages := prompt.Messages(s, testAgent)

	userAssistantMessages := 0
	summaryFound := false
	for _, msg := range messages {
		if msg.Role == chat.MessageRoleUser || msg.Role == chat.MessageRoleAssistant {
			userAssistantMessages++
		}
		if msg.Role == chat.MessageRoleUser && msg.Content == "Session Summary: This is a summary of the conversation so far" {
			summaryFound = true
		}
	}

	assert.True(t, summaryFound, "should include summary as user message")
	assert.Equal(t, 3, userAssistantMessages, "should only include messages after summary")
}

func TestSummaryMessageContentMatchesMessages(t *testing.T) {
	t.Parallel()

	s := session.New()
	s.Messages = append(s.Messages, session.Item{Summary: "what happened before"})

	messages := prompt.Messages(s, &agent.Agent{})
	require.NotEmpty(t, messages)

	want := session.SummaryMessageContent(s.LastSummary())
	found := false
	for _, msg := range messages {
		if msg.Role == chat.MessageRoleUser && msg.Content == want {
			found = true
		}
	}
	assert.True(t, found, "Messages output must contain the exact SummaryMessageContent string")
}

func TestBuildLastSummary(t *testing.T) {
	t.Parallel()

	s := session.New()
	built := prompt.Build(s, &agent.Agent{})
	assert.Empty(t, built.Messages)
	assert.Empty(t, built.LastSummary, "fresh session has no summary")

	s.AddMessage(session.NewAgentMessage("", &chat.Message{Role: chat.MessageRoleUser, Content: "hi"}))
	s.Messages = append(s.Messages, session.Item{Summary: "first summary"})
	s.AddMessage(session.NewAgentMessage("", &chat.Message{Role: chat.MessageRoleUser, Content: "more"}))
	s.Messages = append(s.Messages, session.Item{Summary: "second summary"})

	built = prompt.Build(s, &agent.Agent{})
	assert.Equal(t, "second summary", built.LastSummary, "most recent summary wins")

	want := session.SummaryMessageContent(built.LastSummary)
	found := false
	for _, msg := range built.Messages {
		if msg.Role == chat.MessageRoleUser && msg.Content == want {
			found = true
		}
	}
	assert.True(t, found, "returned summary must be exactly the synthetic summary message's text")
}

func TestMessages_Instructions(t *testing.T) {
	t.Parallel()

	testAgent := agent.New("root", "instructions")
	s := session.New()
	messages := prompt.Messages(s, testAgent)

	assert.Len(t, messages, 1)
	assert.Equal(t, "instructions", messages[0].Content)
	assert.True(t, messages[0].CacheControl)
}

func TestMessages_ExtrasAreTurnScoped(t *testing.T) {
	t.Parallel()

	testAgent := agent.New("root", "instructions")
	s := session.New()
	s.AddMessage(session.UserMessage("hi"))
	extras := []chat.Message{
		{Role: chat.MessageRoleSystem, Content: "env"},
		{Role: chat.MessageRoleSystem, Content: "date"},
	}

	messages := prompt.Messages(s, testAgent, prompt.WithExtraSystemMessages(extras...))

	var scoped []string
	for _, msg := range messages {
		if msg.TurnScoped {
			scoped = append(scoped, msg.Content)
		}
	}
	assert.Equal(t, []string{"env", "date"}, scoped, "only the extras are turn-scoped")
	assert.False(t, messages[0].TurnScoped, "agent instructions stay stable")
	for _, extra := range extras {
		assert.False(t, extra.TurnScoped, "the caller's messages are not mutated")
	}
}

func TestMessages_CacheControl(t *testing.T) {
	t.Parallel()

	testAgent := agent.New("root", "instructions", agent.WithToolSets(todoToolSet(t)))
	s := session.New()
	messages := prompt.Messages(s, testAgent)

	assert.Len(t, messages, 2)
	assert.Equal(t, "instructions", messages[0].Content)
	assert.False(t, messages[0].CacheControl)
	assert.Contains(t, messages[1].Content, "Todo Tools")
	assert.True(t, messages[1].CacheControl)
}

func TestMessages_CacheControlWithSummary(t *testing.T) {
	t.Parallel()

	testAgent := agent.New("root", "instructions", agent.WithToolSets(todoToolSet(t)))
	s := session.New()
	s.Messages = append(s.Messages, session.Item{Summary: "Test summary"})

	extra := chat.Message{
		Role:    chat.MessageRoleSystem,
		Content: "Today's date: 2026-04-25",
	}
	messages := prompt.Messages(s, testAgent, prompt.WithExtraSystemMessages(extra))

	var checkpointIndices []int
	for i, msg := range messages {
		if msg.Role == chat.MessageRoleSystem && msg.CacheControl {
			checkpointIndices = append(checkpointIndices, i)
		}
	}

	require.Len(t, checkpointIndices, 2)
	assert.Contains(t, messages[checkpointIndices[0]].Content, "Todo Tools")
	assert.Equal(t, extra.Content, messages[checkpointIndices[1]].Content)
	assert.Greater(t, checkpointIndices[1], checkpointIndices[0])
}

func TestMessages_SanitizesOrphanedToolCalls(t *testing.T) {
	t.Parallel()

	testAgent := &agent.Agent{}
	s := session.New()
	s.AddMessage(session.NewAgentMessage("", &chat.Message{
		Role:    chat.MessageRoleUser,
		Content: "do something",
	}))
	s.AddMessage(session.NewAgentMessage("", &chat.Message{
		Role: chat.MessageRoleAssistant,
		ToolCalls: []tools.ToolCall{
			{ID: "orphan1", Function: tools.FunctionCall{Name: "shell"}},
			{ID: "orphan2", Function: tools.FunctionCall{Name: "read_file"}},
		},
	}))

	messages := prompt.Messages(s, testAgent)

	callIDs := make(map[string]bool)
	resultIDs := make(map[string]bool)
	for _, msg := range messages {
		for _, tc := range msg.ToolCalls {
			callIDs[tc.ID] = true
		}
		if msg.Role == chat.MessageRoleTool {
			resultIDs[msg.ToolCallID] = true
		}
	}
	for id := range callIDs {
		assert.True(t, resultIDs[id], "tool call %s should have a matching result", id)
	}
}

func TestTransferTaskPromptExcludesParents(t *testing.T) {
	t.Parallel()

	librarian := agent.New("librarian", "", agent.WithDescription("Library agent"))
	root := agent.New("root", "You are the root agent", agent.WithDescription("Root agent"))
	planner := agent.New("planner", "", agent.WithDescription("Planner agent"))
	agent.WithSubAgents(librarian)(root)
	agent.WithSubAgents(root)(planner)

	require.Len(t, root.Parents(), 1)
	assert.Equal(t, "planner", root.Parents()[0].Name())

	s := session.New()
	messages := prompt.Messages(s, root)

	var subAgentMsg string
	for _, msg := range messages {
		if msg.Role == chat.MessageRoleSystem && strings.Contains(msg.Content, "transfer_task") {
			subAgentMsg = msg.Content
			break
		}
	}

	require.NotEmpty(t, subAgentMsg)
	assert.Contains(t, subAgentMsg, "librarian")
	assert.NotContains(t, subAgentMsg, "planner")
}

func TestMessagesUsageOnlyDoesNotConsumeHistoryLimit(t *testing.T) {
	t.Parallel()

	s := session.New(session.WithMessages([]session.Item{
		session.NewMessageItem(session.UserMessage("question")),
		session.NewMessageItem(&session.Message{Message: chat.Message{Role: chat.MessageRoleAssistant, Content: "answer"}}),
		session.NewMessageItem(&session.Message{Message: chat.Message{Role: chat.MessageRoleAssistant, Usage: &chat.Usage{InputTokens: 10}, Cost: 0.01}}),
	}))
	a := agent.New("root", "", agent.WithNumHistoryItems(2))
	var conversation []chat.Message
	for _, msg := range prompt.Messages(s, a) {
		if msg.Role != chat.MessageRoleSystem {
			conversation = append(conversation, msg)
		}
	}
	require.Len(t, conversation, 2)
	assert.Equal(t, "question", conversation[0].Content)
	assert.Equal(t, "answer", conversation[1].Content)
	assert.InDelta(t, 0.01, s.TotalCost(), 1e-9)
}

func TestSessionNumHistoryItems(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name                     string
		numHistoryItems          int
		messageCount             int
		expectedConversationMsgs int
	}{
		{
			name:                     "limit to 3 conversation messages — user messages protected",
			numHistoryItems:          3,
			messageCount:             10,
			expectedConversationMsgs: 10,
		},
		{
			name:                     "limit to 5 conversation messages — user messages protected",
			numHistoryItems:          5,
			messageCount:             8,
			expectedConversationMsgs: 8,
		},
		{
			name:                     "fewer messages than limit",
			numHistoryItems:          10,
			messageCount:             5,
			expectedConversationMsgs: 10,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			testAgent := agent.New("test-agent", "test instruction",
				agent.WithNumHistoryItems(tt.numHistoryItems))

			s := session.New()
			for i := range tt.messageCount {
				s.AddMessage(session.UserMessage(fmt.Sprintf("Message %d", i)))
				s.AddMessage(&session.Message{
					AgentName: "test-agent",
					Message: chat.Message{
						Role:    chat.MessageRoleAssistant,
						Content: fmt.Sprintf("Response %d", i),
					},
				})
			}

			messages := prompt.Messages(s, testAgent)

			conversationCount := 0
			systemCount := 0
			for _, msg := range messages {
				if msg.Role == chat.MessageRoleSystem {
					systemCount++
				} else {
					conversationCount++
				}
			}

			assert.Positive(t, systemCount)
			assert.Equal(t, tt.expectedConversationMsgs, conversationCount)
		})
	}
}

func TestEvaluationDoesNotChangeChatContext(t *testing.T) {
	t.Parallel()

	sess := session.New()
	sess.AddMessage(session.UserMessage("hello"))
	sess.AddMessage(&session.Message{AgentName: "root", Message: chat.Message{
		Role: chat.MessageRoleAssistant, Content: "answer", Cost: 0.5,
		Usage: &chat.Usage{InputTokens: 12, OutputTokens: 3},
	}})
	sess.SetUsage(12, 3)
	a := agent.New("root", "")
	before := prompt.Messages(sess, a)
	cost := 0.25
	sess.AddEvaluation(&session.Evaluation{ID: "request", Cost: &cost, Usage: &chat.Usage{InputTokens: 1000, OutputTokens: 100}})

	assert.Equal(t, before, prompt.Messages(sess, a))
	assert.Len(t, sess.GetAllMessages(), 2)
	assert.Len(t, sess.OwnMessages(), 2)
	input, output := sess.Usage()
	assert.Equal(t, int64(12), input)
	assert.Equal(t, int64(3), output)
	assert.InDelta(t, 0.75, sess.TotalCost(), 1e-9)
	assert.InDelta(t, 0.75, sess.OwnCost(), 1e-9)
}

func TestRoutingDecisionDoesNotEnterConversationOrCost(t *testing.T) {
	t.Parallel()

	sess := session.New()
	sess.AddMessage(session.UserMessage("hello"))
	a := agent.New("root", "instructions")
	before := prompt.Messages(sess, a)
	probability := 0.91
	sess.AddRoutingDecision(&session.RoutingDecision{
		ID: "one", InvocationID: "invocation", StepID: "step-1", Phase: "before_agent_run",
		FromAgent: "root", ToAgent: "specialist", Action: "route",
		Evaluator: "task_route", Selected: "complex", Probability: &probability, Model: "judge",
		CreatedAt: time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC),
	})

	assert.Equal(t, before, prompt.Messages(sess, a), "decisions are audit records, not model context")
	assert.Zero(t, sess.TotalCost())
}

type callbackInstructionToolSet struct {
	onInstructions func() string
}

func (c *callbackInstructionToolSet) Tools(context.Context) ([]tools.Tool, error) { return nil, nil }

func (c *callbackInstructionToolSet) Instructions() string { return c.onInstructions() }

func TestBuildCollectsInvariantInstructionsBeforeSnapshot(t *testing.T) {
	t.Parallel()

	s := session.New(session.WithUserMessage("initial"))
	ts := &callbackInstructionToolSet{
		onInstructions: func() string {
			s.AddMessage(session.UserMessage("appended-during-instructions"))
			return "toolset instruction"
		},
	}
	a := agent.New("root", "system instruction", agent.WithToolSets(ts))

	res := prompt.Build(s, a)
	assert.Equal(t, 2, res.ItemCount)

	var contents []string
	for _, m := range res.Messages {
		contents = append(contents, m.Content)
	}
	assert.Contains(t, contents, "toolset instruction")
	assert.Contains(t, contents, "initial")
	assert.Contains(t, contents, "appended-during-instructions")
}
