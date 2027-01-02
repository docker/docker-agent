package runtime

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/team"
	agenttool "github.com/docker/docker-agent/pkg/tools/builtin/agent"
)

func TestBudgetWarningSurvivesBackgroundRecallHandover(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := WithBudgetWarningMirrors(t.Context())
		rootModel := &queueProvider{id: "test/root", streams: []chat.MessageStream{newStreamBuilder().AddContent("initial").AddStopWithUsage(80, 0).Build()}}
		modelStarted, modelRelease := make(chan struct{}), make(chan struct{})
		workerModel := &stepProvider{id: "test/child", steps: []providerStep{{stream: newStreamBuilder().AddContent("done").AddStopWithUsage(20, 0).Build(), started: modelStarted, release: modelRelease}}}
		worker := agent.New("child", "reply", agent.WithModel(workerModel))
		root := agent.New("root", "reply", agent.WithModel(rootModel), agent.WithSubAgents(worker))
		runtimes := make(chan *LocalRuntime, 2)
		capture := func(r *LocalRuntime) { runtimes <- r }
		rt, err := NewLocalRuntime(ctx, team.New(team.WithAgents(root, worker)), WithSessionCompaction(false), WithBudget(&latest.BudgetConfig{MaxTokens: 100}), WithModelStore(mockModelStoreWithCostAndLimit{limit: 100000}), capture)
		require.NoError(t, err)
		require.Same(t, rt, <-runtimes)
		defer func() { require.NoError(t, rt.Close()) }()
		sess := session.New(session.WithTitle("handover"), session.WithUserMessage("go"))
		require.Empty(t, budgetWarnings(runAndCollect(t, rt, sess)))
		rt.SetBackgroundBudgetWarningMirroring(true)
		rt.OnBackgroundBudgetWarning(func(context.Context, *WarningEvent) bool { return false })
		collectorEntered, collectorRelease := make(chan struct{}), make(chan struct{})
		unblock := sync.OnceFunc(func() { close(collectorRelease) })
		defer unblock()
		var once sync.Once
		rt.OnBackgroundEvent(func(e Event) {
			if _, ok := e.(*TokenUsageEvent); ok {
				once.Do(func() { close(collectorEntered); <-collectorRelease })
			}
		})
		var recalled []Event
		recallDone := make(chan struct{})
		gotOrigin := make(chan context.Context, 1)
		rt.SetRecallHandler(func(origin context.Context, msg QueuedMessage) bool {
			gotOrigin <- origin
			// Exact server-owned fresh-owning run construction in recallSession.
			runCtx, cancel := context.WithCancel(WithRecallBudgetWarnings(context.WithoutCancel(origin)))
			sess.AddMessage(session.UserMessage(msg.Content))
			go func() {
				defer close(recallDone)
				defer cancel()
				for e := range rt.RunStream(runCtx, sess) {
					recalled = append(recalled, e)
				}
			}()
			return true
		})
		result := make(chan *agenttool.RunResult, 1)
		go func() {
			result <- rt.RunAgent(ctx, agenttool.RunParams{AgentName: "child", Task: "work", ParentSession: sess})
		}()
		<-modelStarted
		child := <-runtimes
		require.NotNil(t, child)
		require.NotSame(t, rt, child)
		close(modelRelease)
		<-collectorEntered
		synctest.Wait()
		require.Empty(t, rt.LiveSessions(t.Context(), nil), "child loop has finished; collector is still draining")
		// A scheduled recall after the child loop exited but before its runtime
		// closes is retained in the child steer queue, then handed to the parent.
		require.NoError(t, child.recall(t.Context(), QueuedMessage{Content: "scheduled wake", Recall: true}))
		unblock()
		require.Empty(t, (<-result).ErrMsg)
		origin := <-gotOrigin
		state := warningContext(origin)
		t.Logf("real handover context: deferred=%v post=%v", state.background.runtime != nil, state.route == budgetWarningRoutePOST)
		<-recallDone
		w, s := warningStopIndices(recalled)
		t.Logf("fresh root on inherited recall ctx: warning=%d stop=%d", w, s)
		require.GreaterOrEqual(t, s, 0)
		require.GreaterOrEqual(t, w, 0)
		require.Less(t, w, s)
	})
}
