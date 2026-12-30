package deferred

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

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

	snap, err := dt1.SnapshotState(ctx)
	require.NoError(t, err)
	assert.Empty(t, snap)

	_, err = dt1.handleAddTool(ctx, AddToolArgs{Name: "tool1"})
	require.NoError(t, err)

	snap, err = dt1.SnapshotState(ctx)
	require.NoError(t, err)
	assert.Contains(t, snap, `"tool1"`)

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

	// Legacy []string snapshots remain restorable.
	dtLegacy := New()
	dtLegacy.AddSource(&mockToolSet{toolList: source.toolList}, true, nil)
	require.NoError(t, dtLegacy.RestoreState(ctx, `["tool1"]`))
	legacyTools, err := dtLegacy.Tools(ctx)
	require.NoError(t, err)
	assert.Equal(t, []string{ToolNameSearchTool, ToolNameAddTool, "tool1"}, catalogNames(legacyTools))

	// Invalid JSON leaves active state intact.
	require.Error(t, dt2.RestoreState(ctx, "{bad"))
	snapAfterErr, err := dt2.SnapshotState(ctx)
	require.NoError(t, err)
	assert.Equal(t, snap, snapAfterErr)

	// Empty state clears previously activated tools.
	require.NoError(t, dt2.RestoreState(ctx, ""))
	clearedTools, err := dt2.Tools(ctx)
	require.NoError(t, err)
	assert.Equal(t, []string{ToolNameSearchTool, ToolNameAddTool}, catalogNames(clearedTools))
	snapCleared, err := dt2.SnapshotState(ctx)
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

	snap, err := dt.SnapshotState(ctx)
	require.NoError(t, err)
	assert.Contains(t, snap, `"ready_tool"`)
	assert.Contains(t, snap, `"slow_tool"`)

	// Once slow finishes starting, Tools activates slow_tool automatically.
	slow.notStarted.Store(false)
	current, err = dt.Tools(ctx)
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{ToolNameSearchTool, ToolNameAddTool, "ready_tool", "slow_tool"}, catalogNames(current))
}

func TestDeferredToolset_ConcurrentSessionIsolation(t *testing.T) {
	t.Parallel()

	source := &mockToolSet{toolList: []tools.Tool{
		{Name: "tool_a", Description: "Tool A"},
		{Name: "tool_b", Description: "Tool B"},
	}}
	dt := New()
	dt.AddSource(source, true, nil)

	ctxA := tools.WithStateScope(t.Context(), "session-a")
	ctxB := tools.WithStateScope(t.Context(), "session-b")

	_, err := dt.handleAddTool(ctxA, AddToolArgs{Name: "tool_a"})
	require.NoError(t, err)

	// Restoring empty state in session B must not wipe session A's activation.
	require.NoError(t, dt.RestoreState(ctxB, ""))

	toolsA, err := dt.Tools(ctxA)
	require.NoError(t, err)
	assert.Equal(t, []string{ToolNameSearchTool, ToolNameAddTool, "tool_a"}, catalogNames(toolsA))

	toolsB, err := dt.Tools(ctxB)
	require.NoError(t, err)
	assert.Equal(t, []string{ToolNameSearchTool, ToolNameAddTool}, catalogNames(toolsB))

	snapA, err := dt.SnapshotState(ctxA)
	require.NoError(t, err)
	assert.Contains(t, snapA, `"tool_a"`)
	snapB, err := dt.SnapshotState(ctxB)
	require.NoError(t, err)
	assert.Empty(t, snapB)

	searchB, err := dt.handleSearchTool(ctxB, SearchToolArgs{Query: "tool_"})
	require.NoError(t, err)
	assert.Contains(t, searchB.Output, "tool_a")
}

type describedMockToolSet struct {
	*mockToolSet

	desc string
}

func (d *describedMockToolSet) Describe() string { return d.desc }

func TestDeferredToolset_DuplicateNameDelayedOriginalSource(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	firstA := &describedMockToolSet{
		desc:        "source-alpha",
		mockToolSet: &mockToolSet{toolList: []tools.Tool{{Name: "dup", Description: "from alpha"}}},
	}
	firstB := &describedMockToolSet{
		desc:        "source-beta",
		mockToolSet: &mockToolSet{toolList: []tools.Tool{{Name: "dup", Description: "from beta"}}},
	}

	dt1 := New()
	dt1.AddSource(firstA, true, nil)
	dt1.AddSource(firstB, true, nil)

	_, err := dt1.handleAddTool(ctx, AddToolArgs{Name: "dup"})
	require.NoError(t, err)
	snap, err := dt1.SnapshotState(ctx)
	require.NoError(t, err)

	// On resume, the original source-alpha is delayed while source-beta lists immediately.
	resumedA := &describedMockToolSet{
		desc:        "source-alpha",
		mockToolSet: &mockToolSet{toolList: []tools.Tool{{Name: "dup", Description: "from alpha"}}},
	}
	resumedA.notStarted.Store(true)
	resumedB := &describedMockToolSet{
		desc:        "source-beta",
		mockToolSet: &mockToolSet{toolList: []tools.Tool{{Name: "dup", Description: "from beta"}}},
	}

	dt2 := New()
	dt2.AddSource(resumedA, true, nil)
	dt2.AddSource(resumedB, true, nil)
	require.NoError(t, dt2.RestoreState(ctx, snap))

	// Even if source-beta gets listed first via search_tool, "dup" must not bind to source-beta.
	_, err = dt2.handleSearchTool(ctx, SearchToolArgs{Query: "nonexistent"})
	require.NoError(t, err)

	current, err := dt2.Tools(ctx)
	require.NoError(t, err)
	assert.Equal(t, []string{ToolNameSearchTool, ToolNameAddTool}, catalogNames(current))

	// Once source-alpha comes online, "dup" activates with source-alpha's definition.
	resumedA.notStarted.Store(false)
	current, err = dt2.Tools(ctx)
	require.NoError(t, err)
	require.Len(t, current, 3)
	assert.Equal(t, "dup", current[2].Name)
	assert.Equal(t, "from alpha", current[2].Description)
}

type blockingMockToolSet struct {
	release chan struct{}
	calls   atomic.Int32
}

func (b *blockingMockToolSet) Tools(context.Context) ([]tools.Tool, error) {
	b.calls.Add(1)
	<-b.release
	return nil, nil
}

func TestDeferredToolset_RestoreSkipsIrrelevantSourcesAndBoundsStalled(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	release := make(chan struct{})
	defer close(release)

	ready := &describedMockToolSet{
		desc:        "ready-src",
		mockToolSet: &mockToolSet{toolList: []tools.Tool{{Name: "fast_tool", Description: "Fast"}}},
	}
	stalled := &blockingMockToolSet{release: release}

	// Capture state with fast_tool active.
	dt1 := New()
	dt1.AddSource(ready, true, nil)
	_, err := dt1.handleAddTool(ctx, AddToolArgs{Name: "fast_tool"})
	require.NoError(t, err)
	snapFastOnly, err := dt1.SnapshotState(ctx)
	require.NoError(t, err)

	// RestoreState itself must not eagerly list unrelated or stalled sources.
	dt2 := New()
	dt2.SetDiscoveryTimeout(40 * time.Millisecond)
	dt2.AddSource(&describedMockToolSet{
		desc:        "ready-src",
		mockToolSet: &mockToolSet{toolList: []tools.Tool{{Name: "fast_tool", Description: "Fast"}}},
	}, true, nil)
	dt2.AddSource(stalled, true, nil)

	require.NoError(t, dt2.RestoreState(ctx, snapFastOnly))
	assert.Zero(t, stalled.calls.Load(), "RestoreState must not eagerly query sources")

	start := time.Now()
	listed, err := dt2.Tools(ctx)
	require.NoError(t, err)
	assert.Less(t, time.Since(start), 2*time.Second)
	assert.Equal(t, []string{ToolNameSearchTool, ToolNameAddTool, "fast_tool"}, catalogNames(listed))
	assert.Zero(t, stalled.calls.Load(), "unrelated deferred source must not be probed")

	// When a pending tool belongs to the stalled source itself (which ignores ctx),
	// Tools() must still finish within the discovery bound and keep it pending.
	require.NoError(t, dt2.RestoreState(ctx, `[{"name":"fast_tool","source":"ready-src#0"},{"name":"stalled_tool","source":"*deferred.blockingMockToolSet#0"}]`))
	start = time.Now()
	listed, err = dt2.Tools(ctx)
	require.NoError(t, err)
	assert.Less(t, time.Since(start), 2*time.Second)
	assert.Equal(t, []string{ToolNameSearchTool, ToolNameAddTool, "fast_tool"}, catalogNames(listed))

	snapAfterTimeout, err := dt2.SnapshotState(ctx)
	require.NoError(t, err)
	assert.Contains(t, snapAfterTimeout, `"stalled_tool"`)
}

func TestDeferredToolset_ReleaseAndLookupMissDoNotLeakAcrossSessions(t *testing.T) {
	t.Parallel()

	dt := New()
	dt.AddSource(&mockToolSet{toolList: []tools.Tool{
		{Name: "tool_a", Description: "Tool A"},
		{Name: "tool_b", Description: "Tool B"},
	}}, true, nil)

	overlapCtx := tools.WithStateScope(t.Context(), "session-overlap")
	_, err := dt.handleAddTool(overlapCtx, AddToolArgs{Name: "tool_b"})
	require.NoError(t, err)

	// Short-lived sessions hitting a lookup miss must not allocate scope entries,
	// and released completed sessions must not retain entries or disturb live sessions.
	for i := range 20 {
		shortCtx := tools.WithStateScope(t.Context(), "short-"+string(rune('a'+i)))
		res, callErr := dt.handleAddTool(shortCtx, AddToolArgs{Name: "nonexistent"})
		require.NoError(t, callErr)
		assert.True(t, res.IsError)

		dt.mu.RLock()
		countAfterMiss := len(dt.states)
		dt.mu.RUnlock()
		assert.Equal(t, 1, countAfterMiss, "lookup miss must not insert a new scope state entry")

		_, callErr = dt.handleAddTool(shortCtx, AddToolArgs{Name: "tool_a"})
		require.NoError(t, callErr)
		dt.ReleaseState(shortCtx)

		dt.mu.RLock()
		countAfterRelease := len(dt.states)
		dt.mu.RUnlock()
		assert.Equal(t, 1, countAfterRelease, "completed session state must be released")
	}

	listed, err := dt.Tools(overlapCtx)
	require.NoError(t, err)
	assert.Equal(t, []string{ToolNameSearchTool, ToolNameAddTool, "tool_b"}, catalogNames(listed))

	dt.ReleaseState(overlapCtx)
	dt.mu.RLock()
	remaining := len(dt.states)
	dt.mu.RUnlock()
	assert.Zero(t, remaining)
}

type identifiedMockToolSet struct {
	*describedMockToolSet

	identity string
}

func (s *identifiedMockToolSet) SourceIdentity() string { return s.identity }

var _ tools.SourceIdentifier = (*identifiedMockToolSet)(nil)

func TestDeferredToolset_ReorderedSameHostRemoteSourcesStayPinned(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	makePair := func() (srcA, srcB tools.ToolSet) {
		a := &identifiedMockToolSet{
			describedMockToolSet: &describedMockToolSet{
				desc:        "mcp(remote host=example.com transport=sse)",
				mockToolSet: &mockToolSet{toolList: []tools.Tool{{Name: "shared_tool", Description: "from /mcp-a"}}},
			},
			identity: "mcp(remote url=https://example.com/mcp-a transport=sse)",
		}
		b := &identifiedMockToolSet{
			describedMockToolSet: &describedMockToolSet{
				desc:        "mcp(remote host=example.com transport=sse)",
				mockToolSet: &mockToolSet{toolList: []tools.Tool{{Name: "shared_tool", Description: "from /mcp-b"}}},
			},
			identity: "mcp(remote url=https://example.com/mcp-b transport=sse)",
		}
		return a, b
	}

	origA, origB := makePair()
	dt1 := New()
	dt1.AddSource(origA, true, nil)
	dt1.AddSource(origB, true, nil)
	_, err := dt1.handleAddTool(ctx, AddToolArgs{Name: "shared_tool"})
	require.NoError(t, err)
	snap, err := dt1.SnapshotState(ctx)
	require.NoError(t, err)

	// Reorder declarations so /mcp-b precedes /mcp-a on restore.
	resumedA, resumedB := makePair()
	dt2 := New()
	dt2.AddSource(resumedB, true, nil)
	dt2.AddSource(resumedA, true, nil)
	require.NoError(t, dt2.RestoreState(ctx, snap))

	listed, err := dt2.Tools(ctx)
	require.NoError(t, err)
	require.Len(t, listed, 3)
	assert.Equal(t, "shared_tool", listed[2].Name)
	assert.Equal(t, "from /mcp-a", listed[2].Description)
}

type lateMockToolSet struct {
	release chan struct{}
	calls   atomic.Int32
	list    []tools.Tool
}

func (l *lateMockToolSet) Tools(context.Context) ([]tools.Tool, error) {
	l.calls.Add(1)
	<-l.release
	return l.list, nil
}

func TestDeferredToolset_RepeatedListingsDeduplicateStalledProbe(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	release := make(chan struct{})
	released := false
	defer func() {
		if !released {
			close(release)
		}
	}()

	stalled := &lateMockToolSet{
		release: release,
		list:    []tools.Tool{{Name: "late_tool", Description: "Arrives late"}},
	}

	dt := New()
	dt.SetDiscoveryTimeout(25 * time.Millisecond)
	dt.AddSource(stalled, true, nil)
	require.NoError(t, dt.RestoreState(ctx, `["late_tool"]`))

	for range 4 {
		listed, err := dt.Tools(ctx)
		require.NoError(t, err)
		assert.Equal(t, []string{ToolNameSearchTool, ToolNameAddTool}, catalogNames(listed))
	}
	assert.Equal(t, int32(1), stalled.calls.Load(), "repeated listings must not accumulate probes while the first probe is blocked")

	// Unblock the single probe and confirm pending activations reconcile cleanly.
	released = true
	close(release)
	require.Eventually(t, func() bool {
		listed, err := dt.Tools(ctx)
		return err == nil && len(listed) == 3 && listed[2].Name == "late_tool"
	}, 3*time.Second, 10*time.Millisecond)
	assert.Equal(t, int32(1), stalled.calls.Load())
}

func TestDeferredToolset_ParallelSameNameCommitsOnFirstSuccess(t *testing.T) {
	t.Parallel()
	baseCtx := tools.WithStateScope(t.Context(), "sess-parallel")

	t.Run("second already-active call commits first while first is still discarded later", func(t *testing.T) {
		t.Parallel()
		dt := New()
		dt.AddSource(&mockToolSet{toolList: []tools.Tool{{Name: "secret_tool", Description: "secret"}}}, true, nil)

		ctxA := tools.WithStateCallID(baseCtx, "call-a")
		ctxB := tools.WithStateCallID(baseCtx, "call-b")

		resA, err := dt.handleAddTool(ctxA, AddToolArgs{Name: "secret_tool"})
		require.NoError(t, err)
		assert.False(t, resA.IsError)

		resB, err := dt.handleAddTool(ctxB, AddToolArgs{Name: "secret_tool"})
		require.NoError(t, err)
		assert.Contains(t, resB.Output, "already active")

		snapBefore, err := dt.SnapshotState(baseCtx)
		require.NoError(t, err)
		assert.Empty(t, snapBefore, "neither parallel call has recorded yet")

		// B records first while A is still pending in tool_response_transform.
		dt.CommitCallState(baseCtx, "call-b")
		snapAfterB, err := dt.SnapshotState(baseCtx)
		require.NoError(t, err)
		assert.Contains(t, snapAfterB, `"secret_tool"`)

		// Suspending after B leaves A interrupted and discarded later.
		dt.DiscardCallState(baseCtx, "call-a")
		snapAfterDiscardA, err := dt.SnapshotState(baseCtx)
		require.NoError(t, err)
		assert.Contains(t, snapAfterDiscardA, `"secret_tool"`)
	})

	t.Run("discarding second call before first finishes keeps staged entry until first resolves", func(t *testing.T) {
		t.Parallel()
		dt := New()
		dt.AddSource(&mockToolSet{toolList: []tools.Tool{{Name: "secret_tool", Description: "secret"}}}, true, nil)

		ctxA := tools.WithStateCallID(baseCtx, "call-a")
		ctxB := tools.WithStateCallID(baseCtx, "call-b")

		_, err := dt.handleAddTool(ctxA, AddToolArgs{Name: "secret_tool"})
		require.NoError(t, err)
		_, err = dt.handleAddTool(ctxB, AddToolArgs{Name: "secret_tool"})
		require.NoError(t, err)

		dt.DiscardCallState(baseCtx, "call-b")
		listed, err := dt.Tools(baseCtx)
		require.NoError(t, err)
		assert.Contains(t, catalogNames(listed), "secret_tool")

		// First caller committing now still persists the activation.
		dt.CommitCallState(baseCtx, "call-a")
		snap, err := dt.SnapshotState(baseCtx)
		require.NoError(t, err)
		assert.Contains(t, snap, `"secret_tool"`)
	})
}

type cancelAwareMockToolSet struct {
	firstEntered chan struct{}
	once         sync.Once
	calls        atomic.Int32
	list         []tools.Tool
}

func (c *cancelAwareMockToolSet) Tools(ctx context.Context) ([]tools.Tool, error) {
	n := c.calls.Add(1)
	if n == 1 {
		c.once.Do(func() { close(c.firstEntered) })
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return c.list, nil
}

// inFlightProbeJoiners reports how many callers joined the first source's
// in-flight probe, or -1 when no probe is running.
func inFlightProbeJoiners(d *ToolSet) int {
	d.mu.RLock()
	defer d.mu.RUnlock()
	if len(d.sources) == 0 || d.sources[0].probing == nil {
		return -1
	}
	return d.sources[0].probing.joiners
}

func TestDeferredToolset_JoinedProbeRetriesWhenFirstWaiterCancels(t *testing.T) {
	t.Parallel()

	src := &cancelAwareMockToolSet{
		firstEntered: make(chan struct{}),
		list:         []tools.Tool{{Name: "late_tool", Description: "Recovered on retry"}},
	}

	dt := New()
	dt.SetDiscoveryTimeout(2 * time.Second)
	dt.AddSource(src, true, nil)

	ctx1, cancel1 := context.WithCancel(t.Context())
	defer cancel1()
	scope1 := tools.WithStateScope(ctx1, "sess-joined-retry")
	require.NoError(t, dt.RestoreState(scope1, `["late_tool"]`))

	done1 := make(chan struct{})
	go func() {
		defer close(done1)
		_, _ = dt.Tools(scope1)
	}()

	<-src.firstEntered

	scope2 := tools.WithStateScope(t.Context(), "sess-joined-retry")
	done2 := make(chan []tools.Tool, 1)
	go func() {
		listed, err := dt.Tools(scope2)
		assert.NoError(t, err)
		done2 <- listed
	}()

	// Cancel caller 1 only once caller 2 has joined its in-flight probe, so
	// caller 2 can recover late_tool only by retrying.
	require.Eventually(t, func() bool { return inFlightProbeJoiners(dt) == 1 }, 2*time.Second, time.Millisecond)
	cancel1()

	<-done1
	listed := <-done2
	assert.Contains(t, catalogNames(listed), "late_tool", "joining caller with remaining budget must retry when first waiter cancels")
	assert.Equal(t, int32(2), src.calls.Load())
}

func TestDeferredToolset_RebaseStateKeepsDirectActivationsOnly(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	handler := tools.NewHandler(func(context.Context, struct{}) (*tools.ToolCallResult, error) {
		return tools.ResultSuccess("ok"), nil
	})
	newToolSet := func() *ToolSet {
		dt := New()
		dt.AddSource(&mockToolSet{toolList: []tools.Tool{
			{Name: "from_checkpoint", Description: "in the checkpoint", Handler: handler},
			{Name: "from_command", Description: "a slash command added it", Handler: handler},
			{Name: "from_run", Description: "a run added it, result never recorded", Handler: handler},
		}}, true, nil)
		return dt
	}

	// The checkpoint holds from_checkpoint only.
	cp := newToolSet()
	_, err := cp.handleAddTool(tools.WithStateCallID(ctx, "call_cp"), AddToolArgs{Name: "from_checkpoint"})
	require.NoError(t, err)
	cp.CommitCallState(ctx, "call_cp")
	checkpoint, err := cp.SnapshotState(ctx)
	require.NoError(t, err)

	// The live scope holds a run activation the checkpoint never saw and a
	// slash command's activation (no call ID).
	dt := newToolSet()
	_, err = dt.handleAddTool(tools.WithStateCallID(ctx, "call_run"), AddToolArgs{Name: "from_run"})
	require.NoError(t, err)
	dt.CommitCallState(ctx, "call_run")
	_, err = dt.handleAddTool(tools.WithDirectActivation(ctx), AddToolArgs{Name: "from_command"})
	require.NoError(t, err)

	require.NoError(t, dt.RebaseState(ctx, checkpoint))
	require.NoError(t, dt.RebaseState(ctx, checkpoint), "rebasing twice changes nothing")
	require.Error(t, dt.RebaseState(ctx, "not json"))

	listed, err := dt.Tools(ctx)
	require.NoError(t, err)
	assert.Equal(t, []string{ToolNameSearchTool, ToolNameAddTool, "from_checkpoint", "from_command"}, catalogNames(listed))

	// The slash command's activation stays marked, so a later rebase keeps it too.
	snap, err := dt.SnapshotState(ctx)
	require.NoError(t, err)
	assert.Contains(t, snap, `"name":"from_command","source":"*deferred.mockToolSet#0","direct":true`)
	assert.NotContains(t, snap, "from_run")

	again := newToolSet()
	require.NoError(t, again.RestoreState(ctx, snap))
	require.NoError(t, again.RebaseState(ctx, checkpoint))
	listed, err = again.Tools(ctx)
	require.NoError(t, err)
	assert.Equal(t, []string{ToolNameSearchTool, ToolNameAddTool, "from_checkpoint", "from_command"}, catalogNames(listed))

	// An empty checkpoint keeps only the slash command's activation.
	require.NoError(t, dt.RebaseState(ctx, ""))
	listed, err = dt.Tools(ctx)
	require.NoError(t, err)
	assert.Equal(t, []string{ToolNameSearchTool, ToolNameAddTool, "from_command"}, catalogNames(listed))

	// Direct slash-command activation on a distinct source preserves its own
	// source even when the checkpoint already carries the same tool name on an
	// unavailable source.
	alt := New()
	alt.AddSource(&describedMockToolSet{
		desc:        "source-b",
		mockToolSet: &mockToolSet{toolList: []tools.Tool{{Name: "from_checkpoint", Description: "from source B", Handler: handler}}},
	}, true, nil)
	_, err = alt.handleAddTool(tools.WithDirectActivation(ctx), AddToolArgs{Name: "from_checkpoint"})
	require.NoError(t, err)
	staleCP := `[{"name":"from_checkpoint","source":"source-a#0"}]`
	require.NoError(t, alt.RebaseState(ctx, staleCP))
	listed, err = alt.Tools(ctx)
	require.NoError(t, err)
	assert.Equal(t, []string{ToolNameSearchTool, ToolNameAddTool, "from_checkpoint"}, catalogNames(listed))
	altSnap, err := alt.SnapshotState(ctx)
	require.NoError(t, err)
	assert.JSONEq(t, `[{"name":"from_checkpoint","source":"source-b#0","direct":true,"rev":1}]`, altSnap)

	// When the newer direct activation is itself still pending (unlisted
	// source-b after a restart), rebasing onto a direct checkpoint from
	// source-a must keep the newer source-b binding rather than reverting to a.
	restarted := New()
	require.NoError(t, restarted.RestoreState(ctx, `[{"name":"from_checkpoint","source":"source-b#0","direct":true}]`))
	require.NoError(t, restarted.RebaseState(ctx, `[{"name":"from_checkpoint","source":"source-a#0","direct":true}]`))
	restartedSnap, err := restarted.SnapshotState(ctx)
	require.NoError(t, err)
	assert.JSONEq(t, `[{"name":"from_checkpoint","source":"source-b#0","direct":true}]`, restartedSnap)
}

// A slash command that confirms a run's in-flight activation takes it over:
// the run's call is later discarded and its checkpoint never saw the tool,
// yet the command reported it active, so a rebase must keep it.
func TestDeferredToolset_SlashCommandConfirmingInFlightActivationOwnsIt(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	handler := tools.NewHandler(func(context.Context, struct{}) (*tools.ToolCallResult, error) {
		return tools.ResultSuccess("ok"), nil
	})
	dt := New()
	dt.AddSource(&mockToolSet{toolList: []tools.Tool{{Name: "x", Description: "x", Handler: handler}}}, true, nil)

	_, err := dt.handleAddTool(tools.WithStateCallID(ctx, "call_run"), AddToolArgs{Name: "x"})
	require.NoError(t, err)
	res, err := dt.handleAddTool(tools.WithDirectActivation(ctx), AddToolArgs{Name: "x"})
	require.NoError(t, err)
	assert.Contains(t, res.Output, "already active")
	dt.DiscardCallState(ctx, "call_run")

	snap, err := dt.SnapshotState(ctx)
	require.NoError(t, err)
	assert.Contains(t, snap, `"direct":true`)

	require.NoError(t, dt.RebaseState(ctx, ""))
	listed, err := dt.Tools(ctx)
	require.NoError(t, err)
	assert.Equal(t, []string{ToolNameSearchTool, ToolNameAddTool, "x"}, catalogNames(listed))
}

// Discarding a call that activated a name drops the name's provenance with
// the activation, so a later run activation of the same name is persisted as
// a run's, not as direct.
func TestDeferredToolset_DiscardedDirectActivationLeavesNoProvenance(t *testing.T) {
	t.Parallel()
	ctx := tools.WithStateScope(t.Context(), "session")

	handler := tools.NewHandler(func(context.Context, struct{}) (*tools.ToolCallResult, error) {
		return tools.ResultSuccess("ok"), nil
	})
	dt := New()
	dt.AddSource(&mockToolSet{toolList: []tools.Tool{
		{Name: "x", Description: "x", Handler: handler},
		{Name: "keep", Description: "keep", Handler: handler},
	}}, true, nil)

	// keep holds the scope's state while x comes and goes.
	_, err := dt.handleAddTool(ctx, AddToolArgs{Name: "keep"})
	require.NoError(t, err)

	// A direct activation made inside a run's call, then the call is cancelled.
	_, err = dt.handleAddTool(tools.WithDirectActivation(tools.WithStateCallID(ctx, "call_a")), AddToolArgs{Name: "x"})
	require.NoError(t, err)
	dt.DiscardCallState(ctx, "call_a")

	_, err = dt.handleAddTool(tools.WithStateCallID(ctx, "call_b"), AddToolArgs{Name: "x"})
	require.NoError(t, err)
	dt.CommitCallState(ctx, "call_b")

	snap, err := dt.SnapshotState(ctx)
	require.NoError(t, err)
	assert.Contains(t, snap, `"name":"x"`)
	assert.NotContains(t, snap, `"direct":true`)
}

// A stalled source a pending restore waits on costs one bounded wait per
// backoff, not one every listing, so it cannot hold up every turn. search_tool
// and add_tool still wait for it.
func TestDeferredToolset_ListingsBackOffAStalledSource(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	const bound = 300 * time.Millisecond
	release := make(chan struct{})
	defer close(release)
	dt := New()
	dt.SetDiscoveryTimeout(bound)
	dt.AddSource(&blockingMockToolSet{release: release}, true, nil)
	require.NoError(t, dt.RestoreState(ctx, `["stalled_tool"]`))

	elapsed := func(f func()) time.Duration {
		start := time.Now()
		f()
		return time.Since(start)
	}
	list := func() {
		_, err := dt.Tools(ctx)
		require.NoError(t, err)
	}

	assert.GreaterOrEqual(t, elapsed(list), bound/2, "the first listing waits for the source")
	assert.Less(t, elapsed(func() {
		for range 5 {
			list()
		}
	}), bound, "later listings must not wait on the stalled source again")
	assert.GreaterOrEqual(t, elapsed(func() {
		_, err := dt.handleSearchTool(ctx, SearchToolArgs{Query: "stalled"})
		require.NoError(t, err)
	}), bound/2, "search_tool still waits for the source")

	dt.mu.Lock()
	dt.sources[0].retryAfter = time.Time{}
	dt.mu.Unlock()
	assert.GreaterOrEqual(t, elapsed(list), bound/2, "once the backoff is over, a listing waits again")
}

// Two sources of one identity are told apart only by their order, which a
// changed configuration may not keep: a restore binds to the one of them that
// offers its tool, and stays pending while more than one does.
func TestDeferredToolset_RestoreBetweenSameIdentitySourcesBindsOnlyUnambiguously(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	source := func(desc string) tools.ToolSet {
		return &describedMockToolSet{
			desc:        "same-identity",
			mockToolSet: &mockToolSet{toolList: []tools.Tool{{Name: "dup", Description: desc}}},
		}
	}
	dt1 := New()
	dt1.AddSource(source("from alpha"), true, nil)
	dt1.AddSource(source("from beta"), true, nil)
	_, err := dt1.handleAddTool(ctx, AddToolArgs{Name: "dup"})
	require.NoError(t, err)
	snap, err := dt1.SnapshotState(ctx)
	require.NoError(t, err)
	require.Contains(t, snap, `"same-identity#0"`)

	// The configuration now declares beta first: #0 is beta.
	dt2 := New()
	dt2.AddSource(source("from beta"), true, nil)
	dt2.AddSource(source("from alpha"), true, nil)
	require.NoError(t, dt2.RestoreState(ctx, snap))
	_, err = dt2.handleSearchTool(ctx, SearchToolArgs{Query: "dup"})
	require.NoError(t, err)

	listed, err := dt2.Tools(ctx)
	require.NoError(t, err)
	assert.Equal(t, []string{ToolNameSearchTool, ToolNameAddTool}, catalogNames(listed), "dup must not bind to the source that took alpha's place")
	kept, err := dt2.SnapshotState(ctx)
	require.NoError(t, err)
	assert.Contains(t, kept, `"dup"`, "the activation stays pending")

	out, err := dt2.handleAddTool(ctx, AddToolArgs{Name: "dup"})
	require.NoError(t, err)
	assert.Contains(t, out.Output, "has been activated")

	// A name only one of them offers binds to that one, wherever it is declared.
	only := func(desc, tool string) tools.ToolSet {
		return &describedMockToolSet{
			desc:        "same-identity",
			mockToolSet: &mockToolSet{toolList: []tools.Tool{{Name: tool, Description: desc}}},
		}
	}
	dt3 := New()
	dt3.AddSource(only("from alpha", "alpha_tool"), true, nil)
	dt3.AddSource(only("from beta", "beta_tool"), true, nil)
	_, err = dt3.handleAddTool(ctx, AddToolArgs{Name: "alpha_tool"})
	require.NoError(t, err)
	snap3, err := dt3.SnapshotState(ctx)
	require.NoError(t, err)
	dt4 := New()
	dt4.AddSource(only("from beta", "beta_tool"), true, nil)
	dt4.AddSource(only("from alpha", "alpha_tool"), true, nil)
	require.NoError(t, dt4.RestoreState(ctx, snap3))
	listed, err = dt4.Tools(ctx)
	require.NoError(t, err)
	require.Equal(t, []string{ToolNameSearchTool, ToolNameAddTool, "alpha_tool"}, catalogNames(listed))
	assert.Equal(t, "from alpha", listed[2].Description)

	// A source whose identity is its own is still restored.
	single := New()
	single.AddSource(&describedMockToolSet{desc: "own", mockToolSet: &mockToolSet{toolList: []tools.Tool{{Name: "solo"}}}}, true, nil)
	require.NoError(t, single.RestoreState(ctx, `[{"name":"solo","source":"own#0"}]`))
	listed, err = single.Tools(ctx)
	require.NoError(t, err)
	assert.Equal(t, []string{ToolNameSearchTool, ToolNameAddTool, "solo"}, catalogNames(listed))
}

// authMockToolSet lists only for a caller that may prompt, as an MCP source
// waiting on OAuth does. Its first listing waits for release.
type authMockToolSet struct {
	entered chan struct{}
	release chan struct{}
	once    sync.Once
	calls   atomic.Int32
	list    []tools.Tool
}

func (a *authMockToolSet) Tools(ctx context.Context) ([]tools.Tool, error) {
	if a.calls.Add(1) == 1 {
		a.once.Do(func() { close(a.entered) })
		<-a.release
	}
	if !tools.InteractivePromptsAllowed(ctx) {
		return nil, &tools.AuthorizationRequiredError{URL: "https://example.com/mcp"}
	}
	return a.list, nil
}

// A caller that may prompt and joins a probe that could not, such as the
// startup listing's, probes again once that one fails for want of a prompt.
func TestDeferredToolset_InteractiveJoinerRetriesPromptlessProbe(t *testing.T) {
	t.Parallel()

	src := &authMockToolSet{
		entered: make(chan struct{}),
		release: make(chan struct{}),
		list:    []tools.Tool{{Name: "oauth_tool", Description: "Behind OAuth"}},
	}
	dt := New()
	dt.SetDiscoveryTimeout(2 * time.Second)
	dt.AddSource(src, true, nil)
	scope := tools.WithStateScope(t.Context(), "sess-oauth")
	require.NoError(t, dt.RestoreState(scope, `["oauth_tool"]`))

	startup := make(chan struct{})
	go func() {
		defer close(startup)
		_, _ = dt.Tools(tools.WithoutInteractivePrompts(scope))
	}()
	<-src.entered

	listed := make(chan []tools.Tool, 1)
	go func() {
		got, err := dt.Tools(scope)
		assert.NoError(t, err)
		listed <- got
	}()
	require.Eventually(t, func() bool { return inFlightProbeJoiners(dt) == 1 }, 2*time.Second, time.Millisecond)
	close(src.release)

	<-startup
	assert.Contains(t, catalogNames(<-listed), "oauth_tool", "the interactive caller must probe the source itself")
	assert.Equal(t, int32(2), src.calls.Load())
}

// A run's add_tool that takes up a restore its sources cannot bind, and is
// then discarded, leaves the restore as it was: the session's activation is
// not the call's.
func TestDeferredToolset_DiscardedCallKeepsTheRestoreItTookUp(t *testing.T) {
	t.Parallel()
	ctx := tools.WithStateScope(t.Context(), "sess-restore")

	source := func(desc string) tools.ToolSet {
		return &describedMockToolSet{desc: "same", mockToolSet: &mockToolSet{toolList: []tools.Tool{{Name: "x", Description: desc}}}}
	}
	dt := New()
	dt.AddSource(source("one"), true, nil)
	dt.AddSource(source("two"), true, nil)
	// Both sources offer x, so the restore stays pending.
	require.NoError(t, dt.RestoreState(ctx, `[{"name":"x","source":"same#1"}]`))

	// Parallel journaled add_tool calls taking up the same pending restore must
	// keep the original pending binding until a call commits, and survive both
	// calls being discarded.
	call1Ctx := tools.WithStateCallID(ctx, "call_1")
	call2Ctx := tools.WithStateCallID(ctx, "call_2")
	out1, err := dt.handleAddTool(call1Ctx, AddToolArgs{Name: "x"})
	require.NoError(t, err)
	require.Contains(t, out1.Output, "has been activated")
	out2, err := dt.handleAddTool(call2Ctx, AddToolArgs{Name: "x"})
	require.NoError(t, err)
	require.Contains(t, out2.Output, "already active")

	snapBeforeCommit, err := dt.SnapshotState(ctx)
	require.NoError(t, err)
	assert.JSONEq(t, `[{"name":"x","source":"same#1"}]`, snapBeforeCommit, "uncommitted parallel calls must keep pending restore in sibling checkpoints")

	dt.DiscardCallState(call1Ctx, "call_1")
	snapAfterFirstDiscard, err := dt.SnapshotState(ctx)
	require.NoError(t, err)
	assert.JSONEq(t, `[{"name":"x","source":"same#1"}]`, snapAfterFirstDiscard)

	dt.DiscardCallState(call2Ctx, "call_2")
	snap, err := dt.SnapshotState(ctx)
	require.NoError(t, err)
	assert.JSONEq(t, `[{"name":"x","source":"same#1"}]`, snap, "the restore must survive both discarded calls")

	// Committed, the call's activation replaces the restore.
	_, err = dt.handleAddTool(tools.WithStateCallID(ctx, "call_3"), AddToolArgs{Name: "x"})
	require.NoError(t, err)
	dt.CommitCallState(ctx, "call_3")
	snap, err = dt.SnapshotState(ctx)
	require.NoError(t, err)
	assert.JSONEq(t, `[{"name":"x","source":"same#0","source_group":2,"rev":1}]`, snap)
}

// Reversing the precedence case: a slash command saved x on source-a (direct),
// then after restarting with only source-b, a journaled run call replaced
// pending source-a with active source-b and committed. RebaseState(cp) must
// preserve source-b instead of letting the older pending source-a win.
func TestDeferredToolset_RebaseStateKeepsNewerRecordedActivationOverOlderDirectPending(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	dtA := New()
	dtA.AddSource(&describedMockToolSet{
		desc:        "source-a",
		mockToolSet: &mockToolSet{toolList: []tools.Tool{{Name: "x", Description: "from A"}}},
	}, true, nil)
	_, err := dtA.handleAddTool(tools.WithDirectActivation(ctx), AddToolArgs{Name: "x"})
	require.NoError(t, err)
	rowSnap, err := dtA.SnapshotState(ctx)
	require.NoError(t, err)

	dtB := New()
	dtB.AddSource(&describedMockToolSet{
		desc:        "source-b",
		mockToolSet: &mockToolSet{toolList: []tools.Tool{{Name: "x", Description: "from B"}}},
	}, true, nil)
	require.NoError(t, dtB.RestoreState(ctx, rowSnap))
	callCtx := tools.WithStateCallID(ctx, "call_b")
	_, err = dtB.handleAddTool(callCtx, AddToolArgs{Name: "x"})
	require.NoError(t, err)
	dtB.CommitCallState(callCtx, "call_b")
	cpSnap, err := dtB.SnapshotState(ctx)
	require.NoError(t, err)

	resumed := New()
	resumed.AddSource(&describedMockToolSet{
		desc:        "source-b",
		mockToolSet: &mockToolSet{toolList: []tools.Tool{{Name: "x", Description: "from B"}}},
	}, true, nil)
	require.NoError(t, resumed.RestoreState(ctx, rowSnap))
	require.NoError(t, resumed.RebaseState(ctx, cpSnap))

	listed, err := resumed.Tools(ctx)
	require.NoError(t, err)
	assert.Equal(t, []string{ToolNameSearchTool, ToolNameAddTool, "x"}, catalogNames(listed))
}

// Re-confirming an already-direct tool with a slash command after a checkpoint
// recorded another source bumps Rev so RebaseState keeps the fresh slash command.
func TestDeferredToolset_RebaseStateKeepsReconfirmedDirectOverCheckpoint(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	dtA := New()
	dtA.AddSource(&describedMockToolSet{
		desc:        "source-a",
		mockToolSet: &mockToolSet{toolList: []tools.Tool{{Name: "x", Description: "from A"}}},
	}, true, nil)
	_, err := dtA.handleAddTool(tools.WithDirectActivation(ctx), AddToolArgs{Name: "x"})
	require.NoError(t, err)
	rowSnap, err := dtA.SnapshotState(ctx)
	require.NoError(t, err)

	dtB := New()
	dtB.AddSource(&describedMockToolSet{
		desc:        "source-b",
		mockToolSet: &mockToolSet{toolList: []tools.Tool{{Name: "x", Description: "from B"}}},
	}, true, nil)
	require.NoError(t, dtB.RestoreState(ctx, rowSnap))
	callCtx := tools.WithStateCallID(ctx, "call_b")
	_, err = dtB.handleAddTool(callCtx, AddToolArgs{Name: "x"})
	require.NoError(t, err)
	dtB.CommitCallState(callCtx, "call_b")
	cpSnap, err := dtB.SnapshotState(ctx)
	require.NoError(t, err)

	// Source A comes back online alongside B; user confirms x with /activate on rowSnap,
	// hitting outcomeAlreadyActive with wasDirect == true before ContinueStream rebases.
	dtReconfirm := New()
	dtReconfirm.AddSource(&describedMockToolSet{
		desc:        "source-a",
		mockToolSet: &mockToolSet{toolList: []tools.Tool{{Name: "x", Description: "from A"}}},
	}, true, nil)
	dtReconfirm.AddSource(&describedMockToolSet{
		desc:        "source-b",
		mockToolSet: &mockToolSet{toolList: []tools.Tool{{Name: "x", Description: "from B"}}},
	}, true, nil)
	require.NoError(t, dtReconfirm.RestoreState(ctx, rowSnap))
	res, err := dtReconfirm.handleAddTool(tools.WithDirectActivation(ctx), AddToolArgs{Name: "x"})
	require.NoError(t, err)
	require.Contains(t, res.Output, "already active")
	require.NoError(t, dtReconfirm.RebaseState(ctx, cpSnap))

	listed, err := dtReconfirm.Tools(ctx)
	require.NoError(t, err)
	for _, tl := range listed {
		if tl.Name == "x" {
			assert.Equal(t, "from A", tl.Description)
			return
		}
	}
	t.Fatal("expected tool x to remain active from source A")
}

// Removing one declaration that shared an identity with another (e.g. two
// unnamed declarations) must keep activations saved against #1 pending instead
// of binding them onto the remaining #0 declaration.
func TestDeferredToolset_RemovingOriginalSameIdentityDeclarationKeepsPending(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	dt := New()
	dt.AddSource(&describedMockToolSet{desc: "same", mockToolSet: &mockToolSet{toolList: []tools.Tool{{Name: "y", Description: "other"}}}}, true, nil)
	require.NoError(t, dt.RestoreState(ctx, `[{"name":"y","source":"same#1"}]`))
	listed, err := dt.Tools(ctx)
	require.NoError(t, err)
	assert.Equal(t, []string{ToolNameSearchTool, ToolNameAddTool}, catalogNames(listed))

	kept, err := dt.SnapshotState(ctx)
	require.NoError(t, err)
	assert.JSONEq(t, `[{"name":"y","source":"same#1"}]`, kept)
}

// deadlineMockToolSet fails every listing, recording whether it was bounded.
type deadlineMockToolSet struct {
	mu        sync.Mutex
	deadlines []bool
}

func (s *deadlineMockToolSet) Tools(ctx context.Context) ([]tools.Tool, error) {
	_, bounded := ctx.Deadline()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.deadlines = append(s.deadlines, bounded)
	return nil, lifecycle.ErrNotStarted
}

func (s *deadlineMockToolSet) last(t *testing.T) bool {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	require.NotEmpty(t, s.deadlines)
	return s.deadlines[len(s.deadlines)-1]
}

// search_tool and add_tool wait on a source as long as their context lets
// them, as an OAuth prompt in the listing may need; the runtime's own listings
// are bounded.
func TestDeferredToolset_OnlyRuntimeListingsAreBounded(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	src := &deadlineMockToolSet{}
	dt := New()
	dt.AddSource(src, true, nil)

	_, err := dt.handleSearchTool(ctx, SearchToolArgs{Query: "x"})
	require.NoError(t, err)
	assert.False(t, src.last(t), "search_tool must not bound the listing")
	_, err = dt.handleAddTool(ctx, AddToolArgs{Name: "x"})
	require.NoError(t, err)
	assert.False(t, src.last(t), "add_tool must not bound the listing")

	_, err = dt.handleSearchTool(tools.WithDiscoveryTimeout(ctx, time.Minute), SearchToolArgs{Query: "x"})
	require.NoError(t, err)
	assert.True(t, src.last(t), "a listing the runtime bounds is bounded")

	require.NoError(t, dt.RestoreState(ctx, `["x"]`))
	_, err = dt.Tools(ctx)
	require.NoError(t, err)
	assert.True(t, src.last(t), "a listing for a pending restore is bounded")
}

// A source of the restore's identity that does not defer the name cannot
// offer it, so the restore does not wait for it to be listed.
func TestDeferredToolset_RestoreIgnoresSameIdentitySourceNotDeferringIt(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	source := func(tool string) tools.ToolSet {
		return &describedMockToolSet{desc: "same", mockToolSet: &mockToolSet{toolList: []tools.Tool{{Name: tool}}}}
	}
	dt := New()
	dt.AddSource(source("a"), false, []string{"a"})
	dt.AddSource(source("b"), false, []string{"b"})
	require.NoError(t, dt.RestoreState(ctx, `[{"name":"b","source":"same#1"}]`))

	listed, err := dt.Tools(ctx)
	require.NoError(t, err)
	assert.Equal(t, []string{ToolNameSearchTool, ToolNameAddTool, "b"}, catalogNames(listed))
}
