package runtime

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tools"
	"github.com/docker/docker-agent/pkg/tools/builtin/modelpicker"
)

// findModelPickerTool returns the Tool from the current agent's
// toolsets, or nil if the agent has no model_picker configured.
func findModelPickerTool(a *agent.Agent) *modelpicker.ToolSet {
	for _, ts := range a.ToolSets() {
		if mpt, ok := tools.Find[*modelpicker.ToolSet](ts); ok {
			return mpt
		}
	}
	return nil
}

// handleChangeModel handles the change_model tool call by switching the current agent's model.
func (r *LocalRuntime) handleChangeModel(ctx context.Context, sess *session.Session, a *agent.Agent, toolCall tools.ToolCall, events EventSink) (*tools.ToolCallResult, error) {
	var params modelpicker.ChangeModelArgs
	if err := tools.UnmarshalToolArguments(ctx, toolCall, &params); err != nil {
		return nil, fmt.Errorf("invalid arguments: %w", err)
	}

	if params.Model == "" {
		return tools.ResultError("model parameter is required"), nil
	}

	// Validate the requested model against the allowed list
	mpt := findModelPickerTool(a)
	if mpt == nil {
		return tools.ResultError("model_picker is not configured for this agent"), nil
	}
	allowed := mpt.AllowedModels()
	if !slices.Contains(allowed, params.Model) {
		return tools.ResultError(fmt.Sprintf(
			"model %q is not in the allowed list. Available models: %s",
			params.Model, strings.Join(allowed, ", "),
		)), nil
	}

	return r.setModelAndEmitInfo(ctx, sess, a, params.Model, events)
}

// handleRevertModel handles the revert_model tool call by reverting the current agent to its default model.
func (r *LocalRuntime) handleRevertModel(ctx context.Context, sess *session.Session, a *agent.Agent, events EventSink) (*tools.ToolCallResult, error) {
	return r.setModelAndEmitInfo(ctx, sess, a, "", events)
}

// setModelAndEmitInfo sets the model for the current agent and emits an updated
// AgentInfo event so the UI reflects the change. An empty modelRef reverts to
// the agent's default model.
func (r *LocalRuntime) setModelAndEmitInfo(ctx context.Context, sess *session.Session, a *agent.Agent, modelRef string, events EventSink) (*tools.ToolCallResult, error) {
	currentName := a.Name()
	if err := r.switchModel(ctx, sess, currentName, modelRef); err != nil {
		return tools.ResultError(fmt.Sprintf("failed to set model: %v", err)), nil
	}

	events.Emit(AgentInfo(a.Name(), r.getEffectiveModelID(ctx, a).String(), a.Description(), a.WelcomeMessage()))

	if modelRef == "" {
		slog.InfoContext(ctx, "Model reverted via model_picker tool", "agent", currentName)
		return tools.ResultSuccess("Model reverted to the agent's default model"), nil
	}
	slog.InfoContext(ctx, "Model changed via model_picker tool", "agent", currentName, "model", modelRef)
	return tools.ResultSuccess("Model changed to " + modelRef), nil
}

// switchModel sets the agent's model and stores the override on the session
// that gets resumed, as the user's model picker does. The override applies to
// the whole team, so a switch made in a sub-session is recorded on the root
// session. An isolated worktree task runs on a copy of the team, so its
// switches stay local.
func (r *LocalRuntime) switchModel(ctx context.Context, sess *session.Session, agentName, modelRef string) error {
	rootSession := sess.Root()
	if r.isolatedWorktree || rootSession.IsSubSession() {
		return r.SetAgentModel(ctx, agentName, modelRef)
	}
	root := r.root()
	if sess != rootSession && root.runs != nil {
		// A background task can still refer to the session instance from its launch.
		root.liveSessionsMu.Lock()
		if entry := root.liveSessions[rootSession.ID]; entry != nil {
			rootSession = entry.sess
		}
		root.liveSessionsMu.Unlock()
	}
	if err := r.applyModelSwitch(ctx, rootSession, agentName, modelRef); err != nil {
		return err
	}
	if err := r.sessionStore.UpdateSession(context.WithoutCancel(ctx), rootSession); err != nil {
		slog.WarnContext(ctx, "Failed to persist model override", "session_id", rootSession.ID, "agent", agentName, "error", err)
	}
	return nil
}

// applyModelSwitch does the part of a switch that parallel ones must not
// interleave with.
func (r *LocalRuntime) applyModelSwitch(ctx context.Context, sess *session.Session, agentName, modelRef string) error {
	root := r.root()
	root.modelSwitchMu.Lock()
	defer root.modelSwitchMu.Unlock()

	if _, err := r.setAgentModelInternal(ctx, agentName, modelRef); err != nil {
		return err
	}
	root.noteModelSwitch(ctx, sess, agentName, modelRef)
	sess.SetAgentModelOverride(agentName, modelRef)
	root.switchedFor[agentName] = sess.ID
	return nil
}
