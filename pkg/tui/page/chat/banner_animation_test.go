package chat

import (
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/app"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tui/animation"
	"github.com/docker/docker-agent/pkg/tui/banner"
	"github.com/docker/docker-agent/pkg/tui/components/messages"
	msgtypes "github.com/docker/docker-agent/pkg/tui/messages"
	"github.com/docker/docker-agent/pkg/tui/service"
	"github.com/docker/docker-agent/pkg/tui/styles"
)

type bannerScheduler struct{ now time.Time }

func (s *bannerScheduler) Now() time.Time { return s.now }
func (s *bannerScheduler) Tick(d time.Duration, f func(time.Time) tea.Msg) tea.Cmd {
	return func() tea.Msg { s.now = s.now.Add(d); return f(s.now) }
}

func bannerPage(t *testing.T) (*chatPage, *animation.Runtime) {
	t.Helper()
	sess := session.New()
	a := app.New(t.Context(), &queueTestRuntime{}, sess)
	ar := animation.NewRuntimeWithScheduler(&bannerScheduler{now: time.Unix(1, 0)})
	p := New(ar, t.Context(), a, service.NewSessionState(sess), WithHideSidebar()).(*chatPage)
	p.SetSize(100, 20)
	t.Cleanup(func() { Cleanup(p) })
	return p, ar
}

func TestStartupBannerColorsSurviveChatLayout(t *testing.T) {
	previous := styles.CurrentTheme()
	t.Cleanup(func() { styles.ApplyTheme(previous) })
	for _, name := range []string{"default-light", "default"} {
		t.Run(name, func(t *testing.T) {
			theme, err := styles.LoadTheme(name)
			require.NoError(t, err)
			styles.ApplyTheme(theme)
			p, ar := bannerPage(t)
			assertColors := func(lines []string) {
				t.Helper()
				want := uv.NewStyledString(strings.Join(lines, "\n")).Lines(ansi.GraphemeWidth)
				got := uv.NewStyledString(p.View()).Lines(ansi.GraphemeWidth)
				for _, row := range want {
					for _, expected := range row {
						if strings.TrimSpace(expected.String()) == "" {
							continue
						}
						found := false
						for _, gotRow := range got {
							for _, cell := range gotRow {
								if cell.String() == expected.String() && cell.Style.Fg != nil && expected.Style.Fg != nil && cell.Style.Fg == expected.Style.Fg {
									found = true
									break
								}
							}
						}
						assert.True(t, found, "missing cell %q with style %+v", expected.String(), expected.Style)
					}
				}
			}
			assertColors(banner.Render())
			cmd := StartStartupBanner(p)
			require.NotNil(t, cmd)
			for p.banner.transition.Progress() < 0.7 {
				tick, ok := ar.Accept(cmd().(animation.TickMsg))
				require.True(t, ok)
				_, _ = p.Update(tick)
				cmd = ar.Continue()
				require.NotNil(t, cmd)
			}
			assertColors(banner.RenderFrame(p.banner.transition.Progress(), p.computeSidebarLayout().chatWidth))
		})
	}
}

func TestStartupBannerAnimationFinishesAndUnregisters(t *testing.T) {
	p, ar := bannerPage(t)
	static := p.messagesView(p.computeSidebarLayout())
	cmd := StartStartupBanner(p)
	require.NotNil(t, cmd)
	require.EqualValues(t, 1, ar.ActiveCount())
	first := p.messagesView(p.computeSidebarLayout())
	require.NotEqual(t, static, first)
	var frames int
	for ar.HasActive() {
		require.NotNil(t, cmd)
		tick, ok := ar.Accept(cmd().(animation.TickMsg))
		require.True(t, ok)
		_, _ = p.Update(tick)
		require.True(t, tick.Dirty())
		cmd = ar.Continue()
		frames++
		require.Less(t, frames, 100)
	}
	assert.Greater(t, frames, 2)
	assert.Equal(t, static, p.messagesView(p.computeSidebarLayout()))
	assert.Equal(t, 2*time.Second, p.banner.transition.Duration())
	assert.EqualValues(t, 0, ar.ActiveCount())
}

func TestStartupBannerAnimationCancelsOnHide(t *testing.T) {
	cases := []struct {
		name string
		hide func(*chatPage)
	}{
		{"setting", func(p *chatPage) { p.SetShowBanner(false) }},
		{"resize width", func(p *chatPage) { p.SetSize(banner.Width-1, 20) }},
		{"resize height", func(p *chatPage) { p.SetSize(100, banner.Height-1) }},
		{"user message", func(p *chatPage) { p.Update(runtime.UserMessage("hello", "", nil)) }},
		{"welcome message", func(p *chatPage) { p.Update(runtime.AgentInfo("root", "", "", "welcome")) }},
		{"assistant content", func(p *chatPage) { p.Update(runtime.AgentChoice("root", "", "hello")) }},
		{"tab or pane hidden", func(p *chatPage) { CancelStartupBanner(p) }},
		{"cleanup", func(p *chatPage) { Cleanup(p) }},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			p, ar := bannerPage(t)
			tickCmd := StartStartupBanner(p)
			require.NotNil(t, tickCmd)
			tt.hide(p)
			assert.False(t, p.banner.transition.Running())
			assert.EqualValues(t, 0, ar.ActiveCount())
			_, ok := ar.Accept(tickCmd().(animation.TickMsg))
			assert.False(t, ok, "stale tick must not restart the animation")
		})
	}
}

func TestStartupBannerNotStartedWhenNotVisible(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*chatPage)
	}{
		{"hidden", func(p *chatPage) { p.SetShowBanner(false) }},
		{"too narrow", func(p *chatPage) { p.SetSize(banner.Width-1, 20) }},
		{"too short", func(p *chatPage) { p.SetSize(100, banner.Height-1) }},
		{"welcome", func(p *chatPage) { p.Update(runtime.AgentInfo("root", "", "", "welcome")) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, ar := bannerPage(t)
			tc.setup(p)
			assert.Nil(t, StartStartupBanner(p))
			assert.EqualValues(t, 0, ar.ActiveCount())
		})
	}
}

func TestBannerPointerInteraction(t *testing.T) {
	for _, position := range []msgtypes.SidebarPosition{msgtypes.SidebarLeft, msgtypes.SidebarRight, msgtypes.SidebarTop, msgtypes.SidebarBottom} {
		t.Run(string(position), func(t *testing.T) {
			p, ar := bannerPage(t)
			p.banner.interactive = true
			p.layout.hideSidebar = false
			p.layout.settings.SidebarPosition = position
			p.SetSize(160, 35)
			sl := p.computeSidebarLayout()
			chatY := 0
			if sl.mode != sidebarVertical && !sl.bandAtBottom {
				chatY = sl.sidebarHeight
			}
			x := styles.AppPadding + sl.chatStartX + sl.chatWidth/2
			y := chatY + (sl.chatHeight-banner.Height)/2 + 2
			render := func() string { return CompositeBanner(p, p.View(), 160, 35, 0, nil) }
			static := render()
			cmd := PointBanner(p, x, y, false)
			require.NotNil(t, cmd)
			tick, ok := ar.Accept(cmd().(animation.TickMsg))
			require.True(t, ok)
			_, _ = p.Update(tick)
			assert.NotEqual(t, static, render())
			require.True(t, p.banner.motion.IsActive())
			LeaveBanner(p)
			for range 100 {
				cmd = ar.Continue()
				if cmd == nil {
					break
				}
				tick, ok = ar.Accept(cmd().(animation.TickMsg))
				require.True(t, ok)
				_, _ = p.Update(tick)
			}
			assert.False(t, p.banner.motion.IsActive())
			assert.Equal(t, static, render())
		})
	}
}

func TestBannerSnowTicksOnlyWhileBannerOnScreen(t *testing.T) {
	p, ar := bannerPage(t)
	render := func() string { return CompositeBanner(p, p.View(), 100, 20, 0, nil) }
	static := render()

	require.Nil(t, SyncBannerSnow(p, true), "snow is opt-in")
	assert.EqualValues(t, 0, ar.ActiveCount())

	p.banner.snowEnabled = true
	require.Nil(t, SyncBannerSnow(p, false))
	assert.EqualValues(t, 0, ar.ActiveCount())

	cmd := SyncBannerSnow(p, true)
	require.NotNil(t, cmd)
	require.EqualValues(t, 1, ar.ActiveCount())
	assert.Nil(t, SyncBannerSnow(p, true), "already running")
	snowy := render()
	assert.NotEqual(t, static, snowy)

	tick, ok := ar.Accept(cmd().(animation.TickMsg))
	require.True(t, ok)
	_, _ = p.Update(tick)
	assert.True(t, tick.Dirty())
	for range 14 {
		tick, ok = ar.Accept(ar.Continue()().(animation.TickMsg))
		require.True(t, ok)
		_, _ = p.Update(tick)
	}
	assert.NotEqual(t, snowy, render(), "snow keeps falling")

	_, _ = p.Update(runtime.UserMessage("hello", "", nil))
	assert.Nil(t, SyncBannerSnow(p, true), "no banner, no snow")
	assert.EqualValues(t, 0, ar.ActiveCount())
}

func TestBannerSnowSettlesOnWordmark(t *testing.T) {
	p, ar := bannerPage(t)
	p.banner.snowEnabled = true
	cmd := SyncBannerSnow(p, true)
	require.NotNil(t, cmd)
	for range 14 * 30 {
		tick, ok := ar.Accept(cmd().(animation.TickMsg))
		require.True(t, ok)
		_, _ = p.Update(tick)
		cmd = ar.Continue()
	}
	frame := CompositeBanner(p, p.View(), 100, 20, 0, nil)
	p.banner.snowMotion.Stop()
	plain := uv.NewStyledString(p.View()).Lines(ansi.GraphemeWidth)
	snowy := uv.NewStyledString(frame).Lines(ansi.GraphemeWidth)
	bits := func(cell *uv.Cell) byte {
		r := []rune(cell.String())
		if len(r) != 1 || r[0] < '⠀' || r[0] > '⣿' {
			return 0
		}
		return byte(r[0] - '⠀')
	}
	dots := [2][4]byte{{1, 2, 4, 64}, {8, 16, 32, 128}}
	// top is the highest wordmark dot in each dot column.
	top := map[int]int{}
	for y := range plain {
		for x := range plain[y] {
			for dx := range 2 {
				for dy := range 4 {
					if _, seen := top[x*2+dx]; !seen && bits(&plain[y][x])&dots[dx][dy] != 0 {
						top[x*2+dx] = y*4 + dy
					}
				}
			}
		}
	}
	var capped bool
	for y := range plain {
		for x := range plain[y] {
			glyph := bits(&plain[y][x])
			if glyph == 0 {
				continue
			}
			added := bits(&snowy[y][x]) &^ glyph
			for dx := range 2 {
				for dy := range 4 {
					if added&dots[dx][dy] != 0 {
						capped = true
						if surface, ok := top[x*2+dx]; ok {
							assert.Less(t, y*4+dy, surface, "snow inside the wordmark at cell %d,%d", x, y)
						}
					}
				}
			}
		}
	}
	assert.True(t, capped, "snow rests on the wordmark's glyphs")
}

func TestBannerSnowStopsWhenCancelled(t *testing.T) {
	p, ar := bannerPage(t)
	p.banner.snowEnabled = true
	require.NotNil(t, SyncBannerSnow(p, true))
	CancelStartupBanner(p)
	assert.EqualValues(t, 0, ar.ActiveCount())
}

func TestBannerSnowParallaxFollowsPointer(t *testing.T) {
	pBase, arBase := bannerPage(t)
	pBase.banner.snowEnabled = true
	cmdBase := SyncBannerSnow(pBase, true)
	require.NotNil(t, cmdBase)

	pHover, arHover := bannerPage(t)
	pHover.banner.snowEnabled = true
	cmdHover := SyncBannerSnow(pHover, true)
	require.NotNil(t, cmdHover)

	sl := pHover.computeSidebarLayout()
	origin := pHover.layout.chatOrigin(sl)
	// Point near the right edge of the chat pane, outside the wordmark.
	PointBanner(pHover, origin.X+sl.chatWidth-1, origin.Y+sl.chatHeight-1, false)

	step := func(p *chatPage, ar *animation.Runtime, cmd tea.Cmd) tea.Cmd {
		tick, ok := ar.Accept(cmd().(animation.TickMsg))
		require.True(t, ok)
		_, _ = p.Update(tick)
		return ar.Continue()
	}
	for range 15 {
		cmdBase = step(pBase, arBase, cmdBase)
		cmdHover = step(pHover, arHover, cmdHover)
	}

	render := func(p *chatPage) string { return CompositeBanner(p, p.View(), 100, 20, 0, nil) }
	assert.NotEqual(t, render(pBase), render(pHover), "pointer over pane should shift snow via parallax")

	LeaveBanner(pHover)
	for range 40 {
		cmdBase = step(pBase, arBase, cmdBase)
		cmdHover = step(pHover, arHover, cmdHover)
	}
	assert.Equal(t, render(pBase), render(pHover), "leaving should relax snow parallax back to center")
}

type viewCountingMessages struct {
	messages.Model

	views int
}

func (m *viewCountingMessages) View() string {
	m.views++
	return m.Model.View()
}

func TestBannerSnowSyncSkipsTranscriptRender(t *testing.T) {
	p, ar := bannerPage(t)
	p.banner.snowEnabled = true
	// Restored sessions keep showStartupBanner while the transcript has content.
	p.messages.AddShellOutputMessage("restored")
	require.True(t, p.banner.show)
	spy := &viewCountingMessages{Model: p.messages}
	p.messages = spy

	for range 10 {
		assert.Nil(t, SyncBannerSnow(p, true))
	}
	assert.Zero(t, spy.views)
	assert.EqualValues(t, 0, ar.ActiveCount())
}

func TestBannerSkipsTranscriptRenderWhenGuarded(t *testing.T) {
	t.Run("PointBanner skips View when non-interactive, dismissed, hidden, or too small", func(t *testing.T) {
		p, _ := bannerPage(t)
		spy := &viewCountingMessages{Model: p.messages}
		p.messages = spy

		// Non-interactive (default).
		PointBanner(p, 50, 10, false)
		assert.Zero(t, spy.views, "non-interactive should skip View")

		// Interactive but dismissed.
		p.banner.interactive = true
		p.banner.dismiss()
		PointBanner(p, 50, 10, false)
		assert.Zero(t, spy.views, "dismissed should skip View")

		// Interactive and shown, but hidden by setting.
		p.banner.show = true
		p.banner.setShow(false)
		PointBanner(p, 50, 10, false)
		assert.Zero(t, spy.views, "hidden should skip View")

		// Interactive, shown, not hidden, but pane too small.
		p.banner.setShow(true)
		p.SetSize(banner.Width-1, 20)
		spy.views = 0
		PointBanner(p, 10, 10, false)
		assert.Zero(t, spy.views, "too-small pane should skip View")

		// All guards pass -> evaluates View.
		p.SetSize(100, 20)
		spy.views = 0
		PointBanner(p, 50, 10, false)
		assert.Equal(t, 1, spy.views, "active interactive banner should check View")
	})

	t.Run("StartStartupBanner skips View when dismissed, hidden, or too small", func(t *testing.T) {
		p, _ := bannerPage(t)
		spy := &viewCountingMessages{Model: p.messages}
		p.messages = spy

		p.banner.dismiss()
		assert.Nil(t, StartStartupBanner(p))
		assert.Zero(t, spy.views, "dismissed should skip View")

		p.banner.show = true
		p.banner.setShow(false)
		assert.Nil(t, StartStartupBanner(p))
		assert.Zero(t, spy.views, "hidden should skip View")

		p.banner.setShow(true)
		p.SetSize(banner.Width-1, 20)
		spy.views = 0
		assert.Nil(t, StartStartupBanner(p))
		assert.Zero(t, spy.views, "too-small pane should skip View")
	})

	t.Run("cancelIfHidden skips View when dismissed, hidden, or too small", func(t *testing.T) {
		p, _ := bannerPage(t)
		require.NotNil(t, StartStartupBanner(p))
		spy := &viewCountingMessages{Model: p.messages}
		p.messages = spy

		// Resize below banner width triggers cancelIfHidden without calling View.
		p.SetSize(banner.Width-1, 20)
		assert.Zero(t, spy.views, "too-small pane should cancel without View")
		assert.False(t, p.banner.transition.Running())

		// Restart at full size, then dismiss and run cancelIfHidden.
		p.SetSize(100, 20)
		require.NotNil(t, StartStartupBanner(p))
		spy.views = 0
		p.banner.dismiss()
		p.banner.cancelIfHidden(p.computeSidebarLayout(), func() bool { return p.messages.View() == "" })
		assert.Zero(t, spy.views, "dismissed should cancel without View")
		assert.False(t, p.banner.transition.Running())
	})
}
