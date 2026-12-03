package todo

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/tools"
	"github.com/docker/docker-agent/pkg/tools/builtin/todo/types"
)

func TestTodoTool_DisplayNames(t *testing.T) {
	t.Parallel()
	tool := New()

	all, err := tool.Tools(t.Context())
	require.NoError(t, err)

	for _, tool := range all {
		assert.NotEmpty(t, tool.DisplayName())
		assert.NotEqual(t, tool.Name, tool.DisplayName())
	}
}

func TestTodoTool_CreateTodo(t *testing.T) {
	t.Parallel()
	storage := NewMemoryTodoStorage()
	tool := New(WithStorage(storage))

	result, err := tool.handler.createTodo(t.Context(), CreateTodoArgs{
		Description: "Test todo item",
	}, tools.NopRuntime{})
	require.NoError(t, err)

	var output CreateTodoOutput
	require.NoError(t, json.Unmarshal([]byte(result.Output), &output))
	assert.Equal(t, "todo_1", output.Created.ID)
	assert.Equal(t, "Test todo item", output.Created.Description)
	assert.Equal(t, "pending", output.Created.Status)

	// Full state is included in the response
	require.Len(t, output.AllTodos, 1)
	assert.Equal(t, "todo_1", output.AllTodos[0].ID)
	assert.Contains(t, output.Reminder, "todo_1")

	require.Equal(t, 1, storage.Len(t.Context()))
	requireMeta(t, result, 1)
}

func TestTodoTool_CreateTodos(t *testing.T) {
	t.Parallel()
	storage := NewMemoryTodoStorage()
	tool := New(WithStorage(storage))

	result, err := tool.handler.createTodos(t.Context(), CreateTodosArgs{
		Descriptions: []string{"First", "Second", "Third"},
	}, tools.NopRuntime{})
	require.NoError(t, err)

	var output CreateTodosOutput
	require.NoError(t, json.Unmarshal([]byte(result.Output), &output))
	require.Len(t, output.Created, 3)
	assert.Equal(t, "todo_1", output.Created[0].ID)
	assert.Equal(t, "First", output.Created[0].Description)
	assert.Equal(t, "pending", output.Created[0].Status)
	assert.Equal(t, "todo_2", output.Created[1].ID)
	assert.Equal(t, "todo_3", output.Created[2].ID)

	// Full state included in response
	require.Len(t, output.AllTodos, 3)
	assert.Contains(t, output.Reminder, "todo_1")
	assert.Contains(t, output.Reminder, "todo_2")
	assert.Contains(t, output.Reminder, "todo_3")

	assert.Equal(t, 3, storage.Len(t.Context()))
	requireMeta(t, result, 3)

	// A second call continues the ID sequence and includes all 4 items
	result, err = tool.handler.createTodos(t.Context(), CreateTodosArgs{
		Descriptions: []string{"Last"},
	}, tools.NopRuntime{})
	require.NoError(t, err)

	require.NoError(t, json.Unmarshal([]byte(result.Output), &output))
	require.Len(t, output.Created, 1)
	assert.Equal(t, "todo_4", output.Created[0].ID)
	require.Len(t, output.AllTodos, 4)
	assert.Equal(t, 4, storage.Len(t.Context()))
	requireMeta(t, result, 4)
}

func TestTodoTool_ListTodos(t *testing.T) {
	t.Parallel()
	tool := New()

	descs := []string{"First", "Second", "Third"}
	for _, d := range descs {
		_, err := tool.handler.createTodo(t.Context(), CreateTodoArgs{Description: d}, tools.NopRuntime{})
		require.NoError(t, err)
	}

	result, err := tool.handler.listTodos(t.Context(), tools.ToolCall{}, tools.NopRuntime{})
	require.NoError(t, err)

	var output ListTodosOutput
	require.NoError(t, json.Unmarshal([]byte(result.Output), &output))
	require.Len(t, output.Todos, 3)
	for i, d := range descs {
		assert.Equal(t, d, output.Todos[i].Description)
		assert.Equal(t, "pending", output.Todos[i].Status)
	}

	// All pending, so reminder should list all of them
	assert.Contains(t, output.Reminder, "todo_1")
	assert.Contains(t, output.Reminder, "todo_2")
	assert.Contains(t, output.Reminder, "todo_3")

	requireMeta(t, result, 3)
}

func TestTodoTool_ListTodos_Empty(t *testing.T) {
	t.Parallel()
	tool := New()

	result, err := tool.handler.listTodos(t.Context(), tools.ToolCall{}, tools.NopRuntime{})
	require.NoError(t, err)

	var output ListTodosOutput
	require.NoError(t, json.Unmarshal([]byte(result.Output), &output))
	assert.Empty(t, output.Todos)
	assert.Empty(t, output.Reminder)

	requireMeta(t, result, 0)
}

func TestTodoTool_UpdateTodos(t *testing.T) {
	t.Parallel()
	storage := NewMemoryTodoStorage()
	tool := New(WithStorage(storage))

	_, err := tool.handler.createTodos(t.Context(), CreateTodosArgs{
		Descriptions: []string{"First", "Second", "Third"},
	}, tools.NopRuntime{})
	require.NoError(t, err)

	result, err := tool.handler.updateTodos(t.Context(), UpdateTodosArgs{
		Updates: []Update{
			{ID: "todo_1", Status: "completed"},
			{ID: "todo_3", Status: "in-progress"},
		},
	}, tools.NopRuntime{})
	require.NoError(t, err)
	assert.False(t, result.IsError)

	var output UpdateTodosOutput
	require.NoError(t, json.Unmarshal([]byte(result.Output), &output))
	require.Len(t, output.Updated, 2)
	assert.Equal(t, "todo_1", output.Updated[0].ID)
	assert.Equal(t, "completed", output.Updated[0].Status)
	assert.Equal(t, "todo_3", output.Updated[1].ID)
	assert.Equal(t, "in-progress", output.Updated[1].Status)
	assert.Empty(t, output.NotFound)

	// Full state included in response
	require.Len(t, output.AllTodos, 3)
	assert.Equal(t, "completed", output.AllTodos[0].Status)
	assert.Equal(t, "pending", output.AllTodos[1].Status)
	assert.Equal(t, "in-progress", output.AllTodos[2].Status)

	// Reminder should list incomplete todos
	assert.Contains(t, output.Reminder, "todo_2")
	assert.Contains(t, output.Reminder, "todo_3")
	assert.NotContains(t, output.Reminder, "todo_1") // completed, should not appear

	todos := storage.All(t.Context())
	require.Len(t, todos, 3)
	assert.Equal(t, "completed", todos[0].Status)
	assert.Equal(t, "pending", todos[1].Status)
	assert.Equal(t, "in-progress", todos[2].Status)

	requireMeta(t, result, 3)
}

func TestTodoTool_UpdateTodos_PartialFailure(t *testing.T) {
	t.Parallel()
	storage := NewMemoryTodoStorage()
	tool := New(WithStorage(storage))

	_, err := tool.handler.createTodos(t.Context(), CreateTodosArgs{
		Descriptions: []string{"First", "Second"},
	}, tools.NopRuntime{})
	require.NoError(t, err)

	result, err := tool.handler.updateTodos(t.Context(), UpdateTodosArgs{
		Updates: []Update{
			{ID: "todo_1", Status: "completed"},
			{ID: "nonexistent", Status: "completed"},
		},
	}, tools.NopRuntime{})
	require.NoError(t, err)
	assert.False(t, result.IsError)

	var output UpdateTodosOutput
	require.NoError(t, json.Unmarshal([]byte(result.Output), &output))
	require.Len(t, output.Updated, 1)
	assert.Equal(t, "todo_1", output.Updated[0].ID)
	require.Len(t, output.NotFound, 1)
	assert.Equal(t, "nonexistent", output.NotFound[0])

	// Reminder should mention the still-pending todo
	assert.Contains(t, output.Reminder, "todo_2")

	todos := storage.All(t.Context())
	require.Len(t, todos, 2)
	assert.Equal(t, "completed", todos[0].Status)
	assert.Equal(t, "pending", todos[1].Status)
}

func TestTodoTool_UpdateTodos_AllNotFound(t *testing.T) {
	t.Parallel()
	tool := New()

	result, err := tool.handler.updateTodos(t.Context(), UpdateTodosArgs{
		Updates: []Update{
			{ID: "nonexistent1", Status: "completed"},
			{ID: "nonexistent2", Status: "completed"},
		},
	}, tools.NopRuntime{})
	require.NoError(t, err)
	assert.True(t, result.IsError)

	var output UpdateTodosOutput
	require.NoError(t, json.Unmarshal([]byte(result.Output), &output))
	assert.Empty(t, output.Updated)
	require.Len(t, output.NotFound, 2)
	assert.Equal(t, "nonexistent1", output.NotFound[0])
	assert.Equal(t, "nonexistent2", output.NotFound[1])
}

func TestTodoTool_UpdateTodos_AllCompleted_NoAutoRemoval(t *testing.T) {
	t.Parallel()
	storage := NewMemoryTodoStorage()
	tool := New(WithStorage(storage))

	_, err := tool.handler.createTodos(t.Context(), CreateTodosArgs{
		Descriptions: []string{"First", "Second"},
	}, tools.NopRuntime{})
	require.NoError(t, err)

	result, err := tool.handler.updateTodos(t.Context(), UpdateTodosArgs{
		Updates: []Update{
			{ID: "todo_1", Status: "completed"},
			{ID: "todo_2", Status: "completed"},
		},
	}, tools.NopRuntime{})
	require.NoError(t, err)

	var output UpdateTodosOutput
	require.NoError(t, json.Unmarshal([]byte(result.Output), &output))
	require.Len(t, output.Updated, 2)
	assert.Empty(t, output.Reminder) // no reminder when all completed

	// Full state shows both items as completed
	require.Len(t, output.AllTodos, 2)
	assert.Equal(t, "completed", output.AllTodos[0].Status)
	assert.Equal(t, "completed", output.AllTodos[1].Status)

	// Todos remain in storage (no auto-clear on completion)
	assert.Equal(t, 2, storage.Len(t.Context()))
	requireMeta(t, result, 2)
}

func TestTodoTool_WithStorage(t *testing.T) {
	t.Parallel()
	storage := NewMemoryTodoStorage()
	tool := New(WithStorage(storage))

	_, err := tool.handler.createTodo(t.Context(), CreateTodoArgs{Description: "Test item"}, tools.NopRuntime{})
	require.NoError(t, err)

	assert.Equal(t, 1, storage.Len(t.Context()))
	assert.Equal(t, "Test item", storage.All(t.Context())[0].Description)
}

func TestTodoTool_WithStorage_NilPanics(t *testing.T) {
	t.Parallel()
	assert.Panics(t, func() {
		WithStorage(nil)
	})
}

func TestTodoTool_OutputSchema(t *testing.T) {
	t.Parallel()
	tool := New()

	allTools, err := tool.Tools(t.Context())
	require.NoError(t, err)
	require.NotEmpty(t, allTools)

	for _, tool := range allTools {
		assert.NotNil(t, tool.OutputSchema)
	}
}

func TestTodoTool_ParametersAreObjects(t *testing.T) {
	t.Parallel()
	tool := New()

	allTools, err := tool.Tools(t.Context())
	require.NoError(t, err)
	require.NotEmpty(t, allTools)

	for _, tool := range allTools {
		m, err := tools.SchemaToMap(tool.Parameters)

		require.NoError(t, err)
		assert.Equal(t, "object", m["type"])
	}
}

func TestTodoTool_CreateTodo_FullStateOutput(t *testing.T) {
	t.Parallel()
	tool := New()

	// Create first todo
	result1, err := tool.handler.createTodo(t.Context(), CreateTodoArgs{Description: "First"}, tools.NopRuntime{})
	require.NoError(t, err)
	var out1 CreateTodoOutput
	require.NoError(t, json.Unmarshal([]byte(result1.Output), &out1))
	require.Len(t, out1.AllTodos, 1)
	assert.Contains(t, out1.Reminder, "todo_1")

	// Create second todo — response shows both
	result2, err := tool.handler.createTodo(t.Context(), CreateTodoArgs{Description: "Second"}, tools.NopRuntime{})
	require.NoError(t, err)
	var out2 CreateTodoOutput
	require.NoError(t, json.Unmarshal([]byte(result2.Output), &out2))
	require.Len(t, out2.AllTodos, 2)
	assert.Contains(t, out2.Reminder, "todo_1")
	assert.Contains(t, out2.Reminder, "todo_2")
}

// requireMeta asserts that result.Meta is a []Todo of the expected length.
func requireMeta(t *testing.T, result *tools.ToolCallResult, expectedLen int) {
	t.Helper()
	metaTodos, ok := result.Meta.([]Todo)
	require.True(t, ok, "Meta should be []Todo")
	require.Len(t, metaTodos, expectedLen)
}

// conversationRuntime keeps todo lists by owner, as a runtime keeps them with
// the conversation.
type conversationRuntime struct {
	tools.NopRuntime

	lists map[any]types.List
	err   error
	calls int
}

func newConversationRuntime() *conversationRuntime {
	return &conversationRuntime{lists: make(map[any]types.List)}
}

func (r *conversationRuntime) Supports(capability tools.Capability) bool {
	return capability == tools.CapabilityTodoLists
}

func (r *conversationRuntime) UpdateTodoList(_ context.Context, owner any, update func(types.List) (types.List, error)) (types.List, error) {
	r.calls++
	if r.err != nil {
		return types.List{}, r.err
	}
	current := r.lists[owner]
	list, err := update(types.List{Todos: slices.Clone(current.Todos), LastID: current.LastID})
	if err != nil {
		return types.List{}, err
	}
	r.lists[owner] = list
	return list, nil
}

func (r *conversationRuntime) ReadTodoList(_ context.Context, owner any) (types.List, error) {
	r.calls++
	if r.err != nil {
		return types.List{}, r.err
	}
	return r.lists[owner], nil
}

func TestTodoTool_ConversationList(t *testing.T) {
	t.Parallel()
	rt := newConversationRuntime()
	tool := New()

	result, err := tool.handler.createTodos(t.Context(), CreateTodosArgs{Descriptions: []string{"First", "Second"}}, rt)
	require.NoError(t, err)
	require.False(t, result.IsError, result.Output)
	var created CreateTodosOutput
	require.NoError(t, json.Unmarshal([]byte(result.Output), &created))
	assert.Equal(t, []string{"todo_1", "todo_2"}, []string{created.Created[0].ID, created.Created[1].ID})
	assert.Equal(t, 2, rt.lists[tool].LastID)
	requireMeta(t, result, 2)
	assert.Zero(t, tool.handler.storage.Len(t.Context()), "the toolset's own storage stays empty")

	result, err = tool.handler.updateTodos(t.Context(), UpdateTodosArgs{Updates: []Update{{ID: "todo_2", Status: "completed"}}}, rt)
	require.NoError(t, err)
	require.False(t, result.IsError, result.Output)
	assert.Equal(t, "completed", rt.lists[tool].Todos[1].Status)

	result, err = tool.handler.listTodos(t.Context(), tools.ToolCall{}, rt)
	require.NoError(t, err)
	var listed ListTodosOutput
	require.NoError(t, json.Unmarshal([]byte(result.Output), &listed))
	assert.Equal(t, rt.lists[tool].Todos, listed.Todos)
	assert.Contains(t, listed.Reminder, "todo_1")
	assert.NotContains(t, listed.Reminder, "todo_2")

	other := New()
	result, err = other.handler.listTodos(t.Context(), tools.ToolCall{}, rt)
	require.NoError(t, err)
	requireMeta(t, result, 0)
}

func TestTodoTool_ConversationListContinuesIDs(t *testing.T) {
	t.Parallel()
	rt := newConversationRuntime()
	resumed := New()
	rt.lists[resumed] = types.List{Todos: []Todo{{ID: "todo_1", Description: "Kept", Status: "in-progress"}}, LastID: 3}

	result, err := resumed.handler.updateTodos(t.Context(), UpdateTodosArgs{Updates: []Update{{ID: "todo_1", Status: "completed"}}}, rt)
	require.NoError(t, err)
	require.False(t, result.IsError, result.Output)

	result, err = resumed.handler.createTodo(t.Context(), CreateTodoArgs{Description: "Next"}, rt)
	require.NoError(t, err)
	var output CreateTodoOutput
	require.NoError(t, json.Unmarshal([]byte(result.Output), &output))
	assert.Equal(t, "todo_4", output.Created.ID, "an ID is never handed out twice")
	assert.Equal(t, []Todo{
		{ID: "todo_1", Description: "Kept", Status: "completed"},
		{ID: "todo_4", Description: "Next", Status: "pending"},
	}, output.AllTodos)
}

func TestTodoTool_ConversationListUpdateNotFound(t *testing.T) {
	t.Parallel()
	rt := newConversationRuntime()
	tool := New()
	rt.lists[tool] = types.List{Todos: []Todo{{ID: "todo_1", Description: "Kept", Status: "pending"}}, LastID: 1}

	result, err := tool.handler.updateTodos(t.Context(), UpdateTodosArgs{Updates: []Update{{ID: "todo_9", Status: "completed"}}}, rt)
	require.NoError(t, err)
	assert.True(t, result.IsError)
	var output UpdateTodosOutput
	require.NoError(t, json.Unmarshal([]byte(result.Output), &output))
	assert.Equal(t, []string{"todo_9"}, output.NotFound)
	requireMeta(t, result, 1)
}

func TestTodoTool_ConversationListError(t *testing.T) {
	t.Parallel()
	rt := newConversationRuntime()
	rt.err = errors.New("todo list root missing")
	tool := New()

	for name, call := range map[string]func() (*tools.ToolCallResult, error){
		"create": func() (*tools.ToolCallResult, error) {
			return tool.handler.createTodo(t.Context(), CreateTodoArgs{Description: "Lost"}, rt)
		},
		"update": func() (*tools.ToolCallResult, error) {
			return tool.handler.updateTodos(t.Context(), UpdateTodosArgs{Updates: []Update{{ID: "todo_1", Status: "completed"}}}, rt)
		},
		"list": func() (*tools.ToolCallResult, error) {
			return tool.handler.listTodos(t.Context(), tools.ToolCall{}, rt)
		},
	} {
		result, err := call()
		require.NoError(t, err, name)
		assert.True(t, result.IsError, name)
		assert.Contains(t, result.Output, "todo list root missing", name)
	}
	assert.Zero(t, tool.handler.storage.Len(t.Context()), "a store failure never falls back to the toolset's own storage")
}

func TestTodoTool_OwnStorageIgnoresConversationList(t *testing.T) {
	t.Parallel()
	rt := newConversationRuntime()
	storage := NewMemoryTodoStorage()
	tool := New(WithStorage(storage))

	_, err := tool.handler.createTodo(t.Context(), CreateTodoArgs{Description: "Local"}, rt)
	require.NoError(t, err)
	assert.Equal(t, 1, storage.Len(t.Context()))

	shared, err := CreateToolSet(latest.Toolset{Type: "todo", Shared: true})
	require.NoError(t, err)
	_, err = shared.(*ToolSet).handler.listTodos(t.Context(), tools.ToolCall{}, rt)
	require.NoError(t, err)
	_, err = shared.(*ToolSet).handler.updateTodos(t.Context(), UpdateTodosArgs{Updates: []Update{{ID: "todo_0", Status: "completed"}}}, rt)
	require.NoError(t, err)
	browserShared := NewShared()
	_, err = browserShared.handler.createTodo(t.Context(), CreateTodoArgs{Description: "Shared"}, rt)
	require.NoError(t, err)
	assert.Zero(t, rt.calls, "shared and custom-storage lists stay out of the conversation")
	assert.True(t, tool.KeepsOwnList())
	assert.True(t, shared.(*ToolSet).KeepsOwnList())
	assert.True(t, browserShared.KeepsOwnList())
	assert.False(t, New().KeepsOwnList())
}

func TestTodoTool_ConversationListEmptyIsArray(t *testing.T) {
	t.Parallel()
	rt := newConversationRuntime()
	tool := New()

	result, err := tool.handler.createTodos(t.Context(), CreateTodosArgs{Descriptions: []string{}}, rt)
	require.NoError(t, err)
	assert.JSONEq(t, `{"created":[],"all_todos":[]}`, result.Output)
	assert.Equal(t, []Todo{}, result.Meta, "an empty list is [] as with the toolset's own storage")

	result, err = tool.handler.updateTodos(t.Context(), UpdateTodosArgs{}, rt)
	require.NoError(t, err)
	assert.JSONEq(t, `{"all_todos":[]}`, result.Output)
}
