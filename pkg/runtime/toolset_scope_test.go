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
		_, err := run.store.(session.RunStore).ResumeRun(ctx, run.sess.ID)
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
				rt.hooksRegistry = reg
				rt.buildHooksExecutors()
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
					_, err := run.store.(session.RunStore).ResumeRun(ctx, run.sess.ID)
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
				rt.hooksRegistry = reg
				rt.buildHooksExecutors()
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

	// Save root_extra while staleForRun still has empty Attributes, then start RunStream with staleForRun.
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
}
