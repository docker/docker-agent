package agents

import (
	"context"
	"sync"

	"github.com/docker/docker-agent/pkg/ahphost/chats"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/team"
	"github.com/docker/docker-agent/pkg/tools"
)

// teamChat is a conversation with an agent of a team.
type teamChat struct {
	backend    *Backend
	team       *team.Team
	provider   string
	workingDir string
	rt         runtime.Runtime

	// mu guards sess, which truncation replaces between turns, and the
	// tools of the session's active clients.
	mu          sync.Mutex
	sess        *session.Session
	clientTools []tools.Tool
}

func (c *teamChat) history() *session.Session {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sess
}

// runnable is the history ready for a run, offering the client tools of the
// moment: the runtime reads them unguarded while it runs.
func (c *teamChat) runnable() *session.Session {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sess.ClientTools = c.clientTools
	return c.sess
}

func (c *teamChat) Run(ctx context.Context, prompt *session.Message) <-chan runtime.Event {
	sess := c.runnable()
	sess.AddMessage(prompt)
	return c.rt.RunStream(ctx, sess)
}

func (c *teamChat) SetModel(ctx context.Context, id string) error {
	ms, ok := c.rt.(runtime.ModelSwitcher)
	if !ok {
		return runtime.ErrUnsupported
	}
	return ms.SetAgentModel(ctx, c.provider, id)
}

// SetSafety holds mu through the change: a truncation must not copy the
// history between.
func (c *teamChat) SetSafety(policy session.SafetyPolicy) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sess.SetSafetyPolicy(policy)
}

func (c *teamChat) Continue(ctx context.Context) <-chan runtime.Event {
	return c.rt.RunStream(ctx, c.runnable())
}

func (c *teamChat) Resume(ctx context.Context, req runtime.ResumeRequest) { c.rt.Resume(ctx, req) }

func (c *teamChat) OnElicitation(handle func(*runtime.ElicitationRequestEvent)) {
	sub, ok := c.rt.(runtime.ElicitationRequestSubscriber)
	if !ok {
		return
	}
	sub.OnElicitationRequest(func(event runtime.Event) {
		if e, ok := event.(*runtime.ElicitationRequestEvent); ok {
			handle(e)
		}
	})
}

func (c *teamChat) AnswerElicitation(ctx context.Context, id string, action tools.ElicitationAction, content map[string]any) error {
	return c.rt.ResumeElicitation(ctx, action, content, id)
}

func (c *teamChat) Steer(ctx context.Context, id string, message *session.Message) error {
	return c.rt.Steer(ctx, runtime.QueuedMessage{ID: id, Content: message.Message.Content, MultiContent: message.Message.MultiContent})
}

func (c *teamChat) CancelSteer(ctx context.Context, id string) bool {
	canceler, ok := c.rt.(runtime.PendingMessageCanceler)
	return ok && canceler.CancelSteer(ctx, id)
}

func (c *teamChat) Tools(ctx context.Context) ([]tools.Tool, error) {
	return c.rt.CurrentAgentTools(ctx)
}

func (c *teamChat) SetClientTools(list []tools.Tool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.clientTools = list
}

func (c *teamChat) Toolsets() []tools.ToolsetStatus {
	tm, ok := c.rt.(runtime.ToolsetManager)
	if !ok {
		return nil
	}
	return tm.CurrentAgentToolsetStatuses()
}

func (c *teamChat) RestartToolset(ctx context.Context, name string) error {
	tm, ok := c.rt.(runtime.ToolsetManager)
	if !ok {
		return runtime.ErrUnsupported
	}
	return tm.RestartToolset(ctx, name)
}

func (c *teamChat) Position() int { return c.history().ItemCount() }

func (c *teamChat) Truncate(position int) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	cut, err := session.BranchSession(c.sess, position)
	if err != nil {
		return err
	}
	cut.ID = c.sess.ID
	cut.SetTitle(c.sess.TitleSnapshot())
	cut.NonInteractive, cut.ToolApproval = true, true
	cut.ExtraToolSets = c.sess.ExtraToolSets
	c.sess = cut
	return nil
}

func (c *teamChat) Branch(ctx context.Context, position int, note string) (chats.Conversation, error) {
	c.mu.Lock()
	branched, err := session.BranchSession(c.sess, position)
	c.mu.Unlock()
	if err != nil {
		return nil, err
	}
	// Tools the user always allowed are allowed in this chat only: a branch
	// is another chat, which asks again.
	branched.Permissions = nil
	if note != "" {
		branched.AddMessage(session.ImplicitUserMessage(note))
	}
	return c.backend.branch(ctx, c.provider, c.workingDir, branched)
}

func (c *teamChat) Close(ctx context.Context) error {
	defer disposeTeam(ctx, c.team)
	return c.rt.Close()
}

var _ chats.Conversation = (*teamChat)(nil)
