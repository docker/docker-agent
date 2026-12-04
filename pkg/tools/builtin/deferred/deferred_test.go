package deferred

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/fuzzy"
	"github.com/docker/docker-agent/pkg/tools"
	"github.com/docker/docker-agent/pkg/tools/lifecycle"
)

type mockToolSet struct {
	toolList []tools.Tool
	// notStarted makes Tools fail like an MCP toolset that is still starting.
	notStarted atomic.Bool
	calls      atomic.Int32
}

func (m *mockToolSet) Tools(_ context.Context) ([]tools.Tool, error) {
	m.calls.Add(1)
	if m.notStarted.Load() {
		return nil, lifecycle.ErrNotStarted
	}
	return m.toolList, nil
}

func TestDeferredToolset_SearchTool(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	mockTools := &mockToolSet{
		toolList: []tools.Tool{
			{Name: "create_file", Description: "Creates a new file"},
			{Name: "read_file", Description: "Reads file content"},
			{Name: "delete_file", Description: "Deletes a file"},
		},
	}

	dt := New()
	dt.AddSource(mockTools, true, nil)

	_, err := dt.Tools(ctx)
	require.NoError(t, err)

	t.Run("search by name", func(t *testing.T) {
		result, err := dt.handleSearchTool(ctx, SearchToolArgs{Query: "create"})
		require.NoError(t, err)
		assert.Contains(t, result.Output, "create_file")
		assert.NotContains(t, result.Output, "read_file")
	})

	t.Run("search by description", func(t *testing.T) {
		result, err := dt.handleSearchTool(ctx, SearchToolArgs{Query: "content"})
		require.NoError(t, err)
		assert.Contains(t, result.Output, "read_file")
	})

	t.Run("search no results", func(t *testing.T) {
		result, err := dt.handleSearchTool(ctx, SearchToolArgs{Query: "nonexistent"})
		require.NoError(t, err)
		assert.Contains(t, result.Output, "No deferred tools found")
	})

	t.Run("fuzzy search by name", func(t *testing.T) {
		result, err := dt.handleSearchTool(ctx, SearchToolArgs{Query: "crfil"})
		require.NoError(t, err)
		assert.Contains(t, result.Output, "create_file")
		assert.NotContains(t, result.Output, "read_file")
	})

	t.Run("fuzzy search by description", func(t *testing.T) {
		result, err := dt.handleSearchTool(ctx, SearchToolArgs{Query: "dfle"})
		require.NoError(t, err)
		assert.Contains(t, result.Output, "delete_file")
	})
}

func TestDeferredToolset_SearchRanking(t *testing.T) {
	t.Parallel()

	const query = "read"
	candidates := []tools.Tool{
		{Name: "file_read"},
		{Name: "read"},
		{Name: "read_file"},
		{Name: "xyz"},
	}
	dt := New()
	dt.AddSource(&mockToolSet{toolList: candidates}, true, nil)

	result, err := dt.handleSearchTool(t.Context(), SearchToolArgs{Query: query})
	require.NoError(t, err)
	_, output, ok := strings.Cut(result.Output, "\n")
	require.True(t, ok)
	var matches []SearchToolResult
	require.NoError(t, json.Unmarshal([]byte(output), &matches))
	require.Len(t, matches, 3)
	names := make([]string, 0, len(matches))
	var previous int
	for i, match := range matches {
		names = append(names, match.Name)
		score, matched := fuzzy.Score(match.Name+" "+match.Description, []rune(query))
		require.True(t, matched)
		if i > 0 {
			assert.GreaterOrEqual(t, previous, score)
		}
		previous = score
	}
	assert.ElementsMatch(t, []string{"file_read", "read", "read_file"}, names)
}

func TestDeferredToolset_AddTool(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	mockTools := &mockToolSet{
		toolList: []tools.Tool{
			{Name: "tool1", Description: "First tool"},
			{Name: "tool2", Description: "Second tool"},
		},
	}

	dt := New()
	dt.AddSource(mockTools, true, nil)

	initialTools, err := dt.Tools(ctx)
	require.NoError(t, err)
	assert.Len(t, initialTools, 2)
	t.Run("add existing deferred tool", func(t *testing.T) {
		result, err := dt.handleAddTool(ctx, AddToolArgs{Name: "tool1"})
		require.NoError(t, err)
		assert.Contains(t, result.Output, "has been activated")

		currentTools, err := dt.Tools(ctx)
		require.NoError(t, err)
		assert.Len(t, currentTools, 3) // search_tool, add_tool, tool1

		toolNames := make([]string, len(currentTools))
		for i, tool := range currentTools {
			toolNames[i] = tool.Name
		}
		assert.Contains(t, toolNames, "tool1")
	})

	t.Run("add already active tool", func(t *testing.T) {
		result, err := dt.handleAddTool(ctx, AddToolArgs{Name: "tool1"})
		require.NoError(t, err)
		assert.Contains(t, result.Output, "already active")
	})

	t.Run("add non-existent tool", func(t *testing.T) {
		result, err := dt.handleAddTool(ctx, AddToolArgs{Name: "nonexistent"})
		require.NoError(t, err)
		assert.Contains(t, result.Output, "not found")
	})

	t.Run("activated tool no longer listed by search", func(t *testing.T) {
		result, err := dt.handleSearchTool(ctx, SearchToolArgs{Query: "tool"})
		require.NoError(t, err)
		assert.Contains(t, result.Output, "tool2")
		assert.NotContains(t, result.Output, "tool1")
	})
}

func TestDeferredToolset_PartialDefer(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	mockTools := &mockToolSet{
		toolList: []tools.Tool{
			{Name: "kept", Description: "Always exposed"},
			{Name: "deferred", Description: "Only on demand"},
		},
	}

	dt := New()
	dt.AddSource(mockTools, false, []string{"deferred"})

	result, err := dt.handleSearchTool(ctx, SearchToolArgs{})
	require.NoError(t, err)
	assert.Contains(t, result.Output, "deferred")
	assert.NotContains(t, result.Output, "kept")

	result, err = dt.handleAddTool(ctx, AddToolArgs{Name: "kept"})
	require.NoError(t, err)
	assert.Contains(t, result.Output, "not found")
}

// A source that has not finished starting (e.g. an MCP server still coming up
// when the first turn runs) must not break the deferred toolset: its tools are
// simply absent until it is ready, while other sources stay searchable.
func TestDeferredToolset_SourceNotStartedYet(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	slow := &mockToolSet{toolList: []tools.Tool{{Name: "slow_tool", Description: "From the slow source"}}}
	slow.notStarted.Store(true)
	ready := &mockToolSet{toolList: []tools.Tool{{Name: "ready_tool", Description: "From the ready source"}}}

	dt := New()
	dt.AddSource(slow, true, nil)
	dt.AddSource(ready, true, nil)

	result, err := dt.handleSearchTool(ctx, SearchToolArgs{Query: "tool"})
	require.NoError(t, err)
	assert.Contains(t, result.Output, "ready_tool")
	assert.NotContains(t, result.Output, "slow_tool")

	result, err = dt.handleAddTool(ctx, AddToolArgs{Name: "slow_tool"})
	require.NoError(t, err)
	assert.Contains(t, result.Output, "not found")

	slow.notStarted.Store(false)

	result, err = dt.handleSearchTool(ctx, SearchToolArgs{Query: "slow"})
	require.NoError(t, err)
	assert.Contains(t, result.Output, "slow_tool")

	result, err = dt.handleAddTool(ctx, AddToolArgs{Name: "slow_tool"})
	require.NoError(t, err)
	assert.Contains(t, result.Output, "has been activated")

	currentTools, err := dt.Tools(ctx)
	require.NoError(t, err)
	assert.Len(t, currentTools, 3) // search_tool, add_tool, slow_tool

	// Each source is listed until it succeeds, then snapshotted: slow failed
	// twice then succeeded once; ready succeeded on the first call.
	assert.Equal(t, int32(3), slow.calls.Load())
	assert.Equal(t, int32(1), ready.calls.Load())
}

func TestDeferredToolset_FirstSourceWinsOnDuplicateName(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	first := &mockToolSet{toolList: []tools.Tool{{Name: "dup", Description: "from first"}}}
	second := &mockToolSet{toolList: []tools.Tool{{Name: "dup", Description: "from second"}}}

	dt := New()
	dt.AddSource(first, true, nil)
	dt.AddSource(second, true, nil)

	result, err := dt.handleAddTool(ctx, AddToolArgs{Name: "dup"})
	require.NoError(t, err)
	assert.Contains(t, result.Output, "from first")
}

func TestDeferredToolset_ConcurrentAddTool(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	source := &mockToolSet{toolList: []tools.Tool{{Name: "tool1", Description: "First tool"}}}
	dt := New()
	dt.AddSource(source, true, nil)

	var activated, alreadyActive atomic.Int32
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			result, err := dt.handleAddTool(ctx, AddToolArgs{Name: "tool1"})
			if err != nil {
				t.Error(err)
				return
			}
			switch {
			case strings.Contains(result.Output, "has been activated"):
				activated.Add(1)
			case strings.Contains(result.Output, "already active"):
				alreadyActive.Add(1)
			default:
				t.Errorf("unexpected outcome: %s", result.Output)
			}
		})
	}
	wg.Wait()

	assert.Equal(t, int32(1), activated.Load(), "exactly one call must report the activation")
	assert.Equal(t, int32(15), alreadyActive.Load())
	currentTools, err := dt.Tools(ctx)
	require.NoError(t, err)
	assert.Len(t, currentTools, 3) // search_tool, add_tool, tool1 — never duplicated
}

// The catalog exposes every deferred tool, handler included, before any
// add_tool call, so a provider-native tool search can dispatch straight
// into it. Activation does not change it: the host keeps the declaration
// stable and resolves the duplicate with the regular list itself.
func TestDeferredToolset_CatalogTools(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	handler := tools.NewHandler(func(context.Context, struct{}) (*tools.ToolCallResult, error) {
		return tools.ResultSuccess("ran"), nil
	})
	source := &mockToolSet{toolList: []tools.Tool{
		{Name: "write_file", Description: "Writes", Handler: handler},
		{Name: "kept", Description: "Always exposed"},
		{Name: "read_file", Description: "Reads", Handler: handler},
	}}
	slow := &mockToolSet{toolList: []tools.Tool{{Name: "slow_tool", Handler: handler}}}
	slow.notStarted.Store(true)

	dt := New()
	dt.AddSource(source, false, []string{"read_file", "write_file"})
	dt.AddSource(slow, true, nil)

	catalog, err := dt.CatalogTools(ctx)
	require.NoError(t, err)
	require.Len(t, catalog, 2)
	assert.Equal(t, "read_file", catalog[0].Name)
	assert.Equal(t, "write_file", catalog[1].Name)
	for _, tool := range catalog {
		require.NotNil(t, tool.Handler, tool.Name)
		result, err := tool.Handler(ctx, tools.ToolCall{}, tools.NopRuntime{})
		require.NoError(t, err)
		assert.Equal(t, "ran", result.Output)
	}

	slow.notStarted.Store(false)
	result, err := dt.handleAddTool(ctx, AddToolArgs{Name: "read_file"})
	require.NoError(t, err)
	assert.Contains(t, result.Output, "has been activated")

	catalog, err = dt.CatalogTools(ctx)
	require.NoError(t, err)
	assert.Equal(t, []string{"read_file", "slow_tool", "write_file"}, catalogNames(catalog))

	currentTools, err := dt.Tools(ctx)
	require.NoError(t, err)
	assert.Len(t, currentTools, 3) // search_tool, add_tool, read_file

	result, err = dt.handleSearchTool(ctx, SearchToolArgs{})
	require.NoError(t, err)
	assert.NotContains(t, result.Output, `"read_file"`, "search_tool only offers what add_tool can still activate")
}

func catalogNames(catalog []tools.Tool) []string {
	names := make([]string, 0, len(catalog))
	for _, tool := range catalog {
		names = append(names, tool.Name)
	}
	return names
}

func TestDeferredToolset_SnapshotAndRestore(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	handler := tools.NewHandler(func(context.Context, struct{}) (*tools.ToolCallResult, error) {
		return tools.ResultSuccess("ok"), nil
	})
	source := &mockToolSet{toolList: []tools.Tool{
		{Name: "tool1", Description: "First tool", Handler: handler},
		{Name: "tool2", Description: "Second tool", Handler: handler},
	}}

	dt1 := New()
	dt1.AddSource(source, true, nil)

	snap, err := dt1.SnapshotState()
	require.NoError(t, err)
	assert.Empty(t, snap)

	_, err = dt1.handleAddTool(ctx, AddToolArgs{Name: "tool1"})
	require.NoError(t, err)

	snap, err = dt1.SnapshotState()
	require.NoError(t, err)
	assert.Equal(t, `["tool1"]`, snap)

	// New process / fresh deferred toolset restores tool1 without needing add_tool again.
	dt2 := New()
	dt2.AddSource(&mockToolSet{toolList: source.toolList}, true, nil)
	require.NoError(t, dt2.RestoreState(ctx, snap))

	restoredTools, err := dt2.Tools(ctx)
	require.NoError(t, err)
	assert.Equal(t, []string{ToolNameSearchTool, ToolNameAddTool, "tool1"}, catalogNames(restoredTools))

	searchRes, err := dt2.handleSearchTool(ctx, SearchToolArgs{Query: "tool"})
	require.NoError(t, err)
	assert.Contains(t, searchRes.Output, "tool2")
	assert.NotContains(t, searchRes.Output, `"tool1"`)

	// Invalid JSON leaves active state intact.
	require.Error(t, dt2.RestoreState(ctx, "{bad"))
	snapAfterErr, err := dt2.SnapshotState()
	require.NoError(t, err)
	assert.Equal(t, `["tool1"]`, snapAfterErr)

	// Empty state clears previously activated tools.
	require.NoError(t, dt2.RestoreState(ctx, ""))
	clearedTools, err := dt2.Tools(ctx)
	require.NoError(t, err)
	assert.Equal(t, []string{ToolNameSearchTool, ToolNameAddTool}, catalogNames(clearedTools))
	snapCleared, err := dt2.SnapshotState()
	require.NoError(t, err)
	assert.Empty(t, snapCleared)
}

func TestDeferredToolset_RestoreSlowSource(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	slow := &mockToolSet{toolList: []tools.Tool{{Name: "slow_tool", Description: "Slow"}}}
	slow.notStarted.Store(true)
	ready := &mockToolSet{toolList: []tools.Tool{{Name: "ready_tool", Description: "Ready"}}}

	dt := New()
	dt.AddSource(slow, true, nil)
	dt.AddSource(ready, true, nil)

	require.NoError(t, dt.RestoreState(ctx, `["slow_tool","ready_tool"]`))

	// ready_tool is immediately active, and slow_tool remains in the snapshot while starting.
	current, err := dt.Tools(ctx)
	require.NoError(t, err)
	assert.Equal(t, []string{ToolNameSearchTool, ToolNameAddTool, "ready_tool"}, catalogNames(current))

	snap, err := dt.SnapshotState()
	require.NoError(t, err)
	assert.Equal(t, `["ready_tool","slow_tool"]`, snap)

	// Once slow finishes starting, Tools activates slow_tool automatically.
	slow.notStarted.Store(false)
	current, err = dt.Tools(ctx)
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{ToolNameSearchTool, ToolNameAddTool, "ready_tool", "slow_tool"}, catalogNames(current))
}
