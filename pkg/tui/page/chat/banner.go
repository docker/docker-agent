package chat

import (
	"image"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/docker/docker-agent/pkg/tui/animation"
	"github.com/docker/docker-agent/pkg/tui/banner"
	"github.com/docker/docker-agent/pkg/tui/styles"
)

// startupBanner owns the startup wordmark visibility, intro transition,
// pointer-driven particle flock, and snow overlay.
//
// Methods that need pane geometry accept a lazy layout callback so guards run
// before computeSidebarLayout() (which wraps sidebar summaries in collapsed
// layouts).
type startupBanner struct {
	show        bool
	hidden      bool // mirrors show_banner; zero value keeps page literals banner-enabled
	transition  animation.Transition
	interactive bool
	flock       banner.Flock
	motion      animation.Subscription
	snowEnabled bool
	snow        banner.Snow
	snowMotion  animation.Subscription
}

func newStartupBanner(ar *animation.Runtime) startupBanner {
	return startupBanner{
		show:       true,
		transition: ar.Transition(),
		motion:     ar.Subscribe(),
		snowMotion: ar.Subscribe(),
	}
}

func (b *startupBanner) setShow(show bool) {
	b.hidden = !show
	if !show {
		b.cancel()
	}
}

func (b *startupBanner) dismiss() {
	b.show = false
}

func (b *startupBanner) progress() float64 {
	if b.transition.Running() {
		return b.transition.Progress()
	}
	return 1
}

func (b *startupBanner) canFit(sl sidebarLayout) bool {
	return b.show && !b.hidden && sl.chatWidth >= banner.Width && sl.chatHeight >= banner.Height
}

func (b *startupBanner) visible(sl sidebarLayout, viewEmpty func() bool) bool {
	return b.canFit(sl) && viewEmpty()
}

func (b *startupBanner) start(layout func() sidebarLayout, viewEmpty func() bool) tea.Cmd {
	if !b.show || b.hidden {
		return nil
	}
	if !b.visible(layout(), viewEmpty) {
		return nil
	}
	return b.transition.Start(2*time.Second, animation.Linear)
}

func (b *startupBanner) cancel() {
	b.transition.Cancel()
	b.motion.Stop()
	b.flock = banner.Flock{}
	b.snowMotion.Stop()
	b.snow.Leave()
}

func (b *startupBanner) cancelIfHidden(layout func() sidebarLayout, viewEmpty func() bool) {
	if !b.transition.Running() && !b.flock.Displaced() {
		return
	}
	if !b.show || b.hidden || !b.visible(layout(), viewEmpty) {
		b.cancel()
	}
}

func (b *startupBanner) reset() {
	b.motion.Stop()
	b.flock = banner.Flock{}
	b.snow.Leave()
}

func (b *startupBanner) leave() tea.Cmd {
	b.snow.Leave()
	if b.flock.Leave() {
		return b.motion.Start()
	}
	return nil
}

func (b *startupBanner) syncSnow(onScreen bool, messagesEmpty func() bool, layout func() sidebarLayout, viewEmpty func() bool) tea.Cmd {
	if onScreen && b.snowEnabled && b.show && !b.hidden && messagesEmpty() && b.visible(layout(), viewEmpty) {
		return b.snowMotion.Start()
	}
	b.snowMotion.Stop()
	return nil
}

func (b *startupBanner) tick(msg animation.TickMsg, layout func() sidebarLayout) {
	snowActive := b.snowMotion.IsActive()
	motionActive := b.motion.IsActive()
	if snowActive || motionActive {
		before, after := msg.ElapsedBounds()
		sl := layout()
		if snowActive {
			b.advanceSnow(after-before, sl)
			msg.MarkDirty()
		}
		if motionActive {
			active, changed := b.flock.Step(after-before, b.progress(), sl.chatWidth)
			if !active && !b.transition.Running() {
				b.motion.Stop()
			}
			if changed {
				msg.MarkDirty()
			}
		}
	}
	if b.transition.Running() {
		b.transition.Tick()
		msg.MarkDirty()
	}
}

// advanceSnow lets snow settle on the wordmark as currently drawn.
func (b *startupBanner) advanceSnow(d time.Duration, sl sidebarLayout) {
	b.snow.Advance(d, image.Pt(sl.chatWidth, sl.chatHeight),
		b.flock.Dots(b.progress(), sl.chatWidth, bannerOffset(sl)))
}

func (b *startupBanner) point(x, y int, click bool, layout func() sidebarLayout, sidebarHidden bool, viewEmpty func() bool) tea.Cmd {
	snowActive := b.snowMotion.IsActive()
	canInteract := b.interactive && b.show && !b.hidden
	if !snowActive && !canInteract {
		if b.flock.Leave() {
			return b.motion.Start()
		}
		return nil
	}
	sl := layout()
	chatOrigin := bannerChatOrigin(sl, sidebarHidden)
	if snowActive {
		size := image.Pt(sl.chatWidth, sl.chatHeight)
		pt := image.Pt(x, y).Sub(chatOrigin)
		if pt.In(image.Rectangle{Max: size}) {
			b.snow.Point(pt.X, pt.Y, size)
		} else {
			b.snow.Leave()
		}
	}
	origin := chatOrigin.Add(bannerOffset(sl))
	x -= origin.X
	y -= origin.Y
	left := (sl.chatWidth - banner.Width) / 2
	right := left + banner.Width
	if b.transition.Running() {
		left, right = 0, sl.chatWidth
	}
	inside := x >= left && x < right && y >= 0 && y < banner.Height
	if !canInteract || !b.visible(sl, viewEmpty) || (!inside && !b.flock.Near(float64(x), float64(y), b.progress(), sl.chatWidth)) {
		if b.flock.Leave() {
			return b.motion.Start()
		}
		return nil
	}
	b.flock.Point(float64(x), float64(y), click, b.progress(), sl.chatWidth)
	return b.motion.Start()
}

func (b *startupBanner) composite(base string, width, height, top int, masks []image.Rectangle, layout func() sidebarLayout, sidebarHidden bool) string {
	displaced, snowing := b.flock.Displaced(), b.snowMotion.IsActive()
	if !displaced && !snowing {
		return base
	}
	sl := layout()
	chatOrigin := bannerChatOrigin(sl, sidebarHidden)
	origin := chatOrigin.Add(bannerOffset(sl))
	canvas := banner.NewCanvas(base, image.Rect(0, 0, width, height), masks)
	// The wordmark paints first so its dots keep their color under snow.
	if displaced {
		b.flock.Paint(canvas, b.progress(), sl.chatWidth, origin.Add(image.Pt(0, top)))
	}
	if snowing {
		pane := chatOrigin.Add(image.Pt(0, top))
		wordmark := origin.Add(image.Pt((sl.chatWidth-banner.Width)/2, top))
		b.snow.Paint(canvas,
			image.Rectangle{Min: pane, Max: pane.Add(image.Pt(sl.chatWidth, sl.chatHeight))},
			image.Rectangle{Min: wordmark, Max: wordmark.Add(image.Pt(banner.Width, banner.Height))})
	}
	return canvas.Render()
}

func (b *startupBanner) render(sl sidebarLayout) string {
	if !b.canFit(sl) || b.flock.Displaced() {
		return ""
	}
	lines := banner.Render()
	if b.transition.Running() {
		lines = banner.RenderFrame(b.transition.Progress(), sl.chatWidth)
	}
	return lipgloss.Place(
		sl.chatWidth,
		sl.chatHeight,
		lipgloss.Center,
		lipgloss.Center,
		strings.Join(lines, "\n"),
	)
}

func bannerChatOrigin(sl sidebarLayout, sidebarHidden bool) image.Point {
	chatY := 0
	if sl.mode != sidebarVertical && !sl.bandAtBottom && !sidebarHidden {
		chatY = sl.sidebarHeight
	}
	return image.Pt(styles.AppPadding+sl.chatStartX, chatY)
}

func (p *chatPage) chatOrigin(sl sidebarLayout) image.Point {
	return bannerChatOrigin(sl, p.sidebarHidden())
}

// bannerOffset is the wordmark frame's top-left cell within the chat pane.
func bannerOffset(sl sidebarLayout) image.Point {
	return image.Pt(0, (sl.chatHeight-banner.Height)/2)
}

func (p *chatPage) messagesViewEmpty() bool {
	return p.messages.View() == ""
}

// StartStartupBanner animates only the first visible startup banner.
func StartStartupBanner(page Page) tea.Cmd {
	if p, ok := page.(*chatPage); ok {
		return p.banner.start(p.computeSidebarLayout, p.messagesViewEmpty)
	}
	return nil
}

// CancelStartupBanner stops the animation without affecting the static banner.
func CancelStartupBanner(page Page) {
	if p, ok := page.(*chatPage); ok {
		p.banner.cancel()
	}
}

// SyncBannerSnow keeps snow ticking exactly while the banner is on screen.
// It runs on every app update, so a non-rendering emptiness check guards the
// transcript render inside banner visibility checks.
func SyncBannerSnow(page Page, onScreen bool) tea.Cmd {
	if p, ok := page.(*chatPage); ok {
		return p.banner.syncSnow(onScreen, p.messages.Empty, p.computeSidebarLayout, p.messagesViewEmpty)
	}
	return nil
}

// LeaveBanner releases hover when a dialog or another app region owns the pointer.
func LeaveBanner(page Page) tea.Cmd {
	if p, ok := page.(*chatPage); ok {
		return p.banner.leave()
	}
	return nil
}

// ResetBanner clears motion when the page loses pointer access.
func ResetBanner(page Page) {
	if p, ok := page.(*chatPage); ok {
		p.banner.reset()
	}
}

// PointBanner observes viewport pointer input without capturing it.
func PointBanner(page Page, x, y int, click bool) tea.Cmd {
	if p, ok := page.(*chatPage); ok {
		return p.banner.point(x, y, click, p.computeSidebarLayout, p.sidebarHidden(), p.messagesViewEmpty)
	}
	return nil
}

// CompositeBanner paints particles and snow in terminal coordinates into the
// blank cells of the base UI.
func CompositeBanner(page Page, base string, width, height, top int, masks []image.Rectangle) string {
	if p, ok := page.(*chatPage); ok {
		return p.banner.composite(base, width, height, top, masks, p.computeSidebarLayout, p.sidebarHidden())
	}
	return base
}
