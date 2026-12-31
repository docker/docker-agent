package runtime

import (
	"context"
	"fmt"
	"log/slog"
	"math"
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
	if r.delegation.isolatedWorktree || rootSession.IsSubSession() {
		return r.SetAgentModel(ctx, agentName, modelRef)
	}
	root := r.root()
	if durableModelRecoveryEnabled && sess != rootSession && root.runs != nil {
		return r.switchDetachedModel(ctx, rootSession, agentName, modelRef)
	}
	epoch, rev, _, err := r.applyModelSwitch(ctx, rootSession, agentName, modelRef)
	if err != nil {
		return err
	}
	r.persistModelDelta(ctx, rootSession, nil, map[string]uint64{agentName: rev}, nil, epoch)
	return nil
}

// switchDetachedModel performs the authoritative baseline read, live mutation,
// and delta persistence as one coordinated operation under modelPersistMu so
// neither recovery nor another detached worker can interleave a stale baseline.
func (r *LocalRuntime) switchDetachedModel(ctx context.Context, fallback *session.Session, agentName, modelRef string) error {
	root := r.root()
	root.modelPersistMu.Lock()
	defer root.modelPersistMu.Unlock()

	authSess, live := root.authoritativeRootSession(ctx, fallback)
	epoch, rev, appliedRev, err := r.applyModelSwitchDelivered(ctx, authSess, agentName, modelRef, live)
	if err != nil {
		return err
	}
	if persistedRevs, ok := r.persistModelDeltaLocked(ctx, authSess, map[string]string{agentName: modelRef}, map[string]uint64{agentName: rev}, map[string]uint64{agentName: appliedRev}, epoch); ok {
		root.markPendingModelSwitchPersisted(authSess.ID, agentName, appliedRev, persistedRevs[agentName])
	}
	return nil
}

// applyModelSwitch does the part of a switch that parallel ones must not
// interleave with, and returns the session's recovery epoch, mutation
// revision, and minted session override revision so stale or superseded writes
// are dropped.
func (r *LocalRuntime) applyModelSwitch(ctx context.Context, sess *session.Session, agentName, modelRef string) (uint64, uint64, uint64, error) {
	return r.applyModelSwitchDelivered(ctx, sess, agentName, modelRef, true)
}

func (r *LocalRuntime) applyModelSwitchDelivered(ctx context.Context, sess *session.Session, agentName, modelRef string, delivered bool) (uint64, uint64, uint64, error) {
	root := r.root()
	root.modelSwitchMu.Lock()
	defer root.modelSwitchMu.Unlock()

	snap, err := r.setAgentModelInternal(ctx, agentName, modelRef)
	if err != nil {
		return 0, 0, 0, err
	}
	root.noteModelSwitchDelivered(ctx, sess, agentName, modelRef, delivered)
	appliedRev, _ := sess.SetAgentModelOverrideIfRevAtMost(agentName, modelRef, math.MaxUint64)
	root.recordPendingModelSwitchRev(sess.ID, agentName, appliedRev)
	root.recordLiveModelSwitch(agentName, sess.ID, snap)
	rev := root.nextModelSwitchRevLocked(sess.ID, agentName)
	return root.modelRecoveryEpoch[sess.ID], rev, appliedRev, nil
}

// persistModelDelta writes model override updates to the session store when no
// recovery has occurred since epoch and each delta is still the latest revision
// for its agent. For detached/sub-session writes (non-empty deltas), it applies
// only those deltas onto the current stored session and stops on read failure
// rather than overwriting current metadata from a stale launch snapshot.
func (r *LocalRuntime) persistModelDelta(ctx context.Context, sess *session.Session, deltas map[string]string, revs, sessRevs map[string]uint64, epoch uint64) {
	root := r.root()
	root.modelPersistMu.Lock()
	defer root.modelPersistMu.Unlock()
	r.persistModelDeltaLocked(ctx, sess, deltas, revs, sessRevs, epoch)
}

// persistModelDeltaLocked writes model override updates under modelPersistMu
// and reports the persisted per-agent revisions and whether UpdateSession
// succeeded.
func (r *LocalRuntime) persistModelDeltaLocked(ctx context.Context, sess *session.Session, deltas map[string]string, revs, sessRevs map[string]uint64, epoch uint64) (map[string]uint64, bool) {
	root := r.root()
	activeDeltas, ok := root.filterCurrentModelDeltas(sess.ID, deltas, revs, epoch)
	if !ok {
		return nil, false
	}
	writeCtx := context.WithoutCancel(ctx)
	if len(deltas) > 0 {
		stored, err := r.sessionStore.GetSession(writeCtx, sess.ID)
		if err != nil {
			slog.WarnContext(ctx, "Failed to load session for model override delta", "session_id", sess.ID, "error", err)
			return nil, false
		}
		persistedRevs := make(map[string]uint64, len(activeDeltas))
		for agentName, modelRef := range activeDeltas {
			stored.SetAgentModelOverrideWithRev(agentName, modelRef, sessRevs[agentName])
			persistedRevs[agentName] = stored.AgentModelOverrideRev(agentName)
		}
		persisted := true
		if err := r.sessionStore.UpdateSession(writeCtx, stored); err != nil {
			slog.WarnContext(ctx, "Failed to persist model override", "session_id", sess.ID, "error", err)
			persisted = false
		}
		if live := root.liveSessions.session(sess.ID); live != nil && live != sess {
			var livePersistedRevs map[string]uint64
			if persisted {
				livePersistedRevs = persistedRevs
			}
			root.applyLiveSessionOverrides(live, activeDeltas, revs, livePersistedRevs, epoch)
		}
		if !persisted {
			return nil, false
		}
		return persistedRevs, true
	}
	if err := r.sessionStore.UpdateSession(writeCtx, sess); err != nil {
		slog.WarnContext(ctx, "Failed to persist model override", "session_id", sess.ID, "error", err)
		return nil, false
	}
	return nil, true
}

func (r *LocalRuntime) applyLiveSessionOverrides(sess *session.Session, deltas map[string]string, revs, persistedRevs map[string]uint64, epoch uint64) {
	r.modelSwitchMu.Lock()
	defer r.modelSwitchMu.Unlock()
	if r.modelRecoveryEpoch[sess.ID] != epoch {
		return
	}
	currentRevs := r.modelSwitchRev[sess.ID]
	for agentName, modelRef := range deltas {
		if currentRevs[agentName] != revs[agentName] {
			continue
		}
		if switches := r.pendingModelSwitches[sess.ID][agentName]; switches != nil && len(switches.pending) > 0 {
			last := &switches.pending[len(switches.pending)-1]
			if last.ref == modelRef {
				persistedRev, hasPersisted := persistedRevs[agentName]
				if hasPersisted {
					last.persisted = true
					last.persistedRev = persistedRev
				}
				rev, applied := sess.SetAgentModelOverrideIfRevAtMost(agentName, modelRef, last.appliedRev)
				if !applied {
					if hasPersisted && rev == persistedRev {
						last.delivered = true
					}
					continue
				}
				last.delivered = true
				last.appliedRev = rev
				continue
			}
		}
		sess.SetAgentModelOverride(agentName, modelRef)
	}
}

func (r *LocalRuntime) nextModelSwitchRevLocked(sessionID, agentName string) uint64 {
	r.modelSwitchSeq++
	if r.modelSwitchRev == nil {
		r.modelSwitchRev = make(map[string]map[string]uint64)
	}
	agents := r.modelSwitchRev[sessionID]
	if agents == nil {
		agents = make(map[string]uint64)
		r.modelSwitchRev[sessionID] = agents
	}
	agents[agentName] = r.modelSwitchSeq
	return r.modelSwitchSeq
}

func (r *LocalRuntime) filterCurrentModelDeltas(sessionID string, deltas map[string]string, revs map[string]uint64, epoch uint64) (map[string]string, bool) {
	r.modelSwitchMu.Lock()
	defer r.modelSwitchMu.Unlock()

	if r.modelRecoveryEpoch[sessionID] != epoch {
		return nil, false
	}
	currentRevs := r.modelSwitchRev[sessionID]
	if len(deltas) == 0 {
		for agentName, rev := range revs {
			if currentRevs[agentName] != rev {
				return nil, false
			}
		}
		return nil, true
	}
	filtered := make(map[string]string, len(deltas))
	for agentName, modelRef := range deltas {
		if currentRevs[agentName] == revs[agentName] {
			filtered[agentName] = modelRef
		}
	}
	return filtered, len(filtered) > 0
}
