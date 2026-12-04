package toolexec_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/hooks"
	"github.com/docker/docker-agent/pkg/runtime/toolexec"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tools"
)

func clientCall() []tools.ToolCall {
	return []tools.ToolCall{{ID: "c1", Function: tools.FunctionCall{Name: "pick_date", Arguments: `{}`}}}
}

var clientTool = tools.Tool{Name: "pick_date", ClientExecuted: true}

// A client-executed call is handed over without a prompt, even where every
// other call would be asked about or denied for lack of a user.
func TestDispatcher_ClientExecutedCallIsDeferredWithoutApproval(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		sess func() *session.Session
	}{
		{"interactive", func() *session.Session { return session.New() }},
		{"non-interactive", func() *session.Session {
			s := session.New()
			s.NonInteractive = true
			return s
		}},
		{"non-interactive with tool approval", func() *session.Session {
			s := session.New()
			s.NonInteractive = true
			s.ToolApproval = true
			return s
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			a := newAgent()
			hd := &stubHookDispatcher{}
			d := &toolexec.Dispatcher{
				AgentFor: func(*session.Session) *agent.Agent { return a },
				Hooks:    hd,
			}
			em := &captureEmitter{}
			sess := tc.sess()

			d.Process(t.Context(), sess, clientCall(), []tools.Tool{clientTool}, em)

			require.Len(t, em.calls, 1)
			assert.Equal(t, "c1", em.calls[0].ID)
			assert.Empty(t, em.responses, "the client answers the call")
			assert.Empty(t, em.confirmations)
			assert.Empty(t, sess.OwnMessages(), "no result is recorded")
			assert.Equal(t, []approvalRecord{{Decision: "allow", Source: toolexec.ApprovalSourceClientExecuted}}, hd.approvals)
		})
	}
}

func TestDispatcher_ClientExecutedCallHonoursDenyRules(t *testing.T) {
	t.Parallel()
	a := newAgent()
	d := &toolexec.Dispatcher{
		AgentFor: func(*session.Session) *agent.Agent { return a },
		Permissions: func(*session.Session) []toolexec.NamedChecker {
			return []toolexec.NamedChecker{{Checker: newDenyChecker("pick_date"), Source: "test policy"}}
		},
	}
	em := &captureEmitter{}

	d.Process(t.Context(), session.New(), clientCall(), []tools.Tool{clientTool}, em)

	assert.Empty(t, em.calls)
	require.Len(t, em.responses, 1)
	assert.True(t, em.responses[0].IsError)
	assert.Contains(t, em.responses[0].Output, "denied by test policy")
}

// A mandatory ask enters the approval prompt before the permission rules:
// the client shortcut must not turn it into an allow over a matching deny.
func TestDispatcher_ClientExecutedCallMandatoryAsk(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		cfg    *hooks.Config
		denied bool
	}{
		{"preempt ask with deny rule", &hooks.Config{PreToolUse: preemptYolo(hook(bVerdict, "ask", "needs a human"))}, true},
		{"tool_guard ask with deny rule", &hooks.Config{ToolGuard: matchAll(hook(bVerdict, "ask", "needs a human"))}, true},
		{"preempt ask without deny rule", &hooks.Config{PreToolUse: preemptYolo(hook(bVerdict, "ask", "needs a human"))}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			hd, _ := newPhaseHooks(t, tc.cfg)
			d := newDispatcher(hd, nil)
			if tc.denied {
				d.Permissions = func(*session.Session) []toolexec.NamedChecker {
					return []toolexec.NamedChecker{{Checker: newDenyChecker("pick_date"), Source: "test policy"}}
				}
			}
			em := &captureEmitter{}

			d.Process(t.Context(), session.New(session.WithSafetyPolicy(session.SafetyPolicyAutonomous)), clientCall(), []tools.Tool{clientTool}, em)

			assert.Empty(t, em.confirmations)
			if !tc.denied {
				require.Len(t, em.calls, 1, "the client gets the call")
				assert.Empty(t, em.responses)
				return
			}
			assert.Empty(t, em.calls, "a denied call never reaches the client")
			require.Len(t, em.responses, 1)
			assert.True(t, em.responses[0].IsError)
			assert.Contains(t, em.responses[0].Output, "denied by test policy")
		})
	}
}

// The safety mode weighs what the server runs: it neither denies a
// client-executed call nor skips the pre_tool_use hooks for it.
var everyPolicy = []session.SafetyPolicy{
	"", session.SafetyPolicyStrict, session.SafetyPolicyBalanced,
	session.SafetyPolicyRestricted, session.SafetyPolicyAutonomous,
}

func TestDispatcher_ClientExecutedCallIsNotDeniedByTheMode(t *testing.T) {
	t.Parallel()
	for _, policy := range everyPolicy {
		t.Run(string(policy), func(t *testing.T) {
			t.Parallel()
			a := newAgent()
			d := &toolexec.Dispatcher{AgentFor: func(*session.Session) *agent.Agent { return a }}
			em := &captureEmitter{}

			d.Process(t.Context(), session.New(session.WithSafetyPolicy(policy), session.WithNonInteractive(true)), clientCall(), []tools.Tool{clientTool}, em)

			require.Len(t, em.calls, 1)
			assert.Empty(t, em.responses)
		})
	}
}

func TestDispatcher_ClientExecutedCallHonoursPreToolUseDeny(t *testing.T) {
	t.Parallel()
	for _, policy := range everyPolicy {
		t.Run(string(policy), func(t *testing.T) {
			t.Parallel()
			a := newAgent()
			hd := &stubHookDispatcher{on: map[hooks.EventType]*hooks.Result{
				hooks.EventPreToolUse: {Allowed: false, Decision: hooks.DecisionDeny, Message: "not today"},
			}}
			d := &toolexec.Dispatcher{
				AgentFor: func(*session.Session) *agent.Agent { return a },
				Hooks:    hd,
			}
			em := &captureEmitter{}

			d.Process(t.Context(), session.New(session.WithSafetyPolicy(policy)), clientCall(), []tools.Tool{clientTool}, em)

			assert.Empty(t, em.calls)
			require.Len(t, em.responses, 1)
			assert.True(t, em.responses[0].IsError)
		})
	}
}
