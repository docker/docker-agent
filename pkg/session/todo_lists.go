package session

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	todo "github.com/docker/docker-agent/pkg/tools/builtin/todo/types"
)

// TodoListKey separates conversations, callers and configured todo toolsets.
type TodoListKey struct {
	SessionID  string
	AgentName  string
	ToolsetKey string
}

// TodoListStore keeps conversation-scoped todo lists. rootID owns cleanup,
// not the list's sharing identity.
type TodoListStore interface {
	// UpdateTodoList atomically replaces a list with what update returns.
	UpdateTodoList(ctx context.Context, rootID string, key TodoListKey, update func(todo.List) (todo.List, error)) (todo.List, error)
	// ReadTodoList returns a list; one never written is empty.
	ReadTodoList(ctx context.Context, rootID string, key TodoListKey) (todo.List, error)
}

var ErrTodoListOwner = errors.New("todo list root missing or ownership inconsistent")

func validateTodoListKey(rootID string, key TodoListKey) error {
	if rootID == "" || key.SessionID == "" {
		return ErrEmptyID
	}
	if key.AgentName == "" || key.ToolsetKey == "" {
		return ErrTodoListOwner
	}
	return nil
}

func cloneTodoList(list todo.List) todo.List {
	return todo.List{Todos: slices.Clone(list.Todos), LastID: list.LastID}
}

func (s *InMemorySessionStore) UpdateTodoList(ctx context.Context, rootID string, key TodoListKey, update func(todo.List) (todo.List, error)) (todo.List, error) {
	if err := validateTodoListKey(rootID, key); err != nil {
		return todo.List{}, err
	}
	s.todoListMu.Lock()
	defer s.todoListMu.Unlock()
	if err := s.checkTodoListOwnerLocked(ctx, rootID, key.SessionID); err != nil {
		return todo.List{}, err
	}
	list, err := update(cloneTodoList(s.todoLists[rootID][key]))
	if err != nil {
		return todo.List{}, err
	}
	if s.todoLists == nil {
		s.todoLists = make(map[string]map[TodoListKey]todo.List)
	}
	if s.todoLists[rootID] == nil {
		s.todoLists[rootID] = make(map[TodoListKey]todo.List)
	}
	if s.todoListOwners == nil {
		s.todoListOwners = make(map[string]string)
	}
	s.todoLists[rootID][key] = cloneTodoList(list)
	s.todoListOwners[key.SessionID] = rootID
	return cloneTodoList(list), nil
}

func (s *InMemorySessionStore) ReadTodoList(ctx context.Context, rootID string, key TodoListKey) (todo.List, error) {
	if err := validateTodoListKey(rootID, key); err != nil {
		return todo.List{}, err
	}
	s.todoListMu.Lock()
	defer s.todoListMu.Unlock()
	if err := s.checkTodoListOwnerLocked(ctx, rootID, key.SessionID); err != nil {
		return todo.List{}, err
	}
	return cloneTodoList(s.todoLists[rootID][key]), nil
}

func (s *InMemorySessionStore) checkTodoListOwnerLocked(ctx context.Context, rootID, sessionID string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	root, exists := s.sessions.Load(rootID)
	if !exists {
		return ErrTodoListOwner
	}
	root.mu.RLock()
	isRoot := root.ParentID == ""
	root.mu.RUnlock()
	if !isRoot {
		return ErrTodoListOwner
	}
	if owner, exists := s.todoListOwners[sessionID]; exists && owner != rootID {
		return ErrTodoListOwner
	}
	return nil
}

// deleteTodoListsLocked drops the lists of deleted sessions and of deleted roots.
func (s *InMemorySessionStore) deleteTodoListsLocked(deleted map[string]struct{}) {
	for rootID, lists := range s.todoLists {
		if _, gone := deleted[rootID]; gone {
			delete(s.todoLists, rootID)
			continue
		}
		for key := range lists {
			if _, gone := deleted[key.SessionID]; gone {
				delete(lists, key)
			}
		}
	}
	for sessionID, rootID := range s.todoListOwners {
		_, sessionGone := deleted[sessionID]
		_, rootGone := deleted[rootID]
		if sessionGone || rootGone {
			delete(s.todoListOwners, sessionID)
		}
	}
}

func (s *SQLiteSessionStore) UpdateTodoList(ctx context.Context, rootID string, key TodoListKey, update func(todo.List) (todo.List, error)) (todo.List, error) {
	if err := validateTodoListKey(rootID, key); err != nil {
		return todo.List{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return todo.List{}, fmt.Errorf("begin todo list update: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	// Take the write lock before reading: a read transaction cannot upgrade
	// once another connection has written. The insert takes it even when the
	// list already exists.
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO todo_lists (root_id, session_id, agent_name, toolset_key, last_id, todos)
		SELECT ?, ?, ?, ?, 0, '[]'
		WHERE EXISTS (SELECT 1 FROM sessions WHERE id = ? AND (parent_id IS NULL OR parent_id = ''))
		ON CONFLICT (session_id, agent_name, toolset_key) DO NOTHING`,
		rootID, key.SessionID, key.AgentName, key.ToolsetKey, rootID); err != nil {
		return todo.List{}, fmt.Errorf("create todo list: %w", err)
	}
	list, err := readTodoList(ctx, tx, rootID, key)
	if err != nil {
		return todo.List{}, err
	}
	list, err = update(list)
	if err != nil {
		return todo.List{}, err
	}
	todos := list.Todos
	if todos == nil {
		todos = []todo.Todo{}
	}
	encoded, err := json.Marshal(todos)
	if err != nil {
		return todo.List{}, fmt.Errorf("encode todo list: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE todo_lists SET last_id = ?, todos = ?
		WHERE session_id = ? AND agent_name = ? AND toolset_key = ?`,
		list.LastID, string(encoded), key.SessionID, key.AgentName, key.ToolsetKey); err != nil {
		return todo.List{}, fmt.Errorf("save todo list: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return todo.List{}, fmt.Errorf("commit todo list: %w", err)
	}
	return list, nil
}

func (s *SQLiteSessionStore) ReadTodoList(ctx context.Context, rootID string, key TodoListKey) (todo.List, error) {
	if err := validateTodoListKey(rootID, key); err != nil {
		return todo.List{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return todo.List{}, fmt.Errorf("begin todo list read: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	return readTodoList(ctx, tx, rootID, key)
}

func readTodoList(ctx context.Context, q querier, rootID string, key TodoListKey) (todo.List, error) {
	var isRoot, ownedElsewhere bool
	if err := q.QueryRowContext(ctx, `SELECT
		EXISTS (SELECT 1 FROM sessions WHERE id = ? AND (parent_id IS NULL OR parent_id = '')),
		EXISTS (SELECT 1 FROM todo_lists WHERE session_id = ? AND root_id != ?)`,
		rootID, key.SessionID, rootID).Scan(&isRoot, &ownedElsewhere); err != nil {
		return todo.List{}, fmt.Errorf("check todo list owner: %w", err)
	}
	if !isRoot || ownedElsewhere {
		return todo.List{}, ErrTodoListOwner
	}
	var list todo.List
	var encoded string
	err := q.QueryRowContext(ctx, `SELECT last_id, todos FROM todo_lists
		WHERE session_id = ? AND agent_name = ? AND toolset_key = ?`,
		key.SessionID, key.AgentName, key.ToolsetKey).Scan(&list.LastID, &encoded)
	if errors.Is(err, sql.ErrNoRows) {
		return todo.List{}, nil
	}
	if err != nil {
		return todo.List{}, fmt.Errorf("read todo list: %w", err)
	}
	if err := json.Unmarshal([]byte(encoded), &list.Todos); err != nil {
		return todo.List{}, fmt.Errorf("decode todo list: %w", err)
	}
	return list, nil
}
