package protocol

import (
	"math"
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
