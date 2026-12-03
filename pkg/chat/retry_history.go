package chat

// StreamRetryHistory finds superseded assistant messages in a transcript.
// Visit messages newest first so only a later, present retry replaces a row.
// The zero value is ready to use.
type StreamRetryHistory map[string]struct{}

// Superseded reports whether a later retry already seen by h replaces msg.
func (h *StreamRetryHistory) Superseded(msg *Message) bool {
	if msg.Role != MessageRoleAssistant || msg.MessageID == "" {
		return false
	}
	if msg.RetryOf == "" {
		_, superseded := (*h)[msg.MessageID]
		return superseded
	}
	if *h == nil {
		*h = make(StreamRetryHistory)
	}
	_, superseded := (*h)[msg.RetryOf]
	(*h)[msg.RetryOf] = struct{}{}
	return superseded
}
