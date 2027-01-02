package dialog

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func makeDirEntries(n int) []dirEntry {
	entries := make([]dirEntry, n)
	for i := range n {
		path := fmt.Sprintf("/dir/%02d", i)
		entries[i] = dirEntry{name: path, path: path, kind: entryDir}
	}
	return entries
}

func makeContentLines(n int) []string {
	lines := make([]string, n)
	for i := range n {
		lines[i] = fmt.Sprintf("line %02d", i)
	}
	return lines
}

func TestDirSectionListSetEntriesClampsAndPreservesScroll(t *testing.T) {
	t.Parallel()

	sec := newDirSectionList()
	sec.SetSize(40, 5)
	sec.SetEntries(makeDirEntries(15))
	sec.SetContent(makeContentLines(15))
	sec.Select(10)
	sec.Scrollview().SetScrollOffset(4)

	// Shrinking clamps selection to the last valid index and preserves scroll.
	sec.SetEntries(makeDirEntries(6))
	assert.Equal(t, 5, sec.SelectedIndex())
	assert.Equal(t, 4, sec.Scrollview().ScrollOffset())

	// Empty list clamps selection to 0.
	sec.SetEntries(nil)
	assert.Equal(t, 0, sec.SelectedIndex())
	assert.Equal(t, 0, sec.Len())
	_, ok := sec.SelectedEntry()
	assert.False(t, ok)
}

func TestDirSectionListSetEntriesPreservePath(t *testing.T) {
	t.Parallel()

	sec := newDirSectionList()
	sec.SetEntries([]dirEntry{
		{name: "/a", path: "/a", kind: entryPinnedDir},
		{name: "/b", path: "/b", kind: entryPinnedDir},
		{name: "/c", path: "/c", kind: entryPinnedDir},
	})
	sec.Select(1)

	// Reordering/inserting keeps selection on "/b".
	sec.SetEntriesPreservePath([]dirEntry{
		{name: "/x", path: "/x", kind: entryPinnedDir},
		{name: "/c", path: "/c", kind: entryPinnedDir},
		{name: "/b", path: "/b", kind: entryPinnedDir},
		{name: "/a", path: "/a", kind: entryPinnedDir},
	})
	assert.Equal(t, 2, sec.SelectedIndex())
	entry, ok := sec.SelectedEntry()
	require.True(t, ok)
	assert.Equal(t, "/b", entry.path)

	// Removing the previously selected path clamps to the new length.
	sec.SetEntriesPreservePath([]dirEntry{
		{name: "/x", path: "/x", kind: entryPinnedDir},
	})
	assert.Equal(t, 0, sec.SelectedIndex())
}

func TestDirSectionListResetAndFilteredEntries(t *testing.T) {
	t.Parallel()

	sec := newDirSectionList()
	sec.SetSize(40, 4)
	entries := makeDirEntries(10)
	sec.SetEntries(entries)
	sec.SetContent(makeContentLines(10))
	sec.Select(7)
	sec.Scrollview().SetScrollOffset(4)

	// ResetEntries resets both selection and scroll offset.
	sec.ResetEntries(entries)
	assert.Equal(t, 0, sec.SelectedIndex())
	assert.Equal(t, 0, sec.Scrollview().ScrollOffset())

	// SetFilteredEntries preserves in-bounds selection but resets scroll.
	sec.Select(2)
	sec.Scrollview().SetScrollOffset(3)
	sec.SetFilteredEntries(entries[:5])
	assert.Equal(t, 2, sec.SelectedIndex())
	assert.Equal(t, 0, sec.Scrollview().ScrollOffset())

	// SetFilteredEntries resets out-of-bounds selection to 0 and resets scroll.
	sec.Select(4)
	sec.Scrollview().SetScrollOffset(2)
	sec.SetFilteredEntries(entries[:2])
	assert.Equal(t, 0, sec.SelectedIndex())
	assert.Equal(t, 0, sec.Scrollview().ScrollOffset())
}

func TestDirSectionListNavigationAndPaging(t *testing.T) {
	t.Parallel()

	sec := newDirSectionList()
	sec.SetSize(40, 4)

	// Navigation on an empty list is a safe no-op.
	sec.MoveUp()
	sec.MoveDown()
	sec.PageUp(4)
	sec.PageDown(4)
	assert.Equal(t, 0, sec.SelectedIndex())

	sec.SetEntries(makeDirEntries(12))
	sec.SetContent(makeContentLines(12))

	// MoveUp at index 0 stays at 0.
	sec.MoveUp()
	assert.Equal(t, 0, sec.SelectedIndex())

	// MoveDown advances and scrolls when passing visible height.
	for range 5 {
		sec.MoveDown()
	}
	assert.Equal(t, 5, sec.SelectedIndex())
	assert.Positive(t, sec.Scrollview().ScrollOffset())

	// PageDown clamps to last entry and keeps it visible.
	sec.PageDown(0)
	assert.Equal(t, 5, sec.SelectedIndex())
	sec.PageDown(10)
	assert.Equal(t, 11, sec.SelectedIndex())
	assert.GreaterOrEqual(t, sec.Scrollview().ScrollOffset(), 8)

	// MoveDown at last entry stays at last entry.
	sec.MoveDown()
	assert.Equal(t, 11, sec.SelectedIndex())

	// PageUp moves back and scrolls up.
	sec.PageUp(0)
	assert.Equal(t, 11, sec.SelectedIndex())
	sec.PageUp(5)
	assert.Equal(t, 6, sec.SelectedIndex())
	assert.LessOrEqual(t, sec.Scrollview().ScrollOffset(), 6)

	sec.PageUp(20)
	assert.Equal(t, 0, sec.SelectedIndex())
	assert.Equal(t, 0, sec.Scrollview().ScrollOffset())
}

func TestDirSectionListSelectAndEntryAt(t *testing.T) {
	t.Parallel()

	sec := newDirSectionList()
	sec.SetEntries(makeDirEntries(3))

	sec.Select(-1)
	assert.Equal(t, 0, sec.SelectedIndex())
	sec.Select(3)
	assert.Equal(t, 0, sec.SelectedIndex())
	sec.Select(2)
	assert.Equal(t, 2, sec.SelectedIndex())

	entry, ok := sec.EntryAt(2)
	require.True(t, ok)
	assert.Equal(t, "/dir/02", entry.path)

	_, ok = sec.EntryAt(-1)
	assert.False(t, ok)
	_, ok = sec.EntryAt(3)
	assert.False(t, ok)
}

func TestDirSectionListEntryAtY(t *testing.T) {
	t.Parallel()

	sec := newDirSectionList()
	sec.SetSize(40, 4)
	sec.SetEntries(makeDirEntries(8))
	sec.SetContent(makeContentLines(8))
	sec.Scrollview().SetScrollOffset(3)

	// Above visible region.
	assert.Equal(t, -1, sec.EntryAtY(9, 10, 4))
	// Within visible region with scroll offset 3.
	assert.Equal(t, 3, sec.EntryAtY(10, 10, 4))
	assert.Equal(t, 6, sec.EntryAtY(13, 10, 4))
	// Below visible region.
	assert.Equal(t, -1, sec.EntryAtY(14, 10, 4))
	// Non-positive visible height.
	assert.Equal(t, -1, sec.EntryAtY(10, 10, 0))

	// Scroll offset + row past end of entries returns -1.
	sec.SetEntries(makeDirEntries(5))
	assert.Equal(t, 4, sec.EntryAtY(11, 10, 4))
	assert.Equal(t, -1, sec.EntryAtY(12, 10, 4))
}

func TestDirSectionListViewPlaceholderPadsToVisibleHeight(t *testing.T) {
	t.Parallel()

	sec := newDirSectionList()
	sec.SetSize(30, 5)

	view := sec.ViewPlaceholder([]string{"", "No directories"})
	lines := strings.Split(view, "\n")
	assert.Len(t, lines, 5)
	assert.Contains(t, view, "No directories")
}
