package runtime

import (
	"context"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/hooks"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/team"
)

// newTestTeam builds a team with two agents named "root" and "child" so the
// router tests can exercise the validated/unvalidated/session-pinned paths.
func newTestTeam(t *testing.T) *team.Team {
	t.Helper()
	prov := &mockProvider{id: "test/mock-model"}
	root := agent.New("root", "root agent", agent.WithModel(prov))
	child := agent.New("child", "child agent", agent.WithModel(prov))
	return team.New(team.WithAgents(root, child))
}

func TestAgentRouter_NameAndCurrent(t *testing.T) {
	t.Parallel()

	tm := newTestTeam(t)
	// Use "child" as the initial agent so the test verifies that
	// newAgentRouter actually plumbs the initial name through (would
	// catch a regression where the field was hardcoded to "root").
	r := newAgentRouter(tm, "child")

	assert.Equal(t, "child", r.Name())
	a := r.Current()
	require.NotNil(t, a)
	assert.Equal(t, "child", a.Name())
}

func TestAgentRouter_SetUnvalidated(t *testing.T) {
	t.Parallel()

	tm := newTestTeam(t)
	r := newAgentRouter(tm, "root")

	r.Set("child")
	assert.Equal(t, "child", r.Name())

	a := r.Current()
	require.NotNil(t, a, "Current must resolve a valid agent after Set")
	assert.Equal(t, "child", a.Name())
}

func TestAgentRouter_SetValidated_Success(t *testing.T) {
	t.Parallel()

	tm := newTestTeam(t)
	r := newAgentRouter(tm, "root")

	require.NoError(t, r.SetValidated("child"))
	assert.Equal(t, "child", r.Name())
}

func TestAgentRouter_SetValidated_UnknownAgentLeavesNameUnchanged(t *testing.T) {
	t.Parallel()

	tm := newTestTeam(t)
	r := newAgentRouter(tm, "root")

	err := r.SetValidated("nope")
	require.Error(t, err, "validated set must propagate the team's lookup error")
	assert.Equal(t, "root", r.Name(), "current name must not change on validation failure")
}

func TestAgentRouter_ResolveSession_PinnedWins(t *testing.T) {
	t.Parallel()

	tm := newTestTeam(t)
	r := newAgentRouter(tm, "root")

	sess := session.New()
	sess.AgentName = "child"

	a := r.ResolveSession(sess)
	require.NotNil(t, a)
	assert.Equal(t, "child", a.Name(), "session pin must take precedence over the router's current agent")
	assert.Equal(t, "root", r.Name(), "ResolveSession must NOT mutate the router's current name")
}

func TestAgentRouter_ResolveSession_FallsBackToCurrent(t *testing.T) {
	t.Parallel()

	tm := newTestTeam(t)
	r := newAgentRouter(tm, "root")

	// No pin: ResolveSession returns Current.
	a := r.ResolveSession(session.New())
	require.NotNil(t, a)
	assert.Equal(t, "root", a.Name())
}

func TestAgentRouter_ResolveSession_UnknownPinFallsBackToCurrent(t *testing.T) {
	t.Parallel()

	tm := newTestTeam(t)
	r := newAgentRouter(tm, "root")

	sess := session.New()
	sess.AgentName = "ghost"

	a := r.ResolveSession(sess)
	require.NotNil(t, a)
	assert.Equal(t, "root", a.Name(), "unknown pin must fall back to Current rather than returning nil")
}

// TestAgentRouter_ConcurrentSafety drives many concurrent Name/Set/Current
// calls under -race to confirm the atomic-pointer contract.
func TestAgentRouter_ConcurrentSafety(t *testing.T) {
	t.Parallel()

	tm := newTestTeam(t)
	r := newAgentRouter(tm, "root")

	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for i := range 200 {
				if i%2 == 0 {
					r.Set("root")
				} else {
					r.Set("child")
				}
			}
		})
		wg.Go(func() {
			for range 200 {
				_ = r.Name()
			}
		})
		wg.Go(func() {
			for range 200 {
				_ = r.Current()
			}
		})
	}
	wg.Wait()

	// After all writers finish, the router must still report a valid agent.
	got := r.Name()
	assert.Contains(t, []string{"root", "child"}, got)
}

func TestAgentRouter_TransferStackOutOfOrderPop(t *testing.T) {
	t.Parallel()

	prov := &mockProvider{id: "test/mock-model"}
	tm := team.New(team.WithAgents(
		agent.New("root", "", agent.WithModel(prov)),
		agent.New("alpha", "", agent.WithModel(prov)),
		agent.New("beta", "", agent.WithModel(prov)),
	))
	r := newAgentRouter(tm, "root")

	tokAlpha := r.pushTransfer("sess-alpha", "alpha")
	assert.Equal(t, "alpha", r.Name())
	assert.True(t, r.isActiveTransfer("sess-alpha"))

	tokBeta := r.pushTransfer("sess-beta", "beta")
	assert.Equal(t, "beta", r.Name())
	assert.True(t, r.isActiveTransfer("sess-beta"))

	restored, remaining := r.popTransfer(tokAlpha, "root")
	assert.True(t, remaining)
	assert.Equal(t, "beta", restored)
	assert.Equal(t, "beta", r.Name())
	assert.False(t, r.isActiveTransfer("sess-alpha"))
	assert.True(t, r.isActiveTransfer("sess-beta"))

	restored, remaining = r.popTransfer(tokBeta, "root")
	assert.False(t, remaining)
	assert.Equal(t, "root", restored)
	assert.Equal(t, "root", r.Name())
	assert.False(t, r.isActiveTransfer("sess-beta"))
}

func TestAgentRouter_SetDuringActiveTransferUpdatesBase(t *testing.T) {
	t.Parallel()

	prov := &mockProvider{id: "test/mock-model"}
	tm := team.New(team.WithAgents(
		agent.New("root", "", agent.WithModel(prov)),
		agent.New("alpha", "", agent.WithModel(prov)),
		agent.New("reviewer", "", agent.WithModel(prov)),
	))
	r := newAgentRouter(tm, "root")

	tok := r.pushTransfer("sess-alpha", "alpha")
	assert.Equal(t, "alpha", r.Name())

	r.Set("reviewer")
	assert.Equal(t, "alpha", r.Name())

	restored, remaining := r.popTransfer(tok, "root")
	assert.False(t, remaining)
	assert.Equal(t, "reviewer", restored)
	assert.Equal(t, "reviewer", r.Name())
}

func TestAgentRouter_ConcurrentTransfersRestoreBase(t *testing.T) {
	t.Parallel()

	tm := newTestTeam(t)
	r := newAgentRouter(tm, "root")

	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 100 {
				tok := r.pushTransfer("s", "child")
				_ = r.Name()
				_ = r.isActiveTransfer("s")
				r.popTransfer(tok, "root")
			}
		})
	}
	wg.Wait()

	assert.Equal(t, "root", r.Name())
	assert.False(t, r.isActiveTransfer("s"))
}

func TestAgentRouter_PopTransferUnknownAndFallback(t *testing.T) {
	t.Parallel()

	tm := newTestTeam(t)
	r := newAgentRouter(tm, "")

	assert.False(t, r.isActiveTransfer(""))

	tok := r.pushTransfer("sess-a", "alpha")
	assert.Equal(t, "alpha", r.Name())

	// Unknown token leaves the active transfer untouched.
	cur, remaining := r.popTransfer(tok+999, "fallback")
	assert.True(t, remaining)
	assert.Equal(t, "alpha", cur)
	assert.True(t, r.isActiveTransfer("sess-a"))

	// Empty transferBase falls back to fallback.
	restored, remaining := r.popTransfer(tok, "fallback")
	assert.False(t, remaining)
	assert.Equal(t, "fallback", restored)
	assert.Equal(t, "fallback", r.Name())

	// Duplicate pop is a safe no-op.
	restored, remaining = r.popTransfer(tok, "other")
	assert.False(t, remaining)
	assert.Equal(t, "fallback", restored)
}

func TestAgentRouter_HandoffSession(t *testing.T) {
	t.Parallel()

	prov := &mockProvider{id: "test/mock-model"}
	tm := team.New(team.WithAgents(
		agent.New("root", "", agent.WithModel(prov)),
		agent.New("triage", "", agent.WithModel(prov)),
		agent.New("specialist", "", agent.WithModel(prov)),
		agent.New("helper", "", agent.WithModel(prov)),
	))
	r := newAgentRouter(tm, "root")

	// Rejects nil, empty target, or sessions that disallow handoffs.
	disallowed := session.New(session.WithAgentName("triage"))
	assert.False(t, r.handoffSession(nil, "specialist"))
	assert.False(t, r.handoffSession(disallowed, ""))
	assert.False(t, r.handoffSession(disallowed, "specialist"))
	assert.Equal(t, "root", r.Name())

	child := session.New(session.WithAgentName("triage"), session.WithAgentHandoffs())
	tok1 := r.pushTransfer(child.ID, "triage")
	assert.Equal(t, "triage", r.Name())

	// Top active transfer handoff updates both session and router atomically.
	assert.True(t, r.handoffSession(child, "specialist"))
	assert.Equal(t, "specialist", child.HandoffAgent())
	assert.Equal(t, "specialist", r.Name())

	// Nested transfer pushes on top; popping it restores the updated handoff agent.
	tok2 := r.pushTransfer("sess-2", "helper")
	assert.Equal(t, "helper", r.Name())

	restored, remaining := r.popTransfer(tok2, "root")
	assert.True(t, remaining)
	assert.Equal(t, "specialist", restored)
	assert.Equal(t, "specialist", r.Name())

	restored, remaining = r.popTransfer(tok1, "root")
	assert.False(t, remaining)
	assert.Equal(t, "root", restored)
}

func TestAgentRouter_ConcurrentHandoffSessionAgreesOnWinner(t *testing.T) {
	t.Parallel()

	prov := &mockProvider{id: "test/mock-model"}
	tm := team.New(team.WithAgents(
		agent.New("root", "", agent.WithModel(prov)),
		agent.New("triage", "", agent.WithModel(prov)),
		agent.New("alpha", "", agent.WithModel(prov)),
		agent.New("beta", "", agent.WithModel(prov)),
	))

	for range 50 {
		r := newAgentRouter(tm, "root")
		child := session.New(session.WithAgentName("triage"), session.WithAgentHandoffs())
		tok := r.pushTransfer(child.ID, "triage")

		var wg sync.WaitGroup
		wg.Go(func() { r.handoffSession(child, "alpha") })
		wg.Go(func() { r.handoffSession(child, "beta") })
		wg.Wait()

		assert.Equal(t, child.HandoffAgent(), r.Name(), "session and router must agree on the winning handoff")
		restored, remaining := r.popTransfer(tok, "root")
		assert.False(t, remaining)
		assert.Equal(t, "root", restored)
	}
}

func TestLocalRuntimeTransferAgentState(t *testing.T) {
	t.Parallel()

	var zero LocalRuntime
	active, deferred, current := zero.TransferAgentState()
	assert.False(t, active)
	assert.Empty(t, deferred)
	assert.Empty(t, current)

	prov := &mockProvider{}
	tm := team.New(team.WithAgents(
		agent.New("root", "", agent.WithModel(prov)),
		agent.New("worker", "", agent.WithModel(prov)),
		agent.New("reviewer", "", agent.WithModel(prov)),
		agent.New("analyst", "", agent.WithModel(prov)),
	))
	rt := &LocalRuntime{
		team:   tm,
		agents: newAgentRouter(tm, "root"),
	}

	active, deferred, current = rt.TransferAgentState()
	assert.False(t, active)
	assert.Empty(t, deferred)
	assert.Equal(t, "root", current)

	// Entering a transfer activates it without a deferred manual override.
	tok1 := rt.agents.pushTransfer("child-1", "worker")
	active, deferred, current = rt.TransferAgentState()
	assert.True(t, active)
	assert.Empty(t, deferred)
	assert.Equal(t, "worker", current)

	// Explicit manual switch during a transfer defers onto transferBase.
	require.NoError(t, rt.SetCurrentAgent(t.Context(), "reviewer"))
	active, deferred, current = rt.TransferAgentState()
	assert.True(t, active)
	assert.Equal(t, "reviewer", deferred)
	assert.Equal(t, "worker", current)

	// Nested transfer preserves the deferred manual selection through inner pop.
	tok2 := rt.agents.pushTransfer("child-2", "analyst")
	active, deferred, current = rt.TransferAgentState()
	assert.True(t, active)
	assert.Equal(t, "reviewer", deferred)
	assert.Equal(t, "analyst", current)

	rt.agents.popTransfer(tok2, "worker")
	active, deferred, current = rt.TransferAgentState()
	assert.True(t, active)
	assert.Equal(t, "reviewer", deferred)
	assert.Equal(t, "worker", current)

	// Final unwind applies the deferred manual selection to current and clears deferred state.
	rt.agents.popTransfer(tok1, "root")
	active, deferred, current = rt.TransferAgentState()
	assert.False(t, active)
	assert.Empty(t, deferred)
	assert.Equal(t, "reviewer", current)

	// A subsequent transfer starts without carrying over any prior deferred selection;
	// an internal non-manual Set during transfer defers to transferBase without
	// marking a manual override.
	tok3 := rt.agents.pushTransfer("child-3", "analyst")
	rt.setCurrentAgent("worker")
	active, deferred, current = rt.TransferAgentState()
	assert.True(t, active)
	assert.Empty(t, deferred)
	assert.Equal(t, "analyst", current)
	rt.agents.popTransfer(tok3, "reviewer")
	active, deferred, current = rt.TransferAgentState()
	assert.False(t, active)
	assert.Empty(t, deferred)
	assert.Equal(t, "worker", current)
}

func TestLocalRuntimeProductionOrdering_RoutedHandoffAndBackToBackTransfers(t *testing.T) {
	t.Parallel()

	prov := &mockProvider{id: "test/mock-model"}
	root := agent.New("root", "", agent.WithModel(prov))
	specialist := agent.New("specialist", "", agent.WithModel(prov))
	worker := agent.New("worker", "", agent.WithModel(prov))
	reviewer := agent.New("reviewer", "", agent.WithModel(prov))
	analyst := agent.New("analyst", "", agent.WithModel(prov))

	rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root, specialist, worker, reviewer, analyst)),
		WithSessionCompaction(false),
		WithModelStore(mockModelStore{}),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, rt.Close()) })

	sess := session.New()
	sess.SetRouted()
	sess.SetRouteAgent("specialist")
	_, genBeforeManual := sess.RouteAgentState()

	// Back-to-back transfers out of routed parent specialist with queued events:
	// Transfer 1 unwinds and queues AgentSwitching(false), then Transfer 2 enters
	// and a manual SetCurrentAgent defers into Transfer 2 before events are drained.
	var queued []Event
	sink := EventSinkFunc(func(ev Event) { queued = append(queued, ev) })

	restore1 := rt.swapCurrentAgent(t.Context(), sess, "child-1", specialist, worker, sink)
	restore1()

	restore2 := rt.swapCurrentAgent(t.Context(), sess, "child-2", specialist, analyst, sink)
	require.NoError(t, rt.SetCurrentAgent(t.Context(), "reviewer"))

	// Queued events contain Transfer 1's AgentSwitching(false) before Transfer 2's
	// entry events, yet TransferAgentState authoritatively reports reviewer deferred
	// into live Transfer 2.
	require.GreaterOrEqual(t, len(queued), 6)
	sw1End, ok := queued[2].(*AgentSwitchingEvent)
	require.True(t, ok)
	assert.False(t, sw1End.Switching)
	assert.Equal(t, "worker", sw1End.FromAgent)

	active, deferred, current := rt.TransferAgentState()
	assert.True(t, active)
	assert.Equal(t, "reviewer", deferred)
	assert.Equal(t, "analyst", current)

	// Transfer 2 unwinds: reviewer moves into shared current while sess.RouteAgent
	// remains at the pre-manual generation.
	restore2()
	active, deferred, current = rt.TransferAgentState()
	assert.False(t, active)
	assert.Empty(t, deferred)
	assert.Equal(t, "reviewer", current)
	routeAgent, genAfterUnwind := sess.RouteAgentState()
	assert.Equal(t, "specialist", routeAgent)
	assert.Equal(t, genBeforeManual, genAfterUnwind)

	// Routed ordinary handoff (switchSessionAgent) updates sess.RouteAgent and
	// bumps generation while emitting only AgentInfo.
	beforeHandoffEvents := len(queued)
	rt.switchSessionAgent(t.Context(), sess, analyst, sink)
	routeAgent, genAfterHandoff := sess.RouteAgentState()
	assert.Equal(t, "analyst", routeAgent)
	assert.Greater(t, genAfterHandoff, genBeforeManual)
	require.Len(t, queued, beforeHandoffEvents+1)
	info, ok := queued[beforeHandoffEvents].(*AgentInfoEvent)
	require.True(t, ok)
	assert.Equal(t, "analyst", info.AgentName)
}

func TestLocalRuntimeProductionOrdering_ManualSwitchDuringEntryHookBeforePushTransfer(t *testing.T) {
	t.Parallel()

	newHookedRuntime := func(t *testing.T, onEntry func(in *hooks.Input)) (*LocalRuntime, map[string]*agent.Agent) {
		t.Helper()
		prov := &mockProvider{id: "test/mock-model"}
		switchHook := &hooks.Config{
			OnAgentSwitch: []hooks.Hook{{
				Type:    hooks.HookTypeBuiltin,
				Command: "test_entry_gate",
			}},
		}
		agentsByName := map[string]*agent.Agent{
			"root":       agent.New("root", "", agent.WithModel(prov), agent.WithHooks(switchHook)),
			"specialist": agent.New("specialist", "", agent.WithModel(prov), agent.WithHooks(switchHook)),
			"worker":     agent.New("worker", "", agent.WithModel(prov)),
			"reviewer":   agent.New("reviewer", "", agent.WithModel(prov), agent.WithHooks(switchHook)),
			"analyst":    agent.New("analyst", "", agent.WithModel(prov)),
		}
		tm := team.New(team.WithAgents(
			agentsByName["root"],
			agentsByName["specialist"],
			agentsByName["worker"],
			agentsByName["reviewer"],
			agentsByName["analyst"],
		))
		rt, err := NewLocalRuntime(t.Context(), tm,
			WithSessionCompaction(false),
			WithModelStore(mockModelStore{}),
		)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, rt.Close()) })

		require.NoError(t, rt.hooksRegistry.RegisterBuiltin("test_entry_gate", func(_ context.Context, in *hooks.Input, _ []string) (*hooks.Output, error) {
			if in != nil && in.AgentSwitchKind == agentSwitchKindTransferTask && onEntry != nil {
				onEntry(in)
			}
			return nil, nil
		}))
		rt.buildHooksExecutors()
		return rt, agentsByName
	}

	t.Run("non-routed manual selection during entry hook survives pushTransfer and does not leak to later transfers", func(t *testing.T) {
		t.Parallel()

		hookEntered := make(chan struct{})
		releaseHook := make(chan struct{})
		var gateOnce sync.Once
		rt, agents := newHookedRuntime(t, func(*hooks.Input) {
			gateOnce.Do(func() {
				close(hookEntered)
				<-releaseHook
			})
		})

		var mu sync.Mutex
		var events []Event
		sink := EventSinkFunc(func(ev Event) {
			mu.Lock()
			defer mu.Unlock()
			events = append(events, ev)
		})

		sess := session.New()
		restoreCh := make(chan func(), 1)
		go func() {
			restoreCh <- rt.swapCurrentAgent(t.Context(), sess, "child-1", agents["root"], agents["worker"], sink)
		}()

		<-hookEntered

		// Production ordering: AgentSwitching(true) was emitted before the entry hook,
		// while pushTransfer and AgentInfo(worker) have not run yet.
		mu.Lock()
		require.Len(t, events, 1)
		sw, ok := events[0].(*AgentSwitchingEvent)
		require.True(t, ok)
		assert.True(t, sw.Switching)
		assert.Equal(t, "root", sw.FromAgent)
		assert.Equal(t, "worker", sw.ToAgent)
		mu.Unlock()

		active, deferred, current := rt.TransferAgentState()
		assert.False(t, active)
		assert.Empty(t, deferred)
		assert.Equal(t, "root", current)

		// User manually switches to reviewer while the entry hook is still running.
		require.NoError(t, rt.SetCurrentAgent(t.Context(), "reviewer"))
		active, deferred, current = rt.TransferAgentState()
		assert.False(t, active)
		assert.Empty(t, deferred)
		assert.Equal(t, "reviewer", current)

		// Entry hook finishes and pushTransferAfter activates worker.
		close(releaseHook)
		restore := <-restoreCh

		active, deferred, current = rt.TransferAgentState()
		assert.True(t, active)
		assert.Equal(t, "reviewer", deferred, "manual switch accepted during entry hook must stay deferred after pushTransfer")
		assert.Equal(t, "worker", current)

		// Unwinding restores reviewer into shared current and clears deferred state.
		restore()
		active, deferred, current = rt.TransferAgentState()
		assert.False(t, active)
		assert.Empty(t, deferred)
		assert.Equal(t, "reviewer", current)

		// A later transfer announced after unwind must NOT treat the prior turn's
		// manual selection as a new deferred override.
		restore2 := rt.swapCurrentAgent(t.Context(), sess, "child-2", agents["reviewer"], agents["analyst"], sink)
		active, deferred, current = rt.TransferAgentState()
		assert.True(t, active)
		assert.Empty(t, deferred)
		assert.Equal(t, "analyst", current)
		restore2()

		active, deferred, current = rt.TransferAgentState()
		assert.False(t, active)
		assert.Empty(t, deferred)
		assert.Equal(t, "reviewer", current)
	})

	t.Run("routed parent selecting entry agent during entry hook survives pushTransfer while non-manual Set does not", func(t *testing.T) {
		t.Parallel()

		hookEntered := make(chan struct{})
		releaseHook := make(chan struct{})
		var gateOnce sync.Once
		rt, agents := newHookedRuntime(t, func(*hooks.Input) {
			gateOnce.Do(func() {
				close(hookEntered)
				<-releaseHook
			})
		})

		sess := session.New()
		sess.SetRouted()
		sess.SetRouteAgent("specialist")
		sink := EventSinkFunc(func(Event) {})

		restoreCh := make(chan func(), 1)
		go func() {
			restoreCh <- rt.swapCurrentAgent(t.Context(), sess, "child-1", agents["specialist"], agents["worker"], sink)
		}()

		<-hookEntered

		// Even manually selecting the shared entry agent ("root") while routed to
		// "specialist" must be preserved across pushTransfer.
		require.NoError(t, rt.SetCurrentAgent(t.Context(), "root"))
		close(releaseHook)
		restore := <-restoreCh

		active, deferred, current := rt.TransferAgentState()
		assert.True(t, active)
		assert.Equal(t, "root", deferred)
		assert.Equal(t, "worker", current)
		restore()

		// Non-manual internal Set after a manual switch during entry hook must NOT
		// masquerade as a manual deferred override.
		announced := rt.agents.manualSequence()
		require.NoError(t, rt.SetCurrentAgent(t.Context(), "reviewer"))
		rt.setCurrentAgent("analyst")
		tok := rt.agents.pushTransferAfter("child-2", "worker", announced)
		active, deferred, current = rt.TransferAgentState()
		assert.True(t, active)
		assert.Empty(t, deferred)
		assert.Equal(t, "worker", current)
		rt.agents.popTransfer(tok, "root")
		active, deferred, current = rt.TransferAgentState()
		assert.False(t, active)
		assert.Empty(t, deferred)
		assert.Equal(t, "analyst", current)
	})

	t.Run("overlapping transfer announced before manual switch retains deferred override after earlier transfer pops", func(t *testing.T) {
		t.Parallel()

		rt, _ := newHookedRuntime(t, nil)

		// Transfer 1 is active and Transfer 2 is announced before the manual switch.
		announced1 := rt.agents.manualSequence()
		tok1 := rt.agents.pushTransferAfter("child-1", "worker", announced1)
		announced2 := rt.agents.manualSequence()

		require.NoError(t, rt.SetCurrentAgent(t.Context(), "reviewer"))

		// Transfer 1 unwinds before Transfer 2 finishes its entry hook and pushes.
		rt.agents.popTransfer(tok1, "root")
		active, deferred, current := rt.TransferAgentState()
		assert.False(t, active)
		assert.Empty(t, deferred)
		assert.Equal(t, "reviewer", current)

		tok2 := rt.agents.pushTransferAfter("child-2", "analyst", announced2)
		active, deferred, current = rt.TransferAgentState()
		assert.True(t, active)
		assert.Equal(t, "reviewer", deferred)
		assert.Equal(t, "analyst", current)

		rt.agents.popTransfer(tok2, "root")
		active, deferred, current = rt.TransferAgentState()
		assert.False(t, active)
		assert.Empty(t, deferred)
		assert.Equal(t, "reviewer", current)

		// A fresh transfer announced after unwind does not inherit reviewer.
		announced3 := rt.agents.manualSequence()
		tok3 := rt.agents.pushTransferAfter("child-3", "worker", announced3)
		active, deferred, current = rt.TransferAgentState()
		assert.True(t, active)
		assert.Empty(t, deferred)
		assert.Equal(t, "worker", current)
		rt.agents.popTransfer(tok3, "reviewer")
	})
}

func TestLocalRuntimeProductionOrdering_RoutedHandoffLinearizedWithManualSwitch(t *testing.T) {
	t.Parallel()

	newRuntime := func(t *testing.T) (*LocalRuntime, map[string]*agent.Agent) {
		t.Helper()
		prov := &mockProvider{id: "test/mock-model"}
		agentsByName := map[string]*agent.Agent{
			"root":       agent.New("root", "", agent.WithModel(prov)),
			"specialist": agent.New("specialist", "", agent.WithModel(prov)),
			"reviewer":   agent.New("reviewer", "", agent.WithModel(prov)),
			"analyst":    agent.New("analyst", "", agent.WithModel(prov)),
		}
		tm := team.New(team.WithAgents(
			agentsByName["root"],
			agentsByName["specialist"],
			agentsByName["reviewer"],
			agentsByName["analyst"],
		))
		rt, err := NewLocalRuntime(t.Context(), tm,
			WithSessionCompaction(false),
			WithModelStore(mockModelStore{}),
		)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, rt.Close()) })
		return rt, agentsByName
	}

	t.Run("ordinary routed handoff before manual acceptance captures new route revision without blocking on transferEmitMu", func(t *testing.T) {
		t.Parallel()

		for _, initialRoute := range []string{"specialist", ""} {
			t.Run("initial="+initialRoute, func(t *testing.T) {
				t.Parallel()

				rt, agents := newRuntime(t)
				sess := session.New()
				sess.SetRouted()
				if initialRoute != "" {
					rt.agents.setRouteAgent(sess, initialRoute)
				}

				emitEntered := make(chan struct{})
				releaseEmit := make(chan struct{})
				var emitted []Event
				var emitMu sync.Mutex
				blockingSink := EventSinkFunc(func(ev Event) {
					emitMu.Lock()
					emitted = append(emitted, ev)
					emitMu.Unlock()
					close(emitEntered)
					<-releaseEmit
				})

				handoffDone := make(chan struct{})
				go func() {
					defer close(handoffDone)
					rt.switchSessionAgent(t.Context(), sess, agents["analyst"], blockingSink)
				}()

				// switchSessionAgent has updated sess.RouteAgent under agents.mu and is
				// now blocked in evts.Emit while holding transferEmitMu.
				<-emitEntered

				_, genAfterHandoff := sess.RouteAgentState()

				// Manual acceptance must NOT block on transferEmitMu and must observe
				// the handoff's new route revision so the manual target is preserved.
				routeAgent, routeGen, err := rt.SetCurrentAgentForSession(t.Context(), sess, "reviewer")
				require.NoError(t, err)
				assert.Equal(t, "analyst", routeAgent)
				assert.Equal(t, genAfterHandoff, routeGen)
				assert.Equal(t, "reviewer", rt.CurrentAgentName(t.Context()))

				// Unknown agent rejection also does not block on transferEmitMu or mutate state.
				badAgent, badGen, err := rt.SetCurrentAgentForSession(t.Context(), sess, "nonexistent")
				require.Error(t, err)
				assert.Empty(t, badAgent)
				assert.Zero(t, badGen)
				assert.Equal(t, "reviewer", rt.CurrentAgentName(t.Context()))

				close(releaseEmit)
				<-handoffDone

				emitMu.Lock()
				defer emitMu.Unlock()
				require.Len(t, emitted, 1)
				info, ok := emitted[0].(*AgentInfoEvent)
				require.True(t, ok)
				assert.Equal(t, "analyst", info.AgentName)
			})
		}
	})

	t.Run("ordinary routed handoff after manual acceptance advances route generation past observed revision", func(t *testing.T) {
		t.Parallel()

		for _, initialRoute := range []string{"specialist", ""} {
			t.Run("initial="+initialRoute, func(t *testing.T) {
				t.Parallel()

				rt, agents := newRuntime(t)
				sess := session.New()
				sess.SetRouted()
				if initialRoute != "" {
					rt.agents.setRouteAgent(sess, initialRoute)
				}
				_, genBefore := sess.RouteAgentState()

				routeAgent, routeGen, err := rt.SetCurrentAgentForSession(t.Context(), sess, "reviewer")
				require.NoError(t, err)
				assert.Equal(t, initialRoute, routeAgent)
				assert.Equal(t, genBefore, routeGen)
				assert.Equal(t, "reviewer", rt.CurrentAgentName(t.Context()))

				rt.switchSessionAgent(t.Context(), sess, agents["analyst"], EventSinkFunc(func(Event) {}))

				postAgent, postGen := sess.RouteAgentState()
				assert.Equal(t, "analyst", postAgent)
				assert.Greater(t, postGen, routeGen)
			})
		}
	})

	t.Run("concurrent routed handoff and manual switch satisfy linearization invariant", func(t *testing.T) {
		t.Parallel()

		for _, initialRoute := range []string{"specialist", ""} {
			t.Run("initial="+initialRoute, func(t *testing.T) {
				t.Parallel()

				for range 64 {
					rt, agents := newRuntime(t)
					sess := session.New()
					sess.SetRouted()
					if initialRoute != "" {
						rt.agents.setRouteAgent(sess, initialRoute)
					}
					_, gen0 := sess.RouteAgentState()

					start := make(chan struct{})
					var wg sync.WaitGroup
					var observedAgent string
					var observedGen uint64
					var switchErr error

					wg.Add(2)
					go func() {
						defer wg.Done()
						<-start
						rt.switchSessionAgent(t.Context(), sess, agents["analyst"], EventSinkFunc(func(Event) {}))
					}()
					go func() {
						defer wg.Done()
						<-start
						observedAgent, observedGen, switchErr = rt.SetCurrentAgentForSession(t.Context(), sess, "reviewer")
					}()

					close(start)
					wg.Wait()

					require.NoError(t, switchErr)
					finalAgent, finalGen := sess.RouteAgentState()
					require.Equal(t, "analyst", finalAgent)
					require.Equal(t, gen0+1, finalGen)

					switch observedGen {
					case gen0:
						// Manual switch linearized BEFORE handoff: handoff must supersede it.
						assert.Equal(t, initialRoute, observedAgent)
					case finalGen:
						// Handoff linearized BEFORE manual switch: manual target must be preserved.
						assert.Equal(t, "analyst", observedAgent)
					default:
						t.Fatalf("unexpected observedGen=%d (gen0=%d, finalGen=%d)", observedGen, gen0, finalGen)
					}
				}
			})
		}
	})
}
