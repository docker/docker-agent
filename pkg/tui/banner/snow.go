package banner

import (
	"image"
	"image/color"
	"math"
	"time"

	"charm.land/lipgloss/v2"

	"github.com/docker/docker-agent/pkg/tui/styles"
)

const (
	// One flake per this many cells.
	snowDensity = 12
	snowSeed    = 0x5eed
	// Drift height cap in braille dots (two rows).
	maxDrift = 8
	// Max parallax shift in braille dots at pane edges; near shifts more than far for depth.
	nearParallaxX  = 14.0
	nearParallaxY  = 8.0
	farParallaxX   = 4.0
	farParallaxY   = 2.0
	parallaxSmooth = 6.0
)

var (
	nearSnow = lipgloss.Color("#F4F8FF")
	farSnow  = lipgloss.Color("#9FB4D0")
)

// Season reports whether the banner snows: December through Boxing Day.
func Season(now time.Time) bool {
	return now.Month() == time.December && now.Day() <= 26
}

// Snow is a flake field over a pane that piles into a drift along its bottom.
// Flake positions derive from elapsed time; only the drift and parallax carry state.
type Snow struct {
	elapsed          time.Duration
	size             image.Point
	targetX, targetY float64
	offsetX, offsetY float64
	// ground holds settled dots per dot column.
	ground []int
}

// Point steers the parallax camera toward a pane-relative cell position.
func (s *Snow) Point(x, y int, size image.Point) {
	if size.X <= 0 || size.Y <= 0 {
		return
	}
	nx := (float64(x)+0.5)/float64(size.X)*2 - 1
	ny := (float64(y)+0.5)/float64(size.Y)*2 - 1
	s.targetX = max(-1, min(1, nx))
	s.targetY = max(-1, min(1, ny))
}

// Leave relaxes the parallax camera back to center.
func (s *Snow) Leave() {
	s.targetX = 0
	s.targetY = 0
}

type flake struct {
	x0, y0, speed, sway, freq, phase float64
	near                             bool
}

func newFlake(i, w, h int) flake {
	hash := dustHash(i, snowSeed)
	f := flake{
		near:  hash%3 == 0,
		speed: 2.5 + float64((hash>>4)%5),
		sway:  0.6 + float64((hash>>8)%4)*0.4,
		freq:  0.5 + float64((hash>>12)%8)*0.1,
		phase: float64((hash>>16)%628) * 0.01,
		x0:    float64(dustHash(i, snowSeed+1) % uint32(w)), //nolint:gosec // w is a positive pane width.
		y0:    float64(dustHash(i, snowSeed+2) % uint32(h)), //nolint:gosec // h is a positive pane height.
	}
	if f.near {
		f.speed = 8 + float64((hash>>4)%6)
	}
	return f
}

func (f flake) driftX(t float64) float64 { return f.x0 + f.sway*math.Sin(f.freq*t+f.phase) }

// fall is the unwrapped fall distance; each wrap past the bottom is a landing.
func (f flake) fall(t float64) float64 { return f.y0 + f.speed*t }

func flakeCount(size image.Point) int { return size.X * size.Y / snowDensity }

// Advance moves the snowfall forward over a pane of size cells, settling
// landed flakes into the drift. A new size starts a fresh drift.
func (s *Snow) Advance(d time.Duration, size image.Point) {
	if size != s.size {
		s.size = size
		s.ground = initialDrift(size.X * 2)
	}
	if dt := d.Seconds(); dt > 0 {
		alpha := 1 - math.Exp(-parallaxSmooth*dt)
		s.offsetX += (s.targetX - s.offsetX) * alpha
		s.offsetY += (s.targetY - s.offsetY) * alpha
	}
	t0 := s.elapsed.Seconds()
	s.elapsed += d
	t1 := s.elapsed.Seconds()
	w, h := size.X*2, size.Y*4
	if w <= 0 || h <= 0 {
		return
	}
	for i := range flakeCount(size) {
		f := newFlake(i, w, h)
		if math.Floor(f.fall(t1)/float64(h)) > math.Floor(f.fall(t0)/float64(h)) {
			s.settle(wrap(f.driftX(t1), w))
		}
	}
}

// initialDrift starts with a low rolling bank so the ground is never bare.
func initialDrift(w int) []int {
	ground := make([]int, max(0, w))
	for x := range ground {
		ground[x] = 3 + int(math.Round(1.2*math.Sin(float64(x)/11)+0.8*math.Sin(float64(x)/4.3)))
	}
	return ground
}

// settle rolls a flake toward lower neighbors so the drift stays smooth.
func (s *Snow) settle(x int) {
	for range 4 {
		next := x
		if x > 0 && s.ground[x-1] < s.ground[next] {
			next = x - 1
		}
		if x+1 < len(s.ground) && s.ground[x+1] < s.ground[next] {
			next = x + 1
		}
		if next == x {
			break
		}
		x = next
	}
	if s.ground[x] < maxDrift {
		s.ground[x]++
	}
}

// Paint draws flakes and the drift over area (terminal cells), passing behind
// the behind rectangle. Near flakes are brighter and faster than far ones.
func (s *Snow) Paint(c *Canvas, area, behind image.Rectangle) {
	w, h := area.Dx()*2, area.Dy()*4
	if w <= 0 || h <= 0 {
		return
	}
	near := styles.EnsureContrast(nearSnow, styles.Background)
	far := styles.EnsureContrast(farSnow, styles.Background)
	dot := func(x, y int, fg color.Color) {
		px, py := area.Min.X*2+x, area.Min.Y*4+y
		if !image.Pt(px/2, py/4).In(behind) {
			c.Dot(px, py, fg)
		}
	}
	ground := s.ground
	if area.Size() != s.size {
		ground = nil
	}
	// The drift and near flakes paint first so their color wins shared cells.
	for x, depth := range ground {
		for k := range depth {
			dot(x, h-1-k, near)
		}
	}
	t := s.elapsed.Seconds()
	for _, layerNear := range []bool{true, false} {
		fg := far
		dx, dy := -s.offsetX*farParallaxX, -s.offsetY*farParallaxY
		if layerNear {
			fg = near
			dx, dy = -s.offsetX*nearParallaxX, -s.offsetY*nearParallaxY
		}
		for i := range flakeCount(area.Size()) {
			f := newFlake(i, w, h)
			if f.near != layerNear {
				continue
			}
			x, y := wrap(f.driftX(t)+dx, w), wrap(f.fall(t)+dy, h)
			if len(ground) > 0 && y >= h-ground[x] {
				continue
			}
			dot(x, y, fg)
		}
	}
}

func wrap(v float64, n int) int {
	return (int(math.Floor(v))%n + n) % n
}
