// Package types defines the shared wire contracts for the todo tools.
package types

import "context"

const (
	ToolNameCreateTodo  = "create_todo"
	ToolNameCreateTodos = "create_todos"
	ToolNameUpdateTodos = "update_todos"
	ToolNameListTodos   = "list_todos"
)

type Todo struct {
	ID          string `json:"id" jsonschema:"ID of the todo item"`
	Description string `json:"description" jsonschema:"Description of the todo item"`
	Status      string `json:"status" jsonschema:"Status of the todo item (pending, in-progress, completed)"`
}

// List is a todo list as a host stores it. LastID is the highest ID number
// handed out, so an ID is never reused.
type List struct {
	Todos  []Todo
	LastID int
}

// ConversationLists is the host-owned store of a conversation's todo lists.
// owner identifies the calling toolset instance, not a caller-supplied name.
type ConversationLists interface {
	// UpdateTodoList atomically replaces owner's list with what update returns.
	UpdateTodoList(ctx context.Context, owner any, update func(List) (List, error)) (List, error)
	// ReadTodoList returns owner's list; one never written is empty.
	ReadTodoList(ctx context.Context, owner any) (List, error)
}
