package runtime

import (
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/team"
)

type activeTransfer struct {
	id        uint64
	sessionID string
	agent     string
}

// agentRouter owns the runtime's notion of "which agent is currently
// driving the conversation". All methods are safe for concurrent use.
type agentRouter struct {
	team *team.Team

	mu                   sync.Mutex
	current              atomic.Pointer[string]
	nextTransfer         uint64
	manualSeq            uint64
	currentManualSeq     uint64
	transferBase         string
	transferBaseSeq      uint64
	transferBaseDeferred bool
	transfers            []activeTransfer
}

// newAgentRouter builds an agentRouter with team t and an initial current
// agent name.
func newAgentRouter(t *team.Team, initial string) *agentRouter {
	r := &agentRouter{team: t}
	r.current.Store(&initial)
	return r
}

// Name returns the name of the currently active agent.
func (r *agentRouter) Name() string {
	if name := r.current.Load(); name != nil {
		return *name
	}
	return ""
}

// Set updates the shared current agent, or defers the change to transferBase
// while foreground transfers are active.
func (r *agentRouter) Set(name string) {
	r.set(name, false)
}

func (r *agentRouter) manualSequence() uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.manualSeq
}

func (r *agentRouter) set(name string, manual bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.setLocked(name, manual)
}

func (r *agentRouter) setLocked(name string, manual bool) {
	var seq uint64
	if manual {
		r.manualSeq++
		seq = r.manualSeq
	}
	if len(r.transfers) > 0 {
		r.transferBase = name
		r.transferBaseSeq = seq
		r.transferBaseDeferred = manual
		return
	}
	r.current.Store(&name)
	r.currentManualSeq = seq
}

// setRouteAgent updates sess's session-local routed agent under r.mu so
// route-revision transitions linearize with SetValidatedForSession without
// requiring transferEmitMu on TUI calls.
func (r *agentRouter) setRouteAgent(sess *session.Session, name string) {
	if sess == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	sess.SetRouteAgent(name)
}

// pushTransfer records an active foreground transfer and switches current to target.
func (r *agentRouter) pushTransfer(sessionID, target string) uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.pushTransferLocked(sessionID, target, r.manualSeq)
}

// pushTransferAfter records an active foreground transfer announced at
// announcedManualSeq, preserving any manual switch accepted during entry hooks
// before pushTransfer ran as a deferred manual selection.
func (r *agentRouter) pushTransferAfter(sessionID, target string, announcedManualSeq uint64) uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.pushTransferLocked(sessionID, target, announcedManualSeq)
}

func (r *agentRouter) pushTransferLocked(sessionID, target string, announcedManualSeq uint64) uint64 {
	if len(r.transfers) == 0 {
		r.transferBase = r.Name()
		r.transferBaseSeq = r.currentManualSeq
		r.transferBaseDeferred = r.currentManualSeq > announcedManualSeq
	} else if r.transferBaseSeq > announcedManualSeq {
		r.transferBaseDeferred = true
	}
	r.currentManualSeq = 0
	r.nextTransfer++
	id := r.nextTransfer
	r.transfers = append(r.transfers, activeTransfer{
		id:        id,
		sessionID: sessionID,
		agent:     target,
	})
	r.current.Store(&target)
	return id
}

// popTransfer removes the transfer identified by id and restores current to
// the next remaining transfer or transferBase (falling back to fallback).
func (r *agentRouter) popTransfer(id uint64, fallback string) (string, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	idx := slices.IndexFunc(r.transfers, func(t activeTransfer) bool {
		return t.id == id
	})
	if idx < 0 {
		return r.Name(), len(r.transfers) > 0
	}
	r.transfers = slices.Delete(r.transfers, idx, idx+1)
	if len(r.transfers) > 0 {
		next := r.transfers[len(r.transfers)-1].agent
		r.current.Store(&next)
		return next, true
	}
	base := r.transferBase
	baseSeq := r.transferBaseSeq
	if base == "" {
		base = fallback
		baseSeq = 0
	}
	r.transferBase = ""
	r.transferBaseSeq = 0
	r.transferBaseDeferred = false
	r.currentManualSeq = baseSeq
	r.current.Store(&base)
	return base, false
}

// transferSnapshot atomically reports whether any foreground transfer is
// active, any explicit manual switch deferred onto transferBase during the
// active transfer stack, and the shared current agent name.
func (r *agentRouter) transferSnapshot() (active bool, deferredManual, current string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	current = r.Name()
	if len(r.transfers) == 0 {
		return false, "", current
	}
	if r.transferBaseDeferred {
		return true, r.transferBase, current
	}
	return true, "", current
}

// transferring reports whether any foreground transfer is active.
func (r *agentRouter) transferring() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.transfers) > 0
}

// isActiveTransfer reports whether sessionID currently owns an active transfer.
func (r *agentRouter) isActiveTransfer(sessionID string) bool {
	if sessionID == "" {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.ContainsFunc(r.transfers, func(t activeTransfer) bool {
		return t.sessionID == sessionID
	})
}

// handoffSession atomically applies an in-session handoff and updates any
// matching active transfer entry so both see the same winning agent.
func (r *agentRouter) handoffSession(sess *session.Session, target string) bool {
	if sess == nil || target == "" {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !sess.TryAgentHandoff(target) {
		return false
	}
	for i := len(r.transfers) - 1; i >= 0; i-- {
		if r.transfers[i].sessionID == sess.ID {
			r.transfers[i].agent = target
			if i == len(r.transfers)-1 {
				r.current.Store(&target)
			}
			return true
		}
	}
	return true
}

// SetValidated checks that name exists in the team, then sets it as the
// current agent. Returns the team's lookup error unchanged so callers
// (e.g. the TUI's switch-agent flow) can propagate the same message.
func (r *agentRouter) SetValidated(name string) error {
	_, _, err := r.SetValidatedForSession(nil, name)
	return err
}

// SetValidatedForSession validates and accepts name on the router while
// atomically observing sess's RouteAgentState under r.mu so ordinary routed
// handoffs before acceptance are captured and ones after acceptance advance
// past the returned generation.
func (r *agentRouter) SetValidatedForSession(sess *session.Session, name string) (routeAgent string, routeGen uint64, err error) {
	if _, err := r.team.Agent(name); err != nil {
		return "", 0, err
	}
	r.mu.Lock()
	r.setLocked(name, true)
	if sess != nil {
		routeAgent, routeGen = sess.RouteAgentState()
	}
	r.mu.Unlock()
	slog.Debug("Switched current agent", "agent", name)
	return routeAgent, routeGen, nil
}

// Current returns the current agent. The returned agent is non-nil
// because NewLocalRuntime validates the initial name and Set callers
// either use SetValidated or have already validated against the team.
func (r *agentRouter) Current() *agent.Agent {
	a, _ := r.team.Agent(r.Name())
	return a
}

// ResolveSession returns the agent for sess: a hook-routed session's selected
// agent wins; then a session-local handoff agent; otherwise, when sess pins a specific
// agent (e.g. background agent tasks), that agent is returned directly
// instead of reading the shared current-agent field; otherwise Current
// is returned.
func (r *agentRouter) ResolveSession(sess *session.Session) *agent.Agent {
	if name := sess.RouteAgent(); name != "" {
		if a, err := r.team.Agent(name); err == nil {
			return a
		}
	}
	if name := sess.HandoffAgent(); name != "" {
		if a, err := r.team.Agent(name); err == nil {
			return a
		}
	}
	if sess.AgentName != "" {
		if a, err := r.team.Agent(sess.AgentName); err == nil {
			return a
		}
	}
	return r.Current()
}
