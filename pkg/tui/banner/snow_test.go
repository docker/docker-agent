package banner

import (
	"image"
	"iter"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/tui/styles"
)

func TestSeason(t *testing.T) {
	t.Parallel()

	for date, want := range map[string]bool{
		"2026-11-30": false,
		"2026-12-01": true,
		"2026-12-25": true,
		"2026-12-26": true,
		"2026-12-27": false,
		"2027-01-01": false,
	} {
		day, err := time.Parse(time.DateOnly, date)
		require.NoError(t, err)
		assert.Equal(t, want, Season(day), date)
	}
}

func blankFrame(width, height int) string {
	return strings.TrimSuffix(strings.Repeat(strings.Repeat(" ", width)+"\n", height), "\n")
}

func paintSnow(s *Snow, base string, viewport, area image.Rectangle, masks ...image.Rectangle) []string {
	c := NewCanvas(base, viewport, masks)
	s.Paint(c, area, image.Rectangle{})
	return strings.Split(ansi.Strip(c.Render()), "\n")
}

func TestSnowFallsWithinArea(t *testing.T) {
	t.Parallel()

	const width, height = 60, 20
	viewport := image.Rect(0, 0, width, height)
	area := image.Rect(10, 5, 50, 15)
	var s Snow
	first := paintSnow(&s, blankFrame(width, height), viewport, area)
	var flakes int
	for y, line := range first {
		for x, r := range []rune(line) {
			if r == ' ' {
				continue
			}
			flakes++
			assert.True(t, image.Pt(x, y).In(area), "flake at %d,%d outside area", x, y)
		}
	}
	assert.Positive(t, flakes)

	s.Advance(time.Second, area.Size(), nil)
	assert.NotEqual(t, first, paintSnow(&s, blankFrame(width, height), viewport, area))
}

func assertFarSnowBehind(t *testing.T, c *Canvas, behind image.Rectangle) {
	t.Helper()
	far := styles.EnsureContrast(farSnow, styles.Background)
	for at, ink := range c.cells {
		if at.In(behind) {
			assert.NotEqual(t, far, ink.fg, "far flake in front of wordmark at %v", at)
		}
	}
}

func TestFarSnowPassesBehindWordmark(t *testing.T) {
	t.Parallel()

	const width, height = 60, 20
	behind := image.Rect(10, 7, 50, 13)
	var s Snow
	for range 20 {
		c := NewCanvas(blankFrame(width, height), image.Rect(0, 0, width, height), nil)
		s.Paint(c, image.Rect(0, 0, width, height), behind)
		assertFarSnowBehind(t, c, behind)
		s.Advance(time.Second/14, image.Pt(width, height), nil)
	}
}

func TestSnowStaysBehindTextAndMasks(t *testing.T) {
	t.Parallel()

	const width, height = 40, 12
	text := strings.Repeat("x", width)
	base := strings.TrimSuffix(strings.Repeat(text+"\n", height/2)+blankFrame(width, height/2), "\n")
	mask := image.Rect(0, height/2, width/2, height)
	var s Snow
	for range 20 {
		lines := paintSnow(&s, base, image.Rect(0, 0, width, height), image.Rect(0, 0, width, height), mask)
		for y, line := range lines {
			for x, r := range []rune(line) {
				switch {
				case y < height/2:
					assert.Equal(t, 'x', r, "text at %d,%d replaced", x, y)
				case image.Pt(x, y).In(mask):
					assert.Equal(t, ' ', r, "masked cell %d,%d painted", x, y)
				}
			}
		}
		s.Advance(time.Second/14, image.Pt(width, height), nil)
	}
}

func TestSnowDriftsAtBottom(t *testing.T) {
	t.Parallel()

	size := image.Pt(40, 12)
	var s Snow
	s.Advance(0, size, nil)
	initial := slices.Clone(s.ground)
	for _, depth := range initial {
		assert.Positive(t, depth, "the ground starts covered")
	}

	for range 14 * 600 {
		s.Advance(time.Second/14, size, nil)
	}
	var grown bool
	for x, depth := range s.ground {
		assert.LessOrEqual(t, depth, maxDrift, "column %d", x)
		grown = grown || depth > initial[x]
	}
	assert.True(t, grown, "landed flakes pile up")

	lines := paintSnow(&s, blankFrame(size.X, size.Y), image.Rectangle{Max: size}, image.Rectangle{Max: size})
	assert.NotContains(t, lines[size.Y-1], " ", "the bottom row is snowed in")

	s.Advance(0, size.Add(image.Pt(1, 0)), nil)
	assert.Len(t, s.ground, (size.X+1)*2, "resize starts a fresh drift")
}

func TestSnowFlakesAreSingleDots(t *testing.T) {
	t.Parallel()

	size := image.Pt(80, 24)
	var s Snow
	c := NewCanvas(blankFrame(size.X, size.Y), image.Rectangle{Max: size}, nil)
	s.Paint(c, image.Rectangle{Max: size}, image.Rectangle{})
	for y, line := range strings.Split(ansi.Strip(c.Render()), "\n") {
		for x, r := range []rune(line) {
			if r == ' ' {
				continue
			}
			bits := byte(r - '⠀')
			for dy := range 4 {
				assert.False(t, bits&brailleBits[0][dy] != 0 && bits&brailleBits[1][dy] != 0,
					"side-by-side dots at %d,%d", x, y)
			}
		}
	}
}

func TestSnowParallax(t *testing.T) {
	t.Parallel()

	size := image.Pt(60, 20)
	rect := image.Rectangle{Max: size}
	behind := image.Rect(15, 7, 45, 13)

	var base, parallax Snow
	parallax.Point(0, 0, image.Point{}) // zero size is a no-op
	assert.Zero(t, parallax.targetX)
	assert.Zero(t, parallax.targetY)

	parallax.Point(size.X-1, size.Y-1, size)
	assert.Greater(t, parallax.targetX, 0.9)
	assert.Greater(t, parallax.targetY, 0.9)

	// Smoothly approaches target over ticks without snapping immediately.
	base.Advance(time.Second/14, size, nil)
	parallax.Advance(time.Second/14, size, nil)
	assert.Positive(t, parallax.offsetX)
	assert.Less(t, parallax.offsetX, parallax.targetX)

	for range 20 {
		base.Advance(time.Second/14, size, nil)
		parallax.Advance(time.Second/14, size, nil)
	}
	assert.InDelta(t, parallax.targetX, parallax.offsetX, 0.05)
	assert.InDelta(t, parallax.targetY, parallax.offsetY, 0.05)

	cBase := NewCanvas(blankFrame(size.X, size.Y), rect, nil)
	base.Paint(cBase, rect, behind)
	cParallax := NewCanvas(blankFrame(size.X, size.Y), rect, nil)
	parallax.Paint(cParallax, rect, behind)
	assert.NotEqual(t, ansi.Strip(cBase.Render()), ansi.Strip(cParallax.Render()))

	assertFarSnowBehind(t, cParallax, behind)

	// Leaving relaxes parallax back to center.
	parallax.Leave()
	for range 40 {
		base.Advance(time.Second/14, size, nil)
		parallax.Advance(time.Second/14, size, nil)
	}
	assert.InDelta(t, 0, parallax.offsetX, 0.01)
	assert.InDelta(t, 0, parallax.offsetY, 0.01)
}

// bar is a solid run of dots, like the top of a letter.
func bar(minX, maxX, y int) iter.Seq[image.Point] {
	return func(yield func(image.Point) bool) {
		for x := minX; x < maxX; x++ {
			if !yield(image.Pt(x, y)) {
				return
			}
		}
	}
}

func TestSnowCapsObstacles(t *testing.T) {
	t.Parallel()

	size := image.Pt(40, 12)
	const minX, maxX, top = 20, 60, 24
	var s Snow
	for range 14 * 120 {
		s.Advance(time.Second/14, size, bar(minX, maxX, top))
	}
	require.NotEmpty(t, s.grains)
	depth := map[int]int{}
	for _, g := range s.grains {
		assert.Zero(t, g.vy, "capped snow is at rest")
		assert.Less(t, int(g.y), top, "snow rests on top of the obstacle")
		assert.GreaterOrEqual(t, int(g.y), top-maxCap)
		assert.True(t, g.x >= minX && g.x < maxX, "snow at column %d is off the obstacle", g.x)
		depth[g.x]++
	}
	for x, d := range depth {
		assert.LessOrEqual(t, d, maxCap, "column %d", x)
	}

	// Near flakes stop at the cap instead of passing through the obstacle.
	near := styles.EnsureContrast(nearSnow, styles.Background)
	c := NewCanvas(blankFrame(size.X, size.Y), image.Rectangle{Max: size}, nil)
	s.Paint(c, image.Rectangle{Max: size}, image.Rectangle{})
	for at, ink := range c.cells {
		if at.X*2 >= minX+2 && at.X*2+1 < maxX-2 && at.Y > top/4 && at.Y < size.Y-2 {
			assert.NotEqual(t, near, ink.fg, "near flake below the obstacle at %v", at)
		}
	}
}

// letterO is a hollow box like a letter with a counter.
func letterO(minX, maxX, top, bottom int) iter.Seq[image.Point] {
	return func(yield func(image.Point) bool) {
		for y := top; y <= bottom; y++ {
			for x := minX; x < maxX; x++ {
				edge := y == top || y == bottom || x == minX || x == maxX-1
				if edge && !yield(image.Pt(x, y)) {
					return
				}
			}
		}
	}
}

func TestSnowStaysOnTopOfObstacles(t *testing.T) {
	t.Parallel()

	size := image.Pt(40, 12)
	shape := letterO(20, 60, 26, 36)
	var s Snow
	for range 14 * 120 {
		s.Advance(time.Second/14, size, shape)
	}
	require.NotEmpty(t, s.grains)
	for _, g := range s.grains {
		if g.behind {
			continue
		}
		assert.Less(t, int(g.y), 26, "snow sits on top of the obstacle")
		assert.GreaterOrEqual(t, int(g.y), 26-maxCap, "snow rests on the obstacle")
	}
}

func TestSnowBridgesNarrowGaps(t *testing.T) {
	t.Parallel()

	letters := func(gap int) iter.Seq[image.Point] {
		return func(yield func(image.Point) bool) {
			for pt := range bar(20, 38, 24) {
				if !yield(pt) {
					return
				}
			}
			for pt := range bar(38+gap, 70, 24) {
				if !yield(pt) {
					return
				}
			}
		}
	}
	size := image.Pt(40, 12)
	var s Snow
	s.Advance(0, size, letters(bridgeSpan))
	for x := 38; x < 38+bridgeSpan; x++ {
		assert.Equal(t, 24, s.surface[x], "narrow gap at column %d is bridged", x)
	}
	s.Advance(0, size, letters(bridgeSpan*3))
	assert.Equal(t, size.Y*4, s.surface[38+bridgeSpan*3/2], "wide gaps stay open")
}

func TestSnowReactsToMovingObstacle(t *testing.T) {
	t.Parallel()

	size := image.Pt(40, 12)
	const minX, maxX, top = 20, 60, 24
	var s Snow
	for range 14 * 60 {
		s.Advance(time.Second/14, size, bar(minX, maxX, top))
	}
	require.NotEmpty(t, s.grains)
	columns := func() []int {
		var xs []int
		for _, g := range s.grains {
			xs = append(xs, g.x)
		}
		slices.Sort(xs)
		return xs
	}
	before := columns()

	s.Advance(time.Second/14, size, bar(minX, maxX, top-1))
	assert.Equal(t, before, columns(), "lifted snow stays in its column")
	for _, g := range s.grains {
		assert.Less(t, int(g.y), top-1, "rising obstacle lifts snow")
	}

	settled := func() (total int) {
		for _, d := range s.ground {
			total += d
		}
		return total
	}
	ground := settled()
	for range 14 * 2 {
		s.Advance(time.Second/14, size, nil)
	}
	assert.Empty(t, s.grains, "snow tumbles off when its support moves away")
	assert.Greater(t, settled(), ground, "fallen snow joins the drift")

	for range 14 * 60 {
		s.Advance(time.Second/14, size, bar(minX, maxX, top))
	}
	require.NotEmpty(t, s.grains)
	ledge := func(yield func(image.Point) bool) {
		for pt := range bar(minX, maxX, top+8) {
			if !yield(pt) {
				return
			}
		}
		for pt := range bar(minX, maxX, top-16) {
			if !yield(pt) {
				return
			}
		}
	}
	s.Advance(time.Second/14, size, ledge)
	for _, g := range s.grains {
		assert.True(t, g.behind, "snow an obstacle slid over drops behind it")
	}
	for range 14 * 2 {
		s.Advance(time.Second/14, size, ledge)
	}
	for _, g := range s.grains {
		assert.Less(t, int(g.y), top-16, "snow never rests under an obstacle")
	}
}

func TestSnowDriftKeepsChanging(t *testing.T) {
	t.Parallel()

	size := image.Pt(60, 12)
	var s Snow
	profile := func() []int { return slices.Clone(s.ground) }
	for range 14 * 60 * 20 {
		s.Advance(time.Second/14, size, nil)
	}
	early := profile()
	for range 14 * 60 * 5 {
		s.Advance(time.Second/14, size, nil)
	}
	late := profile()
	for _, ground := range [][]int{early, late} {
		assert.GreaterOrEqual(t, slices.Max(ground)-slices.Min(ground), 3, "the drift never levels off")
	}
	assert.NotEqual(t, early, late, "the dunes keep moving")
}
