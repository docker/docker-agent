package runtime

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"sync"
	"sync/atomic"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tools"
)

type sessionToolsetScope struct {
	mu      sync.Mutex
	refs    int
	retired bool
	// hydrated holds the agents whose own persisted state was restored into this
	// live scope. Each agent is restored once, before its first holder uses
	// it: restoring again would replace activations made since. Guarded by mu.
	hydrated map[string]struct{}
	// hydratedExtra tracks session-injected ExtraToolSets restored into this
	// live scope so joining callers carrying new ExtraToolSets still hydrate
	// them once at session scope without letting another agent's empty state
	// overwrite an active restoration. Guarded by mu.
	hydratedExtra map[tools.Stateful]struct{}
	// extraReleasers records every StateReleaser carried via ExtraToolSets by
	// any holder of this scope so early-exiting callers do not leak extra state
	// when a later holder without ExtraToolSets releases the final reference.
	// Guarded by mu.
	extraReleasers map[tools.StateReleaser]struct{}
	// saveMu serializes snapshotting and publishing toolset state so a save
	// that snapshots earlier cannot overwrite a later one.
	saveMu sync.Mutex
}

func (e *sessionToolsetScope) trackExtraReleasers(extra []tools.ToolSet) {
	for _, root := range extra {
		tools.Walk(root, func(ts tools.ToolSet) bool {
			if rel, ok := ts.(tools.StateReleaser); ok {
				if e.extraReleasers == nil {
					e.extraReleasers = make(map[tools.StateReleaser]struct{})
				}
				e.extraReleasers[rel] = struct{}{}
			}
			return true
		})
	}
}

func toolsetStateAttributeKey(agentName, stateKey string) string {
	return session.ToolsetAttributeKey(agentName, stateKey)
}

func collectStatefulToolSets(a *agent.Agent, extras []tools.ToolSet) []tools.Stateful {
	var sets []tools.ToolSet
	if a != nil {
		sets = append(sets, a.ToolSets()...)
	}
	sets = append(sets, extras...)

	var result []tools.Stateful
	seen := make(map[tools.Stateful]struct{})
	seenKeys := make(map[string]struct{})
	for _, root := range sets {
		tools.Walk(root, func(ts tools.ToolSet) bool {
			s, ok := ts.(tools.Stateful)
			if !ok {
				return true
			}
			if _, exists := seen[s]; exists {
				return true
			}
			seen[s] = struct{}{}
			if key := s.StateKey(); key != "" {
				if _, keyExists := seenKeys[key]; keyExists {
					return true
				}
				seenKeys[key] = struct{}{}
			}
			result = append(result, s)
			return true
		})
	}
	return result
}

func (r *LocalRuntime) restoreStatefulToolSets(ctx context.Context, sess *session.Session, a *agent.Agent, statefuls []tools.Stateful, rebase bool) {
	if sess == nil || a == nil || len(statefuls) == 0 {
		return
	}

	attrs := sess.AttributesSnapshot()
	for _, s := range statefuls {
		key := toolsetStateAttributeKey(a.Name(), s.StateKey())
		r.restoreOneStateful(ctx, sess.ID, a.Name(), s, attrs[key], rebase)
	}
}

func (r *LocalRuntime) restoreOneStateful(ctx context.Context, sessID, agentName string, s tools.Stateful, payload string, rebase bool) {
	scopedCtx := tools.WithStateScope(ctx, sessID)
	restore := s.RestoreState
	if rebaser, ok := s.(tools.StateRebaser); ok && rebase {
		restore = rebaser.RebaseState
	}
	if err := restore(scopedCtx, payload); err != nil {
		slog.WarnContext(ctx, "Failed to restore toolset state",
			"session_id", sessID, "agent", agentName, "toolset", s.StateKey(), "error", err)
	}
}

func (r *LocalRuntime) extraStatefulPayload(sess *session.Session, attrs map[string]string, agents []*agent.Agent, stateKey string) (string, string) {
	preferred := r.streamStartAgentName(sess)
	if preferred != "" {
		if val := attrs[toolsetStateAttributeKey(preferred, stateKey)]; val != "" {
			return preferred, val
		}
	}
	for _, a := range agents {
		if a == nil {
			continue
		}
		if val := attrs[toolsetStateAttributeKey(a.Name(), stateKey)]; val != "" {
			return a.Name(), val
		}
	}
	if preferred != "" {
		return preferred, ""
	}
	for _, a := range agents {
		if a != nil {
			return a.Name(), ""
		}
	}
	return "", ""
}

// restoreExtraToolSets restores session-scoped ExtraToolSets once per toolset
// instead of once per agent so an empty attribute map for a sibling agent
// cannot overwrite another agent's persisted activation.
func (r *LocalRuntime) restoreExtraToolSets(ctx context.Context, source *session.Session, agents []*agent.Agent, extraStatefuls []tools.Stateful, rebase bool) {
	if source == nil || len(extraStatefuls) == 0 {
		return
	}
	attrs := source.AttributesSnapshot()
	for _, s := range extraStatefuls {
		owner, payload := r.extraStatefulPayload(source, attrs, agents, s.StateKey())
		r.restoreOneStateful(ctx, source.ID, owner, s, payload, rebase)
	}
}

func (r *LocalRuntime) saveAgentToolsetState(ctx context.Context, sess *session.Session, a *agent.Agent, persist bool) bool {
	if sess == nil || a == nil {
		return false
	}
	// Take the snapshot under the lock so whichever save publishes last also
	// snapshotted last and carries every activation made before it.
	if entry := r.liveToolsetScope(sess.ID); entry != nil {
		entry.saveMu.Lock()
		defer entry.saveMu.Unlock()
	}

	changed := r.snapshotAgentToolsetStates(ctx, sess, nil, []*agent.Agent{a}, sess.ExtraToolSets, true)
	if changed && persist && !sess.IsSubSession() && r.sessionStore != nil {
		if err := r.persistAgentToolsetState(context.WithoutCancel(ctx), sess, a); err != nil {
			slog.WarnContext(ctx, "Failed to persist toolset state",
				"session_id", sess.ID, "agent", a.Name(), "error", err)
		}
	}
	return changed
}

func (r *LocalRuntime) agentToolsetStateDiffers(ctx context.Context, sess *session.Session, a *agent.Agent, extra []tools.ToolSet) bool {
	if sess == nil || a == nil {
		return false
	}
	scopedCtx := tools.WithStateScope(ctx, sess.ID)
	_, attrs := sess.AgentToolsetStateSnapshot(a.Name())
	for _, s := range collectStatefulToolSets(a, extra) {
		snapshot, err := s.SnapshotState(scopedCtx)
		if err != nil {
			continue
		}
		prev, exists := attrs[session.ToolsetAttributeKey(a.Name(), s.StateKey())]
		if snapshot == "" {
			if exists {
				return true
			}
		} else if !exists || prev != snapshot {
			return true
		}
	}
	return false
}

func (r *LocalRuntime) anyAgentToolsetDiff(ctx context.Context, sess *session.Session, agents []*agent.Agent, extra []tools.ToolSet) bool {
	for _, a := range agents {
		if a != nil && r.agentToolsetStateDiffers(ctx, sess, a, extra) {
			return true
		}
	}
	return false
}

// snapshotAgentToolsetStates copies each agent's live toolset state into base
// (or sess when base == nil) and reports whether any changed. When allowFresh is
// true and the store has at least as many conversation items as sess (for a
// non-resumed run or mid-run slash command), snapshots anchor on the store's
// fuller state before mirroring attributes back onto sess so earlier
// toolset-history entries are not truncated or re-anchored. The caller holds
// saveMu, if any.
func (r *LocalRuntime) snapshotAgentToolsetStates(ctx context.Context, sess, base *session.Session, agents []*agent.Agent, extra []tools.ToolSet, allowFresh bool) bool {
	if sess == nil || len(agents) == 0 {
		return false
	}
	if base == nil {
		if !r.anyAgentToolsetDiff(ctx, sess, agents, extra) {
			return false
		}
		if allowFresh && !sess.IsSubSession() && r.sessionStore != nil {
			if fresh, err := r.sessionStore.GetSession(ctx, sess.ID); err == nil && fresh != nil && fresh != sess &&
				fresh.ConversationLength() >= sess.ConversationLength() {
				fresh.MergeToolsetHistoryFrom(sess)
				base = fresh
			}
		}
	}
	if base != nil && base != sess {
		changed := false
		for _, a := range agents {
			if a != nil && r.snapshotAgentToolsetState(ctx, base, a, extra) {
				changed = true
			}
		}
		_, mergedAttrs := base.ToolsetStateSnapshot()
		sess.ReplaceToolsetAttributes(mergedAttrs)
		return changed
	}
	changed := false
	for _, a := range agents {
		if a != nil && r.snapshotAgentToolsetState(ctx, sess, a, extra) {
			changed = true
		}
	}
	return changed
}

// snapshotAgentToolsetState copies a's live toolset state into sess and
// reports whether it changed. The caller holds the scope's saveMu, if any.
func (r *LocalRuntime) snapshotAgentToolsetState(ctx context.Context, sess *session.Session, a *agent.Agent, extra []tools.ToolSet) bool {
	scopedCtx := tools.WithStateScope(ctx, sess.ID)
	changed := false
	for _, s := range collectStatefulToolSets(a, extra) {
		snapshot, err := s.SnapshotState(scopedCtx)
		if err != nil {
			slog.WarnContext(ctx, "Failed to snapshot toolset state",
				"session_id", sess.ID, "agent", a.Name(), "toolset", s.StateKey(), "error", err)
			continue
		}
		if sess.SetToolsetState(a.Name(), s.StateKey(), snapshot) {
			changed = true
		}
	}
	return changed
}

// storeWithLiveToolsetState copies the live scope's toolset state into sess
// and calls store, under saveMu so a slash command's save cannot interleave.
// With adopt, sess's state is the base and only slash-command activations are
// taken from the live scope.
func (r *LocalRuntime) storeWithLiveToolsetState(ctx context.Context, sess *session.Session, adopt bool, store func(changed bool) error) error {
	return r.storeWithLiveToolsetStateWithBase(ctx, sess, nil, 0, false, !adopt, adopt, store)
}

func (r *LocalRuntime) storeWithLiveToolsetStateWithBase(ctx context.Context, sess, base *session.Session, baseSeq uint64, syncStore, allowFresh, adopt bool, store func(changed bool) error) error {
	entry := r.liveToolsetScope(sess.ID)
	if entry == nil {
		return store(false)
	}
	agents := r.teamAgents()
	if adopt {
		entry.mu.Lock()
		r.hydrateLocked(tools.WithStateScope(ctx, sess.ID), entry, sess, nil, agents, true)
		entry.mu.Unlock()
	}
	entry.saveMu.Lock()
	defer entry.saveMu.Unlock()
	if syncStore && !adopt && !sess.IsSubSession() && r.sessionStore != nil && hasStatefulToolSet(agents, sess.ExtraToolSets) {
		if base == nil || r.toolsetSaveSeq.Load() != baseSeq || r.anyAgentToolsetDiff(ctx, base, agents, sess.ExtraToolSets) {
			if fresh := r.freshHydrationSession(ctx, sess, agents, false); fresh != nil {
				base = fresh
			}
		}
	}
	if base != nil && base != sess {
		sess.PreserveStoreMetadataFrom(base)
		if base.ConversationLength() >= sess.ConversationLength() {
			// Preserve stored toolset-history entries anchored on base's fuller
			// transcript instead of re-anchoring them onto a stale sess snapshot.
			base.MergeToolsetHistoryFrom(sess)
			_, baseAttrs := base.ToolsetStateSnapshot()
			sess.ReplaceToolsetAttributes(baseAttrs)
		} else {
			// base (fresh from store) is authoritative for prior history and any
			// cleared toolset state up to len(base); sync it onto sess first, then keep
			// sess as base so new snapshots anchor at len(sess).
			_, baseAttrs := base.ToolsetStateSnapshot()
			sess.ReplaceToolsetAttributes(baseAttrs)
			base = sess
		}
	}
	changed := r.snapshotAgentToolsetStates(ctx, sess, base, agents, sess.ExtraToolSets, allowFresh)
	err := store(changed)
	if err == nil {
		r.toolsetSaveSeq.Add(1)
	}
	return err
}

// pinSessionToolsetScope holds a session's live toolset scope while a durable
// run reads the session, so a slash command finishing meanwhile lands in the
// scope, not only in a row already read.
func (r *LocalRuntime) pinSessionToolsetScope(ctx context.Context, sessionID string) (unpin func(sess *session.Session)) {
	pinned := session.New()
	pinned.ID = sessionID
	r.acquireSessionToolsetScope(ctx, pinned, nil, false)
	return func(sess *session.Session) {
		if sess == nil {
			sess = pinned
		}
		r.releaseSessionToolsetScope(tools.WithStateScope(ctx, sessionID), sess)
	}
}

func (r *LocalRuntime) persistAgentToolsetState(ctx context.Context, sess *session.Session, a *agent.Agent) error {
	if r.sessionStore == nil || sess == nil || a == nil || sess.IsSubSession() {
		return nil
	}
	fresh, err := r.sessionStore.GetSession(ctx, sess.ID)
	if errors.Is(err, session.ErrNotFound) {
		if err := r.sessionStore.UpdateSession(ctx, sess); err != nil {
			return err
		}
		r.toolsetSaveSeq.Add(1)
		return nil
	}
	if err != nil {
		return err
	}
	// Reload onto the stored row so stale caller snapshots preserve other
	// agents' attributes and compute toolset-history positions from full history.
	if fresh != sess && !r.snapshotAgentToolsetState(tools.WithStateScope(ctx, sess.ID), fresh, a, sess.ExtraToolSets) {
		return nil
	}
	origin, attrs := fresh.AgentToolsetStateSnapshot(a.Name())
	if updater, ok := r.sessionStore.(session.ToolsetAttributeUpdater); ok {
		err := updater.UpdateAgentToolsetAttributes(ctx, sess.ID, origin, a.Name(), attrs)
		if !errors.Is(err, session.ErrNotFound) {
			if err == nil {
				r.toolsetSaveSeq.Add(1)
			}
			return err
		}
	}
	if err := r.sessionStore.UpdateSession(ctx, fresh); err != nil {
		return err
	}
	r.toolsetSaveSeq.Add(1)
	return nil
}

func (r *LocalRuntime) persistToolsetAttributes(ctx context.Context, sess *session.Session) error {
	if r.sessionStore == nil || sess == nil || sess.IsSubSession() {
		return nil
	}
	origin, attrs := sess.ToolsetStateSnapshot()
	if updater, ok := r.sessionStore.(session.ToolsetAttributeUpdater); ok {
		err := updater.UpdateToolsetAttributes(ctx, sess.ID, origin, attrs)
		if !errors.Is(err, session.ErrNotFound) {
			if err == nil {
				r.toolsetSaveSeq.Add(1)
			}
			return err
		}
	} else {
		fresh, err := r.sessionStore.GetSession(ctx, sess.ID)
		if err == nil {
			fresh.ReplaceToolsetAttributes(attrs)
			if err := r.sessionStore.UpdateSession(ctx, fresh); err != nil {
				return err
			}
			r.toolsetSaveSeq.Add(1)
			return nil
		}
		if !errors.Is(err, session.ErrNotFound) {
			return err
		}
	}
	if err := r.sessionStore.UpdateSession(ctx, sess); err != nil {
		return err
	}
	r.toolsetSaveSeq.Add(1)
	return nil
}

func (r *LocalRuntime) commitToolsetCallState(ctx context.Context, sess *session.Session, a *agent.Agent, callID string) {
	if sess == nil || a == nil || callID == "" {
		return
	}
	statefuls := collectStatefulToolSets(a, sess.ExtraToolSets)
	if len(statefuls) == 0 {
		return
	}
	scopedCtx := tools.WithStateScope(ctx, sess.ID)
	for _, s := range statefuls {
		if c, ok := s.(tools.CallStateCommitter); ok {
			c.CommitCallState(scopedCtx, callID)
		}
	}
}

func (r *LocalRuntime) discardToolsetCallState(ctx context.Context, sess *session.Session, a *agent.Agent, callID string) {
	if sess == nil || a == nil || callID == "" {
		return
	}
	statefuls := collectStatefulToolSets(a, sess.ExtraToolSets)
	if len(statefuls) == 0 {
		return
	}
	scopedCtx := tools.WithStateScope(ctx, sess.ID)
	for _, s := range statefuls {
		if c, ok := s.(tools.CallStateCommitter); ok {
			c.DiscardCallState(scopedCtx, callID)
		}
	}
}

// liveToolsetScope returns the live scope entry for sessID, or nil when no
// caller holds the session's toolset scope.
func (r *LocalRuntime) liveToolsetScope(sessID string) *sessionToolsetScope {
	r.toolsetScopeMu.Lock()
	defer r.toolsetScopeMu.Unlock()
	return r.toolsetScopes[sessID]
}

func (r *LocalRuntime) hydrationSource(sess, fresh *session.Session) *session.Session {
	if fresh != nil {
		return fresh
	}
	return sess
}

// hydrateLocked restores the persisted state of each agent not yet restored
// into the live scope. When continuing, it also rebases agents an earlier
// holder already restored onto sess's state. When fresh is provided (for a
// non-resumed hydration), fresh is authoritative over a potentially stale
// caller sess. entry.mu must be held.
func (r *LocalRuntime) hydrateLocked(ctx context.Context, entry *sessionToolsetScope, sess, fresh *session.Session, agents []*agent.Agent, continuing bool) {
	source := sess
	if !continuing {
		source = r.hydrationSource(sess, fresh)
	}
	for _, a := range agents {
		if a == nil {
			continue
		}
		if _, hydrated := entry.hydrated[a.Name()]; hydrated && !continuing {
			continue
		}
		// Rebasing a scope that holds nothing restores; one that holds a
		// shared toolset's state for another agent keeps its slash-command part.
		r.restoreStatefulToolSets(ctx, source, a, collectStatefulToolSets(a, nil), continuing)
		if entry.hydrated == nil {
			entry.hydrated = make(map[string]struct{})
		}
		entry.hydrated[a.Name()] = struct{}{}
	}
	extraStatefuls := collectStatefulToolSets(nil, sess.ExtraToolSets)
	if len(extraStatefuls) == 0 {
		return
	}
	var toRestore []tools.Stateful
	if continuing {
		toRestore = extraStatefuls
	} else {
		for _, s := range extraStatefuls {
			if _, ok := entry.hydratedExtra[s]; !ok {
				toRestore = append(toRestore, s)
			}
		}
	}
	if len(toRestore) > 0 {
		teamAgents := r.teamAgents()
		if len(teamAgents) == 0 {
			teamAgents = agents
		}
		r.restoreExtraToolSets(ctx, source, teamAgents, toRestore, continuing)
		if entry.hydratedExtra == nil {
			entry.hydratedExtra = make(map[tools.Stateful]struct{}, len(toRestore))
		}
		for _, s := range toRestore {
			entry.hydratedExtra[s] = struct{}{}
		}
	}
}

func hasStatefulToolSet(agents []*agent.Agent, extra []tools.ToolSet) bool {
	for _, a := range agents {
		if a != nil && len(collectStatefulToolSets(a, extra)) > 0 {
			return true
		}
	}
	return false
}

func (r *LocalRuntime) hasUnhydratedStatefulAgent(entry *sessionToolsetScope, sess *session.Session, agents []*agent.Agent) bool {
	for _, a := range agents {
		if a == nil {
			continue
		}
		if _, hydrated := entry.hydrated[a.Name()]; !hydrated && len(collectStatefulToolSets(a, nil)) > 0 {
			return true
		}
	}
	if len(sess.ExtraToolSets) > 0 {
		for _, s := range collectStatefulToolSets(nil, sess.ExtraToolSets) {
			if _, ok := entry.hydratedExtra[s]; !ok {
				return true
			}
		}
	}
	return false
}

// needsFreshHydration reports whether acquiring or updating the scope for agents
// actually needs to read persisted toolset state from r.sessionStore. Checking
// the live scope and stateful toolsets first avoids full SQLite session reads
// on every model/tool iteration or for agents without stateful toolsets.
func (r *LocalRuntime) needsFreshHydration(sess *session.Session, agents []*agent.Agent, continuing bool) bool {
	if continuing || len(agents) == 0 || sess == nil || sess.IsSubSession() || r.sessionStore == nil {
		return false
	}
	if !hasStatefulToolSet(agents, sess.ExtraToolSets) {
		return false
	}
	entry := r.liveToolsetScope(sess.ID)
	if entry == nil {
		return true
	}
	entry.mu.Lock()
	defer entry.mu.Unlock()
	if entry.retired {
		return true
	}
	return r.hasUnhydratedStatefulAgent(entry, sess, agents)
}

func (r *LocalRuntime) freshHydrationSession(ctx context.Context, sess *session.Session, agents []*agent.Agent, continuing bool) *session.Session {
	if continuing || len(agents) == 0 || sess == nil || sess.IsSubSession() || r.sessionStore == nil {
		return nil
	}
	fresh, err := r.sessionStore.GetSession(ctx, sess.ID)
	if err != nil || fresh == nil || fresh == sess {
		return nil
	}
	return fresh
}

// hydrateSessionAgent restores a's persisted state into the session's live
// scope unless a holder already did. Without a live scope it restores directly.
func (r *LocalRuntime) hydrateSessionAgent(ctx context.Context, sess *session.Session, a *agent.Agent) {
	if sess == nil || a == nil {
		return
	}
	agents := []*agent.Agent{a}
	trackHydrate := !sess.IsSubSession() && r.sessionStore != nil && hasStatefulToolSet(agents, sess.ExtraToolSets)
	var (
		trackSave bool
		seq       uint64
		fresh     *session.Session
	)
	if r.needsFreshHydration(sess, agents, false) {
		trackSave = true
		seq = r.toolsetSaveSeq.Load()
		fresh = r.freshHydrationSession(ctx, sess, agents, false)
	}
	for {
		entry := r.liveToolsetScope(sess.ID)
		if entry == nil {
			if trackHydrate && (!trackSave || r.toolsetSaveSeq.Load() != seq) {
				trackSave = true
				seq = r.toolsetSaveSeq.Load()
				fresh = r.freshHydrationSession(ctx, sess, agents, false)
				continue
			}
			src := r.hydrationSource(sess, fresh)
			r.restoreStatefulToolSets(ctx, src, a, collectStatefulToolSets(a, nil), false)
			r.restoreExtraToolSets(ctx, src, r.teamAgents(), collectStatefulToolSets(nil, sess.ExtraToolSets), false)
			return
		}
		entry.mu.Lock()
		if entry.retired {
			entry.mu.Unlock()
			continue
		}
		if trackHydrate && r.hasUnhydratedStatefulAgent(entry, sess, agents) && (!trackSave || r.toolsetSaveSeq.Load() != seq) {
			entry.mu.Unlock()
			trackSave = true
			seq = r.toolsetSaveSeq.Load()
			fresh = r.freshHydrationSession(ctx, sess, agents, false)
			continue
		}
		r.hydrateLocked(tools.WithStateScope(ctx, sess.ID), entry, sess, fresh, agents, false)
		entry.mu.Unlock()
		return
	}
}

// teamAgents returns every agent of the runtime's team.
func (r *LocalRuntime) teamAgents() []*agent.Agent {
	if r.team == nil {
		return nil
	}
	var agents []*agent.Agent
	for _, name := range r.team.AgentNames() {
		if a, err := r.team.Agent(name); err == nil && a != nil {
			agents = append(agents, a)
		}
	}
	return agents
}

// acquireSessionToolsetScope takes a reference on the session's live toolset
// scope and, before returning, restores the persisted state of each of agents
// that no earlier holder restored.
//
// A continued durable run passes continuing: its checkpoint can be newer than
// the row an earlier holder loaded, so every agent is rebased onto it, keeping
// what slash commands activated in the scope.
func (r *LocalRuntime) acquireSessionToolsetScope(ctx context.Context, sess *session.Session, agents []*agent.Agent, continuing bool) (*session.Session, uint64) {
	if sess == nil || sess.ID == "" {
		return nil, 0
	}
	sessID := sess.ID
	trackHydrate := !continuing && !sess.IsSubSession() && r.sessionStore != nil
	var (
		trackSave bool
		seq       uint64
		fresh     *session.Session
	)
	if r.needsFreshHydration(sess, agents, continuing) {
		trackSave = true
		seq = r.toolsetSaveSeq.Load()
		fresh = r.freshHydrationSession(ctx, sess, agents, continuing)
	}
	if r.beforeScopeAcquire != nil {
		r.beforeScopeAcquire()
	}
	for {
		r.toolsetScopeMu.Lock()
		if r.toolsetScopes == nil {
			r.toolsetScopes = make(map[string]*sessionToolsetScope)
		}
		entry, ok := r.toolsetScopes[sessID]
		if !ok {
			entry = &sessionToolsetScope{}
			r.toolsetScopes[sessID] = entry
		}
		r.toolsetScopeMu.Unlock()

		entry.mu.Lock()
		if entry.retired {
			entry.mu.Unlock()
			continue
		}
		if trackHydrate && r.hasUnhydratedStatefulAgent(entry, sess, agents) && (!trackSave || r.toolsetSaveSeq.Load() != seq) {
			if entry.refs == 0 {
				entry.retired = true
				r.retireSessionToolsetScope(sessID, entry)
			}
			entry.mu.Unlock()
			trackSave = true
			seq = r.toolsetSaveSeq.Load()
			fresh = r.freshHydrationSession(ctx, sess, agents, continuing)
			continue
		}
		entry.refs++
		entry.trackExtraReleasers(sess.ExtraToolSets)
		r.hydrateLocked(tools.WithStateScope(ctx, sessID), entry, sess, fresh, agents, continuing)
		entry.mu.Unlock()
		return fresh, seq
	}
}

func (r *LocalRuntime) releaseSessionToolsetScope(ctx context.Context, sess *session.Session) {
	if sess == nil || sess.ID == "" {
		return
	}
	sessID := sess.ID

	r.toolsetScopeMu.Lock()
	entry := r.toolsetScopes[sessID]
	r.toolsetScopeMu.Unlock()
	if entry == nil {
		return
	}

	entry.mu.Lock()
	defer entry.mu.Unlock()
	if entry.retired || entry.refs <= 0 {
		return
	}
	entry.refs--
	if entry.refs > 0 {
		return
	}

	r.releaseToolsetStateAcrossTeam(tools.WithStateScope(ctx, sessID), sess, entry.extraReleasers)
	entry.retired = true
	r.retireSessionToolsetScope(sessID, entry)
}

func (r *LocalRuntime) retireSessionToolsetScope(sessID string, entry *sessionToolsetScope) {
	r.toolsetScopeMu.Lock()
	defer r.toolsetScopeMu.Unlock()
	if r.toolsetScopes[sessID] == entry {
		delete(r.toolsetScopes, sessID)
	}
}

func (r *LocalRuntime) releaseToolsetStateAcrossTeam(scopedCtx context.Context, sess *session.Session, extraReleasers map[tools.StateReleaser]struct{}) {
	if tools.StateScope(scopedCtx) == "" {
		return
	}
	seen := make(map[tools.StateReleaser]struct{})
	release := func(rel tools.StateReleaser) {
		if _, exists := seen[rel]; exists {
			return
		}
		seen[rel] = struct{}{}
		rel.ReleaseState(scopedCtx)
	}
	releaseList := func(sets []tools.ToolSet) {
		for _, root := range sets {
			tools.Walk(root, func(ts tools.ToolSet) bool {
				if rel, ok := ts.(tools.StateReleaser); ok {
					release(rel)
				}
				return true
			})
		}
	}
	if r.team != nil {
		for _, name := range r.team.AgentNames() {
			if a, err := r.team.Agent(name); err == nil && a != nil {
				releaseList(a.ToolSets())
			}
		}
	}
	for rel := range extraReleasers {
		release(rel)
	}
	if sess != nil {
		releaseList(sess.ExtraToolSets)
	}
}

// RestoreSessionToolsetState restores persisted stateful toolset state from sess
// onto the configured agents in this runtime.
func (r *LocalRuntime) RestoreSessionToolsetState(ctx context.Context, sess *session.Session) {
	if sess == nil || r.team == nil {
		return
	}
	scopedCtx := tools.WithStateScope(ctx, sess.ID)
	agents := r.teamAgents()
	for _, a := range agents {
		r.restoreStatefulToolSets(scopedCtx, sess, a, collectStatefulToolSets(a, nil), false)
	}
	r.restoreExtraToolSets(scopedCtx, sess, agents, collectStatefulToolSets(nil, sess.ExtraToolSets), false)
}

// mergeScopes numbers the throwaway scopes of mergeStoredToolsetState, so two
// merges for the same session cannot share one.
var mergeScopes atomic.Uint64

// mergeStoredToolsetState folds into sess, restored from a run checkpoint, the
// slash-command activations the session row holds. It goes through
// SetToolsetState so a fork's history carries them too.
func (r *LocalRuntime) mergeStoredToolsetState(ctx context.Context, sess *session.Session, stored map[string]string) {
	if sess == nil || len(stored) == 0 {
		return
	}
	attrs := sess.AttributesSnapshot()
	// Combine in a throwaway scope of this call's own, so the session's live
	// scope and any concurrent merge for the session are left alone.
	mergeCtx := tools.WithStateScope(ctx, sess.ID+"\x00merge"+strconv.FormatUint(mergeScopes.Add(1), 10))
	for _, a := range r.teamAgents() {
		for _, s := range collectStatefulToolSets(a, sess.ExtraToolSets) {
			key := toolsetStateAttributeKey(a.Name(), s.StateKey())
			row, checkpointed := stored[key], attrs[key]
			if row == "" || row == checkpointed {
				continue
			}
			rebaser, ok := s.(tools.StateRebaser)
			if !ok {
				continue
			}
			merged, err := rebaseToolsetState(mergeCtx, rebaser, row, checkpointed)
			if err != nil {
				slog.WarnContext(ctx, "Failed to merge stored toolset state",
					"session_id", sess.ID, "agent", a.Name(), "toolset", s.StateKey(), "error", err)
				continue
			}
			sess.SetToolsetState(a.Name(), s.StateKey(), merged)
		}
	}
}

// rebaseToolsetState returns base rebased onto onto, computed in ctx's scope,
// which it releases afterwards.
func rebaseToolsetState(ctx context.Context, s tools.StateRebaser, base, onto string) (string, error) {
	if releaser, ok := s.(tools.StateReleaser); ok {
		defer releaser.ReleaseState(ctx)
	}
	if err := s.RestoreState(ctx, base); err != nil {
		return "", fmt.Errorf("restoring the stored state: %w", err)
	}
	if err := s.RebaseState(ctx, onto); err != nil {
		return "", fmt.Errorf("rebasing onto the checkpoint: %w", err)
	}
	merged, err := s.SnapshotState(ctx)
	if err != nil {
		return "", fmt.Errorf("snapshotting the rebased state: %w", err)
	}
	return merged, nil
}
