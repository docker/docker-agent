package runtime

import (
	"context"
	"errors"
	"log/slog"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tools"
)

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

func (r *LocalRuntime) acquireSessionToolsetScope(sessID string) bool {
	if sessID == "" {
		return false
	}
	r.toolsetScopeMu.Lock()
	defer r.toolsetScopeMu.Unlock()

	if r.toolsetScopeRefs == nil {
		r.toolsetScopeRefs = make(map[string]int)
	}
	r.toolsetScopeRefs[sessID]++
	return r.toolsetScopeRefs[sessID] == 1
}

func (r *LocalRuntime) releaseSessionToolsetScope(ctx context.Context, sess *session.Session) {
	if sess == nil || sess.ID == "" {
		return
	}

	r.toolsetScopeMu.Lock()
	count := r.toolsetScopeRefs[sess.ID]
	if count > 1 {
		r.toolsetScopeRefs[sess.ID] = count - 1
		r.toolsetScopeMu.Unlock()
		return
	}
	delete(r.toolsetScopeRefs, sess.ID)
	r.toolsetScopeMu.Unlock()

	r.releaseToolsetStateAcrossTeam(tools.WithStateScope(ctx, sess.ID), sess)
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
