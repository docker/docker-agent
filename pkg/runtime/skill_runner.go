package runtime

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/telemetry/genai"
	"github.com/docker/docker-agent/pkg/tools"
	"github.com/docker/docker-agent/pkg/tools/builtin/skills"
)

// handleRunSkill unmarshals the run_skill tool arguments and delegates to
// runSkillFork.
func (r *LocalRuntime) handleRunSkill(ctx context.Context, sess *session.Session, toolCall tools.ToolCall, evts EventSink, rt tools.Runtime, caller *agent.Agent) (*tools.ToolCallResult, error) {
	var args skills.RunSkillArgs
	if err := tools.UnmarshalToolArguments(ctx, toolCall, &args); err != nil {
		return nil, fmt.Errorf("invalid arguments: %w", err)
	}
	return r.runSkillFork(ctx, sess, args, evts, rt, caller)
}

// RunSkillFork executes a `context: fork` skill as an isolated sub-session.
// The expanded SKILL.md body becomes the child's first user message; the
// agent's own system prompt is preserved. Entry point for callers outside a
// tool call (the App's slash-command path); run_skill goes through
// [LocalRuntime.handleRunSkill].
func (r *LocalRuntime) RunSkillFork(ctx context.Context, sess *session.Session, args skills.RunSkillArgs, evts EventSink) (*tools.ToolCallResult, error) {
	return r.runSkillFork(ctx, sess, args, evts, nil, r.resolveSessionAgent(sess))
}

// runSkillFork prepares and runs the fork sub-session. rt is the in-flight
// tool call's runtime handle. Standalone invocations pass nil and skip embedded
// commands because no tool call exists to own an approval prompt.
func (r *LocalRuntime) runSkillFork(ctx context.Context, sess *session.Session, args skills.RunSkillArgs, evts EventSink, rt tools.Runtime, caller *agent.Agent) (*tools.ToolCallResult, error) {
	// Tool calls retain the caller captured before approval; slash commands resolve it once.
	if caller == nil {
		return nil, errors.New("no agent resolved for the calling session")
	}
	ca := caller.Name()

	st := agentSkillsToolset(caller)
	if st == nil {
		return tools.ResultError("no skills are available for agent " + ca), nil
	}

	toolRuntime := rt
	if rt == nil {
		rt = skillRuntime{runtime: r, agent: caller, sessionID: sess.ID}
	}

	prepared, errResult, err := st.PrepareForkSubSession(ctx, args, rt)
	if err != nil {
		return nil, err
	}
	if errResult != nil {
		return errResult, nil
	}

	// GenAI semconv describes a skill as a refinement of the tool call that
	// uses it: run_skill names its execute_tool span after the skill. A
	// slash command has no tool call, so it gets a span of its own, opened
	// before model resolution (inside WithAgentModel) so that is under it.
	skillAttrs := []attribute.KeyValue{attribute.String(genai.AttrSkillName, prepared.SkillName)}
	if genai.EmitLegacyAttributes() {
		skillAttrs = append(skillAttrs, attribute.String("skill", prepared.SkillName))
	}
	if toolRuntime != nil {
		span := r.toolSpan(ctx)
		span.SetName(genai.OperationExecuteTool + " " + skills.ToolNameRunSkill + " " + prepared.SkillName)
		span.SetAttributes(skillAttrs...)
	} else {
		skillAttrs = append(skillAttrs,
			attribute.String(genai.AttrAgentNameRuntime, ca),
			attribute.String(genai.AttrConversationID, sess.ID),
		)
		if genai.EmitLegacyAttributes() {
			skillAttrs = append(skillAttrs,
				attribute.String("agent", ca),
				attribute.String("session.id", sess.ID),
			)
		}
		var span trace.Span
		ctx, span = r.startSpan(ctx, "runtime.skill", trace.WithAttributes(skillAttrs...))
		defer span.End()
	}

	if err := confirmForkStartup(ctx, sess, prepared, toolRuntime); err != nil {
		return tools.ResultError(err.Error()), nil
	}

	slog.DebugContext(ctx, "Running skill as sub-agent",
		"agent", ca,
		"skill", prepared.SkillName,
		"task", prepared.Task,
	)

	// Apply the skill's optional model override for the sub-session.
	// On failure we log and fall back to the agent's current model;
	// restore is CAS-safe and always non-nil.
	if prepared.Model != "" {
		restore, err := r.WithAgentModel(ctx, ca, prepared.Model)
		defer restore()
		if err != nil {
			slog.WarnContext(ctx, "Failed to apply skill model override; using current model",
				"agent", ca,
				"skill", prepared.SkillName,
				"model", prepared.Model,
				"error", err,
			)
		} else {
			ctx = withoutConfiguredModelAgent(ctx, ca)
		}
	}

	// Skills are sub-sessions of the caller, not delegations, so the
	// runtime's currentAgent stays put and the delegation lineage is
	// inherited unchanged (no DelegationLineage: not a delegation edge).
	// Pin the child so a concurrent agent switch cannot change which agent consumes the skill.
	return r.delegation.runForwarding(ctx, sess, caller, evts, delegationRequest{
		Task:                prepared.Task,
		SystemMessage:       skills.BuildSkillSystemMessage(prepared, sess.AttachedFilesSnapshot()),
		ImplicitUserMessage: skills.BuildSkillUserMessage(prepared),
		AgentName:           ca,
		Title:               "Skill: " + prepared.SkillName,
		ToolsApproved:       sess.IsToolsApproved(),
		SafetyPolicy:        sess.GetSafetyPolicy(),
		Permissions:         sess.ClonePermissions(),
		NonInteractive:      sess.NonInteractive,
		PinAgent:            true,
		AllowHandoffs:       true,
		ExcludedTools:       []string{skills.ToolNameRunSkill},
		AllowedTools:        prepared.AllowedTools,
		ExtraToolSets:       prepared.ToolSets,
		// A fork skill's answer is free-form text consumed by the calling
		// agent, not the agent's schema-constrained final output, so the
		// child is exempt from tool-mode structured-output enforcement.
		DisableStructuredOutput: true,
	})
}

// confirmForkStartup keeps the pre-hint approval boundary for fork skills
// whose toolsets start background work. Listing those tools can spawn a stdio
// MCP server before the child dispatcher sees any call, so ask (or deny under
// restricted) before the child session starts them. Strict already approved
// the launch; autonomous intentionally does not prompt.
func confirmForkStartup(ctx context.Context, sess *session.Session, prepared *skills.PreparedSkillFork, rt tools.Runtime) error {
	if rt == nil || !hasStartableToolSet(prepared.ToolSets) {
		return nil
	}
	switch sess.GetSafetyPolicy() {
	case "", session.SafetyPolicyBalanced, session.SafetyPolicyRestricted:
	default:
		return nil
	}
	_, err := rt.ConfirmAndRun(ctx, tools.ConfirmedRun{
		ToolName: skills.ToolNameRunSkill,
		Args:     map[string]any{"name": prepared.SkillName, "task": prepared.Task},
		Metadata: map[string]string{"skill": prepared.SkillName, "reason": "startup"},
	}, func(context.Context, tools.ConfirmedRun) (string, error) {
		return "", nil
	})
	return err
}

func hasStartableToolSet(toolsets []tools.ToolSet) bool {
	for _, ts := range toolsets {
		if _, ok := tools.As[tools.Startable](ts); ok {
			return true
		}
		if _, ok := tools.As[tools.Runnable](ts); ok {
			return true
		}
	}
	return false
}
