package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	"github.com/docker/docker-agent/pkg/environment"
	"github.com/docker/docker-agent/pkg/model/provider"
	"github.com/docker/docker-agent/pkg/model/provider/options"
	"github.com/docker/docker-agent/pkg/runtime/modelcatalog"
	"github.com/docker/docker-agent/pkg/runtime/toolexec"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/team"
	"github.com/docker/docker-agent/pkg/tools"
	agenttool "github.com/docker/docker-agent/pkg/tools/builtin/agent"
	"github.com/docker/docker-agent/pkg/tools/builtin/modelpicker"
	"github.com/docker/docker-agent/pkg/tools/builtin/transfertask"
)

// switchingRuntime is a durableRuntime whose agents can switch to models.
func switchingRuntime(t *testing.T, store session.Store, models map[string]*transcriptProvider, agents ...*agent.Agent) *DurableRuntime {
	t.Helper()
	configs := make(map[string]latest.ModelConfig, len(models))
	for name := range models {
		configs[name] = latest.ModelConfig{Provider: "openai", Model: name}
	}
	registry := provider.NewRegistry(map[string]provider.Factory{
		"openai": func(_ context.Context, cfg *latest.ModelConfig, _ environment.Provider, _ ...options.Opt) (provider.Provider, error) {
			if model, ok := models[cfg.Model]; ok {
				return model, nil
			}
			return nil, errors.New("no such model")
		},
	})
	rt, err := NewDurableRuntime(t.Context(), team.New(team.WithAgents(agents...)),
		WithSessionStore(store), WithSessionCompaction(false), WithModelStore(mockModelStore{}),
		WithModelSwitcherConfig(&modelcatalog.Config{Models: configs, ProviderRegistry: registry}))
	require.NoError(t, err)
	return rt
}

func pickerRoot(model *transcriptProvider, opts ...agent.Opt) *agent.Agent {
	return rootAgent(model, append(opts, agent.WithToolSets(modelpicker.New([]string{"chosen"})))...)
}

// calling is a model that makes the given tool calls in one answer.
func calling(calls ...tools.ToolCall) *transcriptProvider {
	return &transcriptProvider{answer: func(context.Context) chat.MessageStream {
		batch := newStreamBuilder()
		for _, call := range calls {
			batch.AddToolCallName(call.ID, call.Function.Name).AddToolCallArguments(call.ID, call.Function.Arguments)
		}
		return batch.AddToolCallStopWithUsage(1, 1).Build()
	}}
}

// neverDone is a model that is still answering when its run is cut off.
func neverDone() *transcriptProvider {
	return &transcriptProvider{answer: func(ctx context.Context) chat.MessageStream {
		return &cutOffStream{cancelled: ctx.Done()}
	}}
}

func switchCall(id string) tools.ToolCall {
	call := toolCall(id, modelpicker.ToolNameChangeModel)
	call.Function.Arguments = `{"model":"chosen"}`
	return call
}

// suspendedMidAnswer reads a run until a model that is neverDone answers, and
// suspends it there.
func suspendedMidAnswer(t *testing.T, start func(ctx context.Context) <-chan Event) {
	t.Helper()
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	for ev := range start(ctx) {
		if _, answering := ev.(*AgentChoiceEvent); answering {
			cancel(ErrSuspended)
		}
	}
}

func setStoredOverrides(t *testing.T, store session.Store, id string, overrides map[string]string) {
	t.Helper()
	sess, err := store.GetSession(t.Context(), id)
	require.NoError(t, err)
	sess.ReplaceModelState(overrides, nil)
	require.NoError(t, store.UpdateSession(t.Context(), sess))
}

func storedOverrides(t *testing.T, store session.Store, id string) map[string]string {
	t.Helper()
	sess, err := store.GetSession(t.Context(), id)
	require.NoError(t, err)
	overrides, _ := sess.ModelStateSnapshot()
	return overrides
}

func overrideWarnings(events []Event) []string {
	var messages []string
	for _, ev := range events {
		if warning, ok := ev.(*WarningEvent); ok && strings.HasPrefix(warning.Message, "Failed to apply model override") {
			messages = append(messages, warning.Message)
		}
	}
	return messages
}

// watchedStore calls onUpdate after each session it stored, and onSave after
// each checkpoint it saved.
type watchedStore struct {
	session.Store
	session.RunStore

	onUpdate func()
	onSave   func(cp checkpoint)
}

func watched(t *testing.T) *watchedStore {
	t.Helper()
	sqlite := durableStore(t)
	return &watchedStore{Store: sqlite, RunStore: sqlite.(session.RunStore)}
}

func (s *watchedStore) UpdateSession(ctx context.Context, sess *session.Session) error {
	err := s.Store.UpdateSession(ctx, sess)
	if s.onUpdate != nil {
		s.onUpdate()
	}
	return err
}

func (s *watchedStore) SaveRun(ctx context.Context, sessionID string, data []byte) error {
	if err := s.RunStore.SaveRun(ctx, sessionID, data); err != nil {
		return err
	}
	if s.onSave != nil {
		var cp checkpoint
		if err := json.Unmarshal(data, &cp); err != nil {
			return err
		}
		s.onSave(cp)
	}
	return nil
}

func TestSwitchedModelSurvivesIntoANewRuntime(t *testing.T) {
	t.Parallel()
	store := durableStore(t)
	sess := session.New(session.WithUserMessage("build it"), session.WithToolsApproved(true))
	first := switchingRuntime(t, store, map[string]*transcriptProvider{"chosen": neverDone()}, pickerRoot(calling(switchCall("call_1"))))
	suspendedMidAnswer(t, func(ctx context.Context) <-chan Event { return first.RunStream(ctx, sess) })
	require.Equal(t, map[string]string{"root": "chosen"}, standsAt(t, store).Session.ModelOverrides)

	configured, chosen := &transcriptProvider{}, &transcriptProvider{}
	events := continued(t, switchingRuntime(t, store, map[string]*transcriptProvider{"chosen": chosen}, pickerRoot(configured)), sess.ID)

	assert.Len(t, chosen.received(), 1)
	assert.Empty(t, configured.received())
	assert.Empty(t, overrideWarnings(events))
	assert.Equal(t, map[string]string{"root": "chosen"}, storedOverrides(t, store, sess.ID))
}

// The run is suspended when the store has been told of a switch or a revert
// whose tool call has not finished.
func TestUnfinishedModelSwitchDoesNotSurvive(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		call        tools.ToolCall
		startsWith  string
		sameRuntime bool
	}{
		{name: "switch, new runtime", call: switchCall("call_1")},
		{name: "switch, same runtime", call: switchCall("call_1"), sameRuntime: true},
		{name: "revert, new runtime", call: toolCall("call_1", modelpicker.ToolNameRevertModel), startsWith: "chosen"},
		{name: "revert, same runtime", call: toolCall("call_1", modelpicker.ToolNameRevertModel), startsWith: "chosen", sameRuntime: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			store := watched(t)
			// Whichever model the run starts with makes the call, then answers.
			var cutOff atomic.Bool
			answer := func(ctx context.Context) chat.MessageStream {
				if cutOff.Load() {
					return newStreamBuilder().AddContent("done").AddStopWithUsage(1, 1).Build()
				}
				return calling(tt.call).answer(ctx)
			}
			build := func() (rt *DurableRuntime, root *agent.Agent, configured, chosen *transcriptProvider) {
				configured, chosen = &transcriptProvider{answer: answer}, &transcriptProvider{answer: answer}
				root = pickerRoot(configured)
				return switchingRuntime(t, store, map[string]*transcriptProvider{"chosen": chosen}, root), root, configured, chosen
			}
			rt, root, configured, chosen := build()
			sess := session.New(session.WithUserMessage("build it"), session.WithToolsApproved(true))
			if tt.startsWith != "" {
				require.NoError(t, rt.SetAgentModel(t.Context(), "root", tt.startsWith))
				sess.SetAgentModelOverride("root", tt.startsWith)
			}
			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			switchedBefore := root.HasModelOverride()
			store.onUpdate = func() {
				if !cutOff.Load() && root.HasModelOverride() != switchedBefore {
					cutOff.Store(true)
					cancel(ErrSuspended)
				}
			}
			drain(rt.RunStream(ctx, sess))
			require.True(t, cutOff.Load())
			require.NotEqual(t, tt.startsWith, storedOverrides(t, store, sess.ID)["root"], "the store is ahead of the checkpoint")

			if !tt.sameRuntime {
				rt, root, configured, chosen = build()
			}
			before := len(configured.received()) + len(chosen.received())
			continued(t, rt, sess.ID)

			inForce, other := configured, chosen
			if tt.startsWith != "" {
				inForce, other = chosen, configured
			}
			assert.Len(t, inForce.received(), before+1)
			assert.Empty(t, other.received())
			assert.Equal(t, switchedBefore, root.HasModelOverride())
			assert.Equal(t, tt.startsWith, storedOverrides(t, store, sess.ID)["root"])
		})
	}
}

func TestCheckpointHoldsAModelSwitchOnlyWithItsCallsResult(t *testing.T) {
	t.Parallel()
	store := watched(t)
	switched, siblingDone := make(chan struct{}), make(chan struct{})
	// The sibling runs to its end while change_model is held open.
	work := tools.Tool{
		Name:       "work",
		Parameters: map[string]any{},
		Handler: func(context.Context, tools.ToolCall, tools.Runtime) (*tools.ToolCallResult, error) {
			<-switched
			return tools.ResultSuccess("worked"), nil
		},
	}
	root := pickerRoot(calling(switchCall("call_switch"), toolCall("call_work", "work")), agent.WithTools(work))
	var once, doneOnce sync.Once
	store.onUpdate = func() {
		if root.HasModelOverride() {
			once.Do(func() {
				close(switched)
				<-siblingDone
			})
		}
	}
	var withoutSwitch, withSwitch int
	store.onSave = func(cp checkpoint) {
		if cp.Phase != phaseTools || len(cp.Answer.Calls) == 0 {
			return
		}
		if cp.Calls["call_switch"].Progress >= toolexec.CallRecorded {
			withSwitch++
			assert.Equal(t, map[string]string{"root": "chosen"}, cp.Session.ModelOverrides)
		} else {
			withoutSwitch++
			assert.Empty(t, cp.Session.ModelOverrides)
			assert.NotNil(t, cp.Session.ModelOverrides)
		}
		if cp.Calls["call_work"].Progress == toolexec.CallFinished {
			doneOnce.Do(func() { close(siblingDone) })
		}
	}
	chosen := &transcriptProvider{}
	rt := switchingRuntime(t, store, map[string]*transcriptProvider{"chosen": chosen}, root)

	drain(rt.RunStream(t.Context(), session.New(session.WithUserMessage("build it"), session.WithToolsApproved(true))))

	assert.Len(t, chosen.received(), 1)
	assert.Positive(t, withoutSwitch)
	assert.Positive(t, withSwitch)
}

// Two calls of a batch switch the same agent, and the first to switch is the
// last to get its result. The run is suspended before the batch is over.
func TestLatestOfParallelModelSwitchesSurvives(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		first      tools.ToolCall
		startsWith string
	}{
		{name: "switch, then revert", first: switchCall("call_first")},
		{name: "revert, then switch", first: toolCall("call_first", modelpicker.ToolNameRevertModel), startsWith: "chosen"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			store := watched(t)
			firstSwitched, secondRecorded := make(chan struct{}), make(chan struct{})
			hold := tools.Tool{
				Name:       "hold",
				Parameters: map[string]any{},
				Handler: func(ctx context.Context, _ tools.ToolCall, _ tools.Runtime) (*tools.ToolCallResult, error) {
					<-ctx.Done()
					return nil, ctx.Err()
				},
			}
			second := tools.Tool{Name: "switch_back", RuntimeHandler: "switch_back", Parameters: map[string]any{}}
			model := calling(tt.first, toolCall("call_second", second.Name), toolCall("call_hold", hold.Name))
			root := pickerRoot(model, agent.WithTools(second, hold))
			rt := switchingRuntime(t, store, map[string]*transcriptProvider{"chosen": model}, root)
			rt.toolMap[second.Name] = func(ctx context.Context, sess *session.Session, _ tools.ToolCall, events EventSink, _ tools.Runtime) (*tools.ToolCallResult, error) {
				<-firstSwitched
				return rt.setModelAndEmitInfo(ctx, sess, root, tt.startsWith, events)
			}
			sess := session.New(session.WithUserMessage("build it"), session.WithToolsApproved(true))
			if tt.startsWith != "" {
				require.NoError(t, rt.SetAgentModel(t.Context(), "root", tt.startsWith))
				sess.SetAgentModelOverride("root", tt.startsWith)
			}
			switchedBefore := root.HasModelOverride()
			var firstOnce, secondOnce sync.Once
			store.onUpdate = func() {
				if root.HasModelOverride() != switchedBefore {
					firstOnce.Do(func() {
						close(firstSwitched)
						<-secondRecorded
					})
				}
			}
			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			store.onSave = func(cp checkpoint) {
				if cp.Calls["call_second"].Progress < toolexec.CallRecorded {
					return
				}
				secondOnce.Do(func() { close(secondRecorded) })
				if cp.Calls["call_first"].Progress >= toolexec.CallRecorded {
					cancel(ErrSuspended)
				}
			}
			drain(rt.RunStream(ctx, sess))
			require.Equal(t, switchedBefore, root.HasModelOverride())

			at := standsAt(t, store)
			require.Equal(t, phaseTools, at.Phase)
			require.GreaterOrEqual(t, at.Calls["call_first"].Progress, toolexec.CallRecorded)
			require.Less(t, at.Calls["call_hold"].Progress, toolexec.CallRecorded)
			assert.Equal(t, tt.startsWith, at.Session.ModelOverrides["root"])

			models := map[string]*transcriptProvider{"": {}, "chosen": {}}
			freshRoot := pickerRoot(models[""], agent.WithTools(second, hold))
			continued(t, switchingRuntime(t, store, models, freshRoot), sess.ID)

			for name, model := range models {
				if name == tt.startsWith {
					assert.Len(t, model.received(), 1)
				} else {
					assert.Empty(t, model.received(), "model %q", name)
				}
			}
		})
	}
}

func TestModelSwitchOfAnInterruptedSubAgentDoesNotSurvive(t *testing.T) {
	t.Parallel()
	store := durableStore(t)
	delegate := toolCall("call_1", transfertask.ToolNameTransferTask)
	delegate.Function.Arguments = `{"agent":"librarian","task":"find a book","expected_output":"a title"}`
	rootModel := calling(delegate)
	librarian := agent.New("librarian", "Library agent", agent.WithModel(calling(switchCall("call_2"))),
		agent.WithToolSets(modelpicker.New([]string{"chosen"})))
	root := rootAgent(rootModel, agent.WithToolSets(transfertask.New()), agent.WithSubAgents(librarian))
	rt := switchingRuntime(t, store, map[string]*transcriptProvider{"chosen": neverDone()}, root, librarian)
	sess := session.New(session.WithUserMessage("find a book"), session.WithToolsApproved(true))
	suspendedMidAnswer(t, func(ctx context.Context) <-chan Event { return rt.RunStream(ctx, sess) })

	require.Equal(t, map[string]string{"librarian": "chosen"}, storedOverrides(t, store, sess.ID))
	at := standsAt(t, store).Session.ModelOverrides
	assert.NotNil(t, at)
	assert.Empty(t, at)

	rootModel.answer = nil
	continued(t, rt, sess.ID)

	assert.False(t, librarian.HasModelOverride())
	assert.Empty(t, storedOverrides(t, store, sess.ID))
}

func TestCancelledRunsModelSwitchSurvivesTheNextRunsContinuation(t *testing.T) {
	t.Parallel()
	store := durableStore(t)
	delegate := toolCall("delegate", transfertask.ToolNameTransferTask)
	delegate.Function.Arguments = `{"agent":"librarian","task":"find a book","expected_output":"a title"}`
	rootModel := calling(delegate)
	librarian := agent.New("librarian", "Library agent", agent.WithModel(calling(switchCall("switch"))),
		agent.WithToolSets(modelpicker.New([]string{"chosen"})))
	root := rootAgent(rootModel, agent.WithToolSets(transfertask.New()), agent.WithSubAgents(librarian))
	chosen := neverDone()
	rt := switchingRuntime(t, store, map[string]*transcriptProvider{"chosen": chosen}, root, librarian)
	sess := session.New(session.WithUserMessage("find a book"), session.WithToolsApproved(true))

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	for event := range rt.RunStream(ctx, sess) {
		if _, ok := event.(*AgentChoiceEvent); ok {
			cancel()
		}
	}
	require.ErrorIs(t, ctx.Err(), context.Canceled)
	require.Empty(t, recordedRuns(t, store))
	require.Equal(t, map[string]string{"librarian": "chosen"}, storedOverrides(t, store, sess.ID))
	require.Len(t, chosen.received(), 1)

	chosen.answer = nil
	delegateAgain := calling(delegate).answer
	rootModel.answer = func(ctx context.Context) chat.MessageStream {
		rootModel.answer = neverDone().answer
		return delegateAgain(ctx)
	}
	reloaded, err := store.GetSession(t.Context(), sess.ID)
	require.NoError(t, err)
	session.WithUserMessage("find another book")(reloaded)
	ctx, suspend := context.WithCancelCause(t.Context())
	defer suspend(nil)
	for event := range rt.RunStream(ctx, reloaded) {
		if answer, ok := event.(*AgentChoiceEvent); ok && answer.SessionID == sess.ID {
			suspend(ErrSuspended)
		}
	}
	require.ErrorIs(t, context.Cause(ctx), ErrSuspended)
	require.Len(t, chosen.received(), 2)
	assert.Equal(t, map[string]string{"librarian": "chosen"}, standsAt(t, store).Session.ModelOverrides)

	freshConfigured, freshChosen := &transcriptProvider{}, &transcriptProvider{}
	freshRootModel := &transcriptProvider{}
	freshRootModel.answer = func(ctx context.Context) chat.MessageStream {
		freshRootModel.answer = nil
		return delegateAgain(ctx)
	}
	freshLibrarian := agent.New("librarian", "Library agent", agent.WithModel(freshConfigured))
	freshRoot := rootAgent(freshRootModel, agent.WithToolSets(transfertask.New()), agent.WithSubAgents(freshLibrarian))
	fresh := switchingRuntime(t, store, map[string]*transcriptProvider{"chosen": freshChosen}, freshRoot, freshLibrarian)
	continued(t, fresh, sess.ID)
	assert.Len(t, freshChosen.received(), 1)
	assert.Empty(t, freshConfigured.received())
}

func TestUnreadDurableStreamDoesNotBlockAnotherSessionsModel(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	release, started := make(chan struct{}), make(chan struct{})
	const batchSize = defaultEventChannelCapacity + 72
	var running atomic.Int32
	work := tools.Tool{
		Name:       "work",
		Parameters: map[string]any{},
		Handler: func(ctx context.Context, _ tools.ToolCall, _ tools.Runtime) (*tools.ToolCallResult, error) {
			if running.Add(1) == batchSize {
				close(started)
			}
			select {
			case <-release:
				return tools.ResultSuccess("done"), nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		},
	}
	calls := make([]tools.ToolCall, batchSize)
	for i := range calls {
		calls[i] = toolCall(fmt.Sprintf("call_%d", i), work.Name)
	}
	otherModel := &transcriptProvider{}
	other := agent.New("other", "Another agent", agent.WithModel(otherModel))
	root := rootAgent(calling(calls...), agent.WithTools(work))
	rt := switchingRuntime(t, durableStore(t), map[string]*transcriptProvider{"chosen": {}}, root, other)
	first := session.New(session.WithAgentName("root"), session.WithUserMessage("run the batch"), session.WithToolsApproved(true))
	events := rt.RunStream(ctx, first)
	var finished chan struct{}
	defer func() {
		cancel()
		drain(events)
		if finished != nil {
			<-finished
		}
	}()
starting:
	for {
		select {
		case <-started:
			break starting
		case _, open := <-events:
			require.True(t, open, "stream ended before the batch started")
		case <-ctx.Done():
			t.Fatal("batch did not start")
		}
	}
	close(release)
	require.Eventually(t, func() bool { return len(events) == cap(events) }, 5*time.Second, time.Millisecond)

	// Unblock the first stream only after the host and the second session have
	// both made progress, or the deadline has exposed the lock contention.
	switched := make(chan error, 1)
	go func() { switched <- rt.SetAgentModel(ctx, "root", "chosen") }()
	second := session.New(session.WithAgentName("other"), session.WithUserMessage("answer independently"))
	finished = make(chan struct{})
	go func() {
		defer close(finished)
		drain(rt.RunStream(ctx, second))
	}()
	select {
	case err := <-switched:
		require.NoError(t, err)
	case <-ctx.Done():
		t.Error("SetAgentModel blocked behind the unread stream")
	}
	select {
	case <-finished:
		assert.Len(t, otherModel.received(), 1)
	case <-ctx.Done():
		t.Error("the second session blocked behind the unread stream")
	}
}

func TestCheckpointKeepsOnlySettledBackgroundModelSwitches(t *testing.T) {
	t.Parallel()
	for _, settled := range []bool{false, true} {
		t.Run(fmt.Sprintf("settled=%t", settled), func(t *testing.T) {
			t.Parallel()
			store := watched(t)
			ready, release := make(chan struct{}), make(chan struct{})
			launch := toolCall("launch", agenttool.ToolNameRunBackgroundAgent)
			launch.Function.Arguments = `{"agent":"worker","task":"switch models"}`
			ask := calling(launch)
			var foregroundRequests int
			configured := &transcriptProvider{answer: func(ctx context.Context) chat.MessageStream {
				foregroundRequests++
				if foregroundRequests == 1 {
					return ask.answer(ctx)
				}
				select {
				case <-ready:
				case <-ctx.Done():
				}
				return newStreamBuilder().AddContent("done").AddStopWithUsage(1, 1).Build()
			}}
			worker := agent.New("worker", "Background agent", agent.WithModel(calling(switchCall("switch"))),
				agent.WithToolSets(modelpicker.New([]string{"chosen"})))
			root := rootAgent(configured, agent.WithSubAgents(worker), agent.WithToolSets(agenttool.New()))
			chosen := &transcriptProvider{answer: func(context.Context) chat.MessageStream {
				if settled {
					close(ready)
				}
				return newStreamBuilder().AddContent("done").AddStopWithUsage(1, 1).Build()
			}}
			rt := switchingRuntime(t, store, map[string]*transcriptProvider{"chosen": chosen}, root, worker)
			defer func() {
				close(release)
				assert.NoError(t, rt.Close())
			}()

			ctx, timeout := context.WithTimeout(t.Context(), 10*time.Second)
			defer timeout()
			ctx, suspend := context.WithCancelCause(ctx)
			defer suspend(nil)
			var paused atomic.Bool
			store.onUpdate = func() {
				if !settled && worker.HasModelOverride() && paused.CompareAndSwap(false, true) {
					close(ready)
					<-release
				}
			}
			store.onSave = func(cp checkpoint) {
				if cp.Phase == phaseTools && cp.Answer.Stopped {
					suspend(ErrSuspended)
				}
			}
			sess := session.New(session.WithUserMessage("delegate"), session.WithToolsApproved(true))
			drain(rt.RunStream(ctx, sess))
			require.ErrorIs(t, context.Cause(ctx), ErrSuspended)
			require.Equal(t, map[string]string{"worker": "chosen"}, storedOverrides(t, store, sess.ID))

			at := standsAt(t, store)
			assert.Equal(t, settled, at.Session.ModelOverrides["worker"] == "chosen")
			freshWorker := agent.New("worker", "Background agent", agent.WithModel(&transcriptProvider{}))
			freshRoot := rootAgent(&transcriptProvider{}, agent.WithSubAgents(freshWorker))
			fresh := switchingRuntime(t, store, map[string]*transcriptProvider{"chosen": {}}, freshRoot, freshWorker)
			continued(t, fresh, sess.ID)
			assert.Equal(t, settled, freshWorker.HasModelOverride())
		})
	}
}

func TestStoppedBackgroundAgentDoesNotMaskItsModelInLaterCheckpoints(t *testing.T) {
	t.Parallel()
	store := watched(t)
	configured := &transcriptProvider{}
	worker := agent.New("worker", "Background agent", agent.WithModel(calling(switchCall("switch"))),
		agent.WithToolSets(modelpicker.New([]string{"chosen"})))
	chosen := neverDone()
	root := rootAgent(configured, agent.WithSubAgents(worker))
	rt := switchingRuntime(t, store, map[string]*transcriptProvider{"chosen": chosen}, root, worker)
	sess := session.New(session.WithUserMessage("start the session"), session.WithToolsApproved(true))
	drain(rt.RunStream(t.Context(), sess))

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	execution, err := rt.deriveBackground(ctx, rt.team, worker.Name(), withParentBackgroundTasks())
	require.NoError(t, err)
	updated, finished := make(chan struct{}), make(chan struct{})
	var once sync.Once
	store.onUpdate = func() {
		if worker.HasModelOverride() {
			once.Do(func() {
				close(updated)
				<-ctx.Done()
			})
		}
	}
	go func() {
		defer close(finished)
		rt.runCollecting(ctx, execution, sess, SubSessionConfig{
			AgentName: worker.Name(), PinAgent: true, NonInteractive: true, ToolsApproved: true,
		}, nil)
	}()
	select {
	case <-updated:
		cancel()
	case <-ctx.Done():
	case <-finished:
	}
	<-finished
	select {
	case <-updated:
	default:
		t.Fatal("background agent did not switch")
	}
	store.onUpdate = nil
	require.Empty(t, chosen.received(), "the child stopped in the switch")
	require.Equal(t, map[string]string{"worker": "chosen"}, storedOverrides(t, store, sess.ID))

	reloaded, err := store.GetSession(t.Context(), sess.ID)
	require.NoError(t, err)
	session.WithAgentName(worker.Name())(reloaded)
	session.WithUserMessage("continue in the foreground")(reloaded)
	suspendedMidAnswer(t, func(ctx context.Context) <-chan Event { return rt.RunStream(ctx, reloaded) })
	require.Len(t, chosen.received(), 1)
	assert.Equal(t, map[string]string{"worker": "chosen"}, standsAt(t, store).Session.ModelOverrides)
	chosen.answer = nil
	continued(t, rt, sess.ID)
	assert.Len(t, chosen.received(), 2)
}

func TestCheckpointWithoutModelOverridesUsesTheStoredOnes(t *testing.T) {
	t.Parallel()
	store := durableStore(t)
	sessionID := leftAt(t, store, checkpoint{Phase: phaseModel})
	require.NotContains(t, string(recordedRuns(t, store)[0].Checkpoint), "model_overrides")
	setStoredOverrides(t, store, sessionID, map[string]string{"root": "chosen"})
	configured, chosen := &transcriptProvider{}, &transcriptProvider{}

	continued(t, switchingRuntime(t, store, map[string]*transcriptProvider{"chosen": chosen}, rootAgent(configured)), sessionID)

	assert.Len(t, chosen.received(), 1)
	assert.Empty(t, configured.received())
}

// One runtime switches, another takes the run up and reverts, and the first
// takes it up again: neither the store nor the checkpoint tells it that its
// agent is still switched.
func TestRevertedModelIsConfiguredAgainOnEveryRuntime(t *testing.T) {
	t.Parallel()
	store := durableStore(t)
	sess := session.New(session.WithUserMessage("build it"), session.WithToolsApproved(true))
	firstModel := calling(switchCall("call_1"))
	firstRoot := pickerRoot(firstModel)
	first := switchingRuntime(t, store, map[string]*transcriptProvider{"chosen": neverDone()}, firstRoot)
	suspendedMidAnswer(t, func(ctx context.Context) <-chan Event { return first.RunStream(ctx, sess) })

	second := switchingRuntime(t, store,
		map[string]*transcriptProvider{"chosen": calling(toolCall("call_2", modelpicker.ToolNameRevertModel))}, pickerRoot(neverDone()))
	suspendedMidAnswer(t, func(ctx context.Context) <-chan Event {
		_, events, err := second.ContinueStream(ctx, sess.ID, session.WithToolsApproved(true))
		require.NoError(t, err)
		return events
	})
	require.Contains(t, string(recordedRuns(t, store)[0].Checkpoint), `"model_overrides":{}`, "no override is not the same as not recorded")
	require.True(t, firstRoot.HasModelOverride())

	firstModel.answer = nil
	continued(t, first, sess.ID)

	assert.Len(t, firstModel.received(), 2, "the switch, and the answer after the revert")
	assert.False(t, firstRoot.HasModelOverride())
	assert.Empty(t, storedOverrides(t, store, sess.ID))
}

func TestContinueStreamLeavesTheModelsOfOtherSessionsAlone(t *testing.T) {
	t.Parallel()
	store := durableStore(t)
	sessionID := leftAt(t, store, checkpoint{Phase: phaseModel, Session: sessionState{ModelOverrides: map[string]string{}}})
	setStoredOverrides(t, store, sessionID, map[string]string{"root": "chosen"})
	root := rootAgent(&transcriptProvider{})
	other := agent.New("other", "Another agent", agent.WithModel(&transcriptProvider{}))
	rt := switchingRuntime(t, store, map[string]*transcriptProvider{"chosen": {}}, root, other)
	sess, err := store.GetSession(t.Context(), sessionID)
	require.NoError(t, err)
	require.NoError(t, rt.switchModel(t.Context(), sess, "root", "chosen"))
	otherSession := session.New(session.WithAgentName("other"))
	require.NoError(t, rt.switchModel(t.Context(), otherSession, "other", "chosen"))

	continued(t, rt, sessionID)

	assert.False(t, root.HasModelOverride())
	assert.True(t, other.HasModelOverride())
}

func TestModelRollbackPreservesANewerSwitchOfTheSameAgent(t *testing.T) {
	t.Parallel()
	for _, discard := range []bool{false, true} {
		t.Run(fmt.Sprintf("discard=%t", discard), func(t *testing.T) {
			t.Parallel()
			store := watched(t)
			configured, chosen, second := calling(switchCall("switch")), &transcriptProvider{}, &transcriptProvider{}
			root := pickerRoot(configured)
			rt := switchingRuntime(t, store, map[string]*transcriptProvider{"chosen": chosen, "second": second}, root)
			sess := interruptModelSwitch(t, store, rt, root)

			other := session.New(session.WithUserMessage("another session"))
			require.NoError(t, rt.switchModel(t.Context(), other, "root", "second"))

			if discard {
				require.NoError(t, rt.DiscardRun(t.Context(), sess.ID))
				drain(rt.RunStream(t.Context(), other))
			} else {
				continued(t, rt, sess.ID)
			}
			assert.Empty(t, storedOverrides(t, store, sess.ID))
			assert.Equal(t, map[string]string{"root": "second"}, storedOverrides(t, store, other.ID))
			assert.Len(t, second.received(), 1)
			assert.Len(t, configured.received(), 1)
			assert.Empty(t, chosen.received())
		})
	}
}

func TestContinueStreamOptionsChooseTheModel(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		ref  string
	}{
		{name: "another model", ref: "second"},
		{name: "the configured model", ref: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			store := durableStore(t)
			sessionID := leftAt(t, store, checkpoint{Phase: phaseModel, Session: sessionState{ModelOverrides: map[string]string{"root": "chosen"}}})
			models := map[string]*transcriptProvider{"": {}, "chosen": {}, "second": {}}
			rt := switchingRuntime(t, store, models, rootAgent(models[""]))
			require.NoError(t, rt.SetAgentModel(t.Context(), "root", "chosen"))

			_, events, err := rt.ContinueStream(t.Context(), sessionID, func(sess *session.Session) {
				sess.SetAgentModelOverride("root", tt.ref)
			})
			require.NoError(t, err)
			drain(events)

			for name, model := range models {
				if name == tt.ref {
					assert.Len(t, model.received(), 1)
				} else {
					assert.Empty(t, model.received(), "model %q", name)
				}
			}
		})
	}
}

func TestModelOverrideThatCannotBeAppliedWarnsAndContinues(t *testing.T) {
	t.Parallel()
	models := map[string]*transcriptProvider{"chosen": {}}
	tests := []struct {
		name      string
		overrides map[string]string
		runtime   func(t *testing.T, store session.Store, root *agent.Agent) *DurableRuntime
	}{
		{
			name:      "unknown model",
			overrides: map[string]string{"root": "gone"},
			runtime: func(t *testing.T, store session.Store, root *agent.Agent) *DurableRuntime {
				t.Helper()
				rt := switchingRuntime(t, store, models, root)
				// What an earlier stretch of the run left is not the configured model.
				require.NoError(t, rt.SetAgentModel(t.Context(), "root", "chosen"))
				return rt
			},
		},
		{
			name:      "missing agent",
			overrides: map[string]string{"gone": "chosen"},
			runtime: func(t *testing.T, store session.Store, root *agent.Agent) *DurableRuntime {
				t.Helper()
				return switchingRuntime(t, store, models, root)
			},
		},
		{
			name:      "runtime without model switching",
			overrides: map[string]string{"root": "chosen"},
			runtime: func(t *testing.T, store session.Store, root *agent.Agent) *DurableRuntime {
				t.Helper()
				return durableRuntime(t, store, root)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			store := durableStore(t)
			sessionID := leftAt(t, store, checkpoint{Phase: phaseModel, Session: sessionState{ModelOverrides: tt.overrides}})
			configured := &transcriptProvider{}

			events := continued(t, tt.runtime(t, store, rootAgent(configured)), sessionID)

			assert.Len(t, overrideWarnings(events), 1)
			assert.Len(t, configured.received(), 1)
			assert.Empty(t, recordedRuns(t, store))
		})
	}
}

func TestModelOverrideWarningsDoNotBlockContinueStream(t *testing.T) {
	t.Parallel()
	store := durableStore(t)
	overrides := make(map[string]string)
	for i := range defaultEventChannelCapacity + 10 {
		overrides[fmt.Sprintf("gone_%d", i)] = "chosen"
	}
	sessionID := leftAt(t, store, checkpoint{Phase: phaseModel, Session: sessionState{ModelOverrides: overrides}})

	// continued reads the stream only once ContinueStream has returned.
	events := continued(t, durableRuntime(t, store, rootAgent(&transcriptProvider{})), sessionID)

	assert.Len(t, overrideWarnings(events), len(overrides))
}

func TestDiscardRunDropsAnUnfinishedModelSwitch(t *testing.T) {
	t.Parallel()
	store := watched(t)
	configured, chosen := calling(switchCall("switch")), &transcriptProvider{}
	root := pickerRoot(configured)
	rt := switchingRuntime(t, store, map[string]*transcriptProvider{"chosen": chosen}, root)
	sess := interruptModelSwitch(t, store, rt, root)

	require.NoError(t, rt.DiscardRun(t.Context(), sess.ID))

	configured.answer = nil
	reloaded, err := store.GetSession(t.Context(), sess.ID)
	require.NoError(t, err)
	session.WithUserMessage("try again")(reloaded)
	drain(rt.RunStream(t.Context(), reloaded))

	assert.Len(t, configured.received(), 2)
	assert.Empty(t, chosen.received())
	assert.Empty(t, storedOverrides(t, store, sess.ID))
}

func interruptModelSwitch(t *testing.T, store *watchedStore, rt *DurableRuntime, root *agent.Agent) *session.Session {
	t.Helper()
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	store.onUpdate = func() {
		if root.HasModelOverride() {
			cancel(ErrSuspended)
		}
	}
	sess := session.New(session.WithUserMessage("build it"), session.WithToolsApproved(true))
	drain(rt.RunStream(ctx, sess))
	store.onUpdate = nil
	require.ErrorIs(t, context.Cause(ctx), ErrSuspended)
	require.Equal(t, map[string]string{"root": "chosen"}, storedOverrides(t, store, sess.ID))
	require.Empty(t, standsAt(t, store).Session.ModelOverrides)
	return sess
}

func TestCheckpointKeepsHostModelSelectionDuringRun(t *testing.T) {
	t.Parallel()
	store := watched(t)
	started, release := make(chan struct{}), make(chan struct{})
	hold := tools.Tool{
		Name:       "hold",
		Parameters: map[string]any{},
		Handler: func(ctx context.Context, _ tools.ToolCall, _ tools.Runtime) (*tools.ToolCallResult, error) {
			close(started)
			select {
			case <-release:
				return tools.ResultSuccess("done"), nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		},
	}
	configured := calling(toolCall("hold", hold.Name))
	chosen := neverDone()
	rt := switchingRuntime(t, store, map[string]*transcriptProvider{"chosen": chosen}, pickerRoot(configured, agent.WithTools(hold)))
	sess := session.New(session.WithUserMessage("build it"), session.WithToolsApproved(true))

	ctx, timeout := context.WithTimeout(t.Context(), 10*time.Second)
	defer timeout()
	ctx, suspend := context.WithCancelCause(ctx)
	defer suspend(nil)
	events := rt.RunStream(ctx, sess)
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("tool did not start")
	}
	require.NoError(t, rt.SetAgentModel(ctx, "root", "chosen"))
	sess.SetAgentModelOverride("root", "chosen")
	require.NoError(t, store.UpdateSession(ctx, sess))
	close(release)
	for event := range events {
		if _, ok := event.(*AgentChoiceEvent); ok {
			suspend(ErrSuspended)
		}
	}
	require.ErrorIs(t, context.Cause(ctx), ErrSuspended)
	require.Equal(t, map[string]string{"root": "chosen"}, standsAt(t, store).Session.ModelOverrides)

	freshConfigured, freshChosen := &transcriptProvider{}, &transcriptProvider{}
	fresh := switchingRuntime(t, store, map[string]*transcriptProvider{"chosen": freshChosen}, pickerRoot(freshConfigured))
	continued(t, fresh, sess.ID)
	assert.Empty(t, freshConfigured.received())
	assert.Len(t, freshChosen.received(), 1)
}

func TestCheckpointKeepsOnlySettledSwitchesFromAnEarlierRunsBackgroundAgent(t *testing.T) {
	t.Parallel()
	for _, settled := range []bool{false, true} {
		t.Run(fmt.Sprintf("settled=%t", settled), func(t *testing.T) {
			t.Parallel()
			store := watched(t)
			allowSwitch, updated, releaseResult, answered := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
			workerModel := calling(switchCall("switch"))
			answerSwitch := workerModel.answer
			workerModel.answer = func(ctx context.Context) chat.MessageStream {
				select {
				case <-allowSwitch:
				case <-ctx.Done():
				}
				return answerSwitch(ctx)
			}
			worker := agent.New("worker", "Background agent", agent.WithModel(workerModel),
				agent.WithToolSets(modelpicker.New([]string{"chosen"})))
			chosen := &transcriptProvider{answer: func(context.Context) chat.MessageStream {
				close(answered)
				return newStreamBuilder().AddContent("done").AddStopWithUsage(1, 1).Build()
			}}
			launch := toolCall("launch", agenttool.ToolNameRunBackgroundAgent)
			launch.Function.Arguments = `{"agent":"worker","task":"switch models"}`
			ask := calling(launch)
			step := tools.Tool{
				Name:       "step",
				Parameters: map[string]any{},
				Handler: func(context.Context, tools.ToolCall, tools.Runtime) (*tools.ToolCallResult, error) {
					return tools.ResultSuccess("done"), nil
				},
			}
			next := calling(toolCall("step", step.Name))
			pendingAnswer := neverDone()
			var foregroundRequests int
			var releaseOnce sync.Once
			release := func() { releaseOnce.Do(func() { close(releaseResult) }) }
			configured := &transcriptProvider{answer: func(ctx context.Context) chat.MessageStream {
				foregroundRequests++
				switch foregroundRequests {
				case 1:
					return ask.answer(ctx)
				case 3:
					if settled {
						close(allowSwitch)
						release()
						select {
						case <-answered:
						case <-ctx.Done():
						}
					}
					return next.answer(ctx)
				case 4:
					return pendingAnswer.answer(ctx)
				}
				return newStreamBuilder().AddContent("done").AddStopWithUsage(1, 1).Build()
			}}
			root := rootAgent(configured, agent.WithSubAgents(worker), agent.WithToolSets(agenttool.New()), agent.WithTools(step))
			rt := switchingRuntime(t, store, map[string]*transcriptProvider{"chosen": chosen}, root, worker)
			defer func() {
				release()
				assert.NoError(t, rt.Close())
			}()
			var paused atomic.Bool
			store.onUpdate = func() {
				if worker.HasModelOverride() && paused.CompareAndSwap(false, true) {
					close(updated)
					<-releaseResult
				}
			}

			ctx, timeout := context.WithTimeout(t.Context(), 10*time.Second)
			defer timeout()
			sess := session.New(session.WithUserMessage("delegate"), session.WithToolsApproved(true))
			drain(rt.RunStream(ctx, sess))
			require.Empty(t, recordedRuns(t, store))
			if !settled {
				close(allowSwitch)
				select {
				case <-updated:
				case <-ctx.Done():
					t.Fatal("worker did not switch")
				}
			}

			reloaded, err := store.GetSession(ctx, sess.ID)
			require.NoError(t, err)
			session.WithUserMessage("keep going")(reloaded)
			turnCtx, suspend := context.WithCancelCause(ctx)
			defer suspend(nil)
			for event := range rt.RunStream(turnCtx, reloaded) {
				if _, ok := event.(*AgentChoiceEvent); ok {
					suspend(ErrSuspended)
				}
			}
			require.ErrorIs(t, context.Cause(turnCtx), ErrSuspended)
			require.NoError(t, ctx.Err())
			require.Equal(t, map[string]string{"worker": "chosen"}, storedOverrides(t, store, sess.ID))
			assert.Equal(t, settled, standsAt(t, store).Session.ModelOverrides["worker"] == "chosen")

			continued(t, rt, sess.ID)
			assert.Equal(t, settled, worker.HasModelOverride())
		})
	}
}

func TestGiveUpDropsAnUnfinishedModelSwitch(t *testing.T) {
	t.Parallel()
	store := watched(t)
	configured, chosen := calling(switchCall("switch")), &transcriptProvider{}
	root := pickerRoot(configured)
	rt := switchingRuntime(t, store, map[string]*transcriptProvider{"chosen": chosen}, root)
	sess := interruptModelSwitch(t, store, rt, root)

	for range maxRunCrashes {
		_, err := store.ResumeRun(t.Context(), sess.ID, nil)
		require.NoError(t, err)
	}
	_, _, err := rt.ContinueStream(t.Context(), sess.ID)
	require.ErrorContains(t, err, "was given up")
	require.Empty(t, recordedRuns(t, store))

	configured.answer = nil
	reloaded, err := store.GetSession(t.Context(), sess.ID)
	require.NoError(t, err)
	session.WithUserMessage("try again")(reloaded)
	drain(rt.RunStream(t.Context(), reloaded))

	assert.Len(t, configured.received(), 2)
	assert.Empty(t, chosen.received())
	assert.Empty(t, storedOverrides(t, store, sess.ID))
}
