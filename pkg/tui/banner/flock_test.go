package banner

import (
	"image"
	"math"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func paint(f *Flock) string {
	c := NewCanvas("", image.Rect(0, 0, 100, Height), nil)
	f.Paint(c, 1, 100, image.Point{})
	return c.Render()
}

func TestFlockRepelsAndReturns(t *testing.T) {
	const width = 100
	var hover, click Flock
	hover.Point(50, 2, false, 1, width)
	click.Point(50, 2, true, 1, width)
	displacement := func(f *Flock) float64 {
		var total float64
		for _, p := range f.dots {
			total += math.Hypot(p.x, p.y)
		}
		return total
	}
	before := paint(&hover)
	hover.Step(70*time.Millisecond, 1, width)
	click.Step(70*time.Millisecond, 1, width)
	assert.Positive(t, displacement(&hover))
	assert.Greater(t, displacement(&click), displacement(&hover))
	assert.NotEqual(t, before, paint(&hover))
	for _, p := range hover.dots {
		x, y, _ := dustPosition(p.homeX, p.homeY, width, 1)
		if p.x != 0 || p.y != 0 {
			assert.Greater(t, p.x*(float64(x)-hover.pointerX)+p.y*(float64(y)-hover.pointerY), 0.0)
		}
	}
	hover.Leave()
	active := true
	for range 100 {
		active, _ = hover.Step(70*time.Millisecond, 1, width)
	}
	assert.False(t, active)
	assert.Empty(t, hover.dots)
}

func TestFlockDotsFollowWordmark(t *testing.T) {
	const width = 100
	origin := image.Pt(0, 3)
	var f Flock
	assert.Empty(t, slices.Collect(f.Dots(0, width, origin)), "dust in flight is not solid")

	static := slices.Collect(f.Dots(1, width, origin))
	assert.Len(t, static, len(wordmarkDots()))
	left := (width - Width) / 2 * 2
	for _, dot := range static {
		assert.True(t, dot.In(image.Rect(left, 12, left+Width*2, 12+Height*4)), "dot %v outside the wordmark", dot)
	}

	f.Point(50, 2, true, 1, width)
	f.Step(70*time.Millisecond, 1, width)
	assert.NotEqual(t, static, slices.Collect(f.Dots(1, width, origin)), "displacement moves the dots")
}
