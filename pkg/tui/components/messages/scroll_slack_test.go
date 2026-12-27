package messages

import (
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/tui/animation"
)

func acceptTick(t *testing.T, ar *animation.Runtime, clock *slackScheduler, cmd tea.Cmd, elapsed time.Duration) animation.TickMsg {
	t.Helper()
	clock.extra = elapsed - animation.TickRate
	if cmd == nil {
		sub := ar.Subscribe()
		defer sub.Stop()
		cmd = sub.Start()
		if cmd == nil {
			cmd = ar.Continue()
		}
	}
	require.NotNil(t, cmd)
	tick, ok := ar.Accept(cmd().(animation.TickMsg))
	require.True(t, ok)
	return tick
}

func TestMaxBottomSlackBounds(t *testing.T) {
	t.Parallel()

	cases := []struct {
		height int
		want   int
	}{
		{height: -10, want: 1},
		{height: 0, want: 1},
		{height: 3, want: 1},
		{height: 12, want: 4},
		{height: 24, want: 5},
		{height: 100, want: 5},
	}
	for _, c := range cases {
		assert.Equal(t, c.want, maxBottomSlack(c.height), "viewportHeight=%d", c.height)
	}
}

func TestBottomSlackStateAdjust(t *testing.T) {
	t.Parallel()

	s := newBottomSlackState(animation.NewRuntime())
	s.remainder = 15 * time.Millisecond

	// Zero delta is a no-op and preserves remainder.
	s.adjust(0, 24)
	assert.Equal(t, 0, s.lines)
	assert.Equal(t, 15*time.Millisecond, s.remainder)

	// Transitioning from 0 clears remainder and caps at maxBottomSlack(24) == 5.
	s.adjust(10, 24)
	assert.Equal(t, 5, s.lines)
	assert.Zero(t, s.remainder)

	// Adjusting while already > 0 preserves remainder and clamps to [0, cap].
	s.remainder = 20 * time.Millisecond
	s.adjust(-2, 24)
	assert.Equal(t, 3, s.lines)
	assert.Equal(t, 20*time.Millisecond, s.remainder)

	s.adjust(-10, 24)
	assert.Equal(t, 0, s.lines)
}

func TestBottomSlackStateReconcileContentDelta(t *testing.T) {
	t.Parallel()

	s := newBottomSlackState(animation.NewRuntime())
	s.remainder = 25 * time.Millisecond

	// Shrinkage from 0 clears remainder and caps at maxBottomSlack(12) == 4.
	s.reconcileContentDelta(-10, 12, false)
	assert.Equal(t, 4, s.lines)
	assert.Zero(t, s.remainder)

	// Zero delta is a no-op.
	s.reconcileContentDelta(0, 12, false)
	assert.Equal(t, 4, s.lines)

	// Content growth absorbs slack down to 0.
	s.reconcileContentDelta(2, 12, false)
	assert.Equal(t, 2, s.lines)
	s.reconcileContentDelta(5, 12, false)
	assert.Equal(t, 0, s.lines)

	// User scrolled away clears both lines and remainder.
	s.lines = 3
	s.remainder = 10 * time.Millisecond
	s.reconcileContentDelta(-2, 12, true)
	assert.Equal(t, 0, s.lines)
	assert.Zero(t, s.remainder)
}

func TestBottomSlackStateDecayAndSubscription(t *testing.T) {
	t.Parallel()

	row := animation.TranscriptSlackRowDuration
	clock := &slackScheduler{now: time.Unix(1, 0)}
	ar := animation.NewRuntimeWithScheduler(clock)
	s := newBottomSlackState(ar)

	// Decay on zero slack is a no-op and does not mark the tick dirty.
	tick := acceptTick(t, ar, clock, nil, row)
	assert.False(t, s.decay(tick))
	assert.False(t, tick.Dirty())

	s.adjust(4, 24)
	require.Equal(t, 4, s.lines)
	cmd := s.syncAnimation()
	require.NotNil(t, cmd)
	assert.True(t, s.sub.IsActive())

	// stopIfEmpty leaves subscription active while lines > 0.
	s.stopIfEmpty()
	assert.True(t, s.sub.IsActive())

	// Sub-row elapsed time accumulates remainder without decaying or marking dirty.
	half := row / 2
	tick = acceptTick(t, ar, clock, cmd, half)
	assert.False(t, s.decay(tick))
	assert.False(t, tick.Dirty())
	assert.Equal(t, 4, s.lines)
	assert.Equal(t, half, s.remainder)

	// Remainder + elapsed crossing two rows decays 2 rows and marks tick dirty.
	tick = acceptTick(t, ar, clock, ar.Continue(), row+(row-half)+time.Millisecond)
	assert.True(t, s.decay(tick))
	assert.True(t, tick.Dirty())
	assert.Equal(t, 2, s.lines)
	assert.Equal(t, time.Millisecond, s.remainder)

	// Large elapsed clamps at 0; syncAnimation stops subscription and clears remainder.
	tick = acceptTick(t, ar, clock, ar.Continue(), 10*row)
	assert.True(t, s.decay(tick))
	assert.True(t, tick.Dirty())
	assert.Equal(t, 0, s.lines)

	assert.Nil(t, s.syncAnimation())
	assert.False(t, s.sub.IsActive())
	assert.Zero(t, s.remainder)

	// stopIfEmpty stops subscription when lines == 0.
	s.lines = 1
	_ = s.syncAnimation()
	require.True(t, s.sub.IsActive())
	s.lines = 0
	s.stopIfEmpty()
	assert.False(t, s.sub.IsActive())

	// stop stops subscription unconditionally even when lines > 0.
	s.lines = 2
	_ = s.syncAnimation()
	require.True(t, s.sub.IsActive())
	s.stop()
	assert.False(t, s.sub.IsActive())
}
