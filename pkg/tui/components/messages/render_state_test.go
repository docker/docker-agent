package messages

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDeferredTailState(t *testing.T) {
	t.Parallel()

	d := newDeferredTailState()
	assert.False(t, d.hasDeferredTail())
	assert.Equal(t, -1, d.deferredTailOwner())
	assert.False(t, d.needsDeferredTailMaterialize(100, []int{0, 10}))

	_, merged, ok := d.drainDeferredTail("base")
	assert.False(t, ok)
	assert.Equal(t, "base", merged)

	d.bufferDeferredTail(2, " foo")
	d.bufferDeferredTail(2, " bar")
	assert.True(t, d.hasDeferredTail())
	assert.Equal(t, 2, d.deferredTailOwner())

	// Geometry missing or range reaches tail offset triggers materialization.
	assert.True(t, d.needsDeferredTailMaterialize(5, nil))
	assert.False(t, d.needsDeferredTailMaterialize(20, []int{0, 10, 20}))
	assert.True(t, d.needsDeferredTailMaterialize(21, []int{0, 10, 20}))

	idx, merged, ok := d.drainDeferredTail("hello")
	require.True(t, ok)
	assert.Equal(t, 2, idx)
	assert.Equal(t, "hello foo bar", merged)
	assert.False(t, d.hasDeferredTail())
	assert.Equal(t, -1, d.deferredTailOwner())

	d.bufferDeferredTail(1, "x")
	d.resetDeferredTail()
	assert.False(t, d.hasDeferredTail())
	assert.Equal(t, -1, d.deferredTailOwner())
}

func TestPaletteGenerationsSync(t *testing.T) {
	t.Parallel()

	var p paletteGenerations

	// First sync captures baseline without invalidating.
	themeChanged, changed := p.sync(1, 10)
	assert.False(t, themeChanged)
	assert.False(t, changed)

	// Same values are a no-op.
	themeChanged, changed = p.sync(1, 10)
	assert.False(t, themeChanged)
	assert.False(t, changed)

	// Agent-only change invalidates transcript items without touching tool theme caches.
	themeChanged, changed = p.sync(1, 11)
	assert.False(t, themeChanged)
	assert.True(t, changed)

	// Theme change sets both flags.
	themeChanged, changed = p.sync(2, 11)
	assert.True(t, themeChanged)
	assert.True(t, changed)
}

func TestRenderCacheLineAndSplice(t *testing.T) {
	t.Parallel()

	c := newRenderCache()
	c.lines = []string{"l0", "l1", "l2", "l3"}
	c.lineOffsets = []int{0, 2}
	c.totalHeight = 4
	c.dirty = false

	edit := newInlineEditState()
	edit.msgIndex = 1
	edit.blinkLines = []string{"blink2", "blink3"}

	assert.Empty(t, c.line(-1, &edit))
	assert.Equal(t, "l0", c.line(0, &edit))
	assert.Equal(t, "blink2", c.line(2, &edit))
	assert.Empty(t, c.line(4, &edit))

	// Active segments override flattened lines for the tail range.
	active := &activeTranscriptSegments{
		index:  1,
		start:  2,
		header: []string{"h0"},
		stable: []string{"s0"},
		tail:   []string{"t0"},
	}
	require.True(t, c.replaceTailSegmented(2, active))
	assert.Equal(t, 5, c.totalHeight)
	assert.Equal(t, []string{"l0", "l1"}, c.lines)
	assert.Equal(t, "h0", c.line(2, nil))
	assert.Equal(t, "s0", c.line(3, nil))
	assert.Equal(t, "t0", c.line(4, nil))

	end, flattened := c.flattenActiveSegments(1)
	require.True(t, flattened)
	assert.Equal(t, 5, end)
	assert.Nil(t, c.activeSegments)
	assert.Equal(t, []string{"l0", "l1", "h0", "s0", "t0"}, c.lines)

	// Middle splice replaces [1:3] without disturbing prefix/suffix.
	c.spliceLines(1, 3, []string{"x"}, false)
	assert.Equal(t, []string{"l0", "x", "s0", "t0"}, c.lines)

	// Tail splice replaces in place.
	c.spliceLines(2, 4, []string{"n0", "n1", "n2"}, true)
	assert.Equal(t, []string{"l0", "x", "n0", "n1", "n2"}, c.lines)

	c.reset()
	assert.False(t, c.hasContent())
	assert.True(t, c.dirty)
	assert.Zero(t, c.totalHeight)
}
