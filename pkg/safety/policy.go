package safety

// Policy is the per-session safety mode. The runtime routes
// tool calls to allow/ask/deny through the (mode × safety-label)
// table in pkg/runtime/toolexec; custom permission rules always win
// over the mode.
//
// Empty means "never explicitly chosen": tool calls behave like the
// pre-modes default (read-only-annotated tools auto-approve, everything
// else asks), except that ToolsApproved=true upgrades it to Autonomous.
type Policy string

const (
	// PolicyStrict prompts on every tool call, including
	// read-only ones. Only custom allow rules silence a prompt.
	PolicyStrict Policy = "strict"
	// PolicyBalanced auto-approves classifier-safe calls
	// (safe-listed shell commands, read-only-annotated tools); asks
	// on destructive and unknown.
	PolicyBalanced Policy = "balanced"
	// PolicyRestricted is the fail-closed mode for unattended /
	// headless runs: classifier-safe calls auto-approve, destructive
	// and unknown calls are denied without ever prompting. Custom
	// rules still win (an explicit allow can approve a destructive
	// call, a deny always blocks, a session ask still prompts).
	PolicyRestricted Policy = "restricted"
	// PolicyAutonomous auto-approves every call (legacy yolo).
	// Only custom deny/ask rules and preempt hooks still gate.
	PolicyAutonomous Policy = "autonomous"
)

// Legacy safety-policy values accepted on input (API requests,
// persisted sessions) and normalized by [Policy.Normalize].
// Never emitted by new code.
const (
	legacyPolicyUnsafe   Policy = "unsafe"
	legacyPolicySafer    Policy = "safer"
	legacyPolicySafeAuto Policy = "safe-auto"
)

// Normalize maps legacy policy values onto the current mode
// vocabulary: unsafe → autonomous, safer / safe-auto → balanced
// (the cautious mapping: old "safer" also waved unknown calls
// through, balanced asks about them). Current values and empty pass
// through unchanged; unrecognised values collapse to strict so an
// unknown input can never widen approval.
func (p Policy) Normalize() Policy {
	switch p {
	case "", PolicyStrict, PolicyBalanced, PolicyRestricted, PolicyAutonomous:
		return p
	case legacyPolicyUnsafe:
		return PolicyAutonomous
	case legacyPolicySafer, legacyPolicySafeAuto:
		return PolicyBalanced
	default:
		return PolicyStrict
	}
}

// MinPolicy returns the more restrictive of two concrete safety modes.
// Under NonInteractive, strict and balanced deny calls that need confirmation,
// restricted permits only classifier-safe calls, and autonomous never asks.
// Empty is an unset legacy mode rather than an ordered policy, so an empty input
// yields empty; callers applying a policy ceiling must handle it explicitly.
func MinPolicy(a, b Policy) Policy {
	a = a.Normalize()
	b = b.Normalize()
	if a == "" || b == "" {
		return ""
	}

	if policyRank(a) <= policyRank(b) {
		return a
	}
	return b
}

func policyRank(policy Policy) int {
	switch policy {
	case PolicyStrict:
		return 0
	case PolicyBalanced:
		return 1
	case PolicyRestricted:
		return 2
	case PolicyAutonomous:
		return 3
	default:
		return 0
	}
}

// IsValid accepts current values, the legacy aliases, and empty.
func (p Policy) IsValid() bool {
	switch p {
	case "", PolicyStrict, PolicyBalanced, PolicyRestricted, PolicyAutonomous,
		legacyPolicyUnsafe, legacyPolicySafer, legacyPolicySafeAuto:
		return true
	}
	return false
}

// ModeState encapsulates the safety-mode fields and transition rules shared by
// sessions without prescribing their storage layout or synchronization.
type ModeState struct {
	Policy        Policy
	Prior         Policy
	ToolsApproved bool
}

// Effective returns the active safety mode, upgrading an unset policy to
// [PolicyAutonomous] when legacy ToolsApproved is set.
func (st *ModeState) Effective() Policy {
	policy := st.Policy.Normalize()
	if policy == "" && st.ToolsApproved {
		return PolicyAutonomous
	}
	return policy
}

// SetPolicy sets the mode, normalizes legacy aliases, syncs ToolsApproved,
// and clears any yolo-toggle memory.
func (st *ModeState) SetPolicy(policy Policy) {
	st.Policy = policy.Normalize()
	st.ToolsApproved = st.Policy == PolicyAutonomous
	st.Prior = ""
}

// SetToolsApproved applies the legacy --yolo toggle, pinning an unset policy
// to [PolicyAutonomous] when enabled.
func (st *ModeState) SetToolsApproved(approved bool) {
	st.ToolsApproved = approved
	if approved && st.Policy == "" {
		st.Policy = PolicyAutonomous
	}
}

// Restore sets both policy and prior toggle memory and syncs ToolsApproved.
// Callers must synchronize concurrent access.
func (st *ModeState) Restore(policy, prior Policy) {
	st.Policy = policy.Normalize()
	st.Prior = prior.Normalize()
	st.ToolsApproved = st.Policy == PolicyAutonomous
}

// ToggleYolo flips between [PolicyAutonomous] and the prior mode.
func (st *ModeState) ToggleYolo() {
	current := st.Effective()
	if current == PolicyAutonomous {
		st.Policy = st.Prior.Normalize()
		st.Prior = ""
	} else {
		st.Prior = current
		st.Policy = PolicyAutonomous
	}
	st.ToolsApproved = st.Policy == PolicyAutonomous
}
