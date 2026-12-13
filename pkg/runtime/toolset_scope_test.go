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
