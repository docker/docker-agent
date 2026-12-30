package session

import (
	"maps"
	"slices"
	"strings"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/tools"
)

type Opt func(s *Session)

// WithAttributes sets generic session metadata from an independent copy of
// attributes. Empty keys are discarded; empty values are preserved.
func WithAttributes(attributes map[string]string) Opt {
	cloned := maps.Clone(attributes)
	delete(cloned, "")
	return func(s *Session) {
		s.mu.Lock()
		defer s.mu.Unlock()
		for k := range s.Attributes {
			if !IsToolsetAttributeKey(k) {
				s.markDirtyAttrLocked(k)
			}
		}
		for k := range cloned {
			if !IsToolsetAttributeKey(k) {
				s.markDirtyAttrLocked(k)
			}
		}
		s.Attributes = maps.Clone(cloned)
	}
}

func WithUserMessage(content string) Opt {
	return func(s *Session) {
		s.AddMessage(UserMessageAt(s.now(), content))
	}
}

func WithImplicitUserMessage(content string) Opt {
	return func(s *Session) {
		s.AddMessage(ImplicitUserMessageAt(s.now(), content))
	}
}

func WithSystemMessage(content string) Opt {
	return func(s *Session) {
		s.AddMessage(SystemMessageAt(s.now(), content))
	}
}

func WithMaxIterations(maxIterations int) Opt {
	return func(s *Session) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.MaxIterations = maxIterations
		s.markDirtyFieldLocked(dirtyMaxIterations)
	}
}

// WithMaxConsecutiveToolCalls sets the threshold for consecutive identical tool
// call detection. 0 means "use runtime default of 5". Negative values are
// ignored.
func WithMaxConsecutiveToolCalls(n int) Opt {
	return func(s *Session) {
		if n >= 0 {
			s.MaxConsecutiveToolCalls = n
		}
	}
}

// WithMaxOldToolCallTokens sets the maximum token budget for old tool call content.
// Positive values enable truncation; 0 and -1 disable truncation (unlimited tool content).
func WithMaxOldToolCallTokens(n int) Opt {
	return func(s *Session) {
		s.MaxOldToolCallTokens = n
	}
}

// WithMaxToolResultTokens sets the per-tool-result token cap applied at
// ingestion. Positive values enable middle-out truncation; 0 and -1 disable
// the cap (unbounded tool results).
func WithMaxToolResultTokens(n int) Opt {
	return func(s *Session) {
		s.MaxToolResultTokens = n
	}
}

// WithAgentLimits applies the limits configured on the agent. Apply it to a
// session loaded from a store too: the configuration may have changed, and
// stores keep only MaxIterations.
func WithAgentLimits(a *agent.Agent) Opt {
	return func(s *Session) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.MaxIterations = a.MaxIterations()
		s.MaxConsecutiveToolCalls = a.MaxConsecutiveToolCalls()
		s.MaxOldToolCallTokens = a.MaxOldToolCallTokens()
		s.MaxToolResultTokens = a.MaxToolResultTokens()
		s.markDirtyFieldLocked(dirtyMaxIterations)
	}
}

func WithOrigin(origin string) Opt {
	return func(s *Session) {
		s.Origin = origin
	}
}

func WithWorkingDir(workingDir string) Opt {
	return func(s *Session) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.WorkingDir = workingDir
		s.markDirtyFieldLocked(dirtyWorkingDir)
	}
}

func WithTitle(title string) Opt {
	return func(s *Session) {
		if strings.TrimSpace(title) == "" {
			return
		}
		s.SetTitle(title)
	}
}

func WithMessages(messages []Item) Opt {
	return func(s *Session) {
		s.Messages = messages
	}
}

// WithToolsApproved is the legacy --yolo setter. Prefer
// [WithSafetyPolicy]. With toolsApproved=true and no explicit
// SafetyPolicy, pins the policy to [SafetyPolicyAutonomous].
func WithToolsApproved(toolsApproved bool) Opt {
	return func(s *Session) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.ToolsApproved = toolsApproved
		mask := dirtyToolsApproved
		if toolsApproved && s.SafetyPolicy == "" {
			s.SafetyPolicy = SafetyPolicyAutonomous
			mask |= dirtySafety
		}
		s.markDirtyFieldLocked(mask)
	}
}

// WithSafetyPolicy sets the session's safety mode. The input is
// normalized (legacy aliases map onto the current mode vocabulary) and
// ToolsApproved is kept in sync so legacy readers of that flag agree
// with the mode. Empty means "no explicit choice" and is a no-op, so
// the option composes with [WithToolsApproved] regardless of order
// (--yolo callers pass ToolsApproved=true and an empty policy).
func WithSafetyPolicy(policy SafetyPolicy) Opt {
	return func(s *Session) {
		policy = policy.Normalize()
		if policy == "" {
			return
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		s.SafetyPolicy = policy
		s.ToolsApproved = policy == SafetyPolicyAutonomous
		s.markDirtyFieldLocked(dirtySafety | dirtyToolsApproved)
	}
}

func WithNonInteractive(nonInteractive bool) Opt {
	return func(s *Session) {
		s.NonInteractive = nonInteractive
	}
}

// WithToolApproval opts a NonInteractive session into out-of-band tool
// confirmation. See [Session.ToolApproval].
func WithToolApproval(toolApproval bool) Opt {
	return func(s *Session) {
		s.ToolApproval = toolApproval
	}
}

func WithHideToolResults(hideToolResults bool) Opt {
	return func(s *Session) {
		s.HideToolResults = hideToolResults
	}
}

func WithSendUserMessage(sendUserMessage bool) Opt {
	return func(s *Session) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.SendUserMessage = sendUserMessage
		s.markDirtyFieldLocked(dirtySendUserMessage)
	}
}

func WithPermissions(perms *PermissionsConfig) Opt {
	return func(s *Session) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.Permissions = perms.Clone()
		s.markDirtyFieldLocked(dirtyPermissions)
	}
}

// WithAgentHandoffs permits in-session routing for an otherwise pinned skill fork.
func WithAgentHandoffs() Opt {
	return func(s *Session) { s.routing.allowHandoffs = true }
}

// WithAgentName pins this session to a specific agent. When set, RunStream
// resolves the agent from the session rather than the shared runtime state,
// which is required for concurrent background agent tasks.
func WithAgentName(name string) Opt {
	return func(s *Session) {
		s.AgentName = name
	}
}

// WithParentID marks this session as a sub-session of the given parent.
// Sub-sessions are not persisted as standalone entries in the session store.
func WithParentID(parentID string) Opt {
	return func(s *Session) {
		s.ParentID = parentID
	}
}

// WithDelegationLineage records the chain of agents that delegated to produce
// this sub-session (root caller first, excluding the session's own agent).
// The slice is cloned so the session never shares backing storage with the
// caller — required for concurrent delegation fan-out from one parent.
func WithDelegationLineage(names []string) Opt {
	return func(s *Session) {
		s.DelegationLineage = slices.Clone(names)
	}
}

// WithID sets the session ID. If not set, a UUID will be generated.
func WithID(id string) Opt {
	return func(s *Session) {
		s.ID = id
	}
}

// WithExcludedTools sets tool names that should be filtered out of the agent's
// tool list for this session. This prevents recursive tool calls in skill
// sub-sessions.
func WithExcludedTools(names []string) Opt {
	return func(s *Session) {
		s.ExcludedTools = names
	}
}

// WithAllowedTools restricts the session's agent tools to those whose names
// match an entry (glob or exact). Used by fork-mode skill sub-sessions.
// ExtraToolSets are exempt from this filter.
func WithAllowedTools(names []string) Opt {
	return func(s *Session) {
		s.AllowedTools = names
	}
}

// WithExtraToolSets injects additional toolsets into the session on top of
// the agent's own toolsets. Used by fork-mode skill sub-sessions that declare
// assistive toolsets. Raw Runnable workers are owned until runtime Close;
// prewrapped toolsets remain owned by their team or embedder. Set extras before
// execution. Shared workers require one owner: use an explicit NewStartable
// wrapper to share across runtimes or for noncomparable runnable values.
func WithExtraToolSets(toolSets []tools.ToolSet) Opt {
	return func(s *Session) {
		s.ExtraToolSets = toolSets
	}
}

// WithStructuredOutputDisabled exempts the session from tool-mode
// structured-output enforcement. Used by fork-mode skill sub-sessions whose
// answers are free-form text for the calling agent.
func WithStructuredOutputDisabled(disabled bool) Opt {
	return func(s *Session) {
		s.DisableStructuredOutput = disabled
	}
}

// WithAttachedFiles seeds the session with absolute paths of files the user
// attached. Used when creating sub-sessions so that delegated agents inherit
// the parent's file context. Empty and duplicate paths are dropped.
func WithAttachedFiles(paths []string) Opt {
	return func(s *Session) {
		for _, p := range paths {
			s.AddAttachedFile(p)
		}
	}
}

// WithRootOf links a sub-session to the top-level session above parent.
func WithRootOf(parent *Session) Opt {
	return func(s *Session) {
		s.root = parent.Root()
	}
}
