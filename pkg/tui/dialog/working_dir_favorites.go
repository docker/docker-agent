package dialog

import (
	"context"
	"slices"
	"strings"
)

const dirPickerMaxRecentDirs = 5

type dirFavoriteStore interface {
	ToggleFavoriteDir(ctx context.Context, path string) (bool, error)
}

// dirFavorites manages pinned (favorite) and recent directory lists and
// persists favorite toggles through a backing store.
type dirFavorites struct {
	favoriteDirs []string
	favoriteSet  map[string]bool
	recentDirs   []string
	store        dirFavoriteStore
}

func newDirFavorites(recentDirs, favoriteDirs []string, cwd string, store dirFavoriteStore) *dirFavorites {
	favDirs := slices.Clone(favoriteDirs)
	favSet := make(map[string]bool, len(favDirs))
	for _, d := range favDirs {
		if d != "" {
			favSet[d] = true
		}
	}

	var filteredRecent []string
	seenRecent := make(map[string]bool, len(recentDirs))
	for _, d := range recentDirs {
		if d != "" && !favSet[d] && d != cwd && !seenRecent[d] {
			seenRecent[d] = true
			filteredRecent = append(filteredRecent, d)
		}
	}

	return &dirFavorites{
		favoriteDirs: favDirs,
		favoriteSet:  favSet,
		recentDirs:   filteredRecent,
		store:        store,
	}
}

func (f *dirFavorites) IsFavorite(path string) bool {
	return f.favoriteSet[path]
}

// Toggle flips path's favorite status via the store and updates in-memory
// favorite and recent lists when the toggle succeeds.
func (f *dirFavorites) Toggle(ctx context.Context, path string) (isFav, changed bool) {
	if f.store == nil {
		return false, false
	}

	isFav, err := f.store.ToggleFavoriteDir(ctx, path)
	if err != nil {
		return false, false
	}

	if isFav {
		if !f.favoriteSet[path] {
			f.favoriteDirs = append(f.favoriteDirs, path)
		}
		f.favoriteSet[path] = true
		f.recentDirs = removeFromSlice(f.recentDirs, path)
	} else {
		delete(f.favoriteSet, path)
		f.favoriteDirs = removeFromSlice(f.favoriteDirs, path)
	}

	return isFav, true
}

func (f *dirFavorites) PinnedEntries() []dirEntry {
	entries := make([]dirEntry, 0, len(f.favoriteDirs))
	for _, dir := range f.favoriteDirs {
		if dir == "" {
			continue
		}
		entries = append(entries, dirEntry{name: dir, path: dir, kind: entryPinnedDir})
	}
	return entries
}

func (f *dirFavorites) RecentEntries(currentDir string) []dirEntry {
	var entries []dirEntry
	for i, dir := range f.recentDirs {
		if i >= dirPickerMaxRecentDirs {
			break
		}
		if dir == "" || dir == currentDir {
			continue
		}
		entries = append(entries, dirEntry{name: dir, path: dir, kind: entryRecentDir})
	}

	slices.SortFunc(entries, func(a, b dirEntry) int {
		return strings.Compare(a.path, b.path)
	})

	return entries
}

// removeFromSlice removes all occurrences of val from s.
func removeFromSlice(s []string, val string) []string {
	var result []string
	for _, v := range s {
		if v != val {
			result = append(result, v)
		}
	}
	return result
}
