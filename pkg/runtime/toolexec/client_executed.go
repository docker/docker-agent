package toolexec

import "context"

// ApprovalSourceClientExecuted is recorded when a call is handed to the
// client application that runs it.
const ApprovalSourceClientExecuted = "client_executed"

// ClientExecutedApproval approves the calls of client-executed tools, for
// servers whose client application runs them and asks its own user. The
// safety mode weighs what the server runs: it does not decide these calls,
// which the pre_tool_use hooks still see. Nobody is asked about them here
// either. Explicit permission rules still apply.
var ClientExecutedApproval = Approval{
	Decide: func(_ context.Context, req ApprovalRequest) PermissionDecision {
		if req.Tool.ClientExecuted && req.Decision.Reason == ReasonMode {
			req.Decision.Outcome = OutcomeAsk
		}
		return req.Decision
	},
	Answer: func(_ context.Context, req ApprovalRequest) (PermissionDecision, bool) {
		switch {
		case !req.Tool.ClientExecuted:
			return PermissionDecision{}, false
		case req.Decision.Outcome == OutcomeDeny && req.Decision.Reason == ReasonChecker:
			return req.Decision, true
		}
		return PermissionDecision{Outcome: OutcomeAllow, Reason: ReasonApprover, Source: ApprovalSourceClientExecuted}, true
	},
}
