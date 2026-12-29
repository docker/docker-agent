package runtime

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/runtime/inspection"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/team"
	"github.com/docker/docker-agent/pkg/tools"
)

type toolsetDeps struct {
	team                *team.Team
	ctx                 func() context.Context
	currentAgent        func() *agent.Agent
	resolveSessionAgent func(sess *session.Session) *agent.Agent
	telemetry           Telemetry
}

// toolsetCoordinator owns toolset lifecycle configuration, tool-list change
// subscriptions, extra skill toolset runs, MCP prompt discovery/execution,
// and per-turn tool listing/filtering for a LocalRuntime.
type toolsetCoordinator struct {
	deps toolsetDeps

	managedOAuth              bool
	unmanagedOAuthRedirectURI string

	// toolListTimeout bounds how long EmitStartupInfo waits for a single
	// toolset to enumerate its tools before skipping it, so one hung toolset
	// cannot stall the sidebar's "Loading tools…" state forever. Defaults to
	// defaultToolListTimeout; overridden via WithToolListTimeout.
	toolListTimeout time.Duration

	// toolStartTimeout bounds how long EmitStartupInfo waits for a single
	// toolset to start before skipping it for the startup sidebar pass.
	// Defaults to defaultToolStartTimeout; overridden via WithToolStartTimeout.
	toolStartTimeout time.Duration

	// onToolsChanged is called when an MCP toolset reports a tool list
	// change. Protected by toolsChangedMu because MCP change-notification
	// goroutines call emitToolsChanged concurrently. toolsChangedUnsubs holds
	// this runtime's subscriptions on ChangeSubscriber toolsets, released
	// on re-registration and at Close.
	toolsChangedMu     sync.RWMutex
	onToolsChanged     func(Event)
	toolsChangedUnsubs []func()

	extraToolsetRuns extraToolsetRuns
}

func (c *toolsetCoordinator) init(deps toolsetDeps) {
	c.deps = deps
}

func (c *toolsetCoordinator) currentAgent() *agent.Agent {
	if c.deps.currentAgent == nil {
		return nil
	}
	return c.deps.currentAgent()
}

func (c *toolsetCoordinator) close(ctx context.Context) error {
	c.setOnToolsChanged(nil)
	return c.extraToolsetRuns.close(ctx)
}

func (c *toolsetCoordinator) currentAgentStatuses() []tools.ToolsetStatus {
	return agentToolsetStatuses(c.currentAgent())
}

func (c *toolsetCoordinator) agentStatuses(name string) []tools.ToolsetStatus {
	if c.deps.team == nil {
		return nil
	}
	a, err := c.deps.team.Agent(name)
	if err != nil {
		return nil
	}
	return agentToolsetStatuses(a)
}

func agentToolsetStatuses(a *agent.Agent) []tools.ToolsetStatus {
	if a == nil {
		return nil
	}
	toolSets := a.ToolSets()
	statuses := make([]tools.ToolsetStatus, 0, len(toolSets))
	for _, ts := range toolSets {
		statuses = append(statuses, inspection.ToolsetStatus(ts))
	}
	return statuses
}

func (c *toolsetCoordinator) restartToolset(ctx context.Context, name string) error {
	a := c.currentAgent()
	if a == nil {
		return errors.New("no active agent")
	}
	found := false
	for _, ts := range a.ToolSets() {
		if inspection.ToolsetName(ts, tools.DescribeToolSet(ts)) != name {
			continue
		}
		found = true
		startable, ok := ts.(*tools.StartableToolSet)
		if ok && startable.CanRestart() {
			return startable.RestartIfSupported(ctx)
		}
	}
	if found {
		return fmt.Errorf("toolset %q does not support restart", name)
	}
	return fmt.Errorf("toolset %q not found", name)
}

// mcpPromptToolset is the subset of the MCP toolset's API the runtime needs
// for prompt discovery and execution. It is an interface (satisfied by
// *mcp.Toolset) so pkg/runtime does not import the MCP toolset package,
// which would link its whole dependency tree into every embedder.
type mcpPromptToolset interface {
	ListPrompts(ctx context.Context) ([]tools.PromptInfo, error)
	GetPrompt(ctx context.Context, name string, arguments map[string]string) (*mcp.GetPromptResult, error)
}

func (c *toolsetCoordinator) currentMCPPrompts(ctx context.Context) map[string]tools.PromptInfo {
	prompts := make(map[string]tools.PromptInfo)

	currentAgent := c.currentAgent()
	if currentAgent == nil {
		slog.WarnContext(ctx, "No current agent available for MCP prompt discovery")
		return prompts
	}

	for _, toolset := range currentAgent.ToolSets() {
		mcpToolsets := tools.FindAll[mcpPromptToolset](toolset)
		if len(mcpToolsets) == 0 {
			slog.DebugContext(ctx, "Toolset contains no MCP prompt provider", "type", fmt.Sprintf("%T", toolset))
			continue
		}
		for _, mcpToolset := range mcpToolsets {
			slog.DebugContext(ctx, "Found MCP toolset", "toolset", mcpToolset)
			maps.Copy(prompts, c.discoverMCPPrompts(ctx, mcpToolset))
		}
	}

	slog.DebugContext(ctx, "Discovered MCP prompts", "agent", currentAgent.Name(), "prompt_count", len(prompts))
	return prompts
}

// discoverMCPPrompts queries an MCP toolset for available prompts and converts them
// to PromptInfo structures. This method handles the MCP protocol communication
// and gracefully handles any errors during prompt discovery.
func (c *toolsetCoordinator) discoverMCPPrompts(ctx context.Context, toolset mcpPromptToolset) map[string]tools.PromptInfo {
	mcpPrompts, err := toolset.ListPrompts(ctx)
	if err != nil {
		slog.WarnContext(ctx, "Failed to list MCP prompts from toolset", "error", err)
		return nil
	}

	prompts := make(map[string]tools.PromptInfo, len(mcpPrompts))
	for _, mcpPrompt := range mcpPrompts {
		promptInfo := tools.PromptInfo{
			Name:        mcpPrompt.Name,
			Description: mcpPrompt.Description,
			Arguments:   make([]tools.PromptArgument, 0, len(mcpPrompt.Arguments)),
		}

		for _, arg := range mcpPrompt.Arguments {
			promptInfo.Arguments = append(promptInfo.Arguments, tools.PromptArgument{
				Name:        arg.Name,
				Description: arg.Description,
				Required:    arg.Required,
			})
		}

		prompts[mcpPrompt.Name] = promptInfo
		slog.DebugContext(ctx, "Discovered MCP prompt", "name", mcpPrompt.Name, "args_count", len(promptInfo.Arguments))
	}

	return prompts
}

func (c *toolsetCoordinator) executeMCPPrompt(ctx context.Context, promptName string, arguments map[string]string) (string, error) {
	currentAgent := c.currentAgent()
	if currentAgent == nil {
		return "", errors.New("no current agent available")
	}

	for _, toolset := range currentAgent.ToolSets() {
		for _, mcpToolset := range tools.FindAll[mcpPromptToolset](toolset) {
			result, err := mcpToolset.GetPrompt(ctx, promptName, arguments)
			if err != nil {
				// If error is "prompt not found", continue to next toolset
				if err.Error() == "prompt not found" {
					continue
				}
				return "", fmt.Errorf("error executing prompt '%s': %w", promptName, err)
			}

			if len(result.Messages) == 0 {
				return "No content returned from MCP prompt", nil
			}

			var content strings.Builder
			for i, message := range result.Messages {
				if i > 0 {
					content.WriteString("\n\n")
				}
				if textContent, ok := message.Content.(*mcp.TextContent); ok {
					content.WriteString(textContent.Text)
				} else {
					fmt.Fprintf(&content, "[Non-text content: %T]", message.Content)
				}
			}
			return content.String(), nil
		}
	}

	return "", fmt.Errorf("MCP prompt '%s' not found in any active toolset", promptName)
}

func (c *toolsetCoordinator) setOnToolsChanged(handler func(Event)) {
	previous := c.swapToolsChanged(handler)
	for _, unsub := range previous {
		unsub()
	}
}

func (c *toolsetCoordinator) swapToolsChanged(handler func(Event)) []func() {
	c.toolsChangedMu.Lock()
	defer c.toolsChangedMu.Unlock()

	c.onToolsChanged = handler
	previous := c.toolsChangedUnsubs
	c.toolsChangedUnsubs = nil
	if handler != nil {
		c.toolsChangedUnsubs = c.subscribeToolsChanged()
	}
	return previous
}

func (c *toolsetCoordinator) onToolsChangedHandler() func(Event) {
	c.toolsChangedMu.RLock()
	defer c.toolsChangedMu.RUnlock()
	return c.onToolsChanged
}

// emitToolsChanged is the callback registered on MCP toolsets. It re-reads
// the current agent's full tool list and pushes a ToolsetInfo event.
func (c *toolsetCoordinator) emitToolsChanged() {
	handler := c.onToolsChangedHandler()
	if handler == nil || c.deps.ctx == nil {
		return
	}
	ctx, cancel := context.WithTimeout(c.deps.ctx(), toolsChangedTimeout)
	defer cancel()
	a := c.currentAgent()
	if a == nil {
		return
	}
	agentTools, err := a.StartedTools(ctx)
	if err != nil {
		return
	}
	handler(ToolsetInfo(len(agentTools), false, a.Name()))
}

// getTools executes tool retrieval with automatic OAuth handling and applies
// the session's tool-visibility rules: exclusion filters, the skill
// sub-session allow-list and extra toolsets, then the internal tool-mode
// structured-output tool. The internal tool is appended after every session
// filter so a skill allow-list can never strip active enforcement, and it is
// omitted entirely for sessions that disable structured output (fork-mode
// skill children).
// emitLifecycleEvents controls whether MCPInitStarted/Finished are emitted;
// pass false when calling from reprobe to avoid spurious TUI spinner flicker.
func (c *toolsetCoordinator) getTools(ctx context.Context, sess *session.Session, a *agent.Agent, sessionSpan trace.Span, events EventSink, emitLifecycleEvents bool) ([]tools.Tool, error) {
	if emitLifecycleEvents && len(a.ToolSets()) > 0 {
		events.Emit(MCPInitStarted(a.Name()))
		defer func() { events.Emit(MCPInitFinished(a.Name())) }()
	}

	// Catalog tools ride through the same session filters below.
	agentTools, err := listAgentTools(ctx, a)
	if err == nil {
		agentTools = filterExcludedTools(agentTools, sess.ExcludedTools)
		agentTools = c.skillSubSessionTools(ctx, sess, a, agentTools)
		// Tool-mode structured output rides on the same error path: a name
		// collision with the reserved internal tool or an uncompilable schema
		// must fail the turn loudly, not mask one of the two tools.
		agentTools, err = appendStructuredOutputTool(agentTools, sess, a)
		agentTools = appendClientTools(agentTools, sess.ClientTools)
	}
	if err != nil {
		slog.ErrorContext(ctx, "Failed to get agent tools", "agent", a.Name(), "error", err)
		if sessionSpan != nil {
			sessionSpan.RecordError(err)
			sessionSpan.SetStatus(codes.Error, "failed to get tools")
		}
		if c.deps.telemetry != nil {
			c.deps.telemetry.RecordError(ctx, err.Error())
		}
		return nil, err
	}

	slog.DebugContext(ctx, "Retrieved agent tools", "agent", a.Name(), "tool_count", len(agentTools))
	return agentTools, nil
}

// configureHandlers installs stable request-scoped dispatchers.
func (c *toolsetCoordinator) configureHandlers(a *agent.Agent) {
	for _, toolset := range a.ToolSets() {
		tools.ConfigureHandlers(toolset,
			tools.ScopedElicitationHandler,
			nil,
			c.managedOAuth,
			c.unmanagedOAuthRedirectURI,
		)
	}
}

// emitAgentWarnings drains and emits any pending toolset warnings as
// persistent TUI notifications. Failures ("start failed", "list failed")
// are surfaced so the user can act on them; recoveries are intentionally
// not emitted — "X is now available" reads as a spurious warning right
// after the user completes an OAuth dance, and adds no signal for other
// recoveries either.
func (c *toolsetCoordinator) emitAgentWarnings(a *agent.Agent, events EventSink) {
	warnings := a.DrainWarnings()
	if len(warnings) == 0 {
		return
	}
	slog.Warn("Tool setup partially failed; continuing", "agent", a.Name(), "warnings", warnings)
	events.Emit(Warning(formatToolWarning(a, warnings), a.Name()))
}

func formatToolWarning(a *agent.Agent, warnings []string) string {
	var builder strings.Builder
	fmt.Fprintf(&builder, "Some toolsets failed to initialize for agent '%s'.\n\nDetails:\n\n", a.Name())
	for _, warning := range warnings {
		fmt.Fprintf(&builder, "- %s\n", warning)
	}
	return strings.TrimSuffix(builder.String(), "\n")
}

// skillSubSessionTools augments the agent's tools for a fork-mode skill
// sub-session: it applies the skill's allowed-tools allow-list to the
// inherited agent tools, then appends the tools from the skill's assistive
// toolsets (which bypass the allow-list — the skill explicitly asked for
// them, so they also replace same-named inherited tools). It is a no-op for ordinary sessions that set neither field.
func (c *toolsetCoordinator) skillSubSessionTools(ctx context.Context, sess *session.Session, a *agent.Agent, agentTools []tools.Tool) []tools.Tool {
	if len(sess.AllowedTools) == 0 && len(sess.ExtraToolSets) == 0 {
		return agentTools
	}

	agentTools = slices.Clone(filterAllowedTools(agentTools, sess.AllowedTools))
	fromExtra := make(map[string]bool)

	for i, ts := range sess.ExtraToolSets {
		tools.ConfigureHandlers(ts,
			tools.ScopedElicitationHandler,
			nil,
			c.managedOAuth,
			c.unmanagedOAuthRedirectURI,
		)
		err := c.extraToolsetRuns.start(ctx, sess, i, ts)
		if errors.Is(err, errExtraToolsetStarting) {
			desc := tools.DescribeToolSet(ts)
			slog.DebugContext(ctx, "Skill toolset start still running; skipping for this turn",
				"agent", a.Name(), "toolset", desc)
			if errors.Is(err, errExtraToolsetStartBudget) {
				a.AddToolWarning(desc + " is still starting: the skill runs without its tools until it is ready")
			}
			continue
		}
		if err != nil {
			slog.WarnContext(ctx, "Skill toolset failed to start; skipping",
				"agent", a.Name(), "toolset", tools.DescribeToolSet(ts), "error", err)
			continue
		}
		extra, err := ts.Tools(ctx)
		if err != nil {
			slog.WarnContext(ctx, "Skill toolset listing failed; skipping",
				"agent", a.Name(), "toolset", tools.DescribeToolSet(ts), "error", err)
			continue
		}
		agentTools = mergeExtraTools(agentTools, extra, fromExtra)
	}
	return agentTools
}

// mergeExtraTools adds extra to agentTools in place, keeping names unique:
// providers such as Anthropic reject duplicates. An extra tool replaces an
// inherited one; between extra toolsets, tracked in fromExtra, the first wins.
func mergeExtraTools(agentTools, extra []tools.Tool, fromExtra map[string]bool) []tools.Tool {
	for _, tool := range extra {
		if fromExtra[tool.Name] {
			continue
		}
		fromExtra[tool.Name] = true
		if i := slices.IndexFunc(agentTools, func(t tools.Tool) bool { return t.Name == tool.Name }); i >= 0 {
			agentTools[i] = tool
			continue
		}
		agentTools = append(agentTools, tool)
	}
	return agentTools
}

// appendClientTools offers the session's client-executed tools. A tool of
// the agent keeps its name: a client tool never shadows it.
func appendClientTools(agentTools, client []tools.Tool) []tools.Tool {
	if len(client) == 0 {
		return agentTools
	}
	taken := make(map[string]bool, len(agentTools))
	for _, t := range agentTools {
		taken[t.Name] = true
	}
	for _, t := range client {
		if taken[t.Name] {
			continue
		}
		t.ClientExecuted = true
		if t.Parameters == nil {
			t.Parameters = map[string]any{"type": "object", "properties": map[string]any{}}
		}
		agentTools = append(agentTools, t)
	}
	return agentTools
}

// filterExcludedTools removes tools whose names appear in the excluded list.
// This is used by skill sub-sessions to prevent recursive run_skill calls.
func filterExcludedTools(agentTools []tools.Tool, excluded []string) []tools.Tool {
	if len(excluded) == 0 {
		return agentTools
	}
	excludeSet := make(map[string]bool, len(excluded))
	for _, name := range excluded {
		excludeSet[name] = true
	}
	filtered := make([]tools.Tool, 0, len(agentTools))
	for _, t := range agentTools {
		if !excludeSet[t.Name] {
			filtered = append(filtered, t)
		}
	}
	return filtered
}

// filterAllowedTools keeps only tools whose names match an entry in allowed
// (filepath.Match-style glob, falling back to an exact match). An empty
// allow-list imposes no restriction. Used by fork-mode skill sub-sessions
// that declare an allowed-tools list.
func filterAllowedTools(agentTools []tools.Tool, allowed []string) []tools.Tool {
	if len(allowed) == 0 {
		return agentTools
	}
	filtered := make([]tools.Tool, 0, len(agentTools))
	for _, t := range agentTools {
		if toolNameMatchesAny(t.Name, allowed) {
			filtered = append(filtered, t)
		}
	}
	return filtered
}

// toolNameMatchesAny reports whether name matches any of the patterns. Each
// pattern is tried as a filepath.Match glob; a malformed pattern falls back
// to an exact string comparison.
func toolNameMatchesAny(name string, patterns []string) bool {
	for _, p := range patterns {
		if p == name {
			return true
		}
		if ok, err := filepath.Match(p, name); err == nil && ok {
			return true
		}
	}
	return false
}
