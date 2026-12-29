package session

import (
	"slices"
	"time"

	"github.com/docker/docker-agent/pkg/chat"
)

// SummaryMessageContent returns the content of the synthetic user message
// that GetMessages emits to carry a compaction summary into the prompt.
// Callers that need to recognize that message in GetMessages output (e.g.
// the runtime's context-window breakdown) match against this exact string
// instead of duplicating the prefix. The format is owned by [chat] so
// [chat.Message.ReplayableCompaction] can verify it without this package.
func SummaryMessageContent(summary string) string {
	return chat.SummaryMessageContent(summary)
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
func (s *Session) summaryMessage(item Item) chat.Message {
	return chat.Message{
		Role:       chat.MessageRoleUser,
		Content:    SummaryMessageContent(item.Summary),
		CreatedAt:  s.now().Format(time.RFC3339),
		Compaction: item.Compaction,
	}
}

// buildSessionSummaryMessages builds the synthetic user message carrying the session summary
// if one exists. Session summaries are context-specific per session and thus should not have a checkpoint (they will be cached alongside the first user message anyway)
//
// startIndex is the index in items from which conversation messages should be
// emitted. When a summary with FirstKeptEntry is present, this points to the
// first kept message so that recent context is preserved after compaction.
// Otherwise it is lastSummaryIndex+1 (i.e. right after the summary item), or
// 0 when there is no summary.
//
// summary is the raw text of the last summary item in items ("" when there
// is none), i.e. exactly the text the synthetic message carries.
func (s *Session) buildSessionSummaryMessages(items []Item) ([]chat.Message, int, string) {
	var messages []chat.Message
	// Find the last summary index to determine where conversation messages start
	// and to include the summary in session summary messages
	lastSummaryIndex := -1
	for i := range slices.Backward(items) {
		if items[i].Summary != "" {
			lastSummaryIndex = i
			break
		}
	}

	summary := ""
	if lastSummaryIndex >= 0 && lastSummaryIndex < len(items) {
		summary = items[lastSummaryIndex].Summary
		messages = append(messages, s.summaryMessage(items[lastSummaryIndex]))
	}

	// Determine where conversation messages should start.
	// If the summary has a FirstKeptEntry, we start from there so that
	// messages kept during compaction are included after the summary.
	startIndex := lastSummaryIndex + 1
	if lastSummaryIndex >= 0 {
		kept := items[lastSummaryIndex].FirstKeptEntry
		if kept > 0 && kept < lastSummaryIndex {
			startIndex = kept
		}
	}

	return messages, startIndex, summary
}

// CompactionInput returns the chat messages that the compactor should
// summarize together with their origin indices in ConversationItems. The
// returned messages are independent copies safe for the caller to
// mutate (cloned via snapshotItems); the parallel sessIndices slice
// maps each entry back to its source item so the caller can compute a
// FirstKeptEntry that survives prior summaries in the history.
//
// When the session contains a prior summary, the result begins with a
// synthetic "Session Summary: ..." user message whose origin index is
// the prior summary item itself; subsequent entries are the prior
// kept-tail and the post-summary conversation, mirroring what
// buildSessionSummaryMessages produces for the runtime. System
// messages stored on the session are filtered out (the compactor
// supplies its own system/user prompt around this list).
//
// This method intentionally bypasses GetMessages's agent-level
// transformations — invariant system prompts, NumHistoryItems
// trimming, old-tool-content truncation, whitespace normalization,
// orphan-tool-call sanitization, and cache_control marking. None of
// those belong in compaction input: the compactor needs the full,
// untrimmed history (so the LLM can summarize what trimming would
// have hidden), supplies its own system/user prompt, and runs through
// a sub-runtime that re-applies sanitization on its own session.
//
// The third return value is the number of items after [ConversationItems]
// filtering. Callers that need an out-of-range sentinel for a split computed against messages/
// sessIndices (i.e. "keep nothing of the tail") must use this value rather
// than a fresh call to ItemCount(): the live count can already include an
// append that happened after this snapshot, which would describe a longer
// session than the one messages/sessIndices actually cover.
//
// All work is performed under s.mu.RLock via snapshotItems, so this
// method is safe to call concurrently with AddMessage / ApplyCompaction
// on the same session.
func (s *Session) CompactionInput() ([]chat.Message, []int, int) {
	items := ConversationItems(s.snapshotItems())

	lastSummaryIndex := -1
	for i := range slices.Backward(items) {
		if items[i].Summary != "" {
			lastSummaryIndex = i
			break
		}
	}

	var (
		messages    []chat.Message
		sessIndices []int
	)

	if lastSummaryIndex >= 0 {
		summary := s.summaryMessage(items[lastSummaryIndex])
		// The LLM strategy summarizes the readable text; a signed block
		// replayed under the compaction prompt would be a foreign request.
		summary.Compaction = nil
		messages = append(messages, summary)
		// The synthetic message stands in for the prior summary item;
		// when this index lands inside the kept tail we want the
		// summary item itself preserved so the next compaction round
		// still sees it via buildSessionSummaryMessages.
		sessIndices = append(sessIndices, lastSummaryIndex)
	}

	startIndex := lastSummaryIndex + 1
	if lastSummaryIndex >= 0 {
		kept := items[lastSummaryIndex].FirstKeptEntry
		if kept > 0 && kept < lastSummaryIndex {
			startIndex = kept
		}
	}

	for i := startIndex; i < len(items); i++ {
		if !items[i].IsMessage() {
			continue
		}
		msg := items[i].Message.Message
		if msg.Role == chat.MessageRoleSystem {
			continue
		}
		// Clear per-request bookkeeping on the copy: callers feed these
		// messages into a new LLM request, so per-message Cost (already
		// folded into the session totals) would double-count, and
		// CacheControl marks (request-assembly state that legacy persisted
		// rows may still carry) would pin a provider cache checkpoint on
		// the wrong request.
		msg.Cost = 0
		msg.Unpriced = false
		msg.CacheControl = false
		msg.RetryOf = ""
		messages = append(messages, msg)
		sessIndices = append(sessIndices, i)
	}
	return messages, sessIndices, len(items)
}
