package chat

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/docker/docker-agent/pkg/tui/components/sidebar"
)

func TestSidebarResizeZeroValue(t *testing.T) {
	t.Parallel()

	var r sidebarResize
	assert.False(t, r.isDragging())
	assert.Zero(t, r.generation())
	assert.Zero(t, r.clippedChatColumns())
	assert.Equal(t, 36, r.previewWidth(36))
	assert.False(t, r.cancel())
	r.resetGrip()
}

func TestSidebarResizeDragMotionAndDropWidth(t *testing.T) {
	t.Parallel()

	clamp := func(width, innerWidth int) int {
		return max(sidebar.MinWidth, min(width, innerWidth/2))
	}

	t.Run("right docked threshold, clamping, and collapse", func(t *testing.T) {
		sl := sidebarLayout{mode: sidebarVertical, sidebarOnLeft: false, innerWidth: 120}
		var r sidebarResize
		r.start(90, 30)
		assert.True(t, r.isDragging())

		// Movement below dragThreshold is ignored.
		assert.Equal(t, 30, r.dropWidth(90-(dragThreshold-1), sl, clamp))
		assert.False(t, r.dragMotion(90-(dragThreshold-1), sl, clamp))
		assert.Equal(t, 30, r.previewWidth(25))

		// Crossing dragThreshold widens the right-docked sidebar when dragging left.
		assert.True(t, r.dragMotion(90-dragThreshold, sl, clamp))
		assert.Equal(t, 30+dragThreshold, r.previewWidth(25))
		assert.Equal(t, dragThreshold, r.clippedChatColumns())

		// Once moved, returning within dragThreshold of startX still tracks the delta.
		assert.True(t, r.dragMotion(89, sl, clamp))
		assert.Equal(t, 31, r.previewWidth(25))
		assert.Equal(t, 31, r.dropWidth(89, sl, clamp))

		// Dragging past max width clamps to innerWidth/2; repeated motion at cap returns false.
		assert.True(t, r.dragMotion(0, sl, clamp))
		assert.Equal(t, 60, r.previewWidth(25))
		assert.False(t, r.dragMotion(-10, sl, clamp))

		// Dragging below MinWidth keeps preview at MinWidth but dropWidth signals collapse (0).
		assert.True(t, r.dragMotion(120, sl, clamp))
		assert.Equal(t, sidebar.MinWidth, r.previewWidth(25))
		assert.Equal(t, 0, r.clippedChatColumns())
		assert.Equal(t, 0, r.dropWidth(120, sl, clamp))
	})

	t.Run("left docked widens when dragging right", func(t *testing.T) {
		sl := sidebarLayout{mode: sidebarVertical, sidebarOnLeft: true, innerWidth: 120}
		var r sidebarResize
		r.start(30, 30)

		assert.True(t, r.dragMotion(40, sl, clamp))
		assert.Equal(t, 40, r.previewWidth(25))
		assert.Equal(t, 10, r.clippedChatColumns())

		// Dragging left past MinWidth collapses on drop.
		assert.Equal(t, 0, r.dropWidth(0, sl, clamp))
	})
}

func TestSidebarResizeFinishAndCancel(t *testing.T) {
	t.Parallel()

	var r sidebarResize
	r.start(80, 32)

	assert.False(t, r.finish(32), "dropping at start width reports no change")
	assert.False(t, r.isDragging())
	assert.Equal(t, 28, r.previewWidth(28))

	r.start(80, 32)
	assert.True(t, r.finish(44), "dropping at a new width reports change")
	assert.False(t, r.isDragging())

	r.start(80, 32)
	assert.True(t, r.cancel())
	assert.False(t, r.isDragging())
	assert.False(t, r.cancel(), "second cancel is a no-op")
}
