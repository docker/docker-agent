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
	"github.com/docker/docker-agent/pkg/tools/builtin/handoff"
	"github.com/docker/docker-agent/pkg/tools/builtin/modelpicker"
	"github.com/docker/docker-agent/pkg/tools/builtin/transfertask"
)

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

func calling(calls ...tools.ToolCall) *transcriptProvider {
	return &transcriptProvider{answer: func(context.Context) chat.MessageStream {
		batch := newStreamBuilder()
		for _, call := range calls {
			batch.AddToolCallName(call.ID, call.Function.Name).AddToolCallArguments(call.ID, call.Function.Arguments)
		}
		return batch.AddToolCallStopWithUsage(1, 1).Build()
	}}
}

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

type watchedStore struct {
	session.Store
	session.RunStore

	onUpdate     func()
	failUpdate   func(*session.Session) error
	onSave       func(cp checkpoint)
	onResume     func()
	onGetSession func()
}

func (s *watchedStore) GetSession(ctx context.Context, id string) (*session.Session, error) {
	sess, err := s.Store.GetSession(ctx, id)
	if err == nil && s.onGetSession != nil {
		s.onGetSession()
	}
	return sess, err
}

func (s *watchedStore) ResumeRun(ctx context.Context, sessionID string, check func(session.Run) error) (session.Run, error) {
	run, err := s.RunStore.ResumeRun(ctx, sessionID, check)
	if err == nil && s.onResume != nil {
		s.onResume()
	}
	return run, err
}

func watched(t *testing.T) *watchedStore {
	t.Helper()
	sqlite := durableStore(t)
	return &watchedStore{Store: sqlite, RunStore: sqlite.(session.RunStore)}
}

func (s *watchedStore) UpdateSession(ctx context.Context, sess *session.Session) error {
	if s.failUpdate != nil {
		if err := s.failUpdate(sess); err != nil {
			return err
		}
	}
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

type workerRig struct {
	store                             *watchedStore
	rt                                *DurableRuntime
	worker                            *agent.Agent
	configured, chosen, second, third *transcriptProvider
}

func newWorkerRig(t *testing.T) *workerRig {
	t.Helper()
	r := &workerRig{
		store:      watched(t),
		configured: &transcriptProvider{},
		chosen:     &transcriptProvider{},
		second:     &transcriptProvider{},
		third:      &transcriptProvider{},
	}
	r.worker = agent.New("worker", "Background worker",
		agent.WithModel(r.configured),
		agent.WithToolSets(modelpicker.New([]string{"chosen", "second", "third"})))
	root := pickerRoot(&transcriptProvider{}, agent.WithSubAgents(r.worker))
	r.rt = switchingRuntime(t, r.store, map[string]*transcriptProvider{
		"chosen": r.chosen, "second": r.second, "third": r.third,
	}, root, r.worker)
	return r
}

func continueWorkerFresh(t *testing.T, store session.Store, sessionID string) (configured, chosen, second int) {
	t.Helper()
	c, ch, s := &transcriptProvider{}, &transcriptProvider{}, &transcriptProvider{}
	w := agent.New("worker", "Background worker",
		agent.WithModel(c), agent.WithToolSets(modelpicker.New([]string{"chosen", "second"})))
	rt := switchingRuntime(t, store, map[string]*transcriptProvider{"chosen": ch, "second": s},
		pickerRoot(&transcriptProvider{}, agent.WithSubAgents(w)), w)
	continued(t, rt, sessionID)
	return len(c.received()), len(ch.received()), len(s.received())
}

func TestSwitchedModelSurvivesIntoANewRuntime(t *testing.T) {
	t.Parallel()
	store := durableStore(t)
	rt1 := switchingRuntime(t, store, map[string]*transcriptProvider{"chosen": neverDone()}, pickerRoot(calling(switchCall("switch"))))
	sess := session.New(session.WithUserMessage("build it"), session.WithToolsApproved(true))
	suspendedMidAnswer(t, func(ctx context.Context) <-chan Event { return rt1.RunStream(ctx, sess) })

	configured, chosen := &transcriptProvider{}, &transcriptProvider{}
	continued(t, switchingRuntime(t, store, map[string]*transcriptProvider{"chosen": chosen}, pickerRoot(configured)), sess.ID)

	assert.Empty(t, configured.received())
	assert.Len(t, chosen.received(), 1)
	assert.Equal(t, map[string]string{"root": "chosen"}, storedOverrides(t, store, sess.ID))
}

func TestUnfinishedModelSwitchDoesNotSurvive(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name           string
		stored         map[string]string
		checkpointed   map[string]string
		live           string
		expectChosen   bool
		expectedStored map[string]string
	}{
		{name: "switch, new runtime", stored: map[string]string{"root": "chosen"}, checkpointed: map[string]string{}},
		{name: "switch, same runtime", stored: map[string]string{"root": "chosen"}, checkpointed: map[string]string{}, live: "chosen"},
		{name: "revert, same runtime", checkpointed: map[string]string{"root": "chosen"}, expectChosen: true, expectedStored: map[string]string{"root": "chosen"}},
		{name: "legacy checkpoint without field", stored: map[string]string{"root": "chosen"}, expectChosen: true, expectedStored: map[string]string{"root": "chosen"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			store := durableStore(t)
			sessionID := leftAt(t, store, checkpoint{Phase: phaseModel, Session: sessionState{ModelOverrides: tt.checkpointed}})
			setStoredOverrides(t, store, sessionID, tt.stored)

			configured, chosen := &transcriptProvider{}, &transcriptProvider{}
			rt := switchingRuntime(t, store, map[string]*transcriptProvider{"chosen": chosen}, rootAgent(configured))
			if tt.live != "" {
				sess, err := store.GetSession(t.Context(), sessionID)
				require.NoError(t, err)
				require.NoError(t, rt.switchModel(t.Context(), sess, "root", tt.live))
			}

			continued(t, rt, sessionID)

			if tt.expectChosen {
				assert.Empty(t, configured.received())
				assert.Len(t, chosen.received(), 1)
			} else {
				assert.Len(t, configured.received(), 1)
				assert.Empty(t, chosen.received())
			}
			assert.Equal(t, tt.expectedStored, storedOverrides(t, store, sessionID))
		})
	}
}

func TestRevertedModelIsConfiguredAgainOnEveryRuntime(t *testing.T) {
	t.Parallel()
	store := durableStore(t)
	rt1 := switchingRuntime(t, store, map[string]*transcriptProvider{"chosen": calling(toolCall("revert", modelpicker.ToolNameRevertModel))}, pickerRoot(neverDone()))
	sess := session.New(session.WithUserMessage("go back"), session.WithToolsApproved(true))
	require.NoError(t, rt1.switchModel(t.Context(), sess, "root", "chosen"))
	suspendedMidAnswer(t, func(ctx context.Context) <-chan Event { return rt1.RunStream(ctx, sess) })
	require.Contains(t, string(recordedRuns(t, store)[0].Checkpoint), `"model_overrides":{}`)

	freshConfigured, freshChosen := &transcriptProvider{}, &transcriptProvider{}
	continued(t, switchingRuntime(t, store, map[string]*transcriptProvider{"chosen": freshChosen}, pickerRoot(freshConfigured)), sess.ID)

	assert.Len(t, freshConfigured.received(), 1)
	assert.Empty(t, freshChosen.received())
	assert.Empty(t, storedOverrides(t, store, sess.ID))
}

func TestContinueStreamOptionsChooseTheModel(t *testing.T) {
	t.Parallel()
	for _, ref := range []string{"second", ""} {
		t.Run("ref="+ref, func(t *testing.T) {
			t.Parallel()
			store := durableStore(t)
			sessionID := leftAt(t, store, checkpoint{Phase: phaseModel, Session: sessionState{ModelOverrides: map[string]string{"root": "chosen"}}})
			models := map[string]*transcriptProvider{"": {}, "chosen": {}, "second": {}}
			rt := switchingRuntime(t, store, models, rootAgent(models[""]))
			require.NoError(t, rt.SetAgentModel(t.Context(), "root", "chosen"))

			_, events, err := rt.ContinueStream(t.Context(), sessionID, func(sess *session.Session) {
				sess.SetAgentModelOverride("root", ref)
			})
			require.NoError(t, err)
			drain(events)

			for name, model := range models {
				if name == ref {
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
	manyMissing := make(map[string]string, defaultEventChannelCapacity+10)
	for i := range defaultEventChannelCapacity + 10 {
		manyMissing[fmt.Sprintf("gone_%d", i)] = "chosen"
	}
	for _, tt := range []struct {
		name      string
		overrides map[string]string
		noSwitch  bool
	}{
		{name: "unknown model", overrides: map[string]string{"root": "gone"}},
		{name: "missing agent", overrides: map[string]string{"gone": "chosen"}},
		{name: "no switcher config", overrides: map[string]string{"root": "chosen"}, noSwitch: true},
		{name: "non-blocking burst", overrides: manyMissing, noSwitch: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			store := durableStore(t)
			sessionID := leftAt(t, store, checkpoint{Phase: phaseModel, Session: sessionState{ModelOverrides: tt.overrides}})
			configured := &transcriptProvider{}
			var rt *DurableRuntime
			if tt.noSwitch {
				rt = durableRuntime(t, store, rootAgent(configured))
			} else {
				rt = switchingRuntime(t, store, map[string]*transcriptProvider{"chosen": {}}, rootAgent(configured))
				if tt.name == "unknown model" {
					require.NoError(t, rt.SetAgentModel(t.Context(), "root", "chosen"))
				}
			}

			events := continued(t, rt, sessionID)

			assert.Len(t, overrideWarnings(events), len(tt.overrides))
			assert.Len(t, configured.received(), 1)
			assert.Empty(t, recordedRuns(t, store))
		})
	}
}

func TestDiscardRunAndGiveUpDropUnfinishedModelSwitch(t *testing.T) {
	t.Parallel()
	for _, viaGiveUp := range []bool{false, true} {
		t.Run(fmt.Sprintf("giveUp=%t", viaGiveUp), func(t *testing.T) {
			t.Parallel()
			store := watched(t)
			configured, chosen := calling(switchCall("switch")), &transcriptProvider{}
			root := pickerRoot(configured)
			rt := switchingRuntime(t, store, map[string]*transcriptProvider{"chosen": chosen}, root)
			sess := interruptModelSwitch(t, store, rt, root)

			if viaGiveUp {
				for range maxRunCrashes {
					_, err := store.ResumeRun(t.Context(), sess.ID, func(session.Run) error { return nil })
					require.NoError(t, err)
				}
				_, _, err := rt.ContinueStream(t.Context(), sess.ID)
				require.Error(t, err)
			} else {
				require.NoError(t, rt.DiscardRun(t.Context(), sess.ID))
			}

			configured.answer = nil
			reloaded, err := store.GetSession(t.Context(), sess.ID)
			require.NoError(t, err)
			session.WithUserMessage("try again")(reloaded)
			drain(rt.RunStream(t.Context(), reloaded))

			assert.Len(t, configured.received(), 2)
			assert.Empty(t, chosen.received())
			assert.Empty(t, storedOverrides(t, store, sess.ID))
		})
	}

	for _, continueRun := range []bool{false, true} {
		name := "discard drops in-flight first background write"
		if continueRun {
			name = "continue drops in-flight first background write"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rig := newWorkerRig(t)
			ctx := t.Context()

			sessionID := leftAt(t, rig.store, checkpoint{Phase: phaseModel, Session: sessionState{ModelOverrides: map[string]string{}}})
			rootSess, err := rig.store.GetSession(ctx, sessionID)
			require.NoError(t, err)

			inWrite, releaseWrite, resumed, loaded := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
			var writeHooked, loadHooked atomic.Bool
			rig.store.failUpdate = func(s *session.Session) error {
				if ref, _ := s.AgentModelOverride("worker"); ref == "chosen" && writeHooked.CompareAndSwap(false, true) {
					close(inWrite)
					select {
					case <-releaseWrite:
					case <-ctx.Done():
					}
				}
				return nil
			}
			rig.store.onResume = func() { close(resumed) }
			rig.store.onGetSession = func() {
				if writeHooked.Load() && loadHooked.CompareAndSwap(false, true) {
					close(loaded)
				}
			}

			childSess := session.New(session.WithParentID(sessionID), session.WithRootOf(rootSess))
			call := modelSwitchCall{sessionID: childSess.ID, id: "bg-switch"}
			switchDone := make(chan error, 1)
			go func() {
				switchDone <- rig.rt.switchModel(context.WithValue(ctx, modelSwitchCallKey{}, call), childSess, "worker", "chosen")
			}()
			select {
			case <-inWrite:
			case <-ctx.Done():
				t.Fatal("timed out waiting for worker write")
			}

			if continueRun {
				_, events, err := rig.rt.ContinueStream(ctx, sessionID, func(*session.Session) {
					close(releaseWrite)
					require.NoError(t, <-switchDone)
				})
				require.NoError(t, err)
				drain(events)
				assert.Empty(t, storedOverrides(t, rig.store, sessionID))
				return
			}

			discardDone := make(chan error, 1)
			go func() {
				discardDone <- rig.rt.DiscardRun(ctx, sessionID)
			}()
			select {
			case <-resumed:
			case <-ctx.Done():
				t.Fatal("timed out waiting for DiscardRun to resume")
			}
			select {
			case <-loaded:
			case <-time.After(20 * time.Millisecond):
			case <-ctx.Done():
			}
			close(releaseWrite)

			require.NoError(t, <-switchDone)
			require.NoError(t, <-discardDone)
			assert.Empty(t, storedOverrides(t, rig.store, sessionID))
		})
	}
}

func TestCheckpointHoldsAModelSwitchOnlyWithItsCallsResult(t *testing.T) {
	t.Parallel()
	store := watched(t)
	switched, siblingDone := make(chan struct{}), make(chan struct{})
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
		} else if cp.Calls["call_work"].Progress >= toolexec.CallRecorded {
			withoutSwitch++
			assert.Empty(t, cp.Session.ModelOverrides)
			doneOnce.Do(func() { close(siblingDone) })
		}
	}

	rt := switchingRuntime(t, store, map[string]*transcriptProvider{"chosen": {}}, root)
	drain(rt.RunStream(t.Context(), session.New(session.WithUserMessage("work"), session.WithToolsApproved(true))))
	assert.Positive(t, withoutSwitch)
	assert.Positive(t, withSwitch)

	t.Run("older parallel switch finishing after newer keeps newer selection", func(t *testing.T) {
		t.Parallel()
		s := watched(t)
		r := switchingRuntime(t, s, map[string]*transcriptProvider{"chosen": {}, "second": {}}, pickerRoot(&transcriptProvider{}))
		ctx := t.Context()
		sess := session.New(session.WithUserMessage("work"))
		require.NoError(t, s.AddSession(ctx, sess))

		rec := r.newRunRecord(sess, nil)
		require.NoError(t, rec.begin(ctx, nil))

		oldCtx := context.WithValue(ctx, modelSwitchCallKey{}, modelSwitchCall{rec: rec, id: "call_old"})
		newCtx := context.WithValue(ctx, modelSwitchCallKey{}, modelSwitchCall{rec: rec, id: "call_new"})
		_, _, _, err := r.applyModelSwitch(oldCtx, sess, "root", "chosen")
		require.NoError(t, err)
		_, _, _, err = r.applyModelSwitch(newCtx, sess, "root", "second")
		require.NoError(t, err)

		require.NoError(t, rec.CallRecorded(ctx, "call_new", tools.ResultSuccess("second"), func() {}))
		assert.Equal(t, map[string]string{"root": "second"}, standsAt(t, s).Session.ModelOverrides)

		require.NoError(t, rec.CallRecorded(ctx, "call_old", tools.ResultSuccess("chosen"), func() {}))
		assert.Equal(t, map[string]string{"root": "second"}, standsAt(t, s).Session.ModelOverrides)
	})
}

func TestModelSwitchOfAnInterruptedSubAgentDoesNotSurvive(t *testing.T) {
	t.Parallel()
	store := durableStore(t)
	transfer := toolCall("delegate", transfertask.ToolNameTransferTask)
	transfer.Function.Arguments = `{"agent":"librarian","task":"look it up"}`
	librarian := agent.New("librarian", "Looks things up",
		agent.WithModel(calling(switchCall("sub_switch"))),
		agent.WithToolSets(modelpicker.New([]string{"chosen"})))
	root := rootAgent(calling(transfer), agent.WithToolSets(transfertask.New()), agent.WithSubAgents(librarian))
	rt := switchingRuntime(t, store, map[string]*transcriptProvider{"chosen": neverDone()}, root, librarian)

	sess := session.New(session.WithUserMessage("look it up"), session.WithToolsApproved(true))
	suspendedMidAnswer(t, func(ctx context.Context) <-chan Event { return rt.RunStream(ctx, sess) })

	assert.Equal(t, map[string]string{"librarian": "chosen"}, storedOverrides(t, store, sess.ID))
	assert.Empty(t, standsAt(t, store).Session.ModelOverrides)
}

func TestUnfinishedBackgroundModelSwitchDoesNotSurvive(t *testing.T) {
	t.Parallel()
	store := watched(t)
	workerUpdated, releaseWorker := make(chan struct{}), make(chan struct{})
	var paused atomic.Bool
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseWorker) }) }
	defer release()

	worker := agent.New("worker", "Background worker",
		agent.WithModel(calling(switchCall("bg_switch"))),
		agent.WithToolSets(modelpicker.New([]string{"chosen"})))
	store.onUpdate = func() {
		if worker.HasModelOverride() && paused.CompareAndSwap(false, true) {
			close(workerUpdated)
			<-releaseWorker
		}
	}

	launch := toolCall("launch", agenttool.ToolNameRunBackgroundAgent)
	launch.Function.Arguments = `{"agent":"worker","task":"switch model"}`
	handoffCall := toolCall("handoff_call", handoff.ToolNameHandoff)
	handoffCall.Function.Arguments = `{"agent":"worker"}`
	var rootCalls atomic.Int32
	rootModel := &transcriptProvider{answer: func(ctx context.Context) chat.MessageStream {
		if rootCalls.Add(1) == 1 {
			return calling(launch).answer(ctx)
		}
		select {
		case <-workerUpdated:
		case <-ctx.Done():
		}
		return calling(handoffCall).answer(ctx)
	}}

	root := rootAgent(rootModel, agent.WithSubAgents(worker), agent.WithHandoffs(worker),
		agent.WithToolSets(agenttool.New(), handoff.New()))
	rt1 := switchingRuntime(t, store, map[string]*transcriptProvider{"chosen": neverDone()}, root, worker)
	defer func() {
		release()
		assert.NoError(t, rt1.Close())
	}()

	sess := session.New(session.WithUserMessage("run worker"), session.WithToolsApproved(true))
	suspendedMidAnswer(t, func(ctx context.Context) <-chan Event { return rt1.RunStream(ctx, sess) })
	assert.Empty(t, standsAt(t, store).Session.ModelOverrides)
	assert.Equal(t, map[string]string{"worker": "chosen"}, storedOverrides(t, store, sess.ID))

	configured, chosen, _ := continueWorkerFresh(t, store, sess.ID)
	assert.Equal(t, 1, configured)
	assert.Zero(t, chosen)
}

func TestDetachedModelPersistenceOrdering(t *testing.T) {
	t.Parallel()
	t.Run("delayed write after discard is dropped", func(t *testing.T) {
		t.Parallel()
		rig := newWorkerRig(t)
		ctx := t.Context()
		sessionID := leftAt(t, rig.store, checkpoint{Phase: phaseModel, Session: sessionState{ModelOverrides: map[string]string{}}})
		staleRoot, err := rig.store.GetSession(ctx, sessionID)
		require.NoError(t, err)

		childCtx := context.WithValue(ctx, modelSwitchCallKey{}, modelSwitchCall{sessionID: "bg-child", id: "bg-switch"})
		epoch, rev, appliedRev, err := rig.rt.applyModelSwitch(childCtx, staleRoot, "worker", "chosen")
		require.NoError(t, err)
		require.NoError(t, rig.rt.DiscardRun(ctx, sessionID))

		rig.rt.persistModelDelta(ctx, staleRoot, map[string]string{"worker": "chosen"}, map[string]uint64{"worker": rev}, map[string]uint64{"worker": appliedRev}, epoch)
		assert.Empty(t, storedOverrides(t, rig.store, sessionID))
		assert.False(t, rig.worker.HasModelOverride())
	})

	t.Run("canceled worker preserves recovered baseline", func(t *testing.T) {
		t.Parallel()
		rig := newWorkerRig(t)
		ctx := t.Context()
		sessionID := leftAt(t, rig.store, checkpoint{Phase: phaseModel, Session: sessionState{ModelOverrides: map[string]string{"worker": "chosen"}}})
		launchRoot, err := rig.store.GetSession(ctx, sessionID)
		require.NoError(t, err)
		childSess := session.New(session.WithParentID(launchRoot.ID), session.WithRootOf(launchRoot))

		continued(t, rig.rt, sessionID)
		childCtx := context.WithValue(ctx, modelSwitchCallKey{}, modelSwitchCall{sessionID: childSess.ID, id: "bg-switch"})
		require.NoError(t, rig.rt.switchModel(childCtx, childSess, "worker", "second"))
		rig.rt.discardPendingModelSwitches(ctx, launchRoot, childSess.ID)

		assert.Equal(t, map[string]string{"worker": "chosen"}, storedOverrides(t, rig.store, sessionID))
		drain(rig.rt.RunStream(ctx, session.New(session.WithAgentName("worker"), session.WithUserMessage("after cancel"))))
		assert.Len(t, rig.chosen.received(), 1)
		assert.Empty(t, rig.second.received())
	})

	t.Run("out-of-order delta writes keep latest selection", func(t *testing.T) {
		t.Parallel()
		rig := newWorkerRig(t)
		ctx := t.Context()
		rootSess := session.New(session.WithUserMessage("root"))
		require.NoError(t, rig.store.AddSession(ctx, rootSess))

		epoch1, rev1, applied1, err := rig.rt.applyModelSwitch(ctx, rootSess, "worker", "chosen")
		require.NoError(t, err)
		epoch2, rev2, applied2, err := rig.rt.applyModelSwitch(ctx, rootSess, "worker", "second")
		require.NoError(t, err)

		rig.rt.persistModelDelta(ctx, rootSess, map[string]string{"worker": "second"}, map[string]uint64{"worker": rev2}, map[string]uint64{"worker": applied2}, epoch2)
		rig.rt.persistModelDelta(ctx, rootSess, map[string]string{"worker": "chosen"}, map[string]uint64{"worker": rev1}, map[string]uint64{"worker": applied1}, epoch1)
		assert.Equal(t, map[string]string{"worker": "second"}, storedOverrides(t, rig.store, rootSess.ID))
	})
}

func TestReconcileDetachedModelSwitches(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name           string
		liveRegistered bool
		writeFailure   bool
		hostAction     string // "", "reload", "other_reload"
		wantOverride   string
		wantDefault    bool
	}{
		{name: "reused stale session", wantDefault: true},
		{name: "host reselects and reloads after write failure", writeFailure: true, hostAction: "reload", wantOverride: "second"},
		{name: "live A revert write failure then B switches and A reloads", liveRegistered: true, writeFailure: true, hostAction: "other_reload", wantDefault: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			rig := newWorkerRig(t)
			ctx := t.Context()

			sessA := session.New(session.WithUserMessage("run"))
			require.NoError(t, rig.store.AddSession(ctx, sessA))
			require.NoError(t, rig.rt.switchModel(ctx, sessA, "worker", "second"))

			if tt.writeFailure {
				var failedOnce atomic.Bool
				rig.store.failUpdate = func(s *session.Session) error {
					if _, ok := s.AgentModelOverride("worker"); !ok && failedOnce.CompareAndSwap(false, true) {
						return errors.New("injected write failure")
					}
					return nil
				}
			}

			var liveEntry *liveSessionEntry
			if tt.liveRegistered {
				liveEntry = rig.rt.registerLiveSessionWithIdleRetry(sessA, defaultIdleStreamRetryPolicy())
			}

			childSess := session.New(session.WithParentID(sessA.ID), session.WithRootOf(sessA))
			revertCall := modelSwitchCall{sessionID: childSess.ID, id: "bg-revert"}
			require.NoError(t, rig.rt.switchModel(context.WithValue(ctx, modelSwitchCallKey{}, revertCall), childSess, "worker", ""))
			rig.rt.settleEndedModelSwitches(sessA.ID, revertCall)
			if liveEntry != nil {
				rig.rt.finishLiveSession(ctx, liveEntry)
			}

			nextSess := sessA
			switch tt.hostAction {
			case "reload":
				nextSess.SetAgentModelOverride("worker", "second")
				require.NoError(t, rig.rt.SetAgentModel(ctx, "worker", "second"))
				require.NoError(t, rig.store.UpdateSession(ctx, nextSess))
				var err error
				nextSess, err = rig.store.GetSession(ctx, sessA.ID)
				require.NoError(t, err)
			case "other_reload":
				sessB := session.New(session.WithAgentName("worker"), session.WithUserMessage("session B"))
				require.NoError(t, rig.store.AddSession(ctx, sessB))
				require.NoError(t, rig.rt.switchModel(ctx, sessB, "worker", "second"))
				var err error
				nextSess, err = rig.store.GetSession(ctx, sessA.ID)
				require.NoError(t, err)

				session.WithAgentName("worker")(nextSess)
				rig.second.answer = neverDone().answer
				suspendedMidAnswer(t, func(runCtx context.Context) <-chan Event { return rig.rt.RunStream(runCtx, nextSess) })
				rig.second.answer = nil
				secondBeforeContinue := len(rig.second.received())
				_, events, err := rig.rt.ContinueStream(ctx, sessA.ID)
				require.NoError(t, err)
				drain(events)
				drain(rig.rt.RunStream(ctx, sessB))

				assert.Len(t, rig.configured.received(), 1)
				assert.Len(t, rig.second.received(), secondBeforeContinue+1)
				assert.Empty(t, storedOverrides(t, rig.store, sessA.ID))
				assert.Equal(t, map[string]string{"worker": "second"}, storedOverrides(t, rig.store, sessB.ID))
				return
			}

			rig.rt.persistSessionStart(ctx, nextSess, true, nil)

			got, _ := nextSess.AgentModelOverride("worker")
			assert.Equal(t, tt.wantOverride, got)
			if tt.wantOverride == "" {
				assert.Empty(t, storedOverrides(t, rig.store, sessA.ID))
			} else {
				assert.Equal(t, map[string]string{"worker": tt.wantOverride}, storedOverrides(t, rig.store, sessA.ID))
			}
			rig.rt.modelSwitchMu.Lock()
			defaults, _ := rig.rt.settledModelDefaults(sessA.ID, modelOverridesOf(nextSess))
			rig.rt.modelSwitchMu.Unlock()
			if tt.wantDefault {
				assert.Equal(t, []string{"worker"}, defaults)
			} else {
				assert.Empty(t, defaults)
			}
		})
	}
}

func TestSharedRuntimeModelIsolation(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name    string
		discard bool
		viaHost bool
	}{
		{name: "continue preserves B switchModel"},
		{name: "discard preserves host SetAgentModel", discard: true, viaHost: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			store := watched(t)
			configured, chosen, second := calling(switchCall("switch")), &transcriptProvider{}, &transcriptProvider{}
			other := agent.New("other", "Another agent", agent.WithModel(&transcriptProvider{}))
			root := pickerRoot(configured)
			rt := switchingRuntime(t, store, map[string]*transcriptProvider{"chosen": chosen, "second": second}, root, other)
			require.NoError(t, rt.SetAgentModel(t.Context(), "other", "chosen"))

			sessA := interruptModelSwitch(t, store, rt, root)
			configured.answer = nil
			sessB := session.New(session.WithUserMessage("session B"))
			if tt.viaHost {
				require.NoError(t, rt.SetAgentModel(t.Context(), "root", "second"))
			} else {
				require.NoError(t, rt.switchModel(t.Context(), sessB, "root", "second"))
			}

			if tt.discard {
				require.NoError(t, rt.DiscardRun(t.Context(), sessA.ID))
			} else {
				continued(t, rt, sessA.ID)
			}
			assert.True(t, other.HasModelOverride())

			drain(rt.RunStream(t.Context(), sessB))
			expected := 2
			if tt.discard {
				expected = 1
			}
			assert.Len(t, second.received(), expected)
		})
	}
}

func TestExplicitDefaultHonorsConfiguredModelWithoutErasingOtherSession(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name      string
		overrides map[string]string
	}{
		{name: "checkpoint has override", overrides: map[string]string{"root": "chosen"}},
		{name: "checkpoint has no override", overrides: map[string]string{}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			store := watched(t)
			configured, chosen, second := &transcriptProvider{}, &transcriptProvider{}, &transcriptProvider{}
			rt := switchingRuntime(t, store, map[string]*transcriptProvider{"chosen": chosen, "second": second}, pickerRoot(configured))
			ctx := t.Context()

			sessionID := leftAt(t, store, checkpoint{Phase: phaseModel, Session: sessionState{ModelOverrides: tt.overrides}})
			sessB := session.New(session.WithUserMessage("session B"))
			require.NoError(t, rt.switchModel(ctx, sessB, "root", "second"))

			_, events, err := rt.ContinueStream(ctx, sessionID, func(sess *session.Session) {
				sess.SetAgentModelOverride("root", "")
			})
			require.NoError(t, err)
			drain(events)
			drain(rt.RunStream(ctx, sessB))

			assert.Len(t, configured.received(), 1)
			assert.Len(t, second.received(), 1)
			assert.Empty(t, chosen.received())
		})
	}
}

func TestUnfinishedBackgroundSwitchPreservesNewerSameRefHostSelection(t *testing.T) {
	t.Parallel()
	setupPending := func(t *testing.T) (*workerRig, *session.Session, *session.Session) {
		t.Helper()
		rig := newWorkerRig(t)
		ctx := t.Context()
		sessA := session.New(session.WithAgentName("worker"), session.WithUserMessage("run"))
		require.NoError(t, rig.store.AddSession(ctx, sessA))
		require.NoError(t, rig.rt.switchModel(ctx, sessA, "worker", "second"))
		childSess := session.New(session.WithParentID(sessA.ID), session.WithRootOf(sessA))
		call := modelSwitchCall{sessionID: childSess.ID, id: "bg-switch"}
		require.NoError(t, rig.rt.switchModel(context.WithValue(ctx, modelSwitchCallKey{}, call), childSess, "worker", "chosen"))
		return rig, sessA, childSess
	}

	t.Run("reconciled unfinished switch stays provisional", func(t *testing.T) {
		t.Parallel()
		rig, sessA, childSess := setupPending(t)
		rig.chosen.answer = neverDone().answer
		suspendedMidAnswer(t, func(runCtx context.Context) <-chan Event { return rig.rt.RunStream(runCtx, sessA) })
		assert.Equal(t, map[string]string{"worker": "second"}, standsAt(t, rig.store).Session.ModelOverrides)

		rig.rt.discardPendingModelSwitches(t.Context(), sessA, childSess.ID)
		assert.Equal(t, map[string]string{"worker": "second"}, storedOverrides(t, rig.store, sessA.ID))
		configured, chosen, second := continueWorkerFresh(t, rig.store, sessA.ID)
		assert.Zero(t, configured)
		assert.Zero(t, chosen)
		assert.Equal(t, 1, second)
	})

	t.Run("host SetAgentModel for B does not promote A unfinished switch", func(t *testing.T) {
		t.Parallel()
		rig, sessA, _ := setupPending(t)
		ctx := t.Context()
		require.NoError(t, rig.rt.SetAgentModel(ctx, "worker", "third"))

		reloadedA, err := rig.store.GetSession(ctx, sessA.ID)
		require.NoError(t, err)
		session.WithAgentName("worker")(reloadedA)
		rig.third.answer = neverDone().answer
		suspendedMidAnswer(t, func(runCtx context.Context) <-chan Event { return rig.rt.RunStream(runCtx, reloadedA) })
		assert.Equal(t, map[string]string{"worker": "second"}, standsAt(t, rig.store).Session.ModelOverrides)

		configured, chosen, second := continueWorkerFresh(t, rig.store, sessA.ID)
		assert.Zero(t, configured)
		assert.Zero(t, chosen)
		assert.Equal(t, 1, second)
	})

	t.Run("host saving same ref while detached write is in flight survives reload", func(t *testing.T) {
		t.Parallel()
		rig := newWorkerRig(t)
		ctx := t.Context()

		sessA := session.New(session.WithAgentName("worker"), session.WithUserMessage("run"))
		require.NoError(t, rig.store.AddSession(ctx, sessA))
		require.NoError(t, rig.rt.switchModel(ctx, sessA, "worker", "second"))

		inWrite, hostSaved := make(chan struct{}), make(chan struct{})
		var hooked atomic.Bool
		rig.store.failUpdate = func(s *session.Session) error {
			if ref, _ := s.AgentModelOverride("worker"); ref == "chosen" && hooked.CompareAndSwap(false, true) {
				close(inWrite)
				select {
				case <-hostSaved:
				case <-ctx.Done():
				}
			}
			return nil
		}

		childSess := session.New(session.WithParentID(sessA.ID), session.WithRootOf(sessA))
		call := modelSwitchCall{sessionID: childSess.ID, id: "bg-switch"}
		switchDone := make(chan error, 1)
		go func() {
			switchDone <- rig.rt.switchModel(context.WithValue(ctx, modelSwitchCallKey{}, call), childSess, "worker", "chosen")
		}()

		select {
		case <-inWrite:
		case <-ctx.Done():
			t.Fatal("timed out waiting for detached store write")
		}

		sessA.SetAgentModelOverride("worker", "chosen")
		sessA.SetAgentModelOverride("root", "second")
		require.NoError(t, rig.rt.SetAgentModel(ctx, "worker", "chosen"))
		require.NoError(t, rig.store.UpdateSession(ctx, sessA))
		close(hostSaved)

		select {
		case err := <-switchDone:
			require.NoError(t, err)
		case <-ctx.Done():
			t.Fatal("timed out waiting for detached switch")
		}

		reloadedA, err := rig.store.GetSession(ctx, sessA.ID)
		require.NoError(t, err)
		assert.Equal(t, map[string]string{"worker": "chosen", "root": "second"}, storedOverrides(t, rig.store, sessA.ID))
		session.WithAgentName("worker")(reloadedA)
		rig.chosen.answer = neverDone().answer
		suspendedMidAnswer(t, func(runCtx context.Context) <-chan Event { return rig.rt.RunStream(runCtx, reloadedA) })
		assert.Equal(t, map[string]string{"worker": "chosen", "root": "second"}, standsAt(t, rig.store).Session.ModelOverrides)

		configured, chosen, second := continueWorkerFresh(t, rig.store, sessA.ID)
		assert.Zero(t, configured)
		assert.Equal(t, 1, chosen)
		assert.Zero(t, second)
	})

	for _, hostReselects := range []bool{false, true} {
		name := "foreground registered during detached write stays provisional"
		if hostReselects {
			name = "foreground registered during detached write preserves host same-ref choice"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rig := newWorkerRig(t)
			ctx := t.Context()

			sessA := session.New(session.WithAgentName("worker"), session.WithUserMessage("run"))
			require.NoError(t, rig.store.AddSession(ctx, sessA))
			require.NoError(t, rig.rt.switchModel(ctx, sessA, "worker", "second"))

			inWrite, registered := make(chan struct{}), make(chan struct{})
			var hooked atomic.Bool
			rig.store.failUpdate = func(s *session.Session) error {
				if ref, _ := s.AgentModelOverride("worker"); ref == "chosen" && hooked.CompareAndSwap(false, true) {
					close(inWrite)
					select {
					case <-registered:
					case <-ctx.Done():
					}
				}
				return nil
			}

			childSess := session.New(session.WithParentID(sessA.ID), session.WithRootOf(sessA))
			call := modelSwitchCall{sessionID: childSess.ID, id: "bg-switch"}
			switchDone := make(chan error, 1)
			go func() {
				switchDone <- rig.rt.switchModel(context.WithValue(ctx, modelSwitchCallKey{}, call), childSess, "worker", "chosen")
			}()
			select {
			case <-inWrite:
			case <-ctx.Done():
				t.Fatal("timed out waiting for detached store write")
			}

			rig.chosen.answer = neverDone().answer
			runDone := make(chan struct{})
			go func() {
				defer close(runDone)
				suspendedMidAnswer(t, func(runCtx context.Context) <-chan Event { return rig.rt.RunStream(runCtx, sessA) })
			}()
			require.Eventually(t, func() bool {
				return rig.rt.liveSessions.session(sessA.ID) == sessA
			}, 5*time.Second, time.Millisecond)

			if hostReselects {
				sessA.SetAgentModelOverride("worker", "chosen")
				require.NoError(t, rig.rt.SetAgentModel(ctx, "worker", "chosen"))
				require.NoError(t, rig.store.UpdateSession(ctx, sessA))
			}
			close(registered)
			require.NoError(t, <-switchDone)
			<-runDone

			wantModel := "second"
			if hostReselects {
				wantModel = "chosen"
			}
			assert.Equal(t, map[string]string{"worker": wantModel}, standsAt(t, rig.store).Session.ModelOverrides)
			configured, chosen, second := continueWorkerFresh(t, rig.store, sessA.ID)
			assert.Zero(t, configured)
			if hostReselects {
				assert.Equal(t, 1, chosen)
				assert.Zero(t, second)
			} else {
				assert.Zero(t, chosen)
				assert.Equal(t, 1, second)
			}
		})
	}
}

func TestDiscardRunBehindActiveModelScope(t *testing.T) {
	t.Parallel()
	store := watched(t)
	configured, chosen, second, third := &transcriptProvider{}, &transcriptProvider{}, &transcriptProvider{}, &transcriptProvider{}
	root := pickerRoot(configured)
	rt := switchingRuntime(t, store, map[string]*transcriptProvider{"chosen": chosen, "second": second, "third": third}, root)
	ctx := t.Context()

	sessionID := leftAt(t, store, checkpoint{Phase: phaseModel, Session: sessionState{ModelOverrides: map[string]string{"root": "chosen"}}})
	sess, err := store.GetSession(ctx, sessionID)
	require.NoError(t, err)
	require.NoError(t, rt.switchModel(ctx, sess, "root", "second"))

	restore, err := rt.WithAgentModel(ctx, "root", "third")
	require.NoError(t, err)
	require.NoError(t, rt.DiscardRun(ctx, sessionID))
	assert.True(t, root.HasModelOverride(), "active scope stays in force")
	restore()

	drain(rt.RunStream(ctx, session.New(session.WithUserMessage("after scope"))))
	assert.Len(t, chosen.received(), 1)
	assert.Empty(t, second.received())
	assert.Empty(t, third.received())
}
