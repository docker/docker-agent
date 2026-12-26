package runtime

import (
	"context"
	"slices"

	"github.com/docker/docker-agent/pkg/session"
)

type modelSwitchCallKey struct{}

// Synchronous sub-agents inherit their foreground call. Detached calls are
// identified by their own child session, independently of any foreground run.
type modelSwitchCall struct {
	rec           *runRecord
	sessionID, id string
}

func modelSwitchCallFrom(ctx context.Context) modelSwitchCall {
	call, _ := ctx.Value(modelSwitchCallKey{}).(modelSwitchCall)
	return call
}

type modelSwitch struct {
	call modelSwitchCall
	ref  string
}

type agentModelSwitches struct {
	settled string
	pending []modelSwitch
}

// noteModelSwitch is called under modelSwitchMu before the live selection is
// written to the session.
func (r *LocalRuntime) noteModelSwitch(ctx context.Context, sess *session.Session, agentName, modelRef string) {
	call := modelSwitchCallFrom(ctx)
	if call.id == "" {
		return
	}
	if r.pendingModelSwitches == nil {
		r.pendingModelSwitches = make(map[string]map[string]*agentModelSwitches)
	}
	agents := r.pendingModelSwitches[sess.ID]
	if agents == nil {
		agents = make(map[string]*agentModelSwitches)
		r.pendingModelSwitches[sess.ID] = agents
	}
	current, _ := sess.AgentModelOverride(agentName)
	switches := agents[agentName]
	if switches == nil || switches.pending[len(switches.pending)-1].ref != current {
		switches = &agentModelSwitches{settled: current}
		agents[agentName] = switches
	}
	switches.pending = append(switches.pending, modelSwitch{call: call, ref: modelRef})
}

// settleModelSwitches credits a call when its result is recorded. An empty
// call ID credits all switches by that run or detached child. A newer settled
// switch supersedes earlier switches. The caller holds modelSwitchMu.
func (r *LocalRuntime) settleModelSwitches(sessionID string, call modelSwitchCall) {
	agents := r.pendingModelSwitches[sessionID]
	for name, switches := range agents {
		for i, pending := range slices.Backward(switches.pending) {
			if pending.call.rec != call.rec || pending.call.sessionID != call.sessionID ||
				(call.id != "" && pending.call.id != call.id) {
				continue
			}
			switches.settled = pending.ref
			clear(switches.pending[:i+1])
			switches.pending = switches.pending[i+1:]
			if len(switches.pending) == 0 {
				delete(agents, name)
			}
			break
		}
	}
	if len(agents) == 0 {
		delete(r.pendingModelSwitches, sessionID)
	}
}

// An ended run leaves its live model selections in place.
func (r *LocalRuntime) settleEndedModelSwitches(sessionID string, owner modelSwitchCall) {
	root := r.root()
	root.modelSwitchMu.Lock()
	defer root.modelSwitchMu.Unlock()
	root.settleModelSwitches(sessionID, owner)
}

// settledModelOverrides takes host selections directly from the session and
// masks unfinished tool switches. The caller holds modelSwitchMu.
func (r *LocalRuntime) settledModelOverrides(sess *session.Session) map[string]string {
	overrides := modelOverridesOf(sess)
	for name, switches := range r.pendingModelSwitches[sess.ID] {
		if overrides[name] != switches.pending[len(switches.pending)-1].ref {
			continue
		}
		if switches.settled == "" {
			delete(overrides, name)
		} else {
			overrides[name] = switches.settled
		}
	}
	return overrides
}
