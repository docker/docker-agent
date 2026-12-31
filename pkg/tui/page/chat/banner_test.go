package chat

import (
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/tui/animation"
	"github.com/docker/docker-agent/pkg/tui/banner"
	"github.com/docker/docker-agent/pkg/tui/styles"
)

func testBannerLayout() sidebarLayout {
	return sidebarLayout{
		mode:       sidebarVertical,
		chatWidth:  banner.Width + 20,
		chatHeight: banner.Height + 10,
	}
}

func newTestStartupBanner() (startupBanner, *animation.Runtime) {
	ar := animation.NewRuntimeWithScheduler(&bannerScheduler{now: time.Unix(1, 0)})
	return newStartupBanner(ar), ar
}

func TestStartupBanner_StartGuardsBeforeLayout(t *testing.T) {
	t.Parallel()

	t.Run("dismissed skips layout", func(t *testing.T) {
		b, _ := newTestStartupBanner()
		b.dismiss()
		layoutCalls := 0
		cmd := b.start(func() sidebarLayout {
			layoutCalls++
			return testBannerLayout()
		}, func() bool { return true })
		assert.Nil(t, cmd)
		assert.Zero(t, layoutCalls)
	})

	t.Run("hidden skips layout", func(t *testing.T) {
		b, _ := newTestStartupBanner()
		b.setShow(false)
		layoutCalls := 0
		cmd := b.start(func() sidebarLayout {
			layoutCalls++
			return testBannerLayout()
		}, func() bool { return true })
		assert.Nil(t, cmd)
		assert.Zero(t, layoutCalls)
	})

	t.Run("visible starts transition", func(t *testing.T) {
		b, ar := newTestStartupBanner()
		layoutCalls := 0
		cmd := b.start(func() sidebarLayout {
			layoutCalls++
			return testBannerLayout()
		}, func() bool { return true })
		require.NotNil(t, cmd)
		assert.Equal(t, 1, layoutCalls)
		assert.True(t, b.transition.Running())
		assert.EqualValues(t, 1, ar.ActiveCount())
	})
}

func TestStartupBanner_CancelIfHiddenGuardsBeforeLayout(t *testing.T) {
	t.Parallel()

	t.Run("idle skips layout", func(t *testing.T) {
		b, _ := newTestStartupBanner()
		layoutCalls := 0
		b.cancelIfHidden(func() sidebarLayout {
			layoutCalls++
			return testBannerLayout()
		}, func() bool { return false })
		assert.Zero(t, layoutCalls)
	})

	t.Run("dismissed cancels running transition without layout", func(t *testing.T) {
		b, ar := newTestStartupBanner()
		require.NotNil(t, b.start(testBannerLayout, func() bool { return true }))
		b.dismiss()

		layoutCalls := 0
		b.cancelIfHidden(func() sidebarLayout {
			layoutCalls++
			return testBannerLayout()
		}, func() bool { return true })
		assert.Zero(t, layoutCalls)
		assert.False(t, b.transition.Running())
		assert.EqualValues(t, 0, ar.ActiveCount())
	})

	t.Run("hidden cancels running transition without layout", func(t *testing.T) {
		b, ar := newTestStartupBanner()
		require.NotNil(t, b.start(testBannerLayout, func() bool { return true }))
		b.hidden = true

		layoutCalls := 0
		b.cancelIfHidden(func() sidebarLayout {
			layoutCalls++
			return testBannerLayout()
		}, func() bool { return true })
		assert.Zero(t, layoutCalls)
		assert.False(t, b.transition.Running())
		assert.EqualValues(t, 0, ar.ActiveCount())
	})

	t.Run("too small cancels running transition", func(t *testing.T) {
		b, ar := newTestStartupBanner()
		require.NotNil(t, b.start(testBannerLayout, func() bool { return true }))

		layoutCalls := 0
		b.cancelIfHidden(func() sidebarLayout {
			layoutCalls++
			return sidebarLayout{chatWidth: banner.Width - 1, chatHeight: banner.Height}
		}, func() bool { return true })
		assert.Equal(t, 1, layoutCalls)
		assert.False(t, b.transition.Running())
		assert.EqualValues(t, 0, ar.ActiveCount())
	})
}

func TestStartupBanner_TickGuardsBeforeLayout(t *testing.T) {
	t.Parallel()

	t.Run("idle skips layout", func(t *testing.T) {
		b, ar := newTestStartupBanner()
		// Start a dummy subscription to produce a valid TickMsg without activating banner.
		sub := ar.Subscribe()
		cmd := sub.Start()
		require.NotNil(t, cmd)
		tick, ok := ar.Accept(cmd().(animation.TickMsg))
		require.True(t, ok)

		layoutCalls := 0
		b.tick(tick, func() sidebarLayout {
			layoutCalls++
			return testBannerLayout()
		})
		assert.Zero(t, layoutCalls)
		assert.False(t, tick.Dirty())
	})

	t.Run("transition only skips layout", func(t *testing.T) {
		b, ar := newTestStartupBanner()
		cmd := b.start(testBannerLayout, func() bool { return true })
		require.NotNil(t, cmd)
		tick, ok := ar.Accept(cmd().(animation.TickMsg))
		require.True(t, ok)

		layoutCalls := 0
		b.tick(tick, func() sidebarLayout {
			layoutCalls++
			return testBannerLayout()
		})
		assert.Zero(t, layoutCalls)
		assert.True(t, tick.Dirty())
	})

	t.Run("snow and flock active computes layout once", func(t *testing.T) {
		b, ar := newTestStartupBanner()
		b.snowEnabled = true
		b.interactive = true
		sl := testBannerLayout()
		cmd := b.syncSnow(true, func() bool { return true }, func() sidebarLayout { return sl }, func() bool { return true })
		require.NotNil(t, cmd)

		origin := bannerChatOrigin(sl, false).Add(bannerOffset(sl))
		_ = b.point(origin.X+sl.chatWidth/2, origin.Y+1, false, func() sidebarLayout { return sl }, false, func() bool { return true })
		require.True(t, b.snowMotion.IsActive())
		require.True(t, b.motion.IsActive())

		tick, ok := ar.Accept(cmd().(animation.TickMsg))
		require.True(t, ok)

		layoutCalls := 0
		b.tick(tick, func() sidebarLayout {
			layoutCalls++
			return sl
		})
		assert.Equal(t, 1, layoutCalls)
		assert.True(t, tick.Dirty())
	})
}

func TestStartupBanner_SyncSnowGuardsBeforeLayout(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name          string
		onScreen      bool
		snowEnabled   bool
		dismissed     bool
		hidden        bool
		messagesEmpty bool
	}{
		{name: "off screen", onScreen: false, snowEnabled: true, messagesEmpty: true},
		{name: "snow disabled", onScreen: true, snowEnabled: false, messagesEmpty: true},
		{name: "dismissed", onScreen: true, snowEnabled: true, dismissed: true, messagesEmpty: true},
		{name: "hidden", onScreen: true, snowEnabled: true, hidden: true, messagesEmpty: true},
		{name: "messages not empty", onScreen: true, snowEnabled: true, messagesEmpty: false},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			b, ar := newTestStartupBanner()
			b.snowEnabled = tt.snowEnabled
			if tt.dismissed {
				b.dismiss()
			}
			if tt.hidden {
				b.setShow(false)
			}

			layoutCalls := 0
			viewCalls := 0
			cmd := b.syncSnow(
				tt.onScreen,
				func() bool { return tt.messagesEmpty },
				func() sidebarLayout {
					layoutCalls++
					return testBannerLayout()
				},
				func() bool {
					viewCalls++
					return true
				},
			)
			assert.Nil(t, cmd)
			assert.Zero(t, layoutCalls)
			assert.Zero(t, viewCalls)
			assert.EqualValues(t, 0, ar.ActiveCount())
		})
	}
}

func TestStartupBanner_CompositeGuardsBeforeLayout(t *testing.T) {
	t.Parallel()

	b, _ := newTestStartupBanner()
	layoutCalls := 0
	out := b.composite("base", 100, 20, 0, nil, func() sidebarLayout {
		layoutCalls++
		return testBannerLayout()
	}, false)
	assert.Equal(t, "base", out)
	assert.Zero(t, layoutCalls)
}

func TestStartupBanner_PointGuardsBeforeLayout(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name        string
		interactive bool
		dismissed   bool
		hidden      bool
	}{
		{name: "not interactive", interactive: false},
		{name: "dismissed", interactive: true, dismissed: true},
		{name: "hidden", interactive: true, hidden: true},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			b, _ := newTestStartupBanner()
			b.interactive = tt.interactive
			if tt.dismissed {
				b.dismiss()
			}
			if tt.hidden {
				b.setShow(false)
			}

			layoutCalls := 0
			cmd := b.point(10, 5, false, func() sidebarLayout {
				layoutCalls++
				return testBannerLayout()
			}, false, func() bool { return true })
			assert.Nil(t, cmd)
			assert.Zero(t, layoutCalls)
		})
	}
}

func TestStartupBanner_RenderAndStateTransitions(t *testing.T) {
	t.Parallel()

	b, ar := newTestStartupBanner()
	sl := testBannerLayout()

	assert.Contains(t, ansi.Strip(b.render(sl)), banner.Lines[0])
	assert.Empty(t, b.render(sidebarLayout{chatWidth: banner.Width - 1, chatHeight: banner.Height}))
	assert.Empty(t, b.render(sidebarLayout{chatWidth: banner.Width, chatHeight: banner.Height - 1}))

	// Displaced flock suppresses static render so CompositeBanner draws the particles.
	b.interactive = true
	origin := bannerChatOrigin(sl, false).Add(bannerOffset(sl))
	cmd := b.point(origin.X+sl.chatWidth/2, origin.Y+1, false, func() sidebarLayout { return sl }, false, func() bool { return true })
	require.NotNil(t, cmd)
	tick, ok := ar.Accept(cmd().(animation.TickMsg))
	require.True(t, ok)
	b.tick(tick, func() sidebarLayout { return sl })
	require.True(t, b.flock.Displaced())
	assert.Empty(t, b.render(sl))

	// Reset clears flock displacement and restores static render.
	b.reset()
	assert.False(t, b.flock.Displaced())
	assert.False(t, b.motion.IsActive())
	assert.Contains(t, ansi.Strip(b.render(sl)), banner.Lines[0])

	// setShow(false) hides and cancels; setShow(true) restores.
	require.NotNil(t, b.start(func() sidebarLayout { return sl }, func() bool { return true }))
	b.setShow(false)
	assert.False(t, b.transition.Running())
	assert.Empty(t, b.render(sl))
	b.setShow(true)
	assert.Contains(t, ansi.Strip(b.render(sl)), banner.Lines[0])

	// dismiss hides permanently.
	b.dismiss()
	assert.Empty(t, b.render(sl))
	assert.Equal(t, styles.AppPadding, bannerChatOrigin(sl, false).X)
}
