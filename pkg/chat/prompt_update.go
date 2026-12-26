package chat

import (
	"slices"

	"github.com/docker/docker-agent/pkg/tools"
)

// PromptUpdate is a change to what the model works with, at the point of the
// conversation where it happened. On a user message it goes with the readable
// Content, empty when only the fields below changed. On the first system
// message it is the starting point: the tools and effort the conversation
// began with.
//
// A provider that can express such changes renders them natively. The others
// get [LowerPromptUpdates].
type PromptUpdate struct {
	ToolsAdded   []tools.Tool `json:"tools_added,omitempty"`
	ToolsRemoved []string     `json:"tools_removed,omitempty"`
	// Effort is the provider's own name for the effort level.
	Effort string `json:"effort,omitempty"`
}

// IsZero reports whether u changes neither the tools nor the effort.
func (u *PromptUpdate) IsZero() bool {
	return u == nil || len(u.ToolsAdded) == 0 && len(u.ToolsRemoved) == 0 && u.Effort == ""
}

// IsPromptUpdate reports whether m stands for a change made by the
// application rather than for something the user said.
func (m *Message) IsPromptUpdate() bool {
	return m.Role == MessageRoleUser && m.PromptUpdate != nil
}

// LowerPromptUpdates keeps only the readable part of prompt updates, for a
// provider that is given the current tools and effort with each request.
func LowerPromptUpdates(messages []Message) []Message {
	if !slices.ContainsFunc(messages, func(m Message) bool { return m.PromptUpdate != nil }) {
		return messages
	}
	lowered := make([]Message, 0, len(messages))
	for _, m := range messages {
		if m.PromptUpdate != nil {
			m.PromptUpdate = nil
			if m.Content == "" && len(m.MultiContent) == 0 {
				continue
			}
		}
		lowered = append(lowered, m)
	}
	return lowered
}

// PromptHistory is what the prompt updates of a conversation add up to.
type PromptHistory struct {
	// StartTools and StartEffort are what the conversation began with.
	StartTools  []tools.Tool
	StartEffort string
	// LaterTools are the tools first offered afterwards, in order.
	LaterTools []tools.Tool
	// Unavailable names the tools that were taken away and not offered again.
	Unavailable []string
	// Effort is the level after the last update.
	Effort string
}

// ReadPromptHistory replays the prompt updates in messages. It returns false
// when they carry no starting point.
func ReadPromptHistory(messages []Message) (PromptHistory, bool) {
	start := slices.IndexFunc(messages, func(m Message) bool { return m.Role == MessageRoleSystem && m.PromptUpdate != nil })
	if start < 0 {
		return PromptHistory{}, false
	}
	baseline := messages[start].PromptUpdate
	history := PromptHistory{StartTools: baseline.ToolsAdded, StartEffort: baseline.Effort, Effort: baseline.Effort}
	declared := make(map[string]bool)
	for _, tool := range baseline.ToolsAdded {
		declared[tool.Name] = true
	}
	for i := range messages {
		if !messages[i].IsPromptUpdate() {
			continue
		}
		update := messages[i].PromptUpdate
		for _, tool := range update.ToolsAdded {
			history.Unavailable = slices.DeleteFunc(history.Unavailable, func(name string) bool { return name == tool.Name })
			if !declared[tool.Name] {
				declared[tool.Name] = true
				history.LaterTools = append(history.LaterTools, tool)
			}
		}
		history.Unavailable = append(history.Unavailable, update.ToolsRemoved...)
		if update.Effort != "" {
			history.Effort = update.Effort
		}
	}
	return history, true
}

// WithoutEffortUpdates drops effort changes, for a request to a model other
// than the one they were recorded for.
func WithoutEffortUpdates(messages []Message) []Message {
	messages = slices.Clone(messages)
	for i := range messages {
		if messages[i].IsPromptUpdate() && messages[i].PromptUpdate.Effort != "" {
			update := *messages[i].PromptUpdate
			update.Effort = ""
			messages[i].PromptUpdate = &update
		}
	}
	return messages
}
