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
	// hydrated holds the agents whose persisted state was restored into this
	// live scope. Each agent is restored once, before its first holder uses
	// it: restoring again would replace activations made since. Guarded by mu.
	hydrated map[string]struct{}
	// saveMu serializes snapshotting and publishing toolset state so a save
	// that snapshots earlier cannot overwrite a later one.
	saveMu sync.Mutex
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
			result = append(result, s)
			return true
		})
	}
	return result
}

// restoreAgentToolsetState applies sess's saved toolset state for a to the
// live toolsets. With rebase, toolsets that implement [tools.StateRebaser]
// keep what they hold that a run checkpoint does not own.
func (r *LocalRuntime) restoreAgentToolsetState(ctx context.Context, sess *session.Session, a *agent.Agent, rebase bool) {
	if sess == nil || a == nil {
		return
	}
	statefuls := collectStatefulToolSets(a, sess.ExtraToolSets)
	if len(statefuls) == 0 {
		return
	}

	scopedCtx := tools.WithStateScope(ctx, sess.ID)
	attrs := sess.AttributesSnapshot()
	for _, s := range statefuls {
		key := toolsetStateAttributeKey(a.Name(), s.StateKey())
		restore := s.RestoreState
		if rebaser, ok := s.(tools.StateRebaser); ok && rebase {
			restore = rebaser.RebaseState
		}
		if err := restore(scopedCtx, attrs[key]); err != nil {
			slog.WarnContext(ctx, "Failed to restore toolset state",
				"session_id", sess.ID, "agent", a.Name(), "toolset", s.StateKey(), "error", err)
		}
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

	changed := r.snapshotAgentToolsetState(ctx, sess, a)
	if changed && persist && !sess.IsSubSession() && r.sessionStore != nil {
		if err := r.persistAgentToolsetState(context.WithoutCancel(ctx), sess, a); err != nil {
			slog.WarnContext(ctx, "Failed to persist toolset state",
				"session_id", sess.ID, "agent", a.Name(), "error", err)
		}
	}
	return changed
}

// snapshotAgentToolsetState copies a's live toolset state into sess and
// reports whether it changed. The caller holds the scope's saveMu, if any.
func (r *LocalRuntime) snapshotAgentToolsetState(ctx context.Context, sess *session.Session, a *agent.Agent) bool {
	scopedCtx := tools.WithStateScope(ctx, sess.ID)
	changed := false
	for _, s := range collectStatefulToolSets(a, sess.ExtraToolSets) {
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
	changed := false
	for _, a := range agents {
		if a != nil && r.snapshotAgentToolsetState(ctx, sess, a) {
			changed = true
		}
	}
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
	if fresh != sess && !r.snapshotAgentToolsetState(tools.WithStateScope(ctx, sess.ID), fresh, a) {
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

func (r *LocalRuntime) hydrationSource(sess, fresh *session.Session, a *agent.Agent) *session.Session {
	if fresh != nil && a != nil {
		if _, freshAttrs := fresh.AgentToolsetStateSnapshot(a.Name()); len(freshAttrs) > 0 {
			return fresh
		}
	}
	return sess
}

func hasUnhydratedAgent(entry *sessionToolsetScope, agents []*agent.Agent) bool {
	for _, a := range agents {
		if a == nil {
			continue
		}
		if _, hydrated := entry.hydrated[a.Name()]; !hydrated {
			return true
		}
	}
	return false
}

// hydrateLocked restores the persisted state of each agent not yet restored
// into the live scope. When continuing, it also rebases agents an earlier
// holder already restored onto sess's state. When fresh is provided (for a
// non-continuing hydration), any agent with persisted attributes in fresh uses
// fresh instead of a potentially stale caller sess. entry.mu must be held.
func (r *LocalRuntime) hydrateLocked(ctx context.Context, entry *sessionToolsetScope, sess, fresh *session.Session, agents []*agent.Agent, continuing bool) {
	for _, a := range agents {
		if a == nil {
			continue
		}
		_, hydrated := entry.hydrated[a.Name()]
		if hydrated && !continuing {
			continue
		}
		source := sess
		if !continuing {
			source = r.hydrationSource(sess, fresh, a)
		}
		// Rebasing a scope that holds nothing restores; one that holds a
		// shared toolset's state for another agent keeps its slash-command part.
		r.restoreAgentToolsetState(ctx, source, a, continuing)
		if entry.hydrated == nil {
			entry.hydrated = make(map[string]struct{})
		}
		entry.hydrated[a.Name()] = struct{}{}
	}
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
	trackSave := !sess.IsSubSession() && r.sessionStore != nil
	for {
		var seq uint64
		if trackSave {
			seq = r.toolsetSaveSeq.Load()
		}
		fresh := r.freshHydrationSession(ctx, sess, agents, false)
		entry := r.liveToolsetScope(sess.ID)
		if entry == nil {
			if trackSave && r.toolsetSaveSeq.Load() != seq {
				continue
			}
			r.restoreAgentToolsetState(ctx, r.hydrationSource(sess, fresh, a), a, false)
			return
		}
		entry.mu.Lock()
		if entry.retired {
			entry.mu.Unlock()
			continue
		}
		if trackSave && hasUnhydratedAgent(entry, agents) && r.toolsetSaveSeq.Load() != seq {
			entry.mu.Unlock()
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
func (r *LocalRuntime) acquireSessionToolsetScope(ctx context.Context, sess *session.Session, agents []*agent.Agent, continuing bool) {
	if sess == nil || sess.ID == "" {
		return
	}
	sessID := sess.ID
	trackSave := !continuing && len(agents) > 0 && !sess.IsSubSession() && r.sessionStore != nil
	var (
		seq   uint64
		fresh *session.Session
	)
	if trackSave {
		seq = r.toolsetSaveSeq.Load()
		fresh = r.freshHydrationSession(ctx, sess, agents, continuing)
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
		if trackSave && hasUnhydratedAgent(entry, agents) && r.toolsetSaveSeq.Load() != seq {
			if entry.refs == 0 {
				entry.retired = true
				r.retireSessionToolsetScope(sessID, entry)
			}
			entry.mu.Unlock()
			seq = r.toolsetSaveSeq.Load()
			fresh = r.freshHydrationSession(ctx, sess, agents, continuing)
			continue
		}
		entry.refs++
		r.hydrateLocked(tools.WithStateScope(ctx, sessID), entry, sess, fresh, agents, continuing)
		entry.mu.Unlock()
		return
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

	r.releaseToolsetStateAcrossTeam(tools.WithStateScope(ctx, sessID), sess)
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

func (r *LocalRuntime) releaseToolsetStateAcrossTeam(scopedCtx context.Context, sess *session.Session) {
	if tools.StateScope(scopedCtx) == "" {
		return
	}
	seen := make(map[tools.StateReleaser]struct{})
	releaseList := func(sets []tools.ToolSet) {
		for _, root := range sets {
			tools.Walk(root, func(ts tools.ToolSet) bool {
				rel, ok := ts.(tools.StateReleaser)
				if !ok {
					return true
				}
				if _, exists := seen[rel]; exists {
					return true
				}
				seen[rel] = struct{}{}
				rel.ReleaseState(scopedCtx)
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
	for _, name := range r.team.AgentNames() {
		a, err := r.team.Agent(name)
		if err != nil || a == nil {
			continue
		}
		r.restoreAgentToolsetState(scopedCtx, sess, a, false)
	}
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
