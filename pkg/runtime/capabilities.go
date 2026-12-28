package runtime

import (
	"context"

	"github.com/docker/docker-agent/pkg/effort"
	"github.com/docker/docker-agent/pkg/runtime/modelcatalog"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/sessiontitle"
	"github.com/docker/docker-agent/pkg/tools"
	"github.com/docker/docker-agent/pkg/tools/builtin/skills"
)

// SkillsRuntime is an optional capability of runtimes that expose local skills
// discovery, content loading, and forked skill execution.
type SkillsRuntime interface {
	// CurrentAgentSkillsToolset returns the skills toolset for the current agent,
	// or nil if skills are not enabled.
	CurrentAgentSkillsToolset() *skills.ToolSet

	// ReadSkillContent loads a skill for sess without executing embedded commands.
	ReadSkillContent(ctx context.Context, sess *session.Session, name string) (string, error)

	// RunSkillFork executes a `context: fork` skill as an isolated sub-session of sess.
	// Returns a ToolCallResult carrying the sub-agent's last assistant message, or a
	// user-facing error reason; err is non-nil only for unexpected runtime failures.
	RunSkillFork(ctx context.Context, sess *session.Session, args skills.RunSkillArgs, events EventSink) (*tools.ToolCallResult, error)
}

// TitleGeneratorProvider is an optional capability of runtimes that can
// generate session titles locally.
type TitleGeneratorProvider interface {
	// TitleGenerator returns a generator for automatic session titles, or nil
	// if no configured model is a usable title candidate.
	TitleGenerator(ctx context.Context) *sessiontitle.Generator
}

// PermissionsProvider is an optional capability of runtimes that expose
// team-level tool permission patterns.
type PermissionsProvider interface {
	// PermissionsInfo returns the team-level permission patterns (allow/ask/deny),
	// or nil if no permissions are configured.
	PermissionsInfo() *PermissionsInfo
}

// ToolsChangedSubscriber is an optional capability of runtimes that emit
// out-of-band tool-list change events (e.g. MCP ToolListChanged notifications).
type ToolsChangedSubscriber interface {
	// OnToolsChanged registers a handler invoked outside of any RunStream when
	// a toolset reports a tool list change. A nil handler unregisters.
	OnToolsChanged(handler func(Event))
}

// ElicitationRequestSubscriber is an optional capability of runtimes that
// deliver MCP elicitation requests through a dedicated out-of-band sink.
type ElicitationRequestSubscriber interface {
	// OnElicitationRequest registers a handler invoked whenever an MCP toolset
	// raises an elicitation request, regardless of which stream is active.
	// A nil handler unregisters.
	OnElicitationRequest(handler func(Event))
}

// ModelSwitcher is an optional capability of runtimes that support switching
// an agent's model at runtime and listing available model choices.
type ModelSwitcher interface {
	// SetAgentModel sets a model override for the named agent.
	// modelRef can be:
	//   - "" (empty) to clear the override and use the agent's default model
	//   - A model name from the config (e.g., "my_fast_model")
	//   - An inline spec (e.g., "openai/gpt-4o")
	SetAgentModel(ctx context.Context, agentName, modelRef string) error

	// AvailableModels returns the models the user can pick from in the
	// /model picker. Returns nil when model switching is not configured;
	// see SupportsModelSwitching for a cheap pre-check.
	AvailableModels(ctx context.Context) []modelcatalog.ModelChoice

	// SupportsModelSwitching reports whether SetAgentModel and
	// AvailableModels are wired for this runtime. Use it to gate UI
	// affordances (e.g. show /model in the menu) without paying the
	// cost of AvailableModels.
	SupportsModelSwitching() bool
}

// ThinkingLevelController is an optional capability of runtimes that can
// adjust an agent's thinking-effort level at runtime.
type ThinkingLevelController interface {
	// CycleAgentThinkingLevel advances the named agent's thinking-effort
	// level to the next value in its provider's cycle (wrapping around),
	// applies it as a runtime model override, and returns the newly
	// selected level. Returns [ErrUnsupported] for models that don't
	// support thinking-effort selection.
	CycleAgentThinkingLevel(ctx context.Context, agentName string) (effort.Level, error)

	// SetAgentThinkingLevel sets the named agent's thinking-effort level to
	// the requested value, applies it as a runtime model override, and
	// returns the applied level. The level must be one the current model
	// supports. Returns [ErrUnsupported] for models that don't support
	// thinking-effort selection.
	SetAgentThinkingLevel(ctx context.Context, agentName string, level effort.Level) (effort.Level, error)
}

// MCPPromptRunner is an optional capability of runtimes that expose MCP
// prompts from the active agent's toolsets.
type MCPPromptRunner interface {
	// CurrentMCPPrompts returns MCP prompts available from the current agent's toolsets.
	// Returns an empty map if no MCP prompts are available.
	CurrentMCPPrompts(ctx context.Context) map[string]tools.PromptInfo

	// ExecuteMCPPrompt executes a named MCP prompt with the given arguments.
	ExecuteMCPPrompt(ctx context.Context, promptName string, arguments map[string]string) (string, error)
}

// ToolsetManager is an optional capability of runtimes that report toolset
// lifecycle statuses and support restarting toolsets.
type ToolsetManager interface {
	// CurrentAgentToolsetStatuses returns lifecycle status for each toolset of
	// the active agent (name, kind, state, last error, restart count).
	// Used by the /tools dialog. Best-effort: toolsets that don't expose
	// state appear with State == StateStopped/Ready as appropriate.
	CurrentAgentToolsetStatuses() []tools.ToolsetStatus

	// RestartToolset finds the named toolset on the active agent and asks
	// its supervisor to drop the current session and reconnect. Returns
	// an error if no toolset matches name or the toolset does not
	// implement tools.Restartable.
	RestartToolset(ctx context.Context, name string) error
}

// PauseController is an optional capability of runtimes that can pause and
// resume the run loop at iteration boundaries.
type PauseController interface {
	// TogglePause toggles whether the run loop is paused at iteration
	// boundaries. Returns the new state (true if now paused).
	TogglePause(ctx context.Context) (paused bool, err error)
}

var (
	_ Runtime                      = (*LocalRuntime)(nil)
	_ SkillsRuntime                = (*LocalRuntime)(nil)
	_ TitleGeneratorProvider       = (*LocalRuntime)(nil)
	_ PermissionsProvider          = (*LocalRuntime)(nil)
	_ ToolsChangedSubscriber       = (*LocalRuntime)(nil)
	_ ElicitationRequestSubscriber = (*LocalRuntime)(nil)
	_ ModelSwitcher                = (*LocalRuntime)(nil)
	_ ThinkingLevelController      = (*LocalRuntime)(nil)
	_ MCPPromptRunner              = (*LocalRuntime)(nil)
	_ ToolsetManager               = (*LocalRuntime)(nil)
	_ PauseController              = (*LocalRuntime)(nil)
)
