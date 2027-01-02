package editor

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/tui/animation"
	"github.com/docker/docker-agent/pkg/tui/animation/animationtest"
)

func TestAttachmentBannerHoverTickRepaintsWithoutReflowAndMarksDirtyOnlyOnChange(t *testing.T) {
	t.Parallel()
	clock, ar := animationtest.NewClock(time.Unix(1, 0))
	b := newAttachmentBanner()
	b.hoverFade = animation.NewHoverFade[string](ar, animation.FastDuration, animation.EaseOutCubic)
	b.SetBounds(60, 6)
	b.SetItems([]bannerItem{
		{label: "notes.txt (1.2 KB)", placeholder: "{{att:1}}"},
		{label: "diagram.png (42 KB)", placeholder: "{{att:2}}"},
	})
	require.NotEmpty(t, b.regions)

	// Capture the regions slice header before hover ticks; repainting must
	// reuse cached layout geometry without rebuilding b.regions.
	regionsBefore := b.regions
	viewBefore := b.View()

	hoverX := bannerContentOffset + b.regions[0].start
	hoverY := b.regions[0].y
	require.NotNil(t, b.Hover(hoverX, hoverY))

	// First tick (~71ms) updates hover color and marks dirty without rebuilding regions.
	tick, ok := ar.Accept(clock.Step(t).(animation.TickMsg))
	require.True(t, ok)
	b.Tick(tick)
	require.True(t, tick.Dirty())
	require.NotEqual(t, viewBefore, b.View())
	require.Same(t, &regionsBefore[0], &b.regions[0], "hover tick must repaint cached layout without recomputing regions")
	_ = ar.Continue()

	// Advance into the EaseOutCubic tail (~140ms of 150ms).
	clock.Advance(68*time.Millisecond - animation.TickRate)
	tick, ok = ar.Accept(clock.Step(t).(animation.TickMsg))
	require.True(t, ok)
	b.Tick(tick)
	_ = ar.Continue()

	// A subsequent tail frame (~145ms) quantizes to the same rendered output,
	// so Tick must not waste a dirty mark.
	viewTail := b.View()
	clock.Advance(5*time.Millisecond - animation.TickRate)
	tick, ok = ar.Accept(clock.Step(t).(animation.TickMsg))
	require.True(t, ok)
	b.Tick(tick)
	require.Equal(t, viewTail, b.View())
	require.False(t, tick.Dirty(), "quantized tail frame with unchanged view must not mark dirty")
	require.Same(t, &regionsBefore[0], &b.regions[0])
}

func TestAttachmentBannerNarrowWidthTruncatesToZeroBudget(t *testing.T) {
	t.Parallel()
	b := newAttachmentBanner()
	// Width 2 with AppPadding=1 leaves innerWidth=0 (leftBudget=0).
	b.SetBounds(2, 6)
	b.SetItems([]bannerItem{
		{label: "notes.txt (1.2 KB)", placeholder: "{{att:1}}"},
	})
	require.Empty(t, b.regions)
	require.NotContains(t, b.View(), "notes.txt")
}
