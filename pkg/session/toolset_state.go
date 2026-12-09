package session

import (
	"context"
	"encoding/json"
	"maps"
	"strings"
)

const (
	// ToolsetAttributePrefix namespaces persisted stateful toolset snapshots
	// on Session.Attributes (keyed by <agentName>.<stateKey>).
	ToolsetAttributePrefix = "docker-agent.toolset."

	// ToolsetHistoryAttributePrefix stores item-position checkpoints alongside
	// each toolset attribute so BranchSession and ForkSession can restore the
	// activation state matching the fork point.
	ToolsetHistoryAttributePrefix = "docker-agent.toolset-history."
)

// ToolsetHistoryEntry records a toolset state snapshot as of conversation
// position At and, when available, the message/tool-call anchor shared across
// live sessions and SQLite reloads.
type ToolsetHistoryEntry struct {
	At           int    `json:"at"`
	AnchorMsgID  string `json:"anchor_msg_id,omitempty"`
	AnchorCallID string `json:"anchor_call_id,omitempty"`
	AnchorOccur  int    `json:"anchor_occur,omitempty"`
	AfterAnchor  int    `json:"after_anchor,omitempty"`
	State        string `json:"state"`
}

// ToolsetAttributeKey returns the Session.Attributes key for an agent toolset state.
func ToolsetAttributeKey(agentName, stateKey string) string {
	return ToolsetAttributePrefix + agentName + "." + stateKey
}

// ToolsetHistoryAttributeKey returns the Session.Attributes key storing the
// branch/fork position history for an agent toolset state.
func ToolsetHistoryAttributeKey(agentName, stateKey string) string {
	return ToolsetHistoryAttributePrefix + agentName + "." + stateKey
}

// IsToolsetAttributeKey reports whether key belongs to runtime-managed toolset
// persistence (current state or branch timeline history).
func IsToolsetAttributeKey(key string) bool {
	return strings.HasPrefix(key, ToolsetAttributePrefix) || strings.HasPrefix(key, ToolsetHistoryAttributePrefix)
}

// SetToolsetState atomically updates the persisted snapshot and transcript
// position history for one agent toolset, returning true if the state changed.
func (s *Session) SetToolsetState(agentName, stateKey, snapshot string) bool {
	if s == nil {
		return false
	}

	key := ToolsetAttributeKey(agentName, stateKey)
	histKey := ToolsetHistoryAttributeKey(agentName, stateKey)

	s.mu.Lock()
	defer s.mu.Unlock()

	if s.Attributes == nil {
		if snapshot == "" {
			return false
		}
		s.Attributes = make(map[string]string)
	}

	prev, exists := s.Attributes[key]
	if snapshot == "" {
		if !exists {
			return false
		}
		delete(s.Attributes, key)
	} else {
		if exists && prev == snapshot {
			return false
		}
		s.Attributes[key] = snapshot
	}

	convItems := ConversationItems(s.Messages)
	at := len(convItems)
	anchorMsgID, anchorCallID, anchorOccur, afterAnchor := findHistoryAnchor(convItems)
	var entries []ToolsetHistoryEntry
	if raw := s.Attributes[histKey]; raw != "" {
		_ = json.Unmarshal([]byte(raw), &entries)
	} else if exists && prev != "" {
		entries = append(entries, ToolsetHistoryEntry{At: 0, State: prev})
	}

	// Trim any entries past the current transcript length in case messages were cut back.
	kept := entries[:0]
	for _, entry := range entries {
		if entry.At < at {
			kept = append(kept, entry)
		}
	}
	entries = append(kept, ToolsetHistoryEntry{
		At:           at,
		AnchorMsgID:  anchorMsgID,
		AnchorCallID: anchorCallID,
		AnchorOccur:  anchorOccur,
		AfterAnchor:  afterAnchor,
		State:        snapshot,
	})

	if encoded, err := json.Marshal(entries); err == nil {
		s.Attributes[histKey] = string(encoded)
	}
	return true
}

func findHistoryAnchor(convItems []Item) (msgID, callID string, occur, afterAnchor int) {
	for i := len(convItems) - 1; i >= 0; i-- {
		item := convItems[i]
		if !item.IsMessage() || item.Message == nil {
			continue
		}
		msg := &item.Message.Message
		if msg.ToolCallID == "" && msg.MessageID == "" {
			continue
		}
		msgID = msg.MessageID
		callID = msg.ToolCallID
		afterAnchor = len(convItems) - 1 - i
		for j := 0; j <= i; j++ {
			cand := convItems[j]
			if !cand.IsMessage() || cand.Message == nil {
				continue
			}
			cmsg := &cand.Message.Message
			if cmsg.ToolCallID == callID && cmsg.MessageID == msgID {
				occur++
			}
		}
		return msgID, callID, occur, afterAnchor
	}
	return "", "", 0, 0
}

func historyEntryApplies(entry ToolsetHistoryEntry, keptConv []Item) bool {
	if entry.AnchorMsgID == "" && entry.AnchorCallID == "" {
		return entry.At <= len(keptConv)
	}
	wantOccur := entry.AnchorOccur
	if wantOccur <= 0 {
		wantOccur = 1
	}
	occur := 0
	for i, item := range keptConv {
		if !item.IsMessage() || item.Message == nil {
			continue
		}
		msg := &item.Message.Message
		if msg.ToolCallID != entry.AnchorCallID || msg.MessageID != entry.AnchorMsgID {
			continue
		}
		occur++
		if occur == wantOccur {
			return len(keptConv)-1-i >= entry.AfterAnchor
		}
	}
	return false
}

// ReplaceToolsetAttributes updates only runtime-managed toolset attributes on s,
// leaving any unrelated host or embedder attributes untouched.
func (s *Session) ReplaceToolsetAttributes(attrs map[string]string) {
	if s == nil {
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	replaceToolsetAttributesLocked(s, attrs)
}

func replaceToolsetAttributesLocked(s *Session, attrs map[string]string) {
	if s.Attributes == nil && len(attrs) == 0 {
		return
	}

	for k := range s.Attributes {
		if IsToolsetAttributeKey(k) {
			delete(s.Attributes, k)
		}
	}
	for k, v := range attrs {
		if !IsToolsetAttributeKey(k) {
			continue
		}
		if s.Attributes == nil {
			s.Attributes = make(map[string]string)
		}
		s.Attributes[k] = v
	}
}

// ToolsetStateSnapshot atomically returns s.Origin and a copy of all
// runtime-managed toolset attributes on s.
func (s *Session) ToolsetStateSnapshot() (origin string, attrs map[string]string) {
	if s == nil {
		return "", nil
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	for k, v := range s.Attributes {
		if !IsToolsetAttributeKey(k) {
			continue
		}
		if attrs == nil {
			attrs = make(map[string]string)
		}
		attrs[k] = v
	}
	return s.Origin, attrs
}

// ToolsetAttributeUpdater persists runtime-managed toolset attributes for a
// session without overwriting unrelated metadata columns or host attributes.
type ToolsetAttributeUpdater interface {
	UpdateToolsetAttributes(ctx context.Context, sessionID, origin string, attrs map[string]string) error
}

// reconcileBranchedToolsetAttributes adjusts toolset attributes on a newly
// branched/forked session to match keptItems.
func reconcileBranchedToolsetAttributes(branched *Session, keptItems []Item) {
	if branched == nil || len(branched.Attributes) == 0 {
		return
	}
	keptConv := ConversationItems(keptItems)

	// Work on a snapshot of keys while mutating branched.Attributes.
	keys := make([]string, 0, len(branched.Attributes))
	for k := range branched.Attributes {
		keys = append(keys, k)
	}
	for _, k := range keys {
		suffix, ok := strings.CutPrefix(k, ToolsetHistoryAttributePrefix)
		if !ok {
			continue
		}
		var entries []ToolsetHistoryEntry
		if err := json.Unmarshal([]byte(branched.Attributes[k]), &entries); err != nil {
			continue
		}

		var kept []ToolsetHistoryEntry
		for _, entry := range entries {
			if historyEntryApplies(entry, keptConv) {
				kept = append(kept, entry)
			}
		}

		stateAttrKey := ToolsetAttributePrefix + suffix
		if len(kept) == 0 {
			delete(branched.Attributes, stateAttrKey)
			delete(branched.Attributes, k)
			continue
		}

		latest := kept[len(kept)-1].State
		if latest == "" {
			delete(branched.Attributes, stateAttrKey)
		} else {
			branched.Attributes[stateAttrKey] = latest
		}
		if encoded, err := json.Marshal(kept); err == nil {
			branched.Attributes[k] = string(encoded)
		}
	}

	if len(branched.Attributes) == 0 {
		branched.Attributes = nil
	} else {
		branched.Attributes = maps.Clone(branched.Attributes)
	}
}
