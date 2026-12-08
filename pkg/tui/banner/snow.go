package banner

import (
	"image"
	"image/color"
	"iter"
	"math"
	"slices"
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
	// Snow above the dune envelope melts one dot per column per interval.
	meltInterval = 0.5
	// Max parallax shift in braille dots at pane edges; near shifts more than far for depth.
	nearParallaxX  = 14.0
	nearParallaxY  = 8.0
	farParallaxX   = 4.0
	farParallaxY   = 2.0
	parallaxSmooth = 6.0
	// Loose snow resting on obstacles, in dots and seconds.
	grainGravity  = 90.0
	grainTerminal = 24.0
	maxGrains     = 2000
	maxCap        = 4
	// Snow bridges gaps in an obstacle up to this many dots wide.
	bridgeSpan   = 4
	maxGrainStep = 1.0 / 60
)

var (
	nearSnow = lipgloss.Color("#F4F8FF")
	farSnow  = lipgloss.Color("#9FB4D0")
)

// Season reports whether the banner snows: December through Boxing Day.
func Season(now time.Time) bool {
	return now.Month() == time.December && now.Day() <= 26
}

// Snow is a flake field over a pane that piles into a drift along its bottom
// and onto the top of obstacles such as the wordmark. Flake positions derive
// from elapsed time; the drift, the snow on obstacles and parallax carry state.
type Snow struct {
	elapsed          time.Duration
	size             image.Point
	targetX, targetY float64
	offsetX, offsetY float64
	// ground holds settled dots per dot column.
	ground []int
	thaw   float64
	// grains is snow resting on, or tumbling off, obstacles.
	grains []grain
	// surface is each column's obstacle top, h when clear.
	surface, tops []int
	// grid marks grains on top of obstacles; roof is each column's highest
	// surface or grain.
	grid []cell
	roof []int
}

type grain struct {
	x     int
	y, vy float64
	// behind grains fell below a surface and pass behind obstacles to the drift.
	behind bool
}

type cell byte

const (
	empty cell = iota
	solid
	snowed
	drift
)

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

// Advance moves the snowfall forward over a pane of size cells. Near flakes
// land on top of obstacles (pane-relative dots); snow whose support moves
// away tumbles down behind them. A new size starts a fresh drift.
func (s *Snow) Advance(d time.Duration, size image.Point, obstacles iter.Seq[image.Point]) {
	if size != s.size {
		s.reset(size)
	}
	dt := d.Seconds()
	if dt > 0 {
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
	s.place(obstacles)
	for remaining := min(dt, 0.15); remaining > 0; {
		step := min(remaining, maxGrainStep)
		remaining -= step
		s.tumble(step)
	}
	s.melt(dt)
	s.raiseRoof()
	for i := range flakeCount(size) {
		f := newFlake(i, w, h)
		lap0, lap1 := math.Floor(f.fall(t0)/float64(h)), math.Floor(f.fall(t1)/float64(h))
		x := wrap(f.driftX(t1), w)
		y0, y1 := wrap(f.fall(t0), h), wrap(f.fall(t1), h)
		switch {
		case !f.near:
			if lap1 > lap0 {
				s.settle(x)
			}
		case lap1 == lap0 && y0 < s.roof[x] && y1 >= s.roof[x]:
			s.perch(x)
		case lap1 > lap0 && s.roof[x] == h:
			s.settle(x)
		}
	}
}

func (s *Snow) reset(size image.Point) {
	w, h := max(0, size.X*2), max(0, size.Y*4)
	*s = Snow{
		elapsed: s.elapsed,
		size:    size,
		targetX: s.targetX, targetY: s.targetY,
		offsetX: s.offsetX, offsetY: s.offsetY,
		ground:  make([]int, w),
		surface: make([]int, w),
		tops:    make([]int, w),
		grid:    make([]cell, w*h),
		roof:    make([]int, w),
	}
	for x := range s.ground {
		s.ground[x] = max(1, driftCap(x, s.elapsed.Seconds())-2)
	}
}

// driftCap is a dune envelope of two waves travelling against each other, so
// the full drift keeps reshaping instead of levelling off.
func driftCap(x int, t float64) int {
	v := 4.5 + 2.2*math.Sin(float64(x)/13+t*0.035) + 1.3*math.Sin(float64(x)/5.3-t*0.08)
	return max(1, min(maxDrift, int(math.Round(v))))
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
	if s.ground[x] < driftCap(x, s.elapsed.Seconds()) {
		s.ground[x]++
	}
}

func (s *Snow) melt(dt float64) {
	s.thaw += dt
	for ; s.thaw >= meltInterval; s.thaw -= meltInterval {
		t := s.elapsed.Seconds()
		for x, depth := range s.ground {
			if depth > driftCap(x, t) {
				s.ground[x]--
			}
		}
	}
}

// at reports what a grain at x, y meets; grains behind obstacles only meet the drift.
func (s *Snow) at(x, y int, behind bool) cell {
	w := s.size.X * 2
	switch {
	case x < 0 || x >= w:
		return solid
	case y >= s.size.Y*4-s.ground[x]:
		return drift
	case behind || y < 0:
		return empty
	case y >= s.surface[x]:
		return solid
	}
	return s.grid[y*w+x]
}

func (s *Snow) mark(x, y int, c cell) {
	if w := s.size.X * 2; x >= 0 && x < w && y >= 0 && y < s.size.Y*4 {
		s.grid[y*w+x] = c
	}
}

// place records this frame's obstacle tops. Snow an obstacle rose into rides
// up on top; snow it slid over drops behind it.
func (s *Snow) place(obstacles iter.Seq[image.Point]) {
	w, h := s.size.X*2, s.size.Y*4
	for x := range s.tops {
		s.tops[x] = h
	}
	if obstacles != nil {
		for pt := range obstacles {
			if pt.X < 0 || pt.X >= w || pt.Y < 0 || pt.Y >= h {
				continue
			}
			s.tops[pt.X] = min(s.tops[pt.X], pt.Y)
		}
	}
	// Narrow gaps are bridged at the lower of their two sides.
	for x, top := range s.tops {
		left := slices.Min(s.tops[max(0, x-bridgeSpan) : x+1])
		right := slices.Min(s.tops[x:min(w, x+bridgeSpan+1)])
		s.surface[x] = min(top, max(left, right))
	}
	clear(s.grid)
	kept := s.grains[:0]
	for _, g := range s.grains {
		y := int(g.y)
		if !g.behind && y >= s.surface[g.x] {
			// Small shifts lift snow; larger ones mean the obstacle slid over it.
			if y-s.surface[g.x] < 4 {
				y, g.vy = s.surface[g.x]-1, 0
			} else {
				g.behind = true
			}
		}
		if !g.behind {
			for y >= 0 && s.at(g.x, y, false) == snowed {
				y--
			}
			if y < 0 {
				continue
			}
			s.mark(g.x, y, snowed)
			if y != int(g.y) {
				g.y = float64(y)
			}
		}
		kept = append(kept, g)
	}
	s.grains = kept
}

// tumble steps loose snow: unsupported grains fall, grains on snow slide off
// slopes steeper than 45°, and grains reaching the drift join it.
func (s *Snow) tumble(dt float64) {
	slices.SortFunc(s.grains, func(a, b grain) int { return int(b.y) - int(a.y) })
	kept := s.grains[:0]
	for _, g := range s.grains {
		x, y := g.x, int(g.y)
		if !g.behind {
			s.mark(x, y, empty)
		}
		switch s.at(x, y+1, g.behind) {
		case drift:
			s.settle(x)
			continue
		case empty:
			g.vy = min(g.vy+grainGravity*dt, grainTerminal)
			to := g.y + g.vy*dt
			for cy := y + 1; cy <= int(to); cy++ {
				if s.at(x, cy, g.behind) != empty {
					to, g.vy = float64(cy-1), 0
					break
				}
			}
			if s.at(x, int(to)+1, g.behind) == drift {
				s.settle(x)
				continue
			}
			g.y = to
		case snowed:
			g.vy, g.y = 0, float64(y)
			dir := 1 - 2*int(dustHash(x, y+int(s.elapsed/time.Millisecond))&1)
			for _, dx := range []int{dir, -dir} {
				if s.at(x+dx, y, false) == empty && s.at(x+dx, y+1, false) == empty {
					g.x, g.y = x+dx, float64(y+1)
					break
				}
			}
			// Snow piled past the cap blows away.
			if g.x == x && s.at(x, y+maxCap, false) == snowed {
				continue
			}
		default:
			g.vy, g.y = 0, float64(y)
		}
		if !g.behind {
			s.mark(g.x, int(g.y), snowed)
		}
		kept = append(kept, g)
	}
	s.grains = kept
}

func (s *Snow) raiseRoof() {
	w := s.size.X * 2
	for x := range w {
		s.roof[x] = s.surface[x]
		for y := range s.surface[x] {
			if s.grid[y*w+x] != empty {
				s.roof[x] = y
				break
			}
		}
	}
}

// perch rests a flake on top of column x's obstacle, unless its cap is full.
func (s *Snow) perch(x int) {
	y := s.roof[x] - 1
	if y < 0 || len(s.grains) >= maxGrains || s.at(x, y+maxCap, false) == snowed {
		return
	}
	s.grains = append(s.grains, grain{x: x, y: float64(y)})
	s.mark(x, y, snowed)
	s.roof[x] = y
}

// Paint draws flakes, snow on obstacles and the drift over area (terminal
// cells). Far flakes pass behind the behind rectangle; near flakes are
// brighter and faster and stop at obstacles.
func (s *Snow) Paint(c *Canvas, area, behind image.Rectangle) {
	w, h := area.Dx()*2, area.Dy()*4
	if w <= 0 || h <= 0 {
		return
	}
	near := styles.EnsureContrast(nearSnow, styles.Background)
	far := styles.EnsureContrast(farSnow, styles.Background)
	origin := image.Pt(area.Min.X*2, area.Min.Y*4)
	dot := func(x, y int, fg color.Color) {
		px, py := origin.X+x, origin.Y+y
		if !image.Pt(px/2, py/4).In(behind) {
			c.Dot(px, py, fg)
		}
	}
	ground, roof, grains := s.ground, s.roof, s.grains
	if area.Size() != s.size {
		ground, roof, grains = nil, nil, nil
	}
	for _, g := range grains {
		if g.behind {
			dot(g.x, int(g.y), near)
		} else {
			c.Cover(origin.X+g.x, origin.Y+int(g.y), near)
		}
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
			if len(roof) > 0 && f.near && wrap(f.fall(t), h) >= roof[wrap(f.driftX(t), w)] {
				continue
			}
			x, y := wrap(f.driftX(t)+dx, w), wrap(f.fall(t)+dy, h)
			if len(ground) > 0 && y >= h-ground[x] {
				continue
			}
			if f.near {
				c.Dot(origin.X+x, origin.Y+y, fg)
			} else {
				dot(x, y, fg)
			}
		}
	}
}

func wrap(v float64, n int) int {
	return (int(math.Floor(v))%n + n) % n
}
