package runtime

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/hooks"
	"github.com/docker/docker-agent/pkg/modelsdev"
	"github.com/docker/docker-agent/pkg/runtime/toolexec"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/team"
	"github.com/docker/docker-agent/pkg/tools"
	agenttool "github.com/docker/docker-agent/pkg/tools/builtin/agent"
	"github.com/docker/docker-agent/pkg/tools/builtin/structuredoutput"
	"github.com/docker/docker-agent/pkg/tools/builtin/transfertask"
)

func collectStreamEvents(ch <-chan Event) []Event {
	var out []Event
	for ev := range ch {
		out = append(out, ev)
	}
	return out
}

func budgetStatusByName(ev *BudgetUsageEvent, name string) (BudgetStatus, bool) {
	for _, b := range ev.Budgets {
		if b.Name == name {
			return b, true
		}
	}
	return BudgetStatus{}, false
}

func firstBudgetUsage(events []Event) *BudgetUsageEvent {
	for _, ev := range events {
		if u, ok := ev.(*BudgetUsageEvent); ok {
			return u
		}
	}
	return nil
}

func lastBudgetUsage(events []Event) *BudgetUsageEvent {
	var last *BudgetUsageEvent
	for _, ev := range events {
		if u, ok := ev.(*BudgetUsageEvent); ok {
			last = u
		}
	}
	return last
}

func findBudgetExceeded(events []Event) *BudgetExceededEvent {
	for _, ev := range events {
		if ex, ok := ev.(*BudgetExceededEvent); ok {
			return ex
		}
	}
	return nil
}

type noopToolSet struct {
	name string
}

func (s *noopToolSet) Tools(context.Context) ([]tools.Tool, error) {
	return []tools.Tool{{
		Name:        s.name,
		Description: "test tool",
		Handler: func(context.Context, tools.ToolCall, tools.Runtime) (*tools.ToolCallResult, error) {
			return tools.ResultSuccess("ok"), nil
		},
	}}, nil
}

// runPingToolCallStream returns a model response that invokes the "ping" tool once with the given usage.
func runPingToolCallStream(callID string, inputTokens, outputTokens int64) chat.MessageStream {
	return newStreamBuilder().
		AddToolCallName(callID, "ping").
		AddToolCallArguments(callID, `{}`).
		AddToolCallStopWithUsage(inputTokens, outputTokens).
		Build()
}

func TestDurableBudgetRestoresCostTokensAndTimeAcrossRestart(t *testing.T) {
	t.Parallel()

	// Pricing: $1000 / 1M input tokens = $0.001 per token; $1000 / 1M output = $0.001 per token.
	// So 50 input + 10 output = 60 tokens = $0.06.
	pricedStore := mockModelStoreWithCost{cost: modelsdev.Cost{Input: 1000, Output: 1000}}

	tests := []struct {
		name      string
		budget    latest.BudgetConfig
		wantLimit string
	}{
		{
			name:      "max_cost",
			budget:    latest.BudgetConfig{MaxCost: 0.10},
			wantLimit: "budget.max_cost",
		},
		{
			name:      "max_tokens",
			budget:    latest.BudgetConfig{MaxTokens: 100},
			wantLimit: "budget.max_tokens",
		},
		{
			name:      "max_time",
			budget:    latest.BudgetConfig{MaxTime: latest.Duration{Duration: 50 * time.Second}},
			wantLimit: "budget.max_time",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			store := durableStore(t)
			clock := newFakeClock(time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC))

			runCtx, cancelRun := context.WithCancelCause(t.Context())
			defer cancelRun(nil)

			var turn1Calls int
			model1 := &transcriptProvider{
				answer: func(ctx context.Context) chat.MessageStream {
					turn1Calls++
					if turn1Calls == 1 {
						clock.Advance(30 * time.Second)
						return runPingToolCallStream("call-1", 50, 10)
					}
					// Suspend right as the second model step begins, after turn 1's
					// tool result and budget spend have been checkpointed.
					cancelRun(ErrSuspended)
					return &cutOffStream{cancelled: ctx.Done()}
				},
			}
			rt1, err := NewDurableRuntime(t.Context(),
				team.New(team.WithAgents(rootAgent(model1, agent.WithToolSets(&noopToolSet{name: "ping"})))),
				WithSessionStore(store),
				WithSessionCompaction(false),
				WithModelStore(pricedStore),
				WithClock(clock.Now),
				WithBudget(&tc.budget),
			)
			require.NoError(t, err)

			sess := session.New(session.WithUserMessage("go"), session.WithToolsApproved(true))
			_ = collectStreamEvents(rt1.RunStream(runCtx, sess))

			// Simulate 1 hour of downtime between processes; must not count as active time.
			clock.Advance(time.Hour)

			// Rebuilt runtime in a "new process".
			var turn2Calls int
			model2 := &transcriptProvider{
				answer: func(context.Context) chat.MessageStream {
					turn2Calls++
					clock.Advance(30 * time.Second)
					// Spend 50+10=60 more tokens ($0.06, 30s) -> totals 120 tokens, $0.12, 60s.
					// Calling another tool forces a next-turn budget check.
					return runPingToolCallStream("call-2", 50, 10)
				},
			}
			rt2, err := NewDurableRuntime(t.Context(),
				team.New(team.WithAgents(rootAgent(model2, agent.WithToolSets(&noopToolSet{name: "ping"})))),
				WithSessionStore(store),
				WithSessionCompaction(false),
				WithModelStore(pricedStore),
				WithClock(clock.Now),
				WithBudget(&tc.budget),
			)
			require.NoError(t, err)

			_, ch, err := rt2.ContinueStream(t.Context(), sess.ID, session.WithToolsApproved(true))
			require.NoError(t, err)
			events := collectStreamEvents(ch)

			// Initial budget event on resume must reflect exact turn 1 spend and exclude 1h downtime.
			initial := firstBudgetUsage(events)
			require.NotNil(t, initial)
			initialRun, ok := budgetStatusByName(initial, runBudgetName)
			require.True(t, ok)
			assert.InDelta(t, 0.06, initialRun.Cost, 1e-9)
			assert.Equal(t, int64(60), initialRun.Tokens)
			assert.InDelta(t, 30, initialRun.ElapsedSeconds, 0.001, "downtime must not count as active time")
			require.Len(t, initialRun.PerAgent, 1)
			assert.Equal(t, "root", initialRun.PerAgent[0].AgentName)
			assert.Equal(t, int64(60), initialRun.PerAgent[0].Tokens)
			assert.InDelta(t, 0.06, initialRun.PerAgent[0].Cost, 1e-9)

			// Turn 2 crosses the cap, so no third model request is made.
			assert.Equal(t, 1, turn2Calls)
			exceeded := findBudgetExceeded(events)
			require.NotNil(t, exceeded)
			assert.Equal(t, tc.wantLimit, exceeded.ConfigPath)

			finalUsage := lastBudgetUsage(events)
			require.NotNil(t, finalUsage)
			finalRun, ok := budgetStatusByName(finalUsage, runBudgetName)
			require.True(t, ok)
			assert.InDelta(t, 0.12, finalRun.Cost, 1e-9)
			assert.Equal(t, int64(120), finalRun.Tokens)
			assert.InDelta(t, 60, finalRun.ElapsedSeconds, 0.001)
		})
	}
}

func TestDurableBudgetRestoresUnpricedFlagAcrossRestart(t *testing.T) {
	t.Parallel()

	store := durableStore(t)
	runCtx, cancelRun := context.WithCancelCause(t.Context())
	defer cancelRun(nil)

	var calls int
	model1 := &transcriptProvider{
		answer: func(ctx context.Context) chat.MessageStream {
			calls++
			if calls == 1 {
				return runPingToolCallStream("call-1", 20, 10)
			}
			cancelRun(ErrSuspended)
			return &cutOffStream{cancelled: ctx.Done()}
		},
	}
	// mockModelStore{} returns no pricing -> unpriced spend.
	rt1, err := NewDurableRuntime(t.Context(),
		team.New(team.WithAgents(rootAgent(model1, agent.WithToolSets(&noopToolSet{name: "ping"})))),
		WithSessionStore(store),
		WithSessionCompaction(false),
		WithModelStore(mockModelStore{}),
		WithBudget(&latest.BudgetConfig{MaxCost: 1.00}),
	)
	require.NoError(t, err)

	sess := session.New(session.WithUserMessage("go"), session.WithToolsApproved(true))
	_ = collectStreamEvents(rt1.RunStream(runCtx, sess))

	model2 := &transcriptProvider{
		answer: func(context.Context) chat.MessageStream {
			return newStreamBuilder().AddContent("done").AddStopWithUsage(10, 5).Build()
		},
	}
	// Even if rebuilt runtime has pricing, unpriced from turn 1 must persist.
	rt2, err := NewDurableRuntime(t.Context(),
		team.New(team.WithAgents(rootAgent(model2, agent.WithToolSets(&noopToolSet{name: "ping"})))),
		WithSessionStore(store),
		WithSessionCompaction(false),
		WithModelStore(mockModelStoreWithCost{cost: modelsdev.Cost{Input: 1000, Output: 1000}}),
		WithBudget(&latest.BudgetConfig{MaxCost: 1.00}),
	)
	require.NoError(t, err)

	_, ch, err := rt2.ContinueStream(t.Context(), sess.ID, session.WithToolsApproved(true))
	require.NoError(t, err)
	events := collectStreamEvents(ch)

	initial := firstBudgetUsage(events)
	require.NotNil(t, initial)
	initialRun, ok := budgetStatusByName(initial, runBudgetName)
	require.True(t, ok)
	assert.True(t, initialRun.Unpriced, "unpriced flag must survive restart")
	assert.Equal(t, int64(30), initialRun.Tokens)

	finalUsage := lastBudgetUsage(events)
	require.NotNil(t, finalUsage)
	finalRun, ok := budgetStatusByName(finalUsage, runBudgetName)
	require.True(t, ok)
	assert.True(t, finalRun.Unpriced)
	assert.Equal(t, int64(45), finalRun.Tokens)
}

func TestDurableBudgetNamedBudgetRemovedAndRaisedLimit(t *testing.T) {
	t.Parallel()

	seedRun := func(t *testing.T) (session.Store, string) {
		t.Helper()
		store := durableStore(t)
		runCtx, cancelRun := context.WithCancelCause(t.Context())
		defer cancelRun(nil)

		var calls int
		model := &transcriptProvider{
			answer: func(ctx context.Context) chat.MessageStream {
				calls++
				if calls == 1 {
					return runPingToolCallStream("call-1", 40, 20)
				}
				cancelRun(ErrSuspended)
				return &cutOffStream{cancelled: ctx.Done()}
			},
		}
		rt, err := NewDurableRuntime(t.Context(),
			team.New(team.WithAgents(rootAgent(model, agent.WithToolSets(&noopToolSet{name: "ping"})))),
			WithSessionStore(store),
			WithSessionCompaction(false),
			WithModelStore(mockModelStore{}),
			WithBudget(&latest.BudgetConfig{MaxTokens: 500}),
			WithNamedBudgets(
				map[string]latest.BudgetConfig{"work": {MaxTokens: 100}},
				map[string][]string{"root": {"work"}},
			),
		)
		require.NoError(t, err)

		sess := session.New(session.WithUserMessage("go"), session.WithToolsApproved(true))
		_ = collectStreamEvents(rt.RunStream(runCtx, sess))
		return store, sess.ID
	}

	t.Run("named budget exceeded across restart", func(t *testing.T) {
		t.Parallel()
		store, sessID := seedRun(t)

		model := &transcriptProvider{}
		rt, err := NewDurableRuntime(t.Context(),
			team.New(team.WithAgents(rootAgent(model, agent.WithToolSets(&noopToolSet{name: "ping"})))),
			WithSessionStore(store),
			WithSessionCompaction(false),
			WithModelStore(mockModelStore{}),
			WithBudget(&latest.BudgetConfig{MaxTokens: 500}),
			WithNamedBudgets(
				map[string]latest.BudgetConfig{"work": {MaxTokens: 60}},
				map[string][]string{"root": {"work"}},
			),
		)
		require.NoError(t, err)

		_, ch, err := rt.ContinueStream(t.Context(), sessID, session.WithToolsApproved(true))
		require.NoError(t, err)
		events := collectStreamEvents(ch)

		assert.Empty(t, model.received(), "already at named budget cap; must not call model")
		exceeded := findBudgetExceeded(events)
		require.NotNil(t, exceeded)
		assert.Equal(t, "budgets.work.max_tokens", exceeded.ConfigPath)
	})

	t.Run("removed budget is ignored", func(t *testing.T) {
		t.Parallel()
		store, sessID := seedRun(t)

		model := &transcriptProvider{
			answer: func(context.Context) chat.MessageStream {
				return newStreamBuilder().AddContent("finished").AddStopWithUsage(10, 10).Build()
			},
		}
		// Rebuild without named budget "work".
		rt, err := NewDurableRuntime(t.Context(),
			team.New(team.WithAgents(rootAgent(model, agent.WithToolSets(&noopToolSet{name: "ping"})))),
			WithSessionStore(store),
			WithSessionCompaction(false),
			WithModelStore(mockModelStore{}),
			WithBudget(&latest.BudgetConfig{MaxTokens: 500}),
		)
		require.NoError(t, err)

		_, ch, err := rt.ContinueStream(t.Context(), sessID, session.WithToolsApproved(true))
		require.NoError(t, err)
		events := collectStreamEvents(ch)

		assert.Nil(t, findBudgetExceeded(events))
		assert.Len(t, model.received(), 1)
		finalUsage := lastBudgetUsage(events)
		require.NotNil(t, finalUsage)
		_, hasWork := budgetStatusByName(finalUsage, "work")
		assert.False(t, hasWork, "removed budget must not reappear")
		runStatus, ok := budgetStatusByName(finalUsage, runBudgetName)
		require.True(t, ok)
		assert.Equal(t, int64(80), runStatus.Tokens)
	})

	t.Run("raised limit lets run continue", func(t *testing.T) {
		t.Parallel()
		store, sessID := seedRun(t)

		model := &transcriptProvider{
			answer: func(context.Context) chat.MessageStream {
				// Spend 50 more -> total 110, exceeding the original 100 cap but within the raised 200 cap.
				return newStreamBuilder().AddContent("finished").AddStopWithUsage(30, 20).Build()
			},
		}
		// Raise "work" cap from 100 to 200.
		rt, err := NewDurableRuntime(t.Context(),
			team.New(team.WithAgents(rootAgent(model, agent.WithToolSets(&noopToolSet{name: "ping"})))),
			WithSessionStore(store),
			WithSessionCompaction(false),
			WithModelStore(mockModelStore{}),
			WithBudget(&latest.BudgetConfig{MaxTokens: 500}),
			WithNamedBudgets(
				map[string]latest.BudgetConfig{"work": {MaxTokens: 200}},
				map[string][]string{"root": {"work"}},
			),
		)
		require.NoError(t, err)

		_, ch, err := rt.ContinueStream(t.Context(), sessID, session.WithToolsApproved(true))
		require.NoError(t, err)
		events := collectStreamEvents(ch)

		assert.Nil(t, findBudgetExceeded(events))
		assert.Len(t, model.received(), 1)
		finalUsage := lastBudgetUsage(events)
		require.NotNil(t, finalUsage)
		workStatus, ok := budgetStatusByName(finalUsage, "work")
		require.True(t, ok)
		assert.Equal(t, int64(110), workStatus.Tokens)
		assert.Equal(t, int64(200), workStatus.MaxTokens)
	})
}

func TestDurableBudgetSubAgentSpendSurvivesRestart(t *testing.T) {
	t.Parallel()

	store := durableStore(t)
	clock := newFakeClock(time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC))
	pricedStore := mockModelStoreWithCost{cost: modelsdev.Cost{Input: 1000, Output: 1000}}

	runCtx, cancelRun := context.WithCancelCause(t.Context())
	defer cancelRun(nil)

	var rootCalls int
	rootModel1 := &transcriptProvider{
		answer: func(ctx context.Context) chat.MessageStream {
			rootCalls++
			if rootCalls == 1 {
				clock.Advance(10 * time.Second)
				return newStreamBuilder().
					AddToolCallName("call-delegate", transfertask.ToolNameTransferTask).
					AddToolCallArguments("call-delegate", `{"agent":"worker","task":"compute"}`).
					AddToolCallStopWithUsage(20, 10).
					Build()
			}
			// Suspend on root's next model call after worker has finished and been checkpointed.
			cancelRun(ErrSuspended)
			return &cutOffStream{cancelled: ctx.Done()}
		},
	}
	workerModel1 := &transcriptProvider{
		answer: func(context.Context) chat.MessageStream {
			clock.Advance(25 * time.Second)
			return newStreamBuilder().AddContent("worker result").AddStopWithUsage(50, 20).Build()
		},
	}

	worker1 := agent.New("worker", "Worker", agent.WithModel(workerModel1))
	root1 := rootAgent(rootModel1, agent.WithToolSets(transfertask.New()), agent.WithSubAgents(worker1))
	rt1, err := NewDurableRuntime(t.Context(),
		team.New(team.WithAgents(root1, worker1)),
		WithSessionStore(store),
		WithSessionCompaction(false),
		WithModelStore(pricedStore),
		WithClock(clock.Now),
		WithBudget(&latest.BudgetConfig{MaxTokens: 150}),
	)
	require.NoError(t, err)

	sess := session.New(session.WithUserMessage("delegate"), session.WithToolsApproved(true))
	_ = collectStreamEvents(rt1.RunStream(runCtx, sess))

	// Root spent 30 tokens ($0.03, 10s), worker spent 70 tokens ($0.07, 25s) -> total 100 tokens.
	clock.Advance(15 * time.Minute)

	rootModel2 := &transcriptProvider{}
	workerModel2 := &transcriptProvider{}
	worker2 := agent.New("worker", "Worker", agent.WithModel(workerModel2))
	root2 := rootAgent(rootModel2, agent.WithToolSets(transfertask.New()), agent.WithSubAgents(worker2))
	rt2, err := NewDurableRuntime(t.Context(),
		team.New(team.WithAgents(root2, worker2)),
		WithSessionStore(store),
		WithSessionCompaction(false),
		WithModelStore(pricedStore),
		WithClock(clock.Now),
		WithBudget(&latest.BudgetConfig{MaxTokens: 100}),
	)
	require.NoError(t, err)

	_, ch, err := rt2.ContinueStream(t.Context(), sess.ID, session.WithToolsApproved(true))
	require.NoError(t, err)
	events := collectStreamEvents(ch)

	// Already at 100/100 tokens including sub-agent spend -> must stop without calling model.
	assert.Empty(t, rootModel2.received())
	assert.Empty(t, workerModel2.received())
	exceeded := findBudgetExceeded(events)
	require.NotNil(t, exceeded)
	assert.Equal(t, "budget.max_tokens", exceeded.ConfigPath)

	initial := firstBudgetUsage(events)
	require.NotNil(t, initial)
	runStatus, ok := budgetStatusByName(initial, runBudgetName)
	require.True(t, ok)
	assert.Equal(t, int64(100), runStatus.Tokens)
	assert.InDelta(t, 0.10, runStatus.Cost, 1e-9)
	assert.InDelta(t, 35, runStatus.ElapsedSeconds, 0.001)

	perAgent := map[string]AgentBudgetUsage{}
	for _, a := range runStatus.PerAgent {
		perAgent[a.AgentName] = a
	}
	require.Contains(t, perAgent, "root")
	require.Contains(t, perAgent, "worker")
	assert.Equal(t, int64(30), perAgent["root"].Tokens)
	assert.Equal(t, int64(70), perAgent["worker"].Tokens)
	assert.InDelta(t, 0.07, perAgent["worker"].Cost, 1e-9)
}

func TestDurableBudgetSuspendContinueSameRuntimeNoDoubleCount(t *testing.T) {
	t.Parallel()

	store := durableStore(t)
	runCtx, cancelRun := context.WithCancelCause(t.Context())
	defer cancelRun(nil)

	var calls int
	model := &transcriptProvider{
		answer: func(ctx context.Context) chat.MessageStream {
			calls++
			switch calls {
			case 1:
				// Spend 60 of 100 tokens.
				return runPingToolCallStream("call-1", 40, 20)
			case 2:
				// Suspend before second model call.
				cancelRun(ErrSuspended)
				return &cutOffStream{cancelled: ctx.Done()}
			default:
				// Continued run spends 30 more -> total 90, still under 100.
				return newStreamBuilder().AddContent("done").AddStopWithUsage(20, 10).Build()
			}
		},
	}

	rt, err := NewDurableRuntime(t.Context(),
		team.New(team.WithAgents(rootAgent(model, agent.WithToolSets(&noopToolSet{name: "ping"})))),
		WithSessionStore(store),
		WithSessionCompaction(false),
		WithModelStore(mockModelStore{}),
		WithBudget(&latest.BudgetConfig{MaxTokens: 100}),
	)
	require.NoError(t, err)

	sess := session.New(session.WithUserMessage("go"), session.WithToolsApproved(true))
	_ = collectStreamEvents(rt.RunStream(runCtx, sess))

	// Continue on the exact same runtime instance.
	_, ch, err := rt.ContinueStream(t.Context(), sess.ID, session.WithToolsApproved(true))
	require.NoError(t, err)
	events := collectStreamEvents(ch)

	assert.Nil(t, findBudgetExceeded(events), "continuing on the same runtime must not double-count prior spend")
	initial := firstBudgetUsage(events)
	require.NotNil(t, initial)
	initialRun, ok := budgetStatusByName(initial, runBudgetName)
	require.True(t, ok)
	assert.Equal(t, int64(60), initialRun.Tokens)

	finalUsage := lastBudgetUsage(events)
	require.NotNil(t, finalUsage)
	finalRun, ok := budgetStatusByName(finalUsage, runBudgetName)
	require.True(t, ok)
	assert.Equal(t, int64(90), finalRun.Tokens)
}

func TestDurableBudgetTwoRunsContinuedOnOneRuntime(t *testing.T) {
	t.Parallel()

	store := durableStore(t)
	sessA := leftAt(t, store, checkpoint{
		Phase: phaseModel,
		Budget: map[string]budgetSpendState{
			runBudgetName: {
				Tokens: 60,
				PerAgent: map[string]agentSpendState{
					"root": {Tokens: 60},
				},
			},
		},
	})
	sessB := leftAt(t, store, checkpoint{
		Phase: phaseModel,
		Budget: map[string]budgetSpendState{
			runBudgetName: {
				Tokens: 60,
				PerAgent: map[string]agentSpendState{
					"root": {Tokens: 60},
				},
			},
		},
	})

	// Each continued run does one tool call (20 tokens) -> checkpoint save -> final answer (10 tokens) = 90 total.
	var mu sync.Mutex
	callsByCall := 0
	model := &transcriptProvider{
		answer: func(context.Context) chat.MessageStream {
			mu.Lock()
			callsByCall++
			n := callsByCall
			mu.Unlock()
			if n%2 == 1 {
				return runPingToolCallStream("call-1", 15, 5)
			}
			return newStreamBuilder().AddContent("done").AddStopWithUsage(5, 5).Build()
		},
	}

	rt, err := NewDurableRuntime(t.Context(),
		team.New(team.WithAgents(rootAgent(model, agent.WithToolSets(&noopToolSet{name: "ping"})))),
		WithSessionStore(store),
		WithSessionCompaction(false),
		WithModelStore(mockModelStore{}),
		WithBudget(&latest.BudgetConfig{MaxTokens: 100}),
	)
	require.NoError(t, err)

	for _, id := range []string{sessA, sessB} {
		_, ch, err := rt.ContinueStream(t.Context(), id, session.WithToolsApproved(true))
		require.NoError(t, err)
		events := collectStreamEvents(ch)

		assert.Nil(t, findBudgetExceeded(events), "run %s must stay within its own 100-token cap", id)
		initial := firstBudgetUsage(events)
		require.NotNil(t, initial)
		initialRun, ok := budgetStatusByName(initial, runBudgetName)
		require.True(t, ok)
		assert.Equal(t, int64(60), initialRun.Tokens, "run %s must start at its own checkpointed spend", id)

		finalUsage := lastBudgetUsage(events)
		require.NotNil(t, finalUsage)
		finalRun, ok := budgetStatusByName(finalUsage, runBudgetName)
		require.True(t, ok)
		assert.Equal(t, int64(90), finalRun.Tokens, "run %s must not inherit the other run's spend", id)
	}
}

func TestDurableBudgetOldCheckpointWithoutBudgetField(t *testing.T) {
	t.Parallel()

	store := durableStore(t)
	ctx := t.Context()
	sess := session.New(session.WithUserMessage("hello"))
	runs := store.(session.RunStore)
	// Version 1 checkpoint JSON with no "budget" field at all.
	raw := []byte(`{"version":1,"phase":"model","agent":{"current":"root"},"session":{},"state":{"loop":{}}}`)
	require.NoError(t, runs.BeginRun(ctx, sess, nil, raw))

	model := &transcriptProvider{
		answer: func(context.Context) chat.MessageStream {
			return newStreamBuilder().AddContent("hi").AddStopWithUsage(15, 5).Build()
		},
	}
	rt, err := NewDurableRuntime(ctx,
		team.New(team.WithAgents(rootAgent(model))),
		WithSessionStore(store),
		WithSessionCompaction(false),
		WithModelStore(mockModelStore{}),
		WithBudget(&latest.BudgetConfig{MaxTokens: 100}),
	)
	require.NoError(t, err)

	_, ch, err := rt.ContinueStream(ctx, sess.ID)
	require.NoError(t, err)
	events := collectStreamEvents(ch)

	assert.Nil(t, findBudgetExceeded(events))
	assert.Len(t, model.received(), 1)
	initial := firstBudgetUsage(events)
	require.NotNil(t, initial)
	initialRun, ok := budgetStatusByName(initial, runBudgetName)
	require.True(t, ok)
	assert.Zero(t, initialRun.Tokens)
	assert.Zero(t, initialRun.Cost)
	assert.Zero(t, initialRun.ElapsedSeconds)

	finalUsage := lastBudgetUsage(events)
	require.NotNil(t, finalUsage)
	finalRun, ok := budgetStatusByName(finalUsage, runBudgetName)
	require.True(t, ok)
	assert.Equal(t, int64(20), finalRun.Tokens)
}

func TestDurableBudgetAlreadyOverCapMakesNoModelRequest(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		budget    latest.BudgetConfig
		spend     budgetSpendState
		wantLimit string
	}{
		{
			name:      "cost",
			budget:    latest.BudgetConfig{MaxCost: 0.05},
			spend:     budgetSpendState{Cost: 0.05},
			wantLimit: "budget.max_cost",
		},
		{
			name:      "tokens",
			budget:    latest.BudgetConfig{MaxTokens: 100},
			spend:     budgetSpendState{Tokens: 120},
			wantLimit: "budget.max_tokens",
		},
		{
			name:      "time",
			budget:    latest.BudgetConfig{MaxTime: latest.Duration{Duration: time.Minute}},
			spend:     budgetSpendState{Active: time.Minute},
			wantLimit: "budget.max_time",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			store := durableStore(t)
			sessID := leftAt(t, store, checkpoint{
				Phase: phaseModel,
				Budget: map[string]budgetSpendState{
					runBudgetName: tc.spend,
				},
			})

			model := &transcriptProvider{}
			rt, err := NewDurableRuntime(t.Context(),
				team.New(team.WithAgents(rootAgent(model))),
				WithSessionStore(store),
				WithSessionCompaction(false),
				WithModelStore(mockModelStore{}),
				WithBudget(&tc.budget),
			)
			require.NoError(t, err)

			sess, ch, err := rt.ContinueStream(t.Context(), sessID)
			require.NoError(t, err)
			events := collectStreamEvents(ch)

			assert.Empty(t, model.received(), "run already over cap must not call the model")
			exceeded := findBudgetExceeded(events)
			require.NotNil(t, exceeded)
			assert.Equal(t, tc.wantLimit, exceeded.ConfigPath)
			require.NotNil(t, exceeded.StopMessage)

			msgs := sess.GetAllMessages()
			require.NotEmpty(t, msgs)
			last := msgs[len(msgs)-1]
			assert.Equal(t, chat.MessageRoleAssistant, last.Message.Role)
			assert.Equal(t, exceeded.Message, last.Message.Content)

			// Run record must be settled and dropped.
			_, err = store.(session.RunStore).ResumeRun(t.Context(), sessID, nil)
			assert.ErrorIs(t, err, session.ErrNotFound, "expected settled run to be dropped")
		})
	}
}

func TestBudgetSpendStateRoundTripJSON(t *testing.T) {
	t.Parallel()

	raw, err := json.Marshal(checkpoint{
		Version: checkpointVersion,
		Phase:   phaseModel,
		Budget: map[string]budgetSpendState{
			runBudgetName: {
				Cost:     0.25,
				Tokens:   1500,
				Active:   42 * time.Second,
				Unpriced: true,
				PerAgent: map[string]agentSpendState{
					"root":   {Cost: 0.10, Tokens: 500, Active: 12 * time.Second},
					"worker": {Cost: 0.15, Tokens: 1000, Active: 30 * time.Second},
				},
			},
		},
	})
	require.NoError(t, err)

	cp, err := readCheckpoint(session.Run{Checkpoint: raw})
	require.NoError(t, err)
	require.Contains(t, cp.Budget, runBudgetName)

	set := newBudgetSet(&latest.BudgetConfig{MaxCost: 1.00, MaxTokens: 5000, MaxTime: latest.Duration{Duration: time.Hour}}, nil, nil)
	set.restoreSpend(cp.Budget)

	snap := set.trackers[runBudgetName].snapshot()
	assert.InDelta(t, 0.25, snap.Cost, 1e-9)
	assert.Equal(t, int64(1500), snap.Tokens)
	assert.Equal(t, 42*time.Second, snap.Elapsed)
	assert.True(t, snap.Unpriced)
	require.Len(t, snap.PerAgent, 2)
}

type funcToolSet struct {
	name           string
	clientExecuted bool
	handler        func(context.Context, tools.ToolCall, tools.Runtime) (*tools.ToolCallResult, error)
}

func (s *funcToolSet) Tools(context.Context) ([]tools.Tool, error) {
	return []tools.Tool{{
		Name:           s.name,
		Description:    "test tool",
		ClientExecuted: s.clientExecuted,
		Handler:        s.handler,
	}}, nil
}

func TestDurableBudgetBackgroundAgentSurvivesSameRuntimeSuspension(t *testing.T) {
	t.Parallel()

	store := durableStore(t)
	runCtx, cancelRun := context.WithCancelCause(t.Context())
	defer cancelRun(nil)

	workerStarted := make(chan struct{})
	releaseWorker := make(chan struct{})
	workerFinished := make(chan struct{})
	var startOnce, finishOnce sync.Once

	workerModel := &transcriptProvider{
		answer: func(ctx context.Context) chat.MessageStream {
			startOnce.Do(func() { close(workerStarted) })
			select {
			case <-releaseWorker:
			case <-ctx.Done():
				return &cutOffStream{cancelled: ctx.Done()}
			}
			// Spend 45 tokens after the root run has continued on the same runtime.
			return newStreamBuilder().AddContent("bg done").AddStopWithUsage(30, 15).Build()
		},
	}

	var rootCalls int
	rootModel := &transcriptProvider{
		answer: func(ctx context.Context) chat.MessageStream {
			rootCalls++
			switch rootCalls {
			case 1:
				// Spend 60/100 tokens and launch a background sub-agent.
				return newStreamBuilder().
					AddToolCallName("call-bg", agenttool.ToolNameRunBackgroundAgent).
					AddToolCallArguments("call-bg", `{"agent":"worker","task":"work"}`).
					AddToolCallStopWithUsage(40, 20).
					Build()
			case 2:
				// Wait until the background agent is running, then suspend the root run.
				select {
				case <-workerStarted:
				case <-ctx.Done():
				}
				cancelRun(ErrSuspended)
				return &cutOffStream{cancelled: ctx.Done()}
			case 3:
				// After continuation on the same runtime, spend 10 more tokens (70/100)
				// and call sync_bg so the surviving background agent finishes and charges
				// 45 tokens (total 115/100) before the next model admission.
				return newStreamBuilder().
					AddToolCallName("call-sync", "sync_bg").
					AddToolCallArguments("call-sync", `{}`).
					AddToolCallStopWithUsage(5, 5).
					Build()
			default:
				return newStreamBuilder().AddContent("should not be called").AddStopWithUsage(1, 1).Build()
			}
		},
	}

	syncTool := &funcToolSet{
		name: "sync_bg",
		handler: func(ctx context.Context, _ tools.ToolCall, _ tools.Runtime) (*tools.ToolCallResult, error) {
			close(releaseWorker)
			select {
			case <-workerFinished:
				return tools.ResultSuccess("bg finished"), nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		},
	}

	worker := agent.New("worker", "Worker", agent.WithModel(workerModel))
	root := rootAgent(rootModel,
		agent.WithSubAgents(worker),
		agent.WithToolSets(agenttool.New(), syncTool),
	)
	rt, err := NewDurableRuntime(t.Context(),
		team.New(team.WithAgents(root, worker)),
		WithSessionStore(store),
		WithSessionCompaction(false),
		WithModelStore(mockModelStore{}),
		WithBudget(&latest.BudgetConfig{MaxTokens: 100}),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = rt.Close() })

	rt.OnBackgroundEvent(func(ev Event) {
		if status, ok := ev.(*BackgroundAgentStatusEvent); ok && !status.Running {
			finishOnce.Do(func() { close(workerFinished) })
		}
	})

	sess := session.New(session.WithUserMessage("go"), session.WithToolsApproved(true))
	_ = collectStreamEvents(rt.RunStream(runCtx, sess))

	// Continue on the same runtime while the background sub-agent is still active.
	_, ch, err := rt.ContinueStream(t.Context(), sess.ID, session.WithToolsApproved(true))
	require.NoError(t, err)
	events := collectStreamEvents(ch)

	// Background agent's 45 tokens must land on the resumed run's wallet (60 + 10 + 45 = 115 >= 100),
	// stopping the run before a 4th root model request is admitted.
	assert.Equal(t, 3, rootCalls, "resumed run must stop once surviving background child pushes spend over cap")
	exceeded := findBudgetExceeded(events)
	require.NotNil(t, exceeded)
	assert.Equal(t, "budget.max_tokens", exceeded.ConfigPath)
	assert.Equal(t, "115 tokens", exceeded.Used)

	// Once both the resumed run and its background child finish, no live budget entry leaks.
	require.NoError(t, rt.Close())
	remaining := func() int {
		rt.budgetMu.Lock()
		defer rt.budgetMu.Unlock()
		return len(rt.runBudgets)
	}()
	assert.Zero(t, remaining)
}

type gatedBackgroundRunner struct {
	*delegationRunner

	allowRun chan struct{}
	ran      chan struct{}
}

func (g *gatedBackgroundRunner) RunAgent(ctx context.Context, params agenttool.RunParams) *agenttool.RunResult {
	select {
	case <-g.allowRun:
	case <-ctx.Done():
		return &agenttool.RunResult{ErrMsg: ctx.Err().Error()}
	}
	close(g.ran)
	return &agenttool.RunResult{Result: "ok"}
}

func TestDurableBudgetRetainedOnBackgroundTaskAdmissionBeforeGoroutineRuns(t *testing.T) {
	t.Parallel()

	store := durableStore(t)
	worker := agent.New("worker", "Worker", agent.WithModel(&transcriptProvider{}))
	root := rootAgent(&transcriptProvider{}, agent.WithSubAgents(worker))
	rt, err := NewDurableRuntime(t.Context(),
		team.New(team.WithAgents(root, worker)),
		WithSessionStore(store),
		WithSessionCompaction(false),
		WithModelStore(mockModelStore{}),
		WithBudget(&latest.BudgetConfig{MaxTokens: 100}),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = rt.Close() })

	runner := &gatedBackgroundRunner{
		delegationRunner: &rt.delegation,
		allowRun:         make(chan struct{}),
		ran:              make(chan struct{}),
	}
	handler := agenttool.NewHandler(runner)
	t.Cleanup(handler.StopAll)

	sess := session.New(session.WithUserMessage("go"))
	entry := rt.acquireRunBudget(sess.ID, nil)
	require.NotNil(t, entry)
	taskCtx := withRunBudget(t.Context(), rt.root(), entry.budget, entry)

	// Admit a background task while its goroutine is blocked before RunAgent / deriveBackground.
	res, err := handler.HandleRun(taskCtx, sess, tools.ToolCall{
		ID: "call-bg",
		Function: tools.FunctionCall{
			Name:      agenttool.ToolNameRunBackgroundAgent,
			Arguments: `{"agent":"worker","task":"delayed"}`,
		},
	})
	require.NoError(t, err)
	require.False(t, res.IsError, "expected background task admission to succeed: %s", res.Output)

	// Suspend and continue on the same runtime BEFORE the background goroutine starts RunAgent.
	rt.releaseRunBudget(entry, true)
	resumed := rt.acquireRunBudget(sess.ID, &checkpoint{Version: checkpointVersion, Phase: phaseModel})
	assert.Same(t, entry, resumed, "admission must retain the live budget before the goroutine reaches deriveBackground")

	// Let the background goroutine finish and verify cleanup once both root and task exit.
	close(runner.allowRun)
	select {
	case <-runner.ran:
	case <-t.Context().Done():
		t.Fatal("timed out waiting for gated background runner")
	}
	handler.StopAll()
	rt.releaseRunBudget(resumed, false)

	remaining := func() int {
		rt.budgetMu.Lock()
		defer rt.budgetMu.Unlock()
		return len(rt.runBudgets)
	}()
	assert.Zero(t, remaining)
}

func TestDurableBudgetPhaseToolsOverCapSkipsPendingTool(t *testing.T) {
	t.Parallel()

	store := durableStore(t)
	pendingCall := tools.ToolCall{
		ID:   "call-pending",
		Type: "function",
		Function: tools.FunctionCall{
			Name:      "ping",
			Arguments: `{}`,
		},
	}
	sessID := leftAt(t, store, checkpoint{
		Phase: phaseTools,
		Answer: &modelAnswer{
			Agent: "root",
			Calls: []tools.ToolCall{pendingCall},
		},
		Budget: map[string]budgetSpendState{
			runBudgetName: {
				Tokens: 120,
				PerAgent: map[string]agentSpendState{
					"root": {Tokens: 120},
				},
			},
		},
	})

	var toolCalls int
	pingTool := &funcToolSet{
		name: "ping",
		handler: func(context.Context, tools.ToolCall, tools.Runtime) (*tools.ToolCallResult, error) {
			toolCalls++
			return tools.ResultSuccess("ok"), nil
		},
	}
	model := &transcriptProvider{}
	rt, err := NewDurableRuntime(t.Context(),
		team.New(team.WithAgents(rootAgent(model, agent.WithToolSets(pingTool)))),
		WithSessionStore(store),
		WithSessionCompaction(false),
		WithModelStore(mockModelStore{}),
		WithBudget(&latest.BudgetConfig{MaxTokens: 100}),
	)
	require.NoError(t, err)

	sess, ch, err := rt.ContinueStream(t.Context(), sessID, session.WithToolsApproved(true))
	require.NoError(t, err)
	events := collectStreamEvents(ch)

	assert.Zero(t, toolCalls, "exhausted run resumed at phaseTools must not execute pending tools")
	assert.Empty(t, model.received(), "exhausted run resumed at phaseTools must not call the model")
	exceeded := findBudgetExceeded(events)
	require.NotNil(t, exceeded)
	assert.Equal(t, "budget.max_tokens", exceeded.ConfigPath)
	require.NotNil(t, exceeded.StopMessage)

	msgs := sess.GetAllMessages()
	require.NotEmpty(t, msgs)
	last := msgs[len(msgs)-1]
	assert.Equal(t, chat.MessageRoleAssistant, last.Message.Role)
	assert.Equal(t, exceeded.Message, last.Message.Content)

	_, err = store.(session.RunStore).ResumeRun(t.Context(), sessID, nil)
	assert.ErrorIs(t, err, session.ErrNotFound, "expected settled run to be dropped")
}

func TestDurableBudgetPhaseToolsOverCapRunsPendingPostHookForRecordedCall(t *testing.T) {
	t.Parallel()

	store := durableStore(t)
	recordedCall := tools.ToolCall{
		ID:   "call-recorded",
		Type: "function",
		Function: tools.FunctionCall{
			Name:      "ping",
			Arguments: `{"seq":1}`,
		},
	}
	notStartedCall := tools.ToolCall{
		ID:   "call-pending",
		Type: "function",
		Function: tools.FunctionCall{
			Name:      "ping",
			Arguments: `{"seq":2}`,
		},
	}
	savedResult := tools.ResultSuccess("saved-output")
	sessID := leftAt(t, store, checkpoint{
		Phase: phaseTools,
		Answer: &modelAnswer{
			Agent: "root",
			Calls: []tools.ToolCall{recordedCall, notStartedCall},
		},
		Calls: map[string]toolexec.CallRecord{
			recordedCall.ID: {
				Progress: toolexec.CallRecorded,
				Call:     &recordedCall,
				Result:   savedResult,
			},
		},
		Budget: map[string]budgetSpendState{
			runBudgetName: {
				Tokens: 120,
				PerAgent: map[string]agentSpendState{
					"root": {Tokens: 120},
				},
			},
		},
	})

	var toolCalls int
	pingTool := &funcToolSet{
		name: "ping",
		handler: func(context.Context, tools.ToolCall, tools.Runtime) (*tools.ToolCallResult, error) {
			toolCalls++
			return tools.ResultSuccess("unexpected-rerun"), nil
		},
	}
	model := &transcriptProvider{}
	root := rootAgent(model,
		agent.WithToolSets(pingTool),
		agent.WithHooks(&latest.HooksConfig{
			PostToolUse: []latest.HookMatcherConfig{{
				Matcher: "ping",
				Hooks:   []latest.HookDefinition{{Type: "builtin", Command: "test_budget_post_ping"}},
			}},
		}),
	)
	rt, err := NewDurableRuntime(t.Context(),
		team.New(team.WithAgents(root)),
		WithSessionStore(store),
		WithSessionCompaction(false),
		WithModelStore(mockModelStore{}),
		WithBudget(&latest.BudgetConfig{MaxTokens: 100}),
	)
	require.NoError(t, err)

	var hookCalls int
	var hookToolName string
	var hookResponse any
	require.NoError(t, rt.hooks.registry.RegisterBuiltin("test_budget_post_ping",
		func(_ context.Context, in *hooks.Input, _ []string) (*hooks.Output, error) {
			hookCalls++
			hookToolName = in.ToolName
			hookResponse = in.ToolResponse
			return &hooks.Output{}, nil
		}))
	rt.hooks.buildExecutors()

	sess, ch, err := rt.ContinueStream(t.Context(), sessID, session.WithToolsApproved(true))
	require.NoError(t, err)
	events := collectStreamEvents(ch)

	assert.Equal(t, 1, hookCalls, "pending post_tool_use hook must run for the CallRecorded tool")
	assert.Equal(t, "ping", hookToolName)
	assert.Equal(t, "saved-output", hookResponse)

	assert.Zero(t, toolCalls, "must neither rerun the recorded tool nor execute the not-started tool")
	assert.Empty(t, model.received(), "must not call the model when already over cap")

	exceeded := findBudgetExceeded(events)
	require.NotNil(t, exceeded)
	assert.Equal(t, "budget.max_tokens", exceeded.ConfigPath)
	require.NotNil(t, exceeded.StopMessage)

	msgs := sess.GetAllMessages()
	require.NotEmpty(t, msgs)
	last := msgs[len(msgs)-1]
	assert.Equal(t, chat.MessageRoleAssistant, last.Message.Role)
	assert.Equal(t, exceeded.Message, last.Message.Content)

	_, err = store.(session.RunStore).ResumeRun(t.Context(), sessID, nil)
	assert.ErrorIs(t, err, session.ErrNotFound, "expected settled run to be dropped")
}

func TestDurableBudgetUnbudgetedParentDoesNotOverrideSeparateRuntimeBudget(t *testing.T) {
	t.Parallel()

	store := durableStore(t)

	var childModelCalls int
	var childEvents []Event
	var childRT *LocalRuntime

	invokeSeparate := &funcToolSet{
		name: "run_child",
		handler: func(ctx context.Context, _ tools.ToolCall, _ tools.Runtime) (*tools.ToolCallResult, error) {
			childModel := &transcriptProvider{
				answer: func(context.Context) chat.MessageStream {
					childModelCalls++
					// Turn 1 spends 20 tokens against childRT's 10-token cap and requests a tool
					// so turn 2 must enforce the budget and stop.
					return runPingToolCallStream("child-call-1", 15, 5)
				},
			}
			var err error
			childRT, err = NewLocalRuntime(ctx,
				team.New(team.WithAgents(rootAgent(childModel, agent.WithToolSets(&noopToolSet{name: "ping"})))),
				WithSessionCompaction(false),
				WithModelStore(mockModelStore{}),
				WithBudget(&latest.BudgetConfig{MaxTokens: 10}),
			)
			if err != nil {
				return nil, err
			}
			childSess := session.New(session.WithUserMessage("child work"), session.WithToolsApproved(true))
			childEvents = collectStreamEvents(childRT.RunStream(ctx, childSess))
			return tools.ResultSuccess("child finished"), nil
		},
	}

	var parentCalls int
	parentModel := &transcriptProvider{
		answer: func(context.Context) chat.MessageStream {
			parentCalls++
			if parentCalls == 1 {
				return newStreamBuilder().
					AddToolCallName("parent-call-1", "run_child").
					AddToolCallArguments("parent-call-1", `{}`).
					AddToolCallStopWithUsage(10, 5).
					Build()
			}
			return newStreamBuilder().AddContent("parent done").AddStopWithUsage(5, 5).Build()
		},
	}

	// Unbudgeted durable parent runtime.
	parentRT, err := NewDurableRuntime(t.Context(),
		team.New(team.WithAgents(rootAgent(parentModel, agent.WithToolSets(invokeSeparate)))),
		WithSessionStore(store),
		WithSessionCompaction(false),
		WithModelStore(mockModelStore{}),
	)
	require.NoError(t, err)

	parentSess := session.New(session.WithUserMessage("go"), session.WithToolsApproved(true))
	parentEvents := collectStreamEvents(parentRT.RunStream(t.Context(), parentSess))

	assert.Nil(t, findBudgetExceeded(parentEvents))
	assert.Equal(t, 2, parentCalls)

	// Separate budgeted runtime must enforce and account against its own budget,
	// ignoring the unbudgeted durable parent's context budget.
	require.NotNil(t, childRT)
	assert.Equal(t, 1, childModelCalls, "separate runtime must stop after exceeding its own 10-token cap")
	childExceeded := findBudgetExceeded(childEvents)
	require.NotNil(t, childExceeded, "separate runtime must emit budget_exceeded for its own budget")
	assert.Equal(t, "budget.max_tokens", childExceeded.ConfigPath)

	childUsage := lastBudgetUsage(childEvents)
	require.NotNil(t, childUsage)
	childStatus, ok := budgetStatusByName(childUsage, runBudgetName)
	require.True(t, ok)
	assert.Equal(t, int64(20), childStatus.Tokens)
}

func TestDurableBudgetPhaseToolsOverCapTwoRecordedCallsStopHookDoesNotCancelSecond(t *testing.T) {
	t.Parallel()

	store := durableStore(t)
	firstCall := tools.ToolCall{
		ID:   "call-rec-1",
		Type: "function",
		Function: tools.FunctionCall{
			Name:      "client_ping",
			Arguments: `{"seq":1}`,
		},
	}
	secondCall := tools.ToolCall{
		ID:   "call-rec-2",
		Type: "function",
		Function: tools.FunctionCall{
			Name:      "pong",
			Arguments: `{"seq":2}`,
		},
	}
	sessID := leftAt(t, store, checkpoint{
		Phase: phaseTools,
		Answer: &modelAnswer{
			Agent: "root",
			Calls: []tools.ToolCall{firstCall, secondCall},
		},
		Calls: map[string]toolexec.CallRecord{
			firstCall.ID: {
				Progress: toolexec.CallRecorded,
				Call:     &firstCall,
				Result:   tools.ResultSuccess("saved-1"),
			},
			secondCall.ID: {
				Progress: toolexec.CallRecorded,
				Call:     &secondCall,
				Result:   tools.ResultSuccess("saved-2"),
			},
		},
		Budget: map[string]budgetSpendState{
			runBudgetName: {
				Tokens: 120,
				PerAgent: map[string]agentSpendState{
					"root": {Tokens: 120},
				},
			},
		},
	})

	var toolCalls int
	// clientExecuted makes splitClientCalls run firstCall before secondCall
	// in a shared batch, deterministically exposing shared-batch cancellation.
	clientTool := &funcToolSet{name: "client_ping", clientExecuted: true}
	serverTool := &funcToolSet{
		name: "pong",
		handler: func(context.Context, tools.ToolCall, tools.Runtime) (*tools.ToolCallResult, error) {
			toolCalls++
			return tools.ResultSuccess("unexpected-rerun"), nil
		},
	}
	model := &transcriptProvider{}
	root := rootAgent(model,
		agent.WithToolSets(clientTool, serverTool),
		agent.WithHooks(&latest.HooksConfig{
			PostToolUse: []latest.HookMatcherConfig{
				{
					Matcher: "client_ping",
					Hooks:   []latest.HookDefinition{{Type: "builtin", Command: "test_budget_post_stop_first"}},
				},
				{
					Matcher: "pong",
					Hooks:   []latest.HookDefinition{{Type: "builtin", Command: "test_budget_post_complete_second"}},
				},
			},
		}),
	)
	rt, err := NewDurableRuntime(t.Context(),
		team.New(team.WithAgents(root)),
		WithSessionStore(store),
		WithSessionCompaction(false),
		WithModelStore(mockModelStore{}),
		WithBudget(&latest.BudgetConfig{MaxTokens: 100}),
	)
	require.NoError(t, err)

	var (
		hook1Calls  int
		hook1Resp   any
		hook2Calls  int
		hook2Resp   any
		hook2CtxErr error
	)
	require.NoError(t, rt.hooks.registry.RegisterBuiltin("test_budget_post_stop_first",
		func(_ context.Context, in *hooks.Input, _ []string) (*hooks.Output, error) {
			hook1Calls++
			hook1Resp = in.ToolResponse
			return &hooks.Output{
				Continue:   new(false),
				StopReason: "stop from first hook",
			}, nil
		}))
	require.NoError(t, rt.hooks.registry.RegisterBuiltin("test_budget_post_complete_second",
		func(ctx context.Context, in *hooks.Input, _ []string) (*hooks.Output, error) {
			hook2Calls++
			hook2CtxErr = ctx.Err()
			hook2Resp = in.ToolResponse
			return &hooks.Output{}, nil
		}))
	rt.hooks.buildExecutors()

	sess, ch, err := rt.ContinueStream(t.Context(), sessID, session.WithToolsApproved(true))
	require.NoError(t, err)
	events := collectStreamEvents(ch)

	assert.Equal(t, 1, hook1Calls, "first recorded tool hook must run")
	assert.Equal(t, "saved-1", hook1Resp)
	assert.Equal(t, 1, hook2Calls, "second recorded tool hook must run")
	require.NoError(t, hook2CtxErr, "first hook's stop verdict must not cancel the second recorded tool's hook")
	assert.Equal(t, "saved-2", hook2Resp)

	assert.Zero(t, toolCalls, "must not rerun either recorded tool")
	assert.Empty(t, model.received(), "must not call the model when already over cap")

	exceeded := findBudgetExceeded(events)
	require.NotNil(t, exceeded)
	assert.Equal(t, "budget.max_tokens", exceeded.ConfigPath)
	require.NotNil(t, exceeded.StopMessage)

	msgs := sess.GetAllMessages()
	require.NotEmpty(t, msgs)
	last := msgs[len(msgs)-1]
	assert.Equal(t, chat.MessageRoleAssistant, last.Message.Role)
	assert.Equal(t, exceeded.Message, last.Message.Content)

	_, err = store.(session.RunStore).ResumeRun(t.Context(), sessID, nil)
	assert.ErrorIs(t, err, session.ErrNotFound, "expected settled run to be dropped")
}

func TestDurableBudgetPhaseToolsOverCapSkipsPendingStructuredOutput(t *testing.T) {
	t.Parallel()

	store := durableStore(t)
	structuredCall := tools.ToolCall{
		ID:   "call-so-1",
		Type: "function",
		Function: tools.FunctionCall{
			Name:      structuredoutput.ToolName,
			Arguments: `{"answer":"done"}`,
		},
	}
	sessID := leftAt(t, store, checkpoint{
		Phase: phaseTools,
		Answer: &modelAnswer{
			Agent: "root",
			Calls: []tools.ToolCall{structuredCall},
		},
		Budget: map[string]budgetSpendState{
			runBudgetName: {
				Tokens: 120,
				PerAgent: map[string]agentSpendState{
					"root": {Tokens: 120},
				},
			},
		},
	})

	model := &transcriptProvider{}
	root := rootAgent(model, agent.WithStructuredOutput(toolModeStructuredOutput()))
	rt, err := NewDurableRuntime(t.Context(),
		team.New(team.WithAgents(root)),
		WithSessionStore(store),
		WithSessionCompaction(false),
		WithModelStore(mockModelStore{}),
		WithBudget(&latest.BudgetConfig{MaxTokens: 100}),
	)
	require.NoError(t, err)

	sess, ch, err := rt.ContinueStream(t.Context(), sessID, session.WithToolsApproved(true))
	require.NoError(t, err)
	events := collectStreamEvents(ch)

	for _, ev := range events {
		switch e := ev.(type) {
		case *ToolCallEvent:
			assert.NotEqual(t, structuredoutput.ToolName, e.ToolCall.Function.Name,
				"over-cap continuation must not emit structured output tool call")
		case *ToolCallResponseEvent:
			assert.NotEqual(t, structuredoutput.ToolName, e.ToolDefinition.Name,
				"over-cap continuation must not emit structured output tool response")
		}
	}
	assert.Empty(t, model.received(), "over-cap continuation must not call the model")

	exceeded := findBudgetExceeded(events)
	require.NotNil(t, exceeded)
	assert.Equal(t, "budget.max_tokens", exceeded.ConfigPath)
	require.NotNil(t, exceeded.StopMessage)

	msgs := sess.GetAllMessages()
	for _, m := range msgs {
		assert.NotContains(t, m.Message.Content, `"answer":"done"`,
			"validated structured output must not be persisted when over budget")
	}
	require.NotEmpty(t, msgs)
	last := msgs[len(msgs)-1]
	assert.Equal(t, chat.MessageRoleAssistant, last.Message.Role)
	assert.Equal(t, exceeded.Message, last.Message.Content)

	_, err = store.(session.RunStore).ResumeRun(t.Context(), sessID, nil)
	assert.ErrorIs(t, err, session.ErrNotFound, "expected settled run to be dropped")
}

// An unaccepted notification outlives the durable spend tracker: reconnecting
// takes the old claim even after the run ends, while a new run starts fresh.
func TestDurableBudgetWarningOutlivesSpendWallet(t *testing.T) {
	t.Parallel()
	r := &LocalRuntime{}
	WithBudget(&latest.BudgetConfig{MaxTokens: 100})(r)
	sess := session.New()
	a := agent.New("root", "reply")
	entry := r.acquireRunBudget(sess.ID, nil)
	require.NotNil(t, entry)
	ctx := withRunBudget(WithBudgetWarningMirrors(t.Context()), r, entry.budget, entry)
	r.recordBudget(ctx, sess, a, &chat.Usage{InputTokens: 80}, nil, 0, &collectSink{})
	closed := make(chan Event)
	close(closed)
	require.True(t, r.emitBudgetWarnings(ctx, sess, a, NewChannelSink(closed)))
	require.Equal(t, uint8(0), entry.budget.spendState()[runBudgetName].Warned, "an undelivered claim must be eligible to warn on reconstructed runtime")
	r.releaseRunBudget(entry, false)
	require.Empty(t, r.runBudgets)
	// A different session may not consume the old session's pending notice.
	require.Empty(t, r.TakePOSTBudgetWarnings(session.New().ID))
	warnings := r.TakePOSTBudgetWarnings(sess.ID)
	require.Len(t, warnings, 1)
	require.True(t, warnings[0].IsBudgetWarning())
	require.Empty(t, r.TakePOSTBudgetWarnings(sess.ID))

	next := r.acquireRunBudget(sess.ID, nil)
	require.NotNil(t, next)
	defer r.releaseRunBudget(next, false)
	ctx = withRunBudget(t.Context(), r, next.budget, next)
	sink := &collectSink{}
	require.False(t, r.emitBudgetWarnings(ctx, sess, a, sink))
	r.recordBudget(ctx, sess, a, &chat.Usage{InputTokens: 80}, nil, 0, sink)
	require.True(t, r.emitBudgetWarnings(ctx, sess, a, sink))
	require.Len(t, budgetWarnings(sink.events), 1)
}

// A checkpoint after an accepted threshold warning retains its claim across
// a fresh runtime; the next independent run is not affected.
func TestDurableBudgetWarningCheckpointRestoresClaim(t *testing.T) {
	t.Parallel()
	store := durableStore(t)
	runCtx, cancelRun := context.WithCancelCause(t.Context())
	defer cancelRun(nil)
	var calls int
	initial := &transcriptProvider{answer: func(ctx context.Context) chat.MessageStream {
		calls++
		switch calls {
		case 1:
			return runPingToolCallStream("first", 80, 0)
		case 2:
			return runPingToolCallStream("second", 5, 0)
		default:
			cancelRun(ErrSuspended)
			return &cutOffStream{cancelled: ctx.Done()}
		}
	}}
	r1, err := NewDurableRuntime(t.Context(),
		team.New(team.WithAgents(rootAgent(initial, agent.WithToolSets(&noopToolSet{name: "ping"})))),
		WithSessionStore(store), WithSessionCompaction(false), WithModelStore(mockModelStore{}),
		WithBudget(&latest.BudgetConfig{MaxTokens: 100}),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, r1.Close()) })
	sess := session.New(session.WithUserMessage("go"), session.WithToolsApproved(true))
	events := collectStreamEvents(r1.RunStream(runCtx, sess))
	require.Equal(t, 3, calls)
	require.Len(t, budgetWarnings(events), 1)
	continued := &transcriptProvider{answer: func(context.Context) chat.MessageStream {
		return newStreamBuilder().AddContent("done").AddStopWithUsage(5, 0).Build()
	}}
	r2, err := NewDurableRuntime(t.Context(),
		team.New(team.WithAgents(rootAgent(continued, agent.WithToolSets(&noopToolSet{name: "ping"})))),
		WithSessionStore(store), WithSessionCompaction(false), WithModelStore(mockModelStore{}),
		WithBudget(&latest.BudgetConfig{MaxTokens: 100}),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, r2.Close()) })
	_, ch, err := r2.ContinueStream(t.Context(), sess.ID, session.WithToolsApproved(true))
	require.NoError(t, err)
	restored := collectStreamEvents(ch)
	require.Empty(t, budgetWarnings(restored))
	final := lastBudgetUsage(restored)
	require.NotNil(t, final)
	status, ok := budgetStatusByName(final, runBudgetName)
	require.True(t, ok)
	require.Equal(t, int64(90), status.Tokens)
}

// Restoring spend into an increased limit does not inherit a stale threshold.
func TestDurableBudgetWarningRearmsForRaisedLimit(t *testing.T) {
	t.Parallel()
	old := newBudgetSet(&latest.BudgetConfig{MaxTokens: 100}, nil, nil)
	tracker := old.trackers[runBudgetName]
	tracker.record("root", &chat.Usage{InputTokens: 80}, nil, 0)
	require.Equal(t, []budgetLimit{budgetLimitTokens}, tracker.takeWarningLimits())
	saved := old.spendState()
	require.NotZero(t, saved[runBudgetName].Warned)

	raised := newBudgetSet(&latest.BudgetConfig{MaxTokens: 200}, nil, nil)
	raised.restoreSpend(saved)
	tracker = raised.trackers[runBudgetName]
	require.Empty(t, tracker.takeWarningLimits())
	tracker.record("root", &chat.Usage{InputTokens: 80}, nil, 0)
	require.Equal(t, []budgetLimit{budgetLimitTokens}, tracker.takeWarningLimits())
	require.Empty(t, tracker.takeWarningLimits())
}

// Continuing on the same runtime must not duplicate an outstanding notice
// simply because the spend wallet was reconstructed from a saved checkpoint.
func TestDurableBudgetWarningSameRuntimePendingResume(t *testing.T) {
	t.Parallel()
	r := &LocalRuntime{}
	WithBudget(&latest.BudgetConfig{MaxTokens: 100})(r)
	sess := session.New()
	a := agent.New("root", "reply")
	entry := r.acquireRunBudget(sess.ID, nil)
	require.NotNil(t, entry)
	ctx := withRunBudget(WithBudgetWarningMirrors(t.Context()), r, entry.budget, entry)
	r.recordBudget(ctx, sess, a, &chat.Usage{InputTokens: 80}, nil, 0, &collectSink{})
	closed := make(chan Event)
	close(closed)
	sink := NewChannelSink(closed)
	require.True(t, r.emitBudgetWarnings(ctx, sess, a, sink))
	saved := &checkpoint{Budget: entry.budget.spendState()}
	// An unfinished step must not become checkpointed merely to keep a warning.
	r.recordBudget(ctx, sess, a, &chat.Usage{InputTokens: 5}, nil, 0, &collectSink{})
	r.releaseRunBudget(entry, true)
	resumed := r.acquireRunBudget(sess.ID, saved)
	require.NotNil(t, resumed)
	defer r.releaseRunBudget(resumed, false)
	require.EqualValues(t, 80, resumed.budget.trackers[runBudgetName].snapshot().Tokens)
	ctx = withRunBudget(WithBudgetWarningMirrors(t.Context()), r, resumed.budget, resumed)
	require.False(t, r.emitBudgetWarnings(ctx, sess, a, sink), "an outstanding claim must not be generated twice")
	require.Len(t, r.TakePOSTBudgetWarnings(sess.ID), 1)
	require.Empty(t, r.TakePOSTBudgetWarnings(sess.ID))
}

// Checkpoint each acknowledged threshold, not whatever happens to share the
// owning runtime's pending-warning queue.
func TestDurableBudgetWarningCheckpointPerClaim(t *testing.T) {
	t.Parallel()
	r := &LocalRuntime{}
	cfg := &latest.BudgetConfig{MaxTokens: 100, MaxTime: latest.Duration{Duration: 100 * time.Second}}
	WithBudget(cfg)(r)
	a := agent.New("root", "reply")
	first, second := session.New(), session.New()
	w1, w2 := r.acquireRunBudget(first.ID, nil), r.acquireRunBudget(second.ID, nil)
	require.NotNil(t, w1)
	require.NotNil(t, w2)
	defer r.releaseRunBudget(w1, false)
	defer r.releaseRunBudget(w2, false)
	ctx1 := withRunBudget(t.Context(), r, w1.budget, w1)
	ctx2 := withRunBudget(t.Context(), r, w2.budget, w2)
	r.recordBudget(ctx1, first, a, &chat.Usage{InputTokens: 80}, nil, 0, &collectSink{})
	require.True(t, r.emitBudgetWarnings(ctx1, first, a, &collectSink{}))

	closed := make(chan Event)
	close(closed)
	rejected := NewChannelSink(closed)
	r.recordBudget(ctx2, second, a, &chat.Usage{InputTokens: 81}, nil, 0, &collectSink{})
	require.True(t, r.emitBudgetWarnings(ctx2, second, a, rejected))
	r.recordBudget(ctx1, first, a, nil, nil, 80*time.Second, &collectSink{})
	require.True(t, r.emitBudgetWarnings(ctx1, first, a, rejected))

	saved := w1.budget.spendState()
	restored := newBudgetSet(cfg, nil, nil)
	restored.restoreSpend(saved)
	require.Equal(t, []budgetLimit{budgetLimitTime}, restored.trackers[runBudgetName].takeWarningLimits())
	require.Empty(t, restored.trackers[runBudgetName].takeWarningLimits())
	require.Zero(t, w2.budget.spendState()[runBudgetName].Warned)
}

// A claim removed from the queue while a consumer is blocking is not yet
// settled. The checkpoint must not assume the channel send accepted it.
func TestDurableBudgetWarningCheckpointDuringHandoff(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		r := &LocalRuntime{}
		WithBudget(&latest.BudgetConfig{MaxTokens: 100})(r)
		sess := session.New()
		entry := r.acquireRunBudget(sess.ID, nil)
		require.NotNil(t, entry)
		defer r.releaseRunBudget(entry, false)
		ctx := withRunBudget(t.Context(), r, entry.budget, entry)
		a := agent.New("root", "reply")
		r.recordBudget(ctx, sess, a, &chat.Usage{InputTokens: 80}, nil, 0, &collectSink{})
		stream := make(chan Event)
		done := make(chan struct{})
		defer close(stream)
		go func() {
			defer close(done)
			r.emitBudgetWarnings(ctx, sess, a, NewChannelSink(stream))
		}()
		synctest.Wait()
		require.Zero(t, entry.budget.spendState()[runBudgetName].Warned)
		_, ok := (<-stream).(*WarningEvent)
		require.True(t, ok)
		<-done
		require.NotZero(t, entry.budget.spendState()[runBudgetName].Warned)
	})
}

// Independent GET and POST feeds acknowledge the same logical claim
// separately. The local handoff cannot settle the retained managed copy.
func TestDurableBudgetWarningCheckpointMirroredFeeds(t *testing.T) {
	t.Parallel()
	r := &LocalRuntime{}
	WithBudget(&latest.BudgetConfig{MaxTokens: 100})(r)
	sess := session.New()
	entry := r.acquireRunBudget(sess.ID, nil)
	require.NotNil(t, entry)
	defer r.releaseRunBudget(entry, false)
	ctx := withRunBudget(WithRecallBudgetWarnings(t.Context()), r, entry.budget, entry)
	a := agent.New("root", "reply")
	r.recordBudget(ctx, sess, a, &chat.Usage{InputTokens: 80}, nil, 0, &collectSink{})
	local := &collectSink{}
	require.True(t, r.emitBudgetWarnings(ctx, sess, a, local))
	require.Len(t, budgetWarnings(local.events), 1)
	require.Zero(t, entry.budget.spendState()[runBudgetName].Warned)
	managed := r.TakePOSTBudgetWarnings(sess.ID)
	require.Len(t, managed, 1)
	require.Equal(t, budgetWarnings(local.events)[0].BudgetWarningID, managed[0].BudgetWarningID)
	require.NotZero(t, entry.budget.spendState()[runBudgetName].Warned)
}
