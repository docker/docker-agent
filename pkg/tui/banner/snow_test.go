package banner

import (
	"image"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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

	s.Advance(time.Second, area.Size())
	assert.NotEqual(t, first, paintSnow(&s, blankFrame(width, height), viewport, area))
}

func TestSnowPassesBehindWordmark(t *testing.T) {
	t.Parallel()

	const width, height = 60, 20
	behind := image.Rect(10, 7, 50, 13)
	var s Snow
	for range 20 {
		c := NewCanvas(blankFrame(width, height), image.Rect(0, 0, width, height), nil)
		s.Paint(c, image.Rect(0, 0, width, height), behind)
		for y, line := range strings.Split(ansi.Strip(c.Render()), "\n") {
			for x, r := range []rune(line) {
				if image.Pt(x, y).In(behind) {
					assert.Equal(t, ' ', r, "flake in front of wordmark at %d,%d", x, y)
				}
			}
		}
		s.Advance(time.Second/14, image.Pt(width, height))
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
		s.Advance(time.Second/14, image.Pt(width, height))
	}
}

func TestSnowDriftsAtBottom(t *testing.T) {
	t.Parallel()

	size := image.Pt(40, 12)
	var s Snow
	s.Advance(0, size)
	initial := slices.Clone(s.ground)
	for _, depth := range initial {
		assert.Positive(t, depth, "the ground starts covered")
	}

	for range 14 * 600 {
		s.Advance(time.Second/14, size)
	}
	var grown bool
	for x, depth := range s.ground {
		assert.LessOrEqual(t, depth, maxDrift, "column %d", x)
		grown = grown || depth > initial[x]
	}
	assert.True(t, grown, "landed flakes pile up")

	lines := paintSnow(&s, blankFrame(size.X, size.Y), image.Rectangle{Max: size}, image.Rectangle{Max: size})
	assert.NotContains(t, lines[size.Y-1], " ", "the bottom row is snowed in")

	s.Advance(0, size.Add(image.Pt(1, 0)))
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
	base.Advance(time.Second/14, size)
	parallax.Advance(time.Second/14, size)
	assert.Positive(t, parallax.offsetX)
	assert.Less(t, parallax.offsetX, parallax.targetX)

	for range 20 {
		base.Advance(time.Second/14, size)
		parallax.Advance(time.Second/14, size)
	}
	assert.InDelta(t, parallax.targetX, parallax.offsetX, 0.05)
	assert.InDelta(t, parallax.targetY, parallax.offsetY, 0.05)

	cBase := NewCanvas(blankFrame(size.X, size.Y), rect, nil)
	base.Paint(cBase, rect, behind)
	cParallax := NewCanvas(blankFrame(size.X, size.Y), rect, nil)
	parallax.Paint(cParallax, rect, behind)
	assert.NotEqual(t, ansi.Strip(cBase.Render()), ansi.Strip(cParallax.Render()))

	// Parallax flakes still stay behind the wordmark.
	for y, line := range strings.Split(ansi.Strip(cParallax.Render()), "\n") {
		for x, r := range []rune(line) {
			if image.Pt(x, y).In(behind) {
				assert.Equal(t, ' ', r, "flake in front of wordmark at %d,%d", x, y)
			}
		}
	}

	// Leaving relaxes parallax back to center.
	parallax.Leave()
	for range 40 {
		base.Advance(time.Second/14, size)
		parallax.Advance(time.Second/14, size)
	}
	assert.InDelta(t, 0, parallax.offsetX, 0.01)
	assert.InDelta(t, 0, parallax.offsetY, 0.01)
}
