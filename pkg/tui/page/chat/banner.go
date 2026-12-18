package chat

import (
	"image"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/docker/docker-agent/pkg/tui/banner"
	"github.com/docker/docker-agent/pkg/tui/styles"
)

func (p *chatPage) bannerProgress() float64 {
	if p.bannerTransition.Running() {
		return p.bannerTransition.Progress()
	}
	return 1
}

func (p *chatPage) cancelBanner() {
	p.bannerTransition.Cancel()
	p.bannerMotion.Stop()
	p.bannerFlock = banner.Flock{}
	p.bannerSnowMotion.Stop()
	p.bannerSnow.Leave()
}

// SyncBannerSnow keeps snow ticking exactly while the banner is on screen.
// It runs on every app update, so a non-rendering emptiness check guards the
// transcript render inside bannerVisible.
func SyncBannerSnow(page Page, onScreen bool) tea.Cmd {
	p, ok := page.(*chatPage)
	if !ok {
		return nil
	}
	if onScreen && p.bannerSnowEnabled && p.messages.Empty() && p.bannerVisible(p.computeSidebarLayout()) {
		return p.bannerSnowMotion.Start()
	}
	p.bannerSnowMotion.Stop()
	return nil
}

// LeaveBanner releases hover when a dialog or another app region owns the pointer.
func LeaveBanner(page Page) tea.Cmd {
	if p, ok := page.(*chatPage); ok {
		return p.leaveBanner()
	}
	return nil
}

func (p *chatPage) leaveBanner() tea.Cmd {
	p.bannerSnow.Leave()
	if p.bannerFlock.Leave() {
		return p.bannerMotion.Start()
	}
	return nil
}

// ResetBanner clears motion when the page loses pointer access.
func ResetBanner(page Page) {
	if p, ok := page.(*chatPage); ok {
		p.bannerMotion.Stop()
		p.bannerFlock = banner.Flock{}
		p.bannerSnow.Leave()
	}
}

func (p *chatPage) chatOrigin(sl sidebarLayout) image.Point {
	chatY := 0
	if sl.mode != sidebarVertical && !sl.bandAtBottom && !p.sidebarHidden() {
		chatY = sl.sidebarHeight
	}
	return image.Pt(styles.AppPadding+sl.chatStartX, chatY)
}

func (p *chatPage) bannerOrigin(sl sidebarLayout) image.Point {
	return p.chatOrigin(sl).Add(bannerOffset(sl))
}

// bannerOffset is the wordmark frame's top-left cell within the chat pane.
func bannerOffset(sl sidebarLayout) image.Point {
	return image.Pt(0, (sl.chatHeight-banner.Height)/2)
}

// advanceSnow lets snow settle on the wordmark as currently drawn.
func (p *chatPage) advanceSnow(d time.Duration) {
	sl := p.computeSidebarLayout()
	p.bannerSnow.Advance(d, image.Pt(sl.chatWidth, sl.chatHeight),
		p.bannerFlock.Dots(p.bannerProgress(), sl.chatWidth, bannerOffset(sl)))
}

// PointBanner observes viewport pointer input without capturing it.
func PointBanner(page Page, x, y int, click bool) tea.Cmd {
	if p, ok := page.(*chatPage); ok {
		return p.pointBanner(x, y, click)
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
	displaced, snowing := p.bannerFlock.Displaced(), p.bannerSnowMotion.IsActive()
	if !displaced && !snowing {
		return base
	}
	sl := p.computeSidebarLayout()
	canvas := banner.NewCanvas(base, image.Rect(0, 0, width, height), masks)
	// The wordmark paints first so its dots keep their color under snow.
	if displaced {
		p.bannerFlock.Paint(canvas, p.bannerProgress(), sl.chatWidth, p.bannerOrigin(sl).Add(image.Pt(0, top)))
	}
	if snowing {
		pane := p.chatOrigin(sl).Add(image.Pt(0, top))
		wordmark := p.bannerOrigin(sl).Add(image.Pt((sl.chatWidth-banner.Width)/2, top))
		p.bannerSnow.Paint(canvas,
			image.Rectangle{Min: pane, Max: pane.Add(image.Pt(sl.chatWidth, sl.chatHeight))},
			image.Rectangle{Min: wordmark, Max: wordmark.Add(image.Pt(banner.Width, banner.Height))})
	}
	return canvas.Render()
}

func (p *chatPage) pointBanner(x, y int, click bool) tea.Cmd {
	sl := p.computeSidebarLayout()
	if p.bannerSnowMotion.IsActive() {
		size := image.Pt(sl.chatWidth, sl.chatHeight)
		pt := image.Pt(x, y).Sub(p.chatOrigin(sl))
		if pt.In(image.Rectangle{Max: size}) {
			p.bannerSnow.Point(pt.X, pt.Y, size)
		} else {
			p.bannerSnow.Leave()
		}
	}
	origin := p.bannerOrigin(sl)
	x -= origin.X
	y -= origin.Y
	left := (sl.chatWidth - banner.Width) / 2
	right := left + banner.Width
	if p.bannerTransition.Running() {
		left, right = 0, sl.chatWidth
	}
	inside := x >= left && x < right && y >= 0 && y < banner.Height
	if !p.bannerInteractive || !p.bannerVisible(sl) || (!inside && !p.bannerFlock.Near(float64(x), float64(y), p.bannerProgress(), sl.chatWidth)) {
		if p.bannerFlock.Leave() {
			return p.bannerMotion.Start()
		}
		return nil
	}
	p.bannerFlock.Point(float64(x), float64(y), click, p.bannerProgress(), sl.chatWidth)
	return p.bannerMotion.Start()
}
