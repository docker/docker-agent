package runtime

import (
	"context"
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
		if err := r.sessionStore.UpdateSession(context.WithoutCancel(ctx), sess); err != nil {
			slog.WarnContext(ctx, "Failed to persist toolset state",
				"session_id", sess.ID, "agent", a.Name(), "error", err)
		}
	}
	return changed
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
