package session

import (
	"cmp"
	"context"
	"encoding/json"
	"maps"
	"slices"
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

func encodeToolsetAgentName(agentName string) string {
	if !strings.ContainsAny(agentName, "%.") {
		return agentName
	}
	return strings.NewReplacer("%", "%25", ".", "%2E").Replace(agentName)
}

// ToolsetAttributeKey returns the Session.Attributes key for an agent toolset state.
func ToolsetAttributeKey(agentName, stateKey string) string {
	return ToolsetAttributePrefix + encodeToolsetAgentName(agentName) + "." + stateKey
}

// ToolsetHistoryAttributeKey returns the Session.Attributes key storing the
// branch/fork position history for an agent toolset state.
func ToolsetHistoryAttributeKey(agentName, stateKey string) string {
	return ToolsetHistoryAttributePrefix + encodeToolsetAgentName(agentName) + "." + stateKey
}

// IsToolsetAttributeKey reports whether key belongs to runtime-managed toolset
// persistence (current state or branch timeline history).
func IsToolsetAttributeKey(key string) bool {
	return strings.HasPrefix(key, ToolsetAttributePrefix) || strings.HasPrefix(key, ToolsetHistoryAttributePrefix)
}

// IsAgentToolsetAttributeKey reports whether key belongs to runtime-managed
// toolset persistence for agentName (or any agent when agentName is empty).
func IsAgentToolsetAttributeKey(key, agentName string) bool {
	if agentName == "" {
		return IsToolsetAttributeKey(key)
	}
	encoded := encodeToolsetAgentName(agentName)
	return strings.HasPrefix(key, ToolsetAttributePrefix+encoded+".") ||
		strings.HasPrefix(key, ToolsetHistoryAttributePrefix+encoded+".")
}

// ConversationLength returns the number of conversation items in s under s.mu.
func (s *Session) ConversationLength() int {
	if s == nil {
		return 0
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(ConversationItems(s.Messages))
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
	s.markDirtyFieldLocked(dirtyToolset)
	return true
}

func findHistoryAnchor(convItems []Item) (msgID, callID string, occur, afterAnchor int) {
	for i, item := range slices.Backward(convItems) {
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

	replaceToolsetAttributesLocked(s, "", attrs)
}

func replaceToolsetAttributesLocked(s *Session, agentName string, attrs map[string]string) {
	if s.Attributes == nil && len(attrs) == 0 {
		return
	}

	for k := range s.Attributes {
		if IsAgentToolsetAttributeKey(k, agentName) {
			delete(s.Attributes, k)
		}
	}
	for k, v := range attrs {
		if !IsAgentToolsetAttributeKey(k, agentName) {
			continue
		}
		if s.Attributes == nil {
			s.Attributes = make(map[string]string)
		}
		s.Attributes[k] = v
	}
	s.markDirtyFieldLocked(dirtyToolset)
}

// ReplaceToolsetAttributesForAgent updates only runtime-managed toolset
// attributes for agentName in s (or all agents when agentName is empty).
func ReplaceToolsetAttributesForAgent(s *Session, agentName string, attrs map[string]string) {
	if s == nil {
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	replaceToolsetAttributesLocked(s, agentName, attrs)
}

// ToolsetStateSnapshot atomically returns s.Origin and a copy of all
// runtime-managed toolset attributes on s.
func (s *Session) ToolsetStateSnapshot() (origin string, attrs map[string]string) {
	return s.AgentToolsetStateSnapshot("")
}

// AgentToolsetStateSnapshot atomically returns s.Origin and a copy of the
// runtime-managed toolset attributes for agentName (or all agents when empty).
func (s *Session) AgentToolsetStateSnapshot(agentName string) (origin string, attrs map[string]string) {
	if s == nil {
		return "", nil
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	for k, v := range s.Attributes {
		if !IsAgentToolsetAttributeKey(k, agentName) {
			continue
		}
		if attrs == nil {
			attrs = make(map[string]string)
		}
		attrs[k] = v
	}
	return s.Origin, attrs
}

// MergeToolsetHistoryFrom copies any runtime-managed toolset-history entries
// from other that are not yet present in s, preserving s's current snapshots
// and existing history entries without truncating them.
func (s *Session) MergeToolsetHistoryFrom(other *Session) {
	if s == nil || other == nil || s == other {
		return
	}
	_, otherAttrs := other.ToolsetStateSnapshot()
	if len(otherAttrs) == 0 {
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	for k, rawOther := range otherAttrs {
		suffix, ok := strings.CutPrefix(k, ToolsetHistoryAttributePrefix)
		if !ok || rawOther == "" {
			continue
		}
		var otherEntries []ToolsetHistoryEntry
		if err := json.Unmarshal([]byte(rawOther), &otherEntries); err != nil || len(otherEntries) == 0 {
			continue
		}
		stateAttrKey := ToolsetAttributePrefix + suffix
		rawSelfHist := s.Attributes[k]
		if rawSelfHist == "" && s.Attributes[stateAttrKey] == "" {
			// Neither a snapshot nor history exists on s for this toolset (for example,
			// the store cleared it), so treat the clear as authoritative instead of
			// resurrecting cleared history from other.
			continue
		}
		var existing []ToolsetHistoryEntry
		if rawSelfHist != "" {
			_ = json.Unmarshal([]byte(rawSelfHist), &existing)
		}
		type historyPosKey struct {
			At           int
			AnchorMsgID  string
			AnchorCallID string
			AnchorOccur  int
			AfterAnchor  int
		}
		posOf := func(e ToolsetHistoryEntry) historyPosKey {
			return historyPosKey{
				At:           e.At,
				AnchorMsgID:  e.AnchorMsgID,
				AnchorCallID: e.AnchorCallID,
				AnchorOccur:  e.AnchorOccur,
				AfterAnchor:  e.AfterAnchor,
			}
		}
		type taggedEntry struct {
			entry    ToolsetHistoryEntry
			fromSelf int // 0 = from other, 1 = from s (authoritative on At ties)
		}
		seen := make(map[historyPosKey]struct{}, len(existing))
		merged := make([]taggedEntry, 0, len(existing))
		for _, e := range existing {
			seen[posOf(e)] = struct{}{}
			merged = append(merged, taggedEntry{entry: e, fromSelf: 1})
		}
		added := false
		for _, e := range otherEntries {
			kPos := posOf(e)
			if _, ok := seen[kPos]; ok {
				continue
			}
			seen[kPos] = struct{}{}
			merged = append(merged, taggedEntry{entry: e, fromSelf: 0})
			added = true
		}
		if !added {
			continue
		}
		slices.SortStableFunc(merged, func(a, b taggedEntry) int {
			if c := cmp.Compare(a.entry.At, b.entry.At); c != 0 {
				return c
			}
			return cmp.Compare(a.fromSelf, b.fromSelf)
		})
		sorted := make([]ToolsetHistoryEntry, len(merged))
		for i, t := range merged {
			sorted[i] = t.entry
		}
		if encoded, err := json.Marshal(sorted); err == nil {
			if s.Attributes == nil {
				s.Attributes = make(map[string]string)
			}
			s.Attributes[k] = string(encoded)
		}
	}
}

// PreserveStoreMetadataFrom copies persisted non-toolset metadata (such as
// Title, Starred, token/cost totals, safety/permission/model fields, and
// host-owned attributes like daw.*) from an authoritative store snapshot onto
// s, keeping any attributes or fields mutated in memory on s (via
// SetAttribute/DeleteAttribute/SetSafetyPolicy/SetPermissions/etc.) intact so
// neither concurrent store updates nor caller turn state are lost.
func (s *Session) PreserveStoreMetadataFrom(other *Session) {
	if s == nil || other == nil || s == other {
		return
	}

	other.mu.RLock()
	otherTitle := other.titleStateLocked()
	otherStarred := other.Starred
	otherInput, otherOutput := other.InputTokens, other.OutputTokens
	otherCost := other.Cost
	otherSafety := other.SafetyPolicy
	otherPriorSafety := other.PriorSafetyPolicy
	otherToolsApproved := other.ToolsApproved
	otherPerms := other.Permissions.Clone()
	otherOverrides := cloneStringMap(other.AgentModelOverrides)
	otherCustomModels := slices.Clone(other.CustomModelsUsed)
	otherInstruction := cloneInstructionContext(other.InstructionContext)
	otherMaxIterations := other.MaxIterations
	otherWorkingDir := other.WorkingDir
	otherSendUserMessage := other.SendUserMessage
	var otherAttrs map[string]string
	if len(other.Attributes) > 0 {
		otherAttrs = make(map[string]string, len(other.Attributes))
		for k, v := range other.Attributes {
			if !IsToolsetAttributeKey(k) {
				otherAttrs[k] = v
			}
		}
	}
	other.mu.RUnlock()

	s.mu.Lock()
	defer s.mu.Unlock()

	s.Starred = otherStarred
	s.setTitleStateLocked(mergeTitleState(s.titleStateLocked(), otherTitle))
	s.InputTokens = max(s.InputTokens, otherInput)
	s.OutputTokens = max(s.OutputTokens, otherOutput)
	s.Cost = max(s.Cost, otherCost)
	if s.dirtyFields&dirtySafety == 0 {
		policyChanged := s.SafetyPolicy != otherSafety
		s.SafetyPolicy = otherSafety
		// PriorSafetyPolicy is not stored in SQLite, so keep live toggle memory
		// when the stored policy is unchanged; clear it only when the store holds
		// a different safety policy or explicitly supplies a prior value.
		if otherPriorSafety != "" || policyChanged {
			s.PriorSafetyPolicy = otherPriorSafety
		}
	}
	if s.dirtyFields&dirtyToolsApproved == 0 {
		s.ToolsApproved = otherToolsApproved
	}
	if s.dirtyFields&dirtyPermissions == 0 {
		s.Permissions = otherPerms
	}
	if s.dirtyFields&dirtyModels == 0 {
		s.AgentModelOverrides = otherOverrides
		s.CustomModelsUsed = otherCustomModels
	}
	if s.dirtyFields&dirtyMaxIterations == 0 {
		s.MaxIterations = otherMaxIterations
	}
	if s.dirtyFields&dirtyWorkingDir == 0 {
		s.WorkingDir = otherWorkingDir
	}
	if s.dirtyFields&dirtySendUserMessage == 0 {
		s.SendUserMessage = otherSendUserMessage
	}
	if s.InstructionContext == nil && otherInstruction != nil {
		s.InstructionContext = otherInstruction
	}

	for k := range s.Attributes {
		if IsToolsetAttributeKey(k) {
			continue
		}
		if _, dirty := s.dirtyAttrs[k]; dirty {
			continue
		}
		delete(s.Attributes, k)
	}
	for k, v := range otherAttrs {
		if _, dirty := s.dirtyAttrs[k]; dirty {
			continue
		}
		if s.Attributes == nil {
			s.Attributes = make(map[string]string, len(otherAttrs))
		}
		s.Attributes[k] = v
	}
}

// ToolsetAttributeUpdater persists runtime-managed toolset attributes for a
// session without overwriting unrelated metadata columns or host attributes.
type ToolsetAttributeUpdater interface {
	UpdateToolsetAttributes(ctx context.Context, sessionID, origin string, attrs map[string]string) error
	UpdateAgentToolsetAttributes(ctx context.Context, sessionID, origin, agentName string, attrs map[string]string) error
}

// TurnSessionUpdater atomically merges turn-changed metadata and attributes of
// sess onto an existing session row inside a single store transaction (or
// inserts a new row when absent) so independent concurrent store writes such as
// SetSessionStarred committed after a read are not overwritten.
type TurnSessionUpdater interface {
	UpdateTurnSession(ctx context.Context, sess *Session, saveToolset bool) error
}

type turnSessionGenUpdater interface {
	updateTurnSession(ctx context.Context, sess *Session, saveToolset, rollback bool) (uint64, bool, error)
}

// UpdateTurnMetadata persists only the turn/caller-changed fields and dirty
// attributes of sess (preserving concurrent Starred, unrelated host attributes,
// and stored toolset attributes when saveToolset is false) via TurnSessionUpdater
// when implemented, falling back to store.UpdateSession, and clears dirty markers
// up to the snapshotted generation on success (leaving dirtyToolset intact when
// saveToolset is false).
func UpdateTurnMetadata(ctx context.Context, store Store, sess *Session, saveToolset bool) error {
	return persistTurnMetadata(ctx, store, sess, saveToolset, false)
}

// RollbackTurnMetadata persists a checkpoint-restored session via
// turnSessionGenUpdater with rollback=true (falling back to store.UpdateSession)
// so discarded tokens, cost, and instruction context are rolled back instead
// of preserved by monotonic MAX/COALESCE guards, while keeping Starred and
// untouched host attributes intact.
func RollbackTurnMetadata(ctx context.Context, store Store, sess *Session, saveToolset bool) error {
	return persistTurnMetadata(ctx, store, sess, saveToolset, true)
}

func persistTurnMetadata(ctx context.Context, store Store, sess *Session, saveToolset, rollback bool) error {
	if updater, ok := store.(turnSessionGenUpdater); ok {
		snapGen, didSaveToolset, err := updater.updateTurnSession(ctx, sess, saveToolset, rollback)
		if err != nil {
			return err
		}
		sess.clearDirtyStateUpTo(snapGen, didSaveToolset)
		return nil
	}
	snapGen := sess.dirtyGeneration()
	if !rollback {
		if updater, ok := store.(TurnSessionUpdater); ok {
			if err := updater.UpdateTurnSession(ctx, sess, saveToolset); err != nil {
				return err
			}
			sess.clearDirtyStateUpTo(snapGen, saveToolset)
			return nil
		}
	}
	if err := store.UpdateSession(ctx, sess); err != nil {
		return err
	}
	sess.clearDirtyStateUpTo(snapGen, true)
	return nil
}

func (s *Session) hasDirtyToolset() bool {
	if s == nil {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.dirtyFields&dirtyToolset != 0
}

func mergeTurnAttributes(existing, caller map[string]string, dirtyAttrs map[string]struct{}, saveToolset bool) map[string]string {
	merged := make(map[string]string, len(existing))
	for k, v := range existing {
		if saveToolset && IsToolsetAttributeKey(k) {
			continue
		}
		merged[k] = v
	}
	if saveToolset {
		for k, v := range caller {
			if IsToolsetAttributeKey(k) {
				merged[k] = v
			}
		}
	}
	for k := range dirtyAttrs {
		if saveToolset && IsToolsetAttributeKey(k) {
			continue
		}
		if v, ok := caller[k]; ok {
			merged[k] = v
		} else {
			delete(merged, k)
		}
	}
	return merged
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
