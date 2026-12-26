package session

import (
	"cmp"
	"strings"

	"github.com/docker/docker-agent/pkg/chat"
)

// StreamRetryRoot returns the first attempt's ID for an assistant stream message.
func StreamRetryRoot(msg *chat.Message) string {
	if msg.Role != chat.MessageRoleAssistant || msg.MessageID == "" {
		return ""
	}
	return cmp.Or(msg.RetryOf, msg.MessageID)
}

// IsEmptyStreamRetry reports whether a retry message carries lineage without a reply.
func IsEmptyStreamRetry(msg *chat.Message) bool {
	return msg.RetryOf != "" && IsEmptyAssistantReply(msg)
}

// IsEmptyAssistantReply reports whether an assistant message has no output beyond metadata.
func IsEmptyAssistantReply(msg *chat.Message) bool {
	return msg.Role == chat.MessageRoleAssistant &&
		strings.TrimSpace(msg.Content) == "" && strings.TrimSpace(msg.ReasoningContent) == "" &&
		len(msg.MultiContent) == 0 && len(msg.ToolCalls) == 0 && msg.FunctionCall == nil
}

// StreamRetryHistory tracks retry sequences while visiting messages newest first.
// The zero value is ready to use.
type StreamRetryHistory map[string]struct{}

// Skip reports whether to omit msg and records any supersession of older attempts.
// An empty retry supersedes older attempts only once it has a finish reason.
func (h *StreamRetryHistory) Skip(msg *chat.Message) bool {
	root := StreamRetryRoot(msg)
	if root == "" {
		return false
	}
	_, superseded := (*h)[root]
	if superseded || msg.RetryOf == "" {
		return superseded
	}
	empty := IsEmptyStreamRetry(msg)
	if empty && msg.FinishReason == "" {
		// A server fallback can clear streamed reasoning before the retry finishes.
		return true
	}
	if *h == nil {
		*h = make(StreamRetryHistory)
	}
	(*h)[root] = struct{}{}
	return empty
}
