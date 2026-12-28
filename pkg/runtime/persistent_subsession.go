package runtime

import (
	"context"
	"strings"
	"sync"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/session"
)

// persistentSubSessionAttribute marks a transfer_task sub-session that a
// later transfer to the same agent continues. Its value is the agent name.
// Attributes are persisted, so the marker survives a parent reload.
const persistentSubSessionAttribute = "docker-agent.persistent_sub_session.agent"

// persistentTransfers keeps two transfers from running in the same
// persistent sub-session at once.
type persistentTransfers struct {
	mu     sync.Mutex
	active map[persistentTransferKey]struct{}
}

type persistentTransferKey struct {
	parentID string
	agent    string
}

// claim reserves the persistent sub-session of agentName under parentID. It
// returns a release func, or false when another transfer holds it.
func (p *persistentTransfers) claim(parentID, agentName string) (func(), bool) {
	key := persistentTransferKey{parentID: parentID, agent: agentName}
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, busy := p.active[key]; busy {
		return nil, false
	}
	if p.active == nil {
		p.active = make(map[persistentTransferKey]struct{})
	}
	p.active[key] = struct{}{}
	return func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		delete(p.active, key)
	}, true
}

// latestPersistentSubSession returns the sub-session that the most recent
// persistent transfer to agentName ran in, or nil.
func latestPersistentSubSession(parent *session.Session, agentName string) *session.Session {
	return parent.LatestSubSession(func(sub *session.Session) bool {
		return sub.AttributesSnapshot()[persistentSubSessionAttribute] == agentName
	})
}

// resumeSubSession returns a copy of prev that is ready to run cfg's task: it
// has fresh settings derived from the parent and the agent, and the task as a
// new user turn after the existing history. start is the index of that turn.
// prev is attached to the parent and may have concurrent readers, so its
// settings are left untouched. Background agents that prev started attach
// their results to the copy.
func resumeSubSession(parent, prev *session.Session, cfg SubSessionConfig, childAgent *agent.Agent) (s *session.Session, start int) {
	attachedFiles := parent.AttachedFilesSnapshot()
	s = prev.ResumeCopy(subSessionOpts(parent, cfg, childAgent, attachedFiles)...)
	start = s.AddMessage(session.UserMessage(buildFollowUpTaskMessage(cfg.Task, cfg.ExpectedOutput, attachedFiles)))
	return s, start
}

// emitResumedUsage reports the usage of a resumed sub-session and then of its
// parent. A restored parent counted the child's earlier cost as its own until
// now; the two snapshots move that cost to the child, so consumers that sum
// per-session snapshots do not count it twice.
func (r *LocalRuntime) emitResumedUsage(ctx context.Context, parent, s *session.Session, caller, child *agent.Agent, evts EventSink) {
	emit := func(sess *session.Session, a *agent.Agent) {
		limit := r.contextLimitForAgentModel(ctx, a, r.getEffectiveModelID(ctx, a))
		usage := SessionUsage(sess, limit, a.CompactionTrigger().EffectiveFraction(limit))
		usage.SnapshotOnly = true
		evts.Emit(NewTokenUsageEvent(sess.ID, a.Name(), usage))
	}
	emit(s, child)
	emit(parent, caller)
}

// buildFollowUpTaskMessage is the user turn that hands a new task to a
// resumed sub-session. Unlike the first task it is not a system message, so
// the agent sees it after its earlier work.
func buildFollowUpTaskMessage(task, expectedOutput string, attachedFiles []string) string {
	var b strings.Builder
	b.WriteString("You have a new task from the agent that delegated to you. Build on your earlier work in this conversation to complete it:")
	writeTaskDetails(&b, task, expectedOutput, attachedFiles)
	return b.String()
}
