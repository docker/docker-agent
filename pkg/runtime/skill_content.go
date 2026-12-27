package runtime

import (
	"context"
	"errors"
	"slices"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/httpclient"
	"github.com/docker/docker-agent/pkg/runtime/toolexec"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tools"
	skillstool "github.com/docker/docker-agent/pkg/tools/builtin/skills"
)

// skillRuntime keeps embedded commands disabled while enforcing the caller's policy.
type skillRuntime struct {
	tools.NopRuntime

	runtime   *LocalRuntime
	agent     *agent.Agent
	sessionID string
}

func (r skillRuntime) CheckSkillContent(ctx context.Context, content tools.SkillContent) error {
	return toolexec.CheckSkillContent(ctx, &hookDispatcher{hooks: &r.runtime.hooks}, r.agent, r.sessionID, content)
}

func (r *LocalRuntime) ReadSkillContent(ctx context.Context, sess *session.Session, name string) (string, error) {
	a := r.CurrentAgent()
	if sess != nil {
		a = r.resolveSessionAgent(sess)
	}
	return r.readAgentSkillContent(ctx, sess, a, name, name, false)
}

// SessionAgentSkillsToolset returns the toolset of the next request's agent.
func (r *LocalRuntime) SessionAgentSkillsToolset(sess *session.Session) *skillstool.ToolSet {
	return agentSkillsToolset(r.requestAgent(sess))
}

// ReadSessionAgentInlineSkillContent resolves against the same agent as
// SessionAgentSkillsToolset, without expanding fork skills in the parent.
func (r *LocalRuntime) ReadSessionAgentInlineSkillContent(ctx context.Context, sess *session.Session, name, ref string) (string, error) {
	return r.readAgentSkillContent(ctx, sess, r.requestAgent(sess), name, ref, true)
}

func (r *LocalRuntime) readAgentSkillContent(ctx context.Context, sess *session.Session, a *agent.Agent, name, ref string, inlineOnly bool) (string, error) {
	st := agentSkillsToolset(a)
	if st == nil {
		return "", errors.New("no skills available")
	}
	if inlineOnly {
		if skill := st.FindSkill(name); skill != nil && skill.IsFork() {
			return "", errors.New("fork skills cannot be invoked inline")
		}
	}
	var sessionID string
	if sess != nil {
		sessionID = sess.ID
		ctx = httpclient.ContextWithSessionID(ctx, sess.ID)
	}
	rt := skillRuntime{runtime: r, agent: a, sessionID: sessionID}
	if inlineOnly {
		return st.ReadCommandSkillContent(ctx, name, ref, rt)
	}
	return st.ReadSkillContent(ctx, name, rt)
}

// Bind the policy to the same agent snapshot that supplied these standalone tools.
func bindSkillRuntime(agentTools []tools.Tool, rt tools.Runtime) []tools.Tool {
	bound := slices.Clone(agentTools)
	for i := range bound {
		handler := bound[i].Handler
		if handler != nil {
			bound[i].Handler = func(ctx context.Context, tc tools.ToolCall, _ tools.Runtime) (*tools.ToolCallResult, error) {
				return handler(ctx, tc, rt)
			}
		}
	}
	return bound
}
