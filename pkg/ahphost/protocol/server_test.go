package protocol_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/microsoft/agent-host-protocol/clients/go/ahp"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/ahphost/internal/ahptest"
	"github.com/docker/docker-agent/pkg/ahphost/protocol"
)

const (
	leader   = "ahp-chat:/leader"
	follower = "ahp-chat:/follower"
	watched  = "ahp-chat:/watched"
)

// note is a channel of chat state.
type note struct{ state *ahptypes.ChatState }

func newNote(uri string) *note {
	return &note{state: &ahptypes.ChatState{Resource: uri, Title: uri, Turns: []ahptypes.Turn{}}}
}

func (n *note) Snapshot() ahptypes.SnapshotState { return ahptypes.SnapshotState{Chat: n.state} }

func (n *note) Reduce(action ahptypes.StateAction) ahp.ReduceOutcome {
	return ahp.ApplyActionToChat(n.state, action)
}

// leadingNote has the follower's read state follow its own.
type leadingNote struct{ *note }

func (n leadingNote) Applied(tx *protocol.Tx, action ahptypes.StateAction) {
	if a, ok := action.Value.(*ahptypes.ChatIsReadChangedAction); ok {
		tx.Dispatch(follower, readAction(a.IsRead))
	}
}

// releasableNote lives while it has subscribers.
type releasableNote struct {
	*note

	released *atomic.Bool
}

func (n releasableNote) Release() { n.released.Store(true) }

// countingNote counts its snapshots.
type countingNote struct {
	*note

	snapshots atomic.Int32
}

func (n *countingNote) Snapshot() ahptypes.SnapshotState {
	n.snapshots.Add(1)
	return n.note.Snapshot()
}

func readAction(read bool) ahptypes.StateAction {
	return ahptypes.StateAction{Value: &ahptypes.ChatIsReadChangedAction{Type: ahptypes.ActionTypeChatIsReadChanged, IsRead: read}}
}

// notes is a feature serving three notes: only ClientID marks them read.
type notes struct {
	marked   atomic.Int32
	released atomic.Bool
	// waiting is closed once a "wait" query runs; it answers once proceed
	// is, which release does.
	waiting, proceed chan struct{}
	release          func()
}

func (f *notes) Register(s *protocol.Server) {
	s.Hub().Do(func(tx *protocol.Tx) {
		_ = tx.Add(leader, leadingNote{newNote(leader)})
		_ = tx.Add(follower, newNote(follower))
		_ = tx.Add(watched, releasableNote{newNote(watched), &f.released})
	})
	protocol.Handle(s, "whoami", func(ctx context.Context, _ ahptypes.ListSessionsParams) (string, error) {
		return protocol.Caller(ctx), nil
	})
	protocol.HandleQuery(s, "marked", func(context.Context, ahptypes.ListSessionsParams) (int32, error) {
		return f.marked.Load(), nil
	})
	protocol.HandleQuery(s, "wait", func(context.Context, ahptypes.ListSessionsParams) (string, error) {
		close(f.waiting)
		<-f.proceed
		return "done", nil
	})
	protocol.OnAction(s, func(ctx context.Context, _ ahptypes.URI, _ *ahptypes.ChatIsReadChangedAction) protocol.Rule {
		caller := protocol.Caller(ctx)
		return protocol.Rule{
			Validate: func(ch protocol.Channel) error {
				if _, ok := ch.(protocol.Releaser); ok {
					return errors.New("watched notes are read-only")
				}
				if caller != ahptest.ClientID {
					return errors.New("only " + ahptest.ClientID + " marks notes")
				}
				return nil
			},
			Effect: func() { f.marked.Add(1) },
		}
	})
	s.OnInitialize(func(r *ahptypes.InitializeResult) { r.DefaultDirectory = new("file:///notes") })
}

func serveNotes(t *testing.T) (*ahptest.Host, *notes) {
	t.Helper()
	f := &notes{waiting: make(chan struct{}), proceed: make(chan struct{})}
	f.release = sync.OnceFunc(func() { close(f.proceed) })
	t.Cleanup(f.release)
	return ahptest.Serve(t, f.Register), f
}

// next returns the next action envelope of sub.
func next(t *testing.T, sub *ahp.Subscription) ahptypes.ActionEnvelope {
	t.Helper()
	for {
		select {
		case ev := <-sub.Events():
			if a, ok := ev.(ahp.SubscriptionEventAction); ok {
				return a.Envelope
			}
		case <-time.After(ahptest.WaitTimeout):
			t.Fatal("no action")
		}
	}
}

func TestInitializeSnapshotsAndAddsWhatFeaturesFill(t *testing.T) {
	h, _ := serveNotes(t)
	_, result := h.Connect(t, ahptypes.RootResourceURI, leader)

	assert.Equal(t, "1.0.0", result.ProtocolVersion)
	assert.Equal(t, "test", result.ServerInfo.Name)
	assert.Equal(t, "file:///notes", *result.DefaultDirectory)
	require.Len(t, result.Snapshots, 2)
	assert.NotNil(t, result.Snapshots[0].State.Root)
	assert.Equal(t, leader, result.Snapshots[1].State.Chat.Resource)
}

// Over a raw connection: the SDK may drop a response that arrives along
// with the connection's close.
func TestInitializeRejectsUnsupportedVersion(t *testing.T) {
	h, _ := serveNotes(t)
	ws, resp, err := websocket.DefaultDialer.DialContext(t.Context(), h.URL, nil)
	require.NoError(t, err)
	_ = resp.Body.Close()
	defer ws.Close()

	require.NoError(t, ws.WriteJSON(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": ahptypes.InitializeParams{
		Channel: ahptypes.RootResourceURI, ProtocolVersions: []string{"7.0.0"}, ClientId: ahptest.ClientID,
	}}))
	require.NoError(t, ws.SetReadDeadline(time.Now().Add(ahptest.WaitTimeout)))
	var reply struct {
		Error *ahptypes.JsonRpcError `json:"error"`
	}
	require.NoError(t, ws.ReadJSON(&reply))
	require.NotNil(t, reply.Error)
	assert.Equal(t, ahptypes.ErrorCodeUnsupportedProtocolVersion, reply.Error.Code)
	assert.Contains(t, string(reply.Error.Data), "1.0.0")

	_, _, err = ws.ReadMessage()
	assert.Error(t, err, "the host closes the connection")
}

func TestCommandsRequireInitialize(t *testing.T) {
	h, _ := serveNotes(t)
	client := h.Dial(t)

	require.NoError(t, client.Ping(t.Context()))
	err := client.Request(t.Context(), "whoami", ahptypes.ListSessionsParams{Channel: ahptypes.RootResourceURI}, nil)
	assert.Equal(t, ahptypes.ErrorCodeInvalidRequest, ahptest.RPCCode(t, err))
}

func TestCommandsKnowTheirCaller(t *testing.T) {
	h, _ := serveNotes(t)
	client, _ := h.Connect(t)

	var caller string
	require.NoError(t, client.Request(t.Context(), "whoami", ahptypes.ListSessionsParams{Channel: ahptypes.RootResourceURI}, &caller))
	assert.Equal(t, ahptest.ClientID, caller)

	err := client.Request(t.Context(), "nothing", ahptypes.ListSessionsParams{Channel: ahptypes.RootResourceURI}, nil)
	assert.Equal(t, ahptypes.ErrorCodeMethodNotFound, ahptest.RPCCode(t, err))
}

func TestActionRulesValidateThenApply(t *testing.T) {
	h, f := serveNotes(t)
	client, _ := h.Connect(t)
	_, sub, err := client.Subscribe(t.Context(), follower)
	require.NoError(t, err)

	assert.True(t, ahptest.Accepted(t, client, sub, follower, readAction(true).Value))
	assert.Eventually(t, func() bool { return f.marked.Load() == 1 }, ahptest.WaitTimeout, ahptest.Tick, "the effect runs once applied")

	ahptest.Dispatch(t, client, follower, &ahptypes.ChatDraftChangedAction{Type: ahptypes.ActionTypeChatDraftChanged})
	env := next(t, sub)
	require.NotNil(t, env.RejectionReason)
	assert.Equal(t, "chat/draftChanged is not supported by this host", *env.RejectionReason)

	other := h.Dial(t)
	_, err = other.Initialize(t.Context(), "someone-else", []string{"1.0.0"}, []string{follower})
	require.NoError(t, err)
	assert.False(t, ahptest.Accepted(t, other, other.AttachSubscription(follower), follower, readAction(false).Value))

	assert.Equal(t, int32(1), f.marked.Load(), "rejected actions have no effect")
}

func TestFollowersDispatchAfterTheCause(t *testing.T) {
	h, _ := serveNotes(t)
	client, _ := h.Connect(t)
	_, leaderSub, err := client.Subscribe(t.Context(), leader)
	require.NoError(t, err)
	_, followerSub, err := client.Subscribe(t.Context(), follower)
	require.NoError(t, err)

	ahptest.Dispatch(t, client, leader, readAction(true).Value)

	cause, effect := next(t, leaderSub), next(t, followerSub)
	assert.NotNil(t, cause.Origin)
	assert.Nil(t, effect.Origin, "the follower's action is the server's")
	assert.Equal(t, cause.ServerSeq+1, effect.ServerSeq)
}

func TestReleasableChannelGoesWithItsLastSubscriber(t *testing.T) {
	h, f := serveNotes(t)
	first, _ := h.Connect(t, watched)
	second, _ := h.Connect(t, watched)

	require.NoError(t, first.Unsubscribe(t.Context(), watched))
	// Handled in order: once answered, the unsubscribe was too.
	require.NoError(t, first.Ping(t.Context()))
	assert.False(t, f.released.Load(), "a subscriber remains")

	require.NoError(t, second.Unsubscribe(t.Context(), watched))
	assert.Eventually(t, f.released.Load, ahptest.WaitTimeout, ahptest.Tick)
	err := first.Request(t.Context(), "subscribe", ahptypes.SubscribeParams{Channel: watched}, nil)
	assert.Equal(t, ahptypes.ErrorCodeNotFound, ahptest.RPCCode(t, err))
}

func TestReconnectReplaysMissedActions(t *testing.T) {
	h, _ := serveNotes(t)
	client, init := h.Connect(t, leader, follower)
	sub := client.AttachSubscription(leader)
	for _, read := range []bool{true, false, true} {
		require.True(t, ahptest.Accepted(t, client, sub, leader, readAction(read).Value))
	}

	result, err := h.Dial(t).Reconnect(t.Context(), ahptest.ClientID, init.ServerSeq, []string{follower, "ahp-chat:/gone"})
	require.NoError(t, err)
	replay, ok := result.Value.(*ahptypes.ReconnectReplayResult)
	require.True(t, ok, "got %T", result.Value)
	assert.Equal(t, []string{"ahp-chat:/gone"}, replay.Missing)
	require.Len(t, replay.Actions, 3, "only the follower's actions")
	for _, env := range replay.Actions {
		assert.Equal(t, follower, env.Channel)
	}
}

func TestReconnectFallsBackToSnapshots(t *testing.T) {
	h, _ := serveNotes(t)

	// The client saw a sequence the host never handed out.
	result, err := h.Dial(t).Reconnect(t.Context(), ahptest.ClientID, 1<<40, []string{leader})
	require.NoError(t, err)
	snapshots, ok := result.Value.(*ahptypes.ReconnectSnapshotResult)
	require.True(t, ok, "got %T", result.Value)
	require.Len(t, snapshots.Snapshots, 1)
	assert.Equal(t, leader, snapshots.Snapshots[0].Resource)
}

func serveCounted(t *testing.T) (*ahptest.Host, *countingNote) {
	t.Helper()
	counted := &countingNote{note: newNote(leader)}
	h := ahptest.Serve(t, func(s *protocol.Server) {
		s.Hub().Do(func(tx *protocol.Tx) { _ = tx.Add(leader, counted) })
	})
	return h, counted
}

func TestReconnectReplaySkipsSnapshots(t *testing.T) {
	for name, missed := range map[string][]bool{
		"nothing missed": {},
		"actions missed": {true, false, true},
	} {
		t.Run(name, func(t *testing.T) {
			h, counted := serveCounted(t)
			_, init := h.Connect(t, leader)
			require.Equal(t, int32(1), counted.snapshots.Load(), "initialize snapshots")
			for _, read := range missed {
				h.Server.Hub().Dispatch(leader, readAction(read))
			}

			client := h.Dial(t)
			sub := client.AttachSubscription(leader)
			result, err := client.Reconnect(t.Context(), ahptest.ClientID, init.ServerSeq, []string{leader, "ahp-chat:/gone"})
			require.NoError(t, err)
			replay, ok := result.Value.(*ahptypes.ReconnectReplayResult)
			require.True(t, ok, "got %T", result.Value)
			assert.Len(t, replay.Actions, len(missed))
			assert.Equal(t, []string{"ahp-chat:/gone"}, replay.Missing)
			assert.Equal(t, int32(1), counted.snapshots.Load(), "replay does not snapshot")

			h.Server.Hub().Dispatch(leader, readAction(true))
			assert.Equal(t, init.ServerSeq+int64(len(missed))+1, next(t, sub).ServerSeq, "the peer is subscribed")
		})
	}
}

func TestReconnectFallbackSnapshotsCurrentState(t *testing.T) {
	const replayCapacity = 4096
	markRead := func(h *ahptest.Host, times int) {
		h.Server.Hub().Do(func(tx *protocol.Tx) {
			for i := range times {
				tx.Dispatch(leader, readAction((times-i)%2 == 1))
			}
		})
	}
	for name, tc := range map[string]struct {
		actions  int
		recreate bool
		lastSeen int64
	}{
		"unknown sequence":  {actions: 1, lastSeen: 1 << 40},
		"log gap":           {actions: replayCapacity + 1, lastSeen: 0},
		"recreated channel": {actions: 1, recreate: true, lastSeen: 1},
	} {
		t.Run(name, func(t *testing.T) {
			h, counted := serveCounted(t)
			markRead(h, tc.actions)
			if tc.recreate {
				counted = &countingNote{note: newNote(leader)}
				counted.state.Title = "recreated"
				counted.state.Status = ahptypes.SessionStatusIsRead
				h.Server.Hub().Do(func(tx *protocol.Tx) {
					tx.Remove(leader)
					assert.NoError(t, tx.Add(leader, counted))
				})
			}

			result, err := h.Dial(t).Reconnect(t.Context(), ahptest.ClientID, tc.lastSeen, []string{leader})
			require.NoError(t, err)
			fallback, ok := result.Value.(*ahptypes.ReconnectSnapshotResult)
			require.True(t, ok, "got %T", result.Value)
			require.Len(t, fallback.Snapshots, 1)
			snapshot := fallback.Snapshots[0]
			assert.Equal(t, leader, snapshot.Resource)
			assert.Equal(t, int64(tc.actions), snapshot.FromSeq)
			require.NotNil(t, snapshot.State.Chat)
			assert.Equal(t, counted.state.Title, snapshot.State.Chat.Title)
			assert.NotZero(t, snapshot.State.Chat.Status&ahptypes.SessionStatusIsRead, "the last action is in")
			assert.Equal(t, int32(1), counted.snapshots.Load())
		})
	}
}

func TestQueriesDoNotHoldUpWhatFollows(t *testing.T) {
	h, f := serveNotes(t)
	client, _ := h.Connect(t)
	sub := client.AttachSubscription(follower)
	_, _, err := client.Subscribe(t.Context(), follower)
	require.NoError(t, err)
	root := ahptypes.ListSessionsParams{Channel: ahptypes.RootResourceURI}

	answered := make(chan string, 1)
	go func() {
		var result string
		_ = client.Request(context.WithoutCancel(t.Context()), "wait", root, &result)
		answered <- result
	}()
	<-f.waiting

	assert.True(t, ahptest.Accepted(t, client, sub, follower, readAction(true).Value), "an action runs while a query waits")
	var marked int32
	require.NoError(t, client.Request(t.Context(), "marked", root, &marked))
	assert.Equal(t, int32(1), marked, "a query sees the changes requested before it")
	var caller string
	require.NoError(t, client.Request(t.Context(), "whoami", root, &caller), "so does a command")

	f.release()
	assert.Equal(t, "done", <-answered)
}

func TestEffectQueueBudgetEnforcedAcrossChannels(t *testing.T) {
	const (
		chanA = "ahp-chat:/a"
		chanB = "ahp-chat:/b"
	)
	noteA, noteB := newNote(chanA), newNote(chanB)
	started := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }

	var validateCalls atomic.Int32
	ran := make(chan string, 10)

	h := ahptest.Serve(t, func(s *protocol.Server) {
		s.Hub().SetEffectBudget(2500)
		s.Hub().Do(func(tx *protocol.Tx) {
			_ = tx.Add(chanA, noteA)
			_ = tx.Add(chanB, noteB)
		})
		protocol.OnAction(s, func(_ context.Context, channel ahptypes.URI, a *ahptypes.ChatDraftChangedAction) protocol.Rule {
			return protocol.Rule{
				Validate: func(protocol.Channel) error {
					validateCalls.Add(1)
					return nil
				},
				Effect: func() {
					text := ""
					if a.Draft != nil {
						text = a.Draft.Text
					}
					if text == "block" {
						close(started)
						<-release
					}
					ran <- channel + ":" + text
				},
			}
		})
	})

	c1, _ := h.Connect(t)
	c2, _ := h.Connect(t)
	c3, _ := h.Connect(t, chanA, chanB)
	t.Cleanup(unblock)
	subA := c3.AttachSubscription(chanA)
	subB := c3.AttachSubscription(chanB)

	draftAction := func(text string) *ahptypes.ChatDraftChangedAction {
		return &ahptypes.ChatDraftChangedAction{
			Type:  ahptypes.ActionTypeChatDraftChanged,
			Draft: &ahptypes.Message{Text: text, Origin: ahptypes.MessageOrigin{Kind: ahptypes.MessageKindUser}},
		}
	}
	waitRan := func() string {
		t.Helper()
		select {
		case got := <-ran:
			return got
		case <-time.After(ahptest.WaitTimeout):
			t.Fatal("timed out waiting for effect")
			return ""
		}
	}

	// 1. Block channel A's effect queue with action 1.
	ahptest.Dispatch(t, c1, chanA, draftAction("block"))
	env := next(t, subA)
	require.Nil(t, env.RejectionReason)
	select {
	case <-started:
	case <-time.After(ahptest.WaitTimeout):
		t.Fatal("blocked effect did not start")
	}

	// 2. Queue action 2 behind action 1 on channel A.
	ahptest.Dispatch(t, c2, chanA, draftAction("second"))
	env = next(t, subA)
	require.Nil(t, env.RejectionReason)

	// 3. Channel B stays independent while channel A is blocked.
	ahptest.Dispatch(t, c3, chanB, draftAction("b-small"))
	env = next(t, subB)
	require.Nil(t, env.RejectionReason)
	assert.Equal(t, chanB+":b-small", waitRan())
	require.NoError(t, c3.Ping(t.Context()))

	// 4. Overflowing actions on channel B and channel A are rejected without
	// invoking Validate or mutating channel state.
	validatedBefore := validateCalls.Load()
	largeDraft := strings.Repeat("x", 1500)

	ahptest.Dispatch(t, c3, chanB, draftAction(largeDraft))
	env = next(t, subB)
	require.NotNil(t, env.RejectionReason)
	assert.Contains(t, *env.RejectionReason, "effect queue byte budget")

	ahptest.Dispatch(t, c3, chanA, draftAction(largeDraft))
	env = next(t, subA)
	require.NotNil(t, env.RejectionReason)
	assert.Contains(t, *env.RejectionReason, "effect queue byte budget")

	assert.Equal(t, validatedBefore, validateCalls.Load(), "rejected actions skip Validate")
	h.Server.Hub().Do(func(*protocol.Tx) {
		require.NotNil(t, noteA.state.Draft)
		assert.Equal(t, "second", noteA.state.Draft.Text)
		require.NotNil(t, noteB.state.Draft)
		assert.Equal(t, "b-small", noteB.state.Draft.Text)
	})

	// 5. Unblock channel A; its accepted effects run in acceptance order.
	unblock()
	assert.Equal(t, chanA+":block", waitRan())
	assert.Equal(t, chanA+":second", waitRan())
	require.NoError(t, c1.Ping(t.Context()))
	require.NoError(t, c2.Ping(t.Context()))

	// 6. Capacity is reusable after completion.
	ahptest.Dispatch(t, c3, chanB, draftAction(largeDraft))
	env = next(t, subB)
	require.Nil(t, env.RejectionReason)
	assert.Equal(t, chanB+":"+largeDraft, waitRan())
}

func TestReconnectAfterChannelChurn(t *testing.T) {
	const target = "ahp-chat:/target"
	unaffected := &countingNote{note: newNote(leader)}
	original := newNote(target)
	original.state.Title = "original"

	h := ahptest.Serve(t, func(s *protocol.Server) {
		s.Hub().Do(func(tx *protocol.Tx) {
			_ = tx.Add(leader, unaffected)
			_ = tx.Add(target, original)
		})
	})

	// Client observes both channels via initial snapshot only (no actions dispatched).
	origClient, init := h.Connect(t, leader, target)
	origLeaderSub := origClient.AttachSubscription(leader)
	require.Equal(t, int32(1), unaffected.snapshots.Load())

	// Remove target, churn many unrelated channels with long URIs, then recreate target at the same serverSeq.
	recreated := &countingNote{note: newNote(target)}
	recreated.state.Title = "recreated"
	longPrefix := "ahp-chat:/" + strings.Repeat("c", 6<<10) + "/"
	h.Server.Hub().Do(func(tx *protocol.Tx) {
		tx.Remove(target)
		for i := range 200 {
			uri := fmt.Sprintf("%s%d", longPrefix, i)
			require.NoError(t, tx.Add(uri, newNote(uri)))
			tx.Remove(uri)
		}
		require.NoError(t, tx.Add(target, recreated))
	})

	// Reconnecting for the recreated target at init.ServerSeq must fall back to snapshot with new state.
	firstReconnect := h.Dial(t)
	res, err := firstReconnect.Reconnect(t.Context(), ahptest.ClientID, init.ServerSeq, []string{target})
	require.NoError(t, err)
	snap, ok := res.Value.(*ahptypes.ReconnectSnapshotResult)
	require.True(t, ok, "got %T", res.Value)
	require.Len(t, snap.Snapshots, 1)
	assert.Equal(t, target, snap.Snapshots[0].Resource)
	assert.Equal(t, init.ServerSeq, snap.Snapshots[0].FromSeq)
	require.NotNil(t, snap.Snapshots[0].State.Chat)
	assert.Equal(t, "recreated", snap.Snapshots[0].State.Chat.Title)
	assert.Equal(t, int32(1), recreated.snapshots.Load())

	// If that reconnect connection drops and the client retries with the same ID and cursor,
	// it must still receive a snapshot rather than empty replay.
	require.NoError(t, firstReconnect.Shutdown(t.Context()))
	res, err = h.Dial(t).Reconnect(t.Context(), ahptest.ClientID, init.ServerSeq, []string{target})
	require.NoError(t, err)
	snap, ok = res.Value.(*ahptypes.ReconnectSnapshotResult)
	require.True(t, ok, "got %T", res.Value)
	require.Len(t, snap.Snapshots, 1)
	assert.Equal(t, target, snap.Snapshots[0].Resource)
	require.NotNil(t, snap.Snapshots[0].State.Chat)
	assert.Equal(t, "recreated", snap.Snapshots[0].State.Chat.Title)
	assert.Equal(t, int32(2), recreated.snapshots.Load())

	// Unaffected existing channel still gets empty replay without snapshots, and missing is reported.
	res, err = h.Dial(t).Reconnect(t.Context(), ahptest.ClientID, init.ServerSeq, []string{leader, "ahp-chat:/gone"})
	require.NoError(t, err)
	replay, ok := res.Value.(*ahptypes.ReconnectReplayResult)
	require.True(t, ok, "got %T", res.Value)
	assert.Empty(t, replay.Actions)
	assert.Equal(t, []string{"ahp-chat:/gone"}, replay.Missing)
	assert.Equal(t, int32(1), unaffected.snapshots.Load(), "empty replay must not snapshot")

	// Advance the original client's global cursor via an action on the unaffected channel.
	// Reconnecting for the recreated target with that higher lastSeen must still fall back to snapshot.
	h.Server.Hub().Dispatch(leader, readAction(true))
	advancedSeq := next(t, origLeaderSub).ServerSeq
	require.Greater(t, advancedSeq, init.ServerSeq)

	res, err = h.Dial(t).Reconnect(t.Context(), ahptest.ClientID, advancedSeq, []string{target})
	require.NoError(t, err)
	snap, ok = res.Value.(*ahptypes.ReconnectSnapshotResult)
	require.True(t, ok, "got %T", res.Value)
	require.Len(t, snap.Snapshots, 1)
	assert.Equal(t, target, snap.Snapshots[0].Resource)
	assert.Equal(t, advancedSeq, snap.Snapshots[0].FromSeq)
	require.NotNil(t, snap.Snapshots[0].State.Chat)
	assert.Equal(t, "recreated", snap.Snapshots[0].State.Chat.Title)
	assert.Equal(t, int32(3), recreated.snapshots.Load())

	// Ordinary replay after churn delivers missed actions on the unaffected channel without building snapshots.
	res, err = h.Dial(t).Reconnect(t.Context(), ahptest.ClientID, init.ServerSeq, []string{leader})
	require.NoError(t, err)
	replay, ok = res.Value.(*ahptypes.ReconnectReplayResult)
	require.True(t, ok, "got %T", res.Value)
	require.Len(t, replay.Actions, 1)
	assert.Equal(t, leader, replay.Actions[0].Channel)
	assert.Equal(t, int32(1), unaffected.snapshots.Load(), "ordinary replay must not snapshot")
}

func TestReconnectUniqueChannelFullBacklogAfterChurnOverflow(t *testing.T) {
	const (
		uniqueURI = "ahp-chat:/unique-after-overflow"
		backlog   = 4096
	)
	h := ahptest.Serve(t, func(*protocol.Server) {})

	// Overflow retired URI tracking before registering the unique channel.
	longPrefix := "ahp-chat:/" + strings.Repeat("z", 6<<10) + "/"
	h.Server.Hub().Do(func(tx *protocol.Tx) {
		for i := range 200 {
			uri := fmt.Sprintf("%s%d", longPrefix, i)
			require.NoError(t, tx.Add(uri, newNote(uri)))
			tx.Remove(uri)
		}
		require.NoError(t, tx.AddUnique(uniqueURI, newNote(uniqueURI)))
	})

	_, init := h.Connect(t, uniqueURI)

	// Fill the entire replay log (4096 actions) while disconnected.
	for i := range backlog {
		h.Server.Hub().Dispatch(uniqueURI, readAction(i%2 == 0))
	}

	// Reconnect must deliver the entire replayable backlog in the replay response
	// without overflowing the outbound frame queue or disconnecting the client.
	reconnected := h.Dial(t)
	sub := reconnected.AttachSubscription(uniqueURI)
	res, err := reconnected.Reconnect(t.Context(), ahptest.ClientID, init.ServerSeq, []string{uniqueURI})
	require.NoError(t, err)

	replay, ok := res.Value.(*ahptypes.ReconnectReplayResult)
	require.True(t, ok, "got %T", res.Value)
	require.Len(t, replay.Actions, backlog)
	assert.Equal(t, init.ServerSeq+1, replay.Actions[0].ServerSeq)
	assert.Equal(t, init.ServerSeq+backlog, replay.Actions[backlog-1].ServerSeq)

	// Connection remains healthy and receives subsequent live actions.
	h.Server.Hub().Dispatch(uniqueURI, readAction(true))
	live := next(t, sub)
	assert.Equal(t, init.ServerSeq+backlog+1, live.ServerSeq)
}
