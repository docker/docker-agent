package runtime

import (
	"context"
	"encoding/json"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/config/types"
	"github.com/docker/docker-agent/pkg/hooks"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/team"
	"github.com/docker/docker-agent/pkg/tools"
	"github.com/docker/docker-agent/pkg/tools/builtin/deferred"
	"github.com/docker/docker-agent/pkg/tools/builtin/transfertask"
)

// setStatefulToolSet keeps a set of activated tool names per state scope.
// When snapshotTaken is set, its first SnapshotState call captures the set,
// closes snapshotTaken and waits on snapshotProceed before returning it.
type setStatefulToolSet struct {
	mu     sync.Mutex
	states map[string][]string

	snapshotPaused  atomic.Bool
	snapshotTaken   chan struct{}
	snapshotProceed chan struct{}
}

func (s *setStatefulToolSet) StateKey() string { return "set" }

func (s *setStatefulToolSet) activate(ctx context.Context, name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.states == nil {
		s.states = make(map[string][]string)
	}
	scope := tools.StateScope(ctx)
	if !slices.Contains(s.states[scope], name) {
		s.states[scope] = append(s.states[scope], name)
	}
}

func (s *setStatefulToolSet) Tools(ctx context.Context) ([]tools.Tool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var list []tools.Tool
	for _, name := range s.states[tools.StateScope(ctx)] {
		list = append(list, tools.Tool{Name: name, Parameters: map[string]any{"type": "object"}})
	}
	return list, nil
}

func (s *setStatefulToolSet) SnapshotState(ctx context.Context) (string, error) {
	s.mu.Lock()
	names := slices.Sorted(slices.Values(s.states[tools.StateScope(ctx)]))
	s.mu.Unlock()
	encoded, err := json.Marshal(names)
	if err != nil {
		return "", err
	}
	// Only the first call pauses; later calls must not wait on it (a
	// sync.Once would block them too and hide the race under test).
	if s.snapshotTaken != nil && s.snapshotPaused.CompareAndSwap(false, true) {
		close(s.snapshotTaken)
		<-s.snapshotProceed
	}
	if len(names) == 0 {
		return "", nil
	}
	return string(encoded), nil
}

func (s *setStatefulToolSet) RestoreState(ctx context.Context, data string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.states == nil {
		s.states = make(map[string][]string)
	}
	scope := tools.StateScope(ctx)
	if data == "" {
		delete(s.states, scope)
		return nil
	}
	var names []string
	if err := json.Unmarshal([]byte(data), &names); err != nil {
		return err
	}
	s.states[scope] = names
	return nil
}

// savedSet returns the activations persisted for sess in store.
func savedSet(t *testing.T, store session.Store, sessID string) string {
	t.Helper()
	reloaded, err := store.GetSession(t.Context(), sessID)
	require.NoError(t, err)
	return reloaded.AttributesSnapshot()[toolsetStateAttributeKey("root", "set")]
}

// A stream that joins a scope an off-stream listing already holds must not
// restore persisted state over an activation a slash command made but has
// not saved yet.
func TestLocalRuntime_LateStreamJoinKeepsUnsavedCommandActivation(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	store := durableStore(t)
	ts := &setStatefulToolSet{}

	var sawFoo bool
	var sawMu sync.Mutex
	model := &captureToolsProvider{
		onRequest: func(names []string) {
			sawMu.Lock()
			defer sawMu.Unlock()
			sawFoo = sawFoo || slices.Contains(names, "foo")
		},
		stream: newStreamBuilder().AddContent("ok").AddStopWithUsage(1, 1).Build(),
	}
	root := agent.New("root", "You are a test agent", agent.WithModel(model), agent.WithToolSets(ts))
	rt, err := NewLocalRuntime(ctx, team.New(team.WithAgents(root)),
		WithSessionStore(store), WithSessionCompaction(false), WithModelStore(mockModelStore{}))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, rt.Close()) })

	sess := session.New(session.WithUserMessage("hello"), session.WithToolsApproved(true))
	require.NoError(t, store.AddSession(ctx, sess))

	// 1. An off-stream listing takes the scope first and holds it.
	listingHeld, listingRelease := make(chan struct{}), make(chan struct{})
	listingDone := make(chan struct{})
	go func() {
		defer close(listingDone)
		_, _ = rt.withSessionToolsetScope(ctx, sess, root, func(context.Context) ([]tools.Tool, error) {
			close(listingHeld)
			<-listingRelease
			return nil, nil
		})
	}()
	<-listingHeld

	// 2. A slash command activates foo and pauses before saving its snapshot.
	cmdActivated, cmdProceed := make(chan struct{}), make(chan struct{})
	cmdDone := make(chan struct{})
	go func() {
		defer close(cmdDone)
		resolved := rt.withSessionCommandScope(ctx, sess, func(scopedCtx context.Context) string {
			ts.activate(scopedCtx, "foo")
			close(cmdActivated)
			<-cmdProceed
			return "activated foo"
		})
		assert.Equal(t, "activated foo", resolved)
	}()
	<-cmdActivated

	// 3. A turn starts while both hold the scope; wait until it listed tools.
	events := rt.RunStream(ctx, sess)
	for ev := range events {
		if _, ok := ev.(*ToolsetInfoEvent); ok {
			break
		}
	}
	streamDone := make(chan struct{})
	go func() {
		defer close(streamDone)
		drain(events)
	}()

	// 4. The command saves, then everyone releases.
	close(cmdProceed)
	<-cmdDone
	close(listingRelease)
	<-listingDone
	<-streamDone

	sawMu.Lock()
	assert.True(t, sawFoo, "the turn must offer the tool the command activated")
	sawMu.Unlock()
	assert.Contains(t, savedSet(t, store, sess.ID), `"foo"`)
}

// Two slash commands on one session must not lose an activation when the
// command that snapshotted first publishes last.
func TestLocalRuntime_ConcurrentCommandSavesKeepEveryActivation(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	store := durableStore(t)
	ts := &setStatefulToolSet{
		snapshotTaken:   make(chan struct{}),
		snapshotProceed: make(chan struct{}),
	}

	root := agent.New("root", "You are a test agent", agent.WithModel(&queueProvider{id: "test/mock-model"}), agent.WithToolSets(ts))
	rt, err := NewLocalRuntime(ctx, team.New(team.WithAgents(root)),
		WithSessionStore(store), WithSessionCompaction(false), WithModelStore(mockModelStore{}))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, rt.Close()) })

	sess := session.New(session.WithUserMessage("hello"))
	require.NoError(t, store.AddSession(ctx, sess))

	command := func(name string, done chan<- struct{}) {
		defer close(done)
		resolved := rt.withSessionCommandScope(ctx, sess, func(scopedCtx context.Context) string {
			ts.activate(scopedCtx, name)
			return "activated " + name
		})
		assert.Equal(t, "activated "+name, resolved)
	}

	// Command A activates a and pauses holding the snapshot {a}.
	aDone := make(chan struct{})
	go command("a", aDone)
	<-ts.snapshotTaken

	// Command B activates b and tries to save {a,b} while A is paused.
	bDone := make(chan struct{})
	go command("b", bDone)
	select {
	case <-bDone:
	// With the fix B waits on the save lock, which has no observable point;
	// the fix passes at any timing, and without it B finishes well within this.
	case <-time.After(200 * time.Millisecond):
	}

	close(ts.snapshotProceed)
	<-aDone
	<-bDone

	saved := savedSet(t, store, sess.ID)
	assert.Contains(t, saved, `"a"`)
	assert.Contains(t, saved, `"b"`)
}

// A tool listing that loaded the session row before a suspended durable run is
// continued must not keep the continuation from restoring the activation its
// checkpoint holds: the row has not seen it yet.
func TestDurableRuntime_ContinueStreamWhileStaleListingHoldsScope(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	store := durableStore(t)

	var pingCalls atomic.Int32
	running := make(chan struct{})
	pauseTool := tools.Tool{
		Name:        "pause_here",
		Parameters:  map[string]any{"type": "object"},
		Annotations: tools.ToolAnnotations{IdempotentHint: true},
		Handler: func(toolCtx context.Context, _ tools.ToolCall, _ tools.Runtime) (*tools.ToolCallResult, error) {
			close(running)
			<-toolCtx.Done()
			return nil, toolCtx.Err()
		},
	}
	model1 := &queueProvider{
		id: "test/mock-model",
		streams: []chat.MessageStream{
			newStreamBuilder().
				AddToolCallName("call_1", deferred.ToolNameAddTool).
				AddToolCallArguments("call_1", `{"name":"secret_ping"}`).
				AddToolCallStopWithUsage(1, 1).
				Build(),
			newStreamBuilder().
				AddToolCallName("call_2", "pause_here").
				AddToolCallArguments("call_2", `{}`).
				AddToolCallStopWithUsage(1, 1).
				Build(),
		},
	}
	rt1 := durableRuntime(t, store, newDeferredAgent(model1, &pingCalls, pauseTool))
	t.Cleanup(func() { require.NoError(t, rt1.Close()) })

	runCtx, cancelRun := context.WithCancelCause(ctx)
	defer cancelRun(nil)
	sess := session.New(session.WithUserMessage("activate and pause"), session.WithToolsApproved(true))
	for ev := range rt1.RunStream(runCtx, sess) {
		if tcEv, ok := ev.(*ToolCallEvent); ok && tcEv.ToolCall.Function.Name == "pause_here" {
			<-running
			cancelRun(ErrSuspended)
		}
	}

	// The suspended run keeps the activation in its checkpoint; the row has not seen it.
	staleRow, err := store.GetSession(ctx, sess.ID)
	require.NoError(t, err)
	require.NotContains(t, staleRow.AttributesSnapshot()[toolsetStateAttributeKey("root", "deferred")], "secret_ping")

	resumePauseTool := pauseTool
	resumePauseTool.Handler = func(context.Context, tools.ToolCall, tools.Runtime) (*tools.ToolCallResult, error) {
		return tools.ResultSuccess("resumed"), nil
	}
	model2 := &queueProvider{
		id: "test/mock-model",
		streams: []chat.MessageStream{
			newStreamBuilder().
				AddToolCallName("call_3", "secret_ping").
				AddToolCallArguments("call_3", `{}`).
				AddToolCallStopWithUsage(1, 1).
				Build(),
			newStreamBuilder().AddContent("done").AddStopWithUsage(1, 1).Build(),
		},
	}
	root2 := newDeferredAgent(model2, &pingCalls, resumePauseTool)
	rt2 := durableRuntime(t, store, root2)
	t.Cleanup(func() { require.NoError(t, rt2.Close()) })

	// A tool listing loads the stale row and holds the scope through the continuation.
	listingHeld, listingRelease, listingDone := make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() {
		defer close(listingDone)
		_, _ = rt2.withSessionToolsetScope(ctx, staleRow, root2, func(context.Context) ([]tools.Tool, error) {
			close(listingHeld)
			<-listingRelease
			return nil, nil
		})
	}()
	<-listingHeld

	continued(t, rt2, sess.ID)
	close(listingRelease)
	<-listingDone

	assert.Equal(t, int32(1), pingCalls.Load(), "the continued turn must run the tool its checkpoint activated")
}

// suspendedDeferredRun runs a durable run that activates secret_ping and then
// suspends, so only its checkpoint knows of secret_ping. The returned newRoot
// builds the agent for a later runtime: a deferred toolset offering
// secret_ping and other_ping, and an /activate command whose tool commands run
// add_tool(other_ping) and then command_gate.
type suspendedDeferredRun struct {
	store                   session.Store
	sess                    *session.Session
	secretCalls, otherCalls *atomic.Int32
	newRoot                 func(m *queueProvider, extra ...tools.Tool) *agent.Agent
}

func suspendDeferredRun(t *testing.T) *suspendedDeferredRun {
	t.Helper()
	ctx := t.Context()
	run := &suspendedDeferredRun{store: durableStore(t), secretCalls: &atomic.Int32{}, otherCalls: &atomic.Int32{}}
	counted := func(name string, calls *atomic.Int32) tools.Tool {
		return tools.Tool{
			Name:       name,
			Parameters: map[string]any{"type": "object"},
			Handler: func(context.Context, tools.ToolCall, tools.Runtime) (*tools.ToolCallResult, error) {
				calls.Add(1)
				return tools.ResultSuccess("pong"), nil
			},
		}
	}
	run.newRoot = func(m *queueProvider, extra ...tools.Tool) *agent.Agent {
		dt := deferred.New()
		dt.AddSource(&staticToolSet{list: []tools.Tool{counted("secret_ping", run.secretCalls), counted("other_ping", run.otherCalls)}}, true, nil)
		return agent.New("root", "You are a test agent",
			agent.WithModel(m),
			agent.WithToolSets(dt),
			agent.WithTools(extra...),
			agent.WithCommands(types.Commands{
				// Tool commands run last to first: add_tool, then the gate.
				"activate": types.Command{Instruction: "!command_gate() !add_tool(name=other_ping)"},
			}),
		)
	}

	running := make(chan struct{})
	pauseTool := tools.Tool{
		Name:        "pause_here",
		Parameters:  map[string]any{"type": "object"},
		Annotations: tools.ToolAnnotations{IdempotentHint: true},
		Handler: func(toolCtx context.Context, _ tools.ToolCall, _ tools.Runtime) (*tools.ToolCallResult, error) {
			close(running)
			<-toolCtx.Done()
			return nil, toolCtx.Err()
		},
	}
	model := &queueProvider{id: "test/mock-model", streams: []chat.MessageStream{
		newStreamBuilder().
			AddToolCallName("call_1", deferred.ToolNameAddTool).
			AddToolCallArguments("call_1", `{"name":"secret_ping"}`).
			AddToolCallStopWithUsage(1, 1).
			Build(),
		newStreamBuilder().
			AddToolCallName("call_2", "pause_here").
			AddToolCallArguments("call_2", `{}`).
			AddToolCallStopWithUsage(1, 1).
			Build(),
	}}
	rt := durableRuntime(t, run.store, run.newRoot(model, pauseTool))
	t.Cleanup(func() { require.NoError(t, rt.Close()) })

	runCtx, cancelRun := context.WithCancelCause(ctx)
	defer cancelRun(nil)
	run.sess = session.New(session.WithUserMessage("activate and pause"), session.WithToolsApproved(true))
	for ev := range rt.RunStream(runCtx, run.sess) {
		if tcEv, ok := ev.(*ToolCallEvent); ok && tcEv.ToolCall.Function.Name == "pause_here" {
			<-running
			cancelRun(ErrSuspended)
		}
	}
	return run
}

// resumedTools are the tools the runtime that continues the run adds: a
// pause_here that now succeeds, and command_gate, which holds the /activate
// command between add_tool and its save until release is called. Cleanup
// releases it too, so a failing test cannot leave the command blocked.
func resumedTools(t *testing.T) (extra []tools.Tool, gateReached chan struct{}, release func()) {
	t.Helper()
	gateReached = make(chan struct{})
	gateRelease := make(chan struct{})
	var releaseOnce sync.Once
	release = func() { releaseOnce.Do(func() { close(gateRelease) }) }
	t.Cleanup(release)
	extra = []tools.Tool{
		{
			Name:        "pause_here",
			Parameters:  map[string]any{"type": "object"},
			Annotations: tools.ToolAnnotations{IdempotentHint: true},
			Handler: func(context.Context, tools.ToolCall, tools.Runtime) (*tools.ToolCallResult, error) {
				return tools.ResultSuccess("resumed"), nil
			},
		},
		{
			Name:       "command_gate",
			Parameters: map[string]any{"type": "object"},
			Handler: func(context.Context, tools.ToolCall, tools.Runtime) (*tools.ToolCallResult, error) {
				close(gateReached)
				<-gateRelease
				return tools.ResultSuccess("gate"), nil
			},
		},
	}
	return extra, gateReached, release
}

func callBothPings() *queueProvider {
	return &queueProvider{id: "test/mock-model", streams: []chat.MessageStream{
		newStreamBuilder().
			AddToolCallName("call_3", "secret_ping").
			AddToolCallArguments("call_3", `{}`).
			AddToolCallName("call_4", "other_ping").
			AddToolCallArguments("call_4", `{}`).
			AddToolCallStopWithUsage(1, 1).
			Build(),
		newStreamBuilder().AddContent("done").AddStopWithUsage(1, 1).Build(),
	}}
}

// A slash command that activates a deferred tool while a durable run is
// suspended must keep it when the run is continued, whether the command is
// still running (activated, not yet saved) or already saved to the session
// row when ContinueStream starts. The checkpoint predates the command, so it
// must add its own activation without erasing the command's, in the state and
// in the history a fork restores from.
func TestDurableRuntime_ContinueStreamKeepsSlashCommandActivation(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name       string
		savedFirst bool
	}{
		{name: "command paused between activation and save", savedFirst: false},
		{name: "command saved before the run continues", savedFirst: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			run := suspendDeferredRun(t)
			row, err := run.store.GetSession(ctx, run.sess.ID)
			require.NoError(t, err)

			extra, gateReached, release := resumedTools(t)
			rt := durableRuntime(t, run.store, run.newRoot(callBothPings(), extra...))
			t.Cleanup(func() { require.NoError(t, rt.Close()) })

			// The user runs /activate on the session the new process loaded.
			cmdDone := make(chan string, 1)
			go func() {
				cmdDone <- ResolveCommand(ctx, ForSession(rt, row), "/activate")
			}()
			<-gateReached
			if tc.savedFirst {
				release()
				assert.Contains(t, <-cmdDone, "other_ping")
			}

			continued(t, rt, run.sess.ID)
			if !tc.savedFirst {
				release()
				assert.Contains(t, <-cmdDone, "other_ping")
			}

			assert.Equal(t, int32(1), run.secretCalls.Load(), "the continued turn must run the tool its checkpoint activated")
			assert.Equal(t, int32(1), run.otherCalls.Load(), "the continued turn must run the tool the slash command activated")

			stored, err := run.store.GetSession(ctx, run.sess.ID)
			require.NoError(t, err)
			key := toolsetStateAttributeKey("root", "deferred")
			assert.Contains(t, stored.AttributesSnapshot()[key], "secret_ping")
			assert.Contains(t, stored.AttributesSnapshot()[key], "other_ping")

			// /fork at the tip restores from the history, which must agree.
			forked, err := session.BranchSession(stored, len(stored.Messages))
			require.NoError(t, err)
			assert.Contains(t, forked.AttributesSnapshot()[key], "secret_ping")
			assert.Contains(t, forked.AttributesSnapshot()[key], "other_ping")
		})
	}
}

// A slash command saved while the run was suspended survives DiscardRun too,
// in the state and in the history.
func TestDurableRuntime_DiscardRunKeepsSlashCommandActivation(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	run := suspendDeferredRun(t)
	row, err := run.store.GetSession(ctx, run.sess.ID)
	require.NoError(t, err)

	extra, gateReached, release := resumedTools(t)
	rt := durableRuntime(t, run.store, run.newRoot(callBothPings(), extra...))
	t.Cleanup(func() { require.NoError(t, rt.Close()) })

	cmdDone := make(chan string, 1)
	go func() {
		cmdDone <- ResolveCommand(ctx, ForSession(rt, row), "/activate")
	}()
	<-gateReached
	release()
	assert.Contains(t, <-cmdDone, "other_ping")

	require.NoError(t, rt.DiscardRun(ctx, run.sess.ID))

	stored, err := run.store.GetSession(ctx, run.sess.ID)
	require.NoError(t, err)
	key := toolsetStateAttributeKey("root", "deferred")
	assert.Contains(t, stored.AttributesSnapshot()[key], "other_ping")
	forked, err := session.BranchSession(stored, len(stored.Messages))
	require.NoError(t, err)
	assert.Contains(t, forked.AttributesSnapshot()[key], "other_ping")
}

// A run that is given up on for dying too often is stored as its checkpoint
// left it, but a slash command saved while it was suspended stays.
func TestDurableRuntime_GiveUpKeepsSlashCommandActivation(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	run := suspendDeferredRun(t)
	row, err := run.store.GetSession(ctx, run.sess.ID)
	require.NoError(t, err)

	extra, gateReached, release := resumedTools(t)
	rt := durableRuntime(t, run.store, run.newRoot(callBothPings(), extra...))
	t.Cleanup(func() { require.NoError(t, rt.Close()) })

	cmdDone := make(chan string, 1)
	go func() {
		cmdDone <- ResolveCommand(ctx, ForSession(rt, row), "/activate")
	}()
	<-gateReached
	release()
	assert.Contains(t, <-cmdDone, "other_ping")

	// The first take-up of a suspended run is not a crash; every later one is.
	for range maxRunCrashes {
		_, err := run.store.(session.RunStore).ResumeRun(ctx, run.sess.ID, nil)
		require.NoError(t, err)
	}
	_, _, err = rt.ContinueStream(ctx, run.sess.ID)
	require.Error(t, err, "the run is given up on")

	stored, err := run.store.GetSession(ctx, run.sess.ID)
	require.NoError(t, err)
	key := toolsetStateAttributeKey("root", "deferred")
	assert.Contains(t, stored.AttributesSnapshot()[key], "other_ping")
	forked, err := session.BranchSession(stored, len(stored.Messages))
	require.NoError(t, err)
	assert.Contains(t, forked.AttributesSnapshot()[key], "other_ping")
}

// A run suspended on a context overflow leaves streamed retry rows that
// ContinueStream drops. The history entry recording a slash command's
// activation must be anchored on the conversation the run continues from, or
// a /fork of the live session at its tip loses the tool.
func TestDurableRuntime_ContinueStreamAfterRetryKeepsSlashCommandInHistory(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	store := durableStore(t)
	sessionID := leftAt(t, store, checkpoint{
		Phase: phaseModel,
		State: runState{RetryOf: "first"},
		// The run activated nothing: its checkpoint records empty toolset state.
		Session: sessionState{HasToolsetState: true},
	},
		&session.Message{AgentName: "root", Message: chat.Message{
			Role: chat.MessageRoleAssistant, MessageID: "first", Content: "partial answer cut by the overflow",
		}})

	// /activate saved other_ping to the row while the run was suspended.
	row, err := store.GetSession(ctx, sessionID)
	require.NoError(t, err)
	row.SetToolsetState("root", "deferred", `[{"name":"other_ping","direct":true}]`)
	require.NoError(t, store.UpdateSession(ctx, row))

	dt := deferred.New()
	dt.AddSource(&staticToolSet{list: []tools.Tool{{Name: "other_ping", Parameters: map[string]any{"type": "object"}}}}, true, nil)
	model := &queueProvider{id: "test/mock-model", streams: []chat.MessageStream{
		newStreamBuilder().AddContent("done").AddStopWithUsage(1, 1).Build(),
	}}
	rt := durableRuntime(t, store, agent.New("root", "You are a test agent", agent.WithModel(model), agent.WithToolSets(dt)))
	t.Cleanup(func() { require.NoError(t, rt.Close()) })

	sess, events, err := rt.ContinueStream(ctx, sessionID, session.WithNonInteractive(true), session.WithToolsApproved(true))
	require.NoError(t, err)
	drain(events)

	key := toolsetStateAttributeKey("root", "deferred")
	forked, err := session.BranchSession(sess, len(sess.Messages))
	require.NoError(t, err)
	assert.Contains(t, forked.AttributesSnapshot()[key], "other_ping", "a fork of the live session at its tip keeps the command's tool")

	stored, err := store.GetSession(ctx, sessionID)
	require.NoError(t, err)
	forked, err = session.BranchSession(stored, len(stored.Messages))
	require.NoError(t, err)
	assert.Contains(t, forked.AttributesSnapshot()[key], "other_ping", "a fork of the reloaded session at its tip keeps the command's tool")
}

// The session row can be ahead of the checkpoint with a run's own activation:
// the run commits it in memory before the checkpoint that records its result
// is saved, and a host write (a star toggle, a title update) copies the
// in-memory attributes to the row. If that save never happens, the checkpoint
// stands at the call's start and the call is reported interrupted, so neither
// continuing nor discarding the run may bring the activation back.
func TestDurableRuntime_RowAheadOfCheckpointDoesNotResurrectRunActivation(t *testing.T) {
	t.Parallel()

	for _, discard := range []bool{false, true} {
		name := "continue"
		if discard {
			name = "discard"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			run := suspendDeferredRun(t)

			// Build the row a host write would leave: other_ping activated by
			// the run (a call ID, not direct), with no checkpoint behind it.
			row, err := run.store.GetSession(ctx, run.sess.ID)
			require.NoError(t, err)
			key := toolsetStateAttributeKey("root", "deferred")
			require.NotContains(t, row.AttributesSnapshot()[key], "other_ping")
			// No source: a legacy entry binds to the first source deferring the name.
			row.SetToolsetState("root", "deferred", `[{"name":"other_ping"}]`)
			require.NoError(t, run.store.UpdateSession(ctx, row))

			extra, _, _ := resumedTools(t)
			rt := durableRuntime(t, run.store, run.newRoot(callBothPings(), extra...))
			t.Cleanup(func() { require.NoError(t, rt.Close()) })

			if discard {
				require.NoError(t, rt.DiscardRun(ctx, run.sess.ID))
			} else {
				continued(t, rt, run.sess.ID)
				assert.Equal(t, int32(0), run.otherCalls.Load(), "the continued turn must not run a tool whose add_tool result was never recorded")
			}

			stored, err := run.store.GetSession(ctx, run.sess.ID)
			require.NoError(t, err)
			assert.NotContains(t, stored.AttributesSnapshot()[key], "other_ping")
		})
	}
}

// barrierStateful is a rebasing toolset that holds each RestoreState until
// parties restores are in, so concurrent merges reach RebaseState only after
// every one of them restored. Its rebase appends onto to the restored state.
type barrierStateful struct {
	staticToolSet

	arrive sync.WaitGroup
	mu     sync.Mutex
	states map[string]string
}

func (b *barrierStateful) StateKey() string { return "barrier" }

func (b *barrierStateful) RestoreState(ctx context.Context, data string) error {
	b.mu.Lock()
	b.states[tools.StateScope(ctx)] = data
	b.mu.Unlock()
	b.arrive.Done()
	b.arrive.Wait()
	return nil
}

func (b *barrierStateful) RebaseState(ctx context.Context, data string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.states[tools.StateScope(ctx)] += "+" + data
	return nil
}

func (b *barrierStateful) SnapshotState(ctx context.Context) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.states[tools.StateScope(ctx)], nil
}

func (b *barrierStateful) ReleaseState(ctx context.Context) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.states, tools.StateScope(ctx))
}

// Two merges for the same session, such as a DiscardRun racing a
// ContinueStream, must each fold in their own session row: they may not share
// the scope they compute in.
func TestDurableRuntime_ConcurrentMergesForOneSessionStayApart(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	ts := &barrierStateful{states: make(map[string]string)}
	ts.arrive.Add(2)
	rt := durableRuntime(t, durableStore(t), agent.New("root", "You are a test agent", agent.WithModel(&queueProvider{id: "test/mock-model"}), agent.WithToolSets(ts)))
	t.Cleanup(func() { require.NoError(t, rt.Close()) })

	key := toolsetStateAttributeKey("root", "barrier")
	merge := func(row string) string {
		sess := session.New()
		sess.ID = "one-session"
		sess.SetToolsetState("root", "barrier", "checkpoint")
		rt.mergeStoredToolsetState(ctx, sess, map[string]string{key: row})
		return sess.AttributesSnapshot()[key]
	}

	var a, b string
	var wg sync.WaitGroup
	wg.Go(func() { a = merge("row_a") })
	wg.Go(func() { b = merge("row_b") })
	wg.Wait()
	assert.Equal(t, "row_a+checkpoint", a)
	assert.Equal(t, "row_b+checkpoint", b)
}

// A slash command that finds the run's own add_tool still in flight, held in
// tool_response_transform before its result is recorded, reports the tool
// active and takes the activation over. When the run is then suspended, the
// call is reported interrupted, yet the tool the command confirmed must stay
// active whether the run is continued or discarded.
func TestDurableRuntime_SlashCommandTakesOverInFlightAddTool(t *testing.T) {
	t.Parallel()

	for _, discard := range []bool{false, true} {
		name := "continue"
		if discard {
			name = "discard"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			store := durableStore(t)
			var pingCalls atomic.Int32

			hookCfg := &latest.HooksConfig{
				ToolResponseTransform: []latest.HookMatcherConfig{{
					Matcher: deferred.ToolNameAddTool,
					Hooks:   []latest.HookDefinition{{Type: "builtin", Command: "hold_add_transform"}},
				}},
			}
			newRoot := func(m *queueProvider) *agent.Agent {
				ping := tools.Tool{
					Name:       "secret_ping",
					Parameters: map[string]any{"type": "object"},
					Handler: func(context.Context, tools.ToolCall, tools.Runtime) (*tools.ToolCallResult, error) {
						pingCalls.Add(1)
						return tools.ResultSuccess("pong"), nil
					},
				}
				dt := deferred.New()
				dt.AddSource(&staticToolSet{list: []tools.Tool{ping}}, true, nil)
				return agent.New("root", "You are a test agent",
					agent.WithModel(m),
					agent.WithToolSets(dt),
					agent.WithHooks(hookCfg),
					agent.WithCommands(types.Commands{
						"activate": types.Command{Instruction: "!add_tool(name=secret_ping)"},
					}),
				)
			}
			withHold := func(rt *DurableRuntime, hold func(context.Context)) {
				reg := hooks.NewRegistry()
				require.NoError(t, reg.RegisterBuiltin("hold_add_transform", func(hookCtx context.Context, _ *hooks.Input, _ []string) (*hooks.Output, error) {
					hold(hookCtx)
					return nil, nil
				}))
				rt.hooks.registry = reg
				rt.hooks.buildExecutors()
			}

			// The run calls add_tool and is held before recording its result.
			transformEntered := make(chan struct{})
			rt1 := durableRuntime(t, store, newRoot(&queueProvider{id: "test/mock-model", streams: []chat.MessageStream{
				newStreamBuilder().
					AddToolCallName("call_1", deferred.ToolNameAddTool).
					AddToolCallArguments("call_1", `{"name":"secret_ping"}`).
					AddToolCallStopWithUsage(1, 1).
					Build(),
			}}))
			withHold(rt1, func(hookCtx context.Context) {
				close(transformEntered)
				<-hookCtx.Done()
			})
			t.Cleanup(func() { require.NoError(t, rt1.Close()) })

			runCtx, cancelRun := context.WithCancelCause(ctx)
			defer cancelRun(nil)
			sess := session.New(session.WithUserMessage("activate"), session.WithToolsApproved(true))
			runDone := make(chan struct{})
			go func() {
				defer close(runDone)
				drain(rt1.RunStream(runCtx, sess))
			}()
			<-transformEntered

			// The user confirms the tool while the run's call is in flight.
			assert.Contains(t, ResolveCommand(ctx, ForSession(rt1, sess), "/activate"), "already active")
			cancelRun(ErrSuspended)
			<-runDone

			rt2 := durableRuntime(t, store, newRoot(&queueProvider{id: "test/mock-model", streams: []chat.MessageStream{
				newStreamBuilder().
					AddToolCallName("call_2", "secret_ping").
					AddToolCallArguments("call_2", `{}`).
					AddToolCallStopWithUsage(1, 1).
					Build(),
				newStreamBuilder().AddContent("done").AddStopWithUsage(1, 1).Build(),
			}}))
			withHold(rt2, func(context.Context) {})
			t.Cleanup(func() { require.NoError(t, rt2.Close()) })

			if discard {
				require.NoError(t, rt2.DiscardRun(ctx, sess.ID))
			} else {
				continued(t, rt2, sess.ID)
				assert.Equal(t, int32(1), pingCalls.Load(), "the continued turn must run the tool the command confirmed")
			}

			stored, err := store.GetSession(ctx, sess.ID)
			require.NoError(t, err)
			key := toolsetStateAttributeKey("root", "deferred")
			assert.Contains(t, stored.AttributesSnapshot()[key], "secret_ping")
			forked, err := session.BranchSession(stored, len(stored.Messages))
			require.NoError(t, err)
			assert.Contains(t, forked.AttributesSnapshot()[key], "secret_ping")
		})
	}
}

// gatedStream holds its first Recv until release is closed, after closing
// reached.
type gatedStream struct {
	chat.MessageStream

	reached, release chan struct{}
	once             sync.Once
}

func (s *gatedStream) Recv() (chat.MessageStreamResponse, error) {
	s.once.Do(func() {
		close(s.reached)
		<-s.release
	})
	return s.MessageStream.Recv()
}

// A slash command that activates a tool while a continued run streams its
// last answer, after the run's last save, must keep the tool once the run
// ends: the run's end stores the live state, not what the run last saved.
func TestDurableRuntime_RunEndKeepsSlashCommandActivatedMeanwhile(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	run := suspendDeferredRun(t)
	row, err := run.store.GetSession(ctx, run.sess.ID)
	require.NoError(t, err)

	extra, _, releaseCommand := resumedTools(t)
	releaseCommand()
	final := &gatedStream{
		MessageStream: newStreamBuilder().AddContent("done").AddStopWithUsage(1, 1).Build(),
		reached:       make(chan struct{}),
		release:       make(chan struct{}),
	}
	rt := durableRuntime(t, run.store, run.newRoot(&queueProvider{id: "test/mock-model", streams: []chat.MessageStream{final}}, extra...))
	t.Cleanup(func() { require.NoError(t, rt.Close()) })

	_, events, err := rt.ContinueStream(ctx, run.sess.ID, session.WithNonInteractive(true), session.WithToolsApproved(true))
	require.NoError(t, err)
	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		drain(events)
	}()
	<-final.reached
	assert.Contains(t, ResolveCommand(ctx, ForSession(rt, row), "/activate"), "other_ping")
	close(final.release)
	<-runDone

	stored, err := run.store.GetSession(ctx, run.sess.ID)
	require.NoError(t, err)
	key := toolsetStateAttributeKey("root", "deferred")
	assert.Contains(t, stored.AttributesSnapshot()[key], "secret_ping")
	assert.Contains(t, stored.AttributesSnapshot()[key], "other_ping", "the run's end must not overwrite the command's activation")
}

// getHookStore runs afterGet once, right after the next GetSession has read
// the session, to act in the window between a runtime reading a session and
// using what it read.
type getHookStore struct {
	*session.SQLiteSessionStore

	mu       sync.Mutex
	afterGet func()
}

func (s *getHookStore) GetSession(ctx context.Context, id string) (*session.Session, error) {
	sess, err := s.SQLiteSessionStore.GetSession(ctx, id)
	s.mu.Lock()
	hook := s.afterGet
	s.afterGet = nil
	s.mu.Unlock()
	if hook != nil {
		hook()
	}
	return sess, err
}

// A slash command that runs and saves after ContinueStream or DiscardRun has
// read the session, before the run holds the session's toolset scope, must
// keep its tool whether the run is continued, discarded or given up on.
func TestDurableRuntime_SlashCommandAfterSessionReadKeepsActivation(t *testing.T) {
	t.Parallel()

	for _, end := range []string{"continue", "discard", "give up"} {
		t.Run(end, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			run := suspendDeferredRun(t)
			row, err := run.store.GetSession(ctx, run.sess.ID)
			require.NoError(t, err)
			if end == "give up" {
				// The first take-up of a suspended run is not a crash.
				for range maxRunCrashes {
					_, err := run.store.(session.RunStore).ResumeRun(ctx, run.sess.ID, nil)
					require.NoError(t, err)
				}
			}

			hooked := &getHookStore{SQLiteSessionStore: run.store.(*session.SQLiteSessionStore)}
			extra, _, releaseCommand := resumedTools(t)
			releaseCommand()
			rt := durableRuntime(t, hooked, run.newRoot(callBothPings(), extra...))
			t.Cleanup(func() { require.NoError(t, rt.Close()) })
			hooked.afterGet = func() {
				assert.Contains(t, ResolveCommand(ctx, ForSession(rt, row), "/activate"), "other_ping")
			}

			switch end {
			case "continue":
				continued(t, rt, run.sess.ID)
				assert.Equal(t, int32(1), run.otherCalls.Load(), "the continued turn must run the tool the command activated")
			case "discard":
				require.NoError(t, rt.DiscardRun(ctx, run.sess.ID))
			case "give up":
				_, _, err := rt.ContinueStream(ctx, run.sess.ID)
				require.Error(t, err, "the run is given up on")
			}

			stored, err := run.store.GetSession(ctx, run.sess.ID)
			require.NoError(t, err)
			key := toolsetStateAttributeKey("root", "deferred")
			assert.Contains(t, stored.AttributesSnapshot()[key], "secret_ping")
			assert.Contains(t, stored.AttributesSnapshot()[key], "other_ping")
			forked, err := session.BranchSession(stored, len(stored.Messages))
			require.NoError(t, err)
			assert.Contains(t, forked.AttributesSnapshot()[key], "other_ping")
		})
	}
}

// addHookStore runs onAdd for each message it stores, once stored.
type addHookStore struct {
	*session.SQLiteSessionStore

	onAdd func(*session.Message)
}

func (s *addHookStore) AddMessage(ctx context.Context, sessionID string, msg *session.Message) (int64, error) {
	id, err := s.SQLiteSessionStore.AddMessage(ctx, sessionID, msg)
	s.onAdd(msg)
	return id, err
}

// The activation a cancelled add_tool leaves follows what the session records
// for the call: the tool's result keeps it, a message the dispatcher put in
// its place drops it.
func TestDurableRuntime_CancelledAddToolFollowsRecordedResult(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		// inHook cancels the run while a tool_response_transform hook
		// handles the result, so the dispatcher replaces it; otherwise the
		// run is cancelled once the tool's result is stored.
		inHook bool
	}{
		{name: "result stored"},
		{name: "result replaced", inHook: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			runCtx, cancelRun := context.WithCancel(ctx)
			defer cancelRun()

			store := &addHookStore{SQLiteSessionStore: durableStore(t).(*session.SQLiteSessionStore)}
			store.onAdd = func(msg *session.Message) {
				if !tc.inHook && msg.Message.ToolCallID == "call_1" {
					cancelRun()
				}
			}
			var hookCfg *latest.HooksConfig
			if tc.inHook {
				hookCfg = &latest.HooksConfig{ToolResponseTransform: []latest.HookMatcherConfig{{
					Matcher: deferred.ToolNameAddTool,
					Hooks:   []latest.HookDefinition{{Type: "builtin", Command: "cancel_run"}},
				}}}
			}
			var pingCalls atomic.Int32
			rt := durableRuntime(t, store, newDeferredAgentWithHooks(&queueProvider{id: "test/mock-model", streams: []chat.MessageStream{
				newStreamBuilder().
					AddToolCallName("call_1", deferred.ToolNameAddTool).
					AddToolCallArguments("call_1", `{"name":"secret_ping"}`).
					AddToolCallStopWithUsage(1, 1).
					Build(),
			}}, &pingCalls, hookCfg))
			if tc.inHook {
				reg := hooks.NewRegistry()
				require.NoError(t, reg.RegisterBuiltin("cancel_run", func(context.Context, *hooks.Input, []string) (*hooks.Output, error) {
					cancelRun()
					return nil, nil
				}))
				rt.hooks.registry = reg
				rt.hooks.buildExecutors()
			}
			t.Cleanup(func() { require.NoError(t, rt.Close()) })

			sess := session.New(session.WithUserMessage("activate"), session.WithToolsApproved(true))
			drain(rt.RunStream(runCtx, sess))

			stored, err := store.GetSession(ctx, sess.ID)
			require.NoError(t, err)
			var result string
			for _, msg := range stored.OwnMessages() {
				if msg.Message.ToolCallID == "call_1" {
					result = msg.Message.Content
				}
			}
			state := stored.AttributesSnapshot()[toolsetStateAttributeKey("root", "deferred")]
			if tc.inHook {
				assert.Contains(t, result, "canceled")
				assert.NotContains(t, state, "secret_ping", "the session does not record the activation")
				return
			}
			assert.NotContains(t, result, "canceled")
			assert.Contains(t, result, "secret_ping")
			assert.Contains(t, state, "secret_ping", "the session records the activation, so it must stay")
		})
	}
}

// A slash command that saves after ContinueStream read the session must keep
// its tool when the continued run is suspended again before any tool call:
// storing the resumed root must not drop it from the row, and the next
// continuation must run it.
func TestDurableRuntime_SlashCommandBeforeContinuedRunSuspendsAgain(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	run := suspendDeferredRun(t)
	row, err := run.store.GetSession(ctx, run.sess.ID)
	require.NoError(t, err)

	hooked := &getHookStore{SQLiteSessionStore: run.store.(*session.SQLiteSessionStore)}
	extra, _, releaseCommand := resumedTools(t)
	releaseCommand()
	stalled := &gatedStream{
		MessageStream: newStreamBuilder().AddContent("later").AddStopWithUsage(1, 1).Build(),
		reached:       make(chan struct{}),
		release:       make(chan struct{}),
	}
	rt := durableRuntime(t, hooked, run.newRoot(&queueProvider{id: "test/mock-model", streams: []chat.MessageStream{stalled}}, extra...))
	t.Cleanup(func() { require.NoError(t, rt.Close()) })
	hooked.afterGet = func() {
		assert.Contains(t, ResolveCommand(ctx, ForSession(rt, row), "/activate"), "other_ping")
	}

	runCtx, cancelRun := context.WithCancelCause(ctx)
	defer cancelRun(nil)
	_, events, err := rt.ContinueStream(runCtx, run.sess.ID, session.WithNonInteractive(true), session.WithToolsApproved(true))
	require.NoError(t, err)
	<-stalled.reached
	cancelRun(ErrSuspended)
	close(stalled.release)
	drain(events)

	stored, err := run.store.GetSession(ctx, run.sess.ID)
	require.NoError(t, err)
	assert.Contains(t, stored.AttributesSnapshot()[toolsetStateAttributeKey("root", "deferred")], "other_ping",
		"storing the resumed root must keep the command's activation in the row")

	extra2, _, release2 := resumedTools(t)
	release2()
	rt2 := durableRuntime(t, run.store, run.newRoot(callBothPings(), extra2...))
	t.Cleanup(func() { require.NoError(t, rt2.Close()) })
	continued(t, rt2, run.sess.ID)
	assert.Equal(t, int32(1), run.otherCalls.Load(), "the next continuation must run the tool the command activated")
}

// A continued run restores an agent the scope has not restored yet by
// rebasing: when that agent shares a toolset with one a slash command just
// used, a plain restore would drop the command's activation from the shared
// toolset.
func TestContinuingKeepsCommandActivationInToolsetSharedByAnotherAgent(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	pong := func(name string) tools.Tool {
		return tools.Tool{Name: name, Parameters: map[string]any{"type": "object"}}
	}
	dt := deferred.New()
	dt.AddSource(&staticToolSet{list: []tools.Tool{pong("secret_ping"), pong("other_ping")}}, true, nil)
	m := &queueProvider{id: "test/mock-model"}
	root := agent.New("root", "root", agent.WithModel(m), agent.WithToolSets(dt))
	helper := agent.New("helper", "helper", agent.WithModel(m), agent.WithToolSets(dt))
	rt, err := NewLocalRuntime(ctx, team.New(team.WithAgents(root, helper)), WithSessionCompaction(false), WithModelStore(mockModelStore{}))
	require.NoError(t, err)

	sess := session.New()
	scoped := tools.WithStateScope(ctx, sess.ID)
	// A slash command on root holds the scope and activates other_ping.
	rt.acquireSessionToolsetScope(scoped, sess, []*agent.Agent{root}, false)
	defer rt.releaseSessionToolsetScope(scoped, sess)
	listed, err := dt.Tools(scoped)
	require.NoError(t, err)
	var addTool tools.Tool
	for _, tool := range listed {
		if tool.Name == deferred.ToolNameAddTool {
			addTool = tool
		}
	}
	_, err = addTool.Handler(tools.WithDirectActivation(scoped), tools.ToolCall{Function: tools.FunctionCall{Arguments: `{"name":"other_ping"}`}}, nil)
	require.NoError(t, err)

	// The run continues from a checkpoint that activated secret_ping.
	checkpoint := `[{"name":"secret_ping","source":"*runtime.staticToolSet#0"}]`
	sess.SetToolsetState("root", "deferred", checkpoint)
	sess.SetToolsetState("helper", "deferred", checkpoint)
	rt.acquireSessionToolsetScope(scoped, sess, rt.teamAgents(), true)
	defer rt.releaseSessionToolsetScope(scoped, sess)

	snap, err := dt.SnapshotState(scoped)
	require.NoError(t, err)
	assert.Contains(t, snap, "secret_ping")
	assert.Contains(t, snap, "other_ping", "restoring helper must not drop the command's activation on the shared toolset")
}

// Suspending after activating tool X from source A, restarting with A removed
// and source B offering X, then running !add_tool(name=X) before ContinueStream
// must preserve B's direct binding over the checkpoint's unavailable A binding.
func TestDurableRuntime_ContinueStreamKeepsSlashCommandAcrossDistinctSources(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	store := durableStore(t)

	var aCalls, bCalls atomic.Int32
	newAgent := func(sourceName string, calls *atomic.Int32, m *queueProvider, extra ...tools.Tool) *agent.Agent {
		shared := tools.Tool{
			Name:        "shared_ping",
			Description: "from " + sourceName,
			Parameters:  map[string]any{"type": "object"},
			Handler: func(context.Context, tools.ToolCall, tools.Runtime) (*tools.ToolCallResult, error) {
				calls.Add(1)
				return tools.ResultSuccess("pong:" + sourceName), nil
			},
		}
		dt := deferred.New()
		dt.AddSource(&describedStaticToolSet{desc: sourceName, list: []tools.Tool{shared}}, true, nil)
		return agent.New("root", "test",
			agent.WithModel(m),
			agent.WithToolSets(dt),
			agent.WithTools(extra...),
			agent.WithCommands(types.Commands{
				"activate_shared": {Instruction: `!add_tool(name=shared_ping)`},
			}),
		)
	}

	stalled := &gatedStream{
		MessageStream: newStreamBuilder().AddContent("later").AddStopWithUsage(1, 1).Build(),
		reached:       make(chan struct{}),
		release:       make(chan struct{}),
	}
	runCtx, cancelRun := context.WithCancelCause(ctx)
	defer cancelRun(nil)

	m1 := &queueProvider{
		id: "test/mock-model",
		streams: []chat.MessageStream{
			newStreamBuilder().
				AddToolCallName("call_add", deferred.ToolNameAddTool).
				AddToolCallArguments("call_add", `{"name":"shared_ping"}`).
				AddToolCallStopWithUsage(1, 1).
				Build(),
			stalled,
		},
	}
	rt1 := durableRuntime(t, store, newAgent("source-a", &aCalls, m1))
	t.Cleanup(func() { require.NoError(t, rt1.Close()) })

	sess := session.New(session.WithUserMessage("activate shared_ping from A"), session.WithToolsApproved(true))
	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		drain(rt1.RunStream(runCtx, sess))
	}()
	<-stalled.reached
	cancelRun(ErrSuspended)
	close(stalled.release)
	<-runDone

	row, err := store.GetSession(ctx, sess.ID)
	require.NoError(t, err)

	// Restart with source-a removed and source-b offering shared_ping.
	hooked := &getHookStore{SQLiteSessionStore: store.(*session.SQLiteSessionStore)}
	m2 := &queueProvider{
		id: "test/mock-model",
		streams: []chat.MessageStream{
			newStreamBuilder().
				AddToolCallName("call_use", "shared_ping").
				AddToolCallArguments("call_use", `{}`).
				AddToolCallStopWithUsage(1, 1).
				Build(),
			newStreamBuilder().AddContent("done").AddStopWithUsage(1, 1).Build(),
		},
	}
	rt2 := durableRuntime(t, hooked, newAgent("source-b", &bCalls, m2))
	t.Cleanup(func() { require.NoError(t, rt2.Close()) })
	hooked.afterGet = func() {
		assert.Contains(t, ResolveSessionCommand(ctx, rt2, row, "/activate_shared"), "shared_ping")
	}

	continued(t, rt2, sess.ID)
	assert.Zero(t, aCalls.Load())
	assert.Equal(t, int32(1), bCalls.Load(), "continued turn must invoke direct activation from source-b")

	stored, err := store.GetSession(ctx, sess.ID)
	require.NoError(t, err)
	assert.Contains(t, stored.AttributesSnapshot()[toolsetStateAttributeKey("root", "deferred")], `"source":"source-b#0"`)
}

// Reproduces the restart-before-continue path when BOTH the checkpoint and the
// newer slash-command activation are direct: running /activate_shared on rt2
// saves a direct source-b#0 binding, then a restarted rt3 runs ContinueStream
// before source-b is listed; RebaseState must keep source-b#0 instead of
// reverting to the checkpoint's stale direct source-a#0 binding.
func TestDurableRuntime_ContinueStreamAfterRestartKeepsPendingDirectSlashCommandAcrossDirectCheckpoints(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	store := durableStore(t)

	var aCalls, bCalls atomic.Int32
	newAgent := func(sourceName string, calls *atomic.Int32, m *queueProvider) *agent.Agent {
		shared := tools.Tool{
			Name:        "shared_ping",
			Description: "from " + sourceName,
			Parameters:  map[string]any{"type": "object"},
			Handler: func(context.Context, tools.ToolCall, tools.Runtime) (*tools.ToolCallResult, error) {
				calls.Add(1)
				return tools.ResultSuccess("pong:" + sourceName), nil
			},
		}
		dt := deferred.New()
		dt.AddSource(&describedStaticToolSet{desc: sourceName, list: []tools.Tool{shared}}, true, nil)
		return agent.New("root", "test",
			agent.WithModel(m),
			agent.WithToolSets(dt),
			agent.WithCommands(types.Commands{
				"activate_shared": {Instruction: `!add_tool(name=shared_ping)`},
			}),
		)
	}

	sess := session.New(session.WithUserMessage("hi"), session.WithToolsApproved(true))
	require.NoError(t, store.AddSession(ctx, sess))

	stalled := &gatedStream{
		MessageStream: newStreamBuilder().AddContent("later").AddStopWithUsage(1, 1).Build(),
		reached:       make(chan struct{}),
		release:       make(chan struct{}),
	}
	rt1 := durableRuntime(t, store, newAgent("source-a", &aCalls, &queueProvider{
		id:      "test/mock-model",
		streams: []chat.MessageStream{stalled},
	}))
	t.Cleanup(func() { require.NoError(t, rt1.Close()) })

	// Activate shared_ping directly on source-a before the durable run checkpoints.
	assert.Contains(t, ResolveSessionCommand(ctx, rt1, sess, "/activate_shared"), "shared_ping")

	runCtx, cancelRun := context.WithCancelCause(ctx)
	defer cancelRun(nil)
	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		drain(rt1.RunStream(runCtx, sess))
	}()
	<-stalled.reached
	cancelRun(ErrSuspended)
	close(stalled.release)
	<-runDone

	row, err := store.GetSession(ctx, sess.ID)
	require.NoError(t, err)

	// Config switches to source-b on rt2; slash command binds directly to source-b.
	rt2 := durableRuntime(t, store, newAgent("source-b", &bCalls, &queueProvider{id: "test/mock-model"}))
	t.Cleanup(func() { require.NoError(t, rt2.Close()) })
	assert.Contains(t, ResolveSessionCommand(ctx, rt2, row, "/activate_shared"), "shared_ping")

	// Restart into a fresh rt3 where source-b has not been listed yet before ContinueStream rebases.
	m3 := &queueProvider{
		id: "test/mock-model",
		streams: []chat.MessageStream{
			newStreamBuilder().
				AddToolCallName("call_use", "shared_ping").
				AddToolCallArguments("call_use", `{}`).
				AddToolCallStopWithUsage(1, 1).
				Build(),
			newStreamBuilder().AddContent("done").AddStopWithUsage(1, 1).Build(),
		},
	}
	rt3 := durableRuntime(t, store, newAgent("source-b", &bCalls, m3))
	t.Cleanup(func() { require.NoError(t, rt3.Close()) })

	continued(t, rt3, sess.ID)
	assert.Zero(t, aCalls.Load())
	assert.Equal(t, int32(1), bCalls.Load(), "restarted ContinueStream must invoke source-b instead of reverting to direct checkpoint source-a")
}

// Concurrent or stale-snapshot single-agent slash-command saves on a team
// must neither wipe another agent's toolset/history attributes nor truncate
// newer toolset-history entries using a stale session row's message count.
func TestLocalRuntime_ConcurrentMultiAgentCommandSavesWithStaleSnapshots(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	store := durableStore(t)

	newDefAgent := func(name, toolName string) *agent.Agent {
		dt := deferred.New()
		dt.AddSource(&describedStaticToolSet{
			desc: name + "-src",
			list: []tools.Tool{
				{Name: toolName, Description: toolName, Parameters: map[string]any{"type": "object"}},
				{Name: name + "_other", Description: name + "_other", Parameters: map[string]any{"type": "object"}},
			},
		}, true, nil)
		return agent.New(name, "test",
			agent.WithModel(&queueProvider{id: "test/mock-model"}),
			agent.WithToolSets(dt),
			agent.WithCommands(types.Commands{
				"activate_primary":   {Instruction: `!add_tool(name=` + toolName + `)`},
				"activate_secondary": {Instruction: `!add_tool(name=` + name + `_other)`},
			}),
		)
	}

	root := newDefAgent("root", "root_ping")
	helper := newDefAgent("helper", "helper_ping")
	rt, err := NewLocalRuntime(
		ctx,
		team.New(team.WithAgents(root, helper)),
		WithSessionStore(store),
		WithSessionCompaction(false),
		WithModelStore(mockModelStore{}),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, rt.Close()) })

	sess := session.New(session.WithUserMessage("msg-1"))
	require.NoError(t, store.AddSession(ctx, sess))

	// Take a stale snapshot of the session at 1 message before later messages & helper state exist.
	staleRootRow, err := store.GetSession(ctx, sess.ID)
	require.NoError(t, err)

	// Append msg-2 and activate root_other & helper_other so SQLite holds
	// multi-agent state and toolset-history at At == 2.
	_, err = store.AddMessage(ctx, sess.ID, &session.Message{Message: chat.Message{Role: chat.MessageRoleAssistant, Content: "msg-2"}})
	require.NoError(t, err)

	seedHelperRow, err := store.GetSession(ctx, sess.ID)
	require.NoError(t, err)
	seedHelperRow.AgentName = "helper"
	assert.Contains(t, ResolveSessionCommand(ctx, rt, seedHelperRow, "/activate_secondary"), "helper_other")

	seedRootRow, err := store.GetSession(ctx, sess.ID)
	require.NoError(t, err)
	assert.Contains(t, ResolveSessionCommand(ctx, rt, seedRootRow, "/activate_secondary"), "root_other")

	// Append msg-3 so the next activation happens at At == 3, while staleRootRow
	// still only sees 1 message (At == 1).
	_, err = store.AddMessage(ctx, sess.ID, &session.Message{Message: chat.Message{Role: chat.MessageRoleUser, Content: "msg-3"}})
	require.NoError(t, err)

	// Prepare an independent helper row snapshot with 3 messages.
	helperRow, err := store.GetSession(ctx, sess.ID)
	require.NoError(t, err)
	helperRow.AgentName = "helper"

	// Also verify CurrentSessionAgentTools with a stale snapshot hydrates from
	// the store so a concurrent command using freshRow does not inherit stale state.
	freshRootRow, err := store.GetSession(ctx, sess.ID)
	require.NoError(t, err)
	listedTools, err := rt.CurrentSessionAgentTools(ctx, staleRootRow)
	require.NoError(t, err)
	var listedNames []string
	for _, tl := range listedTools {
		listedNames = append(listedNames, tl.Name)
	}
	assert.Contains(t, listedNames, "root_other", "stale listing snapshot must hydrate stored activations for the agent")

	var wg sync.WaitGroup
	wg.Go(func() {
		assert.Contains(t, ResolveSessionCommand(ctx, rt, freshRootRow, "/activate_primary"), "root_ping")
	})
	wg.Go(func() {
		assert.Contains(t, ResolveSessionCommand(ctx, rt, staleRootRow, "/activate_primary"), "root_ping")
	})
	wg.Go(func() {
		assert.Contains(t, ResolveSessionCommand(ctx, rt, helperRow, "/activate_primary"), "helper_ping")
	})
	wg.Wait()

	stored, err := store.GetSession(ctx, sess.ID)
	require.NoError(t, err)
	assert.Contains(t, stored.Attributes[session.ToolsetAttributeKey("root", "deferred")], "root_ping")
	assert.Contains(t, stored.Attributes[session.ToolsetAttributeKey("root", "deferred")], "root_other", "stale snapshot must not erase prior activations of the same agent")
	assert.Contains(t, stored.Attributes[session.ToolsetAttributeKey("helper", "deferred")], "helper_ping")
	assert.Contains(t, stored.Attributes[session.ToolsetAttributeKey("helper", "deferred")], "helper_other")

	var rootHist []session.ToolsetHistoryEntry
	require.NoError(t, json.Unmarshal([]byte(stored.Attributes[session.ToolsetHistoryAttributeKey("root", "deferred")]), &rootHist))
	assert.GreaterOrEqual(t, len(rootHist), 2, "stale snapshot must not truncate prior root history")
	assert.Equal(t, 3, rootHist[len(rootHist)-1].At, "stale snapshot must record history at the store's actual message count")
	assert.Contains(t, rootHist[len(rootHist)-1].State, "root_other")
	assert.Contains(t, rootHist[len(rootHist)-1].State, "root_ping")

	var helperHist []session.ToolsetHistoryEntry
	require.NoError(t, json.Unmarshal([]byte(stored.Attributes[session.ToolsetHistoryAttributeKey("helper", "deferred")]), &helperHist))
	assert.GreaterOrEqual(t, len(helperHist), 2, "root command save must not drop helper history")
	assert.Equal(t, 3, helperHist[len(helperHist)-1].At)
	assert.Contains(t, helperHist[len(helperHist)-1].State, "helper_other")
	assert.Contains(t, helperHist[len(helperHist)-1].State, "helper_ping")
}

// Verifies both halves of stale-hydration protection:
//  1. A concurrent command whose initial freshHydrationSession read happens
//     before another command persists a distinct tool retries when toolsetSaveSeq
//     advances instead of overwriting the sibling command's activation.
//  2. RunStream(ctx, staleSess) on a fresh turn (resume == nil) hydrates from
//     the store before persistRoot runs UpdateSession(ctx, sess), so newer
//     store activations are both offered to the model and retained in SQLite.
func TestLocalRuntime_FreshHydrationRetriesAcrossConcurrentSaveAndRunStreamPreservesStore(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	baseStore := durableStore(t).(*session.SQLiteSessionStore)
	var (
		pauseOnce sync.Once
		paused    = make(chan struct{})
		release   = make(chan struct{})
	)
	gatedStore := &getHookStore{SQLiteSessionStore: baseStore}
	gatedStore.afterGet = func() {
		pauseOnce.Do(func() {
			close(paused)
			<-release
		})
	}

	var sawExtra atomic.Bool
	model := &captureToolsProvider{
		onRequest: func(names []string) {
			if slices.Contains(names, "root_extra") {
				sawExtra.Store(true)
			}
		},
		stream: newStreamBuilder().AddContent("ok").AddStopWithUsage(1, 1).Build(),
	}

	dt := deferred.New()
	dt.AddSource(&describedStaticToolSet{
		desc: "root-src",
		list: []tools.Tool{
			{Name: "root_primary", Description: "root_primary", Parameters: map[string]any{"type": "object"}},
			{Name: "root_tertiary", Description: "root_tertiary", Parameters: map[string]any{"type": "object"}},
			{Name: "root_extra", Description: "root_extra", Parameters: map[string]any{"type": "object"}},
		},
	}, true, nil)

	root := agent.New("root", "test",
		agent.WithModel(model),
		agent.WithToolSets(dt),
		agent.WithCommands(types.Commands{
			"activate_primary":  {Instruction: `!add_tool(name=root_primary)`},
			"activate_tertiary": {Instruction: `!add_tool(name=root_tertiary)`},
			"activate_extra":    {Instruction: `!add_tool(name=root_extra)`},
		}),
	)

	rt, err := NewLocalRuntime(
		ctx,
		team.New(team.WithAgents(root)),
		WithSessionStore(gatedStore),
		WithSessionCompaction(false),
		WithModelStore(mockModelStore{}),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, rt.Close()) })

	sess := session.New(session.WithUserMessage("hello"), session.WithToolsApproved(true))
	require.NoError(t, gatedStore.AddSession(ctx, sess))

	rowA, err := baseStore.GetSession(ctx, sess.ID)
	require.NoError(t, err)
	rowB, err := baseStore.GetSession(ctx, sess.ID)
	require.NoError(t, err)
	staleForRun, err := baseStore.GetSession(ctx, sess.ID)
	require.NoError(t, err)

	// Goroutine A reads stale empty state and pauses inside GetSession before
	// locking toolsetScopeMu; Goroutine B saves root_tertiary and releases scope.
	doneA := make(chan struct{})
	go func() {
		defer close(doneA)
		assert.Contains(t, ResolveSessionCommand(ctx, rt, rowA, "/activate_primary"), "root_primary")
	}()
	<-paused
	assert.Contains(t, ResolveSessionCommand(ctx, rt, rowB, "/activate_tertiary"), "root_tertiary")
	close(release)
	<-doneA

	afterConcurrent, err := baseStore.GetSession(ctx, sess.ID)
	require.NoError(t, err)
	assert.Contains(t, afterConcurrent.Attributes[session.ToolsetAttributeKey("root", "deferred")], "root_primary")
	assert.Contains(t, afterConcurrent.Attributes[session.ToolsetAttributeKey("root", "deferred")], "root_tertiary")

	// Advance transcript to 3 messages BEFORE activating root_extra so its history
	// entry is anchored after message 3 while staleForRun still has 1 message.
	_, err = baseStore.AddMessage(ctx, sess.ID, &session.Message{Message: chat.Message{Role: chat.MessageRoleAssistant, Content: "msg-2"}})
	require.NoError(t, err)
	_, err = baseStore.AddMessage(ctx, sess.ID, &session.Message{Message: chat.Message{Role: chat.MessageRoleUser, Content: "msg-3"}})
	require.NoError(t, err)

	// Save root_extra while staleForRun still has 1 message and empty Attributes, then start RunStream with staleForRun.
	rowC, err := baseStore.GetSession(ctx, sess.ID)
	require.NoError(t, err)
	assert.Contains(t, ResolveSessionCommand(ctx, rt, rowC, "/activate_extra"), "root_extra")

	drain(rt.RunStream(ctx, staleForRun))
	assert.True(t, sawExtra.Load(), "RunStream with stale session must hydrate stored command activations before listing")

	finalRow, err := baseStore.GetSession(ctx, sess.ID)
	require.NoError(t, err)
	finalAttr := finalRow.Attributes[session.ToolsetAttributeKey("root", "deferred")]
	assert.Contains(t, finalAttr, "root_primary")
	assert.Contains(t, finalAttr, "root_tertiary")
	assert.Contains(t, finalAttr, "root_extra")

	// Forking at message 1 (before root_extra was activated after message 3)
	// must NOT inherit root_extra even after RunStream(staleForRun) stored it.
	forkedBeforeExtra, err := session.ForkSession(finalRow, 1)
	require.NoError(t, err)
	assert.NotContains(t, forkedBeforeExtra.Attributes[session.ToolsetAttributeKey("root", "deferred")], "root_extra")
	assert.Contains(t, forkedBeforeExtra.Attributes[session.ToolsetAttributeKey("root", "deferred")], "root_primary")
	assert.Contains(t, forkedBeforeExtra.Attributes[session.ToolsetAttributeKey("root", "deferred")], "root_tertiary")

	forkedAfterExtra, err := session.ForkSession(finalRow, 3)
	require.NoError(t, err)
	assert.Contains(t, forkedAfterExtra.Attributes[session.ToolsetAttributeKey("root", "deferred")], "root_extra")
}

// Reverse-order continuation test (#4963132391):
// Activate shared_ping from source-a with /activate_shared, restart with only
// source-b offering shared_ping, let a durable run record add_tool(shared_ping)
// from source-b and suspend, then ContinueStream; the older pending direct
// binding (source-a) in the session row must not override the checkpoint's
// recorded activation (source-b).
func TestDurableRuntime_ContinueStreamKeepsRecordedActivationOverOlderDirectPending(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	store := durableStore(t)

	var aCalls, bCalls atomic.Int32
	newAgent := func(sourceName string, calls *atomic.Int32, m *queueProvider) *agent.Agent {
		shared := tools.Tool{
			Name:        "shared_ping",
			Description: "from " + sourceName,
			Parameters:  map[string]any{"type": "object"},
			Handler: func(context.Context, tools.ToolCall, tools.Runtime) (*tools.ToolCallResult, error) {
				calls.Add(1)
				return tools.ResultSuccess("pong:" + sourceName), nil
			},
		}
		dt := deferred.New()
		dt.AddSource(&describedStaticToolSet{desc: sourceName, list: []tools.Tool{shared}}, true, nil)
		return agent.New("root", "test",
			agent.WithModel(m),
			agent.WithToolSets(dt),
			agent.WithCommands(types.Commands{
				"activate_shared": {Instruction: `!add_tool(name=shared_ping)`},
			}),
		)
	}

	sess := session.New(session.WithUserMessage("hi"), session.WithToolsApproved(true))
	require.NoError(t, store.AddSession(ctx, sess))

	rt1 := durableRuntime(t, store, newAgent("source-a", &aCalls, &queueProvider{id: "test/mock-model"}))
	assert.Contains(t, ResolveSessionCommand(ctx, rt1, sess, "/activate_shared"), "shared_ping")
	require.NoError(t, rt1.Close())

	// Restart with only source-b; the durable run activates shared_ping from B and suspends.
	stalled := &gatedStream{
		MessageStream: newStreamBuilder().AddContent("later").AddStopWithUsage(1, 1).Build(),
		reached:       make(chan struct{}),
		release:       make(chan struct{}),
	}
	m2 := &queueProvider{
		id: "test/mock-model",
		streams: []chat.MessageStream{
			newStreamBuilder().
				AddToolCallName("call_add", deferred.ToolNameAddTool).
				AddToolCallArguments("call_add", `{"name":"shared_ping"}`).
				AddToolCallStopWithUsage(1, 1).
				Build(),
			stalled,
		},
	}
	rt2 := durableRuntime(t, store, newAgent("source-b", &bCalls, m2))
	t.Cleanup(func() { require.NoError(t, rt2.Close()) })

	rowBeforeRun, err := store.GetSession(ctx, sess.ID)
	require.NoError(t, err)
	runCtx, cancelRun := context.WithCancelCause(ctx)
	defer cancelRun(nil)
	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		drain(rt2.RunStream(runCtx, rowBeforeRun))
	}()
	<-stalled.reached
	cancelRun(ErrSuspended)
	close(stalled.release)
	<-runDone

	// Continue in fresh rt3 with only source-b; shared_ping must remain bound to B.
	m3 := &queueProvider{
		id: "test/mock-model",
		streams: []chat.MessageStream{
			newStreamBuilder().
				AddToolCallName("call_use", "shared_ping").
				AddToolCallArguments("call_use", `{}`).
				AddToolCallStopWithUsage(1, 1).
				Build(),
			newStreamBuilder().AddContent("done").AddStopWithUsage(1, 1).Build(),
		},
	}
	rt3 := durableRuntime(t, store, newAgent("source-b", &bCalls, m3))
	t.Cleanup(func() { require.NoError(t, rt3.Close()) })

	continued(t, rt3, sess.ID)
	assert.Zero(t, aCalls.Load())
	assert.Equal(t, int32(1), bCalls.Load(), "continued turn must keep recorded source-b activation over older pending source-a")
}

type countingGetSessionStore struct {
	*session.SQLiteSessionStore

	getCalls atomic.Int32
}

func (s *countingGetSessionStore) GetSession(ctx context.Context, id string) (*session.Session, error) {
	s.getCalls.Add(1)
	return s.SQLiteSessionStore.GetSession(ctx, id)
}

// Verifies per-iteration hydration checks the live scope before calling
// GetSession: multi-iteration turns with a stateful deferred toolset read the
// store at most once at startup (never per iteration), and agents without
// stateful toolsets never trigger GetSession for hydration.
func TestLocalRuntime_HydrationSkipsPerIterationStoreReads(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	echoTool := tools.Tool{
		Name:        "echo",
		Description: "echo",
		Parameters:  map[string]any{"type": "object"},
		Handler: func(context.Context, tools.ToolCall, tools.Runtime) (*tools.ToolCallResult, error) {
			return tools.ResultSuccess("ok"), nil
		},
	}
	twoToolTurn := func() *queueProvider {
		return &queueProvider{
			id: "test/mock-model",
			streams: []chat.MessageStream{
				newStreamBuilder().AddToolCallName("c1", "echo").AddToolCallArguments("c1", `{}`).AddToolCallStopWithUsage(1, 1).Build(),
				newStreamBuilder().AddToolCallName("c2", "echo").AddToolCallArguments("c2", `{}`).AddToolCallStopWithUsage(1, 1).Build(),
				newStreamBuilder().AddContent("done").AddStopWithUsage(1, 1).Build(),
			},
		}
	}

	t.Run("no stateful toolsets makes zero GetSession calls", func(t *testing.T) {
		t.Parallel()
		store := &countingGetSessionStore{SQLiteSessionStore: durableStore(t).(*session.SQLiteSessionStore)}
		root := agent.New("root", "test", agent.WithModel(twoToolTurn()), agent.WithTools(echoTool))
		rt, err := NewLocalRuntime(ctx, team.New(team.WithAgents(root)), WithSessionStore(store), WithSessionCompaction(false), WithModelStore(mockModelStore{}))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, rt.Close()) })

		sess := session.New(session.WithUserMessage("hi"), session.WithToolsApproved(true))
		require.NoError(t, store.AddSession(ctx, sess))
		store.getCalls.Store(0)

		drain(rt.RunStream(ctx, sess))
		assert.Zero(t, store.getCalls.Load())
	})

	t.Run("stateful toolset hydrates once instead of per iteration", func(t *testing.T) {
		t.Parallel()
		store := &countingGetSessionStore{SQLiteSessionStore: durableStore(t).(*session.SQLiteSessionStore)}
		dt := deferred.New()
		dt.AddSource(&describedStaticToolSet{desc: "src", list: []tools.Tool{{Name: "hidden", Description: "hidden"}}}, true, nil)
		root := agent.New("root", "test", agent.WithModel(twoToolTurn()), agent.WithTools(echoTool), agent.WithToolSets(dt))
		rt, err := NewLocalRuntime(ctx, team.New(team.WithAgents(root)), WithSessionStore(store), WithSessionCompaction(false), WithModelStore(mockModelStore{}))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, rt.Close()) })

		sess := session.New(session.WithUserMessage("hi"), session.WithToolsApproved(true))
		require.NoError(t, store.AddSession(ctx, sess))
		store.getCalls.Store(0)

		drain(rt.RunStream(ctx, sess))
		assert.LessOrEqual(t, store.getCalls.Load(), int32(1), "hydration must happen once per session, not per model/tool iteration")
	})
}

// Covers DurableRuntime running from a stale session snapshot (shorter
// transcript than SQLite) across both:
//   - Path A: an add_tool activation during the turn (rec.saveToolsetStateLocked)
//   - Path B: a mid-stream slash-command activation with no add_tool (rec.end)
//
// In both paths, previously stored toolset-history (e.g. root_extra at At=3)
// must stay at At=3 so ForkSession(row, 3) keeps root_extra while excluding the
// turn's new activation, and ForkSession(row, 1) excludes both.
func TestDurableRuntime_RunStreamFromStaleSessionPreservesHistoryAcrossToolAndCommand(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	t.Run("mid-turn add_tool keeps stored history anchored", func(t *testing.T) {
		t.Parallel()
		store := durableStore(t)
		dt := deferred.New()
		dt.AddSource(&describedStaticToolSet{
			desc: "root-src",
			list: []tools.Tool{
				{Name: "root_extra", Description: "root_extra", Parameters: map[string]any{"type": "object"}},
				{Name: "root_new", Description: "root_new", Parameters: map[string]any{"type": "object"}},
			},
		}, true, nil)

		m := &queueProvider{
			id: "test/mock-model",
			streams: []chat.MessageStream{
				newStreamBuilder().
					AddToolCallName("call_new", deferred.ToolNameAddTool).
					AddToolCallArguments("call_new", `{"name":"root_new"}`).
					AddToolCallStopWithUsage(1, 1).
					Build(),
				newStreamBuilder().AddContent("done").AddStopWithUsage(1, 1).Build(),
			},
		}
		root := agent.New("root", "test",
			agent.WithModel(m),
			agent.WithToolSets(dt),
			agent.WithCommands(types.Commands{
				"activate_extra": {Instruction: `!add_tool(name=root_extra)`},
			}),
		)
		rt := durableRuntime(t, store, root)
		t.Cleanup(func() { require.NoError(t, rt.Close()) })

		sess := session.New(session.WithUserMessage("msg-1"), session.WithToolsApproved(true))
		require.NoError(t, store.AddSession(ctx, sess))
		staleSess, err := store.GetSession(ctx, sess.ID)
		require.NoError(t, err)

		_, err = store.AddMessage(ctx, sess.ID, &session.Message{Message: chat.Message{Role: chat.MessageRoleAssistant, Content: "msg-2"}})
		require.NoError(t, err)
		_, err = store.AddMessage(ctx, sess.ID, &session.Message{Message: chat.Message{Role: chat.MessageRoleUser, Content: "msg-3"}})
		require.NoError(t, err)

		freshRow, err := store.GetSession(ctx, sess.ID)
		require.NoError(t, err)
		assert.Contains(t, ResolveSessionCommand(ctx, rt, freshRow, "/activate_extra"), "root_extra")

		drain(rt.RunStream(ctx, staleSess))

		finalRow, err := store.GetSession(ctx, sess.ID)
		require.NoError(t, err)
		forkAt1, err := session.ForkSession(finalRow, 1)
		require.NoError(t, err)
		assert.NotContains(t, forkAt1.Attributes[session.ToolsetAttributeKey("root", "deferred")], "root_extra")
		assert.NotContains(t, forkAt1.Attributes[session.ToolsetAttributeKey("root", "deferred")], "root_new")

		forkAt3, err := session.ForkSession(finalRow, 3)
		require.NoError(t, err)
		assert.Contains(t, forkAt3.Attributes[session.ToolsetAttributeKey("root", "deferred")], "root_extra")
		assert.NotContains(t, forkAt3.Attributes[session.ToolsetAttributeKey("root", "deferred")], "root_new")
	})

	t.Run("mid-stream slash command keeps stored history anchored", func(t *testing.T) {
		t.Parallel()
		store := durableStore(t)
		dt := deferred.New()
		dt.AddSource(&describedStaticToolSet{
			desc: "root-src",
			list: []tools.Tool{
				{Name: "root_extra", Description: "root_extra", Parameters: map[string]any{"type": "object"}},
				{Name: "root_cmd", Description: "root_cmd", Parameters: map[string]any{"type": "object"}},
			},
		}, true, nil)

		stalled := &gatedStream{
			MessageStream: newStreamBuilder().AddContent("done").AddStopWithUsage(1, 1).Build(),
			reached:       make(chan struct{}),
			release:       make(chan struct{}),
		}
		root := agent.New("root", "test",
			agent.WithModel(&queueProvider{id: "test/mock-model", streams: []chat.MessageStream{stalled}}),
			agent.WithToolSets(dt),
			agent.WithCommands(types.Commands{
				"activate_extra": {Instruction: `!add_tool(name=root_extra)`},
				"activate_cmd":   {Instruction: `!add_tool(name=root_cmd)`},
			}),
		)
		rt := durableRuntime(t, store, root)
		t.Cleanup(func() { require.NoError(t, rt.Close()) })

		sess := session.New(session.WithUserMessage("msg-1"), session.WithToolsApproved(true))
		require.NoError(t, store.AddSession(ctx, sess))
		staleSess, err := store.GetSession(ctx, sess.ID)
		require.NoError(t, err)

		_, err = store.AddMessage(ctx, sess.ID, &session.Message{Message: chat.Message{Role: chat.MessageRoleAssistant, Content: "msg-2"}})
		require.NoError(t, err)
		_, err = store.AddMessage(ctx, sess.ID, &session.Message{Message: chat.Message{Role: chat.MessageRoleUser, Content: "msg-3"}})
		require.NoError(t, err)

		freshRow, err := store.GetSession(ctx, sess.ID)
		require.NoError(t, err)
		assert.Contains(t, ResolveSessionCommand(ctx, rt, freshRow, "/activate_extra"), "root_extra")

		// Simulate a stale client handle sending a new prompt ("msg-4") after msg-2/msg-3
		// and root_extra were persisted elsewhere; BeginRun appends "msg-4" at pos 4.
		staleSess.AddMessage(&session.Message{Message: chat.Message{Role: chat.MessageRoleUser, Content: "msg-4"}})

		runDone := make(chan struct{})
		go func() {
			defer close(runDone)
			drain(rt.RunStream(ctx, staleSess))
		}()
		<-stalled.reached

		// Run a slash command against a row snapshot while the stream is open (before rec.end).
		midRow, err := store.GetSession(ctx, sess.ID)
		require.NoError(t, err)
		require.Len(t, session.ConversationItems(midRow.Messages), 4)
		assert.Contains(t, ResolveSessionCommand(ctx, rt, midRow, "/activate_cmd"), "root_cmd")
		close(stalled.release)
		<-runDone

		finalRow, err := store.GetSession(ctx, sess.ID)
		require.NoError(t, err)
		assert.Contains(t, finalRow.Attributes[session.ToolsetAttributeKey("root", "deferred")], "root_cmd")

		forkAt1, err := session.ForkSession(finalRow, 1)
		require.NoError(t, err)
		assert.NotContains(t, forkAt1.Attributes[session.ToolsetAttributeKey("root", "deferred")], "root_extra")
		assert.NotContains(t, forkAt1.Attributes[session.ToolsetAttributeKey("root", "deferred")], "root_cmd")

		forkAt3, err := session.ForkSession(finalRow, 3)
		require.NoError(t, err)
		assert.Contains(t, forkAt3.Attributes[session.ToolsetAttributeKey("root", "deferred")], "root_extra")
		assert.NotContains(t, forkAt3.Attributes[session.ToolsetAttributeKey("root", "deferred")], "root_cmd")

		// midRow ran /activate_cmd after rec.begin persisted message 4, before "done" (message 5),
		// so a fork at position 4 must retain root_cmd rather than losing it at rec.end.
		forkAt4, err := session.ForkSession(finalRow, 4)
		require.NoError(t, err)
		assert.Contains(t, forkAt4.Attributes[session.ToolsetAttributeKey("root", "deferred")], "root_extra")
		assert.Contains(t, forkAt4.Attributes[session.ToolsetAttributeKey("root", "deferred")], "root_cmd")
	})
}

// Verifies acquireSessionToolsetScope re-hydrates from the store even when a
// previous live holder retired right between needsFreshHydration and acquiring
// entry.mu (entering the for loop with trackSave == false).
func TestLocalRuntime_AcquireHydratesAfterConcurrentHolderRetires(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	store := durableStore(t)

	dt := deferred.New()
	dt.AddSource(&describedStaticToolSet{
		desc: "root-src",
		list: []tools.Tool{
			{Name: "root_primary", Description: "root_primary", Parameters: map[string]any{"type": "object"}},
			{Name: "root_tertiary", Description: "root_tertiary", Parameters: map[string]any{"type": "object"}},
		},
	}, true, nil)

	root := agent.New("root", "test",
		agent.WithModel(&queueProvider{id: "test/mock-model"}),
		agent.WithToolSets(dt),
		agent.WithCommands(types.Commands{
			"activate_primary":  {Instruction: `!add_tool(name=root_primary)`},
			"activate_tertiary": {Instruction: `!add_tool(name=root_tertiary)`},
		}),
	)
	rt, err := NewLocalRuntime(ctx, team.New(team.WithAgents(root)), WithSessionStore(store), WithSessionCompaction(false), WithModelStore(mockModelStore{}))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, rt.Close()) })

	sess := session.New(session.WithUserMessage("hi"))
	require.NoError(t, store.AddSession(ctx, sess))
	staleRowA, err := store.GetSession(ctx, sess.ID)
	require.NoError(t, err)
	rowB, err := store.GetSession(ctx, sess.ID)
	require.NoError(t, err)

	// Holder B acquires entry1 so Holder A observes needsFreshHydration == false.
	scopedB := tools.WithStateScope(ctx, sess.ID)
	rt.acquireSessionToolsetScope(scopedB, rowB, []*agent.Agent{root}, false)

	var (
		hooked   atomic.Bool
		aChecked = make(chan struct{})
		bRetired = make(chan struct{})
	)
	rt.beforeScopeAcquire = func() {
		if hooked.CompareAndSwap(false, true) {
			close(aChecked)
			<-bRetired
		}
	}

	doneA := make(chan struct{})
	go func() {
		defer close(doneA)
		assert.Contains(t, ResolveSessionCommand(ctx, rt, staleRowA, "/activate_primary"), "root_primary")
	}()

	// Wait until Holder A has passed needsFreshHydration (with trackSave == false),
	// then activate root_tertiary, save it, and retire entry1 before A locks toolsetScopeMu.
	<-aChecked
	assert.Contains(t, ResolveSessionCommand(ctx, rt, rowB, "/activate_tertiary"), "root_tertiary")
	rt.releaseSessionToolsetScope(scopedB, rowB)
	close(bRetired)
	<-doneA

	stored, err := store.GetSession(ctx, sess.ID)
	require.NoError(t, err)
	attr := stored.Attributes[session.ToolsetAttributeKey("root", "deferred")]
	assert.Contains(t, attr, "root_primary")
	assert.Contains(t, attr, "root_tertiary")
}

// Verifies RunStream(staleSess) revalidates fresh under entry.saveMu against
// concurrent saves occurring between acquireSessionToolsetScope (or an existing
// open holder) and storeWithLiveToolsetStateWithBase.
func TestLocalRuntime_RunStreamRevalidatesBaseUnderSaveMuAcrossConcurrentSave(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	store := durableStore(t)

	dt := deferred.New()
	dt.AddSource(&describedStaticToolSet{
		desc: "root-src",
		list: []tools.Tool{
			{Name: "root_extra", Description: "root_extra", Parameters: map[string]any{"type": "object"}},
			{Name: "root_cmd", Description: "root_cmd", Parameters: map[string]any{"type": "object"}},
		},
	}, true, nil)

	root := agent.New("root", "test",
		agent.WithModel(&queueProvider{
			id:      "test/mock-model",
			streams: []chat.MessageStream{newStreamBuilder().AddContent("done").AddStopWithUsage(1, 1).Build()},
		}),
		agent.WithToolSets(dt),
		agent.WithCommands(types.Commands{
			"activate_extra": {Instruction: `!add_tool(name=root_extra)`},
			"activate_cmd":   {Instruction: `!add_tool(name=root_cmd)`},
		}),
	)
	rt, err := NewLocalRuntime(ctx, team.New(team.WithAgents(root)), WithSessionStore(store), WithSessionCompaction(false), WithModelStore(mockModelStore{}))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, rt.Close()) })

	sess := session.New(session.WithUserMessage("msg-1"), session.WithToolsApproved(true))
	require.NoError(t, store.AddSession(ctx, sess))
	staleSess, err := store.GetSession(ctx, sess.ID)
	require.NoError(t, err)

	_, err = store.AddMessage(ctx, sess.ID, &session.Message{Message: chat.Message{Role: chat.MessageRoleAssistant, Content: "msg-2"}})
	require.NoError(t, err)
	_, err = store.AddMessage(ctx, sess.ID, &session.Message{Message: chat.Message{Role: chat.MessageRoleUser, Content: "msg-3"}})
	require.NoError(t, err)
	rowAt3, err := store.GetSession(ctx, sess.ID)
	require.NoError(t, err)
	assert.Contains(t, ResolveSessionCommand(ctx, rt, rowAt3, "/activate_extra"), "root_extra")

	// Caller 1 loads 3-message fresh and pauses at beforeScopeAcquire;
	// Caller 2 acquires and keeps the scope open while adding msg-4 and saving /activate_cmd (At=4).
	var (
		hooked      atomic.Bool
		paused      = make(chan struct{})
		cmdSaved    = make(chan struct{})
		holderDone  = make(chan struct{})
		holderReady = make(chan struct{})
		releaseHold = make(chan struct{})
	)
	rt.beforeScopeAcquire = func() {
		if hooked.CompareAndSwap(false, true) {
			close(paused)
			<-cmdSaved
		}
	}

	var runEvents <-chan Event
	runStarted := make(chan struct{})
	go func() {
		defer close(runStarted)
		runEvents = rt.RunStream(ctx, staleSess)
	}()

	<-paused
	// Holder keeps scope open while msg-4 is added and /activate_cmd persists at At=4.
	go func() {
		defer close(holderDone)
		_, _ = rt.withSessionToolsetScope(ctx, rowAt3, root, func(context.Context) ([]tools.Tool, error) {
			close(holderReady)
			<-releaseHold
			return nil, nil
		})
	}()
	<-holderReady
	_, err = store.AddMessage(ctx, sess.ID, &session.Message{Message: chat.Message{Role: chat.MessageRoleAssistant, Content: "msg-4"}})
	require.NoError(t, err)
	rowAt4, err := store.GetSession(ctx, sess.ID)
	require.NoError(t, err)
	assert.Contains(t, ResolveSessionCommand(ctx, rt, rowAt4, "/activate_cmd"), "root_cmd")
	close(cmdSaved)

	<-runStarted
	close(releaseHold)
	<-holderDone
	drain(runEvents)

	finalRow, err := store.GetSession(ctx, sess.ID)
	require.NoError(t, err)
	forkAt3, err := session.ForkSession(finalRow, 3)
	require.NoError(t, err)
	assert.Contains(t, forkAt3.Attributes[session.ToolsetAttributeKey("root", "deferred")], "root_extra")
	assert.NotContains(t, forkAt3.Attributes[session.ToolsetAttributeKey("root", "deferred")], "root_cmd",
		"RunStream revalidation under saveMu must preserve At=4 history instead of compressing it back to At=3")

	forkAt4, err := session.ForkSession(finalRow, 4)
	require.NoError(t, err)
	assert.Contains(t, forkAt4.Attributes[session.ToolsetAttributeKey("root", "deferred")], "root_extra")
	assert.Contains(t, forkAt4.Attributes[session.ToolsetAttributeKey("root", "deferred")], "root_cmd")
}

// Verifies that when AddMessage(msg-4) and a concurrent ResolveSessionCommand's
// !add_tool(root_cmd) mutate the live scope BEFORE saveAgentToolsetState bumps
// toolsetSaveSeq, storeWithLiveToolsetStateWithBase still reloads fresh under
// entry.saveMu so At=3 (root_extra) is preserved and At=4 records root_cmd.
func TestLocalRuntime_RunStreamRevalidatesLiveScopeDiffBeforeSaveSeqBumps(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	store := durableStore(t)

	dt := deferred.New()
	dt.AddSource(&describedStaticToolSet{
		desc: "root-src",
		list: []tools.Tool{
			{Name: "root_extra", Description: "root_extra", Parameters: map[string]any{"type": "object"}},
			{Name: "root_cmd", Description: "root_cmd", Parameters: map[string]any{"type": "object"}},
		},
	}, true, nil)

	cmdActivated := make(chan struct{})
	cmdProceed := make(chan struct{})
	signalTool := tools.Tool{
		Name:        "signal_ready",
		Description: "signal",
		Parameters:  map[string]any{"type": "object"},
		Handler: func(context.Context, tools.ToolCall, tools.Runtime) (*tools.ToolCallResult, error) {
			close(cmdActivated)
			<-cmdProceed
			return tools.ResultSuccess("ok"), nil
		},
	}

	root := agent.New("root", "test",
		agent.WithModel(&queueProvider{
			id:      "test/mock-model",
			streams: []chat.MessageStream{newStreamBuilder().AddContent("done").AddStopWithUsage(1, 1).Build()},
		}),
		agent.WithTools(signalTool),
		agent.WithToolSets(dt),
		agent.WithCommands(types.Commands{
			"activate_extra": {Instruction: `!add_tool(name=root_extra)`},
			"activate_cmd":   {Instruction: "!signal_ready()\n!add_tool(name=root_cmd)"},
		}),
	)
	rt, err := NewLocalRuntime(ctx, team.New(team.WithAgents(root)), WithSessionStore(store), WithSessionCompaction(false), WithModelStore(mockModelStore{}))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, rt.Close()) })

	sess := session.New(session.WithUserMessage("msg-1"), session.WithToolsApproved(true))
	require.NoError(t, store.AddSession(ctx, sess))
	staleSess, err := store.GetSession(ctx, sess.ID)
	require.NoError(t, err)

	_, err = store.AddMessage(ctx, sess.ID, &session.Message{Message: chat.Message{Role: chat.MessageRoleAssistant, Content: "msg-2"}})
	require.NoError(t, err)
	_, err = store.AddMessage(ctx, sess.ID, &session.Message{Message: chat.Message{Role: chat.MessageRoleUser, Content: "msg-3"}})
	require.NoError(t, err)
	rowAt3, err := store.GetSession(ctx, sess.ID)
	require.NoError(t, err)
	assert.Contains(t, ResolveSessionCommand(ctx, rt, rowAt3, "/activate_extra"), "root_extra")

	var (
		hooked     atomic.Bool
		paused     = make(chan struct{})
		releaseRun = make(chan struct{})
	)
	rt.beforeScopeAcquire = func() {
		if hooked.CompareAndSwap(false, true) {
			close(paused)
			<-releaseRun
		}
	}

	var runEvents <-chan Event
	runStarted := make(chan struct{})
	go func() {
		defer close(runStarted)
		runEvents = rt.RunStream(ctx, staleSess)
	}()

	<-paused
	// Hold a scope reference while adding msg-4 and mutating live scope via /activate_cmd
	// BEFORE its saveAgentToolsetState bumps toolsetSaveSeq.
	_, err = store.AddMessage(ctx, sess.ID, &session.Message{Message: chat.Message{Role: chat.MessageRoleAssistant, Content: "msg-4"}})
	require.NoError(t, err)
	rowAt4, err := store.GetSession(ctx, sess.ID)
	require.NoError(t, err)

	cmdDone := make(chan struct{})
	go func() {
		defer close(cmdDone)
		assert.Contains(t, ResolveSessionCommand(ctx, rt, rowAt4, "/activate_cmd"), "root_cmd")
	}()
	<-cmdActivated

	// Release RunStream so it takes saveMu first while toolsetSaveSeq == baseSeq,
	// yet live scope differs from base (rowAt3).
	close(releaseRun)
	<-runStarted
	close(cmdProceed)
	<-cmdDone
	drain(runEvents)

	finalRow, err := store.GetSession(ctx, sess.ID)
	require.NoError(t, err)
	forkAt3, err := session.ForkSession(finalRow, 3)
	require.NoError(t, err)
	assert.Contains(t, forkAt3.Attributes[session.ToolsetAttributeKey("root", "deferred")], "root_extra")
	assert.NotContains(t, forkAt3.Attributes[session.ToolsetAttributeKey("root", "deferred")], "root_cmd",
		"revalidation via anyAgentToolsetDiff must reload 4-message row and preserve At=3 boundary")

	forkAt4, err := session.ForkSession(finalRow, 4)
	require.NoError(t, err)
	assert.Contains(t, forkAt4.Attributes[session.ToolsetAttributeKey("root", "deferred")], "root_extra")
	assert.Contains(t, forkAt4.Attributes[session.ToolsetAttributeKey("root", "deferred")], "root_cmd")
}

// Verifies two additional invariants from review:
//  1. A mid-run slash command recorded on a fuller row keeps its earlier anchor
//     when rec.end merges stored toolset-history on the completed run.
//  2. Stateful toolsets carried in sess.ExtraToolSets must be hydrated from a
//     fuller fresh store base (whose ExtraToolSets is nil) and preserved across
//     live diff detection and persistence.
func TestRuntime_MidRunEarlierPositionAndExtraToolSetsOnFreshReload(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	t.Run("mid-run slash command at equal transcript length stays at At=3", func(t *testing.T) {
		t.Parallel()
		store := durableStore(t)
		dt := deferred.New()
		dt.AddSource(&describedStaticToolSet{
			desc: "root-src",
			list: []tools.Tool{
				{Name: "root_extra", Description: "root_extra", Parameters: map[string]any{"type": "object"}},
				{Name: "root_cmd", Description: "root_cmd", Parameters: map[string]any{"type": "object"}},
			},
		}, true, nil)

		stalled := &gatedStream{
			MessageStream: newStreamBuilder().AddContent("msg-4").AddStopWithUsage(1, 1).Build(),
			reached:       make(chan struct{}),
			release:       make(chan struct{}),
		}
		root := agent.New("root", "test",
			agent.WithModel(&queueProvider{id: "test/mock-model", streams: []chat.MessageStream{stalled}}),
			agent.WithToolSets(dt),
			agent.WithCommands(types.Commands{
				"activate_cmd": {Instruction: `!add_tool(name=root_cmd)`},
			}),
		)
		rt := durableRuntime(t, store, root)
		t.Cleanup(func() { require.NoError(t, rt.Close()) })

		// Build a 3-message stored session (msg-1 already stored) and start RunStream
		// cleanly on a fresh row whose last message is msg-3.
		sess := session.New(session.WithUserMessage("msg-1"), session.WithToolsApproved(true))
		require.NoError(t, store.AddSession(ctx, sess))
		_, err := store.AddMessage(ctx, sess.ID, &session.Message{Message: chat.Message{Role: chat.MessageRoleAssistant, Content: "msg-2"}})
		require.NoError(t, err)
		_, err = store.AddMessage(ctx, sess.ID, &session.Message{Message: chat.Message{Role: chat.MessageRoleUser, Content: "msg-3"}})
		require.NoError(t, err)

		// Run with a row where msg-2 and msg-3 are already persisted (len=3), and no
		// duplicate user prompt is added during start (only msg-4 on model response).
		rowAt3, err := store.GetSession(ctx, sess.ID)
		require.NoError(t, err)
		rowAt3.SendUserMessage = false

		runDone := make(chan struct{})
		go func() {
			defer close(runDone)
			drain(rt.RunStream(ctx, rowAt3))
		}()
		<-stalled.reached

		// Wait/read SQLite at the exact moment before msg-4: grab midRow right after
		// rec.begin persisted prompt, note its length N, run /activate_cmd at N,
		// then let the stream finish and persist assistant msg-4 (length N+1).
		midRow, err := store.GetSession(ctx, sess.ID)
		require.NoError(t, err)
		posAtCmd := len(session.ConversationItems(midRow.Messages))
		assert.Contains(t, ResolveSessionCommand(ctx, rt, midRow, "/activate_cmd"), "root_cmd")

		close(stalled.release)
		<-runDone

		finalRow, err := store.GetSession(ctx, sess.ID)
		require.NoError(t, err)
		assert.Len(t, session.ConversationItems(finalRow.Messages), len(session.ConversationItems(rowAt3.Messages)))
		assert.Greater(t, len(session.ConversationItems(finalRow.Messages)), posAtCmd)

		forkBeforeCmd, err := session.ForkSession(finalRow, posAtCmd-1)
		require.NoError(t, err)
		assert.NotContains(t, forkBeforeCmd.Attributes[session.ToolsetAttributeKey("root", "deferred")], "root_cmd",
			"fork before mid-run slash command position must exclude root_cmd")

		forkAtCmdPos, err := session.ForkSession(finalRow, posAtCmd)
		require.NoError(t, err)
		assert.Contains(t, forkAtCmdPos.Attributes[session.ToolsetAttributeKey("root", "deferred")], "root_cmd",
			"rec.end at equal fresh/sess length must preserve earlier mid-run slash command position")
	})

	t.Run("ExtraToolSets preserved when RunStream reloads fresh base", func(t *testing.T) {
		t.Parallel()
		store := durableStore(t)

		extraDT := deferred.New()
		extraDT.AddSource(&describedStaticToolSet{
			desc: "extra-src",
			list: []tools.Tool{
				{Name: "extra_tool", Description: "extra_tool", Parameters: map[string]any{"type": "object"}},
				{Name: "extra_tool_2", Description: "extra_tool_2", Parameters: map[string]any{"type": "object"}},
			},
		}, true, nil)

		activateExtra := func(scopedCtx context.Context, name string) string {
			list, err := extraDT.Tools(scopedCtx)
			if err != nil {
				return err.Error()
			}
			for _, tl := range list {
				if tl.Name == "add_tool" {
					res, err := tl.Handler(scopedCtx, tools.ToolCall{
						Function: tools.FunctionCall{
							Name:      "add_tool",
							Arguments: `{"name":"` + name + `"}`,
						},
					}, nil)
					if err != nil {
						return err.Error()
					}
					if res.IsError {
						return res.Output
					}
					return ""
				}
			}
			return "add_tool not found on extraDT"
		}

		var (
			sawExtra   atomic.Bool
			mutateOnce sync.Once
			mutateErr  string
			rt         *DurableRuntime
			root       *agent.Agent
			rowAt2     *session.Session
		)
		root = agent.New("root", "test",
			agent.WithModel(&captureToolsProvider{
				onRequest: func(names []string) {
					if slices.Contains(names, "extra_tool") {
						sawExtra.Store(true)
					}
					// Activate extra_tool_2 on the live ExtraToolSet without bumping
					// toolsetSaveSeq so rec.end (storeWithLiveToolsetState) must detect
					// the ExtraToolSets diff and reload fresh without dropping either.
					mutateOnce.Do(func() {
						_, err := rt.withSessionToolsetScope(ctx, rowAt2, root, func(scopedCtx context.Context) ([]tools.Tool, error) {
							mutateErr = activateExtra(scopedCtx, "extra_tool_2")
							return nil, nil
						})
						if err != nil && mutateErr == "" {
							mutateErr = err.Error()
						}
					})
				},
				stream: newStreamBuilder().AddContent("ok").AddStopWithUsage(1, 1).Build(),
			}),
		)
		rt = durableRuntime(t, store, root)
		t.Cleanup(func() { require.NoError(t, rt.Close()) })

		sess := session.New(session.WithUserMessage("msg-1"), session.WithToolsApproved(true), session.WithExtraToolSets([]tools.ToolSet{extraDT}))
		require.NoError(t, store.AddSession(ctx, sess))
		staleSess, err := store.GetSession(ctx, sess.ID)
		require.NoError(t, err)
		staleSess.ExtraToolSets = []tools.ToolSet{extraDT}

		_, err = store.AddMessage(ctx, sess.ID, &session.Message{Message: chat.Message{Role: chat.MessageRoleAssistant, Content: "msg-2"}})
		require.NoError(t, err)
		rowAt2, err = store.GetSession(ctx, sess.ID)
		require.NoError(t, err)
		rowAt2.ExtraToolSets = []tools.ToolSet{extraDT}
		resolved := rt.withSessionCommandScope(ctx, rowAt2, func(scopedCtx context.Context) string {
			return activateExtra(scopedCtx, "extra_tool")
		})
		require.Empty(t, resolved)

		drain(rt.RunStream(ctx, staleSess))
		require.Empty(t, mutateErr)
		assert.True(t, sawExtra.Load())

		finalRow, err := store.GetSession(ctx, sess.ID)
		require.NoError(t, err)
		attr := finalRow.Attributes[session.ToolsetAttributeKey("root", "deferred")]
		assert.Contains(t, attr, "extra_tool",
			"reloading fresh base (which has ExtraToolSets==nil) must keep persisted ExtraToolSets state intact")
		assert.Contains(t, attr, "extra_tool_2",
			"reloading fresh base (which has ExtraToolSets==nil) must detect and persist live ExtraToolSets activations")
	})
}

func TestRuntime_StaleSessionMetadataClearedStateAndExtraHydration(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	t.Run("RunStream with stale session preserves Starred Title and host attributes", func(t *testing.T) {
		t.Parallel()
		store := durableStore(t)
		ts := &setStatefulToolSet{}
		root := agent.New("root", "test",
			agent.WithModel(&captureToolsProvider{
				stream: newStreamBuilder().AddContent("ok").AddStopWithUsage(1, 1).Build(),
			}),
			agent.WithToolSets(ts),
		)
		rt := durableRuntime(t, store, root)
		t.Cleanup(func() { require.NoError(t, rt.Close()) })

		sess := session.New(session.WithUserMessage("msg-1"), session.WithToolsApproved(true))
		require.NoError(t, store.AddSession(ctx, sess))
		staleSess, err := store.GetSession(ctx, sess.ID)
		require.NoError(t, err)

		freshRow, err := store.GetSession(ctx, sess.ID)
		require.NoError(t, err)
		freshRow.Starred = true
		freshRow.Title = "Renamed Session"
		freshRow.Attributes = map[string]string{"daw.meta": "keep-me"}
		require.NoError(t, store.UpdateSession(ctx, freshRow))

		drain(rt.RunStream(ctx, staleSess))

		after, err := store.GetSession(ctx, sess.ID)
		require.NoError(t, err)
		assert.True(t, after.Starred, "stale RunStream must not clear Starred")
		assert.Equal(t, "Renamed Session", after.Title, "stale RunStream must not overwrite Title")
		assert.Equal(t, "keep-me", after.Attributes["daw.meta"], "stale RunStream must preserve non-toolset host attributes")
	})

	t.Run("RunStream with stale session respects cleared toolset state in store", func(t *testing.T) {
		t.Parallel()
		store := durableStore(t)
		ts := &setStatefulToolSet{}
		var sawCleared atomic.Bool
		root := agent.New("root", "test",
			agent.WithModel(&captureToolsProvider{
				onRequest: func(names []string) {
					if slices.Contains(names, "cleared_tool") {
						sawCleared.Store(true)
					}
				},
				stream: newStreamBuilder().AddContent("ok").AddStopWithUsage(1, 1).Build(),
			}),
			agent.WithToolSets(ts),
		)
		rt := durableRuntime(t, store, root)
		t.Cleanup(func() { require.NoError(t, rt.Close()) })

		sess := session.New(session.WithUserMessage("msg-1"), session.WithToolsApproved(true))
		sess.SetToolsetState("root", "set", `["cleared_tool"]`)
		require.NoError(t, store.AddSession(ctx, sess))
		staleSess, err := store.GetSession(ctx, sess.ID)
		require.NoError(t, err)

		// Clear root's toolset state in the store while staleSess still holds it.
		freshRow, err := store.GetSession(ctx, sess.ID)
		require.NoError(t, err)
		freshRow.ReplaceToolsetAttributes(nil)
		require.NoError(t, store.UpdateSession(ctx, freshRow))

		drain(rt.RunStream(ctx, staleSess))
		assert.False(t, sawCleared.Load(), "cleared DB state must not be resurrected from stale session")

		after, err := store.GetSession(ctx, sess.ID)
		require.NoError(t, err)
		assert.Empty(t, after.Attributes[session.ToolsetAttributeKey("root", "set")])
		assert.Empty(t, after.Attributes[session.ToolsetHistoryAttributeKey("root", "set")],
			"store-side cleared history must not be resurrected from stale session")

		forkAt1, err := session.ForkSession(after, 1)
		require.NoError(t, err)
		assert.Empty(t, forkAt1.Attributes[session.ToolsetAttributeKey("root", "set")],
			"fork at equal-length message 1 must keep cleared toolset inactive")
		forkAt2, err := session.ForkSession(after, 2)
		require.NoError(t, err)
		assert.Empty(t, forkAt2.Attributes[session.ToolsetAttributeKey("root", "set")])
	})

	t.Run("ExtraToolSets hydrate when joining scope already held without extras", func(t *testing.T) {
		t.Parallel()
		store := durableStore(t)
		baseTS := &setStatefulToolSet{}
		extraDT := deferred.New()
		extraDT.AddSource(&describedStaticToolSet{
			desc: "extra-join-src",
			list: []tools.Tool{{Name: "extra_joined", Description: "extra_joined", Parameters: map[string]any{"type": "object"}}},
		}, true, nil)

		var sawJoined atomic.Bool
		root := agent.New("root", "test",
			agent.WithModel(&captureToolsProvider{
				onRequest: func(names []string) {
					if slices.Contains(names, "extra_joined") {
						sawJoined.Store(true)
					}
				},
				stream: newStreamBuilder().AddContent("ok").AddStopWithUsage(1, 1).Build(),
			}),
			agent.WithToolSets(baseTS),
		)
		rt := durableRuntime(t, store, root)
		t.Cleanup(func() { require.NoError(t, rt.Close()) })

		sess := session.New(session.WithUserMessage("msg-1"), session.WithToolsApproved(true))
		sess.SetToolsetState("root", "deferred", `[{"name":"extra_joined","source":"extra-join-src#0","direct":true,"rev":1}]`)
		require.NoError(t, store.AddSession(ctx, sess))

		noExtraRow, err := store.GetSession(ctx, sess.ID)
		require.NoError(t, err)
		withExtraRow, err := store.GetSession(ctx, sess.ID)
		require.NoError(t, err)
		withExtraRow.ExtraToolSets = []tools.ToolSet{extraDT}

		held, release := make(chan struct{}), make(chan struct{})
		holderDone := make(chan struct{})
		go func() {
			defer close(holderDone)
			_, _ = rt.withSessionToolsetScope(ctx, noExtraRow, root, func(context.Context) ([]tools.Tool, error) {
				close(held)
				<-release
				return nil, nil
			})
		}()
		<-held

		drain(rt.RunStream(ctx, withExtraRow))
		close(release)
		<-holderDone

		assert.True(t, sawJoined.Load(), "joining caller with ExtraToolSets must hydrate them even when base agent was already hydrated")
	})

	t.Run("RunStream with stale session respects cleared/unstarred/equal-length metadata updates", func(t *testing.T) {
		t.Parallel()
		store := durableStore(t)
		ts := &setStatefulToolSet{}
		root := agent.New("root", "test",
			agent.WithModel(&captureToolsProvider{
				stream: newStreamBuilder().AddContent("ok").AddStopWithUsage(1, 1).Build(),
			}),
			agent.WithToolSets(ts),
		)
		rt := durableRuntime(t, store, root)
		t.Cleanup(func() { require.NoError(t, rt.Close()) })

		sess := session.New(session.WithUserMessage("msg-1"), session.WithToolsApproved(true))
		sess.Starred = true
		sess.Title = "Old Title"
		sess.Attributes = map[string]string{
			"daw.old":  "should-stay-deleted",
			"daw.meta": "stale",
		}
		require.NoError(t, store.AddSession(ctx, sess))
		staleSess, err := store.GetSession(ctx, sess.ID)
		require.NoError(t, err)

		// Update metadata in DB without adding messages, including unstarring and removing daw.old.
		freshRow, err := store.GetSession(ctx, sess.ID)
		require.NoError(t, err)
		freshRow.Starred = false
		freshRow.Title = "Updated Title"
		freshRow.Attributes = map[string]string{"daw.meta": "fresh"}
		require.NoError(t, store.UpdateSession(ctx, freshRow))

		// Also pre-hydrate the live scope before RunStream starts.
		_, err = rt.CurrentSessionAgentTools(ctx, freshRow)
		require.NoError(t, err)

		drain(rt.RunStream(ctx, staleSess))

		after, err := store.GetSession(ctx, sess.ID)
		require.NoError(t, err)
		assert.False(t, after.Starred, "stale RunStream must not re-star an unstarred DB session")
		assert.Equal(t, "Updated Title", after.Title, "stale RunStream must preserve updated Title even at equal transcript length")
		assert.Equal(t, "fresh", after.Attributes["daw.meta"])
		_, hasOld := after.Attributes["daw.old"]
		assert.False(t, hasOld, "stale RunStream must not resurrect deleted host attributes")
	})

	t.Run("RunStream with prompt appended on staleSess preserves cleared DB state and DB tie-break on fork", func(t *testing.T) {
		t.Parallel()
		store := durableStore(t)
		ts := &setStatefulToolSet{}
		var sawTool atomic.Bool
		root := agent.New("root", "test",
			agent.WithModel(&captureToolsProvider{
				onRequest: func(names []string) {
					if slices.Contains(names, "stale_tool") || slices.Contains(names, "fresh_tool") {
						sawTool.Store(true)
					}
				},
				stream: newStreamBuilder().AddContent("reply").AddStopWithUsage(1, 1).Build(),
			}),
			agent.WithToolSets(ts),
		)
		rt := durableRuntime(t, store, root)
		t.Cleanup(func() { require.NoError(t, rt.Close()) })

		// Case A: staleSess has stale_tool at At=1 and appends prompt msg-2 (len=2 > store len=1),
		// while DB cleared root.set completely.
		sessA := session.New(session.WithUserMessage("msg-1"), session.WithToolsApproved(true))
		sessA.SetToolsetState("root", "set", `["stale_tool"]`)
		require.NoError(t, store.AddSession(ctx, sessA))
		staleA, err := store.GetSession(ctx, sessA.ID)
		require.NoError(t, err)

		freshA, err := store.GetSession(ctx, sessA.ID)
		require.NoError(t, err)
		freshA.ReplaceToolsetAttributes(nil)
		require.NoError(t, store.UpdateSession(ctx, freshA))

		staleA.AddMessage(&session.Message{Message: chat.Message{Role: chat.MessageRoleUser, Content: "msg-2"}})
		drain(rt.RunStream(ctx, staleA))
		assert.False(t, sawTool.Load(), "cleared DB state must stay cleared even when staleSess appends a prompt")

		afterA, err := store.GetSession(ctx, sessA.ID)
		require.NoError(t, err)
		forkA1, err := session.ForkSession(afterA, 1)
		require.NoError(t, err)
		assert.Empty(t, forkA1.Attributes[session.ToolsetAttributeKey("root", "set")])
		forkA2, err := session.ForkSession(afterA, 2)
		require.NoError(t, err)
		assert.Empty(t, forkA2.Attributes[session.ToolsetAttributeKey("root", "set")])

		// Case B: staleSess has stale_tool at At=1 (unanchored) and appends msg-2 (len=2),
		// while DB replaced At=1 with anchored fresh_tool (len=1 < len=2).
		sessB := session.New(session.WithUserMessage("msg-1"), session.WithToolsApproved(true))
		sessB.SetToolsetState("root", "set", `["stale_tool"]`)
		require.NoError(t, store.AddSession(ctx, sessB))
		staleB, err := store.GetSession(ctx, sessB.ID)
		require.NoError(t, err)

		freshB, err := store.GetSession(ctx, sessB.ID)
		require.NoError(t, err)
		freshHist, err := json.Marshal([]session.ToolsetHistoryEntry{{
			At:          1,
			AnchorMsgID: freshB.Messages[0].Message.Message.MessageID,
			AnchorOccur: 1,
			AfterAnchor: 0,
			State:       `["fresh_tool"]`,
		}})
		require.NoError(t, err)
		freshB.ReplaceToolsetAttributes(map[string]string{
			session.ToolsetAttributeKey("root", "set"):        `["fresh_tool"]`,
			session.ToolsetHistoryAttributeKey("root", "set"): string(freshHist),
		})
		require.NoError(t, store.UpdateSession(ctx, freshB))

		staleB.AddMessage(&session.Message{Message: chat.Message{Role: chat.MessageRoleUser, Content: "msg-2"}})
		drain(rt.RunStream(ctx, staleB))

		afterB, err := store.GetSession(ctx, sessB.ID)
		require.NoError(t, err)
		forkB1, err := session.ForkSession(afterB, 1)
		require.NoError(t, err)
		assert.JSONEq(t, `["fresh_tool"]`, forkB1.Attributes[session.ToolsetAttributeKey("root", "set")],
			"DB state at At=1 must win over staleSess on ForkSession even when len(base) < len(sess)")
		forkB2, err := session.ForkSession(afterB, 2)
		require.NoError(t, err)
		assert.JSONEq(t, `["fresh_tool"]`, forkB2.Attributes[session.ToolsetAttributeKey("root", "set")])
	})

	t.Run("multi-agent ExtraToolSets hydrate for every already-hydrated agent", func(t *testing.T) {
		t.Parallel()
		store := durableStore(t)
		rootTS := &setStatefulToolSet{}
		helperTS := &setStatefulToolSet{}
		extraDT := deferred.New()
		extraDT.AddSource(&describedStaticToolSet{
			desc: "helper-extra-src",
			list: []tools.Tool{{Name: "helper_extra", Description: "helper_extra", Parameters: map[string]any{"type": "object"}}},
		}, true, nil)

		var sawHelperExtra atomic.Bool
		helper := agent.New("helper", "helper",
			agent.WithModel(&captureToolsProvider{
				onRequest: func(names []string) {
					if slices.Contains(names, "helper_extra") {
						sawHelperExtra.Store(true)
					}
				},
				stream: newStreamBuilder().AddContent("helper-ok").AddStopWithUsage(1, 1).Build(),
			}),
			agent.WithToolSets(helperTS),
		)
		root := agent.New("root", "root",
			agent.WithModel(&captureToolsProvider{
				stream: newStreamBuilder().AddContent("root-ok").AddStopWithUsage(1, 1).Build(),
			}),
			agent.WithToolSets(rootTS),
			agent.WithSubAgents(helper),
		)
		rt := durableRuntime(t, store, root, helper)
		t.Cleanup(func() { require.NoError(t, rt.Close()) })

		sess := session.New(session.WithUserMessage("msg-1"), session.WithToolsApproved(true), session.WithAgentName("helper"))
		sess.SetToolsetState("helper", "deferred", `[{"name":"helper_extra","source":"helper-extra-src#0","direct":true,"rev":1}]`)
		require.NoError(t, store.AddSession(ctx, sess))

		noExtraRow, err := store.GetSession(ctx, sess.ID)
		require.NoError(t, err)
		withExtraRow, err := store.GetSession(ctx, sess.ID)
		require.NoError(t, err)
		withExtraRow.AgentName = "helper"
		withExtraRow.ExtraToolSets = []tools.ToolSet{extraDT}

		// Hold scope open for both root and helper WITHOUT ExtraToolSets first.
		held, release := make(chan struct{}), make(chan struct{})
		holderDone := make(chan struct{})
		go func() {
			defer close(holderDone)
			_, _ = rt.withSessionToolsetScope(ctx, noExtraRow, root, func(context.Context) ([]tools.Tool, error) {
				rt.acquireSessionToolsetScope(ctx, noExtraRow, []*agent.Agent{root, helper}, false)
				defer rt.releaseSessionToolsetScope(ctx, noExtraRow)
				close(held)
				<-release
				return nil, nil
			})
		}()
		<-held

		drain(rt.RunStream(ctx, withExtraRow))
		close(release)
		<-holderDone

		assert.True(t, sawHelperExtra.Load(), "second already-hydrated agent (helper) must also hydrate ExtraToolSets")
	})
}

// Saving a slash-command activation while the same *session.Session is having
// messages appended concurrently must remain race-free under -race (#5054100972).
func TestLocalRuntime_ConcurrentLiveAppendAndCommandSaveNoRace(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	store := durableStore(t)

	dt := deferred.New()
	dt.AddSource(&describedStaticToolSet{
		desc: "root-src",
		list: []tools.Tool{
			{Name: "root_cmd", Description: "root_cmd", Parameters: map[string]any{"type": "object"}},
		},
	}, true, nil)

	root := agent.New("root", "test",
		agent.WithModel(&captureToolsProvider{
			stream: newStreamBuilder().AddContent("ok").AddStopWithUsage(1, 1).Build(),
		}),
		agent.WithToolSets(dt),
		agent.WithCommands(types.Commands{
			"activate_cmd": {Instruction: `!add_tool(name=root_cmd)`},
		}),
	)
	rt, err := NewLocalRuntime(ctx, team.New(team.WithAgents(root)),
		WithSessionStore(store), WithSessionCompaction(false), WithModelStore(mockModelStore{}))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, rt.Close()) })

	sess := session.New(session.WithUserMessage("msg-1"), session.WithToolsApproved(true))
	require.NoError(t, store.AddSession(ctx, sess))

	var wg sync.WaitGroup
	wg.Go(func() {
		for range 25 {
			sess.AddMessage(&session.Message{Message: chat.Message{
				Role:    chat.MessageRoleAssistant,
				Content: "stream-chunk",
			}})
		}
	})
	var cmdOut string
	wg.Go(func() {
		cmdOut = ResolveSessionCommand(ctx, rt, sess, "/activate_cmd")
	})
	wg.Wait()

	assert.Contains(t, cmdOut, "root_cmd")
	reloaded, err := store.GetSession(ctx, sess.ID)
	require.NoError(t, err)
	assert.Contains(t, reloaded.Attributes[session.ToolsetAttributeKey("root", "deferred")], "root_cmd")
}

// Verifies that:
//  1. Concurrent DB updates to Permissions, SafetyPolicy, and AgentModelOverrides
//     are preserved when RunStream starts from a stale snapshot.
//  2. Caller mutations made immediately before RunStream (e.g. SetSafetyPolicy,
//     WithMaxIterations) persist even without SetAttribute dirtying.
//  3. Mid-run persistSessionWithSync (recordPromptAcceptance) keeps both concurrent
//     DB Starred updates and committed deferred activations intact.
func TestLocalRuntime_CallerVsConcurrentStoreMetadataColumnsAndMidRunSync(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	t.Run("stale RunStream preserves DB Permissions SafetyPolicy and ModelOverrides while saving caller updates", func(t *testing.T) {
		t.Parallel()
		store := durableStore(t)
		ts := &setStatefulToolSet{}
		root := agent.New("root", "test",
			agent.WithModel(&captureToolsProvider{
				stream: newStreamBuilder().AddContent("ok").AddStopWithUsage(1, 1).Build(),
			}),
			agent.WithToolSets(ts),
		)
		rt := durableRuntime(t, store, root)
		t.Cleanup(func() { require.NoError(t, rt.Close()) })

		sess := session.New(session.WithUserMessage("msg-1"), session.WithToolsApproved(true))
		require.NoError(t, store.AddSession(ctx, sess))
		staleSess, err := store.GetSession(ctx, sess.ID)
		require.NoError(t, err)

		freshRow, err := store.GetSession(ctx, sess.ID)
		require.NoError(t, err)
		freshRow.AppendPermissionAllow("bash")
		freshRow.SetAgentModelOverride("root", "openai/gpt-4o")
		freshRow.SetSafetyPolicy(session.SafetyPolicyBalanced)
		require.NoError(t, store.UpdateSession(ctx, freshRow))

		// Caller explicitly narrows MaxIterations without touching Permissions/Models/Safety.
		session.WithMaxIterations(5)(staleSess)

		drain(rt.RunStream(ctx, staleSess))

		after, err := store.GetSession(ctx, sess.ID)
		require.NoError(t, err)
		assert.Equal(t, 5, after.MaxIterations)
		assert.Equal(t, session.SafetyPolicyBalanced, after.SafetyPolicy)
		assert.Equal(t, map[string]string{"root": "openai/gpt-4o"}, after.AgentModelOverrides)
		require.NotNil(t, after.Permissions)
		assert.Contains(t, after.Permissions.Allow, "bash")
	})

	t.Run("mid-run recordPromptAcceptance keeps concurrent Starred and committed activations", func(t *testing.T) {
		t.Parallel()
		store := durableStore(t)
		dt := deferred.New()
		dt.AddSource(&describedStaticToolSet{
			desc: "root-src",
			list: []tools.Tool{{Name: "root_extra", Description: "root_extra", Parameters: map[string]any{"type": "object"}}},
		}, true, nil)

		m := &queueProvider{
			id: "test/mock-model",
			streams: []chat.MessageStream{
				newStreamBuilder().
					AddToolCallName("call_1", deferred.ToolNameAddTool).
					AddToolCallArguments("call_1", `{"name":"root_extra"}`).
					AddToolCallStopWithUsage(1, 1).
					Build(),
				newStreamBuilder().AddContent("done").AddStopWithUsage(1, 1).Build(),
			},
		}
		root := agent.New("root", "test",
			agent.WithModel(m),
			agent.WithToolSets(dt),
		)
		rt := durableRuntime(t, store, root)
		t.Cleanup(func() { require.NoError(t, rt.Close()) })

		sess := session.New(session.WithOrigin(session.OriginAGUI), session.WithUserMessage("msg-1"), session.WithToolsApproved(true))
		require.NoError(t, store.AddSession(ctx, sess))
		// Star session concurrently in DB before RunStream/recordPromptAcceptance runs.
		require.NoError(t, store.SetSessionStarred(ctx, sess.ID, true))

		// Re-run persistSessionWithSync directly after add_tool committed on sess
		// (mimicking mid-run recordPromptAcceptance / persistRoute after a slash command)
		// to ensure neither Starred nor live-scope activations are dropped.
		drain(rt.RunStream(ctx, sess))
		after, err := store.GetSession(ctx, sess.ID)
		require.NoError(t, err)
		assert.True(t, after.Starred, "recordPromptAcceptance mid-run sync must keep concurrent Starred")
		assert.Contains(t, after.Attributes[session.ToolsetAttributeKey("root", "deferred")], "root_extra",
			"recordPromptAcceptance must not wipe live/committed toolset activations")

		// Also verify persistSessionWithSync while a scope is live preserves both Starred and live toolset state.
		cmdSess := after
		require.NoError(t, rt.SetCurrentAgent(ctx, "root"))
		_, err = rt.withSessionToolsetScope(ctx, cmdSess, root, func(scopedCtx context.Context) ([]tools.Tool, error) {
			require.NoError(t, store.SetSessionStarred(ctx, cmdSess.ID, false))
			cmdSess.SetAttribute("custom.route", "v1")
			rt.persistSessionWithSync(scopedCtx, cmdSess, "custom attribute")
			return nil, nil
		})
		require.NoError(t, err)

		reloaded, err := store.GetSession(ctx, sess.ID)
		require.NoError(t, err)
		assert.False(t, reloaded.Starred, "persistSessionWithSync under live scope must preserve concurrent unstar")
		assert.Equal(t, "v1", reloaded.Attributes["custom.route"])
		assert.Contains(t, reloaded.Attributes[session.ToolsetAttributeKey("root", "deferred")], "root_extra")
	})

	t.Run("persistSessionWithSync syncs cleared store when fresh is shorter and bumps toolsetSaveSeq", func(t *testing.T) {
		t.Parallel()
		store := durableStore(t)
		dt := deferred.New()
		dt.AddSource(&describedStaticToolSet{
			desc: "root-src",
			list: []tools.Tool{
				{Name: "root_old", Description: "root_old", Parameters: map[string]any{"type": "object"}},
				{Name: "root_live", Description: "root_live", Parameters: map[string]any{"type": "object"}},
			},
		}, true, nil)
		root := agent.New("root", "test",
			agent.WithModel(&queueProvider{id: "test/mock-model"}),
			agent.WithToolSets(dt),
		)
		rt := durableRuntime(t, store, root)
		t.Cleanup(func() { require.NoError(t, rt.Close()) })

		key := session.ToolsetAttributeKey("root", "deferred")
		histKey := session.ToolsetHistoryAttributeKey("root", "deferred")

		// Store holds a shorter session (1 message) whose toolset state was explicitly cleared.
		stored := session.New(session.WithOrigin(session.OriginAGUI), session.WithUserMessage("msg-1"))
		require.NoError(t, store.AddSession(ctx, stored))

		// Caller holds a stale longer copy (2 messages) with old toolset state still present,
		// and no live scope is active: persistSessionWithSync must adopt store clear, not resurrect root_old.
		staleSess := stored.Clone()
		staleSess.AddMessage(session.UserMessage("unpersisted-msg-2"))
		staleSess.SetToolsetState("root", "deferred", `[{"name":"root_old"}]`)

		rt.persistSessionWithSync(ctx, staleSess, "route update")

		afterStale, err := store.GetSession(ctx, stored.ID)
		require.NoError(t, err)
		assert.Empty(t, afterStale.Attributes[key], "must not resurrect cleared store state when fresh is shorter")
		assert.Empty(t, afterStale.Attributes[histKey])

		// With a live scope active while fresh is shorter than sess, live activations are snapshotted
		// onto sess without resurrecting cleared store state, and toolsetSaveSeq is bumped.
		liveSess := afterStale.Clone()
		liveSess.AddMessage(session.UserMessage("live-turn-3"))
		liveSess.SetToolsetState("root", "deferred", `[{"name":"root_old"}]`)
		seqBefore := rt.toolsetSaveSeq.Load()
		_, err = rt.withSessionToolsetScope(ctx, afterStale, root, func(scopedCtx context.Context) ([]tools.Tool, error) {
			tl, listErr := dt.Tools(scopedCtx)
			require.NoError(t, listErr)
			for _, tool := range tl {
				if tool.Name == deferred.ToolNameAddTool {
					_, callErr := tool.Handler(scopedCtx, tools.ToolCall{
						Function: tools.FunctionCall{Name: deferred.ToolNameAddTool, Arguments: `{"name":"root_live"}`},
					}, nil)
					require.NoError(t, callErr)
				}
			}
			rt.persistSessionWithSync(scopedCtx, liveSess, "live sync")
			return nil, nil
		})
		require.NoError(t, err)
		assert.Greater(t, rt.toolsetSaveSeq.Load(), seqBefore)

		afterLive, err := store.GetSession(ctx, stored.ID)
		require.NoError(t, err)
		assert.Contains(t, afterLive.Attributes[key], "root_live")
		assert.NotContains(t, afterLive.Attributes[key], "root_old")

		// Even when GetSession returns ErrNotFound, an active live scope still snapshots onto sess.
		missing := session.New(session.WithUserMessage("missing-from-store"))
		_, err = rt.withSessionToolsetScope(ctx, missing, root, func(scopedCtx context.Context) ([]tools.Tool, error) {
			tl, listErr := dt.Tools(scopedCtx)
			require.NoError(t, listErr)
			for _, tool := range tl {
				if tool.Name == deferred.ToolNameAddTool {
					_, callErr := tool.Handler(scopedCtx, tools.ToolCall{
						Function: tools.FunctionCall{Name: deferred.ToolNameAddTool, Arguments: `{"name":"root_live"}`},
					}, nil)
					require.NoError(t, callErr)
				}
			}
			rt.persistSessionWithSync(scopedCtx, missing, "unsaved scope")
			return nil, nil
		})
		require.NoError(t, err)
		assert.Contains(t, missing.Attributes[key], "root_live")
	})

	t.Run("Strict to YOLO to two turns to Strict round trip preserves prior safety policy", func(t *testing.T) {
		t.Parallel()
		store := durableStore(t)
		dt := deferred.New()
		dt.AddSource(&describedStaticToolSet{
			desc: "root-src",
			list: []tools.Tool{{Name: "root_extra", Description: "root_extra", Parameters: map[string]any{"type": "object"}}},
		}, true, nil)
		m := &queueProvider{
			id: "test/mock-model",
			streams: []chat.MessageStream{
				newStreamBuilder().AddContent("turn 1").AddStopWithUsage(1, 1).Build(),
				newStreamBuilder().AddContent("turn 2").AddStopWithUsage(1, 1).Build(),
				newStreamBuilder().AddContent("turn 3").AddStopWithUsage(1, 1).Build(),
			},
		}
		root := agent.New("root", "test",
			agent.WithModel(m),
			agent.WithToolSets(dt),
		)
		rt := durableRuntime(t, store, root)
		t.Cleanup(func() { require.NoError(t, rt.Close()) })

		sess := session.New(
			session.WithSafetyPolicy(session.SafetyPolicyStrict),
			session.WithUserMessage("msg-1"),
		)
		require.NoError(t, store.AddSession(ctx, sess))

		// Toggle YOLO on: autonomous active, Strict held in PriorSafetyPolicy.
		sess.ToggleYolo()
		require.Equal(t, session.SafetyPolicyAutonomous, sess.GetSafetyPolicy())
		require.Equal(t, session.SafetyPolicyStrict, sess.GetPriorSafetyPolicy())

		// Turn 1 saves Autonomous and clears dirty bits.
		drain(rt.RunStream(ctx, sess))
		afterTurn1, err := store.GetSession(ctx, sess.ID)
		require.NoError(t, err)
		assert.Equal(t, session.SafetyPolicyAutonomous, afterTurn1.GetSafetyPolicy())

		// Turn 2 hydrates from SQLite (which does not persist PriorSafetyPolicy).
		sess.AddMessage(session.UserMessage("msg-2"))
		drain(rt.RunStream(ctx, sess))
		assert.Equal(t, session.SafetyPolicyStrict, sess.GetPriorSafetyPolicy(),
			"second-turn SQLite hydration must not wipe live YOLO-toggle memory when stored policy is unchanged")

		// Toggling YOLO off must restore Strict rather than falling back to legacy empty mode.
		sess.ToggleYolo()
		assert.Equal(t, session.SafetyPolicyStrict, sess.GetSafetyPolicy())
		assert.Empty(t, sess.GetPriorSafetyPolicy())

		sess.AddMessage(session.UserMessage("msg-3"))
		drain(rt.RunStream(ctx, sess))
		afterTurn3, err := store.GetSession(ctx, sess.ID)
		require.NoError(t, err)
		assert.Equal(t, session.SafetyPolicyStrict, afterTurn3.GetSafetyPolicy())
		assert.False(t, afterTurn3.ToolsApproved)
	})

	t.Run("SetSessionStarred between hydration read and write is not undone", func(t *testing.T) {
		t.Parallel()
		rawStore := durableStore(t)
		hooked := &getHookStore{SQLiteSessionStore: rawStore.(*session.SQLiteSessionStore)}

		dt := deferred.New()
		dt.AddSource(&describedStaticToolSet{
			desc: "root-src",
			list: []tools.Tool{{Name: "root_extra", Description: "root_extra", Parameters: map[string]any{"type": "object"}}},
		}, true, nil)
		root := agent.New("root", "test",
			agent.WithModel(&queueProvider{
				id: "test/mock-model",
				streams: []chat.MessageStream{
					newStreamBuilder().AddContent("done").AddStopWithUsage(1, 1).Build(),
				},
			}),
			agent.WithToolSets(dt),
		)
		rt := durableRuntime(t, hooked, root)
		t.Cleanup(func() { require.NoError(t, rt.Close()) })

		sess := session.New(session.WithUserMessage("msg-1"), session.WithToolsApproved(true))
		require.NoError(t, hooked.AddSession(ctx, sess))

		// Commit SetSessionStarred right after the hydration GetSession read
		// returns Starred=false and before persistRoot writes.
		var starErr error
		hooked.mu.Lock()
		hooked.afterGet = func() {
			starErr = hooked.SetSessionStarred(ctx, sess.ID, true)
		}
		hooked.mu.Unlock()

		drain(rt.RunStream(ctx, sess))
		require.NoError(t, starErr)

		afterRun, err := hooked.GetSession(ctx, sess.ID)
		require.NoError(t, err)
		assert.True(t, afterRun.Starred, "RunStream persistRoot must not undo SetSessionStarred committed between read and write")

		// Same read/write gap on persistSessionWithSync: commit unstar between GetSession and UpdateTurnSession.
		var unstarErr error
		hooked.mu.Lock()
		hooked.afterGet = func() {
			unstarErr = hooked.SetSessionStarred(ctx, sess.ID, false)
		}
		hooked.mu.Unlock()

		afterRun.SetAttribute("runtime.route", "v2")
		rt.persistSessionWithSync(ctx, afterRun, "route sync")
		require.NoError(t, unstarErr)

		afterSync, err := hooked.GetSession(ctx, sess.ID)
		require.NoError(t, err)
		assert.False(t, afterSync.Starred, "persistSessionWithSync must not undo SetSessionStarred committed between read and write")
		assert.Equal(t, "v2", afterSync.Attributes["runtime.route"])
	})

	t.Run("BeginRun preserves concurrent slash command saved after persistRoot", func(t *testing.T) {
		t.Parallel()
		rawStore := durableStore(t)
		sqlStore := rawStore.(*session.SQLiteSessionStore)
		sess := session.New(session.WithOrigin(session.OriginAGUI), session.WithUserMessage("msg-1"))
		require.NoError(t, sqlStore.AddSession(ctx, sess))

		// Simulate persistRoot completing cleanly and clearing dirtyToolset.
		sess.SetToolsetState("root", "deferred", `[{"name":"initial"}]`)
		require.NoError(t, session.UpdateTurnMetadata(ctx, sqlStore, sess, true))

		// Concurrent slash command writes a new toolset activation before BeginRun starts.
		key := session.ToolsetAttributeKey("root", "deferred")
		require.NoError(t, sqlStore.UpdateAgentToolsetAttributes(ctx, sess.ID, sess.Origin, "root", map[string]string{
			key: `[{"name":"initial"},{"name":"slash_cmd"}]`,
		}))

		// Now BeginRun commits with stale in-memory sess (dirtyToolset == false).
		require.NoError(t, sqlStore.BeginRun(ctx, sess, nil, []byte(`{}`)))

		reloaded, err := sqlStore.GetSession(ctx, sess.ID)
		require.NoError(t, err)
		assert.Contains(t, reloaded.Attributes[key], "slash_cmd",
			"BeginRun must not clobber concurrent slash-command activations saved after persistRoot")
	})

	t.Run("ContinueStream preserves PriorSafetyPolicy across suspend and resume", func(t *testing.T) {
		t.Parallel()
		store := durableStore(t)
		dt := deferred.New()
		dt.AddSource(&describedStaticToolSet{
			desc: "root-src",
			list: []tools.Tool{{Name: "root_extra", Description: "root_extra", Parameters: map[string]any{"type": "object"}}},
		}, true, nil)

		hooked := hooks.NewRegistry()
		runCtx, cancelRun := context.WithCancelCause(ctx)
		require.NoError(t, hooked.RegisterBuiltin("cancel_on_add", func(context.Context, *hooks.Input, []string) (*hooks.Output, error) {
			cancelRun(ErrSuspended)
			return nil, nil
		}))
		hookCfg := &latest.HooksConfig{
			PostToolUse: []latest.HookMatcherConfig{{
				Matcher: deferred.ToolNameAddTool,
				Hooks:   []latest.HookDefinition{{Type: hooks.HookTypeBuiltin, Command: "cancel_on_add"}},
			}},
		}
		rt1 := durableRuntime(t, store, agent.New("root", "test",
			agent.WithModel(&queueProvider{
				id: "test/mock-model",
				streams: []chat.MessageStream{
					newStreamBuilder().
						AddToolCallName("call_1", deferred.ToolNameAddTool).
						AddToolCallArguments("call_1", `{"name":"root_extra"}`).
						AddToolCallStopWithUsage(1, 1).
						Build(),
				},
			}),
			agent.WithToolSets(dt),
			agent.WithHooks(hookCfg),
		))
		rt1.hooks.registry = hooked
		rt1.hooks.buildExecutors()
		t.Cleanup(func() { require.NoError(t, rt1.Close()) })

		sess := session.New(session.WithSafetyPolicy(session.SafetyPolicyStrict), session.WithUserMessage("suspend"))
		sess.ToggleYolo()
		require.Equal(t, session.SafetyPolicyStrict, sess.GetPriorSafetyPolicy())
		require.NoError(t, store.AddSession(ctx, sess))

		drain(rt1.RunStream(runCtx, sess))

		rt2 := durableRuntime(t, store, agent.New("root", "test",
			agent.WithModel(&queueProvider{
				id:      "test/mock-model",
				streams: []chat.MessageStream{newStreamBuilder().AddContent("resumed").AddStopWithUsage(1, 1).Build()},
			}),
			agent.WithToolSets(dt),
		))
		t.Cleanup(func() { require.NoError(t, rt2.Close()) })

		resumed, events, err := rt2.ContinueStream(ctx, sess.ID)
		require.NoError(t, err)
		drain(events)

		assert.Equal(t, session.SafetyPolicyStrict, resumed.GetPriorSafetyPolicy())
		resumed.ToggleYolo()
		assert.Equal(t, session.SafetyPolicyStrict, resumed.GetSafetyPolicy())
	})

	t.Run("transfer_task child stream clears inherited call ID so deferred add_tool commits", func(t *testing.T) {
		t.Parallel()
		store := durableStore(t)
		helperDT := deferred.New()
		helperDT.AddSource(&describedStaticToolSet{
			desc: "helper-src",
			list: []tools.Tool{{Name: "child_secret_tool", Description: "child_secret_tool", Parameters: map[string]any{"type": "object"}}},
		}, true, nil)

		var sawChildToolInTurn2 atomic.Bool
		helperQueue := &queueProvider{
			id: "test/mock-model",
			streams: []chat.MessageStream{
				newStreamBuilder().
					AddToolCallName("child_add_1", deferred.ToolNameAddTool).
					AddToolCallArguments("child_add_1", `{"name":"child_secret_tool"}`).
					AddToolCallStopWithUsage(1, 1).
					Build(),
				newStreamBuilder().AddContent("helper done").AddStopWithUsage(1, 1).Build(),
			},
		}
		var turnCount atomic.Int32
		helperModel := &captureToolsQueueProvider{
			queueProvider: helperQueue,
			onRequest: func(names []string) {
				if turnCount.Add(1) == 2 && slices.Contains(names, "child_secret_tool") {
					sawChildToolInTurn2.Store(true)
				}
			},
		}
		helper := agent.New("helper", "helper",
			agent.WithModel(helperModel),
			agent.WithToolSets(helperDT),
		)

		root := agent.New("root", "root",
			agent.WithModel(&queueProvider{
				id: "test/mock-model",
				streams: []chat.MessageStream{
					newStreamBuilder().
						AddToolCallName("parent_transfer", "transfer_task").
						AddToolCallArguments("parent_transfer", `{"agent":"helper","task":"activate child_secret_tool","expected_output":"done"}`).
						AddToolCallStopWithUsage(1, 1).
						Build(),
					newStreamBuilder().AddContent("root done").AddStopWithUsage(1, 1).Build(),
				},
			}),
			agent.WithToolSets(transfertask.New()),
			agent.WithSubAgents(helper),
		)
		rt := durableRuntime(t, store, root, helper)
		t.Cleanup(func() { require.NoError(t, rt.Close()) })

		sess := session.New(session.WithUserMessage("run child"), session.WithToolsApproved(true))
		require.NoError(t, store.AddSession(ctx, sess))
		drain(rt.RunStream(ctx, sess))

		assert.True(t, sawChildToolInTurn2.Load(), "child stream turn 2 must see child_secret_tool")
		reloaded, err := store.GetSession(ctx, sess.ID)
		require.NoError(t, err)
		sub := lastAttachedSubSession(reloaded)
		require.NotNil(t, sub)
		assert.Contains(t, sub.Attributes[session.ToolsetAttributeKey("helper", "deferred")], `"child_secret_tool"`,
			"child stream add_tool must commit instead of staying uncommitted under parent transfer_task call ID")
	})

	t.Run("multi-agent ExtraToolSets preserve active state even when sibling agent has empty state", func(t *testing.T) {
		t.Parallel()
		store := durableStore(t)
		extraDT := deferred.New()
		extraDT.AddSource(&describedStaticToolSet{
			desc: "root-extra-src",
			list: []tools.Tool{{Name: "root_extra", Description: "root_extra", Parameters: map[string]any{"type": "object"}}},
		}, true, nil)

		var sawRootExtra atomic.Bool
		// Name sibling "alpha" so alphabetically "alpha" sorts before "root" in team.AgentNames().
		alpha := agent.New("alpha", "alpha",
			agent.WithModel(&captureToolsProvider{
				stream: newStreamBuilder().AddContent("alpha-ok").AddStopWithUsage(1, 1).Build(),
			}),
		)
		root := agent.New("root", "root",
			agent.WithModel(&captureToolsProvider{
				onRequest: func(names []string) {
					if slices.Contains(names, "root_extra") {
						sawRootExtra.Store(true)
					}
				},
				stream: newStreamBuilder().AddContent("root-ok").AddStopWithUsage(1, 1).Build(),
			}),
			agent.WithSubAgents(alpha),
		)
		rt := durableRuntime(t, store, root, alpha)
		t.Cleanup(func() { require.NoError(t, rt.Close()) })

		sess := session.New(session.WithUserMessage("msg-1"), session.WithToolsApproved(true), session.WithAgentName("root"))
		sess.SetToolsetState("root", "deferred", `[{"name":"root_extra","source":"root-extra-src#0","direct":true,"rev":1}]`)
		sess.ExtraToolSets = []tools.ToolSet{extraDT}
		require.NoError(t, store.AddSession(ctx, sess))

		drain(rt.RunStream(ctx, sess))
		assert.True(t, sawRootExtra.Load(), "empty sibling agent must not clobber root's ExtraToolSets restoration")
	})

	t.Run("early-exiting ExtraToolSets holder still gets released when last no-extra holder exits", func(t *testing.T) {
		t.Parallel()
		store := durableStore(t)
		extraDT := deferred.New()
		extraDT.AddSource(&describedStaticToolSet{
			desc: "extra-rel-src",
			list: []tools.Tool{{Name: "extra_tool", Description: "extra_tool", Parameters: map[string]any{"type": "object"}}},
		}, true, nil)

		root := agent.New("root", "root",
			agent.WithModel(&captureToolsProvider{
				stream: newStreamBuilder().AddContent("ok").AddStopWithUsage(1, 1).Build(),
			}),
		)
		rt := durableRuntime(t, store, root)
		t.Cleanup(func() { require.NoError(t, rt.Close()) })

		sess := session.New(session.WithUserMessage("msg-1"), session.WithToolsApproved(true))
		sess.SetToolsetState("root", "deferred", `[{"name":"extra_tool","source":"extra-rel-src#0","direct":true,"rev":1}]`)

		withExtra := sess.Clone()
		withExtra.ExtraToolSets = []tools.ToolSet{extraDT}
		noExtra := sess.Clone()
		noExtra.ExtraToolSets = nil

		rt.acquireSessionToolsetScope(ctx, withExtra, []*agent.Agent{root}, false)
		rt.acquireSessionToolsetScope(ctx, noExtra, []*agent.Agent{root}, false)

		// Extra-carrying holder releases first while noExtra still keeps the scope alive.
		rt.releaseSessionToolsetScope(ctx, withExtra)
		snapBeforeLastRelease, err := extraDT.SnapshotState(tools.WithStateScope(ctx, sess.ID))
		require.NoError(t, err)
		assert.NotEmpty(t, snapBeforeLastRelease)

		// Last holder has ExtraToolSets == nil; releasing it must still clean up extraDT's scope.
		rt.releaseSessionToolsetScope(ctx, noExtra)
		snapAfterLastRelease, err := extraDT.SnapshotState(tools.WithStateScope(ctx, sess.ID))
		require.NoError(t, err)
		assert.Empty(t, snapAfterLastRelease, "ExtraToolSets state must be released when the final scope holder exits")
	})
}

type captureToolsQueueProvider struct {
	*queueProvider

	onRequest func([]string)
}

func (p *captureToolsQueueProvider) CreateChatCompletionStream(ctx context.Context, messages []chat.Message, toolList []tools.Tool) (chat.MessageStream, error) {
	if p.onRequest != nil {
		names := make([]string, 0, len(toolList))
		for _, tl := range toolList {
			names = append(names, tl.Name)
		}
		p.onRequest(names)
	}
	return p.queueProvider.CreateChatCompletionStream(ctx, messages, toolList)
}
