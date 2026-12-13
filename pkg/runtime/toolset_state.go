package runtime

import (
	"context"
	"errors"
	"log/slog"
	"sync"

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

func (r *LocalRuntime) restoreAgentToolsetState(ctx context.Context, sess *session.Session, a *agent.Agent) {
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
		if err := s.RestoreState(scopedCtx, attrs[key]); err != nil {
			slog.WarnContext(ctx, "Failed to restore toolset state",
				"session_id", sess.ID, "agent", a.Name(), "toolset", s.StateKey(), "error", err)
		}
	}
}

func (r *LocalRuntime) saveAgentToolsetState(ctx context.Context, sess *session.Session, a *agent.Agent, persist bool) bool {
	if sess == nil || a == nil {
		return false
	}
	statefuls := collectStatefulToolSets(a, sess.ExtraToolSets)
	if len(statefuls) == 0 {
		return false
	}

	// Take the snapshot under the lock so whichever save publishes last also
	// snapshotted last and carries every activation made before it.
	if entry := r.liveToolsetScope(sess.ID); entry != nil {
		entry.saveMu.Lock()
		defer entry.saveMu.Unlock()
	}

	scopedCtx := tools.WithStateScope(ctx, sess.ID)
	changed := false
	for _, s := range statefuls {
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

	if changed && persist && !sess.IsSubSession() && r.sessionStore != nil {
		if err := r.persistToolsetAttributes(context.WithoutCancel(ctx), sess); err != nil {
			slog.WarnContext(ctx, "Failed to persist toolset state",
				"session_id", sess.ID, "agent", a.Name(), "error", err)
		}
	}
	return changed
}

func (r *LocalRuntime) persistToolsetAttributes(ctx context.Context, sess *session.Session) error {
	if r.sessionStore == nil || sess == nil || sess.IsSubSession() {
		return nil
	}
	origin, attrs := sess.ToolsetStateSnapshot()
	if updater, ok := r.sessionStore.(session.ToolsetAttributeUpdater); ok {
		err := updater.UpdateToolsetAttributes(ctx, sess.ID, origin, attrs)
		if !errors.Is(err, session.ErrNotFound) {
			return err
		}
	} else {
		fresh, err := r.sessionStore.GetSession(ctx, sess.ID)
		if err == nil {
			fresh.ReplaceToolsetAttributes(attrs)
			return r.sessionStore.UpdateSession(ctx, fresh)
		}
		if !errors.Is(err, session.ErrNotFound) {
			return err
		}
	}
	return r.sessionStore.UpdateSession(ctx, sess)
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

// hydrateLocked restores the persisted state of each agent not yet restored
// into the live scope, or of every agent when authoritative. entry.mu must be
// held.
func (r *LocalRuntime) hydrateLocked(ctx context.Context, entry *sessionToolsetScope, sess *session.Session, agents []*agent.Agent, authoritative bool) {
	for _, a := range agents {
		if a == nil {
			continue
		}
		if _, ok := entry.hydrated[a.Name()]; ok && !authoritative {
			continue
		}
		r.restoreAgentToolsetState(ctx, sess, a)
		if entry.hydrated == nil {
			entry.hydrated = make(map[string]struct{})
		}
		entry.hydrated[a.Name()] = struct{}{}
	}
}

// hydrateSessionAgent restores a's persisted state into the session's live
// scope unless a holder already did. Without a live scope it restores directly.
func (r *LocalRuntime) hydrateSessionAgent(ctx context.Context, sess *session.Session, a *agent.Agent) {
	if sess == nil || a == nil {
		return
	}
	entry := r.liveToolsetScope(sess.ID)
	if entry == nil {
		r.restoreAgentToolsetState(ctx, sess, a)
		return
	}
	entry.mu.Lock()
	defer entry.mu.Unlock()
	if entry.retired {
		return
	}
	r.hydrateLocked(tools.WithStateScope(ctx, sess.ID), entry, sess, []*agent.Agent{a}, false)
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
// When authoritative, sess's state replaces what the scope holds for agents
// even if an earlier holder restored them. A continued durable run passes
// true: its checkpoint can carry activations newer than the session row an
// earlier holder, such as a tool listing, loaded.
func (r *LocalRuntime) acquireSessionToolsetScope(ctx context.Context, sess *session.Session, agents []*agent.Agent, authoritative bool) {
	if sess == nil || sess.ID == "" {
		return
	}
	sessID := sess.ID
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
		entry.refs++
		r.hydrateLocked(tools.WithStateScope(ctx, sessID), entry, sess, agents, authoritative)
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
		r.restoreAgentToolsetState(scopedCtx, sess, a)
	}
}
