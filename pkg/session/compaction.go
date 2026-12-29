package session

import (
	"slices"
	"time"

	"github.com/docker/docker-agent/pkg/chat"
)

// SummaryMessageContent returns the content of the synthetic user message
// that carries a compaction summary into the prompt. The format is owned by
// [chat] so [chat.Message.ReplayableCompaction] can verify it without this package.
func SummaryMessageContent(summary string) string {
	return chat.SummaryMessageContent(summary)
}

// SummaryWindow locates the latest compaction summary in a conversation item
// slice and computes the kept-tail boundary that follows it.
type SummaryWindow struct {
	// Index is the position of the latest summary item in items, or -1 when
	// no summary is present.
	Index int
	// Message is the synthetic user message carrying the summary when
	// Index >= 0. Provider-native Compaction data is preserved so callers can
	// decide whether to keep or strip it.
	Message chat.Message
	// Summary is the raw summary text, or "" when Index < 0.
	Summary string
	// StartIndex is the first index in items to include after the summary.
	StartIndex int
}

// LatestSummaryWindow finds the most recent summary item in items, constructs
// its synthetic user message (keeping any native compaction payload intact),
// and computes the kept-tail start index.
func LatestSummaryWindow(items []Item, now time.Time) SummaryWindow {
	lastSummaryIndex := -1
	for i := range slices.Backward(items) {
		if items[i].Summary != "" {
			lastSummaryIndex = i
			break
		}
	}

	w := SummaryWindow{
		Index:      lastSummaryIndex,
		StartIndex: lastSummaryIndex + 1,
	}
	if lastSummaryIndex >= 0 {
		item := items[lastSummaryIndex]
		w.Summary = item.Summary
		w.Message = summaryMessage(item, now)
		if kept := item.FirstKeptEntry; kept > 0 && kept < lastSummaryIndex {
			w.StartIndex = kept
		}
	}
	return w
}

// LastSummary returns the most recent compaction summary stored in the
// session history, or "" when the session has never been compacted.
func (s *Session) LastSummary() string {
	items := s.snapshotItems()
	for i := range slices.Backward(items) {
		if items[i].Summary != "" {
			return items[i].Summary
		}
	}
	return ""
}

// summaryMessage builds the synthetic user message that carries a summary
// item into the prompt. A native compaction rides along so the producing
// provider can replay its block; the text stays readable for all others.
func summaryMessage(item Item, now time.Time) chat.Message {
	return chat.Message{
		Role:       chat.MessageRoleUser,
		Content:    SummaryMessageContent(item.Summary),
		CreatedAt:  now.Format(time.RFC3339),
		Compaction: item.Compaction,
	}
}

// CompactionInput returns the chat messages that the compactor should
// summarize together with their origin indices in ConversationItems. The
// returned messages are independent copies safe for the caller to mutate;
// the parallel sessIndices slice maps each entry back to its source item so
// the caller can compute a FirstKeptEntry that survives prior summaries.
//
// The third return value is the number of items after [ConversationItems]
// filtering. All work is performed under s.mu.RLock via snapshotItems.
func (s *Session) CompactionInput() ([]chat.Message, []int, int) {
	items := ConversationItems(s.snapshotItems())
	w := LatestSummaryWindow(items, s.now())

	var (
		messages    []chat.Message
		sessIndices []int
	)

	if w.Index >= 0 {
		summary := w.Message
		// The LLM strategy summarizes the readable text; a signed block
		// replayed under the compaction prompt would be a foreign request.
		summary.Compaction = nil
		messages = append(messages, summary)
		sessIndices = append(sessIndices, w.Index)
	}

	for i := w.StartIndex; i < len(items); i++ {
		if !items[i].IsMessage() {
			continue
		}
		msg := items[i].Message.Message
		if msg.Role == chat.MessageRoleSystem {
			continue
		}
		msg.Cost = 0
		msg.Unpriced = false
		msg.CacheControl = false
		msg.RetryOf = ""
		messages = append(messages, msg)
		sessIndices = append(sessIndices, i)
	}
	return messages, sessIndices, len(items)
}
