package root

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/cli"
	"github.com/docker/docker-agent/pkg/servesafety"
	"github.com/docker/docker-agent/pkg/session"
)

func TestAGUIRejectsUnauthenticatedNonLoopbackBind(t *testing.T) {
	t.Parallel()

	cmd := newAGUICmd()
	cmd.SetArgs([]string{"agent.yaml", "--listen", "0.0.0.0:8084"})
	err := cmd.ExecuteContext(t.Context())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "require --auth-token or --insecure-no-auth")
}

func TestAGUIRejectsInvalidCORSOrigin(t *testing.T) {
	t.Parallel()

	cmd := newAGUICmd()
	cmd.SetArgs([]string{"agent.yaml", "--cors-origin", "~("})
	err := cmd.ExecuteContext(t.Context())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid --cors-origin")
}

func TestAGUIRejectsInvalidSafety(t *testing.T) {
	t.Parallel()

	cmd := newAGUICmd()
	cmd.SetArgs([]string{"agent.yaml", "--safety", "reckless"})
	err := cmd.ExecuteContext(t.Context())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid --safety value")
}

func TestAGUIInterruptsAreOptIn(t *testing.T) {
	t.Parallel()

	for _, name := range []string{"tool-approval", "elicitation", "shared-state"} {
		flag := newAGUICmd().Flags().Lookup(name)
		require.NotNil(t, flag, name)
		assert.Equal(t, "false", flag.DefValue, name)
	}
}

// --tool-approval raises interrupts only under a policy that asks.
func TestAGUIWarnsWhenToolApprovalHasNoEffect(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		policy       session.SafetyPolicy
		toolApproval bool
		warns        bool
	}{
		{session.SafetyPolicyRestricted, true, true},
		{session.SafetyPolicyAutonomous, true, true},
		{session.SafetyPolicyBalanced, true, false},
		{session.SafetyPolicyStrict, true, false},
		{session.SafetyPolicyRestricted, false, false},
	} {
		var buf bytes.Buffer
		reportAGUISafety(cli.NewPrinter(&buf), tc.toolApproval, false)(servesafety.Resolved{Policy: tc.policy, Source: servesafety.SourceDefault})
		assert.Contains(t, buf.String(), "Tool safety policy: "+string(tc.policy))
		if tc.warns {
			assert.Contains(t, buf.String(), "Warning: --tool-approval has no effect with the "+string(tc.policy)+" safety policy", tc.policy)
		} else {
			assert.NotContains(t, buf.String(), "Warning", tc.policy)
		}
	}
}

// --shared-state changes nothing under strict without --tool-approval: the
// state tools ask for approval, which is denied.
func TestAGUIWarnsWhenSharedStateHasNoEffect(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		policy       session.SafetyPolicy
		toolApproval bool
		warns        bool
	}{
		{session.SafetyPolicyStrict, false, true},
		{session.SafetyPolicyStrict, true, false},
		{session.SafetyPolicyBalanced, false, false},
		{session.SafetyPolicyRestricted, false, false},
		{session.SafetyPolicyAutonomous, false, false},
	} {
		var buf bytes.Buffer
		reportAGUISafety(cli.NewPrinter(&buf), tc.toolApproval, true)(servesafety.Resolved{Policy: tc.policy, Source: servesafety.SourceDefault})
		if tc.warns {
			assert.Contains(t, buf.String(), "Warning: --shared-state has no effect with the strict safety policy", tc.policy)
		} else {
			assert.NotContains(t, buf.String(), "--shared-state", tc.policy)
		}
	}
	var buf bytes.Buffer
	reportAGUISafety(cli.NewPrinter(&buf), false, false)(servesafety.Resolved{Policy: session.SafetyPolicyStrict, Source: servesafety.SourceDefault})
	assert.NotContains(t, buf.String(), "Warning")
}

func TestAGUIRejectsNonPositiveMaxRequestSize(t *testing.T) {
	t.Parallel()

	for _, value := range []string{"0", "-1"} {
		cmd := newAGUICmd()
		cmd.SetArgs([]string{"agent.yaml", "--max-request-size=" + value})
		err := cmd.ExecuteContext(t.Context())
		require.Error(t, err, value)
		assert.Contains(t, err.Error(), "--max-request-size must be positive", value)
	}
}
