package todotool

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/docker/portcullis"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/hooks"
	"github.com/docker/docker-agent/pkg/hooks/builtins"
	"github.com/docker/docker-agent/pkg/internal/portcullistest"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tools"
	todo "github.com/docker/docker-agent/pkg/tools/builtin/todo/types"
)

func TestSetTodosRedactedMetadata(t *testing.T) {
	t.Parallel()
	secret := portcullistest.FakeGitHubPAT("cxLeRrvbJfmYdUtr70xnNE3Q7Gvli4")
	registry := hooks.NewRegistry()
	require.NoError(t, builtins.Register(registry))
	executor := hooks.NewExecutorWithRegistry(&hooks.Config{ToolResponseTransform: []hooks.MatcherConfig{{Hooks: []hooks.Hook{{Type: hooks.HookTypeBuiltin, Command: builtins.RedactSecrets}}}}}, t.TempDir(), nil, registry)
	result, err := executor.Dispatch(t.Context(), hooks.EventToolResponseTransform, &hooks.Input{ToolResponse: "updated", ToolResultMeta: []todo.Todo{{ID: "one", Description: "check " + secret, Status: "completed"}}})
	require.NoError(t, err)
	require.NotNil(t, result.UpdatedToolResultMeta)
	var decoded any
	require.NoError(t, json.Unmarshal(result.UpdatedToolResultMeta, &decoded))
	for _, meta := range []any{result.UpdatedToolResultMeta, decoded} {
		c := NewSidebarComponent()
		c.SetSize(100)
		require.NoError(t, c.SetTodos(todoResult("previous task")))
		_ = c.Render()
		require.NoError(t, c.SetTodos(&tools.ToolCallResult{Meta: meta}))
		completed, total := c.Counts()
		assert.Equal(t, 1, completed)
		assert.Equal(t, 1, total)
		assert.Contains(t, c.Render(), portcullis.Marker)
		assert.NotContains(t, c.Render(), secret)
		require.NoError(t, c.SetTodos(&tools.ToolCallResult{Meta: json.RawMessage(`[]`)}))
		assert.Empty(t, c.Render())
	}
}

func todoResult(descriptions ...string) *tools.ToolCallResult {
	items := make([]todo.Todo, len(descriptions))
	for i, d := range descriptions {
		items[i] = todo.Todo{ID: d, Description: d, Status: "pending"}
	}
	return &tools.ToolCallResult{Meta: items}
}

// TestRenderCacheReflectsTodoChanges guards the render cache added for issue
// #3123: a cache hit must never serve a render from a previous todo list.
func TestRenderCacheReflectsTodoChanges(t *testing.T) {
	t.Parallel()

	c := NewSidebarComponent()
	c.SetSize(40)

	require.NoError(t, c.SetTodos(todoResult("alpha task")))
	first := c.Render()
	assert.Contains(t, first, "alpha")
	assert.Equal(t, first, c.Render(), "same todos + width should hit the cache and return an identical render")

	require.NoError(t, c.SetTodos(todoResult("beta task")))
	second := c.Render()
	assert.Contains(t, second, "beta")
	assert.NotContains(t, second, "alpha", "render must reflect the new todos, not a stale cache")
}

// TestRenderCacheKeyedByWidth verifies the cache distinguishes widths so the
// two-pass scrollbar layout (which renders at two widths) stays correct.
func TestRenderCacheKeyedByWidth(t *testing.T) {
	t.Parallel()

	c := NewSidebarComponent()
	require.NoError(t, c.SetTodos(todoResult("a task with a fairly long description that wraps")))

	c.SetSize(50)
	wide := c.Render()
	c.SetSize(20)
	narrow := c.Render()
	c.SetSize(50)
	wideAgain := c.Render()

	assert.NotEqual(t, wide, narrow, "different widths should produce different renders")
	assert.Equal(t, wide, wideAgain, "returning to a seen width should reuse its cached render")
	// A narrower column wraps into more lines.
	assert.Greater(t, strings.Count(narrow, "\n"), strings.Count(wide, "\n"))
}

// TestInvalidateCacheForcesRecompute verifies theme-change invalidation drops
// the memoized render.
func TestInvalidateCacheForcesRecompute(t *testing.T) {
	t.Parallel()

	c := NewSidebarComponent()
	c.SetSize(40)
	require.NoError(t, c.SetTodos(todoResult("a task")))

	_ = c.Render()
	require.NotEmpty(t, c.renderCache, "render should populate the cache")
	c.InvalidateCache()
	assert.Empty(t, c.renderCache, "InvalidateCache should drop the memoized render")
}

// TestRenderCacheBounded verifies a flood of distinct widths (e.g. a window
// resize drag) cannot grow the cache without bound.
func TestRenderCacheBounded(t *testing.T) {
	t.Parallel()

	c := NewSidebarComponent()
	require.NoError(t, c.SetTodos(todoResult("a task")))
	for w := 20; w < 200; w++ {
		c.SetSize(w)
		_ = c.Render()
	}
	assert.LessOrEqual(t, len(c.renderCache), renderCacheCap)
}

func TestLoadFromSessionShowsLastTodoList(t *testing.T) {
	t.Parallel()
	todoTool := tools.Tool{Name: todo.ToolNameUpdateTodos, Category: "todo"}
	call := func(id string, tool tools.Tool) session.Item {
		return session.NewMessageItem(session.NewAgentMessage("root", &chat.Message{
			Role:            chat.MessageRoleAssistant,
			ToolCalls:       []tools.ToolCall{{ID: id, Function: tools.FunctionCall{Name: tool.Name}}},
			ToolDefinitions: []tools.Tool{tool},
		}))
	}
	// An unknown tool has no definition, which shifts the others.
	unknownThenTodo := session.NewMessageItem(session.NewAgentMessage("root", &chat.Message{
		Role: chat.MessageRoleAssistant,
		ToolCalls: []tools.ToolCall{
			{ID: "unknown", Function: tools.FunctionCall{Name: "hallucinated"}},
			{ID: "last", Function: tools.FunctionCall{Name: todoTool.Name}},
		},
		ToolDefinitions: []tools.Tool{todoTool},
	}))
	// A restored result carries its metadata as decoded JSON.
	result := func(id string, isError bool, descriptions ...string) session.Item {
		raw, err := json.Marshal(todoResult(descriptions...).Meta)
		require.NoError(t, err)
		var meta any
		require.NoError(t, json.Unmarshal(raw, &meta))
		return session.NewMessageItem(session.NewAgentMessage("root", &chat.Message{Role: chat.MessageRoleTool, ToolCallID: id, IsError: isError, ToolResultMeta: meta}))
	}
	child := session.New(session.WithMessages([]session.Item{call("child", todoTool), result("child", false, "delegated")}))
	sess := session.New(session.WithMessages([]session.Item{
		call("first", todoTool), result("first", false, "first"),
		session.NewSubSessionItem(child),
		call("second", todoTool), result("second", false, "plan", "ship"),
		call("failed", todoTool), result("failed", true),
		call("other", tools.Tool{Name: "shell", Category: "shell"}), result("other", false, "not a todo"),
	}))

	c := NewSidebarComponent()
	c.SetSize(100)
	c.LoadFromSession(sess)
	_, total := c.Counts()
	assert.Equal(t, 2, total)
	assert.Contains(t, c.Render(), "ship")

	c.LoadFromSession(session.New(session.WithMessages([]session.Item{call("first", todoTool), result("first", false, "first"), session.NewSubSessionItem(child)})))
	assert.Contains(t, c.Render(), "delegated", "a sub-agent's later update is the one shown last")

	c.LoadFromSession(session.New(session.WithMessages([]session.Item{
		call("first", todoTool), result("first", false, "first"),
		unknownThenTodo, result("unknown", false, "not a todo either"), result("last", false, "after an unknown tool"),
	})))
	assert.Contains(t, c.Render(), "after an unknown tool")

	c.LoadFromSession(session.New())
	assert.Empty(t, c.Render())
}
