package runtime

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/model/provider"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/team"
	"github.com/docker/docker-agent/pkg/tools"
	agenttool "github.com/docker/docker-agent/pkg/tools/builtin/agent"
)

func TestBudgetWarningLocalCallbackBeforeHardStop(t *testing.T) {
	for _, mirrored := range []bool{false, true} {
		t.Run(fmt.Sprintf("mirrored=%v", mirrored), func(t *testing.T) {
			testBudgetWarningLocalCallbackBeforeHardStop(t, mirrored)
		})
	}
}

func testBudgetWarningLocalCallbackBeforeHardStop(t *testing.T, mirrored bool) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		primary := &queueProvider{id: "test/root", streams: []chat.MessageStream{newStreamBuilder().AddContent("initial").AddStopWithUsage(80, 0).Build()}}
		workers := &stepProvider{id: "test/worker", steps: []providerStep{
			{stream: newStreamBuilder().AddContent("worker").AddStopWithUsage(20, 0).Build()},
			{stream: newStreamBuilder().AddContent("worker").AddStopWithUsage(1, 0).Build()},
		}}
		worker := agent.New("worker", "worker", agent.WithModel(workers))
		root := agent.New("root", "root", agent.WithModel(primary), agent.WithSubAgents(worker))
		rt, err := NewLocalRuntime(ctx, team.New(team.WithAgents(root, worker)), WithSessionCompaction(false), WithBudget(&latest.BudgetConfig{MaxTokens: 100}), WithModelStore(mockModelStoreWithCostAndLimit{limit: 100000}))
		require.NoError(t, err)
		defer func() { require.NoError(t, rt.Close()) }()
		sess := session.New(session.WithTitle("budget callback"), session.WithUserMessage("go"))
		require.Empty(t, budgetWarnings(runAndCollect(t, rt, sess)))
		entered, release := make(chan struct{}), make(chan struct{})
		unblock := sync.OnceFunc(func() { close(release) })
		defer unblock()
		var mu sync.Mutex
		var events []Event
		record := func(e Event) {
			mu.Lock()
			defer mu.Unlock()
			events = append(events, e)
		}
		rt.OnBackgroundBudgetWarning(func(_ context.Context, w *WarningEvent) bool { close(entered); <-release; record(w); return true })
		rt.SetBackgroundBudgetWarningMirroring(mirrored)
		claimant := make(chan struct{})
		go func() {
			defer close(claimant)
			rt.RunAgent(ctx, agenttool.RunParams{AgentName: "worker", Task: "claim", ParentSession: sess})
		}()
		<-entered
		require.Empty(t, rt.RunAgent(ctx, agenttool.RunParams{AgentName: "worker", Task: "spend", ParentSession: sess}).ErrMsg)
		require.NotNil(t, rt.currentBudget().exceededFor(root.Name()))
		sess.AddMessage(session.UserMessage("continue"))
		stopped := make(chan struct{})
		go func() {
			defer close(stopped)
			for e := range rt.RunStream(ctx, sess) {
				record(e)
			}
		}()
		synctest.Wait()
		mu.Lock()
		_, stop := warningStopIndices(events)
		mu.Unlock()
		if stop >= 0 {
			t.Error("local hard stop overtook the unaccepted callback")
		}
		unblock()
		<-claimant
		<-stopped
		w, stop := warningStopIndices(events)
		t.Logf("warning=%d hardstop=%d", w, stop)
		require.Len(t, budgetWarnings(events), 1)
		require.GreaterOrEqual(t, w, 0)
		require.GreaterOrEqual(t, stop, 0)
		require.Less(t, w, stop)
	})
}

type liveNativeBudgetModel struct {
	*mockCompactor

	stream *stepProvider
}

func (m *liveNativeBudgetModel) CreateChatCompletionStream(ctx context.Context, msg []chat.Message, ts []tools.Tool) (chat.MessageStream, error) {
	return m.stream.CreateChatCompletionStream(ctx, msg, ts)
}

func TestBudgetWarningLiveManualCompactionPreservesPOST(t *testing.T) {
	for _, native := range []bool{false, true} {
		for _, mode := range []struct {
			name     string
			api, aux bool
		}{{"post_aux", true, true}, {"local_nil", false, false}, {"local_aux", false, true}} {
			t.Run(fmt.Sprintf("%v_%s", native, mode.name), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					ctx := t.Context()
					if mode.api {
						ctx = WithBudgetWarningMirrors(ctx)
					}
					started, release := make(chan struct{}), make(chan struct{})
					primary := &stepProvider{id: "test/primary", steps: []providerStep{
						{stream: newStreamBuilder().AddToolCallName("call_1", "unknown_tool").AddToolCallArguments("call_1", "{}").AddToolCallStopWithUsage(80, 0).Build(), started: started, release: release},
					}}
					var model provider.Provider = primary
					summary := &queueProvider{id: "test/summary", streams: []chat.MessageStream{newStreamBuilder().AddContent("compact summary").AddStopWithUsage(20, 0).Build()}}
					opts := []agent.Opt{}
					if native {
						result := nativeResult()
						result.Usage = chat.Usage{InputTokens: 20}
						model = &liveNativeBudgetModel{mockCompactor: &mockCompactor{id: "anthropic/claude-test", opts: nativeOpts, result: result}, stream: primary}
					} else {
						opts = append(opts, agent.WithCompactionModel(summary))
					}
					opts = append(opts, agent.WithModel(model))
					root := agent.New("root", "root", opts...)
					rt, err := NewLocalRuntime(ctx, team.New(team.WithAgents(root)), WithSessionCompaction(false), WithBudget(&latest.BudgetConfig{MaxTokens: 100}), WithModelStore(mockModelStoreWithCostAndLimit{limit: 100000}))
					require.NoError(t, err)
					defer func() { require.NoError(t, rt.Close()) }()
					sess := session.New(session.WithTitle("manual compaction"), session.WithUserMessage("go"))
					stream := rt.RunStream(ctx, sess)
					waitClosed(t, started, "first model call")
					aux := make(chan Event, 64)
					var requestSink EventSink
					if mode.aux {
						requestSink = NewChannelSink(aux)
					}
					require.NoError(t, rt.CompactLiveSession(ctx, sess.ID, "", requestSink))
					close(release)
					var events, auxEvents []Event
					for e := range stream {
						events = append(events, e)
					}
					close(aux)
					for e := range aux {
						auxEvents = append(auxEvents, e)
					}
					require.EqualValues(t, 100, rt.currentBudget().trackers[runBudgetName].snapshot().Tokens)
					w, stop := warningStopIndices(events)
					t.Logf("owning warning=%d hardstop=%d auxiliary warnings=%d", w, stop, len(budgetWarnings(auxEvents)))
					auxWarnings, ownerWarnings := budgetWarnings(auxEvents), budgetWarnings(events)
					require.Len(t, ownerWarnings, 1, "owning stream must keep the warning")
					if mode.api {
						require.Len(t, auxWarnings, 1, "manual requester still sees independent mirror")
						require.NotEmpty(t, ownerWarnings[0].BudgetWarningID)
						require.Equal(t, ownerWarnings[0].BudgetWarningID, auxWarnings[0].BudgetWarningID)
					} else {
						require.Empty(t, auxWarnings, "local App only needs one warning on its owning stream")
					}
					require.GreaterOrEqual(t, stop, 0)
					require.Less(t, w, stop)
				})
			})
		}
	}
}
