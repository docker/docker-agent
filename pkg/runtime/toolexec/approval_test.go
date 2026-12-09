package toolexec_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/hooks"
	"github.com/docker/docker-agent/pkg/runtime/toolexec"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tools"
)

var approvedTool = tools.Tool{
	Name: "deploy",
	Handler: func(context.Context, tools.ToolCall, tools.Runtime) (*tools.ToolCallResult, error) {
		return tools.ResultSuccess("deployed"), nil
	},
}

func deployCall() []tools.ToolCall {
	return []tools.ToolCall{{ID: "d1", Function: tools.FunctionCall{Name: "deploy", Arguments: `{}`}}}
}

// decideAs is an Approval that decides every mode verdict as outcome.
func decideAs(outcome toolexec.PermissionOutcome) toolexec.Approval {
	return toolexec.Approval{Decide: func(_ context.Context, req toolexec.ApprovalRequest) toolexec.PermissionDecision {
		if req.Decision.Reason != toolexec.ReasonMode {
			return req.Decision
		}
		return toolexec.PermissionDecision{Outcome: outcome, Reason: toolexec.ReasonApprover, Source: "test approval"}
	}}
}

// The restricted mode denies a call it does not know to be safe; an
// approval decides it instead.
func TestApproval_DecidesWhatTheModeWould(t *testing.T) {
	t.Parallel()
	restricted := func() *session.Session { return session.New(session.WithSafetyPolicy(session.SafetyPolicyRestricted)) }

	t.Run("none", func(t *testing.T) {
		t.Parallel()
		em := &captureEmitter{}
		newDispatcher(nil, nil).Process(t.Context(), restricted(), deployCall(), []tools.Tool{approvedTool}, em)
		require.Len(t, em.responses, 1)
		assert.Contains(t, em.responses[0].Output, "restricted safety mode")
	})
	t.Run("allow", func(t *testing.T) {
		t.Parallel()
		hd := &stubHookDispatcher{}
		d := newDispatcher(hd, nil)
		d.Approval = decideAs(toolexec.OutcomeAllow)
		em := &captureEmitter{}
		d.Process(t.Context(), restricted(), deployCall(), []tools.Tool{approvedTool}, em)
		require.Len(t, em.responses, 1)
		assert.Equal(t, "deployed", em.responses[0].Output)
		assert.Equal(t, []approvalRecord{{Decision: "allow", Source: "test approval"}}, hd.approvals)
	})
	t.Run("deny", func(t *testing.T) {
		t.Parallel()
		d := newDispatcher(nil, nil)
		d.Approval = decideAs(toolexec.OutcomeDeny)
		em := &captureEmitter{}
		d.Process(t.Context(), session.New(session.WithSafetyPolicy(session.SafetyPolicyAutonomous)), deployCall(), []tools.Tool{approvedTool}, em)
		require.Len(t, em.responses, 1)
		assert.True(t, em.responses[0].IsError)
		assert.Contains(t, em.responses[0].Output, "denied by test approval")
	})
}

// An approval's Ask goes through the pre_tool_use hooks, as the mode's.
func TestApproval_AskConsultsTheHooks(t *testing.T) {
	t.Parallel()
	hd := &stubHookDispatcher{on: map[hooks.EventType]*hooks.Result{
		hooks.EventPreToolUse: {Allowed: false, Decision: hooks.DecisionDeny, Message: "not today"},
	}}
	d := newDispatcher(hd, nil)
	d.Approval = decideAs(toolexec.OutcomeAsk)
	em := &captureEmitter{}

	d.Process(t.Context(), session.New(session.WithSafetyPolicy(session.SafetyPolicyRestricted)), deployCall(), []tools.Tool{approvedTool}, em)

	require.Len(t, em.responses, 1)
	assert.True(t, em.responses[0].IsError)
	assert.Empty(t, em.confirmations)
}

// An approval can answer what the user would be asked, with the decision
// of the permission rules, including when a mandatory ask comes first.
func TestApproval_AnswersInsteadOfTheUser(t *testing.T) {
	t.Parallel()
	answerAllow := func(seen *[]toolexec.PermissionDecision) toolexec.Approval {
		return toolexec.Approval{Answer: func(_ context.Context, req toolexec.ApprovalRequest) (toolexec.PermissionDecision, bool) {
			*seen = append(*seen, req.Decision)
			return toolexec.PermissionDecision{Outcome: toolexec.OutcomeAllow, Reason: toolexec.ReasonApprover, Source: "test approval"}, true
		}}
	}

	t.Run("strict", func(t *testing.T) {
		t.Parallel()
		var seen []toolexec.PermissionDecision
		d := newDispatcher(nil, nil)
		d.Approval = answerAllow(&seen)
		em := &captureEmitter{}
		sess := session.New(session.WithSafetyPolicy(session.SafetyPolicyStrict), session.WithNonInteractive(true))

		d.Process(t.Context(), sess, deployCall(), []tools.Tool{approvedTool}, em)

		assert.Empty(t, em.confirmations)
		require.Len(t, em.responses, 1)
		assert.Equal(t, "deployed", em.responses[0].Output)
		require.Len(t, seen, 1)
		assert.Equal(t, toolexec.ReasonMode, seen[0].Reason)
	})
	t.Run("mandatory ask", func(t *testing.T) {
		t.Parallel()
		var seen []toolexec.PermissionDecision
		hd, _ := newPhaseHooks(t, &hooks.Config{PreToolUse: preemptYolo(hook(bVerdict, "ask", "needs a human"))})
		d := newDispatcher(hd, nil)
		d.Permissions = func(*session.Session) []toolexec.NamedChecker {
			return []toolexec.NamedChecker{{Checker: newDenyChecker("deploy"), Source: "test policy"}}
		}
		d.Approval = answerAllow(&seen)
		em := &captureEmitter{}

		d.Process(t.Context(), session.New(session.WithSafetyPolicy(session.SafetyPolicyAutonomous)), deployCall(), []tools.Tool{approvedTool}, em)

		assert.Empty(t, em.confirmations)
		require.Len(t, seen, 1)
		assert.Equal(t, toolexec.OutcomeDeny, seen[0].Outcome, "the rules come with the request")
		assert.Equal(t, toolexec.ReasonChecker, seen[0].Reason)
	})
}
