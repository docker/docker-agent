package messages

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDeferredTailStateLifecycle(t *testing.T) {
	t.Parallel()

	d := newDeferredTailState()
	assert.Equal(t, -1, d.index)
	assert.False(t, d.pending())
	assert.False(t, d.needsFlushFor(0))
	assert.False(t, d.needsFlushFor(3))

	idx, chunks, ok := d.take(5)
	assert.False(t, ok)
	assert.Equal(t, -1, idx)
	assert.Nil(t, chunks)

	d.append(2, "hello ")
	d.append(2, "λ界")
	assert.True(t, d.pending())
	assert.False(t, d.needsFlushFor(2))
	assert.True(t, d.needsFlushFor(3))

	// Out-of-bounds take rejects and preserves buffered state.
	idx, chunks, ok = d.take(2)
	assert.False(t, ok)
	assert.Equal(t, -1, idx)
	assert.Nil(t, chunks)
	assert.True(t, d.pending())
	assert.Equal(t, 2, d.index)

	idx, chunks, ok = d.take(3)
	require.True(t, ok)
	assert.Equal(t, 2, idx)
	assert.Equal(t, []string{"hello ", "λ界"}, chunks)
	assert.Equal(t, "prefix: hello λ界", appendDeferredChunks("prefix: ", chunks))

	// Drained state resets cleanly.
	assert.Equal(t, -1, d.index)
	assert.False(t, d.pending())
	assert.Nil(t, d.chunks)
}

func TestDeferredTailStateShouldMaterializeForRange(t *testing.T) {
	t.Parallel()

	d := newDeferredTailState()
	assert.False(t, d.shouldMaterializeForRange(100, []int{0, 10, 20}))

	d.append(2, "chunk")
	assert.True(t, d.shouldMaterializeForRange(0, nil), "missing offsets materialize conservatively")
	assert.True(t, d.shouldMaterializeForRange(0, []int{0, 10}), "short offsets materialize conservatively")
	assert.False(t, d.shouldMaterializeForRange(19, []int{0, 10, 20}))
	assert.False(t, d.shouldMaterializeForRange(20, []int{0, 10, 20}))
	assert.True(t, d.shouldMaterializeForRange(21, []int{0, 10, 20}))

	d.index = -1
	assert.True(t, d.shouldMaterializeForRange(0, []int{0, 10, 20}), "negative index materializes conservatively")
}

func TestPaletteGenerationsSync(t *testing.T) {
	t.Parallel()

	var p paletteGenerations

	// First call captures the baseline without triggering invalidation.
	themeChanged, paletteChanged := p.sync(1, 10)
	assert.False(t, themeChanged)
	assert.False(t, paletteChanged)
	assert.True(t, p.captured)

	// Unchanged generations are a no-op.
	themeChanged, paletteChanged = p.sync(1, 10)
	assert.False(t, themeChanged)
	assert.False(t, paletteChanged)

	// Agent color change alone invalidates cached renders but not theme caches.
	themeChanged, paletteChanged = p.sync(1, 11)
	assert.False(t, themeChanged)
	assert.True(t, paletteChanged)

	// Theme change alone invalidates both.
	themeChanged, paletteChanged = p.sync(2, 11)
	assert.True(t, themeChanged)
	assert.True(t, paletteChanged)

	// Simultaneous theme and agent changes invalidate both.
	themeChanged, paletteChanged = p.sync(3, 12)
	assert.True(t, themeChanged)
	assert.True(t, paletteChanged)

	// Subsequent call at the synced generations is a no-op again.
	themeChanged, paletteChanged = p.sync(3, 12)
	assert.False(t, themeChanged)
	assert.False(t, paletteChanged)
}
