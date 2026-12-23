// Package streamcontent tracks logical assistant-message boundaries.
package streamcontent

import "strconv"

type Identity struct {
	SessionID string
	MessageID string
}

// Tracker gives legacy events without message IDs a per-message identity.
type Tracker struct {
	sequence uint64
	legacy   map[streamScope]string
	replies  map[streamScope]map[string]struct{}
}

type streamScope struct {
	sessionID string
	streamID  string
}

func (t *Tracker) Resolve(sessionID, messageID string) Identity {
	return t.ResolveStream(sessionID, "", messageID)
}

func (t *Tracker) ResolveStream(sessionID, streamID, messageID string) Identity {
	scope := streamScope{sessionID, streamID}
	if messageID == "" {
		if t.legacy == nil {
			t.legacy = make(map[streamScope]string)
		}
		messageID = t.legacy[scope]
		if messageID == "" {
			t.sequence++
			messageID = "legacy:" + strconv.FormatUint(t.sequence, 10)
			t.legacy[scope] = messageID
		}
	}
	if streamID != "" {
		if t.replies == nil {
			t.replies = make(map[streamScope]map[string]struct{})
		}
		if t.replies[scope] == nil {
			t.replies[scope] = make(map[string]struct{})
		}
		t.replies[scope][messageID] = struct{}{}
	}
	return Identity{SessionID: sessionID, MessageID: messageID}
}

func (t *Tracker) Finish(sessionID string) { t.FinishReply(sessionID, "") }

// FinishReply closes a legacy message boundary without forgetting earlier replies
// that may still need to be completed when the stream stops.
func (t *Tracker) FinishReply(sessionID, streamID string) {
	delete(t.legacy, streamScope{sessionID, streamID})
}

func (t *Tracker) FinishStream(sessionID, streamID string) map[string]struct{} {
	scope := streamScope{sessionID, streamID}
	replies := t.replies[scope]
	delete(t.replies, scope)
	delete(t.legacy, scope)
	return replies
}

func (t *Tracker) Reset() {
	clear(t.legacy)
	clear(t.replies)
}
