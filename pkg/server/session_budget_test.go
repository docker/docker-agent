package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"

	"github.com/docker/docker-agent/pkg/api"
	"github.com/docker/docker-agent/pkg/app"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/model/provider"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/team"
	"github.com/docker/docker-agent/pkg/tools"
	agenttool "github.com/docker/docker-agent/pkg/tools/builtin/agent"
)

const apiBudgetModelsYAML = `models:
  offline:
    provider: openai
    model: gpt-4o
    base_url: %s/v1
    provider_opts:
      api_type: openai_chatcompletions
`

const warningBudgetSingle = `agents:
  root:
    model: offline
    instruction: Reply briefly.
budget:
  max_tokens: 180
`

const warningBudgetDelegated = `agents:
  root:
    model: offline
    instruction: Reply briefly.
    sub_agents: [child]
  child:
    model: offline
    instruction: Reply briefly.
budget:
  max_tokens: 180
`

func newWarningBudgetManager(t *testing.T, agentsYAML string) (*SessionManager, <-chan apiRuntimeProviderRequest) {
	t.Helper()
	rc, requests := newAPIRuntimeConfig(t)
	sm := newAPIRuntimeConfigManager(t, rc, agentsYAML+fmt.Sprintf(apiBudgetModelsYAML, rc.ModelsGateway))
	cleanupAPIBudgetRuntimes(t, sm)
	return sm, requests
}

func budgetPostRequest(ctx context.Context, sessionID, content string) *http.Request {
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/sessions/"+sessionID+"/agent/agent.yaml/root",
		strings.NewReader(fmt.Sprintf(`{"messages":[{"role":"user","content":%q}]}`, content)))
	req.Header.Set("Content-Type", "application/json")
	return req
}

func serveBudgetPOST(handler http.Handler, ctx context.Context, sessionID, content string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, budgetPostRequest(ctx, sessionID, content))
	return rec
}

func requireBudgetWarningBeforeStop(t *testing.T, body string) {
	t.Helper()
	require.Equal(t, 1, strings.Count(body, foregroundBudgetWarningText), body)
	require.Contains(t, body, `"type":"budget_exceeded"`)
	require.Less(t, strings.Index(body, foregroundBudgetWarningText), strings.Index(body, `"type":"budget_exceeded"`))
}

func newDelegatedBudgetManager(t *testing.T, yaml string) (*SessionManager, <-chan apiRuntimeProviderRequest) {
	t.Helper()
	sm, requests := newWarningBudgetManager(t, yaml)
	sm.factory.newRuntime = func(ctx context.Context, tm *team.Team, opts ...runtime.Opt) (runtime.Runtime, error) {
		if err := setBudgetDelegatingModels(ctx, tm, "root", "child"); err != nil {
			return nil, err
		}
		return runtime.New(ctx, tm, opts...)
	}
	return sm, requests
}

func budgetReceive[T any](t *testing.T, ch <-chan T, timeout time.Duration, reason string) T {
	t.Helper()
	select {
	case event := <-ch:
		return event
	case <-time.After(timeout):
		t.Fatal(reason)
		var zero T
		return zero
	}
}

func setBudgetDelegatingModels(ctx context.Context, tm *team.Team, names ...string) error {
	for _, name := range names {
		a, err := tm.Agent(name)
		if err != nil {
			return err
		}
		a.SetModelOverride(&apiBudgetDelegatingModel{Provider: a.Model(ctx)})
	}
	return nil
}

func cleanupAPIBudgetRuntimes(t *testing.T, sm *SessionManager) {
	t.Helper()
	t.Cleanup(func() {
		sm.runtimeSessions.Range(func(_ string, rs *activeRuntimes) bool {
			require.NoError(t, rs.runtime.Close())
			return true
		})
	})
}

func runAPIBudgetTurn(t *testing.T, sm *SessionManager, sessionID, selected string) []runtime.Event {
	t.Helper()
	stream, err := sm.RunSession(t.Context(), sessionID, "agent.yaml", selected,
		[]api.Message{{Role: chat.MessageRoleUser, Content: "Reply offline"}}, "")
	require.NoError(t, err)
	var events []runtime.Event
	for event := range stream {
		if failure, ok := event.(*runtime.ErrorEvent); ok {
			t.Errorf("runtime error: %s", failure.Error)
		}
		events = append(events, event)
	}
	return events
}

func lastAPIBudgetUsage(t *testing.T, events []runtime.Event) *runtime.BudgetUsageEvent {
	t.Helper()
	for _, event := range slices.Backward(events) {
		if usage, ok := event.(*runtime.BudgetUsageEvent); ok {
			return usage
		}
	}
	t.Fatal("API stream has no budget usage event")
	return nil
}

func requireAPIBudgetStop(t *testing.T, events []runtime.Event, agentName, budget, limit string) {
	t.Helper()
	var stops []*runtime.BudgetExceededEvent
	for _, event := range events {
		switch e := event.(type) {
		case *runtime.BudgetExceededEvent:
			stops = append(stops, e)
		case *runtime.TokenUsageEvent:
			t.Errorf("blocked turn must not spend: %T", event)
		}
	}
	require.Len(t, stops, 1)
	assert.Equal(t, agentName, stops[0].GetAgentName())
	assert.Equal(t, budget, stops[0].Budget)
	assert.Equal(t, limit, stops[0].Limit)
	require.NotNil(t, stops[0].StopMessage)
	assert.Equal(t, stops[0].Message, stops[0].StopMessage.Message.Content)
}

func TestAPISessionBudget_NamedWalletOnlyChargesDeclaredAgents(t *testing.T) {
	t.Parallel()
	const agentsYAML = `agents:
  root:
    model: offline
    instruction: Reply briefly.
    budgets: [shared]
  sibling:
    model: offline
    instruction: Reply briefly.
budgets:
  shared:
    max_tokens: 200
`
	sm, requests := newWarningBudgetManager(t, agentsYAML)
	sess, err := sm.CreateSession(t.Context(), session.New(session.WithTitle("Named wallet")))
	require.NoError(t, err)

	first := lastAPIBudgetUsage(t, runAPIBudgetTurn(t, sm, sess.ID, "root"))
	require.Len(t, first.Budgets, 1)
	assert.Equal(t, "shared", first.Budgets[0].Name)
	assert.Equal(t, int64(150), first.Budgets[0].Tokens)
	assert.InDelta(t, 0.0006, first.Budgets[0].Cost, 1e-9)
	cached, ok := sm.runtimeSessions.Load(sess.ID)
	require.True(t, ok)

	second := lastAPIBudgetUsage(t, runAPIBudgetTurn(t, sm, sess.ID, "root"))
	require.Len(t, second.Budgets, 1)
	assert.Equal(t, int64(300), second.Budgets[0].Tokens)
	assert.InDelta(t, 0.0012, second.Budgets[0].Cost, 1e-9)
	require.Len(t, second.Budgets[0].PerAgent, 1)
	assert.Equal(t, "root", second.Budgets[0].PerAgent[0].AgentName)
	assert.Equal(t, int64(300), second.Budgets[0].PerAgent[0].Tokens)
	requireAPIBudgetStop(t, runAPIBudgetTurn(t, sm, sess.ID, "root"), "root", "shared", "max_tokens")
	assert.Len(t, requests, 2, "exhausted cached wallet must block the next provider call")

	require.NoError(t, cached.runtime.SetCurrentAgent(t.Context(), "sibling"))
	events := runAPIBudgetTurn(t, sm, sess.ID, "root")
	for _, event := range events {
		if _, ok := event.(*runtime.BudgetExceededEvent); ok {
			t.Errorf("unbudgeted sibling must not be blocked: %T", event)
		}
	}
	assert.Equal(t, second.Budgets, lastAPIBudgetUsage(t, events).Budgets,
		"an unbudgeted sibling may see the wallet, but must not charge it")
	assert.Equal(t, "sibling", cached.runtime.CurrentAgentName(t.Context()))
	assert.Len(t, requests, 3)
	assert.Equal(t, "Offline reply", cached.session.GetLastAssistantMessageContent())

	require.NoError(t, cached.runtime.SetCurrentAgent(t.Context(), "root"))
	requireAPIBudgetStop(t, runAPIBudgetTurn(t, sm, sess.ID, "root"), "root", "shared", "max_tokens")
	assert.Len(t, requests, 3, "switching away and back must not refill the wallet")
	reused, ok := sm.runtimeSessions.Load(sess.ID)
	require.True(t, ok)
	assert.Same(t, cached, reused, "all turns must reuse the live API runtime")

	independent, err := sm.CreateSession(t.Context(), session.New(session.WithTitle("Unbudgeted sibling")))
	require.NoError(t, err)
	independentUsage := lastAPIBudgetUsage(t, runAPIBudgetTurn(t, sm, independent.ID, "sibling"))
	require.Len(t, independentUsage.Budgets, 1)
	assert.Zero(t, independentUsage.Budgets[0].Tokens)
	assert.Zero(t, independentUsage.Budgets[0].Cost)
	assert.Empty(t, independentUsage.Budgets[0].PerAgent)
	assert.Len(t, requests, 4, "another unbudgeted session must remain independent")
	stored, err := sm.sessionStore.GetSession(t.Context(), independent.ID)
	require.NoError(t, err)
	input, output := stored.Usage()
	assert.Equal(t, int64(100), input)
	assert.Equal(t, int64(50), output)
	assert.InDelta(t, 0.0006, stored.TotalCost(), 1e-9)

	budgeted, err := sm.CreateSession(t.Context(), session.New(session.WithTitle("Independent root")))
	require.NoError(t, err)
	fresh := lastAPIBudgetUsage(t, runAPIBudgetTurn(t, sm, budgeted.ID, "root"))
	require.Len(t, fresh.Budgets, 1)
	assert.Equal(t, int64(150), fresh.Budgets[0].Tokens)
	assert.Equal(t, int64(200), fresh.Budgets[0].MaxTokens)
	assert.Len(t, requests, 5, "a separate budgeted session must receive its own allowance")
}

// Script only the model boundary; keep its loaded configuration for native pricing.
type apiBudgetDelegatingModel struct {
	provider.Provider

	delegate bool
	advance  func()
	calls    atomic.Int32
}

func (m *apiBudgetDelegatingModel) CreateChatCompletionStream(context.Context, []chat.Message, []tools.Tool) (chat.MessageStream, error) {
	call := m.calls.Add(1)
	if m.advance != nil {
		m.advance()
	}
	delta := chat.MessageDelta{Content: "Delegated reply"}
	finish := chat.FinishReasonStop
	if m.delegate && call == 1 {
		delta = chat.MessageDelta{ToolCalls: []tools.ToolCall{{
			ID: "call_child", Type: "function",
			Function: tools.FunctionCall{Name: "transfer_task", Arguments: `{"agent":"child","task":"Reply offline"}`},
		}}}
		finish = chat.FinishReasonToolCalls
	}
	return &apiBudgetStream{responses: []chat.MessageStreamResponse{
		{Choices: []chat.MessageStreamChoice{{Delta: delta}}},
		{Choices: []chat.MessageStreamChoice{{FinishReason: finish}}, Usage: &chat.Usage{InputTokens: 100, OutputTokens: 50}},
	}}, nil
}

type apiBudgetStream struct {
	responses []chat.MessageStreamResponse
}

func (s *apiBudgetStream) Recv() (chat.MessageStreamResponse, error) {
	if len(s.responses) == 0 {
		return chat.MessageStreamResponse{}, io.EOF
	}
	response := s.responses[0]
	s.responses = s.responses[1:]
	return response, nil
}

func (*apiBudgetStream) Close() {}

func TestAPISessionBudget_DelegationSharesRunAndNamedWallets(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		runTokens   int64
		namedTokens int64
		stoppedBy   string
	}{
		{"run ceiling", 200, 1000, "run"},
		{"named ceiling", 1000, 200, "shared"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			const agentsYAML = `agents:
  root:
    model: offline
    instruction: Delegate to child.
    sub_agents: [child]
    budgets: [shared]
  child:
    model: offline
    instruction: Reply briefly.
    budgets: [shared]
budget:
  max_tokens: %d
budgets:
  shared:
    max_tokens: %d
`
			rc, requests := newAPIRuntimeConfig(t)
			sm := newAPIRuntimeConfigManager(t, rc, fmt.Sprintf(agentsYAML, tc.runTokens, tc.namedTokens)+fmt.Sprintf(apiBudgetModelsYAML, rc.ModelsGateway))
			cleanupAPIBudgetRuntimes(t, sm)
			models := make(map[string]*apiBudgetDelegatingModel)
			var builds int
			sm.factory.newRuntime = func(ctx context.Context, tm *team.Team, opts ...runtime.Opt) (runtime.Runtime, error) {
				builds++
				for _, name := range []string{"root", "child"} {
					a, err := tm.Agent(name)
					if err != nil {
						return nil, err
					}
					m := &apiBudgetDelegatingModel{Provider: a.Model(ctx), delegate: name == "root"}
					a.SetModelOverride(m)
					models[name] = m
				}
				return runtime.New(ctx, tm, opts...)
			}
			sess, err := sm.CreateSession(t.Context(), session.New(session.WithTitle("Delegation wallet"), session.WithToolsApproved(true)))
			require.NoError(t, err)
			events := runAPIBudgetTurn(t, sm, sess.ID, "root")
			usage := lastAPIBudgetUsage(t, events)
			require.Len(t, usage.Budgets, 2)
			assert.Equal(t, "run", usage.Budgets[0].Name)
			assert.Equal(t, "shared", usage.Budgets[1].Name)
			assert.Equal(t, tc.runTokens, usage.Budgets[0].MaxTokens)
			assert.Equal(t, tc.namedTokens, usage.Budgets[1].MaxTokens)
			for _, wallet := range usage.Budgets {
				assert.Equal(t, int64(300), wallet.Tokens)
				assert.InDelta(t, 0.0012, wallet.Cost, 1e-9)
				assert.False(t, wallet.Unpriced)
				require.Len(t, wallet.PerAgent, 2)
				assert.Equal(t, []string{"child", "root"}, []string{wallet.PerAgent[0].AgentName, wallet.PerAgent[1].AgentName})
				for _, spend := range wallet.PerAgent {
					assert.Equal(t, int64(150), spend.Tokens)
					assert.InDelta(t, 0.0006, spend.Cost, 1e-9)
				}
			}
			var completed *runtime.SubSessionCompletedEvent
			for _, event := range events {
				if e, ok := event.(*runtime.SubSessionCompletedEvent); ok {
					completed = e
				}
			}
			require.NotNil(t, completed, "transfer_task must run a real child session")
			child, ok := completed.SubSession.(*session.Session)
			require.True(t, ok)
			assert.Equal(t, child.ID, usage.SessionID)
			assert.Equal(t, "child", usage.GetAgentName())
			assert.Equal(t, "Delegated reply", child.GetLastAssistantMessageContent())
			assert.EqualValues(t, 1, models["root"].calls.Load(), "child spend must block root's post-transfer call")
			assert.EqualValues(t, 1, models["child"].calls.Load())

			requireAPIBudgetStop(t, runAPIBudgetTurn(t, sm, sess.ID, "root"), "root", tc.stoppedBy, "max_tokens")
			cached, ok := sm.runtimeSessions.Load(sess.ID)
			require.True(t, ok)
			require.NoError(t, cached.runtime.SetCurrentAgent(t.Context(), "child"))
			requireAPIBudgetStop(t, runAPIBudgetTurn(t, sm, sess.ID, "child"), "child", tc.stoppedBy, "max_tokens")
			assert.Equal(t, 1, builds, "subsequent API turns must not rebuild the wallet")
			assert.EqualValues(t, 1, models["root"].calls.Load())
			assert.EqualValues(t, 1, models["child"].calls.Load())
			assert.Empty(t, requests, "scripted delegation must never use the HTTP provider")
			stored, err := sm.sessionStore.GetSession(t.Context(), sess.ID)
			require.NoError(t, err)
			assert.InDelta(t, 0.0012, stored.TotalCost(), 1e-9)
		})
	}
}

func TestAPISessionBudget_RebuildResetsWalletButKeepsSessionSpend(t *testing.T) {
	t.Parallel()
	for _, serialized := range []bool{false, true} {
		t.Run(fmt.Sprintf("serialized_snapshot=%t", serialized), func(t *testing.T) {
			t.Parallel()
			const agentsYAML = `agents:
  root:
    model: offline
    instruction: Reply briefly.
    budgets: [shared]
budget:
  max_tokens: 150
  max_cost: 0.0005
budgets:
  shared:
    max_tokens: 150
    max_cost: 0.0005
`
			rc, requests := newAPIRuntimeConfig(t)
			sm := newAPIRuntimeConfigManager(t, rc, agentsYAML+fmt.Sprintf(apiBudgetModelsYAML, rc.ModelsGateway))
			sess, err := sm.CreateSession(t.Context(), session.New(session.WithTitle("Rebuild wallet")))
			require.NoError(t, err)
			runAPIBudgetTurn(t, sm, sess.ID, "root")
			requireAPIBudgetStop(t, runAPIBudgetTurn(t, sm, sess.ID, "root"), "root", "run", "max_cost")
			assert.Len(t, requests, 1)
			stored, err := sm.sessionStore.GetSession(t.Context(), sess.ID)
			require.NoError(t, err)
			input, output := stored.Usage()
			assert.Equal(t, int64(100), input)
			assert.Equal(t, int64(50), output)
			assert.InDelta(t, 0.0006, stored.TotalCost(), 1e-9)
			history := stored.GetAllMessages()

			store := sm.sessionStore
			if serialized {
				data, err := json.Marshal(stored)
				require.NoError(t, err)
				var restored session.Session
				require.NoError(t, json.Unmarshal(data, &restored))
				store = session.NewInMemorySessionStore()
				t.Cleanup(func() { require.NoError(t, store.Close()) })
				require.NoError(t, store.AddSession(t.Context(), &restored))
			}
			rebuilt := NewSessionManager(t.Context(), sm.Sources, store, 0, rc.Clone())
			cleanupAPIBudgetRuntimes(t, rebuilt)
			before, err := rebuilt.GetSession(t.Context(), sess.ID)
			require.NoError(t, err)
			restoredHistory := before.GetAllMessages()
			require.Len(t, restoredHistory, len(history))
			for i, message := range history {
				assert.Equal(t, message.AgentName, restoredHistory[i].AgentName)
				assert.Equal(t, message.Message, restoredHistory[i].Message)
			}
			assert.InDelta(t, 0.0006, before.TotalCost(), 1e-9)
			beforeInput, beforeOutput := before.Usage()
			assert.Equal(t, input, beforeInput)
			assert.Equal(t, output, beforeOutput)

			usage := lastAPIBudgetUsage(t, runAPIBudgetTurn(t, rebuilt, sess.ID, "root"))
			require.Len(t, usage.Budgets, 2)
			for _, wallet := range usage.Budgets {
				assert.Equal(t, int64(150), wallet.Tokens, "historical tokens must not seed %s", wallet.Name)
				assert.InDelta(t, 0.0006, wallet.Cost, 1e-9, "historical cost must not seed %s", wallet.Name)
			}
			assert.Len(t, requests, 2, "a rebuilt runtime must have a fresh allowance")
			oldRuntime, ok := sm.runtimeSessions.Load(sess.ID)
			require.True(t, ok)
			newRuntime, ok := rebuilt.runtimeSessions.Load(sess.ID)
			require.True(t, ok)
			assert.NotSame(t, oldRuntime.runtime, newRuntime.runtime)
			requireAPIBudgetStop(t, runAPIBudgetTurn(t, rebuilt, sess.ID, "root"), "root", "run", "max_cost")
			assert.Len(t, requests, 2)
			after, err := store.GetSession(t.Context(), sess.ID)
			require.NoError(t, err)
			// Usage is the last response; message usage retains cumulative spend.
			afterInput, afterOutput := after.Usage()
			assert.Equal(t, int64(100), afterInput)
			assert.Equal(t, int64(50), afterOutput)
			var totalInput, totalOutput int64
			for _, message := range after.GetAllMessages() {
				if usage := message.Message.Usage; usage != nil {
					totalInput += usage.InputTokens
					totalOutput += usage.OutputTokens
				}
			}
			assert.Equal(t, int64(200), totalInput)
			assert.Equal(t, int64(100), totalOutput)
			assert.InDelta(t, 0.0012, after.TotalCost(), 1e-9, "session accounting must survive the runtime rebuild")
		})
	}
}

func TestAPISessionBudget_ActiveTimeAccumulatesWithoutChargingIdle(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"run", "shared"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rc, _ := newAPIRuntimeConfig(t)
			yaml := "agents:\n  root:\n    model: offline\n    instruction: Reply briefly.\n"
			if name == "run" {
				yaml += "budget:\n  max_time: 3s\n"
			} else {
				yaml += "    budgets: [shared]\nbudgets:\n  shared:\n    max_time: 3s\n"
			}
			sm := newAPIRuntimeConfigManager(t, rc, yaml+fmt.Sprintf(apiBudgetModelsYAML, rc.ModelsGateway))
			cleanupAPIBudgetRuntimes(t, sm)
			var elapsed atomic.Int64
			var model *apiBudgetDelegatingModel
			sm.factory.newRuntime = func(ctx context.Context, tm *team.Team, opts ...runtime.Opt) (runtime.Runtime, error) {
				a, err := tm.Agent("root")
				if err != nil {
					return nil, err
				}
				model = &apiBudgetDelegatingModel{Provider: a.Model(ctx), advance: func() { elapsed.Add(int64(2 * time.Second)) }}
				a.SetModelOverride(model)
				opts = append(opts, runtime.WithClock(func() time.Time {
					return time.Unix(0, elapsed.Load())
				}))
				return runtime.New(ctx, tm, opts...)
			}
			sess, err := sm.CreateSession(t.Context(), session.New(session.WithTitle("Active-time wallet")))
			require.NoError(t, err)
			first := lastAPIBudgetUsage(t, runAPIBudgetTurn(t, sm, sess.ID, "root"))
			require.Len(t, first.Budgets, 1)
			assert.Equal(t, name, first.Budgets[0].Name)
			assert.InDelta(t, 2, first.Budgets[0].ElapsedSeconds, 1e-9)
			assert.InDelta(t, 3, first.Budgets[0].MaxTimeSeconds, 1e-9)
			elapsed.Add(int64(time.Hour))
			second := lastAPIBudgetUsage(t, runAPIBudgetTurn(t, sm, sess.ID, "root"))
			require.Len(t, second.Budgets, 1)
			assert.InDelta(t, 4, second.Budgets[0].ElapsedSeconds, 1e-9, "idle time must not consume the allowance")
			requireAPIBudgetStop(t, runAPIBudgetTurn(t, sm, sess.ID, "root"), "root", name, "max_time")
			assert.EqualValues(t, 2, model.calls.Load())
		})
	}
}

func budgetWarningIDFromSSE(t *testing.T, body, message string) string {
	t.Helper()
	for line := range strings.SplitSeq(body, "\n") {
		data, ok := strings.CutPrefix(line, "data: ")
		if !ok {
			continue
		}
		var warning runtime.WarningEvent
		if json.Unmarshal([]byte(data), &warning) == nil && warning.Type == "warning" && warning.Message == message {
			require.NotEmpty(t, warning.BudgetWarningID)
			return warning.BudgetWarningID
		}
	}
	t.Fatal("SSE warning missing")
	return ""
}

func TestAPISessionBackgroundBudgetWarning(t *testing.T) {
	testAPISessionBackgroundBudgetWarning(t, false)
}

func TestAPISessionBackgroundBudgetWarningAfterRecall(t *testing.T) {
	testAPISessionBackgroundBudgetWarning(t, true)
}

func testAPISessionBackgroundBudgetWarning(t *testing.T, recall bool) {
	t.Helper()
	t.Parallel()
	const agentsYAML = warningBudgetDelegated
	sm, requests := newDelegatedBudgetManager(t, agentsYAML)
	sess, err := sm.CreateSession(t.Context(), session.New(session.WithTitle("Detached warning")))
	require.NoError(t, err)
	runAPIBudgetTurn(t, sm, sess.ID, "root")
	cached, ok := sm.runtimeSessions.Load(sess.ID)
	require.True(t, ok)
	rt, ok := cached.runtime.(*runtime.LocalRuntime)
	require.True(t, ok)
	stored, err := sm.sessionStore.GetSession(t.Context(), sess.ID)
	require.NoError(t, err)
	result := rt.RunAgent(t.Context(), agenttool.RunParams{AgentName: "child", Task: "do work", ParentSession: stored})
	require.Empty(t, result.ErrMsg)
	if recall {
		require.NoError(t, sm.recallSession(t.Context(), sess.ID, runtime.QueuedMessage{Content: "wake up"}))
		// An automatic recall has consumed the runtime mirror. Its event pump
		// must preserve the next POST copy, without duplicating the GET log.
		require.True(t, awaitStreamIdle(cached, 5*time.Second))
	}
	// This client only consumes the POST run stream, not the separate GET events feed.
	srv := NewWithManager(sm, "")
	rec := serveBudgetPOST(srv.e, t.Context(), sess.ID, "Reply offline")
	require.Equal(t, http.StatusOK, rec.Code)
	body := rec.Body.String()
	warningText := "Approaching the configured budget.max_tokens limit (at least 80% used)."
	assert.Equal(t, 1, strings.Count(body, warningText), body)
	warningID := budgetWarningIDFromSSE(t, body, warningText)
	stop := strings.Index(body, `"type":"budget_exceeded"`)
	require.GreaterOrEqual(t, stop, 0, body)
	assert.Less(t, strings.Index(body, warningText), stop, body)
	// A later POST against the same exhausted budget must not replay the warning.
	again := budgetPostRequest(t.Context(), sess.ID, "Reply offline")
	repeat := httptest.NewRecorder()
	srv.e.ServeHTTP(repeat, again)
	require.Equal(t, http.StatusOK, repeat.Code)
	assert.NotContains(t, repeat.Body.String(), warningText)
	assert.Contains(t, repeat.Body.String(), `"type":"budget_exceeded"`)
	last, ok := sm.LastEventSeq(sess.ID)
	require.True(t, ok)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	warnings := 0
	require.True(t, sm.StreamEvents(ctx, sess.ID, nil, func(seq uint64, event any) {
		if warning, ok := event.(*runtime.WarningEvent); ok && warning.Message == "Approaching the configured budget.max_tokens limit (at least 80% used)." {
			warnings++
			assert.Equal(t, warningID, warning.BudgetWarningID)
			assert.Equal(t, sess.ID, warning.SessionID)
		}
		if seq == last {
			cancel()
		}
	}))
	assert.Equal(t, 1, warnings, "exactly one replayable API warning")
	assert.Empty(t, requests, "all calls use scripted models")
}

type gatedBudgetWarningRuntime struct {
	*runtime.LocalRuntime

	entered chan struct{}
	release chan struct{}
}

func (r *gatedBudgetWarningRuntime) OnBackgroundBudgetWarning(handler func(context.Context, *runtime.WarningEvent) bool) {
	if handler == nil {
		r.LocalRuntime.OnBackgroundBudgetWarning(nil)
		return
	}
	r.LocalRuntime.OnBackgroundBudgetWarning(func(ctx context.Context, warning *runtime.WarningEvent) bool {
		close(r.entered)
		<-r.release
		return handler(ctx, warning)
	})
}

func TestAPISessionBackgroundBudgetWarningDuringPOST(t *testing.T) {
	t.Parallel()
	for _, attached := range []bool{false, true} {
		t.Run(fmt.Sprintf("attached=%v", attached), func(t *testing.T) {
			t.Parallel()
			testAPISessionBackgroundBudgetWarningDuringPOST(t, attached)
		})
	}
}

func testAPISessionBackgroundBudgetWarningDuringPOST(t *testing.T, attached bool) {
	t.Helper()
	const agentsYAML = warningBudgetDelegated
	sm, requests := newWarningBudgetManager(t, agentsYAML)
	entered := make(chan struct{})
	callbackEntered := make(chan struct{})
	callbackRelease := make(chan struct{})
	callbackReleased := false
	defer func() {
		if !callbackReleased {
			close(callbackRelease)
		}
	}()
	release := make(chan struct{})
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	sm.factory.newRuntime = func(ctx context.Context, tm *team.Team, opts ...runtime.Opt) (runtime.Runtime, error) {
		for _, name := range []string{"root", "child"} {
			a, err := tm.Agent(name)
			if err != nil {
				return nil, err
			}
			model := &apiBudgetDelegatingModel{Provider: a.Model(ctx)}
			if name == "root" {
				model.advance = func() {
					close(entered)
					<-release
				}
			}
			a.SetModelOverride(model)
		}
		run, err := runtime.New(ctx, tm, opts...)
		if err != nil {
			return nil, err
		}
		return &gatedBudgetWarningRuntime{LocalRuntime: run.(*runtime.LocalRuntime), entered: callbackEntered, release: callbackRelease}, nil
	}
	sess, err := sm.CreateSession(t.Context(), session.New(session.WithTitle("Active detached warning")))
	require.NoError(t, err)
	var appWarnings <-chan *runtime.WarningEvent
	if attached {
		_, appWarnings, _ = attachBudgetApp(t, sm, sess)
	}
	srv := NewWithManager(sm, "")
	post := func() *httptest.ResponseRecorder {
		rec := serveBudgetPOST(srv.e, t.Context(), sess.ID, "Reply offline")
		return rec
	}
	result := make(chan *httptest.ResponseRecorder, 1)
	go func() { result <- post() }()
	budgetReceive(t, entered, 5*time.Second, "root provider did not start")
	cached, ok := sm.runtimeSessions.Load(sess.ID)
	require.True(t, ok)
	rt, ok := cached.runtime.(*gatedBudgetWarningRuntime)
	require.True(t, ok)
	runChild := func() *agenttool.RunResult {
		return rt.RunAgent(t.Context(), agenttool.RunParams{AgentName: "child", Task: "do work", ParentSession: sess})
	}
	require.Empty(t, runChild().ErrMsg)
	// The second child claims the 80% warning, then stalls before its
	// out-of-band callback reaches the manager. A third child can still spend.
	claimant := make(chan *agenttool.RunResult, 1)
	go func() { claimant <- runChild() }()
	budgetReceive(t, callbackEntered, 5*time.Second, "background warning callback did not start")
	require.Empty(t, runChild().ErrMsg)
	close(release)
	rec := budgetReceive(t, result, 5*time.Second, "POST did not finish")
	require.Equal(t, http.StatusOK, rec.Code)
	warningText := "Approaching the configured budget.max_tokens limit (at least 80% used)."
	// No release of the claiming callback until both POSTs finish.
	assert.Equal(t, 1, strings.Count(rec.Body.String(), warningText), rec.Body.String())
	warningID := budgetWarningIDFromSSE(t, rec.Body.String(), warningText)
	next := post()
	assert.Equal(t, http.StatusOK, next.Code)
	assert.Contains(t, next.Body.String(), `"type":"budget_exceeded"`)
	assert.NotContains(t, next.Body.String(), warningText)
	close(callbackRelease)
	callbackReleased = true
	select {
	case child := <-claimant:
		require.Empty(t, child.ErrMsg)
	case <-time.After(5 * time.Second):
		t.Fatal("background claimant did not finish")
	}
	if attached {
		select {
		case warning := <-appWarnings:
			assert.Equal(t, warningID, warning.BudgetWarningID)
		case <-time.After(5 * time.Second):
			t.Fatal("App did not receive delayed warning")
		}
		require.Eventually(t, func() bool {
			entry, ok := sm.eventLogReg.logs.Load(sess.ID)
			if !ok {
				return false
			}
			entry.log.mu.Lock()
			defer entry.log.mu.Unlock()
			return slices.ContainsFunc(entry.log.backlogLocked(nil), func(item seqEvent) bool {
				warning, ok := item.event.(*runtime.WarningEvent)
				return ok && warning.BudgetWarningID == warningID
			})
		}, 5*time.Second, time.Millisecond)
	}
	// The delayed GET callback must not cause another POST warning.
	lastPOST := post()
	require.Equal(t, http.StatusOK, lastPOST.Code)
	assert.NotContains(t, lastPOST.Body.String(), warningText)
	last, ok := sm.LastEventSeq(sess.ID)
	require.True(t, ok)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	warnings := 0
	require.True(t, sm.StreamEvents(ctx, sess.ID, nil, func(seq uint64, event any) {
		if warning, ok := event.(*runtime.WarningEvent); ok && warning.Message == warningText {
			warnings++
			assert.Equal(t, warningID, warning.BudgetWarningID)
		}
		if seq == last {
			cancel()
		}
	}))
	assert.Equal(t, 1, warnings)
	assert.Empty(t, requests, "all calls use scripted models")
}

// Observe the real runtime's budget usage independently of the HTTP writer.
// This lets the model finish spending even while the warning frame is blocked.
type foregroundBudgetWarningRuntime struct {
	*runtime.LocalRuntime

	spent chan struct{}
}

const (
	foregroundBudgetWarningText    = "Approaching the configured budget.max_tokens limit (at least 80% used)."
	unrelatedForegroundWarningText = "An ordinary warning, not a budget warning."
)

func (r *foregroundBudgetWarningRuntime) RunStream(ctx context.Context, sess *session.Session) <-chan runtime.Event {
	in := r.LocalRuntime.RunStream(ctx, sess)
	out := make(chan runtime.Event, 128)
	go func() {
		defer close(out)
		for event := range in {
			out <- event
			if usage, ok := event.(*runtime.BudgetUsageEvent); ok && len(usage.Budgets) == 1 && usage.Budgets[0].Tokens >= 300 {
				select {
				case <-r.spent:
				default:
					// The manager must not retain an unrelated warning when
					// it drains the interrupted run.
					out <- runtime.WarningForSession(sess.ID, unrelatedForegroundWarningText, "root")
					close(r.spent)
				}
			}
		}
	}()
	return out
}

type foregroundBudgetWarningWriter struct {
	*httptest.ResponseRecorder

	spent           <-chan struct{}
	cancel          context.CancelFunc
	failBeforeWrite bool
	failOnFlush     bool
	warningWritten  bool
	triggered       bool
	hadMirrorID     bool
}

func (w *foregroundBudgetWarningWriter) Write(p []byte) (int, error) {
	w.warningWritten = strings.Contains(string(p), foregroundBudgetWarningText)
	if w.warningWritten {
		w.hadMirrorID = strings.Contains(string(p), "budget_warning_id")
		select {
		case <-w.spent:
		case <-time.After(5 * time.Second):
			return 0, errors.New("model did not spend before disconnect")
		}
		if w.failBeforeWrite {
			w.triggered = true
			w.cancel()
			return 0, context.Canceled
		}
	}
	return w.ResponseRecorder.Write(p)
}

func (w *foregroundBudgetWarningWriter) Flush() {
	_ = w.FlushError()
}

func (w *foregroundBudgetWarningWriter) FlushError() error {
	if w.warningWritten && w.failOnFlush {
		w.triggered = true
		w.cancel()
		return io.ErrUnexpectedEOF
	}
	w.ResponseRecorder.Flush()
	if w.warningWritten {
		w.triggered = true
		w.cancel()
	}
	return nil
}

func TestAPISessionForegroundBudgetWarningReconnect(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name            string
		failBeforeWrite bool
		failOnFlush     bool
		attached        bool
		reattach        bool
		direct          bool
	}{
		{name: "disconnect_before_write", failBeforeWrite: true},
		{name: "disconnect_before_write_with_direct_run", failBeforeWrite: true, direct: true},
		{name: "attached_disconnect_before_write", failBeforeWrite: true, attached: true},
		{name: "reattach_disconnect_before_write", failBeforeWrite: true, attached: true, reattach: true},
		{name: "flush_failure", failOnFlush: true},
		{name: "cancel_after_successful_flush"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			const agentsYAML = warningBudgetSingle
			sm, requests := newWarningBudgetManager(t, agentsYAML)
			spent := make(chan struct{})
			var model *apiBudgetDelegatingModel
			sm.factory.newRuntime = func(ctx context.Context, tm *team.Team, opts ...runtime.Opt) (runtime.Runtime, error) {
				a, err := tm.Agent("root")
				if err != nil {
					return nil, err
				}
				model = &apiBudgetDelegatingModel{Provider: a.Model(ctx)}
				a.SetModelOverride(model)
				rt, err := runtime.New(ctx, tm, opts...)
				if err != nil {
					return nil, err
				}
				return &foregroundBudgetWarningRuntime{LocalRuntime: rt.(*runtime.LocalRuntime), spent: spent}, nil
			}
			sess, err := sm.CreateSession(t.Context(), session.New(session.WithTitle("Foreground budget warning")))
			require.NoError(t, err)
			var att *RuntimeAttachment
			if tc.attached {
				rt, _, _, err := sm.factory.Build(t.Context(), sess, "agent.yaml", "root", sm.sessionElicitationSink(sess.ID))
				require.NoError(t, err)
				att = sm.AttachRuntime(t.Context(), sess.ID, rt, sess)
				rs, ok := sm.runtimeSessions.Load(sess.ID)
				require.True(t, ok)
				require.False(t, rs.budgetWarningMirrored, "attached runtimes do not install API mirroring")
			}
			firstUsage := lastAPIBudgetUsage(t, runAPIBudgetTurn(t, sm, sess.ID, "root"))
			require.Len(t, firstUsage.Budgets, 1)
			require.EqualValues(t, 150, firstUsage.Budgets[0].Tokens)
			require.Positive(t, sm.streamCoalesceWindow, "exercise the default coalescer")
			srv := NewWithManager(sm, "")
			handler := otelhttp.NewHandler(srv.e, "agent-api")
			post := func(ctx context.Context, writer http.ResponseWriter) {
				req := budgetPostRequest(ctx, sess.ID, "Reply offline")
				handler.ServeHTTP(writer, req)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			first := &foregroundBudgetWarningWriter{ResponseRecorder: httptest.NewRecorder(), spent: spent, cancel: cancel, failBeforeWrite: tc.failBeforeWrite, failOnFlush: tc.failOnFlush}
			post(ctx, first)
			require.True(t, first.triggered, "must reach the actual foreground warning frame")
			assert.False(t, first.hadMirrorID, "foreground warnings have no GET mirror identity")
			if tc.failBeforeWrite {
				assert.NotContains(t, first.Body.String(), foregroundBudgetWarningText)
			}
			cancel()
			cached, ok := sm.runtimeSessions.Load(sess.ID)
			require.True(t, ok)
			require.True(t, awaitStreamIdle(cached, 5*time.Second))
			require.EqualValues(t, 2, model.calls.Load(), "the interrupted turn spent through the hard limit")
			if tc.reattach {
				// Match bindCoordinator: switch A -> B -> A with the same runtime.
				another := session.New(session.WithTitle("B"))
				require.NoError(t, sm.sessionStore.AddSession(t.Context(), another))
				att.Detach()
				b := sm.AttachRuntimeAfter(t.Context(), another.ID, cached.runtime, another, att)
				b.Detach()
				a2 := sm.AttachRuntimeAfter(t.Context(), sess.ID, cached.runtime, sess, b)
				require.Same(t, cached.runtime, a2.rs.runtime)
				cached = a2.rs
			}
			if tc.direct {
				// A direct in-process run has no SSE writer or flush receipt.
				// It must not consume the HTTP client's owed warning.
				events := runAPIBudgetTurn(t, sm, sess.ID, "root")
				requireAPIBudgetStop(t, events, "root", "run", "max_tokens")
				assert.False(t, slices.ContainsFunc(events, func(event runtime.Event) bool {
					warning, ok := event.(*runtime.WarningEvent)
					return ok && warning.Message == foregroundBudgetWarningText
				}), "direct run must not consume an interrupted POST delivery")
			}
			second := httptest.NewRecorder()
			post(t.Context(), second)
			require.Equal(t, http.StatusOK, second.Code)
			body := second.Body.String()
			require.Contains(t, body, `"type":"budget_exceeded"`)
			if tc.failBeforeWrite || tc.failOnFlush {
				requireBudgetWarningBeforeStop(t, body)
				assert.NotContains(t, body, "budget_warning_id")
			} else {
				assert.Contains(t, first.Body.String(), foregroundBudgetWarningText)
				assert.NotContains(t, body, foregroundBudgetWarningText)
			}
			assert.NotContains(t, body, unrelatedForegroundWarningText)
			require.True(t, awaitStreamIdle(cached, 5*time.Second))
			third := httptest.NewRecorder()
			post(t.Context(), third)
			assert.Contains(t, third.Body.String(), `"type":"budget_exceeded"`)
			assert.NotContains(t, third.Body.String(), foregroundBudgetWarningText)
			assert.NotContains(t, third.Body.String(), unrelatedForegroundWarningText)
			assert.EqualValues(t, 2, model.calls.Load())
			assert.Empty(t, requests, "all calls use the scripted model")
		})
	}
}

// Attach and start the same App/event-source wiring used by run --listen.
func attachBudgetApp(t *testing.T, sm *SessionManager, sess *session.Session) (*app.App, <-chan *runtime.WarningEvent, <-chan struct{}) {
	t.Helper()
	rt, _, sessionTeam, err := sm.factory.Build(t.Context(), sess, "agent.yaml", "root", sm.sessionElicitationSink(sess.ID))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sessionTeam.StopToolSets(context.WithoutCancel(t.Context()))) })
	attachment := sm.AttachRuntime(t.Context(), sess.ID, rt, sess)
	appCtx, cancelApp := context.WithCancel(t.Context())
	t.Cleanup(cancelApp)
	a := app.New(appCtx, rt, sess, app.WithStreamGuard(attachment))
	sourceReady := make(chan struct{})
	attachment.RegisterEventSource(func(ctx context.Context, send func(any)) {
		a.SubscribeReliable(ctx, func(msg tea.Msg) {
			if ev, ok := msg.(runtime.Event); ok {
				send(ev)
			}
		}, app.WithSubscriptionReady(func() { close(sourceReady) }))
	})
	a.Start(appCtx)
	warnings := make(chan *runtime.WarningEvent, 4)
	stopped := make(chan struct{}, 4)
	ready := make(chan struct{})
	go a.SubscribeReliable(appCtx, func(msg tea.Msg) {
		switch event := msg.(type) {
		case *runtime.WarningEvent:
			if event.Message == foregroundBudgetWarningText {
				warnings <- event
			}
		case *runtime.StreamStoppedEvent:
			if event.SessionID == sess.ID {
				stopped <- struct{}{}
			}
		}
	}, app.WithSubscriptionReady(func() { close(ready) }))
	for _, ch := range []<-chan struct{}{sourceReady, ready} {
		budgetReceive(t, ch, 5*time.Second, "App subscription did not start")
	}
	return a, warnings, stopped
}

func TestAPISessionListenAppBackgroundWarningAcrossPOST(t *testing.T) {
	t.Parallel()
	const agentsYAML = warningBudgetDelegated
	for _, localTurn := range []bool{false, true} {
		t.Run(fmt.Sprintf("localTurn=%v", localTurn), func(t *testing.T) {
			t.Parallel()
			sm, requests := newDelegatedBudgetManager(t, agentsYAML)
			sess, err := sm.CreateSession(t.Context(), session.New(session.WithTitle("Detached warning via POST")))
			require.NoError(t, err)
			a, appWarnings, stopped := attachBudgetApp(t, sm, sess)
			runAPIBudgetTurn(t, sm, sess.ID, "root")
			cached, ok := sm.runtimeSessions.Load(sess.ID)
			require.True(t, ok)
			rt := cached.runtime.(*runtime.LocalRuntime)
			stored, err := sm.sessionStore.GetSession(t.Context(), sess.ID)
			require.NoError(t, err)
			require.Empty(t, rt.RunAgent(t.Context(), agenttool.RunParams{AgentName: "child", Task: "do work", ParentSession: stored}).ErrMsg)
			var appWarning *runtime.WarningEvent
			select {
			case appWarning = <-appWarnings:
				require.NotEmpty(t, appWarning.BudgetWarningID)
			case <-time.After(5 * time.Second):
				t.Fatal("App did not receive its warning")
			}
			if localTurn {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				a.Run(ctx, cancel, "local follow-up", nil)
				budgetReceive(t, stopped, 5*time.Second, "App local turn did not finish")
				require.True(t, awaitStreamIdle(cached, 5*time.Second))
				assert.Empty(t, appWarnings, "local App turn must not replay the mirrored warning")
			}
			srv := NewWithManager(sm, "")
			post := func() *httptest.ResponseRecorder {
				rec := serveBudgetPOST(srv.e, t.Context(), sess.ID, "Reply offline")
				return rec
			}
			rec := post()
			require.Equal(t, http.StatusOK, rec.Code)
			require.Contains(t, rec.Body.String(), `"type":"budget_exceeded"`)
			requireBudgetWarningBeforeStop(t, rec.Body.String())
			assert.Equal(t, appWarning.BudgetWarningID, budgetWarningIDFromSSE(t, rec.Body.String(), foregroundBudgetWarningText))
			next := post()
			require.Equal(t, http.StatusOK, next.Code)
			assert.NotContains(t, next.Body.String(), foregroundBudgetWarningText)
			assert.Empty(t, requests)
		})
	}
}

type budgetMirrorRecordingRuntime struct {
	fakeRuntime

	mirroring bool
}

func (r *budgetMirrorRecordingRuntime) SetBackgroundBudgetWarningMirroring(enabled bool) {
	r.mirroring = enabled
}

func TestAttachmentBudgetMirroringRequiresLiveEventSource(t *testing.T) {
	t.Parallel()
	sess := session.New()
	oldRuntime := &budgetMirrorRecordingRuntime{}
	sm := newTestSessionManager(t, sess, oldRuntime)
	old := sm.AttachRuntime(t.Context(), sess.ID, oldRuntime, sess)
	newRuntime := &budgetMirrorRecordingRuntime{}
	current := sm.AttachRuntime(t.Context(), sess.ID, newRuntime, sess)
	assert.False(t, newRuntime.mirroring, "plain attachment is also used without --listen")
	source := func(ctx context.Context, _ func(any)) { <-ctx.Done() }
	old.RegisterEventSource(source)
	assert.False(t, oldRuntime.mirroring)
	assert.False(t, newRuntime.mirroring)
	current.RegisterEventSource(source)
	assert.True(t, newRuntime.mirroring)
	current.Detach()
}

// The wrapper observes, but does not replace, the real runtime stream. The
// controlled downstream read pause models a writer/coalescer that has
// stopped consuming events and lets the test fill the actual runtime buffer.
type pausedBudgetHandoffRuntime struct {
	*runtime.LocalRuntime

	streams atomic.Int32
	raw     chan (<-chan runtime.Event)
	paused  chan struct{}
	resume  chan struct{}
}

func (r *pausedBudgetHandoffRuntime) RunStream(ctx context.Context, sess *session.Session) <-chan runtime.Event {
	in := r.LocalRuntime.RunStream(ctx, sess)
	if r.streams.Add(1) != 2 {
		return in
	}
	r.raw <- in
	out := make(chan runtime.Event)
	go func() {
		defer close(out)
		// The session manager can consume an initial event. Then preserve
		// backpressure without losing any event or changing the buffer.
		if first, ok := <-in; ok {
			out <- first
		}
		close(r.paused)
		<-r.resume
		for event := range in {
			out <- event
		}
	}()
	return out
}

type lateBudgetWarningModel struct {
	provider.Provider

	calls    atomic.Int32
	entered  chan struct{}
	response chan []chat.MessageStreamResponse
}

func (m *lateBudgetWarningModel) CreateChatCompletionStream(ctx context.Context, _ []chat.Message, _ []tools.Tool) (chat.MessageStream, error) {
	if m.calls.Add(1) == 1 {
		return &apiBudgetStream{responses: []chat.MessageStreamResponse{
			{Choices: []chat.MessageStreamChoice{{Delta: chat.MessageDelta{Content: "Initial reply"}}}},
			{Choices: []chat.MessageStreamChoice{{FinishReason: chat.FinishReasonStop}}, Usage: &chat.Usage{InputTokens: 100, OutputTokens: 50}},
		}}, nil
	}
	close(m.entered)
	select {
	case responses := <-m.response:
		return &apiBudgetStream{responses: responses}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

type pausedBudgetHTTPWriter struct {
	*httptest.ResponseRecorder

	stalled chan struct{}
	release chan struct{}
	first   bool
}

func (w *pausedBudgetHTTPWriter) Write(p []byte) (int, error) {
	if !w.first {
		w.first = true
		close(w.stalled)
		<-w.release
		return 0, io.ErrClosedPipe
	}
	return w.ResponseRecorder.Write(p)
}

// Exercise HTTP reconnect with a warning claimed by a detached child after
// the root's final budget gate and before teardown, while the runtime event
// buffer is full and the first POST writer has not accepted its first frame.
func TestAPISessionListenBudgetWarningSurvivesFullRuntimeBuffer(t *testing.T) {
	t.Parallel()
	t.Run("reuse_runtime", func(t *testing.T) { testAPIBudgetWarningFullRuntimeBuffer(t, false) })
	t.Run("fresh_runtime", func(t *testing.T) { testAPIBudgetWarningFullRuntimeBuffer(t, true) })
}

func testAPIBudgetWarningFullRuntimeBuffer(t *testing.T, freshRuntime bool) {
	t.Helper()
	const agentsYAML = `agents:
  root:
    model: offline
    instruction: Reply briefly.
    sub_agents: [child]
  child:
    model: offline
    instruction: Reply briefly.
budget:
  max_tokens: 375
`
	sm, requests := newWarningBudgetManager(t, agentsYAML)
	raw := make(chan (<-chan runtime.Event), 1)
	paused := make(chan struct{})
	resume := make(chan struct{})
	stalled := make(chan struct{})
	release := make(chan struct{})
	entered := make(chan struct{})
	response := make(chan []chat.MessageStreamResponse, 1)
	var model *lateBudgetWarningModel
	sm.factory.newRuntime = func(ctx context.Context, tm *team.Team, opts ...runtime.Opt) (runtime.Runtime, error) {
		for _, name := range []string{"root", "child"} {
			a, err := tm.Agent(name)
			if err != nil {
				return nil, err
			}
			if name == "root" {
				model = &lateBudgetWarningModel{Provider: a.Model(ctx), entered: entered, response: response}
				a.SetModelOverride(model)
			} else {
				a.SetModelOverride(&apiBudgetDelegatingModel{Provider: a.Model(ctx)})
			}
		}
		rt, err := runtime.New(ctx, tm, opts...)
		if err != nil {
			return nil, err
		}
		return &pausedBudgetHandoffRuntime{LocalRuntime: rt.(*runtime.LocalRuntime), raw: raw, paused: paused, resume: resume}, nil
	}
	sess, err := sm.CreateSession(t.Context(), session.New(session.WithTitle("Late warning")))
	require.NoError(t, err)
	_, appWarnings, _ := attachBudgetApp(t, sm, sess)
	first := lastAPIBudgetUsage(t, runAPIBudgetTurn(t, sm, sess.ID, "root"))
	require.EqualValues(t, 150, first.Budgets[0].Tokens)
	rs, ok := sm.runtimeSessions.Load(sess.ID)
	require.True(t, ok)
	rt := rs.runtime.(*pausedBudgetHandoffRuntime)

	srv := NewWithManager(sm, "")
	post := func(ctx context.Context, w http.ResponseWriter) {
		req := budgetPostRequest(ctx, sess.ID, "Reply offline")
		srv.e.ServeHTTP(w, req)
	}
	writer := &pausedBudgetHTTPWriter{ResponseRecorder: httptest.NewRecorder(), stalled: stalled, release: release}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		post(ctx, writer)
	}()
	defer func() {
		cancel()
		select {
		case <-resume:
		default:
			close(resume)
		}
		select {
		case <-release:
		default:
			close(release)
		}
		<-done
	}()
	for _, ch := range []<-chan struct{}{stalled, paused, entered} {
		budgetReceive(t, ch, 5*time.Second, "POST did not reach the blocked writer, paused handoff and final model")
	}
	stream := budgetReceive(t, raw, 5*time.Second, "could not observe the real runtime buffer")

	// The foreground checked 150 < 80% of 375 before entering the
	// gated provider. Two real detached child turns now claim the warning
	// at 300 tokens and exhaust the budget, independent of the POST writer.
	for range 2 {
		require.Empty(t, rt.RunAgent(t.Context(), agenttool.RunParams{
			AgentName: "child", Task: "finish", ParentSession: sess,
		}).ErrMsg)
	}
	var warning *runtime.WarningEvent
	select {
	case warning = <-appWarnings:
		require.NotEmpty(t, warning.BudgetWarningID)
	case <-time.After(5 * time.Second):
		t.Fatal("the App did not receive the mirrored background warning")
	}
	// A successful text response emits one content delta followed by
	// budget usage, message added, and token usage. Fill the remaining
	// slots with reasoning deltas so the real channel is exactly full
	// when the root reaches the teardown's bounded handoff.
	n := cap(stream) - len(stream) - 4
	require.Positive(t, n)
	responses := make([]chat.MessageStreamResponse, 0, n+2)
	for range n {
		responses = append(responses, chat.MessageStreamResponse{Choices: []chat.MessageStreamChoice{{Delta: chat.MessageDelta{ReasoningContent: "reasoning "}}}})
	}
	responses = append(responses,
		chat.MessageStreamResponse{Choices: []chat.MessageStreamChoice{{Delta: chat.MessageDelta{Content: "reply\n"}}}},
		chat.MessageStreamResponse{Choices: []chat.MessageStreamChoice{{FinishReason: chat.FinishReasonStop}}, Usage: &chat.Usage{InputTokens: 100, CachedInputTokens: 1, OutputTokens: 49}},
	)
	response <- responses
	require.Eventually(t, func() bool {
		return len(stream) == cap(stream) && !slices.ContainsFunc(rt.LiveSessions(t.Context(), nil), func(row runtime.LiveSession) bool {
			return row.SessionID == sess.ID
		})
	}, 5*time.Second, time.Millisecond, "runtime must finish its body with a full buffer")

	// The native runtime allows five seconds for bounded teardown emission.
	// Keep the writer and handoff paused past the delivery deadline.
	<-time.After(6 * time.Second)
	require.Len(t, stream, cap(stream))
	cancel()
	close(resume)
	close(release)
	<-done
	require.True(t, awaitStreamIdle(rs, 5*time.Second))

	if freshRuntime {
		(&RuntimeAttachment{sm: sm, coord: sm.attachmentCoord(), sessionID: sess.ID, rs: rs}).Detach()
		require.Eventually(t, func() bool { _, ok := sm.runtimeSessions.Load(sess.ID); return !ok }, 5*time.Second, time.Millisecond)
		t.Cleanup(func() {
			require.NoError(t, rt.Close())
		})
		sm.factory.newRuntime = func(ctx context.Context, tm *team.Team, opts ...runtime.Opt) (runtime.Runtime, error) {
			a, err := tm.Agent("root")
			if err != nil {
				return nil, err
			}
			a.SetModelOverride(&tinyBudgetModel{Provider: a.Model(ctx)})
			return runtime.New(ctx, tm, opts...)
		}
	}
	next := httptest.NewRecorder()
	post(t.Context(), next)
	require.Equal(t, http.StatusOK, next.Code)
	body := next.Body.String()
	require.Equal(t, 1, strings.Count(body, foregroundBudgetWarningText), body)
	assert.Equal(t, warning.BudgetWarningID, budgetWarningIDFromSSE(t, body, foregroundBudgetWarningText))
	if !freshRuntime {
		require.Contains(t, body, `"type":"budget_exceeded"`)
		assert.Less(t, strings.Index(body, foregroundBudgetWarningText), strings.Index(body, `"type":"budget_exceeded"`))
	}
	last := httptest.NewRecorder()
	post(t.Context(), last)
	if !freshRuntime {
		assert.Contains(t, last.Body.String(), `"type":"budget_exceeded"`)
	}
	assert.NotContains(t, last.Body.String(), foregroundBudgetWarningText)
	assert.EqualValues(t, 2, model.calls.Load())
	assert.Empty(t, requests)
}

// An automatic recall uses the same cached budget as POST but writes its
// foreground events to the GET log. A POST-only client must not lose the
// one-time warning just because that automatic foreground turn claimed it.
func TestAPISessionForegroundBudgetWarningAfterRecall(t *testing.T) {
	t.Parallel()
	const agentsYAML = warningBudgetSingle
	sm, requests := newWarningBudgetManager(t, agentsYAML)
	var model *apiBudgetDelegatingModel
	sm.factory.newRuntime = func(ctx context.Context, tm *team.Team, opts ...runtime.Opt) (runtime.Runtime, error) {
		a, err := tm.Agent("root")
		if err != nil {
			return nil, err
		}
		model = &apiBudgetDelegatingModel{Provider: a.Model(ctx)}
		a.SetModelOverride(model)
		return runtime.New(ctx, tm, opts...)
	}
	sess, err := sm.CreateSession(t.Context(), session.New(session.WithTitle("Recall budget warning")))
	require.NoError(t, err)
	first := lastAPIBudgetUsage(t, runAPIBudgetTurn(t, sm, sess.ID, "root"))
	require.EqualValues(t, 150, first.Budgets[0].Tokens)
	rs, ok := sm.runtimeSessions.Load(sess.ID)
	require.True(t, ok)
	require.NoError(t, sm.recallSession(t.Context(), sess.ID, runtime.QueuedMessage{Content: "wake up"}))
	require.True(t, awaitStreamIdle(rs, 5*time.Second))
	require.EqualValues(t, 2, model.calls.Load())

	last, ok := sm.LastEventSeq(sess.ID)
	require.True(t, ok)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var logged []*runtime.WarningEvent
	require.True(t, sm.StreamEvents(ctx, sess.ID, nil, func(seq uint64, event any) {
		if w, ok := event.(*runtime.WarningEvent); ok && w.Message == foregroundBudgetWarningText {
			logged = append(logged, w)
		}
		if seq == last {
			cancel()
		}
	}))
	require.Len(t, logged, 1, "GET still observes the recall's warning")

	srv := NewWithManager(sm, "")
	post := func() string {
		rec := serveBudgetPOST(srv.e, t.Context(), sess.ID, "Reply offline")
		require.Equal(t, http.StatusOK, rec.Code)
		return rec.Body.String()
	}
	body := post()
	require.Contains(t, body, `"type":"budget_exceeded"`)
	requireBudgetWarningBeforeStop(t, body)
	require.NotEmpty(t, logged[0].BudgetWarningID)
	assert.Equal(t, logged[0].BudgetWarningID, budgetWarningIDFromSSE(t, body, foregroundBudgetWarningText))
	body = post()
	assert.Contains(t, body, `"type":"budget_exceeded"`)
	assert.NotContains(t, body, foregroundBudgetWarningText)
	assert.EqualValues(t, 2, model.calls.Load())
	assert.Empty(t, requests)
}

func TestRunSessionNativeBudgetWarning(t *testing.T) {
	t.Parallel()
	const agentsYAML = warningBudgetSingle
	sm, _ := newWarningBudgetManager(t, agentsYAML)
	sess, err := sm.CreateSession(t.Context(), session.New(session.WithTitle("native warning")))
	require.NoError(t, err)
	first := lastAPIBudgetUsage(t, runAPIBudgetTurn(t, sm, sess.ID, "root"))
	require.EqualValues(t, 150, first.Budgets[0].Tokens)
	warnings := 0
	for _, event := range runAPIBudgetTurn(t, sm, sess.ID, "root") {
		if w, ok := event.(*runtime.WarningEvent); ok && w.Message == foregroundBudgetWarningText {
			warnings++
		}
	}
	require.Equal(t, 1, warnings, "native direct consumer still receives its own warning")
	stop := runAPIBudgetTurn(t, sm, sess.ID, "root")
	requireAPIBudgetStop(t, stop, "root", "run", "max_tokens")
	assert.False(t, slices.ContainsFunc(stop, func(event runtime.Event) bool {
		w, ok := event.(*runtime.WarningEvent)
		return ok && w.Message == foregroundBudgetWarningText
	}))
}
