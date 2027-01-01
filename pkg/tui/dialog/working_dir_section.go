package dialog

import (
	tea "charm.land/bubbletea/v2"

	"github.com/docker/docker-agent/pkg/tui/components/scrollview"
)

// dirEntryKind distinguishes the different types of entries in the picker.
type dirEntryKind int

const (
	entryPinnedDir dirEntryKind = iota
	entryRecentDir
	entryUseThisDir
	entryParentDir
	entryDir
)

type dirEntry struct {
	name string
	path string
	kind dirEntryKind
}

// dirSectionList owns the entries, selection cursor, and scrollview of a
// single working-directory picker section.
type dirSectionList struct {
	entries  []dirEntry
	selected int
	scroll   *scrollview.Model
}

func newDirSectionList() dirSectionList {
	return dirSectionList{
		scroll: scrollview.New(scrollview.WithReserveScrollbarSpace(true)),
	}
}

func (s *dirSectionList) Entries() []dirEntry {
	return s.entries
}

func (s *dirSectionList) Len() int {
	return len(s.entries)
}

func (s *dirSectionList) SelectedIndex() int {
	return s.selected
}

func (s *dirSectionList) SelectedEntry() (dirEntry, bool) {
	return s.EntryAt(s.selected)
}

func (s *dirSectionList) EntryAt(idx int) (dirEntry, bool) {
	if idx < 0 || idx >= len(s.entries) {
		return dirEntry{}, false
	}
	return s.entries[idx], true
}

func (s *dirSectionList) Scrollview() *scrollview.Model {
	return s.scroll
}

func (s *dirSectionList) ReservedCols() int {
	return s.scroll.ReservedCols()
}

// SetEntries replaces the section's entries and clamps selection within bounds
// while preserving the current scroll offset.
func (s *dirSectionList) SetEntries(entries []dirEntry) {
	s.entries = entries
	if s.selected >= len(s.entries) {
		s.selected = max(0, len(s.entries)-1)
	}
	if s.selected < 0 {
		s.selected = 0
	}
}

// SetEntriesPreservePath replaces the section's entries and keeps selection on
// the previously selected path if it is still present.
func (s *dirSectionList) SetEntriesPreservePath(entries []dirEntry) {
	savedPath := ""
	if entry, ok := s.SelectedEntry(); ok {
		savedPath = entry.path
	}

	s.SetEntries(entries)

	if savedPath != "" {
		for i, e := range s.entries {
			if e.path == savedPath {
				s.selected = i
				break
			}
		}
	}
}

// ResetEntries replaces the section's entries and resets both selection and scroll.
func (s *dirSectionList) ResetEntries(entries []dirEntry) {
	s.entries = entries
	s.selected = 0
	s.scroll.SetScrollOffset(0)
}

// SetFilteredEntries replaces the section's entries after a filter change,
// resetting selection to 0 if it is now out of range and resetting scroll.
func (s *dirSectionList) SetFilteredEntries(entries []dirEntry) {
	s.entries = entries
	if s.selected < 0 || s.selected >= len(s.entries) {
		s.selected = 0
	}
	s.scroll.SetScrollOffset(0)
}

func (s *dirSectionList) Select(idx int) {
	if idx < 0 || idx >= len(s.entries) {
		return
	}
	s.selected = idx
}

func (s *dirSectionList) MoveUp() {
	if s.selected > 0 {
		s.selected--
		s.scroll.EnsureLineVisible(s.selected)
	}
}

func (s *dirSectionList) MoveDown() {
	if s.selected < len(s.entries)-1 {
		s.selected++
		s.scroll.EnsureLineVisible(s.selected)
	}
}

func (s *dirSectionList) PageUp(pageSize int) {
	if pageSize <= 0 || s.selected <= 0 {
		return
	}
	s.selected = max(0, s.selected-pageSize)
	s.scroll.EnsureLineVisible(s.selected)
}

func (s *dirSectionList) PageDown(pageSize int) {
	if pageSize <= 0 || s.selected >= len(s.entries)-1 {
		return
	}
	s.selected = min(len(s.entries)-1, s.selected+pageSize)
	s.scroll.EnsureLineVisible(s.selected)
}

// EntryAtY maps a screen Y coordinate to an entry index within the visible
// list region [listStartY, listStartY+visibleHeight), or -1 if outside.
func (s *dirSectionList) EntryAtY(y, listStartY, visibleHeight int) int {
	if visibleHeight <= 0 || y < listStartY || y >= listStartY+visibleHeight {
		return -1
	}
	entryIdx := s.scroll.ScrollOffset() + (y - listStartY)
	if entryIdx < 0 || entryIdx >= len(s.entries) {
		return -1
	}
	return entryIdx
}

func (s *dirSectionList) Update(msg tea.Msg) (bool, tea.Cmd) {
	return s.scroll.Update(msg)
}

func (s *dirSectionList) SetSize(width, height int) {
	s.scroll.SetSize(width, height)
}

func (s *dirSectionList) SetPosition(x, y int) {
	s.scroll.SetPosition(x, y)
}

func (s *dirSectionList) SetContent(lines []string) {
	s.scroll.SetContent(lines, len(lines))
}

func (s *dirSectionList) View() string {
	return s.scroll.View()
}

// ViewPlaceholder fills the scrollview's visible area with lines plus blank
// padding so the dialog does not shrink when a section is empty.
func (s *dirSectionList) ViewPlaceholder(lines []string) string {
	visLines := s.scroll.VisibleHeight()
	out := make([]string, 0, max(visLines, len(lines)))
	out = append(out, lines...)
	for len(out) < visLines {
		out = append(out, "")
	}
	return s.scroll.ViewWithLines(out)
}
