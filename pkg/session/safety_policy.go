package session

import (
	"slices"

	"github.com/docker/docker-agent/pkg/safety"
)

// SafetyPolicy is the per-session safety mode. The runtime routes
// tool calls to allow/ask/deny through the (mode × safety-label)
// table in pkg/runtime/toolexec; custom permission rules always win
// over the mode.
//
// Empty means "never explicitly chosen": tool calls behave like the
// pre-modes default (read-only-annotated tools auto-approve, everything
// else asks), except that ToolsApproved=true upgrades it to Autonomous.
type SafetyPolicy string

const (
	// SafetyPolicyStrict prompts on every tool call, including
	// read-only ones. Only custom allow rules silence a prompt.
	SafetyPolicyStrict = SafetyPolicy(safety.PolicyStrict)
	// SafetyPolicyBalanced auto-approves classifier-safe calls
	// (safe-listed shell commands, read-only-annotated tools); asks
	// on destructive and unknown.
	SafetyPolicyBalanced = SafetyPolicy(safety.PolicyBalanced)
	// SafetyPolicyRestricted is the fail-closed mode for unattended /
	// headless runs: classifier-safe calls auto-approve, destructive
	// and unknown calls are denied without ever prompting. Custom
	// rules still win (an explicit allow can approve a destructive
	// call, a deny always blocks, a session ask still prompts).
	SafetyPolicyRestricted = SafetyPolicy(safety.PolicyRestricted)
	// SafetyPolicyAutonomous auto-approves every call (legacy yolo).
	// Only custom deny/ask rules and preempt hooks still gate.
	SafetyPolicyAutonomous = SafetyPolicy(safety.PolicyAutonomous)
)

// Normalize maps legacy policy values onto the current mode vocabulary.
func (p SafetyPolicy) Normalize() SafetyPolicy {
	return SafetyPolicy(safety.Policy(p).Normalize())
}

// MinSafetyPolicy returns the more restrictive of two concrete safety modes.
func MinSafetyPolicy(a, b SafetyPolicy) SafetyPolicy {
	return SafetyPolicy(safety.MinPolicy(safety.Policy(a), safety.Policy(b)))
}

// IsValid accepts current values, the legacy aliases, and empty.
func (p SafetyPolicy) IsValid() bool {
	return safety.Policy(p).IsValid()
}

// PermissionsConfig defines session-level tool permission overrides
// using pattern-based rules (Allow/Ask/Deny arrays).
type PermissionsConfig struct {
	// Allow lists tool name patterns that are auto-approved without user confirmation.
	Allow []string `json:"allow,omitempty"`
	// Ask lists tool name patterns that always require user confirmation,
	// even for tools that are normally auto-approved (e.g. read-only tools).
	Ask []string `json:"ask,omitempty"`
	// Deny lists tool name patterns that are always rejected.
	Deny []string `json:"deny,omitempty"`
}

// Clone returns a deep copy of the permissions configuration.
func (c *PermissionsConfig) Clone() *PermissionsConfig {
	if c == nil {
		return nil
	}
	return &PermissionsConfig{
		Allow: slices.Clone(c.Allow),
		Ask:   slices.Clone(c.Ask),
		Deny:  slices.Clone(c.Deny),
	}
}

func (s *Session) safetyModeState() safety.ModeState {
	return safety.ModeState{
		Policy:        safety.Policy(s.SafetyPolicy),
		Prior:         safety.Policy(s.PriorSafetyPolicy),
		ToolsApproved: s.ToolsApproved,
	}
}

func (s *Session) applySafetyModeState(st safety.ModeState) {
	s.SafetyPolicy = SafetyPolicy(st.Policy)
	s.PriorSafetyPolicy = SafetyPolicy(st.Prior)
	s.ToolsApproved = st.ToolsApproved
}

// IsToolsApproved reports whether every tool call auto-approves. Safe for concurrent use.
func (s *Session) IsToolsApproved() bool {
	return s.GetSafetyPolicy() == SafetyPolicyAutonomous
}

// GetSafetyPolicy returns the session's effective safety mode. Safe for concurrent use.
func (s *Session) GetSafetyPolicy() SafetyPolicy {
	s.mu.RLock()
	defer s.mu.RUnlock()
	st := s.safetyModeState()
	return SafetyPolicy(st.Effective())
}

// ClonePermissions returns a deep copy of the session's PermissionsConfig. Safe for concurrent use.
func (s *Session) ClonePermissions() *PermissionsConfig {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.Permissions.Clone()
}

// SetPermissions safely updates the session's PermissionsConfig.
func (s *Session) SetPermissions(perms *PermissionsConfig) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.markDirtyFieldLocked(dirtyPermissions)
	s.Permissions = perms.Clone()
}

// RollbackPermissions reverts PermissionsConfig while restoring only
// dirtyPermissions dirtiness captured before the optimistic mutation.
func (s *Session) RollbackPermissions(perms *PermissionsConfig, before DirtyMarker) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Permissions = perms.Clone()
	s.restoreFieldDirtyMaskLocked(before, dirtyPermissions)
}

// SetToolsApproved is the legacy --yolo toggle. Prefer [Session.SetSafetyPolicy].
func (s *Session) SetToolsApproved(approved bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	prevPolicy := s.SafetyPolicy
	st := s.safetyModeState()
	st.SetToolsApproved(approved)
	s.applySafetyModeState(st)
	mask := dirtyToolsApproved
	if s.SafetyPolicy != prevPolicy {
		mask |= dirtySafety
	}
	s.markDirtyFieldLocked(mask)
}

// SetSafetyPolicy updates the session's safety mode under s.mu, normalizing legacy aliases.
func (s *Session) SetSafetyPolicy(policy SafetyPolicy) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.safetyModeState()
	st.SetPolicy(safety.Policy(policy))
	s.applySafetyModeState(st)
	s.markDirtyFieldLocked(dirtySafety | dirtyToolsApproved)
}

// GetPriorSafetyPolicy returns the yolo-toggle memory. Safe for concurrent use.
func (s *Session) GetPriorSafetyPolicy() SafetyPolicy {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.PriorSafetyPolicy
}

// RestoreSafetyState sets the safety policy and yolo-toggle memory atomically.
func (s *Session) RestoreSafetyState(policy, prior SafetyPolicy) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.safetyModeState()
	st.Restore(safety.Policy(policy), safety.Policy(prior))
	s.applySafetyModeState(st)
	s.markDirtyFieldLocked(dirtySafety | dirtyToolsApproved)
}

// ToggleYolo flips the session between Autonomous and the prior mode.
func (s *Session) ToggleYolo() {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.safetyModeState()
	st.ToggleYolo()
	s.applySafetyModeState(st)
	s.markDirtyFieldLocked(dirtySafety | dirtyToolsApproved)
}

// RollbackSafetyState reverts safety policy and yolo-toggle memory while
// restoring only safety/toolsApproved dirtiness captured before mutation.
func (s *Session) RollbackSafetyState(policy, prior SafetyPolicy, before DirtyMarker) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.safetyModeState()
	st.Restore(safety.Policy(policy), safety.Policy(prior))
	s.applySafetyModeState(st)
	s.restoreFieldDirtyMaskLocked(before, dirtySafety|dirtyToolsApproved)
}

// RollbackToggleYolo toggles yolo back while restoring only safety/toolsApproved
// dirtiness captured before the optimistic toggle.
func (s *Session) RollbackToggleYolo(before DirtyMarker) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.safetyModeState()
	st.ToggleYolo()
	s.applySafetyModeState(st)
	s.restoreFieldDirtyMaskLocked(before, dirtySafety|dirtyToolsApproved)
}

// AppendPermissionAllow adds toolName to the session's Allow list under s.mu.
func (s *Session) AppendPermissionAllow(toolName string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.markDirtyFieldLocked(dirtyPermissions)
	if s.Permissions == nil {
		s.Permissions = &PermissionsConfig{}
	}
	if !slices.Contains(s.Permissions.Allow, toolName) {
		s.Permissions.Allow = append(s.Permissions.Allow, toolName)
	}
}
