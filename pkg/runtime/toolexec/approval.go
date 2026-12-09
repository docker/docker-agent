package toolexec

import (
	"context"

	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tools"
)

// Approval adds a runtime user's own rules to how tool calls are approved,
// for tools whose approval the runtime alone cannot judge, such as tools
// that a client application runs. Either function may be nil.
type Approval struct {
	// Decide returns the decision to apply to a call, given the one the
	// permission rules and the session's safety mode reached. An Ask goes
	// on to the pre_tool_use hooks and the user, as the mode's does.
	Decide func(ctx context.Context, req ApprovalRequest) PermissionDecision
	// Answer answers a call that the dispatcher would ask the user about,
	// with an Allow or a Deny, or returns false to leave the question to
	// the user. req.Decision is what the permission rules and the mode
	// decide: a call can be asked about before they are applied.
	Answer func(ctx context.Context, req ApprovalRequest) (PermissionDecision, bool)
}

// ApprovalRequest is a tool call being approved.
type ApprovalRequest struct {
	Session *session.Session
	Tool    tools.Tool
	Call    tools.ToolCall
	// Decision is what the permission rules and the safety mode decided.
	Decision PermissionDecision
}

func (a Approval) decide(ctx context.Context, req ApprovalRequest) PermissionDecision {
	if a.Decide == nil {
		return req.Decision
	}
	return a.Decide(ctx, req)
}

func (a Approval) answer(ctx context.Context, req ApprovalRequest) (PermissionDecision, bool) {
	if a.Answer == nil {
		return PermissionDecision{}, false
	}
	return a.Answer(ctx, req)
}
