package chat

import (
	"image"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/docker/docker-agent/pkg/tui/animation"
	"github.com/docker/docker-agent/pkg/tui/banner"
)

// startupBanner owns the startup ASCII-art wordmark state, intro transition,
// pointer-driven particle flock, and falling snow overlay.
// Its zero value has hidden=false so page literals keep the banner enabled
// once show is set.
type startupBanner struct {
	show        bool
	hidden      bool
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

func (b *startupBanner) dismiss() {
	b.show = false
}

func (b *startupBanner) setShow(show bool) {
	b.hidden = !show
	if !show {
		b.cancel()
	}
}

func (b *startupBanner) visible(sl sidebarLayout, viewEmpty func() bool) bool {
	return b.show && !b.hidden && sl.chatWidth >= banner.Width && sl.chatHeight >= banner.Height && viewEmpty()
}

func (b *startupBanner) start(sl sidebarLayout, viewEmpty func() bool) tea.Cmd {
	if b.visible(sl, viewEmpty) {
		return b.transition.Start(2*time.Second, animation.Linear)
	}
	return nil
}

func (b *startupBanner) progress() float64 {
	if b.transition.Running() {
		return b.transition.Progress()
	}
	return 1
}

func (b *startupBanner) cancel() {
	b.transition.Cancel()
	b.motion.Stop()
	b.flock = banner.Flock{}
	b.snowMotion.Stop()
	b.snow.Leave()
}

func (b *startupBanner) cancelIfHidden(sl sidebarLayout, viewEmpty func() bool) {
	if (b.transition.Running() || b.flock.Displaced()) && !b.visible(sl, viewEmpty) {
		b.cancel()
	}
}

func (b *startupBanner) leave() tea.Cmd {
	b.snow.Leave()
	if b.flock.Leave() {
		return b.motion.Start()
	}
	return nil
}

func (b *startupBanner) reset() {
	b.motion.Stop()
	b.flock = banner.Flock{}
	b.snow.Leave()
}

func (b *startupBanner) syncSnow(onScreen bool, sl sidebarLayout, messagesEmpty bool, viewEmpty func() bool) tea.Cmd {
	if onScreen && b.snowEnabled && messagesEmpty && b.visible(sl, viewEmpty) {
		return b.snowMotion.Start()
	}
	b.snowMotion.Stop()
	return nil
}

func (b *startupBanner) tick(msg animation.TickMsg, sl sidebarLayout) {
	before, after := msg.ElapsedBounds()
	if b.snowMotion.IsActive() {
		b.snow.Advance(after-before, image.Pt(sl.chatWidth, sl.chatHeight),
			b.flock.Dots(b.progress(), sl.chatWidth, bannerOffset(sl)))
		msg.MarkDirty()
	}
	if b.motion.IsActive() {
		active, changed := b.flock.Step(after-before, b.progress(), sl.chatWidth)
		if !active && !b.transition.Running() {
			b.motion.Stop()
		}
		if changed {
			msg.MarkDirty()
		}
	}
	if b.transition.Running() {
		b.transition.Tick()
		msg.MarkDirty()
	}
}

func (b *startupBanner) render(sl sidebarLayout) string {
	if !b.show || b.hidden {
		return ""
	}
	if sl.chatWidth < banner.Width || sl.chatHeight < banner.Height {
		return ""
	}
	lines := banner.Render()
	if b.flock.Displaced() {
		return ""
	} else if b.transition.Running() {
		lines = banner.RenderFrame(b.transition.Progress(), sl.chatWidth)
	}
	wordmark := strings.Join(lines, "\n")
	return lipgloss.Place(
		sl.chatWidth,
		sl.chatHeight,
		lipgloss.Center,
		lipgloss.Center,
		wordmark,
	)
}

func (b *startupBanner) composite(base string, width, height, top int, masks []image.Rectangle, sl sidebarLayout, chatOrigin image.Point) string {
	displaced, snowing := b.flock.Displaced(), b.snowMotion.IsActive()
	if !displaced && !snowing {
		return base
	}
	bannerOrigin := chatOrigin.Add(bannerOffset(sl))
	canvas := banner.NewCanvas(base, image.Rect(0, 0, width, height), masks)
	// The wordmark paints first so its dots keep their color under snow.
	if displaced {
		b.flock.Paint(canvas, b.progress(), sl.chatWidth, bannerOrigin.Add(image.Pt(0, top)))
	}
	if snowing {
		pane := chatOrigin.Add(image.Pt(0, top))
		wordmark := bannerOrigin.Add(image.Pt((sl.chatWidth-banner.Width)/2, top))
		b.snow.Paint(canvas,
			image.Rectangle{Min: pane, Max: pane.Add(image.Pt(sl.chatWidth, sl.chatHeight))},
			image.Rectangle{Min: wordmark, Max: wordmark.Add(image.Pt(banner.Width, banner.Height))})
	}
	return canvas.Render()
}

func (b *startupBanner) point(x, y int, click bool, sl sidebarLayout, chatOrigin image.Point, viewEmpty func() bool) tea.Cmd {
	if b.snowMotion.IsActive() {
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
	if !b.interactive || !b.visible(sl, viewEmpty) || (!inside && !b.flock.Near(float64(x), float64(y), b.progress(), sl.chatWidth)) {
		if b.flock.Leave() {
			return b.motion.Start()
		}
		return nil
	}
	b.flock.Point(float64(x), float64(y), click, b.progress(), sl.chatWidth)
	return b.motion.Start()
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
		return p.banner.start(p.computeSidebarLayout(), p.messagesViewEmpty)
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
// transcript render inside visible.
func SyncBannerSnow(page Page, onScreen bool) tea.Cmd {
	p, ok := page.(*chatPage)
	if !ok {
		return nil
	}
	return p.banner.syncSnow(onScreen, p.computeSidebarLayout(), p.messages.Empty(), p.messagesViewEmpty)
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
		sl := p.computeSidebarLayout()
		return p.banner.point(x, y, click, sl, p.layout.chatOrigin(sl), p.messagesViewEmpty)
	}
	return nil
}

// CompositeBanner paints particles and snow in terminal coordinates into the
// blank cells of the base UI.
func CompositeBanner(page Page, base string, width, height, top int, masks []image.Rectangle) string {
	p, ok := page.(*chatPage)
	if !ok {
		return base
	}
	sl := p.computeSidebarLayout()
	return p.banner.composite(base, width, height, top, masks, sl, p.layout.chatOrigin(sl))
}
