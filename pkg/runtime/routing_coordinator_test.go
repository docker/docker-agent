package runtime

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/hooks"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/team"
	"github.com/docker/docker-agent/pkg/tools"
)

func TestRoutingCoordinator_ResolveTransition(t *testing.T) {
	t.Parallel()

	worker := agent.New("worker", "worker")
	router := agent.New("router", "router",
		agent.WithRouting(agent.Routing{AllowedAgents: []string{"worker", "ghost"}}),
	)
	tm := team.New(team.WithAgents(router, worker))
	coord := routingCoordinator{team: tm}

	t.Run("nil result", func(t *testing.T) {
		next, stop := coord.resolveTransition(router, nil, &routeState{})
		assert.Nil(t, next)
		assert.Nil(t, stop)
	})

	t.Run("hook blocked", func(t *testing.T) {
		next, stop := coord.resolveTransition(router, &hooks.Result{Allowed: false, Message: "denied"}, &routeState{})
		assert.Nil(t, next)
		require.NotNil(t, stop)
		assert.True(t, stop.hookBlocked)
		assert.Equal(t, "denied", stop.message)
	})

	t.Run("nil transition", func(t *testing.T) {
		next, stop := coord.resolveTransition(router, &hooks.Result{Allowed: true}, &routeState{})
		assert.Nil(t, next)
		assert.Nil(t, stop)
	})

	t.Run("disallowed target", func(t *testing.T) {
		res := &hooks.Result{Allowed: true, Transition: &hooks.Transition{Agent: "other"}}
		next, stop := coord.resolveTransition(router, res, &routeState{})
		assert.Nil(t, next)
		require.NotNil(t, stop)
		assert.False(t, stop.hookBlocked)
		assert.Contains(t, stop.message, "not allowed to route")
	})

	t.Run("missing team agent", func(t *testing.T) {
		res := &hooks.Result{Allowed: true, Transition: &hooks.Transition{Agent: "ghost"}}
		next, stop := coord.resolveTransition(router, res, &routeState{})
		assert.Nil(t, next)
		require.NotNil(t, stop)
		assert.False(t, stop.hookBlocked)
		assert.Contains(t, stop.message, "ghost")
	})

	t.Run("transition limit exceeded", func(t *testing.T) {
		res := &hooks.Result{Allowed: true, Transition: &hooks.Transition{Agent: "worker"}}
		state := &routeState{Transitions: maxRouteTransitions}
		next, stop := coord.resolveTransition(router, res, state)
		assert.Nil(t, next)
		require.NotNil(t, stop)
		assert.False(t, stop.hookBlocked)
		assert.Contains(t, stop.message, "exceeded the limit")
	})

	t.Run("allowed transition", func(t *testing.T) {
		res := &hooks.Result{Allowed: true, Transition: &hooks.Transition{Agent: "worker"}}
		state := &routeState{}
		next, stop := coord.resolveTransition(router, res, state)
		assert.Nil(t, stop)
		require.NotNil(t, next)
		assert.Equal(t, "worker", next.Name())
		assert.Equal(t, 1, state.Transitions)
	})
}

func TestRoutingCoordinator_StopPrecedence(t *testing.T) {
	t.Parallel()

	a := agent.New("router", "router")
	sess := session.New()

	t.Run("context canceled wins over budget and hookBlocked", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		budgetCalled := false
		shutdownCalled := false
		coord := routingCoordinator{
			enforceBudget: func(context.Context, *session.Session, *agent.Agent, EventSink) iterationDecision {
				budgetCalled = true
				return iterationStop
			},
			emitHookDrivenShutdown: func(context.Context, *agent.Agent, *session.Session, string, EventSink) {
				shutdownCalled = true
			},
		}

		reason := coord.stop(ctx, sess, a, &routeStop{message: "blocked", hookBlocked: true}, nil)
		assert.Equal(t, turnEndReasonCanceled, reason)
		assert.False(t, budgetCalled)
		assert.False(t, shutdownCalled)
	})

	t.Run("budget exceeded wins over hookBlocked", func(t *testing.T) {
		shutdownCalled := false
		coord := routingCoordinator{
			enforceBudget: func(context.Context, *session.Session, *agent.Agent, EventSink) iterationDecision {
				return iterationStop
			},
			emitHookDrivenShutdown: func(context.Context, *agent.Agent, *session.Session, string, EventSink) {
				shutdownCalled = true
			},
		}

		reason := coord.stop(t.Context(), sess, a, &routeStop{message: "blocked", hookBlocked: true}, nil)
		assert.Equal(t, turnEndReasonBudgetExceeded, reason)
		assert.False(t, shutdownCalled)
	})

	t.Run("hookBlocked emits shutdown", func(t *testing.T) {
		var shutdownReason string
		errorCalled := false
		coord := routingCoordinator{
			enforceBudget: func(context.Context, *session.Session, *agent.Agent, EventSink) iterationDecision {
				return iterationContinue
			},
			emitHookDrivenShutdown: func(_ context.Context, _ *agent.Agent, _ *session.Session, reason string, _ EventSink) {
				shutdownReason = reason
			},
			emitError: func(context.Context, *session.Session, string, string, EventSink) {
				errorCalled = true
			},
		}

		reason := coord.stop(t.Context(), sess, a, &routeStop{message: "policy denied", hookBlocked: true}, nil)
		assert.Equal(t, turnEndReasonHookBlocked, reason)
		assert.Equal(t, "policy denied", shutdownReason)
		assert.False(t, errorCalled)
	})

	t.Run("runtime routing failure emits error", func(t *testing.T) {
		var gotCode, gotMsg string
		coord := routingCoordinator{
			emitError: func(_ context.Context, _ *session.Session, code, msg string, _ EventSink) {
				gotCode, gotMsg = code, msg
			},
		}

		reason := coord.stop(t.Context(), sess, a, &routeStop{message: "unknown target"}, nil)
		assert.Equal(t, turnEndReasonError, reason)
		assert.Equal(t, ErrorCodeRoutingFailed, gotCode)
		assert.Equal(t, "unknown target", gotMsg)
	})
}

func TestRoutingCoordinator_DefaultAgent(t *testing.T) {
	t.Parallel()

	router := agent.New("router", "router",
		agent.WithRouting(agent.Routing{DefaultAgent: "fallback"}),
	)
	tm := team.New(team.WithAgents(router))
	coord := routingCoordinator{team: tm}

	assert.Equal(t, "fallback", coord.defaultAgent("router"))
	assert.Empty(t, coord.defaultAgent("missing"))
	assert.Empty(t, (&routingCoordinator{}).defaultAgent("router"))
}

func TestRoutingCoordinator_Unsupported(t *testing.T) {
	t.Parallel()

	exec := hooks.NewExecutor(&hooks.Config{
		BeforeAgentRun: []hooks.Hook{{Type: hooks.HookTypeCommand, Command: "true"}},
	}, "", nil)

	withHooks := agent.New("routed", "routed")
	plain := agent.New("plain", "plain")
	coord := routingCoordinator{
		hooks: &hookRunner{execByAgent: map[string]*hooks.Executor{"routed": exec}},
	}

	assert.Nil(t, coord.unsupported(&routeState{}, withHooks))
	assert.Nil(t, coord.unsupported(nil, plain))
	stop := coord.unsupported(nil, withHooks)
	require.NotNil(t, stop)
	assert.Contains(t, stop.message, `"routed"`)
}

func TestRoutingCoordinator_SaveAndStartRoundTrip(t *testing.T) {
	t.Parallel()

	var persistCount int
	coord := routingCoordinator{
		updateSession: func(context.Context, *session.Session) error {
			persistCount++
			return nil
		},
	}

	sess := session.New()
	sess.ClientTools = []tools.Tool{{Name: "client_tool"}}
	sess.SetRouted()
	sess.SetRouteAgent("specialist")

	saved := &routeState{InvocationID: "inv-1", Step: 2, Activated: "specialist"}
	coord.save(t.Context(), sess, saved)
	assert.Equal(t, 1, persistCount)

	// Saving the unchanged state again is a no-op.
	coord.save(t.Context(), sess, saved)
	assert.Equal(t, 1, persistCount)

	// Continuing the turn restores the saved activation and route agent.
	sess.ContinuesTurn = true
	sess.SetRouteAgent("")
	restored := coord.start(t.Context(), sess)
	require.NotNil(t, restored)
	assert.Equal(t, "inv-1", restored.InvocationID)
	assert.Equal(t, 2, restored.Step)
	assert.Equal(t, "specialist", sess.RouteAgent())

	// Unreadable attribute is dropped and falls back to begin.
	sess.SetAttribute(routeAttribute, "{not-json")
	fallback := coord.start(t.Context(), sess)
	require.NotNil(t, fallback)
	assert.NotEqual(t, "inv-1", fallback.InvocationID)
	_, stillPresent := sess.AttributesSnapshot()[routeAttribute]
	assert.False(t, stillPresent)
	assert.Equal(t, 2, persistCount)
}
