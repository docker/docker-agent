package dialog

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeDirFavoriteStore struct {
	results map[string]bool
	err     error
	calls   []string
}

func (s *fakeDirFavoriteStore) ToggleFavoriteDir(_ context.Context, path string) (bool, error) {
	s.calls = append(s.calls, path)
	if s.err != nil {
		return false, s.err
	}
	next := !s.results[path]
	s.results[path] = next
	return next, nil
}

func TestDirFavoritesInitialFilteringAndIsolation(t *testing.T) {
	t.Parallel()

	callerFavs := []string{"/fav/b", "/fav/a"}
	callerRecents := []string{"", "/cwd", "/fav/a", "/recent/z", "/recent/a", "/recent/z"}

	favs := newDirFavorites(callerRecents, callerFavs, "/cwd", nil)

	// Mutating caller slices must not affect dirFavorites.
	callerFavs[0] = "/mutated"
	callerRecents[3] = "/mutated"

	assert.True(t, favs.IsFavorite("/fav/b"))
	assert.True(t, favs.IsFavorite("/fav/a"))
	assert.False(t, favs.IsFavorite("/recent/a"))
	assert.False(t, favs.IsFavorite("/mutated"))

	pinned := favs.PinnedEntries()
	require.Len(t, pinned, 2)
	assert.Equal(t, []dirEntry{
		{name: "/fav/b", path: "/fav/b", kind: entryPinnedDir},
		{name: "/fav/a", path: "/fav/a", kind: entryPinnedDir},
	}, pinned)

	recent := favs.RecentEntries("/cwd")
	require.Len(t, recent, 2)
	assert.Equal(t, []dirEntry{
		{name: "/recent/a", path: "/recent/a", kind: entryRecentDir},
		{name: "/recent/z", path: "/recent/z", kind: entryRecentDir},
	}, recent)
}

func TestDirFavoritesPinnedSkipsEmptyAndRecentCapsAndSorts(t *testing.T) {
	t.Parallel()

	favs := newDirFavorites(
		[]string{"/r6", "/r2", "/r5", "/r1", "/r4", "/r3", "/r0"},
		[]string{"/p1", "", "/p2"},
		"/cwd",
		nil,
	)

	pinned := favs.PinnedEntries()
	require.Len(t, pinned, 2)
	assert.Equal(t, "/p1", pinned[0].path)
	assert.Equal(t, "/p2", pinned[1].path)

	// Capped at dirPickerMaxRecentDirs (5), excluding currentDir, sorted by path.
	recent := favs.RecentEntries("/r2")
	paths := make([]string, len(recent))
	for i, e := range recent {
		paths[i] = e.path
	}
	assert.Equal(t, []string{"/r1", "/r4", "/r5", "/r6"}, paths)
}

func TestDirFavoritesToggle(t *testing.T) {
	t.Parallel()

	t.Run("nil store is a no-op", func(t *testing.T) {
		t.Parallel()

		favs := newDirFavorites([]string{"/a"}, nil, "/cwd", nil)
		isFav, changed := favs.Toggle(t.Context(), "/a")
		assert.False(t, isFav)
		assert.False(t, changed)
		assert.False(t, favs.IsFavorite("/a"))
		assert.Len(t, favs.RecentEntries("/cwd"), 1)
	})

	t.Run("store error leaves state unchanged", func(t *testing.T) {
		t.Parallel()

		store := &fakeDirFavoriteStore{
			results: map[string]bool{},
			err:     errors.New("disk full"),
		}
		favs := newDirFavorites([]string{"/a"}, nil, "/cwd", store)

		isFav, changed := favs.Toggle(t.Context(), "/a")
		assert.False(t, isFav)
		assert.False(t, changed)
		assert.False(t, favs.IsFavorite("/a"))
		assert.Empty(t, favs.PinnedEntries())
		assert.Len(t, favs.RecentEntries("/cwd"), 1)
	})

	t.Run("toggle on and off updates favorites and recents", func(t *testing.T) {
		t.Parallel()

		store := &fakeDirFavoriteStore{
			results: map[string]bool{"/existing": true},
		}
		favs := newDirFavorites([]string{"/a", "/b"}, []string{"/existing"}, "/cwd", store)

		// Pin "/a": added to favorites and removed from recents.
		isFav, changed := favs.Toggle(t.Context(), "/a")
		assert.True(t, isFav)
		assert.True(t, changed)
		assert.True(t, favs.IsFavorite("/a"))
		assert.Equal(t, []dirEntry{
			{name: "/existing", path: "/existing", kind: entryPinnedDir},
			{name: "/a", path: "/a", kind: entryPinnedDir},
		}, favs.PinnedEntries())
		assert.Equal(t, []dirEntry{
			{name: "/b", path: "/b", kind: entryRecentDir},
		}, favs.RecentEntries("/cwd"))

		// Unpin "/a": removed from favorites.
		isFav, changed = favs.Toggle(t.Context(), "/a")
		assert.False(t, isFav)
		assert.True(t, changed)
		assert.False(t, favs.IsFavorite("/a"))
		assert.Equal(t, []dirEntry{
			{name: "/existing", path: "/existing", kind: entryPinnedDir},
		}, favs.PinnedEntries())
	})
}
