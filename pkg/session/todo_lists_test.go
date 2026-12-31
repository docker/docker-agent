package session

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	todo "github.com/docker/docker-agent/pkg/tools/builtin/todo/types"
)

func addTodo(description string) func(todo.List) (todo.List, error) {
	return func(list todo.List) (todo.List, error) {
		list.LastID++
		list.Todos = append(list.Todos, todo.Todo{ID: fmt.Sprintf("todo_%d", list.LastID), Description: description, Status: "pending"})
		return list, nil
	}
}

func descriptions(list todo.List) []string {
	var out []string
	for _, item := range list.Todos {
		out = append(out, item.Description)
	}
	return out
}

func TestTodoListStore(t *testing.T) {
	t.Parallel()
	scratchpadStores(t, func(t *testing.T, store Store) {
		t.Helper()
		ctx := t.Context()
		lists := store.(TodoListStore)
		root := New()
		key := TodoListKey{SessionID: root.ID, AgentName: "root", ToolsetKey: "cfg:0"}
		_, err := lists.UpdateTodoList(ctx, root.ID, key, addTodo("before persistence"))
		require.ErrorIs(t, err, ErrTodoListOwner)
		_, err = lists.ReadTodoList(ctx, root.ID, key)
		require.ErrorIs(t, err, ErrTodoListOwner)
		require.NoError(t, store.UpdateSession(ctx, root))

		list, err := lists.ReadTodoList(ctx, root.ID, key)
		require.NoError(t, err)
		assert.Equal(t, todo.List{}, list)
		list, err = lists.UpdateTodoList(ctx, root.ID, key, addTodo("first"))
		require.NoError(t, err)
		assert.Equal(t, todo.List{Todos: []todo.Todo{{ID: "todo_1", Description: "first", Status: "pending"}}, LastID: 1}, list)
		list.Todos[0].Status = "caller mutation"
		read, err := lists.ReadTodoList(ctx, root.ID, key)
		require.NoError(t, err)
		assert.Equal(t, "pending", read.Todos[0].Status, "callers get a copy")
		read.Todos[0].Status = "caller mutation"
		list, err = lists.UpdateTodoList(ctx, root.ID, key, func(list todo.List) (todo.List, error) {
			require.Equal(t, "pending", list.Todos[0].Status)
			list.Todos[0].Status = "completed"
			return addTodo("second")(list)
		})
		require.NoError(t, err)
		assert.Equal(t, todo.List{Todos: []todo.Todo{
			{ID: "todo_1", Description: "first", Status: "completed"},
			{ID: "todo_2", Description: "second", Status: "pending"},
		}, LastID: 2}, list)
		read, err = lists.ReadTodoList(ctx, root.ID, key)
		require.NoError(t, err)
		assert.Equal(t, list, read)

		_, err = lists.UpdateTodoList(ctx, root.ID, key, func(todo.List) (todo.List, error) {
			return todo.List{}, errors.New("rejected")
		})
		require.EqualError(t, err, "rejected")
		read, err = lists.ReadTodoList(ctx, root.ID, key)
		require.NoError(t, err)
		assert.Equal(t, list, read, "a failed update leaves the list as it was")

		for _, other := range []TodoListKey{
			{SessionID: root.ID, AgentName: "worker", ToolsetKey: "cfg:0"},
			{SessionID: root.ID, AgentName: "root", ToolsetKey: "cfg:1"},
			{SessionID: "unpersisted-child", AgentName: "root", ToolsetKey: "cfg:0"},
		} {
			isolated, err := lists.UpdateTodoList(ctx, root.ID, other, addTodo("isolated"))
			require.NoError(t, err)
			assert.Equal(t, []string{"isolated"}, descriptions(isolated))
		}

		otherRoot := New()
		require.NoError(t, store.UpdateSession(ctx, otherRoot))
		_, err = lists.UpdateTodoList(ctx, otherRoot.ID, key, addTodo("wrong owner"))
		require.ErrorIs(t, err, ErrTodoListOwner)
		_, err = lists.ReadTodoList(ctx, otherRoot.ID, key)
		require.ErrorIs(t, err, ErrTodoListOwner)
		freshKey := key
		freshKey.AgentName = "different-agent"
		_, err = lists.UpdateTodoList(ctx, otherRoot.ID, freshKey, addTodo("wrong root with fresh key"))
		require.ErrorIs(t, err, ErrTodoListOwner)

		child := New()
		child.ParentID = root.ID
		require.NoError(t, store.UpdateSession(ctx, child))
		_, err = lists.UpdateTodoList(ctx, child.ID, TodoListKey{SessionID: child.ID, AgentName: "worker", ToolsetKey: "cfg:0"}, addTodo("child as root"))
		require.ErrorIs(t, err, ErrTodoListOwner)

		_, err = lists.UpdateTodoList(ctx, "", key, addTodo("no root"))
		require.ErrorIs(t, err, ErrEmptyID)
		_, err = lists.ReadTodoList(ctx, root.ID, TodoListKey{SessionID: root.ID, AgentName: "root"})
		require.ErrorIs(t, err, ErrTodoListOwner)
		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		_, err = lists.UpdateTodoList(cancelled, root.ID, key, addTodo("cancelled"))
		require.ErrorIs(t, err, context.Canceled)

		read, err = lists.ReadTodoList(ctx, root.ID, key)
		require.NoError(t, err)
		assert.Equal(t, list, read)
	})
}

func TestTodoListStoreConcurrent(t *testing.T) {
	t.Parallel()
	scratchpadStores(t, func(t *testing.T, store Store) {
		t.Helper()
		root := New()
		require.NoError(t, store.UpdateSession(t.Context(), root))
		lists := store.(TodoListStore)
		key := TodoListKey{SessionID: root.ID, AgentName: "root", ToolsetKey: "cfg:0"}
		const n = 64
		errs := make([]error, n)
		var wg sync.WaitGroup
		for i := range n {
			wg.Go(func() {
				_, errs[i] = lists.UpdateTodoList(t.Context(), root.ID, key, addTodo(fmt.Sprintf("todo-%d", i)))
			})
		}
		wg.Wait()
		for _, err := range errs {
			require.NoError(t, err)
		}
		list, err := lists.ReadTodoList(t.Context(), root.ID, key)
		require.NoError(t, err)
		require.Len(t, list.Todos, n)
		assert.Equal(t, n, list.LastID)
		ids := make(map[string]bool)
		for _, item := range list.Todos {
			ids[item.ID] = true
		}
		assert.Len(t, ids, n, "every update saw the one before it")
	})
}

func TestTodoListStoreDeletion(t *testing.T) {
	t.Parallel()
	scratchpadStores(t, func(t *testing.T, store Store) {
		t.Helper()
		ctx := t.Context()
		root := New()
		child := New()
		child.ParentID = root.ID
		grandchild := New()
		grandchild.ParentID = child.ID
		for _, sess := range []*Session{root, child, grandchild} {
			require.NoError(t, store.UpdateSession(ctx, sess))
		}
		lists := store.(TodoListStore)
		keys := []TodoListKey{
			{SessionID: root.ID, AgentName: "root", ToolsetKey: "cfg:0"},
			{SessionID: child.ID, AgentName: "worker", ToolsetKey: "cfg:0"},
			{SessionID: grandchild.ID, AgentName: "worker", ToolsetKey: "cfg:0"},
			{SessionID: "aborted", AgentName: "worker", ToolsetKey: "cfg:0"},
		}
		for _, key := range keys {
			_, err := lists.UpdateTodoList(ctx, root.ID, key, addTodo("initial"))
			require.NoError(t, err)
		}
		require.NoError(t, store.DeleteSession(ctx, child.ID))
		for _, key := range keys[1:3] {
			list, err := lists.ReadTodoList(ctx, root.ID, key)
			require.NoError(t, err)
			assert.Empty(t, list.Todos)
		}
		list, err := lists.ReadTodoList(ctx, root.ID, keys[3])
		require.NoError(t, err)
		assert.Equal(t, []string{"initial"}, descriptions(list), "lists of unpersisted children stay with their root")

		require.NoError(t, store.DeleteSession(ctx, root.ID))
		_, err = lists.UpdateTodoList(ctx, root.ID, keys[3], addTodo("no resurrection"))
		require.ErrorIs(t, err, ErrTodoListOwner)
		require.NoError(t, store.UpdateSession(ctx, root))
		for _, key := range keys {
			list, err := lists.ReadTodoList(ctx, root.ID, key)
			require.NoError(t, err)
			assert.Empty(t, list.Todos)
		}
	})
}

func TestTodoListStoreSQLiteReopenAndMultipleHandles(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "sessions.db")
	store, err := newSQLiteStoreForTest(t, path)
	require.NoError(t, err)
	root := New()
	require.NoError(t, store.UpdateSession(t.Context(), root))
	key := TodoListKey{SessionID: root.ID, AgentName: "root", ToolsetKey: "cfg:0"}
	_, err = store.(TodoListStore).UpdateTodoList(t.Context(), root.ID, key, addTodo("before restart"))
	require.NoError(t, err)
	require.NoError(t, store.Close())

	store, err = newSQLiteStoreForTest(t, path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	second, err := newSQLiteStoreForTest(t, path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, second.Close()) })
	var wg sync.WaitGroup
	errs := make([]error, 20)
	for i := range errs {
		wg.Go(func() {
			writer := store
			if i%2 == 0 {
				writer = second
			}
			_, errs[i] = writer.(TodoListStore).UpdateTodoList(t.Context(), root.ID, key, addTodo(fmt.Sprintf("handle-%d", i)))
		})
	}
	wg.Wait()
	for _, err := range errs {
		require.NoError(t, err)
	}
	list, err := store.(TodoListStore).ReadTodoList(t.Context(), root.ID, key)
	require.NoError(t, err)
	require.Len(t, list.Todos, 21)
	assert.Equal(t, 21, list.LastID)
	assert.Equal(t, "before restart", list.Todos[0].Description)
}

func TestTodoListMigrationUpgrade(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "sessions.db")
	store, err := newSQLiteStoreForTest(t, path)
	require.NoError(t, err)
	root := New()
	require.NoError(t, store.UpdateSession(t.Context(), root))
	_, err = store.(*SQLiteSessionStore).db.ExecContext(t.Context(), `DROP TABLE todo_lists; DELETE FROM migrations WHERE id = 33`)
	require.NoError(t, err)
	require.NoError(t, store.Close())

	store, err = newSQLiteStoreForTest(t, path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	list, err := store.(TodoListStore).UpdateTodoList(t.Context(), root.ID, TodoListKey{SessionID: root.ID, AgentName: "root", ToolsetKey: "cfg:0"}, addTodo("upgraded"))
	require.NoError(t, err)
	assert.Equal(t, []string{"upgraded"}, descriptions(list))
}

func TestTodoListDeleteRollback(t *testing.T) {
	t.Parallel()
	store, err := newSQLiteStoreForTest(t, filepath.Join(t.TempDir(), "sessions.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	root, child := New(), New()
	child.ParentID = root.ID
	for _, sess := range []*Session{root, child} {
		require.NoError(t, store.UpdateSession(t.Context(), sess))
	}
	lists := store.(TodoListStore)
	key := TodoListKey{SessionID: child.ID, AgentName: "worker", ToolsetKey: "cfg:0"}
	_, err = lists.UpdateTodoList(t.Context(), root.ID, key, addTodo("retained"))
	require.NoError(t, err)
	_, err = store.(*SQLiteSessionStore).db.ExecContext(t.Context(), `CREATE TRIGGER prevent_session_delete BEFORE DELETE ON sessions BEGIN SELECT RAISE(ABORT, 'delete blocked'); END;`)
	require.NoError(t, err)
	require.Error(t, store.DeleteSession(t.Context(), child.ID))
	list, err := lists.ReadTodoList(t.Context(), root.ID, key)
	require.NoError(t, err)
	assert.Equal(t, []string{"retained"}, descriptions(list))
}

func TestTodoListSQLiteDeletionWithoutForeignKeys(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "sessions.db")
	seedSQLiteDBForTest(t, path)
	db, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	store, err := NewSQLiteSessionStoreFromDB(t.Context(), db)
	require.NoError(t, err)
	var foreignKeys int
	require.NoError(t, db.QueryRowContext(t.Context(), "PRAGMA foreign_keys").Scan(&foreignKeys))
	require.Zero(t, foreignKeys)

	roots := []*Session{New(), New()}
	keys := make([][]TodoListKey, len(roots))
	for i, root := range roots {
		require.NoError(t, store.UpdateSession(t.Context(), root))
		keys[i] = []TodoListKey{
			{SessionID: root.ID, AgentName: "root", ToolsetKey: "cfg:0"},
			{SessionID: root.ID + "-unpersisted", AgentName: "worker", ToolsetKey: "cfg:0"},
		}
		for _, key := range keys[i] {
			_, err := store.UpdateTodoList(t.Context(), root.ID, key, addTodo("initial"))
			require.NoError(t, err)
		}
	}
	require.NoError(t, store.DeleteSession(t.Context(), roots[0].ID))
	var count int
	require.NoError(t, db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM todo_lists WHERE root_id = ?", roots[0].ID).Scan(&count))
	require.Zero(t, count)
	require.NoError(t, db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM todo_lists").Scan(&count))
	require.Equal(t, 2, count)
	for _, key := range keys[1] {
		list, err := store.ReadTodoList(t.Context(), roots[1].ID, key)
		require.NoError(t, err)
		assert.Equal(t, []string{"initial"}, descriptions(list))
	}
	require.NoError(t, store.DeleteSession(t.Context(), roots[1].ID))
	require.NoError(t, db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM todo_lists").Scan(&count))
	require.Zero(t, count)
}
