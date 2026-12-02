package todo

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/docker/docker-agent/pkg/concurrent"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/tools"
	"github.com/docker/docker-agent/pkg/tools/builtin/todo/types"
)

// annotateTodoSpan stamps the operation kind, batch size, and the
// resulting list size onto the active runtime.tool.handler span so a
// glance at a session shows when the agent was actually managing
// progress vs. just chatting.
func annotateTodoSpan(ctx context.Context, op string, batch, total, completed int) {
	span := trace.SpanFromContext(ctx)
	if !span.IsRecording() {
		return
	}
	span.SetAttributes(
		attribute.String("cagent.tool.todo.op", op),
		attribute.Int("cagent.tool.todo.batch_size", batch),
		attribute.Int("cagent.tool.todo.total", total),
		attribute.Int("cagent.tool.todo.completed", completed),
	)
}

// countCompleted returns how many todos in the current snapshot are
// marked completed. Cheap O(n) scan over a typically-tiny slice; called
// once per todo handler invocation for the span annotation.
func countCompleted(all []Todo) int {
	n := 0
	for _, t := range all {
		if t.Status == "completed" {
			n++
		}
	}
	return n
}

const (
	ToolNameCreateTodo  = types.ToolNameCreateTodo
	ToolNameCreateTodos = types.ToolNameCreateTodos
	ToolNameUpdateTodos = types.ToolNameUpdateTodos
	ToolNameListTodos   = types.ToolNameListTodos
)

// CreateToolSet is used by the tools registry.
func CreateToolSet(toolset latest.Toolset) (tools.ToolSet, error) {
	if toolset.Shared {
		return newSharedTodoTool(), nil
	}

	return New(), nil
}

type ToolSet struct {
	handler *todoHandler
}

type Todo = types.Todo

type CreateTodoArgs struct {
	Description string `json:"description" jsonschema:"Description of the todo item"`
}

type CreateTodosArgs struct {
	Descriptions []string `json:"descriptions" jsonschema:"Descriptions of the todo items"`
}

type Update struct {
	ID     string `json:"id" jsonschema:"ID of the todo item"`
	Status string `json:"status" jsonschema:"New status (pending, in-progress, completed)"`
}

type UpdateTodosArgs struct {
	Updates []Update `json:"updates" jsonschema:"List of todo updates"`
}

// Output types for JSON-structured responses.

type CreateTodoOutput struct {
	Created  Todo   `json:"created" jsonschema:"The created todo item"`
	AllTodos []Todo `json:"all_todos" jsonschema:"Current state of all todo items"`
	Reminder string `json:"reminder,omitempty" jsonschema:"Reminder about incomplete todos that still need to be completed"`
}

type CreateTodosOutput struct {
	Created  []Todo `json:"created" jsonschema:"List of created todo items"`
	AllTodos []Todo `json:"all_todos" jsonschema:"Current state of all todo items"`
	Reminder string `json:"reminder,omitempty" jsonschema:"Reminder about incomplete todos that still need to be completed"`
}

type UpdateTodosOutput struct {
	Updated  []Update `json:"updated,omitempty" jsonschema:"List of successfully updated todos"`
	NotFound []string `json:"not_found,omitempty" jsonschema:"IDs of todos that were not found"`
	AllTodos []Todo   `json:"all_todos" jsonschema:"Current state of all todo items"`
	Reminder string   `json:"reminder,omitempty" jsonschema:"Reminder about incomplete todos that still need to be completed"`
}

type ListTodosOutput struct {
	Todos    []Todo `json:"todos" jsonschema:"List of all current todo items"`
	Reminder string `json:"reminder,omitempty" jsonschema:"Reminder about incomplete todos that still need to be completed"`
}

// Storage defines the storage layer for todo items.
type Storage interface {
	// Add appends a new todo item.
	Add(ctx context.Context, todo Todo)
	// All returns a copy of all todo items.
	All(ctx context.Context) []Todo
	// Len returns the number of todo items.
	Len(ctx context.Context) int
	// FindByID returns the index of the todo with the given ID, or -1 if not found.
	FindByID(ctx context.Context, id string) int
	// Update modifies the todo at the given index using the provided function.
	Update(ctx context.Context, index int, fn func(Todo) Todo)
	// Clear removes all todo items.
	Clear(ctx context.Context)
}

// MemoryTodoStorage is an in-memory, concurrency-safe implementation of Storage.
type MemoryTodoStorage struct {
	todos *concurrent.Slice[Todo]
}

func NewMemoryTodoStorage() *MemoryTodoStorage {
	return &MemoryTodoStorage{
		todos: concurrent.NewSlice[Todo](),
	}
}

func (s *MemoryTodoStorage) Add(_ context.Context, todo Todo) {
	s.todos.Append(todo)
}

func (s *MemoryTodoStorage) All(_ context.Context) []Todo {
	return s.todos.All()
}

func (s *MemoryTodoStorage) Len(_ context.Context) int {
	return s.todos.Length()
}

func (s *MemoryTodoStorage) FindByID(_ context.Context, id string) int {
	_, idx := s.todos.Find(func(t Todo) bool { return t.ID == id })
	return idx
}

func (s *MemoryTodoStorage) Update(_ context.Context, index int, fn func(Todo) Todo) {
	s.todos.Update(index, fn)
}

func (s *MemoryTodoStorage) Clear(_ context.Context) {
	s.todos.Clear()
}

// Option is a functional option for configuring a Tool.
type Option func(*ToolSet)

// WithStorage sets a custom storage implementation for the Tool.
// The provided storage must not be nil. The list then stays in it instead of
// following the conversation.
func WithStorage(storage Storage) Option {
	if storage == nil {
		panic("todo: storage must not be nil")
	}
	return func(t *ToolSet) {
		t.handler.storage = storage
		t.handler.ownStorage = true
	}
}

type todoHandler struct {
	owner      *ToolSet
	storage    Storage
	ownStorage bool
	nextID     atomic.Int64
}

var newSharedTodoTool = sync.OnceValue(func() *ToolSet { return New(WithStorage(NewMemoryTodoStorage())) })

func New(opts ...Option) *ToolSet {
	t := &ToolSet{
		handler: &todoHandler{
			storage: NewMemoryTodoStorage(),
		},
	}
	t.handler.owner = t
	for _, opt := range opts {
		opt(t)
	}
	return t
}

// KeepsOwnList reports whether the toolset keeps its list itself (shared, or
// built with WithStorage) instead of with the conversation.
func (t *ToolSet) KeepsOwnList() bool {
	return t.handler.ownStorage
}

func (t *ToolSet) Instructions() string {
	return `## Todo Tools

Track task progress with todos:
- Create todos for each major step before starting complex work (prefer batch create_todos)
- Update status to "in-progress" before starting, "completed" immediately after finishing
- Every todo MUST be marked "completed" before your final response
- Batch multiple updates in a single update_todos call
- Never leave todos pending or in-progress when done`
}

// todoList is where a call reads and writes its todos.
type todoList interface {
	add(ctx context.Context, descriptions []string) (created, all []Todo, err error)
	setStatuses(ctx context.Context, updates []Update) (updated []Update, notFound []string, all []Todo, err error)
	all(ctx context.Context) ([]Todo, error)
}

// list returns the conversation's list when the runtime keeps one, and the
// toolset's own storage otherwise.
func (h *todoHandler) list(rt tools.Runtime) todoList {
	if !h.ownStorage && rt != nil && rt.Supports(tools.CapabilityTodoLists) {
		if lists, ok := rt.(types.ConversationLists); ok {
			return conversationList{lists: lists, owner: h.owner}
		}
	}
	return storageList{h: h}
}

type storageList struct {
	h *todoHandler
}

func (l storageList) add(ctx context.Context, descriptions []string) (created, all []Todo, err error) {
	created = make([]Todo, 0, len(descriptions))
	for _, desc := range descriptions {
		created = append(created, l.h.addTodo(ctx, desc))
	}
	return created, l.h.storage.All(ctx), nil
}

func (l storageList) setStatuses(ctx context.Context, updates []Update) (updated []Update, notFound []string, all []Todo, err error) {
	for _, update := range updates {
		idx := l.h.storage.FindByID(ctx, update.ID)
		if idx == -1 {
			notFound = append(notFound, update.ID)
			continue
		}

		l.h.storage.Update(ctx, idx, func(t Todo) Todo {
			t.Status = update.Status
			return t
		})
		updated = append(updated, update)
	}
	return updated, notFound, l.h.storage.All(ctx), nil
}

func (l storageList) all(ctx context.Context) ([]Todo, error) {
	return l.h.storage.All(ctx), nil
}

type conversationList struct {
	lists types.ConversationLists
	owner *ToolSet
}

func (l conversationList) add(ctx context.Context, descriptions []string) (created, all []Todo, err error) {
	list, err := l.lists.UpdateTodoList(ctx, l.owner, func(list types.List) (types.List, error) {
		created = make([]Todo, 0, len(descriptions))
		for _, desc := range descriptions {
			list.LastID++
			todo := newTodo(int64(list.LastID), desc)
			list.Todos = append(list.Todos, todo)
			created = append(created, todo)
		}
		return list, nil
	})
	if err != nil {
		return nil, nil, err
	}
	return created, orEmpty(list.Todos), nil
}

func (l conversationList) setStatuses(ctx context.Context, updates []Update) (updated []Update, notFound []string, all []Todo, err error) {
	list, err := l.lists.UpdateTodoList(ctx, l.owner, func(list types.List) (types.List, error) {
		updated, notFound = nil, nil
		for _, update := range updates {
			idx := slices.IndexFunc(list.Todos, func(t Todo) bool { return t.ID == update.ID })
			if idx == -1 {
				notFound = append(notFound, update.ID)
				continue
			}
			list.Todos[idx].Status = update.Status
			updated = append(updated, update)
		}
		return list, nil
	})
	if err != nil {
		return nil, nil, nil, err
	}
	return updated, notFound, orEmpty(list.Todos), nil
}

func (l conversationList) all(ctx context.Context) ([]Todo, error) {
	list, err := l.lists.ReadTodoList(ctx, l.owner)
	if err != nil {
		return nil, err
	}
	return orEmpty(list.Todos), nil
}

// orEmpty reports an empty list as [], as the toolset's own storage does.
func orEmpty(todos []Todo) []Todo {
	if todos == nil {
		return []Todo{}
	}
	return todos
}

func newTodo(id int64, description string) Todo {
	return Todo{
		ID:          fmt.Sprintf("todo_%d", id),
		Description: description,
		Status:      "pending",
	}
}

// addTodo creates a new todo and adds it to storage.
func (h *todoHandler) addTodo(ctx context.Context, description string) Todo {
	todo := newTodo(h.nextID.Add(1), description)
	h.storage.Add(ctx, todo)
	return todo
}

// jsonResult builds a ToolCallResult with a JSON-serialized output and the list as Meta.
func jsonResult(v any, all []Todo) (*tools.ToolCallResult, error) {
	out, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("marshaling todo output: %w", err)
	}
	return &tools.ToolCallResult{
		Output: string(out),
		Meta:   all,
	}, nil
}

func (h *todoHandler) createTodo(ctx context.Context, params CreateTodoArgs, rt tools.Runtime) (*tools.ToolCallResult, error) {
	created, all, err := h.list(rt).add(ctx, []string{params.Description})
	if err != nil {
		return tools.ResultError(err.Error()), nil
	}
	annotateTodoSpan(ctx, "create_todo", 1, len(all), countCompleted(all))
	return jsonResult(CreateTodoOutput{
		Created:  created[0],
		AllTodos: all,
		Reminder: incompleteReminder(all),
	}, all)
}

func (h *todoHandler) createTodos(ctx context.Context, params CreateTodosArgs, rt tools.Runtime) (*tools.ToolCallResult, error) {
	created, all, err := h.list(rt).add(ctx, params.Descriptions)
	if err != nil {
		return tools.ResultError(err.Error()), nil
	}
	annotateTodoSpan(ctx, "create_todos", len(params.Descriptions), len(all), countCompleted(all))
	return jsonResult(CreateTodosOutput{
		Created:  created,
		AllTodos: all,
		Reminder: incompleteReminder(all),
	}, all)
}

func (h *todoHandler) updateTodos(ctx context.Context, params UpdateTodosArgs, rt tools.Runtime) (*tools.ToolCallResult, error) {
	updated, notFound, all, err := h.list(rt).setStatuses(ctx, params.Updates)
	if err != nil {
		return tools.ResultError(err.Error()), nil
	}
	result := UpdateTodosOutput{Updated: updated, NotFound: notFound}

	if len(result.NotFound) > 0 && len(result.Updated) == 0 {
		res, err := jsonResult(result, all)
		if err != nil {
			return nil, err
		}
		res.IsError = true
		return res, nil
	}

	result.AllTodos = all
	result.Reminder = incompleteReminder(all)
	annotateTodoSpan(ctx, "update_todos", len(params.Updates), len(result.AllTodos), countCompleted(result.AllTodos))

	return jsonResult(result, all)
}

// incompleteReminder returns a reminder string listing any non-completed todos,
// or an empty string if all are completed (or the list is empty).
func incompleteReminder(all []Todo) string {
	var pending, inProgress []string
	for _, todo := range all {
		switch todo.Status {
		case "pending":
			pending = append(pending, fmt.Sprintf("[%s] %s", todo.ID, todo.Description))
		case "in-progress":
			inProgress = append(inProgress, fmt.Sprintf("[%s] %s", todo.ID, todo.Description))
		}
	}
	if len(pending) == 0 && len(inProgress) == 0 {
		return ""
	}

	var b strings.Builder
	b.WriteString("The following todos are still incomplete and MUST be completed:")
	for _, s := range inProgress {
		b.WriteString(" (in-progress) " + s)
	}
	for _, s := range pending {
		b.WriteString(" (pending) " + s)
	}
	return b.String()
}

func (h *todoHandler) listTodos(ctx context.Context, _ tools.ToolCall, rt tools.Runtime) (*tools.ToolCallResult, error) {
	all, err := h.list(rt).all(ctx)
	if err != nil {
		return tools.ResultError(err.Error()), nil
	}
	todos := all
	if todos == nil {
		todos = []Todo{}
	}
	annotateTodoSpan(ctx, "list_todos", 0, len(todos), countCompleted(todos))
	return jsonResult(ListTodosOutput{
		Todos:    todos,
		Reminder: incompleteReminder(all),
	}, all)
}

func (t *ToolSet) Tools(context.Context) ([]tools.Tool, error) {
	return []tools.Tool{
		{
			Name:         ToolNameCreateTodo,
			Category:     "todo",
			Description:  "Create a new todo item with a description",
			Parameters:   tools.MustSchemaFor[CreateTodoArgs](),
			OutputSchema: tools.MustSchemaFor[CreateTodoOutput](),
			Handler:      tools.NewRuntimeHandler(t.handler.createTodo),
			Annotations: tools.ToolAnnotations{
				Title:        "Create TODO",
				ReadOnlyHint: true, // Technically not read-only but has practically no destructive side effects.
			},
		},
		{
			Name:         ToolNameCreateTodos,
			Category:     "todo",
			Description:  "Create a list of new todo items with descriptions",
			Parameters:   tools.MustSchemaFor[CreateTodosArgs](),
			OutputSchema: tools.MustSchemaFor[CreateTodosOutput](),
			Handler:      tools.NewRuntimeHandler(t.handler.createTodos),
			Annotations: tools.ToolAnnotations{
				Title:        "Create TODOs",
				ReadOnlyHint: true, // Technically not read-only but has practically no destructive side effects.
			},
		},
		{
			Name:         ToolNameUpdateTodos,
			Category:     "todo",
			Description:  "Update the status of one or more todo item(s)",
			Parameters:   tools.MustSchemaFor[UpdateTodosArgs](),
			OutputSchema: tools.MustSchemaFor[UpdateTodosOutput](),
			Handler:      tools.NewRuntimeHandler(t.handler.updateTodos),
			Annotations: tools.ToolAnnotations{
				Title:        "Update TODOs",
				ReadOnlyHint: true, // Technically not read-only but has practically no destructive side effects.
			},
		},
		{
			Name:         ToolNameListTodos,
			Category:     "todo",
			Description:  "List all current todos with their status",
			OutputSchema: tools.MustSchemaFor[ListTodosOutput](),
			Handler:      t.handler.listTodos,
			Annotations: tools.ToolAnnotations{
				Title:        "List TODOs",
				ReadOnlyHint: true,
			},
		},
	}, nil
}
