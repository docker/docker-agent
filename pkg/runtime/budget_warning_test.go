package runtime

import (
	"context"
	"math"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/hooks"
	"github.com/docker/docker-agent/pkg/model/provider/providerutil"
	"github.com/docker/docker-agent/pkg/modelsdev"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/team"
	"github.com/docker/docker-agent/pkg/telemetry/genai"
	"github.com/docker/docker-agent/pkg/tools"
	agenttool "github.com/docker/docker-agent/pkg/tools/builtin/agent"
)

type budgetObservingProvider struct {
	soRecordingProvider

	flags []bool
}

func (p *budgetObservingProvider) CreateChatCompletionStream(ctx context.Context, msgs []chat.Message, ts []tools.Tool) (chat.MessageStream, error) {
	p.flags = append(p.flags, providerutil.BudgetWarning(ctx))
	return p.soRecordingProvider.CreateChatCompletionStream(ctx, msgs, ts)
}

func TestRunStreamBudgetWarningIsTransient(t *testing.T) {
	tests := []struct {
		name   string
		path   string
		config latest.BudgetConfig
		price  float64
		named  bool
	}{
		{name: "cost", path: "budget.max_cost", config: latest.BudgetConfig{MaxCost: 0.05}, price: 500},
		{name: "cost_decimal", path: "budget.max_cost", config: latest.BudgetConfig{MaxCost: 0.07}, price: 700},
		{name: "tokens", path: "budgets.work.max_tokens", config: latest.BudgetConfig{MaxTokens: 100}, named: true},
		{name: "time", path: "budget.max_time", config: latest.BudgetConfig{MaxTime: latest.Duration{Duration: 100 * time.Second}}},
	}
	for _, mode := range []struct {
		name   string
		stable bool
	}{{"legacy", false}, {"stable", true}} {
		for _, tc := range tests {
			t.Run(mode.name+"/"+tc.name, func(t *testing.T) {
				promptGuardMode(t, mode.stable)

				const instruction = "Complete the user's task."
				var elapsed atomic.Int64
				prov := &budgetObservingProvider{soRecordingProvider: soRecordingProvider{queueProvider: queueProvider{id: "test/model"}}}
				for _, increment := range []int64{79, 1, 1, 19} {
					prov.streams = append(prov.streams, &hookStream{
						mockStream: newStreamBuilder().AddContent("reply").AddStopWithUsage(increment, 0).Build(),
						onStop:     func() { elapsed.Add(increment * int64(time.Second)) },
					})
				}
				root := agent.New("root", instruction, agent.WithModel(prov), agent.WithNumHistoryItems(2), agent.WithAddEnvironmentInfo(true))
				opts := []Opt{
					WithClock(func() time.Time { return budgetEpoch.Add(time.Duration(elapsed.Load())) }),
					WithSessionCompaction(false),
					WithModelStore(mockModelStoreWithCostAndLimit{limit: 100_000, cost: modelsdev.Cost{Input: tc.price}}),
				}
				if tc.named {
					opts = append(opts, WithNamedBudgets(map[string]latest.BudgetConfig{"work": tc.config}, map[string][]string{"root": {"work"}}))
				} else {
					opts = append(opts, WithBudget(&tc.config))
				}
				rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root)), opts...)
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, rt.Close()) })
				sess := session.New(session.WithTitle("Budget test"))

				var warnings []*WarningEvent
				var lastEvents []Event
				for range 5 {
					sess.AddMessage(session.UserMessage("continue"))
					lastEvents = runAndCollect(t, rt, sess)
					require.Empty(t, errorEvents(lastEvents))
					for _, event := range lastEvents {
						if warning, ok := event.(*WarningEvent); ok && strings.Contains(warning.Message, tc.path) {
							warnings = append(warnings, warning)
						}
					}
				}

				calls, _ := prov.calls()
				require.Len(t, calls, 4, "100% still disallows a fifth provider call")
				var stopped []*BudgetExceededEvent
				for _, event := range lastEvents {
					if stop, ok := event.(*BudgetExceededEvent); ok {
						stopped = append(stopped, stop)
					}
				}
				require.Len(t, stopped, 1)
				assert.Equal(t, tc.path, stopped[0].ConfigPath)

				var prefix []chat.Message
				for i, messages := range calls {
					notices := slices.DeleteFunc(slices.Clone(messages), func(message chat.Message) bool {
						return !strings.Contains(message.Content, tc.path)
					})
					assert.Empty(t, notices, "normal input messages must never include budget text")
					assert.Equal(t, i == 2, prov.flags[i], "advisory signal is scoped to one model turn")

					systems := slices.DeleteFunc(slices.Clone(messages), func(message chat.Message) bool {
						return message.Role != chat.MessageRoleSystem || strings.Contains(message.Content, tc.path)
					})
					if i == 0 {
						require.NotEmpty(t, systems)
						assert.Contains(t, systems[0].Content, instruction)
						prefix = systems
					} else {
						assert.Equal(t, prefix, systems, "existing system instructions and cache markers must not change")
					}
				}
				if assert.Len(t, warnings, 1, "one user-facing warning") {
					assert.Equal(t, sess.ID, warnings[0].SessionID)
					assert.Equal(t, "root", warnings[0].AgentName)
				}
				for _, entry := range sess.GetAllMessages() {
					if entry.Message.Role == chat.MessageRoleSystem {
						assert.NotContains(t, entry.Message.Content, tc.path)
					}
				}
				assert.False(t, slices.ContainsFunc(sess.GetMessages(root), func(msg chat.Message) bool {
					return msg.Role == chat.MessageRoleSystem && strings.Contains(msg.Content, tc.path)
				}), "the warning is not assembled from persisted instruction context")
			})
		}
	}
}

func TestRunStreamBudgetWarningRespectsNamedScopeAndWholeTokens(t *testing.T) {
	t.Parallel()

	const limitPath = "budgets.work.max_tokens"
	primary := &budgetObservingProvider{soRecordingProvider: soRecordingProvider{queueProvider: queueProvider{id: "test/primary"}}}
	for _, tokens := range []int64{4, 1, 1} {
		primary.streams = append(primary.streams, newStreamBuilder().AddContent("root reply").AddStopWithUsage(tokens, 0).Build())
	}
	workerModel := &budgetObservingProvider{soRecordingProvider: soRecordingProvider{queueProvider: queueProvider{id: "test/worker", streams: []chat.MessageStream{
		newStreamBuilder().AddContent("worker reply").AddStopWithUsage(1, 0).Build(),
	}}}}
	root := agent.New("root", "Root agent", agent.WithModel(primary))
	worker := agent.New("worker", "Worker agent", agent.WithModel(workerModel))
	rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root, worker)),
		WithSessionCompaction(false), WithModelStore(mockModelStore{}),
		WithNamedBudgets(map[string]latest.BudgetConfig{"work": {MaxTokens: 6}}, map[string][]string{"root": {"work"}}))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, rt.Close()) })

	rootSession := session.New(session.WithTitle("Root task"))
	workerSession := session.New(session.WithTitle("Worker task"), session.WithAgentName("worker"))
	for _, step := range []struct {
		sess        *session.Session
		wantWarning bool
	}{{rootSession, false}, {rootSession, false}, {workerSession, false}, {rootSession, true}} {
		step.sess.AddMessage(session.UserMessage("continue"))
		events := runAndCollect(t, rt, step.sess)
		require.Empty(t, errorEvents(events))
		gotWarning := slices.ContainsFunc(events, func(event Event) bool {
			warning, ok := event.(*WarningEvent)
			return ok && strings.Contains(warning.Message, limitPath)
		})
		assert.Equal(t, step.wantWarning, gotWarning)
	}
	rootCalls, _ := primary.calls()
	require.Len(t, rootCalls, 3)
	workerCalls, _ := workerModel.calls()
	require.Len(t, workerCalls, 1)
	assert.Equal(t, []bool{false, false, true}, primary.flags)
	assert.Equal(t, []bool{false}, workerModel.flags)
}

func TestRunStreamBudgetWarningPreservesBeforeLLMHook(t *testing.T) {
	t.Parallel()
	const hookName = "budget-warning-before-llm"
	prov := &budgetObservingProvider{soRecordingProvider: soRecordingProvider{queueProvider: queueProvider{id: "test/model", streams: []chat.MessageStream{
		newStreamBuilder().AddContent("reply").AddStopWithUsage(80, 0).Build(),
		newStreamBuilder().AddContent("reply").AddStopWithUsage(1, 0).Build(),
	}}}}
	root := agent.New("root", "test", agent.WithModel(prov), agent.WithHooks(&latest.HooksConfig{
		BeforeLLMCall: []latest.HookDefinition{{Type: "builtin", Command: hookName}},
	}))
	rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root)), WithBudget(&latest.BudgetConfig{MaxTokens: 100}), WithSessionCompaction(false), WithModelStore(mockModelStore{}))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, rt.Close()) })

	var calls atomic.Int64
	require.NoError(t, rt.hooksRegistry.RegisterBuiltin(hookName, func(_ context.Context, _ *hooks.Input, _ []string) (*hooks.Output, error) {
		calls.Add(1)
		return nil, nil
	}))
	sess := session.New(session.WithTitle("Budget test"))
	for i := range 2 {
		sess.AddMessage(session.UserMessage("continue"))
		events := runAndCollect(t, rt, sess)
		require.Empty(t, errorEvents(events))
		warned := slices.ContainsFunc(events, func(event Event) bool {
			warning, ok := event.(*WarningEvent)
			return ok && strings.Contains(warning.Message, "budget.max_tokens")
		})
		assert.Equal(t, i == 1, warned)
	}
	assert.Equal(t, int64(2), calls.Load())
	assert.Equal(t, []bool{false, false}, prov.flags, "do not add native request instructions outside a configured before_llm_call hook")
}

func TestBudgetCostWarningThresholdRounding(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		max  float64
		used float64
		want bool
	}{
		{"five cents below", .05, .0395, false},
		{"five cents exact", .05, .04, true},
		{"seven cents below", .07, .0553, false},
		{"seven cents exact", .07, .056, true},
		{"fifty-five cents below", .55, .4345, false},
		{"fifty-five cents exact", .55, .44, true},
		{"one dollar five cents below", 1.05, .8295, false},
		{"one dollar five cents exact", 1.05, .84, true},
		{"one representable step below", 1.25, math.Nextafter(1.0, 0), true},
		{"two representable steps below", 1.25, math.Nextafter(math.Nextafter(1.0, 0), 0), false},
		{"zero spend", 1.25, 0, false},
		{"subnormal half", 2 * math.SmallestNonzeroFloat64, math.SmallestNonzeroFloat64, false},
		{"hard stop instead of warning", .07, .07, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tracker := newBudgetTracker(&latest.BudgetConfig{MaxCost: tc.max})
			tracker.record("root", nil, &tc.used, 0)
			warned := tracker.takeWarningLimits()
			if tc.want {
				assert.Equal(t, []budgetLimit{budgetLimitCost}, warned)
				assert.Empty(t, tracker.takeWarningLimits())
			} else {
				assert.Empty(t, warned)
			}
		})
	}
}

func TestBudgetWarningCompactionFirst(t *testing.T) {
	t.Parallel()
	primary := &queueProvider{id: "test/primary", streams: []chat.MessageStream{
		newStreamBuilder().AddContent("initial reply").AddStopWithUsage(80, 0).Build(),
	}}
	summary := &queueProvider{id: "test/summary", streams: []chat.MessageStream{
		newStreamBuilder().AddContent("summary").AddStopWithUsage(20, 0).Build(),
	}}
	root := agent.New("root", "test", agent.WithModel(primary), agent.WithCompactionModel(summary))
	rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root)), WithSessionCompaction(false), WithBudget(&latest.BudgetConfig{MaxTokens: 100}), WithModelStore(mockModelStoreWithCostAndLimit{limit: 100_000}))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, rt.Close()) })
	sess := session.New(session.WithTitle("Budget test"), session.WithUserMessage("hi"))
	require.Empty(t, budgetWarnings(runAndCollect(t, rt, sess)))
	sink := &collectSink{}
	rt.Summarize(t.Context(), sess, "", sink)
	warnings := budgetWarnings(sink.events)
	if assert.Len(t, warnings, 1) {
		assert.Equal(t, sess.ID, warnings[0].SessionID)
	}
	sess.AddMessage(session.UserMessage("continue"))
	events := runAndCollect(t, rt, sess)
	assert.Empty(t, budgetWarnings(events))
	assert.True(t, slices.ContainsFunc(events, func(event Event) bool { _, ok := event.(*BudgetExceededEvent); return ok }))
	assert.Empty(t, primary.streams)
	assert.Empty(t, summary.streams)
}

func TestBudgetWarningBackgroundFirst(t *testing.T) {
	t.Parallel()
	for _, callback := range []bool{false, true} {
		name := "foreground stream"
		if callback {
			name = "background callback"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			primary := &queueProvider{id: "test/primary", streams: []chat.MessageStream{
				newStreamBuilder().AddContent("initial reply").AddStopWithUsage(80, 0).Build(),
			}}
			workerModel := &queueProvider{id: "test/worker", streams: []chat.MessageStream{
				newStreamBuilder().AddContent("worker reply").AddStopWithUsage(20, 0).Build(),
			}}
			worker := agent.New("worker", "Worker", agent.WithModel(workerModel))
			root := agent.New("root", "Root", agent.WithModel(primary), agent.WithSubAgents(worker))
			rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root, worker)), WithSessionCompaction(false), WithBudget(&latest.BudgetConfig{MaxTokens: 100}), WithModelStore(mockModelStoreWithCostAndLimit{limit: 100_000}))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, rt.Close()) })
			sess := session.New(session.WithTitle("Budget test"), session.WithUserMessage("hi"))
			require.Empty(t, budgetWarnings(runAndCollect(t, rt, sess)))
			var forwarded []Event
			if callback {
				rt.OnBackgroundBudgetWarning(func(_ context.Context, warning *WarningEvent) { forwarded = append(forwarded, warning) })
			}
			result := rt.RunAgent(t.Context(), agenttool.RunParams{AgentName: "worker", Task: "do work", ParentSession: sess})
			require.Empty(t, result.ErrMsg)
			sess.AddMessage(session.UserMessage("continue"))
			events := runAndCollect(t, rt, sess)
			var warnings []*WarningEvent
			if callback {
				warnings = budgetWarnings(forwarded)
				assert.Empty(t, budgetWarnings(events))
			} else {
				warnings = budgetWarnings(events)
			}
			if assert.Len(t, warnings, 1) {
				assert.Equal(t, sess.ID, warnings[0].SessionID)
			}
			assert.True(t, slices.ContainsFunc(events, func(event Event) bool { _, ok := event.(*BudgetExceededEvent); return ok }))
			assert.Empty(t, primary.streams)
			assert.Empty(t, workerModel.streams)
		})
	}
}

func budgetWarnings(events []Event) []*WarningEvent {
	var warnings []*WarningEvent
	for _, event := range events {
		if warning, ok := event.(*WarningEvent); ok && strings.Contains(warning.Message, "budget.max_tokens") {
			warnings = append(warnings, warning)
		}
	}
	return warnings
}

func TestBudgetWarningFilteredBackgroundCallback(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"acp usage", "agui closure"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			primary := &queueProvider{id: "test/primary", streams: []chat.MessageStream{
				newStreamBuilder().AddContent("initial reply").AddStopWithUsage(80, 0).Build(),
			}}
			workerModel := &queueProvider{id: "test/worker", streams: []chat.MessageStream{
				newStreamBuilder().AddContent("worker reply").AddStopWithUsage(20, 0).Build(),
			}}
			worker := agent.New("worker", "Worker", agent.WithModel(workerModel))
			root := agent.New("root", "Root", agent.WithModel(primary), agent.WithSubAgents(worker))
			rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root, worker)), WithSessionCompaction(false), WithBudget(&latest.BudgetConfig{MaxTokens: 100}), WithModelStore(mockModelStoreWithCostAndLimit{limit: 100_000}))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, rt.Close()) })
			sess := session.New(session.WithTitle("Budget test"), session.WithUserMessage("hi"))
			require.Empty(t, budgetWarnings(runAndCollect(t, rt, sess)))
			var retained []Event
			// These are the event-type filters in ACP retainUsage and AG-UI onClosed.
			rt.OnBackgroundEvent(func(event Event) {
				if kind == "acp usage" {
					if _, ok := event.(*TokenUsageEvent); ok {
						retained = append(retained, event)
					}
				} else if _, ok := event.(*ElicitationClosedEvent); ok {
					retained = append(retained, event)
				}
			})
			require.Empty(t, rt.RunAgent(t.Context(), agenttool.RunParams{AgentName: "worker", Task: "do work", ParentSession: sess}).ErrMsg)
			sess.AddMessage(session.UserMessage("continue"))
			events := runAndCollect(t, rt, sess)
			assert.Empty(t, budgetWarnings(retained))
			warnings := budgetWarnings(events)
			if assert.Len(t, warnings, 1) {
				assert.Equal(t, sess.ID, warnings[0].SessionID)
			}
			assert.True(t, slices.ContainsFunc(events, func(event Event) bool { _, ok := event.(*BudgetExceededEvent); return ok }))
		})
	}
}

func TestBudgetWarningBeforeBackgroundCollector(t *testing.T) {
	t.Parallel()
	primary := &queueProvider{id: "test/primary", streams: []chat.MessageStream{newStreamBuilder().AddContent("initial reply").AddStopWithUsage(79, 0).Build()}}
	workerModel := &queueProvider{id: "test/worker", streams: []chat.MessageStream{
		newStreamBuilder().AddToolCallName("call1", "unknown_tool").AddToolCallArguments("call1", "{}").AddToolCallStopWithUsage(1, 0).Build(),
		newStreamBuilder().AddContent("worker reply").AddStopWithUsage(20, 0).Build(),
	}}
	worker := agent.New("worker", "Worker", agent.WithModel(workerModel))
	root := agent.New("root", "Root", agent.WithModel(primary), agent.WithSubAgents(worker))
	rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root, worker)), WithSessionCompaction(false), WithBudget(&latest.BudgetConfig{MaxTokens: 100}), WithModelStore(mockModelStoreWithCostAndLimit{limit: 100_000}))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, rt.Close()) })
	sess := session.New(session.WithTitle("Budget test"), session.WithUserMessage("hi"))
	require.Empty(t, budgetWarnings(runAndCollect(t, rt, sess)))
	collectorBlocked := make(chan struct{})
	releaseCollector := make(chan struct{})
	var blockOnce sync.Once
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseCollector) }) }
	defer release()
	rt.OnBackgroundEvent(func(event Event) {
		if _, ok := event.(*TokenUsageEvent); ok {
			blockOnce.Do(func() { close(collectorBlocked); <-releaseCollector })
		}
	})
	done := make(chan *agenttool.RunResult, 1)
	go func() {
		done <- rt.RunAgent(t.Context(), agenttool.RunParams{AgentName: "worker", Task: "do work", ParentSession: sess})
	}()
	select {
	case <-collectorBlocked:
	case <-time.After(10 * time.Second):
		t.Fatal("collector did not block")
	}
	require.Eventually(t, func() bool { return rt.currentBudget().trackers[runBudgetName].snapshot().Tokens == 100 }, 10*time.Second, 10*time.Millisecond, "background model completes while collector is blocked before delivering its warning")
	sess.AddMessage(session.UserMessage("continue"))
	events := runAndCollect(t, rt, sess)
	warnings := budgetWarnings(events)
	if assert.Len(t, warnings, 1) {
		assert.Equal(t, sess.ID, warnings[0].SessionID)
	}
	assert.True(t, slices.ContainsFunc(events, func(event Event) bool { _, ok := event.(*BudgetExceededEvent); return ok }))
	release()
	select {
	case result := <-done:
		require.Empty(t, result.ErrMsg)
	case <-time.After(10 * time.Second):
		t.Fatal("child did not finish")
	}
	sess.AddMessage(session.UserMessage("continue again"))
	assert.Empty(t, budgetWarnings(runAndCollect(t, rt, sess)), "collector cannot duplicate already delivered warning")
}

// The CLI --exec consumer has one foreground stream and no detached callback.
// Let a real asynchronous run_background_agent take the threshold while the
// foreground's final model call is in flight, then finish without another turn.
func TestBudgetWarningSingleForegroundStream(t *testing.T) {
	t.Parallel()
	tracer, spans := newSpanRecorder(t)
	rootStarted := make(chan struct{})
	releaseRoot := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseRoot) }) }
	defer release()
	rootModel := &stepProvider{id: "test/root", steps: []providerStep{
		{stream: newStreamBuilder().AddToolCallName("dispatch", agenttool.ToolNameRunBackgroundAgent).AddToolCallArguments("dispatch", `{"agent":"worker","task":"work"}`).AddToolCallStopWithUsage(79, 0).Build()},
		{started: rootStarted, release: releaseRoot, stream: newStreamBuilder().AddContent("foreground reply").AddStopWithUsage(0, 0).Build()},
	}}
	workerModel := &stepProvider{id: "test/worker", steps: []providerStep{
		{release: rootStarted, stream: newStreamBuilder().AddToolCallName("call1", "unknown_tool").AddToolCallArguments("call1", "{}").AddToolCallStopWithUsage(1, 0).Build()},
		{stream: newStreamBuilder().AddContent("worker reply").AddStopWithUsage(20, 0).Build()},
	}}
	worker := agent.New("worker", "Worker", agent.WithModel(workerModel))
	root := agent.New("root", "Root", agent.WithModel(rootModel), agent.WithSubAgents(worker), agent.WithToolSets(agenttool.New()))
	rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root, worker)), WithSessionCompaction(false), WithBudget(&latest.BudgetConfig{MaxTokens: 100}), WithModelStore(mockModelStoreWithCostAndLimit{limit: 100_000}), WithTracer(tracer))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, rt.Close()) })
	sess := session.New(session.WithTitle("Budget test"), session.WithUserMessage("start"), session.WithToolsApproved(true))
	eventsDone := make(chan []Event, 1)
	go func() {
		var events []Event
		for event := range rt.RunStream(t.Context(), sess) {
			events = append(events, event)
		}
		eventsDone <- events
	}()
	select {
	case <-rootStarted:
	case <-time.After(10 * time.Second):
		t.Fatal("foreground model did not start")
	}
	require.Eventually(t, func() bool { return rt.currentBudget().trackers[runBudgetName].snapshot().Tokens == 100 }, 10*time.Second, 10*time.Millisecond, "background spent 100 before the final foreground turn ends")
	release()
	var events []Event
	select {
	case events = <-eventsDone:
	case <-time.After(10 * time.Second):
		t.Fatal("foreground stream did not finish")
	}
	warnings := budgetWarnings(events)
	if assert.Len(t, warnings, 1) {
		assert.Equal(t, sess.ID, warnings[0].SessionID)
	}
	require.NotEmpty(t, events)
	_, stopped := events[len(events)-1].(*StreamStoppedEvent)
	assert.True(t, stopped, "warning arrives before the terminal event, with no next stream")

	rootRun := spans().named(t, "invoke_agent root")
	input, _ := spanAttr(rootRun, genai.AttrUsageInputTokens)
	assert.Equal(t, int64(79), input.AsInt64())
	finish, _ := spanAttr(rootRun, genai.AttrResponseFinishReasons)
	assert.Equal(t, []string{"stop"}, finish.AsStringSlice())
}
