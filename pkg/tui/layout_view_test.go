package tui

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/tui/animation"
	"github.com/docker/docker-agent/pkg/tui/internal/resizegrip"
)

func TestViewportLayoutTopMargin(t *testing.T) {
	t.Parallel()

	l := viewportLayout{showTopMargin: false}
	assert.Equal(t, 0, l.topMarginForHeight(40))
	assert.Equal(t, 0, l.topMargin())

	l.showTopMargin = true
	assert.Equal(t, 0, l.topMarginForHeight(24))
	assert.Equal(t, 1, l.topMarginForHeight(25))

	l.topRow = "   \n"
	assert.Equal(t, 1, l.topMargin())
}

func TestViewportLayoutApplyWindowSize(t *testing.T) {
	t.Parallel()

	ar := animation.NewRuntime()
	l := viewportLayout{
		showTopMargin: true,
		composerGrip:  resizegrip.NewReveal(ar),
	}

	// Tall terminal applies a 1-row top margin and subtracts it from height.
	margin := l.applyWindowSize(80, 30)
	assert.Equal(t, 1, margin)
	assert.Equal(t, 80, l.width)
	assert.Equal(t, 29, l.height)
	assert.Equal(t, strings.Repeat(" ", 80)+"\n", l.topRow)
	assert.Equal(t, 1, l.topMargin())

	// Activate grip and verify unchanged dimensions do not reset it.
	_ = l.composerGrip.Set(true, true, false)
	genBefore := l.composerGrip.Generation()
	margin = l.applyWindowSize(80, 30)
	assert.Equal(t, 1, margin)
	assert.Equal(t, genBefore, l.composerGrip.Generation())

	// While dragging, a size change preserves the grip state.
	l.isDragging = true
	_ = l.composerGrip.Set(true, false, true)
	genDragging := l.composerGrip.Generation()
	margin = l.applyWindowSize(100, 24)
	assert.Equal(t, 0, margin)
	assert.Equal(t, 100, l.width)
	assert.Equal(t, 24, l.height)
	assert.Empty(t, l.topRow)
	assert.Equal(t, genDragging, l.composerGrip.Generation())

	// When not dragging, a size change resets the grip.
	l.isDragging = false
	margin = l.applyWindowSize(120, 24)
	assert.Equal(t, 0, margin)
	assert.NotEqual(t, genDragging, l.composerGrip.Generation())
}

func TestViewportLayoutRenderResizeHandleNarrow(t *testing.T) {
	t.Parallel()

	l := viewportLayout{composerGrip: resizegrip.NewReveal(animation.NewRuntime())}
	assert.Empty(t, l.renderResizeHandle(appPaddingHorizontal))
	assert.Empty(t, l.renderResizeHandle(0))
}

func TestRootViewStateCacheLifecycle(t *testing.T) {
	t.Parallel()

	var v rootViewState
	_, valid := v.snapshot()
	assert.False(t, valid)

	frame := tea.NewView("hello")
	frame.WindowTitle = "initial"
	v.store(frame, true)

	snap, valid := v.snapshot()
	require.True(t, valid)
	assert.Equal(t, "hello", snap.Content)
	assert.True(t, v.initialized)
	assert.True(t, v.sensitive)

	v.invalidate()
	assert.False(t, v.valid)
	assert.True(t, v.initialized)
	assert.True(t, v.sensitive)

	v.restore(snap)
	assert.True(t, v.valid)
	assert.Equal(t, "hello", v.cache.Content)

	v.resetForResize()
	assert.False(t, v.valid)
	assert.False(t, v.initialized)
	assert.False(t, v.sensitive)
}

func TestRootViewStateCachedWhileHidden(t *testing.T) {
	t.Parallel()

	failTitle := func() string {
		t.Fatal("windowTitle should not be called")
		return ""
	}
	failWorking := func() bool {
		t.Fatal("working should not be called")
		return false
	}

	t.Run("miss when visible or uninitialized", func(t *testing.T) {
		t.Parallel()

		var v rootViewState
		_, ok := v.cachedWhileHidden(failTitle, failWorking)
		assert.False(t, ok)

		v.paneHidden = true
		_, ok = v.cachedWhileHidden(failTitle, failWorking)
		assert.False(t, ok)

		v.store(tea.NewView("frame"), false)
		v.paneHidden = false
		_, ok = v.cachedWhileHidden(failTitle, failWorking)
		assert.False(t, ok)
	})

	t.Run("purges sensitive cached frame without invoking callbacks", func(t *testing.T) {
		t.Parallel()

		var v rootViewState
		v.store(tea.NewView("secret auth code"), true)
		v.invalidate()
		v.paneHidden = true

		_, ok := v.cachedWhileHidden(failTitle, failWorking)
		assert.False(t, ok)
		assert.Empty(t, v.cache.Content)
		assert.False(t, v.initialized)
		assert.False(t, v.sensitive)
	})

	t.Run("reuses non-sensitive cached frame with refreshed title and progress bar", func(t *testing.T) {
		t.Parallel()

		var v rootViewState
		orig := tea.NewView("cached body")
		orig.WindowTitle = "old title"
		orig.ProgressBar = tea.NewProgressBar(tea.ProgressBarIndeterminate, 0)
		v.store(orig, false)
		v.invalidate()
		v.paneHidden = true

		gotIdle, ok := v.cachedWhileHidden(func() string { return "idle title" }, func() bool { return false })
		require.True(t, ok)
		assert.Equal(t, "cached body", gotIdle.Content)
		assert.Equal(t, "idle title", gotIdle.WindowTitle)
		assert.Nil(t, gotIdle.ProgressBar)

		gotWorking, ok := v.cachedWhileHidden(func() string { return "busy title" }, func() bool { return true })
		require.True(t, ok)
		assert.Equal(t, "cached body", gotWorking.Content)
		assert.Equal(t, "busy title", gotWorking.WindowTitle)
		require.NotNil(t, gotWorking.ProgressBar)
		assert.Equal(t, tea.ProgressBarIndeterminate, gotWorking.ProgressBar.State)

		// Stored cache remains untouched.
		assert.Equal(t, "old title", v.cache.WindowTitle)
	})
}
