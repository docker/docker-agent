package runtime

import (
	"context"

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

var (
	_ Runtime                      = (*LocalRuntime)(nil)
	_ SkillsRuntime                = (*LocalRuntime)(nil)
	_ TitleGeneratorProvider       = (*LocalRuntime)(nil)
	_ PermissionsProvider          = (*LocalRuntime)(nil)
	_ ToolsChangedSubscriber       = (*LocalRuntime)(nil)
	_ ElicitationRequestSubscriber = (*LocalRuntime)(nil)
)
