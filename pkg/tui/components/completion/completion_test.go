package completion

import (
	"context"
	"reflect"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCompletionLabelColumnWidthIsStableWhileFiltering(t *testing.T) {
	t.Parallel()
	m := New().(*manager)
	m.width = 80
	m.Update(OpenMsg{Items: []Item{
		{Label: "Short", Description: "Short description"},
		{Label: "Much Longer Command", Description: "Long description"},
	}})

	fullLine := completionLine(t, m.View(), "Short")
	fullDescriptionColumn := strings.Index(fullLine, "Short description")
	require.Positive(t, fullDescriptionColumn)

	m.Update(QueryMsg{Query: "short"})
	filteredLine := completionLine(t, m.View(), "Short")

	assert.Equal(t, fullDescriptionColumn, strings.Index(filteredLine, "Short description"))
}

func completionLine(t *testing.T, view, label string) string {
	t.Helper()
	for line := range strings.SplitSeq(ansi.Strip(view), "\n") {
		if strings.Contains(line, label) {
			return line
		}
	}
	require.FailNow(t, "completion line not found", label)
	return ""
}

func TestFilterItemsPreservesPinnedItems(t *testing.T) {
	t.Parallel()
	items := []Item{
		{Label: "Browse files", Pinned: true},
		{Label: "main.go"},
		{Label: "README.md"},
	}

	filtered := FilterItems(items, "mg", MatchFuzzy)
	require.Len(t, filtered, 2)
	assert.Equal(t, "Browse files", filtered[0].Label)
	assert.Equal(t, "main.go", filtered[1].Label)
}

func TestCompletionManagerStaysOpenWithNoResults(t *testing.T) {
	t.Parallel()

	t.Run("query with no matches keeps popup visible", func(t *testing.T) {
		t.Parallel()

		m := New().(*manager)

		// Open with some items
		m.Update(OpenMsg{
			Items: []Item{
				{Label: "new", Value: "/new"},
				{Label: "exit", Value: "/exit"},
			},
		})

		assert.True(t, m.visible, "should be visible after open")
		assert.Len(t, m.filteredItems, 2, "should have 2 items")

		// Query that matches nothing
		m.Update(QueryMsg{Query: "xyz"})

		assert.True(t, m.visible, "should stay visible even with no matches")
		assert.Empty(t, m.filteredItems, "should have no filtered items")
	})

	t.Run("backspace from no-match restores items", func(t *testing.T) {
		t.Parallel()

		m := New().(*manager)

		// Open with some items
		m.Update(OpenMsg{
			Items: []Item{
				{Label: "new", Value: "/new"},
				{Label: "exit", Value: "/exit"},
			},
		})

		// Query that matches nothing
		m.Update(QueryMsg{Query: "xyz"})
		assert.True(t, m.visible, "should stay visible with no matches")
		assert.Empty(t, m.filteredItems)

		// Backspace to shorter query that still matches nothing
		m.Update(QueryMsg{Query: "xy"})
		assert.True(t, m.visible, "should stay visible")
		assert.Empty(t, m.filteredItems)

		// Backspace to query that matches "exit"
		m.Update(QueryMsg{Query: "ex"})
		assert.True(t, m.visible, "should stay visible")
		assert.Len(t, m.filteredItems, 1, "should match 'exit'")
		assert.Equal(t, "exit", m.filteredItems[0].Label)

		// Backspace to empty query - should show all items
		m.Update(QueryMsg{Query: ""})
		assert.True(t, m.visible, "should stay visible")
		assert.Len(t, m.filteredItems, 2, "should show all items")
	})

	t.Run("view shows no results message when empty", func(t *testing.T) {
		t.Parallel()

		m := New().(*manager)
		m.width = 80
		m.height = 24

		// Open with some items
		m.Update(OpenMsg{
			Items: []Item{
				{Label: "new", Value: "/new"},
			},
		})

		// Query that matches nothing
		m.Update(QueryMsg{Query: "xyz"})

		view := m.View()
		assert.Contains(t, view, "No results", "should show no results message")
	})
}

func TestCompletionManagerMatchPrefixMatchesValue(t *testing.T) {
	t.Parallel()

	toolsetItem := Item{Label: "Restart Toolset", Value: "/toolset-restart"}
	exitItem := Item{Label: "exit", Value: "/exit"}

	t.Run("query matching the slash command surfaces a mismatched label", func(t *testing.T) {
		t.Parallel()

		m := New().(*manager)
		m.Update(OpenMsg{
			Items:     []Item{toolsetItem, exitItem},
			MatchMode: MatchPrefix,
		})

		m.Update(QueryMsg{Query: "toolset-restart"})
		require.Len(t, m.filteredItems, 1)
		assert.Equal(t, "Restart Toolset", m.filteredItems[0].Label)
	})

	t.Run("a prefix of the slash command still matches", func(t *testing.T) {
		t.Parallel()

		m := New().(*manager)
		m.Update(OpenMsg{
			Items:     []Item{toolsetItem, exitItem},
			MatchMode: MatchPrefix,
		})

		m.Update(QueryMsg{Query: "tool"})
		require.Len(t, m.filteredItems, 1)
		assert.Equal(t, "Restart Toolset", m.filteredItems[0].Label)
	})

	t.Run("label prefix matching still works", func(t *testing.T) {
		t.Parallel()

		m := New().(*manager)
		m.Update(OpenMsg{
			Items:     []Item{toolsetItem, exitItem},
			MatchMode: MatchPrefix,
		})

		m.Update(QueryMsg{Query: "exi"})
		require.Len(t, m.filteredItems, 1)
		assert.Equal(t, "exit", m.filteredItems[0].Label)
	})

	t.Run("query matching neither label nor value is filtered out", func(t *testing.T) {
		t.Parallel()

		m := New().(*manager)
		m.Update(OpenMsg{
			Items:     []Item{toolsetItem, exitItem},
			MatchMode: MatchPrefix,
		})

		m.Update(QueryMsg{Query: "zzz"})
		assert.Empty(t, m.filteredItems)
	})
}

func TestCompletionManagerAppendItems(t *testing.T) {
	t.Parallel()

	t.Run("AppendItemsMsg adds items to existing list", func(t *testing.T) {
		t.Parallel()

		m := New().(*manager)

		// Open with initial items
		m.Update(OpenMsg{
			Items: []Item{
				{Label: "initial", Value: "/initial"},
			},
		})
		assert.Len(t, m.items, 1)
		assert.Len(t, m.filteredItems, 1)

		// Append more items
		m.Update(AppendItemsMsg{
			Items: []Item{
				{Label: "appended1", Value: "/appended1"},
				{Label: "appended2", Value: "/appended2"},
			},
		})

		assert.Len(t, m.items, 3, "should have 3 total items")
		assert.Len(t, m.filteredItems, 3, "filtered should also have 3 items")
	})

	t.Run("AppendItemsMsg respects current query filter", func(t *testing.T) {
		t.Parallel()

		m := New().(*manager)

		// Open with initial items
		m.Update(OpenMsg{
			Items: []Item{
				{Label: "foo", Value: "/foo"},
			},
		})

		// Set a query filter
		m.Update(QueryMsg{Query: "bar"})
		assert.Empty(t, m.filteredItems, "no items match 'bar'")

		// Append items that match the filter
		m.Update(AppendItemsMsg{
			Items: []Item{
				{Label: "bar", Value: "/bar"},
				{Label: "barbaz", Value: "/barbaz"},
				{Label: "nomatch", Value: "/nomatch"},
			},
		})

		assert.Len(t, m.items, 4, "should have 4 total items")
		assert.Len(t, m.filteredItems, 2, "only 2 items match 'bar'")
	})

	t.Run("AppendItemsMsg makes popup visible if items match", func(t *testing.T) {
		t.Parallel()

		m := New().(*manager)

		// Open with no items initially
		m.Update(OpenMsg{Items: []Item{}})
		assert.False(t, m.visible, "should not be visible with no items")

		// Append items
		m.Update(AppendItemsMsg{
			Items: []Item{
				{Label: "new", Value: "/new"},
			},
		})

		assert.True(t, m.visible, "should become visible after appending items")
	})
}

func TestCompletionManagerReplaceItems(t *testing.T) {
	t.Parallel()

	t.Run("ReplaceItemsMsg replaces non-pinned items", func(t *testing.T) {
		t.Parallel()

		m := New().(*manager)

		// Open with initial items (some pinned, some not)
		m.Update(OpenMsg{
			Items: []Item{
				{Label: "Browse files…", Value: "", Pinned: true},
				{Label: "old1.txt", Value: "@old1.txt"},
				{Label: "old2.txt", Value: "@old2.txt"},
			},
		})
		assert.Len(t, m.items, 3)

		// Replace with new items
		m.Update(ReplaceItemsMsg{
			Items: []Item{
				{Label: "new1.txt", Value: "@new1.txt"},
				{Label: "new2.txt", Value: "@new2.txt"},
				{Label: "new3.txt", Value: "@new3.txt"},
			},
		})

		// Should have pinned item + 3 new items
		assert.Len(t, m.items, 4, "should have 4 items total")

		// First item should be pinned
		assert.Equal(t, "Browse files…", m.items[0].Label)
		assert.True(t, m.items[0].Pinned)

		// Rest should be new items
		assert.Equal(t, "new1.txt", m.items[1].Label)
		assert.Equal(t, "new2.txt", m.items[2].Label)
		assert.Equal(t, "new3.txt", m.items[3].Label)
	})

	t.Run("ReplaceItemsMsg preserves multiple pinned items", func(t *testing.T) {
		t.Parallel()

		m := New().(*manager)

		// Open with multiple pinned items
		m.Update(OpenMsg{
			Items: []Item{
				{Label: "paste-1", Value: "@paste-1", Pinned: true},
				{Label: "paste-2", Value: "@paste-2", Pinned: true},
				{Label: "Browse files…", Value: "", Pinned: true},
				{Label: "old.txt", Value: "@old.txt"},
			},
		})

		// Replace with new items
		m.Update(ReplaceItemsMsg{
			Items: []Item{
				{Label: "new.txt", Value: "@new.txt"},
			},
		})

		// Should have 3 pinned items + 1 new item
		assert.Len(t, m.items, 4, "should preserve all pinned items")

		pinnedCount := 0
		for _, item := range m.items {
			if item.Pinned {
				pinnedCount++
			}
		}
		assert.Equal(t, 3, pinnedCount, "should have 3 pinned items")
	})
}

func TestCompletionManagerLoading(t *testing.T) {
	t.Parallel()

	t.Run("SetLoadingMsg updates loading state", func(t *testing.T) {
		t.Parallel()

		m := New().(*manager)
		assert.False(t, m.loading)

		m.Update(SetLoadingMsg{Loading: true})
		assert.True(t, m.loading)

		m.Update(SetLoadingMsg{Loading: false})
		assert.False(t, m.loading)
	})

	t.Run("CloseMsg resets loading state", func(t *testing.T) {
		t.Parallel()

		m := New().(*manager)
		m.Update(SetLoadingMsg{Loading: true})
		assert.True(t, m.loading)

		m.Update(CloseMsg{})
		assert.False(t, m.loading)
	})

	t.Run("view shows Loading message when loading with no items", func(t *testing.T) {
		t.Parallel()

		m := New().(*manager)
		m.width = 80
		m.height = 24

		// Open with no items but set loading
		m.Update(OpenMsg{Items: []Item{}})
		m.visible = true // force visible for test
		m.Update(SetLoadingMsg{Loading: true})

		view := m.View()
		assert.Contains(t, view, "Loading", "should show loading message")
	})
}

func TestCompletionManagerPinnedItems(t *testing.T) {
	t.Parallel()

	t.Run("pinned items always appear regardless of query", func(t *testing.T) {
		t.Parallel()

		m := New().(*manager)

		// Open with mixed pinned and regular items
		m.Update(OpenMsg{
			Items: []Item{
				{Label: "Browse files…", Value: "", Pinned: true},
				{Label: "main.go", Value: "@main.go"},
				{Label: "utils.go", Value: "@utils.go"},
			},
		})

		// Query that doesn't match any regular items
		m.Update(QueryMsg{Query: "xyz"})

		// Pinned item should still appear
		assert.Len(t, m.filteredItems, 1, "pinned item should always appear")
		assert.Equal(t, "Browse files…", m.filteredItems[0].Label)
		assert.True(t, m.filteredItems[0].Pinned)
	})

	t.Run("pinned items appear at top of results", func(t *testing.T) {
		t.Parallel()

		m := New().(*manager)

		// Open with pinned item last in list
		m.Update(OpenMsg{
			Items: []Item{
				{Label: "main.go", Value: "@main.go"},
				{Label: "utils.go", Value: "@utils.go"},
				{Label: "Browse files…", Value: "", Pinned: true},
			},
		})

		// Query that matches regular items
		m.Update(QueryMsg{Query: "main"})

		// Pinned item should be first
		assert.Len(t, m.filteredItems, 2, "pinned + matching item")
		assert.Equal(t, "Browse files…", m.filteredItems[0].Label, "pinned should be first")
		assert.Equal(t, "main.go", m.filteredItems[1].Label, "matching item should be second")
	})
}

// extractSequenceCmds extracts the slice of commands from a tea.SequenceMsg using reflection,
// since tea.sequenceMsg is unexported.
func extractSequenceCmds(c tea.Cmd) []tea.Cmd {
	if c == nil {
		return nil
	}
	seqMsg := c()
	v := reflect.ValueOf(seqMsg)
	var cmds []tea.Cmd
	if v.Kind() == reflect.Slice {
		for i := range v.Len() {
			cmd, ok := reflect.TypeAssert[tea.Cmd](v.Index(i))
			if ok {
				cmds = append(cmds, cmd)
			}
		}
	}
	return cmds
}

func TestCompletionManagerAutoSubmit(t *testing.T) {
	t.Parallel()

	t.Run("enter triggers auto submit", func(t *testing.T) {
		t.Parallel()

		m := New().(*manager)

		m.Update(OpenMsg{
			Items: []Item{
				{Label: "option", Value: "/option"},
			},
		})

		_, c := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})

		cmds := extractSequenceCmds(c)

		assert.False(t, m.visible, "completion view should close")
		assert.Len(t, cmds, 2, "should return a sequence of 2 commands")

		if len(cmds) > 0 {
			msg0 := cmds[0]()
			selectedMsg, ok := msg0.(SelectedMsg)
			assert.True(t, ok, "first message should be SelectedMsg")
			assert.True(t, selectedMsg.AutoSubmit, "should have auto submit true")
		}
	})

	t.Run("tab disables auto submit", func(t *testing.T) {
		t.Parallel()

		m := New().(*manager)

		m.Update(OpenMsg{
			Items: []Item{
				{Label: "option", Value: "/option"},
			},
		})

		_, c := m.Update(tea.KeyPressMsg{Code: tea.KeyTab})

		cmds := extractSequenceCmds(c)

		assert.False(t, m.visible, "completion view should close")
		assert.Len(t, cmds, 2, "should return a sequence of 2 commands")

		if len(cmds) > 0 {
			msg0 := cmds[0]()
			selectedMsg, ok := msg0.(SelectedMsg)
			assert.True(t, ok, "first message should be SelectedMsg")
			assert.False(t, selectedMsg.AutoSubmit, "should have auto submit false")
		}
	})
}

func TestLoaderDismissal(t *testing.T) {
	t.Parallel()
	for name, key := range map[string]tea.Msg{
		"escape": tea.KeyPressMsg{Code: tea.KeyEsc},
		"enter":  tea.KeyPressMsg{Code: tea.KeyEnter},
		"tab":    tea.KeyPressMsg{Code: tea.KeyTab},
		"close":  CloseMsg{},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := New().(*manager)
			session := &Session{Load: func(context.Context, bool) []Item { return []Item{{Label: "late"}} }}
			c.Update(OpenMsg{Session: session, Items: []Item{{Label: "browse"}}})
			require.True(t, c.loading)
			result := loadedMsg{session: session, items: []Item{{Label: "late"}}}
			c.Update(key)
			assert.False(t, c.loading)
			c.Update(result)
			assert.False(t, c.Open())
			c.Update(OpenMsg{Items: []Item{{Label: "help"}}})
			c.Update(result)
			assert.Equal(t, []Item{{Label: "help"}}, c.items)
			assert.False(t, c.loading)
		})
	}
}

func TestLoaderRejectsEarlierScan(t *testing.T) {
	t.Parallel()
	c := New().(*manager)
	session := &Session{Load: func(context.Context, bool) []Item { return []Item{{Label: "full"}} }}
	_, load := c.Update(OpenMsg{Session: session})
	shallow := load()
	c.Update(QueryMsg{Query: "f"})
	c.Update(shallow)
	assert.Empty(t, c.items)
	assert.True(t, c.loading)
	c.Update(loadedMsg{session: session, full: true, items: []Item{{Label: "full"}}})
	assert.False(t, c.loading)
	assert.Equal(t, []Item{{Label: "full"}}, c.items)
	other := &Session{Load: session.Load}
	c.Update(OpenMsg{Session: other})
	defer other.Close()
	c.Update(loadedMsg{session: session, items: []Item{{Label: "late"}}})
	assert.Empty(t, c.items)
	assert.True(t, c.loading)
}

func TestQueryBeforeOpenStartsFullScan(t *testing.T) {
	t.Parallel()
	c := New().(*manager)
	s := &Session{Load: func(_ context.Context, full bool) []Item {
		assert.True(t, full)
		return []Item{{Label: "deep/file"}}
	}}
	defer s.Close()
	old := s.Query("z")
	c.Update(s.Query("file"))
	_, load := c.Update(OpenMsg{Session: s})
	require.NotNil(t, load)
	c.Update(old)
	c.Update(load())
	assert.Equal(t, "file", c.query)
	assert.True(t, c.Open())
	assert.Equal(t, []Item{{Label: "deep/file"}}, c.filteredItems)
}

func TestSelectionUsesLatestQueryBeforeDelivery(t *testing.T) {
	t.Parallel()
	for _, key := range []rune{tea.KeyTab, tea.KeyEnter} {
		c := New().(*manager)
		s := &Session{}
		c.Update(OpenMsg{Session: s, Items: []Item{{Label: "alpha", Value: "@alpha"}, {Label: "beta", Value: "@beta"}}})
		preview := c.notifySelectionChanged()().(SelectionChangedMsg)
		pending := s.Query("beta")
		assert.False(t, preview.Current(s))
		_, cmd := c.Update(tea.KeyPressMsg{Code: key})
		seq := extractSequenceCmds(cmd)
		require.Len(t, seq, 2)
		assert.Equal(t, "@beta", seq[0]().(SelectedMsg).Value)
		c.Update(pending)
		assert.False(t, c.Open())
	}
}

func TestClosedSessionImmediatelyStopsHandlingInput(t *testing.T) {
	t.Parallel()
	c := New().(*manager)
	s := &Session{}
	c.Update(OpenMsg{Session: s, Items: []Item{{Label: "alpha", Value: "@alpha"}}})
	s.Close()
	assert.False(t, c.Open())
	assert.Empty(t, c.View())
	_, cmd := c.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	assert.Nil(t, cmd)
}
