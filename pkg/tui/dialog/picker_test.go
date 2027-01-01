package dialog

import (
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/tui/styles"
)

func TestPickerCoreNavigateRange(t *testing.T) {
	t.Parallel()

	p := newPickerCore(browserPickerLayout, "Search…")
	p.SetSize(100, 22) // maxHeight=15, visLines=3
	require.Equal(t, 3, p.scrollview.VisibleHeight())

	// Layout:
	// row 0: header A
	// row 1: item 0
	// row 2: item 1
	// row 3: header B
	// row 4: item 2
	// row 5: item 3
	// row 6: item 4
	itemRow := []int{1, 2, 4, 5, 6}
	hasHeaderAbove := map[int]bool{1: true, 4: true}
	rangeFor := func() (int, int) {
		row := itemRow[p.selected]
		if hasHeaderAbove[row] {
			return row - 1, row
		}
		return row, row
	}
	p.scrollview.SetContent(nil, 7)

	// Bounds: cannot move above 0.
	assert.False(t, p.navigateRange(-1, len(itemRow), rangeFor))
	assert.Equal(t, 0, p.selected)

	// Move down to item 4 (row 6), scrolling header B (row 3) above the viewport.
	for range 4 {
		require.True(t, p.navigateRange(1, len(itemRow), rangeFor))
	}
	assert.Equal(t, 4, p.selected)
	require.Equal(t, 4, p.scrollview.ScrollOffset(), "visible rows should be 4..6 with header B off-screen")

	// Bounds: cannot move past the last item.
	assert.False(t, p.navigateRange(1, len(itemRow), rangeFor))
	assert.Equal(t, 4, p.selected)

	// Navigate up to item 3 (row 5): already visible, offset stays 4.
	require.True(t, p.navigateRange(-1, len(itemRow), rangeFor))
	assert.Equal(t, 3, p.selected)
	require.Equal(t, 4, p.scrollview.ScrollOffset())

	// Navigate up to item 2 (row 4): item 2 is already in rows 4..6, so offset
	// only moves from 4 to 3 because navigateRange includes header B (row 3).
	require.True(t, p.navigateRange(-1, len(itemRow), rangeFor))
	assert.Equal(t, 2, p.selected)
	assert.Equal(t, 3, p.scrollview.ScrollOffset(), "navigating up to first item of group must reveal its header")

	// Navigate up to item 0 (row 1): header A (row 0) must be revealed.
	require.True(t, p.navigateRange(-1, len(itemRow), rangeFor))
	require.True(t, p.navigateRange(-1, len(itemRow), rangeFor))
	assert.Equal(t, 0, p.selected)
	assert.Equal(t, 0, p.scrollview.ScrollOffset(), "navigating up to first item must reveal top header")
}

func TestPickerCoreNarrowTerminalSizing(t *testing.T) {
	t.Parallel()

	// browserPickerLayout sets FitViewportWidth so narrow terminals shrink below MinWidth.
	browser := newPickerCore(browserPickerLayout, "Search…")
	browser.SetSize(50, 30)
	dialogWidth, _, contentWidth := browser.dialogSize()
	_, col := browser.Position()
	assert.Equal(t, 46, dialogWidth)
	assert.Equal(t, 2, col)
	assert.Less(t, col+pickerContentStartX+browser.regionWidth(contentWidth), 50, "scrollbar must stay inside narrow terminal")

	// Layouts without FitViewportWidth keep clamping at MinWidth.
	fixed := newPickerCore(filePickerLayout, "Search…")
	fixed.SetSize(50, 30)
	fixedWidth, _, _ := fixed.dialogSize()
	assert.Equal(t, filePickerLayout.MinWidth, fixedWidth)
}

func TestPickerCoreClickClockInjection(t *testing.T) {
	t.Parallel()

	p := newPickerCore(browserPickerLayout, "Search…")
	p.SetSize(100, 50)
	p.scrollview.SetContent(nil, 5)

	now := time.Date(2025, 1, 1, 12, 0, 0, 0, time.UTC)
	p.now = func() time.Time { return now }

	dialogRow, _ := p.Position()
	listStartY := dialogRow + browserPickerLayout.ListStartOffset
	clickItem := func(idx int) tea.MouseClickMsg {
		return tea.MouseClickMsg{X: 20, Y: listStartY + idx, Button: tea.MouseLeft}
	}

	// Single click selects item 1.
	doubleClicked, changed := p.handleListClick(clickItem(1), nil)
	assert.False(t, doubleClicked)
	assert.True(t, changed)
	assert.Equal(t, 1, p.selected)

	// Second click within threshold triggers double-click and resets click state.
	now = now.Add(styles.DoubleClickThreshold - time.Millisecond)
	doubleClicked, changed = p.handleListClick(clickItem(1), nil)
	assert.True(t, doubleClicked)
	assert.True(t, changed)
	assert.Equal(t, 1, p.selected)

	// Immediate third click is a fresh single click because state was reset.
	doubleClicked, changed = p.handleListClick(clickItem(1), nil)
	assert.False(t, doubleClicked)
	assert.False(t, changed)

	// Click at or beyond threshold is treated as a fresh single click.
	now = now.Add(styles.DoubleClickThreshold)
	doubleClicked, changed = p.handleListClick(clickItem(1), nil)
	assert.False(t, doubleClicked)
	assert.False(t, changed)
}
