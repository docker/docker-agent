package session

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"maps"
	"slices"
	"strings"

	"github.com/docker/docker-agent/pkg/chat"
)

// InstructionSource is one independently changing piece of trusted context.
type InstructionSource struct {
	Path           string
	Key            string
	Group          string
	Label          string
	Content        string
	ChangedContent string
	RemovedContent string
	Removed        bool
	Available      bool
	CompleteGroup  bool
	SetMarker      bool
}

// InstructionValue is a content-addressed instruction value.
type InstructionValue struct {
	Path           string `json:"path,omitempty"`
	Hash           string `json:"hash"`
	Group          string `json:"group,omitempty"`
	Label          string `json:"label,omitempty"`
	Content        string `json:"content"`
	RemovedContent string `json:"removed_content,omitempty"`
}

// InstructionUpdate records an append-only context change at a [ConversationItems] boundary.
type InstructionUpdate struct {
	Position int    `json:"position"`
	Content  string `json:"content"`
}

// InstructionContextState separates the frozen epoch snapshot from current values.
type InstructionContextState struct {
	EpochStart int                         `json:"epoch_start"`
	Order      []string                    `json:"order,omitempty"`
	Initial    map[string]InstructionValue `json:"initial,omitempty"`
	Current    map[string]InstructionValue `json:"current,omitempty"`
	Updates    []InstructionUpdate         `json:"updates,omitempty"`
}

// Clone returns a deep copy of the instruction context state.
func (state *InstructionContextState) Clone() *InstructionContextState {
	if state == nil {
		return nil
	}
	return &InstructionContextState{
		EpochStart: state.EpochStart,
		Order:      slices.Clone(state.Order),
		Initial:    maps.Clone(state.Initial),
		Current:    maps.Clone(state.Current),
		Updates:    slices.Clone(state.Updates),
	}
}

// Messages returns the frozen initial system messages and a copy of the
// chronological instruction updates for prompt assembly.
func (state *InstructionContextState) Messages() ([]chat.Message, []InstructionUpdate) {
	if state == nil {
		return nil, nil
	}

	initial := make([]chat.Message, 0, len(state.Initial))
	for _, key := range state.Order {
		value, ok := state.Initial[key]
		if !ok || strings.TrimSpace(value.Content) == "" {
			continue
		}
		initial = append(initial, chat.Message{Role: chat.MessageRoleSystem, Content: value.Content})
	}
	return initial, slices.Clone(state.Updates)
}

// ObserveInstructionContext advances state with newly observed sources at the given conversation
// itemCount and latestSummary index. When state is nil, it initializes a fresh
// epoch snapshot once all sources are available.
func ObserveInstructionContext(state *InstructionContextState, sources []InstructionSource, itemCount, latestSummary int) (*InstructionContextState, bool) {
	if state == nil {
		for _, source := range sources {
			if !source.Available {
				return nil, false
			}
		}
		next := &InstructionContextState{
			EpochStart: -1,
			Initial:    make(map[string]InstructionValue),
			Current:    make(map[string]InstructionValue),
		}
		for _, source := range sources {
			if !source.Available || source.SetMarker || source.Removed || strings.TrimSpace(source.Content) == "" {
				continue
			}
			value := instructionValue(source)
			next.Order = append(next.Order, source.Key)
			next.Initial[source.Key] = value
			next.Current[source.Key] = value
		}
		return next, true
	}

	if state.Initial == nil {
		state.Initial = make(map[string]InstructionValue)
	}
	if state.Current == nil {
		state.Current = make(map[string]InstructionValue)
	}

	changed := false
	if latestSummary > state.EpochStart {
		state.EpochStart = latestSummary
		state.Initial = maps.Clone(state.Current)
		state.Updates = nil
		changed = true
	}

	completeGroups := make(map[string]bool)
	observedKeys := make(map[string]bool)
	for _, source := range sources {
		if source.Available && source.CompleteGroup && source.Group != "" {
			completeGroups[source.Group] = true
		}
		if source.Available && !source.SetMarker && source.Key != "" {
			observedKeys[source.Key] = true
		}
	}

	var rendered []string
	for _, source := range sources {
		if !source.Available || source.SetMarker || source.Key == "" {
			continue
		}
		previous, existed := state.Current[source.Key]
		if source.Removed || strings.TrimSpace(source.Content) == "" {
			if !existed {
				continue
			}
			delete(state.Current, source.Key)
			if source.RemovedContent != "" {
				rendered = append(rendered, source.RemovedContent)
			} else {
				rendered = append(rendered, "The context under \""+sourceLabel(source)+"\" no longer applies. Disregard it.")
			}
			continue
		}

		current := instructionValue(source)
		if existed && previous.Hash == current.Hash {
			continue
		}
		switch {
		case !existed:
			state.Order = appendMissing(state.Order, source.Key)
			rendered = append(rendered, "Additional context is now available under \""+sourceLabel(source)+"\":\n\n"+source.Content)
		case source.ChangedContent != "":
			rendered = append(rendered, source.ChangedContent)
		default:
			rendered = append(rendered, "The context under \""+sourceLabel(source)+"\" changed and supersedes the previous value:\n\n"+source.Content)
		}
		state.Current[source.Key] = current
	}
	for _, key := range state.Order {
		previous, exists := state.Current[key]
		if !exists || previous.Group == "" || !completeGroups[previous.Group] || observedKeys[key] {
			continue
		}
		delete(state.Current, key)
		if previous.RemovedContent != "" {
			rendered = append(rendered, previous.RemovedContent)
		} else {
			rendered = append(rendered, "The context under \""+previous.Label+"\" no longer applies. Disregard it.")
		}
	}
	if len(rendered) == 0 {
		return state, changed
	}

	state.Updates = append(state.Updates, InstructionUpdate{
		Position: itemCount,
		Content:  "<system-update>\n" + strings.Join(rendered, "\n\n") + "\n</system-update>",
	})
	return state, true
}

func instructionValue(source InstructionSource) InstructionValue {
	encoded, _ := json.Marshal(source.Content)
	sum := sha256.Sum256(encoded)
	return InstructionValue{
		Hash:           hex.EncodeToString(sum[:]),
		Path:           source.Path,
		Group:          source.Group,
		Label:          sourceLabel(source),
		Content:        source.Content,
		RemovedContent: source.RemovedContent,
	}
}

func sourceLabel(source InstructionSource) string {
	if source.Label != "" {
		return source.Label
	}
	return source.Key
}

func appendMissing(values []string, value string) []string {
	if !slices.Contains(values, value) {
		return append(values, value)
	}
	return values
}

// PrepareInstructionContext observes dynamic context before a model call. The
// initial snapshot remains frozen until compaction; later changes become
// append-only wrapped-user updates at the current history position.
func (s *Session) PrepareInstructionContext(sources []InstructionSource) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	items := ConversationItems(s.Messages)
	latestSummary := -1
	for i := range slices.Backward(items) {
		if items[i].Summary != "" {
			latestSummary = i
			break
		}
	}
	next, changed := ObserveInstructionContext(s.InstructionContext, sources, len(items), latestSummary)
	if !changed {
		return false
	}
	s.InstructionContext = next
	return true
}

// ClearInstructionContext removes a previously prepared cache-stable snapshot.
// It returns whether persisted session metadata changed.
func (s *Session) ClearInstructionContext() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.InstructionContext == nil {
		return false
	}
	s.InstructionContext = nil
	return true
}

// InstructionContextSnapshot copies retained instructions without holding a lock during checks.
func (s *Session) InstructionContextSnapshot() *InstructionContextState {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.InstructionContext.Clone()
}
