package session

import (
	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	internalprompt "github.com/docker/docker-agent/pkg/internal/prompt"
)

// GetMessages retrieves the provider-ready prompt messages for the session.
func (s *Session) GetMessages(a *agent.Agent, extraSystemMessages ...chat.Message) []chat.Message {
	messages, _, _ := s.PromptMessages(a, s.InstructionContextSnapshot(), extraSystemMessages...)
	return messages
}

// GetMessagesWithoutInstructionContext assembles the legacy prompt where
// dynamic context is supplied directly as extraSystemMessages.
func (s *Session) GetMessagesWithoutInstructionContext(a *agent.Agent, extraSystemMessages ...chat.Message) []chat.Message {
	messages, _, _ := s.PromptMessages(a, nil, extraSystemMessages...)
	return messages
}

// GetMessagesAndLastSummary is GetMessages plus the most recent compaction
// summary raw text from the same snapshot of the session history.
func (s *Session) GetMessagesAndLastSummary(a *agent.Agent, extraSystemMessages ...chat.Message) ([]chat.Message, string) {
	messages, summary, _ := s.PromptMessages(a, s.InstructionContextSnapshot(), extraSystemMessages...)
	return messages, summary
}

// GetMessagesAndItemCount is GetMessages plus the conversation item count at
// the instant the history snapshot was taken.
func (s *Session) GetMessagesAndItemCount(a *agent.Agent) ([]chat.Message, int) {
	return s.GetMessagesWithInstructionContext(a, s.InstructionContextSnapshot())
}

// GetMessagesWithInstructionContext assembles from an explicitly checked
// instruction snapshot.
func (s *Session) GetMessagesWithInstructionContext(a *agent.Agent, state *InstructionContextState) ([]chat.Message, int) {
	messages, _, itemCount := s.PromptMessages(a, state)
	return messages, itemCount
}

// PromptMessages assembles the provider-ready prompt messages, the latest
// compaction summary text, and the conversation item count from a single
// history snapshot taken after invariant agent/toolset instructions are
// collected. Callers outside pkg/session should prefer pkg/prompt.Build.
func (s *Session) PromptMessages(a *agent.Agent, state *InstructionContextState, extraSystemMessages ...chat.Message) ([]chat.Message, string, int) {
	var (
		lastSummary string
		itemCount   int
	)

	messages := internalprompt.Build(internalprompt.Input{
		SessionID:           s.ID,
		Agent:               a,
		ExtraSystemMessages: extraSystemMessages,
		Snapshot: func() internalprompt.History {
			items := ConversationItems(s.snapshotItems())
			w := LatestSummaryWindow(items, s.now())
			lastSummary = w.Summary
			itemCount = len(items)

			var summaryMessages []chat.Message
			if w.Index >= 0 {
				summaryMessages = []chat.Message{w.Message}
			}

			var instructionInitial []chat.Message
			var instructionUpdates []internalprompt.Update
			if state != nil {
				initial, updates := state.Messages()
				instructionInitial = initial
				if len(updates) > 0 {
					instructionUpdates = make([]internalprompt.Update, len(updates))
					for i, u := range updates {
						instructionUpdates[i] = internalprompt.Update{
							Position: u.Position,
							Content:  u.Content,
						}
					}
				}
			}

			historyMessages := make([]internalprompt.HistoryMessage, 0, max(0, len(items)-w.StartIndex))
			for i := w.StartIndex; i < len(items); i++ {
				if items[i].IsMessage() && !chat.IsUsageOnlyMessage(&items[i].Message.Message) {
					historyMessages = append(historyMessages, internalprompt.HistoryMessage{
						Position: i,
						Message:  items[i].Message.Message,
					})
				}
			}

			return internalprompt.History{
				SummaryMessages:      summaryMessages,
				HistoryStart:         w.StartIndex,
				ItemCount:            len(items),
				HistoryMessages:      historyMessages,
				InstructionInitial:   instructionInitial,
				InstructionUpdates:   instructionUpdates,
				MaxOldToolCallTokens: s.MaxOldToolCallTokens,
				MaxToolResultTokens:  s.MaxToolResultTokens,
			}
		},
	})
	return messages, lastSummary, itemCount
}
