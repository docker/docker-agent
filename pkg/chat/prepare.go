package chat

import (
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/docker/docker-agent/pkg/tools"
)

const (
	// ToolContentPlaceholder is the text used to replace truncated old tool content.
	ToolContentPlaceholder = "[content truncated]"

	// ToolResultTruncationMarker replaces the removed middle of a tool result
	// that exceeds MaxToolResultTokens.
	ToolResultTruncationMarker = "\n[...tool result truncated: middle omitted...]\n"
)

// IsUsageOnlyMessage identifies empty assistant turns retained only for accounting.
func IsUsageOnlyMessage(msg *Message) bool {
	return msg.Role == MessageRoleAssistant && msg.Usage != nil &&
		strings.TrimSpace(msg.Content) == "" && len(msg.MultiContent) == 0 &&
		len(msg.ToolCalls) == 0 && msg.FunctionCall == nil
}

// TrimMessages ensures we don't exceed the maximum number of messages while maintaining
// consistency between assistant messages and their tool call results.
// System messages and user messages are always preserved and not counted against the limit.
// User messages are protected from trimming to prevent the model from losing
// track of what was asked in long agentic loops.
func TrimMessages(messages []Message, maxItems int) []Message {
	var systemMessages []Message
	var conversationMessages []Message

	for i := range messages {
		if messages[i].Role == MessageRoleSystem {
			systemMessages = append(systemMessages, messages[i])
		} else {
			conversationMessages = append(conversationMessages, messages[i])
		}
	}

	if len(conversationMessages) <= maxItems {
		return messages
	}

	protected := make(map[int]bool)
	for i, msg := range conversationMessages {
		if msg.Role == MessageRoleUser {
			protected[i] = true
		}
	}

	toolCallsToRemove := make(map[string]bool)
	toRemove := len(conversationMessages) - maxItems

	removed := make(map[int]bool)
	for i := 0; i < len(conversationMessages) && len(removed) < toRemove; i++ {
		if protected[i] {
			continue
		}
		removed[i] = true
		if conversationMessages[i].Role == MessageRoleAssistant {
			for _, toolCall := range conversationMessages[i].ToolCalls {
				toolCallsToRemove[toolCall.ID] = true
			}
		}
	}

	result := make([]Message, 0, len(systemMessages)+maxItems)
	result = append(result, systemMessages...)

	for i, msg := range conversationMessages {
		if removed[i] {
			continue
		}
		if msg.Role == MessageRoleTool && toolCallsToRemove[msg.ToolCallID] {
			continue
		}
		result = append(result, msg)
	}

	return result
}

// NormalizeMessages strips purely-whitespace content from messages before
// they reach any provider converter. Specifically:
//
//   - Non-tool messages whose Content is whitespace-only and have no MultiContent
//     are dropped entirely. Tool-result messages are exempt: every tool_use must
//     have a corresponding tool_result, so we cannot skip them even when empty.
//   - Text parts inside MultiContent whose Text is whitespace-only are removed.
//     A non-tool message that becomes part-less after this pruning is also dropped.
//
// This is the single authoritative guard; individual provider converters do not
// need their own whitespace-skip guards for user/system/assistant messages.
func NormalizeMessages(messages []Message) []Message {
	out := messages[:0:0]
	for _, msg := range messages {
		if msg.Role == MessageRoleTool {
			out = append(out, msg)
			continue
		}

		if len(msg.MultiContent) > 0 {
			filtered := msg.MultiContent[:0:0]
			for _, part := range msg.MultiContent {
				if part.Type == MessagePartTypeText && strings.TrimSpace(part.Text) == "" {
					continue
				}
				filtered = append(filtered, part)
			}
			if len(filtered) == 0 {
				continue
			}
			msg.MultiContent = filtered
			out = append(out, msg)
			continue
		}

		if strings.TrimSpace(msg.Content) == "" && len(msg.ToolCalls) == 0 && msg.FunctionCall == nil {
			continue
		}
		out = append(out, msg)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// SanitizeToolCalls ensures the tool_use/tool_result blocks sent to the
// provider are always balanced, in both directions:
//
//   - Every tool call in an assistant message gets a corresponding tool-result
//     message. Any still-pending tool calls receive synthetic error results
//     injected just before the next assistant/user boundary or the end of the list.
//   - Every tool-result message has a matching tool_use in the preceding
//     assistant message. Orphaned or duplicate tool results are dropped.
func SanitizeToolCalls(messages []Message) []Message {
	var (
		out              []Message
		pendingToolCalls []tools.ToolCall
		pendingIDs       = make(map[string]bool)
		resultIDs        = make(map[string]bool)
	)

	flushPending := func() {
		for _, tc := range pendingToolCalls {
			if tc.ID != "" && !resultIDs[tc.ID] {
				out = append(out, Message{
					Role:       MessageRoleTool,
					ToolCallID: tc.ID,
					Content:    "No result provided",
					IsError:    true,
				})
			}
		}
		pendingToolCalls = nil
		pendingIDs = make(map[string]bool)
		resultIDs = make(map[string]bool)
	}

	for _, msg := range messages {
		switch {
		case msg.Role == MessageRoleTool:
			if msg.ToolCallID == "" || !pendingIDs[msg.ToolCallID] {
				continue
			}
			if resultIDs[msg.ToolCallID] {
				continue
			}
			resultIDs[msg.ToolCallID] = true

		case msg.Role == MessageRoleAssistant && len(msg.ToolCalls) > 0:
			flushPending()
			out = append(out, msg)
			pendingToolCalls = msg.ToolCalls
			for _, tc := range msg.ToolCalls {
				if tc.ID != "" {
					pendingIDs[tc.ID] = true
				}
			}
			continue

		case msg.Role == MessageRoleUser || msg.Role == MessageRoleAssistant:
			flushPending()
		}

		out = append(out, msg)
	}

	flushPending()
	return out
}

// ApproximateTokens returns a coarse token count for a string (~4 chars/token).
func ApproximateTokens(s string) int {
	return len(s) / 4
}

// TruncateOldToolContent replaces tool results with placeholders for older
// messages that exceed the token budget. It processes messages from newest to
// oldest, keeping recent tool content intact while truncating older content
// once the budget is exhausted.
func TruncateOldToolContent(messages []Message, maxTokens int) []Message {
	if len(messages) == 0 || maxTokens <= 0 {
		return messages
	}

	result := slices.Clip(slices.Clone(messages))
	tokenBudget := maxTokens

	for i := range slices.Backward(result) {
		msg := &result[i]

		if msg.Role == MessageRoleTool {
			tokens := ApproximateTokens(msg.Content)
			if tokenBudget >= tokens {
				tokenBudget -= tokens
			} else {
				msg.Content = ToolContentPlaceholder
				tokenBudget = 0
			}
		}
	}

	return result
}

// CapToolResultContent applies the opt-in MaxToolResultTokens middle-out cap
// to a tool-result message, mutating msg in place. A single result-wide
// budget covers every textual payload a provider can receive from the
// message — Content plus MultiContent text parts and inline-text documents.
func CapToolResultContent(msg *Message, maxTokens int) {
	if maxTokens <= 0 || msg.Role != MessageRoleTool {
		return
	}
	if toolResultTextualBytes(msg)/4 <= maxTokens {
		return
	}

	remaining := maxTokens * 4

	original := msg.Content
	msg.Content = TruncateMiddleOut(original, maxTokens)
	remaining = max(remaining-len(msg.Content), 0)

	fit := func(text string) string {
		kept := TruncateMiddleOutBytes(text, remaining)
		remaining -= len(kept)
		return kept
	}
	contentDuplicateSynced := false
	for i := range msg.MultiContent {
		part := &msg.MultiContent[i]
		switch {
		case part.Type == MessagePartTypeText && !contentDuplicateSynced && part.Text == original:
			part.Text = msg.Content
			contentDuplicateSynced = true
		case part.Type == MessagePartTypeText:
			part.Text = fit(part.Text)
		case part.Type == MessagePartTypeDocument && part.Document != nil && part.Document.Source.InlineText != "":
			kept := fit(part.Document.Source.InlineText)
			if kept == part.Document.Source.InlineText {
				continue
			}
			// Copy-on-write so a Document shared with the caller is not mutated.
			doc := *part.Document
			doc.Source.InlineText = kept
			doc.Size = int64(len(kept))
			part.Document = &doc
		}
	}
}

func toolResultTextualBytes(msg *Message) int {
	total := len(msg.Content)
	contentDuplicateSeen := false
	for i := range msg.MultiContent {
		part := &msg.MultiContent[i]
		switch part.Type {
		case MessagePartTypeText:
			if !contentDuplicateSeen && part.Text == msg.Content {
				contentDuplicateSeen = true
			} else {
				total += len(part.Text)
			}
		case MessagePartTypeDocument:
			if part.Document != nil {
				total += len(part.Document.Source.InlineText)
			}
		}
	}
	return total
}

// TruncateMiddleOut caps content at maxTokens approximate tokens (len/4) by
// keeping the head and the tail and dropping the middle.
func TruncateMiddleOut(content string, maxTokens int) string {
	if maxTokens <= 0 || ApproximateTokens(content) <= maxTokens {
		return content
	}
	return TruncateMiddleOutBytes(content, maxTokens*4)
}

// TruncateMiddleOutBytes keeps content within budget bytes by preserving the
// head and the tail and dropping the middle while keeping valid UTF-8.
func TruncateMiddleOutBytes(content string, budget int) string {
	if len(content) <= budget {
		return content
	}

	if keep := budget - len(ToolResultTruncationMarker); keep >= 2 {
		head, tailStart := middleOutCut(content, keep)
		if head > 0 && tailStart < len(content) {
			return content[:head] + ToolResultTruncationMarker + content[tailStart:]
		}
	}

	const ellipsis = "..."
	keep := budget - len(ellipsis)
	if keep < 0 {
		return ""
	}
	head, tailStart := middleOutCut(content, keep)
	return content[:head] + ellipsis + content[tailStart:]
}

func middleOutCut(content string, keep int) (head, tailStart int) {
	head = (keep + 1) / 2
	for head > 0 && !utf8.RuneStart(content[head]) {
		head--
	}
	tailStart = len(content) - keep/2
	for tailStart < len(content) && !utf8.RuneStart(content[tailStart]) {
		tailStart++
	}
	return head, tailStart
}
