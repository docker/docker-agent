package protocol

import (
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/microsoft/agent-host-protocol/clients/go/ahp"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type stubChannel struct{}

func (stubChannel) Snapshot() ahptypes.SnapshotState { return ahptypes.SnapshotState{} }
func (stubChannel) Reduce(ahptypes.StateAction) ahp.ReduceOutcome {
	return ahp.ReduceOutcomeApplied
}

type stubReleaser struct {
	stubChannel

	released bool
}

func (r *stubReleaser) Release() { r.released = true }

type discardPeer struct{}

func (discardPeer) send([]byte) {}

func stubAction() ahptypes.StateAction {
	return ahptypes.StateAction{Value: &ahptypes.ChatIsReadChangedAction{Type: ahptypes.ActionTypeChatIsReadChanged, IsRead: true}}
}

func TestEffectQueueClearsSlotOnNext(t *testing.T) {
	q := &effectQueue{}
	q.push(queuedEffect{fn: func() {}, bytes: 100})
	q.push(queuedEffect{fn: func() {}, bytes: 200})

	backing := q.pending[:2]

	e1, ok := q.next()
	require.True(t, ok)
	assert.Equal(t, int64(100), e1.bytes)
	assert.Nil(t, backing[0].fn)
	assert.Zero(t, backing[0].bytes)

	e2, ok := q.next()
	require.True(t, ok)
	assert.Equal(t, int64(200), e2.bytes)
	assert.Nil(t, backing[1].fn)
	assert.Zero(t, backing[1].bytes)
	assert.Nil(t, q.pending)

	_, ok = q.next()
	assert.False(t, ok)
}

func TestHubEffectBudgetChannelRemoveAndRecreateWhileRunning(t *testing.T) {
	const uri = "ahp-chat:/c"
	h := newHub()
	h.Do(func(tx *Tx) {
		require.NoError(t, tx.Add(uri, stubChannel{}))
	})

	started := make(chan struct{})
	release := make(chan struct{})
	done := make(chan struct{})
	origin := ahptypes.ActionOrigin{ClientId: "c1", ClientSeq: 1}

	q1, err := h.dispatchClient(discardPeer{}, uri, stubAction(), origin, Rule{
		Effect: func() {
			close(started)
			<-release
		},
	}, 100)
	require.NoError(t, err)

	go func() {
		defer close(done)
		q1.drain()
	}()
	<-started

	e2Ran := false
	_, err = h.dispatchClient(discardPeer{}, uri, stubAction(), origin, Rule{
		Effect: func() { e2Ran = true },
	}, 200)
	require.NoError(t, err)

	cost1 := int64(effectEntryMinBytes + 100)
	cost2 := int64(effectEntryMinBytes + 200)
	h.Do(func(*Tx) {
		assert.Equal(t, cost1+cost2, h.effectUsed)
	})

	// Remove and recreate the channel while E1 is still blocked.
	h.Do(func(tx *Tx) {
		tx.Remove(uri)
		require.NoError(t, tx.Add(uri, stubChannel{}))
		assert.Equal(t, cost1, h.effectUsed, "pending E2 bytes released on removal")
	})

	// Recreated channel runs independently of old E1.
	e3Ran := false
	q3, err := h.dispatchClient(discardPeer{}, uri, stubAction(), origin, Rule{
		Effect: func() { e3Ran = true },
	}, 300)
	require.NoError(t, err)
	q3.drain()
	assert.True(t, e3Ran)
	h.Do(func(*Tx) {
		assert.Equal(t, cost1, h.effectUsed)
	})

	close(release)
	<-done
	assert.False(t, e2Ran, "discarded E2 must not run")
	h.Do(func(*Tx) {
		assert.Zero(t, h.effectUsed)
	})
}

func TestHubReleasableChannelDiscardsPendingEffects(t *testing.T) {
	origin := ahptypes.ActionOrigin{ClientId: "c1", ClientSeq: 1}

	t.Run("last subscriber leaves", func(t *testing.T) {
		const uri = "ahp-chat:/watched"
		h := newHub()
		ch := &stubReleaser{}
		p := discardPeer{}
		h.Do(func(tx *Tx) {
			require.NoError(t, tx.Add(uri, ch))
		})
		h.subscribe(p, []ahptypes.URI{uri}, func(int64, []ahptypes.Snapshot) {})

		_, err := h.dispatchClient(p, uri, stubAction(), origin, Rule{Effect: func() {}}, 128)
		require.NoError(t, err)
		h.Do(func(*Tx) { assert.Positive(t, h.effectUsed) })

		h.unsubscribe(p, uri)
		assert.True(t, ch.released)
		h.Do(func(*Tx) { assert.Zero(t, h.effectUsed) })
	})

	t.Run("release unwatched", func(t *testing.T) {
		const uri = "ahp-chat:/unwatched"
		h := newHub()
		ch := &stubReleaser{}
		h.Do(func(tx *Tx) {
			require.NoError(t, tx.Add(uri, ch))
		})

		_, err := h.dispatchClient(discardPeer{}, uri, stubAction(), origin, Rule{Effect: func() {}}, 128)
		require.NoError(t, err)
		h.Do(func(*Tx) { assert.Positive(t, h.effectUsed) })

		h.ReleaseUnwatched(uri)
		assert.True(t, ch.released)
		h.Do(func(*Tx) { assert.Zero(t, h.effectUsed) })
	})
}

type stubFollower struct {
	stubChannel

	onApplied func(tx *Tx, action ahptypes.StateAction)
}

func (f *stubFollower) Applied(tx *Tx, action ahptypes.StateAction) {
	if f.onApplied != nil {
		f.onApplied(tx, action)
	}
}

func TestHubEffectNotQueuedOnReplacementDuringApplied(t *testing.T) {
	const uri = "ahp-chat:/replaced"
	h := newHub()
	ch := &stubFollower{}
	h.Do(func(tx *Tx) {
		require.NoError(t, tx.Add(uri, ch))
	})

	started := make(chan struct{})
	release := make(chan struct{})
	done := make(chan struct{})
	origin := ahptypes.ActionOrigin{ClientId: "c1", ClientSeq: 1}

	q1, err := h.dispatchClient(discardPeer{}, uri, stubAction(), origin, Rule{
		Effect: func() {
			close(started)
			<-release
		},
	}, 100)
	require.NoError(t, err)

	go func() {
		defer close(done)
		q1.drain()
	}()
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
		<-done
	})
	<-started

	ch.onApplied = func(tx *Tx, _ ahptypes.StateAction) {
		tx.Remove(uri)
		require.NoError(t, tx.Add(uri, stubChannel{}))
	}

	e2Ran := false
	q2, err := h.dispatchClient(discardPeer{}, uri, stubAction(), origin, Rule{
		Effect: func() { e2Ran = true },
	}, 200)
	require.NoError(t, err)
	assert.Nil(t, q2, "effect for replaced channel must not queue on replacement")

	cost1 := int64(effectEntryMinBytes + 100)
	h.Do(func(*Tx) {
		assert.Equal(t, cost1, h.effectUsed)
		assert.Nil(t, h.effects[uri])
	})

	e3Ran := false
	q3, err := h.dispatchClient(discardPeer{}, uri, stubAction(), origin, Rule{
		Effect: func() { e3Ran = true },
	}, 300)
	require.NoError(t, err)
	require.NotNil(t, q3)
	q3.drain()
	assert.True(t, e3Ran)
	assert.False(t, e2Ran, "old-channel effect must not run on replacement queue")

	close(release)
	<-done
	assert.False(t, e2Ran)
	h.Do(func(*Tx) {
		assert.Zero(t, h.effectUsed)
	})
}

func TestHubEffectChargeOverflowGuard(t *testing.T) {
	h := newHub()
	h.mu.Lock()
	defer h.mu.Unlock()

	_, ok := h.effectChargeLocked(math.MaxInt64, 0)
	assert.False(t, ok)

	_, ok = h.effectChargeLocked(0, math.MaxInt64)
	assert.False(t, ok)

	_, ok = h.effectChargeLocked(math.MaxInt64/2, math.MaxInt64/2)
	assert.False(t, ok)

	cost, ok := h.effectChargeLocked(-10, -20)
	assert.True(t, ok)
	assert.Equal(t, int64(effectEntryMinBytes), cost)

	// Negative limits must not underflow into positive capacity when usage is non-zero.
	h.effectUsed = 100
	h.effectLimit = math.MinInt64
	_, ok = h.effectChargeLocked(10)
	assert.False(t, ok)
}

func TestHubSetEffectBudgetClampsNegative(t *testing.T) {
	h := newHub()
	h.SetEffectBudget(math.MinInt64)
	h.mu.Lock()
	defer h.mu.Unlock()
	assert.Zero(t, h.effectLimit)
	h.effectUsed = 100
	_, ok := h.effectChargeLocked(10)
	assert.False(t, ok)
}

func TestHubChannelChurnRetainsNoRemovedURIs(t *testing.T) {
	h := newHub()
	h.Do(func(tx *Tx) {
		h.retiredLimit = 64 << 10
		tx.Remove("ahp-chat:/never-existed")
		tx.Remove(ahptypes.RootResourceURI)
		assert.Empty(t, h.retired)
		assert.Zero(t, h.retiredBytes)
		assert.False(t, h.retiredOverflow)
	})

	longPrefix := "ahp-chat:/" + strings.Repeat("x", 512) + "/"

	// AddUnique channels (e.g. UUIDv4 resource watches) do not consume retired budget on removal.
	for i := range 20 {
		uri := fmt.Sprintf("%sunique-%d", longPrefix, i)
		r := &stubReleaser{}
		h.Do(func(tx *Tx) { require.NoError(t, tx.AddUnique(uri, r)) })
		h.ReleaseUnwatched(uri)
		assert.True(t, r.released)
	}
	h.Do(func(*Tx) {
		assert.Empty(t, h.retired)
		assert.Zero(t, h.retiredBytes)
		assert.False(t, h.retiredOverflow)
		assert.Empty(t, h.unique)
	})

	// Direct Tx.Remove churn: retiredBytes stays within retiredLimit and clears on overflow.
	for i := range 200 {
		uri := fmt.Sprintf("%sdirect-%d", longPrefix, i)
		h.Do(func(tx *Tx) {
			require.NoError(t, tx.Add(uri, stubChannel{}))
			tx.Remove(uri)
			assert.LessOrEqual(t, h.retiredBytes, h.retiredLimit)
		})
	}

	// Releaser removed via unsubscribe, drop, ReleaseUnwatched, and releaseAll.
	for i := range 20 {
		p := discardPeer{}

		uUnsub := fmt.Sprintf("%sunsub-%d", longPrefix, i)
		rUnsub := &stubReleaser{}
		h.Do(func(tx *Tx) { require.NoError(t, tx.Add(uUnsub, rUnsub)) })
		h.subscribe(p, []ahptypes.URI{uUnsub}, func(int64, []ahptypes.Snapshot) {})
		h.unsubscribe(p, uUnsub)
		assert.True(t, rUnsub.released)

		uDrop := fmt.Sprintf("%sdrop-%d", longPrefix, i)
		rDrop := &stubReleaser{}
		h.Do(func(tx *Tx) { require.NoError(t, tx.Add(uDrop, rDrop)) })
		h.subscribe(p, []ahptypes.URI{uDrop}, func(int64, []ahptypes.Snapshot) {})
		h.drop(p)
		assert.True(t, rDrop.released)

		uUnwatched := fmt.Sprintf("%sunwatched-%d", longPrefix, i)
		rUnwatched := &stubReleaser{}
		h.Do(func(tx *Tx) { require.NoError(t, tx.Add(uUnwatched, rUnwatched)) })
		h.ReleaseUnwatched(uUnwatched)
		assert.True(t, rUnwatched.released)
	}

	uAll := longPrefix + "release-all"
	rAll := &stubReleaser{}
	h.Do(func(tx *Tx) { require.NoError(t, tx.Add(uAll, rAll)) })
	h.releaseAll()
	assert.True(t, rAll.released)

	// Non-releasable channel unsubscribe clears its empty subs entry.
	uPlain := longPrefix + "plain"
	p := discardPeer{}
	h.Do(func(tx *Tx) { require.NoError(t, tx.Add(uPlain, stubChannel{})) })
	h.subscribe(p, []ahptypes.URI{uPlain}, func(int64, []ahptypes.Snapshot) {})
	h.unsubscribe(p, uPlain)
	h.Do(func(tx *Tx) {
		assert.Empty(t, h.subs)
		tx.Remove(uPlain)
	})

	h.Do(func(*Tx) {
		assert.True(t, h.retiredOverflow)
		assert.Empty(t, h.retired)
		assert.Zero(t, h.retiredBytes)
		assert.Len(t, h.channels, 1)
		assert.Contains(t, h.channels, ahptypes.RootResourceURI)
		assert.Len(t, h.channelGen, 1)
		assert.Contains(t, h.channelGen, ahptypes.RootResourceURI)
		assert.Empty(t, h.reborn)
		assert.Empty(t, h.unique)
		assert.Empty(t, h.subs)
		assert.Empty(t, h.effects)
	})
}

func TestHubReleasableChannelRecreationFallsBackToSnapshot(t *testing.T) {
	for name, remove := range map[string]func(h *Hub, uri ahptypes.URI, p peer){
		"last subscriber leaves": func(h *Hub, uri ahptypes.URI, p peer) {
			h.subscribe(p, []ahptypes.URI{uri}, func(int64, []ahptypes.Snapshot) {})
			h.unsubscribe(p, uri)
		},
		"release unwatched": func(h *Hub, uri ahptypes.URI, _ peer) {
			h.ReleaseUnwatched(uri)
		},
	} {
		t.Run(name, func(t *testing.T) {
			const uri = "ahp-chat:/releasable"
			h := newHub()
			r := &stubReleaser{}
			h.Do(func(tx *Tx) {
				require.NoError(t, tx.Add(uri, r))
			})
			var seq int64
			h.Do(func(*Tx) { seq = h.seq })

			remove(h, uri, discardPeer{})
			assert.True(t, r.released)

			h.Do(func(tx *Tx) {
				require.NoError(t, tx.Add(uri, stubChannel{}))
			})

			var (
				gotReplay    []json.RawMessage
				gotSnapshots []ahptypes.Snapshot
				gotMissing   []ahptypes.URI
			)
			h.resume(discardPeer{}, seq, []ahptypes.URI{uri}, func(replay []json.RawMessage, snapshots []ahptypes.Snapshot, missing []ahptypes.URI) {
				gotReplay = replay
				gotSnapshots = snapshots
				gotMissing = missing
			})
			assert.Nil(t, gotReplay)
			require.Len(t, gotSnapshots, 1)
			assert.Equal(t, uri, gotSnapshots[0].Resource)
			assert.Empty(t, gotMissing)

			h.Do(func(tx *Tx) {
				tx.Remove(uri)
				assert.Empty(t, h.reborn)
			})
		})
	}
}

func TestHubLostSubscribeAndReconnectReplyPreserveSnapshotFallback(t *testing.T) {
	for _, tc := range []struct {
		name      string
		lostReply func(h *Hub, p peer, uri ahptypes.URI, seq int64)
	}{
		{
			name: "lost subscribe reply",
			lostReply: func(h *Hub, p peer, uri ahptypes.URI, _ int64) {
				// Subscribe queues a snapshot that is dropped before reaching the client.
				h.subscribe(p, []ahptypes.URI{uri}, func(int64, []ahptypes.Snapshot) {})
				h.drop(p)
			},
		},
		{
			name: "lost reconnect reply",
			lostReply: func(h *Hub, p peer, uri ahptypes.URI, seq int64) {
				// First reconnect queues a snapshot that is dropped before reaching the client.
				var replay []json.RawMessage
				var snapshots []ahptypes.Snapshot
				h.resume(p, seq, []ahptypes.URI{uri}, func(r []json.RawMessage, s []ahptypes.Snapshot, _ []ahptypes.URI) {
					replay = r
					snapshots = s
				})
				assert.Nil(t, replay)
				require.Len(t, snapshots, 1)
				h.drop(p)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const uri = "ahp-chat:/recreated"
			p := discardPeer{}

			h := newHub()
			h.Do(func(tx *Tx) {
				require.NoError(t, tx.Add(uri, stubChannel{}))
			})
			var seq int64
			h.subscribe(p, []ahptypes.URI{uri}, func(s int64, _ []ahptypes.Snapshot) { seq = s })

			// Remove and recreate at the same serverSeq.
			h.Do(func(tx *Tx) {
				tx.Remove(uri)
				require.NoError(t, tx.Add(uri, stubChannel{}))
			})

			tc.lostReply(h, p, uri, seq)

			// Same-cursor retry must still fall back to snapshot, not empty replay.
			var retryReplay []json.RawMessage
			var retrySnapshots []ahptypes.Snapshot
			h.resume(p, seq, []ahptypes.URI{uri}, func(replay []json.RawMessage, snapshots []ahptypes.Snapshot, _ []ahptypes.URI) {
				retryReplay = replay
				retrySnapshots = snapshots
			})
			assert.Nil(t, retryReplay)
			require.Len(t, retrySnapshots, 1)
			assert.Equal(t, uri, retrySnapshots[0].Resource)
		})
	}
}
