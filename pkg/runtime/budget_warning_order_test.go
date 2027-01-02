package runtime

import (
	"context"
	"slices"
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
	"github.com/docker/docker-agent/pkg/userconfig"
)

func warningStopIndices(es []Event) (int, int) {
	return slices.IndexFunc(es, func(e Event) bool { w, ok := e.(*WarningEvent); return ok && w.IsBudgetWarning() }), slices.IndexFunc(es, func(e Event) bool { _, ok := e.(*BudgetExceededEvent); return ok })
}

func TestBudgetWarningBeforeHardStopAfterBackgroundCompaction(t *testing.T) {
	ctx := t.Context()
	primary := &queueProvider{id: "test/primary", streams: []chat.MessageStream{newStreamBuilder().AddContent("initial").AddStopWithUsage(80, 0).Build()}}
	summary := &queueProvider{id: "test/summary", streams: []chat.MessageStream{newStreamBuilder().AddContent("summary").AddStopWithUsage(20, 0).Build()}}
	root := agent.New("root", "reply", agent.WithModel(primary), agent.WithCompactionModel(summary))
	rt, err := NewLocalRuntime(ctx, team.New(team.WithAgents(root)), WithSessionCompaction(true), WithBudget(&latest.BudgetConfig{MaxTokens: 100}), WithModelStore(mockModelStoreWithCostAndLimit{limit: 100000}))
	require.NoError(t, err)
	defer func() { require.NoError(t, rt.Close()) }()
	sess := session.New(session.WithTitle("compaction"), session.WithUserMessage("go"))
	require.Empty(t, budgetWarnings(runAndCollect(t, rt, sess)))
	sess.SetUsage(55000, 0)
	sink := &collectSink{}
	ctl := newCompactionController(&rt.compaction, sess, sink, &userconfig.Settings{BackgroundCompaction: true, BackgroundCompactionThreshold: 60})
	ctl.BeforeTurn(ctx, root, 100000)
	require.NotNil(t, ctl.job)
	<-ctl.job.done
	require.NotNil(t, rt.currentBudget().exceededFor(root.Name()))
	before, _ := warningStopIndices(sink.events)
	require.Equal(t, -1, before)
	// Same relative ordering as runIteration/checkTurnGates and its deferred compaction.Close.
	sr := &streamRun{r: rt, sess: sess, agent: root, ls: &loopState{}, sink: sink}
	require.False(t, sr.checkTurnGates(ctx, true))
	ctl.Close(ctx)
	w, s := warningStopIndices(sink.events)
	t.Logf("warning frame index=%d hard stop index=%d", w, s)
	require.GreaterOrEqual(t, w, 0)
	require.GreaterOrEqual(t, s, 0)
	require.Less(t, w, s)
}

func TestBudgetWarningCallbackCannotConsumeOwningCompaction(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		primary := &queueProvider{id: "test/primary", streams: []chat.MessageStream{newStreamBuilder().AddContent("initial").AddStopWithUsage(80, 0).Build()}}
		summary := &queueProvider{id: "test/summary", streams: []chat.MessageStream{newStreamBuilder().AddContent("summary").AddStopWithUsage(20, 0).Build()}}
		root := agent.New("root", "reply", agent.WithModel(primary), agent.WithCompactionModel(summary))
		rt, err := NewLocalRuntime(ctx, team.New(team.WithAgents(root)), WithSessionCompaction(true), WithBudget(&latest.BudgetConfig{MaxTokens: 100}), WithModelStore(mockModelStoreWithCostAndLimit{limit: 100000}))
		require.NoError(t, err)
		defer func() { require.NoError(t, rt.Close()) }()
		sess := session.New(session.WithTitle("compaction"), session.WithUserMessage("go"))
		require.Empty(t, budgetWarnings(runAndCollect(t, rt, sess)))
		sess.SetUsage(55000, 0)
		sink := &collectSink{}
		ctl := newCompactionController(&rt.compaction, sess, sink, &userconfig.Settings{BackgroundCompaction: true, BackgroundCompactionThreshold: 60})
		ctl.BeforeTurn(ctx, root, 100000)
		require.NotNil(t, ctl.job)
		<-ctl.job.done
		require.NotNil(t, rt.currentBudget().exceededFor(root.Name()))
		before, _ := warningStopIndices(sink.events)
		require.Equal(t, -1, before)
		// Installing a detached callback must not take this owning summary notice.
		var callbackWarnings []*WarningEvent
		rt.OnBackgroundBudgetWarning(func(_ context.Context, w *WarningEvent) bool {
			callbackWarnings = append(callbackWarnings, w)
			return true
		})
		synctest.Wait()
		require.Empty(t, callbackWarnings)
		// Same relative ordering as runIteration/checkTurnGates and its deferred compaction.Close.
		sr := &streamRun{r: rt, sess: sess, agent: root, ls: &loopState{}, sink: sink}
		require.False(t, sr.checkTurnGates(ctx, true))
		ctl.Close(ctx)
		w, s := warningStopIndices(sink.events)
		t.Logf("warning frame index=%d hard stop index=%d", w, s)
		require.GreaterOrEqual(t, w, 0)
		require.GreaterOrEqual(t, s, 0)
		require.Less(t, w, s)
	})
}

func TestBudgetWarningBeforeForegroundDelegationHardStop(t *testing.T) {
	ctx := WithBudgetWarningMirrors(t.Context())
	primary := &queueProvider{id: "test/primary", streams: []chat.MessageStream{newStreamBuilder().AddContent("initial").AddStopWithUsage(80, 0).Build()}}
	workerModel := &queueProvider{id: "test/worker", streams: []chat.MessageStream{newStreamBuilder().AddContent("worker").AddStopWithUsage(20, 0).Build()}}
	worker := agent.New("worker", "worker", agent.WithModel(workerModel))
	root := agent.New("root", "reply", agent.WithModel(primary), agent.WithSubAgents(worker))
	rt, err := NewLocalRuntime(ctx, team.New(team.WithAgents(root, worker)), WithSessionCompaction(false), WithBudget(&latest.BudgetConfig{MaxTokens: 100}), WithModelStore(mockModelStoreWithCostAndLimit{limit: 100000}))
	require.NoError(t, err)
	defer func() { require.NoError(t, rt.Close()) }()
	rt.OnBackgroundBudgetWarning(func(_ context.Context, w *WarningEvent) bool { return true })
	rt.SetBackgroundBudgetWarningMirroring(true)
	sess := session.New(session.WithTitle("delegation"), session.WithUserMessage("go"))
	require.Empty(t, budgetWarnings(runAndCollect(t, rt, sess)))
	require.Empty(t, rt.RunAgent(ctx, agenttool.RunParams{AgentName: "worker", Task: "work", ParentSession: sess}).ErrMsg)
	// A root model/tool has already passed the last budget gate before the detached worker finished.
	sink := &collectSink{}
	_, err = rt.delegation.runForwarding(ctx, sess, root, sink, delegationRequest{SubSessionConfig: SubSessionConfig{AgentName: "worker", Task: "continue", PinAgent: true}, directNativeTransfer: true})
	require.Error(t, err)
	rt.flushPendingBudgetWarnings(ctx, sess, sink)
	w, s := warningStopIndices(sink.events)
	t.Logf("warning frame index=%d hard stop index=%d", w, s)
	require.GreaterOrEqual(t, w, 0)
	require.GreaterOrEqual(t, s, 0)
	require.Less(t, w, s)
}

// A model may return multiple transfer calls in one batch. Their foreground
// sub-streams are processed concurrently by the dispatcher.
func TestBudgetWarningBeforeParallelForegroundHardStop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		primary := &queueProvider{id: "test/primary", streams: []chat.MessageStream{newStreamBuilder().AddContent("initial").AddStopWithUsage(80, 0).Build()}}
		workerModel := &queueProvider{id: "test/worker", streams: []chat.MessageStream{newStreamBuilder().AddContent("worker").AddStopWithUsage(20, 0).Build()}}
		worker := agent.New("worker", "worker", agent.WithModel(workerModel))
		root := agent.New("root", "reply", agent.WithModel(primary), agent.WithSubAgents(worker))
		rt, err := NewLocalRuntime(ctx, team.New(team.WithAgents(root, worker)), WithSessionCompaction(false), WithBudget(&latest.BudgetConfig{MaxTokens: 100}), WithModelStore(mockModelStoreWithCostAndLimit{limit: 100000}))
		require.NoError(t, err)
		defer func() { require.NoError(t, rt.Close()) }()
		sess := session.New(session.WithTitle("delegation"), session.WithUserMessage("go"))
		require.Empty(t, budgetWarnings(runAndCollect(t, rt, sess)))

		reachedWarning, releaseWarning := make(chan struct{}), make(chan struct{})
		release := sync.OnceFunc(func() { close(releaseWarning) })
		defer release()
		emittedStop := make(chan struct{}, 2)
		var mu sync.Mutex
		var events []Event
		sink := EventSinkFunc(func(event Event) {
			if warning, ok := event.(*WarningEvent); ok && warning.IsBudgetWarning() {
				close(reachedWarning)
				<-releaseWarning
			}
			mu.Lock()
			events = append(events, event)
			mu.Unlock()
			if _, ok := event.(*BudgetExceededEvent); ok {
				emittedStop <- struct{}{}
			}
		})
		runChild := func(done chan<- struct{}) {
			defer close(done)
			_, _ = rt.delegation.runForwarding(ctx, sess, root, sink, delegationRequest{SubSessionConfig: SubSessionConfig{AgentName: "worker", Task: "continue", PinAgent: true}, directNativeTransfer: true})
		}
		firstDone, secondDone := make(chan struct{}), make(chan struct{})
		go runChild(firstDone)
		<-reachedWarning
		synctest.Wait()
		require.NotNil(t, rt.currentBudget().exceededFor(root.Name()))
		go runChild(secondDone)
		synctest.Wait()
		// Even if another transfer observes the hard limit while the first
		// warning is still being accepted, it cannot publish a hard stop.
		select {
		case <-emittedStop:
			t.Error("second foreground stop overtook the warning")
		default:
		}
		release()
		<-firstDone
		<-secondDone
		w, s := warningStopIndices(events)
		require.GreaterOrEqual(t, w, 0)
		require.GreaterOrEqual(t, s, 0)
		require.Less(t, w, s)
		require.Len(t, budgetWarnings(events), 1)
	})
}

func TestBudgetWarningBeforeNativeCompactionHardStop(t *testing.T) {
	result := nativeResult()
	result.Usage = chat.Usage{InputTokens: 20}
	comp := &mockCompactor{id: "anthropic/claude-test", opts: nativeOpts, result: result}
	root := agent.New("root", "help", agent.WithModel(comp))
	rt := newNativeRuntime(t, root, WithSessionCompaction(true), WithModelStore(mockModelStoreWithCostAndLimit{limit: 100000}), WithBudget(&latest.BudgetConfig{MaxTokens: 100}))
	sess := nativeTestSession()
	rt.ensureBudget()
	// This is the existing accounting API, as used when a previous request ends at 80.
	rt.recordBudget(t.Context(), sess, root, &chat.Usage{InputTokens: 80}, nil, 0, &collectSink{})
	sess.SetUsage(95000, 0)
	events := runAndCollect(t, rt, sess)
	require.Equal(t, 1, comp.callCount())
	require.EqualValues(t, 100, rt.currentBudget().trackers[runBudgetName].snapshot().Tokens)
	w := slices.IndexFunc(events, func(e Event) bool { x, ok := e.(*WarningEvent); return ok && x.IsBudgetWarning() })
	s := slices.IndexFunc(events, func(e Event) bool { _, ok := e.(*BudgetExceededEvent); return ok })
	t.Logf("automatic native compaction: threshold warning=%d hard stop=%d", w, s)
	require.GreaterOrEqual(t, s, 0)
	require.GreaterOrEqual(t, w, 0)
	require.Less(t, w, s)
}
