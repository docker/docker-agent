package animation_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/tui/animation"
	"github.com/docker/docker-agent/pkg/tui/animation/animationtest"
)

func TestHoverFadeLifecycle(t *testing.T) {
	t.Parallel()
	clock, ar := animationtest.NewClock(time.Unix(1, 0))
	h := animation.NewHoverFade[string](ar, 100*time.Millisecond, animation.Linear)

	// Hover two targets simultaneously under a single shared subscription.
	require.NotNil(t, h.Set("a", "b"))
	require.Equal(t, int32(1), ar.ActiveCount())

	clock.Advance(50*time.Millisecond - animation.TickRate)
	_, ok := ar.Accept(clock.Step(t).(animation.TickMsg))
	require.True(t, ok)
	require.True(t, h.Tick())
	require.Equal(t, int32(1), ar.ActiveCount())
	require.InDelta(t, 0.5, h.Fraction("a"), 0.01)
	require.InDelta(t, 0.5, h.Fraction("b"), 0.01)

	// Dropping "b" fades it back to 0 and prunes it once settled; subscription
	// stops automatically when all fades finish.
	require.Nil(t, h.Set("a"))
	require.Equal(t, int32(1), ar.ActiveCount())
	_ = ar.Continue()
	clock.Advance(100 * time.Millisecond)
	_, ok = ar.Accept(clock.Step(t).(animation.TickMsg))
	require.True(t, ok)
	require.True(t, h.Tick())
	require.Zero(t, ar.ActiveCount())
	require.InDelta(t, 1.0, h.Fraction("a"), 0.01)
	require.Zero(t, h.Fraction("b"))
	require.Equal(t, 1, h.Len())
	require.False(t, h.Tick())

	// Clear resets remaining settled state.
	require.True(t, h.Clear())
	require.Zero(t, h.Len())
	require.Zero(t, ar.ActiveCount())
}

func TestHoverFadeMultiKeySweepSingleSubscription(t *testing.T) {
	t.Parallel()
	clock, ar := animationtest.NewClock(time.Unix(1, 0))
	h := animation.NewHoverFade[string](ar, 100*time.Millisecond, animation.Linear)

	// Sweep a -> b -> c -> none without ever registering more than 1 subscription.
	require.NotNil(t, h.Set("a"))
	require.Equal(t, int32(1), ar.ActiveCount())

	clock.Advance(50*time.Millisecond - animation.TickRate)
	_, ok := ar.Accept(clock.Step(t).(animation.TickMsg))
	require.True(t, ok)
	require.True(t, h.Tick())
	require.InDelta(t, 0.5, h.Fraction("a"), 0.01)

	require.Nil(t, h.Set("b"))
	require.Equal(t, int32(1), ar.ActiveCount())
	_ = ar.Continue()
	clock.Advance(50*time.Millisecond - animation.TickRate)
	_, ok = ar.Accept(clock.Step(t).(animation.TickMsg))
	require.True(t, ok)
	require.True(t, h.Tick())
	// "a" started fading from 0.5 to 0 over 100ms, so after 50ms it is at 0.25.
	require.InDelta(t, 0.25, h.Fraction("a"), 0.01)
	require.InDelta(t, 0.5, h.Fraction("b"), 0.01)

	require.Nil(t, h.Set("c"))
	require.Equal(t, int32(1), ar.ActiveCount())
	_ = ar.Continue()
	clock.Advance(100 * time.Millisecond)
	_, ok = ar.Accept(clock.Step(t).(animation.TickMsg))
	require.True(t, ok)
	require.True(t, h.Tick())
	require.Zero(t, ar.ActiveCount())
	require.Zero(t, h.Fraction("a"))
	require.Zero(t, h.Fraction("b"))
	require.InDelta(t, 1.0, h.Fraction("c"), 0.01)
	require.Equal(t, 1, h.Len())

	// Sweeping off restarts the shared subscription and prunes "c" when done.
	require.NotNil(t, h.Set())
	require.Equal(t, int32(1), ar.ActiveCount())
	clock.Advance(100 * time.Millisecond)
	_, ok = ar.Accept(clock.Step(t).(animation.TickMsg))
	require.True(t, ok)
	require.True(t, h.Tick())
	require.Zero(t, ar.ActiveCount())
	require.Zero(t, h.Len())
}

func TestHoverFadeFramerateIndependent(t *testing.T) {
	t.Parallel()
	const elapsed = 60 * time.Millisecond

	clockFast, arFast := animationtest.NewClock(time.Unix(1, 0))
	fast := animation.NewHoverFade[string](arFast, 120*time.Millisecond, animation.EaseOutCubic)
	require.NotNil(t, fast.Set("pill"))
	for range 3 {
		clockFast.Advance(20*time.Millisecond - animation.TickRate)
		_, ok := arFast.Accept(clockFast.Step(t).(animation.TickMsg))
		require.True(t, ok)
		require.True(t, fast.Tick())
		_ = arFast.Continue()
	}

	clockSlow, arSlow := animationtest.NewClock(time.Unix(1, 0))
	slow := animation.NewHoverFade[string](arSlow, 120*time.Millisecond, animation.EaseOutCubic)
	require.NotNil(t, slow.Set("pill"))
	clockSlow.Advance(elapsed - animation.TickRate)
	_, ok := arSlow.Accept(clockSlow.Step(t).(animation.TickMsg))
	require.True(t, ok)
	require.True(t, slow.Tick())

	require.InDelta(t, fast.Fraction("pill"), slow.Fraction("pill"), 1e-9)
}

func TestHoverFadeNilRuntime(t *testing.T) {
	t.Parallel()
	h := animation.NewHoverFade[string](nil, 100*time.Millisecond, animation.Linear)
	require.Nil(t, h.Set("a"))
	require.Zero(t, h.Fraction("a"))
	require.Zero(t, h.Len())
	require.False(t, h.Tick())
	require.False(t, h.Clear())
}
