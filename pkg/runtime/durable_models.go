package runtime

import (
	"context"
	"slices"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/session"
)

// liveModelSwitch tracks who installed an agent's current live model state
// (override or explicit clear to default) and the snapshot stored, so rollback
// only undoes a state still owned by that session. An empty sessionID denotes
// an external selection made via SetAgentModel.
type liveModelSwitch struct {
	sessionID string
	snapshot  agent.ModelOverrideSnapshot
}

// scopedModelOverride tracks an active WithAgentModel scope so rollback can
// invalidate a predecessor snapshot hidden underneath the scope without
// clobbering the scope's live override while it is active.
type scopedModelOverride struct {
	prev                 agent.ModelOverrideSnapshot
	ours                 agent.ModelOverrideSnapshot
	restored             bool
	invalidated          bool
	replacementModel     string
	replacementSessionID string
}

// modelSwitchOwner returns the runtime that owns live model switch state for
// r's team. Isolated worktree copies own their own state; runtimes sharing the
// root team coordinate through root().
func (r *LocalRuntime) modelSwitchOwner() *LocalRuntime {
	owner := r.root()
	if r.delegation.isolatedWorktree || r.team != owner.team {
		return r
	}
	return owner
}

// recordLiveModelSwitch updates switchedFor after a model change or explicit
// revert to default. The caller holds modelSwitchMu on r.
func (r *LocalRuntime) recordLiveModelSwitch(agentName, sessionID string, snap agent.ModelOverrideSnapshot) {
	if !durableModelRecoveryEnabled {
		return
	}
	if r.switchedFor == nil {
		r.switchedFor = make(map[string]liveModelSwitch)
	}
	r.switchedFor[agentName] = liveModelSwitch{sessionID: sessionID, snapshot: snap}
}

// invalidateScopedPredecessor rewrites any active WithAgentModel scope whose
// saved predecessor is snap so exiting that scope cannot resurrect an
// invalidated override. The caller holds modelSwitchMu on r.
func (r *LocalRuntime) invalidateScopedPredecessor(agentName string, snap agent.ModelOverrideSnapshot, replacementModel, replacementSessionID string) bool {
	if !durableModelRecoveryEnabled {
		return false
	}
	matched := false
	for _, scope := range r.activeModelScopes[agentName] {
		if scope.prev != snap {
			continue
		}
		scope.prev = agent.ModelOverrideSnapshot{}
		scope.invalidated = true
		scope.replacementModel = replacementModel
		scope.replacementSessionID = replacementSessionID
		matched = true
	}
	return matched
}

// replaceHiddenModelOverride updates any active WithAgentModel scope hiding
// sessionID's live override so exiting the scope installs modelRef instead of
// resurrecting the discarded switch. The caller holds modelSwitchMu on r.
func (r *LocalRuntime) replaceHiddenModelOverride(agentName, sessionID, modelRef string) {
	if !durableModelRecoveryEnabled {
		return
	}
	owner, ok := r.switchedFor[agentName]
	if !ok || owner.sessionID != sessionID {
		return
	}
	if r.invalidateScopedPredecessor(agentName, owner.snapshot, modelRef, sessionID) {
		delete(r.switchedFor, agentName)
	}
}

// liveOverrideOwnedByAnother reports whether agentName's current live model
// state was installed by another session or host (or replaced bypassing the
// runtime). The caller holds modelSwitchMu on r.
func (r *LocalRuntime) liveOverrideOwnedByAnother(agentName, sessionID string) bool {
	if !durableModelRecoveryEnabled {
		return false
	}
	a, err := r.team.Agent(agentName)
	if err != nil {
		return false
	}
	owner, ok := r.switchedFor[agentName]
	if !ok {
		return a.HasModelOverride()
	}
	return owner.sessionID != sessionID || a.SnapshotModelOverride() != owner.snapshot
}

// ownedModelSnapshot returns a's live override snapshot when it is still the
// exact override installed for sessionID, and an empty snapshot otherwise.
func (r *LocalRuntime) ownedModelSnapshot(a *agent.Agent, sessionID string) (agent.ModelOverrideSnapshot, bool) {
	if !durableModelRecoveryEnabled {
		return agent.ModelOverrideSnapshot{}, false
	}
	root := r.root()
	root.modelSwitchMu.Lock()
	defer root.modelSwitchMu.Unlock()
	snap := a.SnapshotModelOverride()
	owner, ok := root.switchedFor[a.Name()]
	if !ok || owner.sessionID != sessionID || snap != owner.snapshot {
		return agent.ModelOverrideSnapshot{}, false
	}
	return snap, true
}

// seedIsolatedModelOverrides seeds cloned overrides on an isolated team for
// agents in configuredModels from a single ownership-checked snapshot of r's
// shared team: if rootSessionID owns the shared agent's live override, that
// override is installed on the private agent; otherwise the private agent is
// reset to its configured model.
func (r *LocalRuntime) seedIsolatedModelOverrides(isolated *LocalRuntime, configuredModels map[string]struct{}, rootSessionID string) {
	if !durableModelRecoveryEnabled || len(configuredModels) == 0 {
		return
	}
	root := r.root()
	root.modelSwitchMu.Lock()
	defer root.modelSwitchMu.Unlock()
	for name := range configuredModels {
		privateAgent, err := isolated.team.Agent(name)
		if err != nil {
			continue
		}
		if sharedAgent, err := r.team.Agent(name); err == nil {
			owner, ok := root.switchedFor[name]
			if ok && owner.sessionID == rootSessionID && sharedAgent.SnapshotModelOverride() == owner.snapshot && sharedAgent.HasModelOverride() {
				models := sharedAgent.EffectiveModels()
				if sharedAgent.SnapshotModelOverride() == owner.snapshot {
					privateAgent.SetModelOverride(models...)
					continue
				}
			}
		}
		privateAgent.SetModelOverride()
	}
}

// clearOwnModelOverride clears agentName's live override only if it is still
// the exact override installed for sessionID, and invalidates any active
// WithAgentModel scope hiding that override as its predecessor. Works without
// a model switcher. The caller holds modelSwitchMu on r.
func (r *LocalRuntime) clearOwnModelOverride(agentName, sessionID string) {
	if !durableModelRecoveryEnabled {
		return
	}
	owner, ok := r.switchedFor[agentName]
	if !ok || owner.sessionID != sessionID {
		return
	}
	if a, err := r.team.Agent(agentName); err == nil {
		a.RestoreModelOverride(agent.ModelOverrideSnapshot{}, owner.snapshot)
	}
	r.invalidateScopedPredecessor(agentName, owner.snapshot, "", "")
	delete(r.switchedFor, agentName)
}

type modelSwitchCallKey struct{}

// Synchronous sub-agents inherit their foreground call. Detached calls are
// identified by their own child session, independently of any foreground run.
type modelSwitchCall struct {
	rec           *runRecord
	sessionID, id string
}

func modelSwitchCallFrom(ctx context.Context) modelSwitchCall {
	call, _ := ctx.Value(modelSwitchCallKey{}).(modelSwitchCall)
	return call
}

type modelSwitch struct {
	call         modelSwitchCall
	ref          string
	delivered    bool
	persisted    bool
	appliedRev   uint64
	persistedRev uint64
}

type agentModelSwitches struct {
	settled           string
	settledDefault    bool
	settledDefaultSeq uint64
	settledDefaultRec *runRecord
	detachedFrom      string
	detachedSettled   bool
	detachedPersisted bool
	detachedRev       uint64
	pending           []modelSwitch
}

// noteModelSwitchDelivered is called under modelSwitchMu before the live
// selection is written to the session.
func (r *LocalRuntime) noteModelSwitchDelivered(ctx context.Context, sess *session.Session, agentName, modelRef string, delivered bool) {
	if !durableModelRecoveryEnabled {
		return
	}
	call := modelSwitchCallFrom(ctx)
	if call.id == "" {
		if agents := r.pendingModelSwitches[sess.ID]; agents != nil {
			if switches := agents[agentName]; switches != nil {
				switches.detachedFrom = ""
				switches.detachedSettled = false
				switches.detachedPersisted = false
				switches.detachedRev = 0
				if modelRef != "" && switches.settledDefaultRec == nil {
					switches.settledDefault = false
					switches.settledDefaultSeq = 0
				}
				if len(switches.pending) == 0 && !switches.settledDefault {
					delete(agents, agentName)
					if len(agents) == 0 {
						delete(r.pendingModelSwitches, sess.ID)
					}
				}
			}
		}
		return
	}
	if r.pendingModelSwitches == nil {
		r.pendingModelSwitches = make(map[string]map[string]*agentModelSwitches)
	}
	agents := r.pendingModelSwitches[sess.ID]
	if agents == nil {
		agents = make(map[string]*agentModelSwitches)
		r.pendingModelSwitches[sess.ID] = agents
	}
	current, _ := sess.AgentModelOverride(agentName)
	switches := agents[agentName]
	switch {
	case switches == nil:
		switches = &agentModelSwitches{settled: current}
		agents[agentName] = switches
	case len(switches.pending) == 0:
		if current != switches.settled {
			switches.detachedFrom = ""
			switches.detachedSettled = false
			switches.detachedPersisted = false
			switches.detachedRev = 0
		}
		switches.settled = current
		if current != "" {
			switches.settledDefault = false
			switches.settledDefaultSeq = 0
			switches.settledDefaultRec = nil
		}
	case switches.pending[len(switches.pending)-1].ref != current:
		keepDefault := switches.settledDefault && current == ""
		var keepSeq uint64
		var keepRec *runRecord
		if keepDefault {
			keepSeq = switches.settledDefaultSeq
			keepRec = switches.settledDefaultRec
		}
		switches = &agentModelSwitches{
			settled:           current,
			settledDefault:    keepDefault,
			settledDefaultSeq: keepSeq,
			settledDefaultRec: keepRec,
		}
		agents[agentName] = switches
	}
	switches.pending = append(switches.pending, modelSwitch{call: call, ref: modelRef, delivered: delivered})
}

// recordPendingModelSwitchRev stamps the session override revision on the
// latest pending switch for (sessionID, agentName). The caller holds modelSwitchMu.
func (r *LocalRuntime) recordPendingModelSwitchRev(sessionID, agentName string, rev uint64) {
	if !durableModelRecoveryEnabled {
		return
	}
	switches := r.pendingModelSwitches[sessionID][agentName]
	if switches == nil || len(switches.pending) == 0 {
		return
	}
	switches.pending[len(switches.pending)-1].appliedRev = rev
}

// markPendingModelSwitchPersisted records that the detached delta matching rev
// reached the session store with persistedRev, so a reloaded session can match
// the stored override back to this pending switch.
func (r *LocalRuntime) markPendingModelSwitchPersisted(sessionID, agentName string, rev, persistedRev uint64) {
	r.modelSwitchMu.Lock()
	defer r.modelSwitchMu.Unlock()
	switches := r.pendingModelSwitches[sessionID][agentName]
	if switches == nil {
		return
	}
	for i := len(switches.pending) - 1; i >= 0; i-- {
		if switches.pending[i].appliedRev == rev {
			switches.pending[i].persisted = true
			switches.pending[i].persistedRev = persistedRev
			return
		}
	}
	if switches.detachedSettled && switches.detachedRev == rev {
		switches.detachedPersisted = true
		switches.detachedRev = max(switches.detachedRev, persistedRev)
	}
}

func (r *LocalRuntime) recordPendingModelSwitchPersistedRevs(sessionID string, persistedRevs map[string]uint64) {
	if len(persistedRevs) == 0 {
		return
	}
	r.modelSwitchMu.Lock()
	defer r.modelSwitchMu.Unlock()
	agents := r.pendingModelSwitches[sessionID]
	for name, rev := range persistedRevs {
		switches := agents[name]
		if switches == nil || len(switches.pending) == 0 {
			continue
		}
		last := &switches.pending[len(switches.pending)-1]
		last.persisted = true
		last.persistedRev = rev
	}
}

// settleModelSwitches credits a call when its result is recorded. An empty
// call ID credits all switches by that run or detached child. A newer settled
// switch supersedes earlier switches. Foreground settled reverts are retained
// until captured by a checkpoint or until that run ends; detached reverts stay
// available to seed later runs until superseded. The caller holds modelSwitchMu.
func (r *LocalRuntime) settleModelSwitches(sessionID string, call modelSwitchCall) {
	agents := r.pendingModelSwitches[sessionID]
	for name, switches := range agents {
		for i, pending := range slices.Backward(switches.pending) {
			if pending.call.rec != call.rec || pending.call.sessionID != call.sessionID ||
				(call.id != "" && pending.call.id != call.id) {
				continue
			}
			prevSettled := switches.settled
			switches.settled = pending.ref
			switches.settledDefault = pending.ref == ""
			if switches.settledDefault {
				r.settledDefaultSeq++
				switches.settledDefaultSeq = r.settledDefaultSeq
				switches.settledDefaultRec = pending.call.rec
			} else {
				switches.settledDefaultSeq = 0
				switches.settledDefaultRec = nil
			}
			if pending.call.rec == nil && (!pending.delivered || !pending.persisted) {
				if !switches.detachedSettled {
					baseline := prevSettled
					for _, earlier := range slices.Backward(switches.pending[:i]) {
						if earlier.delivered && earlier.persisted {
							baseline = earlier.ref
							break
						}
					}
					switches.detachedFrom = baseline
					switches.detachedSettled = true
				}
				switches.detachedRev = max(pending.appliedRev, pending.persistedRev)
				switches.detachedPersisted = pending.persisted
				if switches.detachedFrom == switches.settled {
					switches.detachedFrom = ""
					switches.detachedSettled = false
					switches.detachedPersisted = false
					switches.detachedRev = 0
				}
			} else {
				switches.detachedFrom = ""
				switches.detachedSettled = false
				switches.detachedPersisted = false
				switches.detachedRev = 0
			}
			clear(switches.pending[:i+1])
			switches.pending = switches.pending[i+1:]
			if len(switches.pending) == 0 && !switches.settledDefault && !switches.detachedSettled {
				delete(agents, name)
			}
			break
		}
	}
	if len(agents) == 0 {
		delete(r.pendingModelSwitches, sessionID)
	}
}

// settledModelDefaults returns agent names whose settled revert to default
// should be recorded in the checkpoint, along with sequence numbers for
// foreground markers to clear once the checkpoint write succeeds. Detached
// markers remain active across runs until superseded by a non-empty override.
// The caller holds modelSwitchMu.
func (r *LocalRuntime) settledModelDefaults(sessionID string, overrides map[string]string) ([]string, map[string]uint64) {
	if !durableModelRecoveryEnabled {
		return nil, nil
	}
	agents := r.pendingModelSwitches[sessionID]
	var defaults []string
	var captured map[string]uint64
	for name, switches := range agents {
		if !switches.settledDefault {
			continue
		}
		if switches.settledDefaultRec == nil && overrides[name] != "" {
			switches.settledDefault = false
			switches.settledDefaultSeq = 0
			if len(switches.pending) == 0 && !switches.detachedSettled {
				delete(agents, name)
			}
			continue
		}
		defaults = append(defaults, name)
		if switches.settledDefaultRec != nil {
			if captured == nil {
				captured = make(map[string]uint64)
			}
			captured[name] = switches.settledDefaultSeq
		}
	}
	if len(agents) == 0 {
		delete(r.pendingModelSwitches, sessionID)
	}
	return defaults, captured
}

// consumeSettledModelDefaults clears foreground settled-default markers that
// were durably written to a checkpoint, leaving detached markers and any newer
// revert untouched.
func (r *LocalRuntime) consumeSettledModelDefaults(sessionID string, captured map[string]uint64) {
	if !durableModelRecoveryEnabled || len(captured) == 0 {
		return
	}
	root := r.root()
	root.modelSwitchMu.Lock()
	defer root.modelSwitchMu.Unlock()
	agents := root.pendingModelSwitches[sessionID]
	for name, seq := range captured {
		switches := agents[name]
		if switches == nil || !switches.settledDefault || switches.settledDefaultRec == nil || switches.settledDefaultSeq != seq {
			continue
		}
		switches.settledDefault = false
		switches.settledDefaultSeq = 0
		switches.settledDefaultRec = nil
		if len(switches.pending) == 0 && !switches.detachedSettled {
			delete(agents, name)
		}
	}
	if len(agents) == 0 {
		delete(root.pendingModelSwitches, sessionID)
	}
}

// clearSettledModelDefaults drops settled-default markers recorded by rec so
// detached background reverts survive foreground run teardown. The caller holds
// modelSwitchMu.
func (r *LocalRuntime) clearSettledModelDefaults(sessionID string, rec *runRecord) {
	if !durableModelRecoveryEnabled {
		return
	}
	agents := r.pendingModelSwitches[sessionID]
	for name, switches := range agents {
		if !switches.settledDefault || switches.settledDefaultRec != rec {
			continue
		}
		switches.settledDefault = false
		switches.settledDefaultSeq = 0
		switches.settledDefaultRec = nil
		if len(switches.pending) == 0 && !switches.detachedSettled {
			delete(agents, name)
		}
	}
	if len(agents) == 0 {
		delete(r.pendingModelSwitches, sessionID)
	}
}

// persistSessionStart reconciles any detached model changes into a reused root
// session before persisting it to the store, serialized with detached writes.
func (r *LocalRuntime) persistSessionStart(ctx context.Context, sess *session.Session, rootStream bool, resume *checkpoint) {
	if durableModelRecoveryEnabled && rootStream && resume == nil {
		root := r.root()
		root.modelPersistMu.Lock()
		defer root.modelPersistMu.Unlock()
		if root.hasDetachedModelChanges(sess.ID) {
			var storedOverrides map[string]string
			hasStored := false
			if r.sessionStore != nil {
				if stored, err := r.sessionStore.GetSession(context.WithoutCancel(ctx), sess.ID); err == nil {
					storedOverrides, _ = stored.ModelStateSnapshot()
					hasStored = true
				}
			}
			root.reconcileDetachedModelSwitches(sess, storedOverrides, hasStored)
		}
	}
	r.persistMetadata(ctx, sess, "session", func(ctx context.Context, store session.Store) error {
		return store.UpdateSession(ctx, sess)
	})
}

func (r *LocalRuntime) hasDetachedModelChanges(sessionID string) bool {
	r.modelSwitchMu.Lock()
	defer r.modelSwitchMu.Unlock()
	for _, switches := range r.pendingModelSwitches[sessionID] {
		if switches.detachedSettled {
			return true
		}
		if len(switches.pending) > 0 {
			last := switches.pending[len(switches.pending)-1]
			if last.call.rec == nil && !last.delivered {
				return true
			}
		}
	}
	return false
}

// reconcileDetachedModelSwitches applies settled (and in-flight) detached
// model changes to a reused root session before RunStream persists or
// checkpoints it, without overriding a genuinely newer host choice.
func (r *LocalRuntime) reconcileDetachedModelSwitches(sess *session.Session, storedOverrides map[string]string, hasStored bool) {
	r.modelSwitchMu.Lock()
	defer r.modelSwitchMu.Unlock()

	agents := r.pendingModelSwitches[sess.ID]
	if len(agents) == 0 {
		return
	}
	for name, switches := range agents {
		hasUnappliedPending := len(switches.pending) > 0 &&
			switches.pending[len(switches.pending)-1].call.rec == nil &&
			!switches.pending[len(switches.pending)-1].delivered
		if !switches.detachedSettled && !hasUnappliedPending {
			continue
		}
		baseline := switches.settled
		if switches.detachedSettled {
			baseline = switches.detachedFrom
		}
		if hasUnappliedPending {
			for _, p := range slices.Backward(switches.pending) {
				if p.delivered {
					baseline = p.ref
					break
				}
			}
		}
		target := switches.settled
		detachedRev := switches.detachedRev
		detachedPersisted := switches.detachedPersisted
		if hasUnappliedPending {
			last := switches.pending[len(switches.pending)-1]
			target = last.ref
			detachedRev = max(last.appliedRev, last.persistedRev)
			detachedPersisted = last.persisted
		}

		current, currentRev := sess.AgentModelOverrideWithRev(name)
		storeStillAtTarget := !detachedPersisted || !hasStored || storedOverrides[name] == target
		switch {
		case current == baseline && currentRev <= detachedRev && storeStillAtTarget:
			rev, applied := sess.SetAgentModelOverrideIfRevAtMost(name, target, currentRev)
			if applied {
				if hasUnappliedPending {
					last := &switches.pending[len(switches.pending)-1]
					last.delivered = true
					last.appliedRev = rev
				}
			} else if switches.settledDefault && switches.settledDefaultRec == nil {
				switches.settledDefault = false
				switches.settledDefaultSeq = 0
			}
		case current == target:
			if hasUnappliedPending {
				switches.pending[len(switches.pending)-1].delivered = true
			}
		case switches.settledDefault && switches.settledDefaultRec == nil:
			switches.settledDefault = false
			switches.settledDefaultSeq = 0
		}

		switches.detachedFrom = ""
		switches.detachedSettled = false
		switches.detachedPersisted = false
		switches.detachedRev = 0
		if len(switches.pending) == 0 && !switches.settledDefault {
			delete(agents, name)
		}
	}
	if len(agents) == 0 {
		delete(r.pendingModelSwitches, sess.ID)
	}
}

// prunePendingModelSwitches drops unfinished, foreground, and rolled-back
// switch entries when restoring a checkpoint, keeping only detached
// settled-default markers already reflected in prevConfigured and not
// superseded by wanted. The caller holds modelSwitchMu.
func (r *LocalRuntime) prunePendingModelSwitches(sessionID string, wanted map[string]string, prevConfigured []string) {
	if !durableModelRecoveryEnabled {
		return
	}
	agents := r.pendingModelSwitches[sessionID]
	if len(agents) == 0 {
		return
	}
	for name, switches := range agents {
		if _, overridden := wanted[name]; overridden || !switches.settledDefault || switches.settledDefaultRec != nil || !slices.Contains(prevConfigured, name) {
			delete(agents, name)
			continue
		}
		switches.settled = ""
		switches.detachedFrom = ""
		switches.detachedSettled = false
		switches.detachedPersisted = false
		switches.detachedRev = 0
		switches.pending = nil
	}
	if len(agents) == 0 {
		delete(r.pendingModelSwitches, sessionID)
	}
}

// discardPendingModelSwitches drops unsettled switches left by a background
// child that ended before recording its tool result, rolling back any live and
// session override that was still at the child's unfinished selection as one
// coordinated operation under modelPersistMu.
func (r *LocalRuntime) discardPendingModelSwitches(ctx context.Context, rootSession *session.Session, childSessionID string) {
	if !durableModelRecoveryEnabled {
		return
	}
	root := r.root()
	root.modelPersistMu.Lock()
	defer root.modelPersistMu.Unlock()

	liveSess, _ := root.authoritativeRootSession(ctx, rootSession)
	epoch, reverted, revs, sessRevs := root.discardPendingModelSwitchesLocked(ctx, rootSession, liveSess, childSessionID)
	if len(reverted) > 0 {
		if persistedRevs, ok := r.persistModelDeltaLocked(ctx, liveSess, reverted, revs, sessRevs, epoch); ok {
			root.recordPendingModelSwitchPersistedRevs(rootSession.ID, persistedRevs)
		}
	}
}

// authoritativeRootSession returns the live foreground session if one is
// active (with live=true), otherwise loads the current persisted session from
// the store (with live=false) so detached workers do not derive baselines from
// a stale launch-time snapshot.
func (r *LocalRuntime) authoritativeRootSession(ctx context.Context, fallback *session.Session) (*session.Session, bool) {
	if live := r.liveSessions.session(fallback.ID); live != nil {
		return live, true
	}
	if r.sessionStore != nil {
		if stored, err := r.sessionStore.GetSession(context.WithoutCancel(ctx), fallback.ID); err == nil {
			return stored, false
		}
	}
	return fallback, true
}

func (r *LocalRuntime) discardPendingModelSwitchesLocked(ctx context.Context, rootSession, liveSess *session.Session, childSessionID string) (uint64, map[string]string, map[string]uint64, map[string]uint64) {
	r.modelSwitchMu.Lock()
	defer r.modelSwitchMu.Unlock()

	agents := r.pendingModelSwitches[rootSession.ID]
	if len(agents) == 0 {
		return 0, nil, nil, nil
	}
	var reverted map[string]string
	var revs map[string]uint64
	var sessRevs map[string]uint64
	for name, switches := range agents {
		if len(switches.pending) == 0 {
			continue
		}
		last := switches.pending[len(switches.pending)-1]
		removedLast := last.call.rec == nil && last.call.sessionID == childSessionID
		origLen := len(switches.pending)
		switches.pending = slices.DeleteFunc(switches.pending, func(pending modelSwitch) bool {
			return pending.call.rec == nil && pending.call.sessionID == childSessionID
		})
		if len(switches.pending) == origLen {
			continue
		}
		if removedLast {
			if matchedRev, ok := r.pendingSwitchStillCurrent(liveSess, name, last); ok {
				prevRef := switches.settled
				if len(switches.pending) > 0 {
					prevRef = switches.pending[len(switches.pending)-1].ref
				}
				appliedRev, applied := liveSess.SetAgentModelOverrideIfRevAtMost(name, prevRef, matchedRev)
				if !applied {
					if len(switches.pending) == 0 && !switches.settledDefault && !switches.detachedSettled {
						delete(agents, name)
					}
					continue
				}
				if rootSession != liveSess {
					rootSession.SetAgentModelOverrideIfRevAtMost(name, prevRef, matchedRev)
				}
				if len(switches.pending) > 0 {
					switches.pending[len(switches.pending)-1].appliedRev = appliedRev
				}
				if reverted == nil {
					reverted = make(map[string]string)
					revs = make(map[string]uint64)
					sessRevs = make(map[string]uint64)
				}
				reverted[name] = prevRef
				revs[name] = r.nextModelSwitchRevLocked(rootSession.ID, name)
				sessRevs[name] = appliedRev
				switch {
				case !r.liveOverrideOwnedByAnother(name, rootSession.ID):
					if prevRef == "" {
						r.clearOwnModelOverride(name, rootSession.ID)
					} else if snap, err := r.setAgentModelInternal(ctx, name, prevRef); err == nil {
						r.recordLiveModelSwitch(name, rootSession.ID, snap)
					} else {
						r.clearOwnModelOverride(name, rootSession.ID)
					}
				case prevRef == "":
					r.clearOwnModelOverride(name, rootSession.ID)
				default:
					r.replaceHiddenModelOverride(name, rootSession.ID, prevRef)
				}
			}
		}
		if len(switches.pending) == 0 && !switches.settledDefault && !switches.detachedSettled {
			delete(agents, name)
		}
	}
	if len(agents) == 0 {
		delete(r.pendingModelSwitches, rootSession.ID)
	}
	return r.modelRecoveryEpoch[rootSession.ID], reverted, revs, sessRevs
}

// An ended run leaves its live model selections in place.
func (r *LocalRuntime) settleEndedModelSwitches(sessionID string, owner modelSwitchCall) {
	if !durableModelRecoveryEnabled {
		return
	}
	root := r.root()
	root.modelSwitchMu.Lock()
	defer root.modelSwitchMu.Unlock()
	root.settleModelSwitches(sessionID, owner)
	if owner.rec != nil {
		root.clearSettledModelDefaults(sessionID, owner.rec)
	}
}

// pendingSwitchStillCurrent reports whether sess's current override for name
// still reflects last rather than a newer host selection (including one that
// picked the same ref), returning the matched revision. The caller holds
// modelSwitchMu on r.
func (r *LocalRuntime) pendingSwitchStillCurrent(sess *session.Session, name string, last modelSwitch) (uint64, bool) {
	current, currentRev := sess.AgentModelOverrideWithRev(name)
	if current != last.ref {
		return 0, false
	}
	if currentRev == last.appliedRev || (last.persisted && currentRev == last.persistedRev) {
		return currentRev, true
	}
	return 0, false
}

// settledModelOverrides takes host selections directly from the session and
// masks unfinished tool switches. The caller holds modelSwitchMu.
func (r *LocalRuntime) settledModelOverrides(sess *session.Session) map[string]string {
	if !durableModelRecoveryEnabled {
		return nil
	}
	overrides := modelOverridesOf(sess)
	for name, switches := range r.pendingModelSwitches[sess.ID] {
		if len(switches.pending) == 0 {
			continue
		}
		if _, ok := r.pendingSwitchStillCurrent(sess, name, switches.pending[len(switches.pending)-1]); !ok {
			continue
		}
		if switches.settled == "" {
			delete(overrides, name)
		} else {
			overrides[name] = switches.settled
		}
	}
	return overrides
}
