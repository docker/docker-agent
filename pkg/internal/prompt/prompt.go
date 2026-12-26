// Package prompt provides session-independent prompt assembly shared by
// pkg/prompt and the compatibility wrappers on pkg/session.Session.
package prompt

import (
	"log/slog"
	"slices"
	"strings"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/tools"
)

// Update is a dynamic instruction update anchored at a conversation position.
type Update struct {
	Position int
	Content  string
}

// HistoryMessage pairs a conversation message with its position in the
// filtered conversation history.
type HistoryMessage struct {
	Position int
	Message  chat.Message
}

// History holds the session-derived snapshot inputs for prompt assembly.
// It is collected after invariant agent/toolset instructions so any side
// effects or concurrent appends during toolset instruction collection are
// reflected in both the assembled messages and the returned item count.
type History struct {
	SummaryMessages      []chat.Message
	HistoryStart         int
	ItemCount            int
	HistoryMessages      []HistoryMessage
	InstructionInitial   []chat.Message
	InstructionUpdates   []Update
	MaxOldToolCallTokens int
	MaxToolResultTokens  int
}

// Input holds all session-independent inputs needed to assemble a
// provider-ready prompt message slice.
type Input struct {
	SessionID           string
	Agent               *agent.Agent
	ExtraSystemMessages []chat.Message
	// Snapshot captures the session history after invariant system messages
	// (including ToolSet.Instructions callbacks) have been collected.
	Snapshot func() History
}

// Build assembles the provider-ready chat message slice from in.
func Build(in Input) []chat.Message {
	slog.Debug("Building prompt messages for agent", "agent", in.Agent.Name(), "session_id", in.SessionID)

	invariantMessages := buildInvariantSystemMessages(in.Agent)
	markLastMessageAsCacheControl(invariantMessages)

	var history History
	if in.Snapshot != nil {
		history = in.Snapshot()
	}

	messages := slices.Concat(invariantMessages, history.InstructionInitial)
	markLastMessageAsCacheControl(messages)

	// ExtraSystemMessages are caller-supplied transient system messages
	// inserted after the invariant cache checkpoint and before the conversation.
	// Copies are marked TurnScoped so providers that can keep them out of the
	// cached prefix do; the caller's slice is left untouched.
	if len(in.ExtraSystemMessages) > 0 {
		start := len(messages)
		messages = append(messages, in.ExtraSystemMessages...)
		for i := start; i < len(messages); i++ {
			messages[i].TurnScoped = true
		}
		markLastMessageAsCacheControl(messages[start:])
	}
	messages = append(messages, history.SummaryMessages...)

	// Add conversation messages, interleaving instruction updates at the
	// history position where they were observed.
	updateIndex := 0
	for updateIndex < len(history.InstructionUpdates) && history.InstructionUpdates[updateIndex].Position < history.HistoryStart {
		updateIndex++
	}
	msgIndex := 0
	for msgIndex < len(history.HistoryMessages) && history.HistoryMessages[msgIndex].Position < history.HistoryStart {
		msgIndex++
	}
	for i := history.HistoryStart; i <= history.ItemCount; i++ {
		for updateIndex < len(history.InstructionUpdates) && history.InstructionUpdates[updateIndex].Position == i {
			messages = append(messages, chat.Message{
				Role:    chat.MessageRoleUser,
				Content: history.InstructionUpdates[updateIndex].Content,
			})
			updateIndex++
		}
		for msgIndex < len(history.HistoryMessages) && history.HistoryMessages[msgIndex].Position == i {
			msg := history.HistoryMessages[msgIndex].Message
			msg.RetryOf = ""
			messages = append(messages, msg)
			msgIndex++
		}
	}

	maxItems := in.Agent.NumHistoryItems()
	if maxItems > 0 {
		messages = chat.TrimMessages(messages, maxItems)
	}

	if history.MaxOldToolCallTokens > 0 {
		messages = chat.TruncateOldToolContent(messages, history.MaxOldToolCallTokens)
	}

	messages = chat.NormalizeMessages(messages)
	messages = chat.SanitizeToolCalls(messages)

	// Read-time backstop for results that entered history without passing
	// through AddMessage (e.g. persisted via API/SQLite and reloaded).
	if history.MaxToolResultTokens > 0 {
		for i := range messages {
			chat.CapToolResultContent(&messages[i], history.MaxToolResultTokens)
		}
	}

	systemCount := 0
	conversationCount := 0
	for i := range messages {
		if messages[i].Role == chat.MessageRoleSystem {
			systemCount++
		} else {
			conversationCount++
		}
	}

	slog.Debug("Built prompt messages for agent",
		"agent", in.Agent.Name(),
		"session_id", in.SessionID,
		"total_messages", len(messages),
		"system_messages", systemCount,
		"conversation_messages", conversationCount,
		"max_history_items", maxItems)

	return messages
}

func markLastMessageAsCacheControl(messages []chat.Message) {
	if len(messages) > 0 {
		messages[len(messages)-1].CacheControl = true
	}
}

// buildInvariantSystemMessages builds system messages determined solely by the
// agent configuration so they can be cached across sessions, users, and projects.
func buildInvariantSystemMessages(a *agent.Agent) []chat.Message {
	var messages []chat.Message

	if a.HasSubAgents() {
		subAgents := a.SubAgents()

		var text strings.Builder
		var validAgentIDs []string
		for _, subAgent := range subAgents {
			text.WriteString("Name: ")
			text.WriteString(subAgent.Name())
			text.WriteString(" | Description: ")
			text.WriteString(subAgent.Description())
			text.WriteString("\n")

			validAgentIDs = append(validAgentIDs, subAgent.Name())
		}

		messages = append(messages, chat.Message{
			Role:    chat.MessageRoleSystem,
			Content: "You are a multi-agent system, make sure to answer the user query in the most helpful way possible. You have access to these sub-agents:\n" + text.String() + "\nIMPORTANT: You can ONLY transfer tasks to the agents listed above using their ID. The valid agent names are: " + strings.Join(validAgentIDs, ", ") + ". You MUST NOT attempt to transfer to any other agent IDs - doing so will cause system errors.\n\nIf you are the best to answer the question according to your description, you can answer it.\n\nIf another agent is better for answering the question according to its description, call `transfer_task` function to transfer the question to that agent using the agent's ID. When transferring, do not generate any text other than the function call.\n\nWhen the task involves files, always include their absolute paths in the `task` description (never just bare filenames). Sub-agents start in a fresh session and do not see the conversation history or files attached by the user, so a non-absolute path may resolve to the wrong file or force the sub-agent to scan the filesystem.\n\n",
		})
	}

	if handoffs := a.Handoffs(); len(handoffs) > 0 {
		var text strings.Builder
		var validAgentIDs []string
		for _, handoffAgent := range handoffs {
			text.WriteString("Name: ")
			text.WriteString(handoffAgent.Name())
			text.WriteString(" | Description: ")
			text.WriteString(handoffAgent.Description())
			text.WriteString("\n")

			validAgentIDs = append(validAgentIDs, handoffAgent.Name())
		}

		handoffPrompt := "You are part of a multi-agent team. Your goal is to answer the user query in the most helpful way possible.\n\n" +
			"Available agents in your team:\n" + text.String() + "\n" +
			"You can hand off the conversation to any of these agents at any time by using the `handoff` function with their ID. " +
			"The valid agent IDs are: " + strings.Join(validAgentIDs, ", ") + ".\n\n" +
			"When to hand off:\n" +
			"- If another agent's description indicates they are better suited for the current task or question\n" +
			"- If the user explicitly asks for a specific agent\n" +
			"- If you need specialized capabilities that another agent provides\n\n" +
			"If you are the best agent to handle the current request based on your capabilities, respond directly. " +
			"When handing off to another agent, only handoff without talking about the handoff."

		messages = append(messages, chat.Message{
			Role:    chat.MessageRoleSystem,
			Content: handoffPrompt,
		})
	}

	if instructions := a.Instruction(); instructions != "" {
		messages = append(messages, chat.Message{
			Role:    chat.MessageRoleSystem,
			Content: instructions,
		})
	}

	for _, toolSet := range a.ToolSets() {
		if instructions := tools.GetInstructions(toolSet); instructions != "" {
			messages = append(messages, chat.Message{
				Role:    chat.MessageRoleSystem,
				Content: instructions,
			})
		}
	}

	return messages
}
