package session

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/tools"
)

// toolsetInstructionGroup holds the instructions the agent's toolsets bring.
const toolsetInstructionGroup = "core/toolset-instructions"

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

// InstructionUpdate records an append-only change at a [ConversationItems]
// boundary. Content is empty when only the tools or the effort changed.
type InstructionUpdate struct {
	chat.PromptUpdate

	Position int    `json:"position"`
	Content  string `json:"content"`
}

// InstructionContextState separates the frozen epoch snapshot from current
// values. An epoch is a stretch of conversation whose prompt prefix stays the
// same; a change that cannot be appended starts a new one.
type InstructionContextState struct {
	EpochStart int                         `json:"epoch_start"`
	Order      []string                    `json:"order,omitempty"`
	Initial    map[string]InstructionValue `json:"initial,omitempty"`
	Current    map[string]InstructionValue `json:"current,omitempty"`
	Updates    []InstructionUpdate         `json:"updates,omitempty"`

	// Agent is the agent the epoch belongs to, and AgentHash its own
	// instructions. Both are empty in sessions stored before they were tracked.
	Agent     string `json:"agent,omitempty"`
	AgentHash string `json:"agent_hash,omitempty"`
	// Tools and Effort are what the epoch started with.
	Tools  []tools.Tool `json:"tools,omitempty"`
	Effort string       `json:"effort,omitempty"`
}

// EffortObservation is the effort of a model that takes effort changes as
// part of the conversation.
type EffortObservation struct {
	// Level is the provider's name for the level, empty for the model default.
	Level string
	// Appendable reports whether the model accepts a change of level in the
	// middle of a conversation.
	Appendable bool
}

// PromptObservation is the prompt of the next model call.
type PromptObservation struct {
	Agent   *agent.Agent
	Sources []InstructionSource
	Tools   []tools.Tool
	// Effort is nil for a model whose effort is not part of the conversation.
	Effort *EffortObservation
}

// PreparePrompt observes everything the next model call puts before the
// conversation. The starting prompt stays frozen; what changed since is
// appended at the current position. It returns whether the state changed.
func (s *Session) PreparePrompt(prompt PromptObservation) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	declared := declareTools(prompt.Tools)
	return s.prepareInstructionContextLocked(slices.Concat(toolsetSources(prompt.Agent), prompt.Sources),
		func(state *InstructionContextState) (chat.PromptUpdate, string) {
			return state.observeRequest(prompt.Agent, declared, prompt.Effort)
		},
		func(state *InstructionContextState) {
			state.Agent, state.AgentHash = prompt.Agent.Name(), agentHash(prompt.Agent)
			state.Tools = declared
			if prompt.Effort != nil {
				state.Effort = prompt.Effort.Level
			}
		})
}

// PrepareInstructionContext is [Session.PreparePrompt] for dynamic context
// alone: the agent's instructions, tools and effort are left untracked.
func (s *Session) PrepareInstructionContext(sources []InstructionSource) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.prepareInstructionContextLocked(sources, nil, nil)
}

// prepareInstructionContextLocked diffs sources against the state. observe
// adds what else changed, or the reason why it cannot be appended; begin
// records it as the start of a new epoch.
func (s *Session) prepareInstructionContextLocked(
	sources []InstructionSource,
	observe func(*InstructionContextState) (chat.PromptUpdate, string),
	begin func(*InstructionContextState),
) bool {
	state := s.InstructionContext
	created := state == nil
	if created {
		if slices.ContainsFunc(sources, func(source InstructionSource) bool { return !source.Available }) {
			return false
		}
		state = &InstructionContextState{EpochStart: -1}
	}
	if state.Initial == nil {
		state.Initial = make(map[string]InstructionValue)
	}
	if state.Current == nil {
		state.Current = make(map[string]InstructionValue)
	}
	s.InstructionContext = state

	items := ConversationItems(s.Messages)
	latestSummary := -1
	for i := range slices.Backward(items) {
		if items[i].Summary != "" {
			latestSummary = i
			break
		}
	}

	var update chat.PromptUpdate
	var reset string
	switch {
	case created:
		reset = "first request"
	case latestSummary > state.EpochStart:
		reset = "conversation compacted"
	case slices.ContainsFunc(state.Updates, func(u InstructionUpdate) bool { return u.Position > len(items) }):
		reset = "conversation cut back past an update"
	case observe != nil:
		update, reset = observe(state)
	}

	rendered := state.observeSources(sources)

	if reset != "" {
		slog.Debug("Starting a new prompt prefix", "session_id", s.ID, "reason", reset)
		state.EpochStart = latestSummary
		state.Initial = maps.Clone(state.Current)
		state.Order = epochOrder(sources, state)
		state.Updates = nil
		if begin != nil {
			begin(state)
		}
		return true
	}
	if len(rendered) == 0 && update.IsZero() {
		return false
	}

	content := ""
	if len(rendered) > 0 {
		content = "<system-update>\n" + strings.Join(rendered, "\n\n") + "\n</system-update>"
	}
	state.Updates = append(state.Updates, InstructionUpdate{Position: len(items), Content: content, PromptUpdate: update})
	return true
}

// observeSources moves Current to sources and returns the text of each change.
func (state *InstructionContextState) observeSources(sources []InstructionSource) []string {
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
	return rendered
}

// observeRequest returns the change of tools and effort since the last
// request, or the reason why the request needs a new epoch: instructions the
// agent was given are replaced rather than contradicted later on.
func (state *InstructionContextState) observeRequest(a *agent.Agent, current []tools.Tool, effort *EffortObservation) (chat.PromptUpdate, string) {
	var update chat.PromptUpdate
	if state.Agent != a.Name() {
		return update, "different agent"
	}
	if state.AgentHash != agentHash(a) {
		return update, "agent instructions changed"
	}

	declared, offered, level := state.effective()
	present := make(map[string]bool, len(current))
	for _, tool := range current {
		present[tool.Name] = true
		known, ok := declared[tool.Name]
		if ok && !sameDeclaration(known, tool) {
			return update, fmt.Sprintf("definition of tool %q changed", tool.Name)
		}
		if !offered[tool.Name] {
			update.ToolsAdded = append(update.ToolsAdded, tool)
		}
	}
	update.ToolsRemoved = slices.DeleteFunc(slices.Sorted(maps.Keys(offered)), func(name string) bool { return present[name] })

	if effort != nil && effort.Level != level {
		// The model default is not a level a later message can name.
		if effort.Level == "" || !effort.Appendable {
			return update, fmt.Sprintf("effort changed from %q to %q", level, effort.Level)
		}
		update.Effort = effort.Level
	}
	return update, ""
}

// effective replays the updates of the epoch: every definition declared in
// it, the tools on offer, and the effort.
func (state *InstructionContextState) effective() (declared map[string]tools.Tool, offered map[string]bool, effort string) {
	declared, offered, effort = make(map[string]tools.Tool), make(map[string]bool), state.Effort
	add := func(added []tools.Tool) {
		for _, tool := range added {
			declared[tool.Name], offered[tool.Name] = tool, true
		}
	}
	add(state.Tools)
	for _, update := range state.Updates {
		add(update.ToolsAdded)
		for _, name := range update.ToolsRemoved {
			delete(offered, name)
		}
		if update.Effort != "" {
			effort = update.Effort
		}
	}
	return declared, offered, effort
}

// tracks reports whether state holds the whole prompt of a, not only its
// dynamic context.
func (state *InstructionContextState) tracks(a *agent.Agent) bool {
	return state != nil && state.Agent != "" && state.Agent == a.Name()
}

// declareTools keeps what the model sees of each tool, in the form it has
// after a reload, so a stored session sends the same bytes.
func declareTools(current []tools.Tool) []tools.Tool {
	current = tools.WithoutSearchOnly(current)
	declared := make([]tools.Tool, 0, len(current))
	for _, tool := range current {
		declaration := tools.Tool{Name: tool.Name, Description: tool.Description, Parameters: tool.Parameters}
		var stored tools.Tool
		if data, err := json.Marshal(declaration); err != nil || json.Unmarshal(data, &stored) != nil {
			stored = declaration
		}
		declared = append(declared, stored)
	}
	return declared
}

func sameDeclaration(a, b tools.Tool) bool {
	left, leftErr := json.Marshal(a)
	right, rightErr := json.Marshal(b)
	return leftErr == nil && rightErr == nil && bytes.Equal(left, right)
}

func agentHash(a *agent.Agent) string {
	contents := []string{}
	for _, message := range buildAgentSystemMessages(a) {
		contents = append(contents, message.Content)
	}
	return contentHash(contents)
}

func toolsetSources(a *agent.Agent) []InstructionSource {
	var sources []InstructionSource
	seen := make(map[string]int)
	for _, toolSet := range a.ToolSets() {
		instructions := tools.GetInstructions(toolSet)
		if instructions == "" {
			continue
		}
		name := tools.GetName(toolSet)
		if name == "" {
			name = tools.DescribeToolSet(toolSet)
		}
		key := toolsetInstructionGroup + "/" + name
		seen[key]++
		if n := seen[key]; n > 1 {
			key = fmt.Sprintf("%s#%d", key, n)
		}
		sources = append(sources, InstructionSource{
			Key: key, Group: toolsetInstructionGroup, Label: name + " tools", Content: instructions, Available: true,
		})
	}
	// The marker lets the last toolset with instructions go away.
	return append(sources, InstructionSource{Group: toolsetInstructionGroup, CompleteGroup: true, SetMarker: true, Available: true})
}

// epochOrder lists the current values in the order of sources; values that
// could not be read this time keep their place at the end.
func epochOrder(sources []InstructionSource, state *InstructionContextState) []string {
	var order []string
	for _, source := range sources {
		if _, ok := state.Current[source.Key]; ok {
			order = appendMissing(order, source.Key)
		}
	}
	for _, key := range state.Order {
		if _, ok := state.Current[key]; ok {
			order = appendMissing(order, key)
		}
	}
	return order
}

func instructionValue(source InstructionSource) InstructionValue {
	return InstructionValue{
		Hash:           contentHash(source.Content),
		Path:           source.Path,
		Group:          source.Group,
		Label:          sourceLabel(source),
		Content:        source.Content,
		RemovedContent: source.RemovedContent,
	}
}

func contentHash(content any) string {
	encoded, _ := json.Marshal(content)
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:])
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

func cloneInstructionContext(state *InstructionContextState) *InstructionContextState {
	if state == nil {
		return nil
	}
	clone := *state
	clone.Order = slices.Clone(state.Order)
	clone.Initial = maps.Clone(state.Initial)
	clone.Current = maps.Clone(state.Current)
	clone.Updates = slices.Clone(state.Updates)
	return &clone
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
	return cloneInstructionContext(s.InstructionContext)
}

func instructionMessages(state *InstructionContextState, a *agent.Agent) ([]chat.Message, []InstructionUpdate) {
	initial := make([]chat.Message, 0, len(state.Initial))
	for _, key := range state.Order {
		value, ok := state.Initial[key]
		if !ok || strings.TrimSpace(value.Content) == "" {
			continue
		}
		// Another agent brings its own toolsets.
		if value.Group == toolsetInstructionGroup && !state.tracks(a) {
			continue
		}
		initial = append(initial, chat.Message{Role: chat.MessageRoleSystem, Content: value.Content})
	}
	return initial, state.Updates
}
