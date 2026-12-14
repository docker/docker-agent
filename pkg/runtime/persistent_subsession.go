package runtime

import (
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

// resumeSubSession prepares prev to run cfg's task: it refreshes the
// settings derived from the parent and the agent, some of which a reload
// drops, and appends the task as a new user turn after the existing history.
func resumeSubSession(parent, prev *session.Session, cfg SubSessionConfig, childAgent *agent.Agent) {
	attachedFiles := parent.AttachedFilesSnapshot()
	prev.Apply(subSessionOpts(parent, cfg, childAgent, attachedFiles)...)
	prev.AddMessage(session.UserMessage(buildFollowUpTaskMessage(cfg.Task, cfg.ExpectedOutput, attachedFiles)))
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
