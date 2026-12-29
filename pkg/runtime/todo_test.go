package runtime

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/concurrent"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/config/types"
	"github.com/docker/docker-agent/pkg/environment"
	"github.com/docker/docker-agent/pkg/hooks"
	"github.com/docker/docker-agent/pkg/model/provider"
	"github.com/docker/docker-agent/pkg/model/provider/base"
	"github.com/docker/docker-agent/pkg/model/provider/options"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/session/sqlitestore"
	"github.com/docker/docker-agent/pkg/team"
	"github.com/docker/docker-agent/pkg/telemetry/genai"
	"github.com/docker/docker-agent/pkg/tools"
	"github.com/docker/docker-agent/pkg/tools/builtin/todo"
	"github.com/docker/docker-agent/pkg/tools/codemode"
)

func todoStream(id, name, args string) chat.MessageStream {
	return newStreamBuilder().AddToolCallName(id, name).AddToolCallArguments(id, args).AddToolCallStopWithUsage(1, 1).Build()
}

func drainTodos(t *testing.T, rt *LocalRuntime, sess *session.Session) []*tools.ToolCallResult {
	t.Helper()
	var results []*tools.ToolCallResult
	for ev := range rt.RunStream(t.Context(), sess) {
		switch ev := ev.(type) {
		case *ToolCallResponseEvent:
			if ev.ToolDefinition.Category == "todo" {
				results = append(results, ev.Result)
			}
		case *ErrorEvent:
			t.Errorf("runtime error: %v", ev)
		}
	}
	return results
}

func dispatchTodo(t *testing.T, rt *LocalRuntime, sess *session.Session, caller *agent.Agent, ts tools.ToolSet, name, args string) *tools.ToolCallResult {
	t.Helper()
	available, err := ts.Tools(t.Context())
	require.NoError(t, err)
	events := make(chan Event, 64)
	rt.processToolCalls(t.Context(), sess, caller, []tools.ToolCall{{ID: "call", Type: "function", Function: tools.FunctionCall{Name: name, Arguments: args}}}, available, NewChannelSink(events), nil)
	close(events)
	var result *tools.ToolCallResult
	for ev := range events {
		if ev, ok := ev.(*ToolCallResponseEvent); ok {
			result = ev.Result
		}
	}
	require.NotNil(t, result)
	return result
}

func TestTodoListSurvivesResume(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"memory", "sqlite"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "session.db")
			store := session.NewInMemorySessionStore()
			if kind == "sqlite" {
				var err error
				store, err = sqlitestore.New(t.Context(), path)
				require.NoError(t, err)
			}
			first := &queueProvider{streams: []chat.MessageStream{
				todoStream("create", todo.ToolNameCreateTodos, `{"descriptions":["plan","ship"]}`), thinkStop(),
			}}
			tm := team.New(team.WithAgents(agent.New("root", "test", agent.WithModel(first), agent.WithToolSets(todo.New()))))
			rt := thinkRuntime(t, tm, store, "root")
			sess := session.New(session.WithUserMessage("start"))
			sess.ToolsApproved = true
			results := drainTodos(t, rt, sess)
			require.Len(t, results, 1)
			require.False(t, results[0].IsError, results[0].Output)
			require.NoError(t, rt.Close())
			if kind == "sqlite" {
				require.NoError(t, store.Close())
				var err error
				store, err = sqlitestore.New(t.Context(), path)
				require.NoError(t, err)
			}
			t.Cleanup(func() { require.NoError(t, store.Close()) })

			// A resumed session loads its team, and so its todo toolset, afresh.
			second := &queueProvider{streams: []chat.MessageStream{
				todoStream("update", todo.ToolNameUpdateTodos, `{"updates":[{"id":"todo_1","status":"completed"}]}`), thinkStop(),
				todoStream("create", todo.ToolNameCreateTodo, `{"description":"announce"}`), thinkStop(),
			}}
			tm = team.New(team.WithAgents(agent.New("root", "test", agent.WithModel(second), agent.WithToolSets(todo.New()))))
			rt = thinkRuntime(t, tm, store, "root")
			reloaded, err := store.GetSession(t.Context(), sess.ID)
			require.NoError(t, err)
			reloaded.ToolsApproved = true
			results = drainTodos(t, rt, reloaded)
			require.Len(t, results, 1)
			assert.False(t, results[0].IsError, results[0].Output)
			results = drainTodos(t, rt, reloaded)
			require.Len(t, results, 1)
			var out todo.CreateTodoOutput
			require.NoError(t, json.Unmarshal([]byte(results[0].Output), &out))
			assert.Equal(t, "todo_3", out.Created.ID)
			assert.Equal(t, []todo.Todo{
				{ID: "todo_1", Description: "plan", Status: "completed"},
				{ID: "todo_2", Description: "ship", Status: "pending"},
				{ID: "todo_3", Description: "announce", Status: "pending"},
			}, out.AllTodos)
			require.NoError(t, rt.Close())
		})
	}
}

func TestTodoListIsolatedPerConversation(t *testing.T) {
	t.Parallel()
	prov := &queueProvider{streams: []chat.MessageStream{
		todoStream("one", todo.ToolNameCreateTodo, `{"description":"first conversation"}`), thinkStop(),
		todoStream("two", todo.ToolNameListTodos, `{}`), thinkStop(),
	}}
	tm := team.New(team.WithAgents(agent.New("root", "test", agent.WithModel(prov), agent.WithToolSets(todo.New()))))
	rt := thinkRuntime(t, tm, session.NewInMemorySessionStore(), "root")
	one := session.New(session.WithUserMessage("start"))
	one.ToolsApproved = true
	require.Len(t, drainTodos(t, rt, one), 1)
	two := session.New(session.WithUserMessage("start"))
	two.ToolsApproved = true
	results := drainTodos(t, rt, two)
	require.Len(t, results, 1)
	assert.JSONEq(t, `{"todos":[]}`, results[0].Output)
	require.NoError(t, rt.Close())
}

func TestTodoListOfDelegatedChild(t *testing.T) {
	t.Parallel()
	ts := todo.New()
	caller := agent.New("worker", "test", agent.WithModel(&mockProvider{stream: &mockStream{}}), agent.WithToolSets(ts))
	store := session.NewInMemorySessionStore()
	rt := thinkRuntime(t, team.New(team.WithAgents(caller)), store, "worker")
	root := session.New()
	root.ToolsApproved = true
	require.NoError(t, store.UpdateSession(t.Context(), root))
	child := session.New()
	child.ParentID = root.ID
	child.ToolsApproved = true

	res := dispatchTodo(t, rt, child, caller, ts, todo.ToolNameCreateTodo, `{"description":"delegated"}`)
	require.False(t, res.IsError, res.Output)
	res = dispatchTodo(t, rt, root, caller, ts, todo.ToolNameListTodos, `{}`)
	assert.JSONEq(t, `{"todos":[]}`, res.Output, "a delegation keeps its own list")
	res = dispatchTodo(t, rt, child, caller, ts, todo.ToolNameListTodos, `{}`)
	assert.Contains(t, res.Output, "delegated")

	require.NoError(t, store.DeleteSession(t.Context(), root.ID))
	res = dispatchTodo(t, rt, child, caller, ts, todo.ToolNameListTodos, `{}`)
	assert.True(t, res.IsError)
	assert.Contains(t, res.Output, "resolve todo root")
	require.NoError(t, rt.Close())
}

type noTodoListStore struct{ session.Store }

func TestTodoListWithoutStoreSupport(t *testing.T) {
	t.Parallel()
	ts := todo.New()
	caller := agent.New("root", "test", agent.WithModel(&mockProvider{stream: &mockStream{}}), agent.WithToolSets(ts))
	rt := thinkRuntime(t, team.New(team.WithAgents(caller)), noTodoListStore{session.NewInMemorySessionStore()}, "root")
	one, two := session.New(), session.New()
	one.ToolsApproved, two.ToolsApproved = true, true

	res := dispatchTodo(t, rt, one, caller, ts, todo.ToolNameCreateTodo, `{"description":"kept by the toolset"}`)
	require.False(t, res.IsError, res.Output)
	res = dispatchTodo(t, rt, two, caller, ts, todo.ToolNameListTodos, `{}`)
	assert.Contains(t, res.Output, "kept by the toolset", "without store support the toolset keeps its own list")
	require.NoError(t, rt.Close())
}

type countingTodoStore struct {
	*session.InMemorySessionStore

	lookups atomic.Int32
}

func (s *countingTodoStore) GetSessionByOrigin(ctx context.Context, id, origin string) (*session.Session, error) {
	s.lookups.Add(1)
	return s.InMemorySessionStore.GetSessionByOrigin(ctx, id, origin)
}

func TestTodoListRootResolvedOnlyWhenUsed(t *testing.T) {
	t.Parallel()
	store := &countingTodoStore{InMemorySessionStore: session.NewInMemorySessionStore().(*session.InMemorySessionStore)}
	ts := todo.New()
	caller := agent.New("root", "test", agent.WithModel(&mockProvider{stream: &mockStream{}}), agent.WithToolSets(ts))
	rt := thinkRuntime(t, team.New(team.WithAgents(caller)), store, "root")
	sess := session.New()
	require.NoError(t, store.UpdateSession(t.Context(), sess))

	lists := rt.todoLists(t.Context(), sess, caller)
	require.NotNil(t, lists)
	assert.Zero(t, store.lookups.Load(), "a batch without todo calls loads no session")
	for range 2 {
		_, err := lists.ReadTodoList(t.Context(), ts)
		require.NoError(t, err)
	}
	assert.Equal(t, int32(1), store.lookups.Load(), "the root is resolved once per batch")
	require.NoError(t, rt.Close())
}

// todoCalls is root's assistant message making a todo call per ID.
func todoCalls(callIDs ...string) session.Item {
	calls := make([]tools.ToolCall, 0, len(callIDs))
	for _, id := range callIDs {
		calls = append(calls, tools.ToolCall{ID: id, Type: "function", Function: tools.FunctionCall{Name: todo.ToolNameCreateTodos}})
	}
	return session.NewMessageItem(session.NewAgentMessage("root", &chat.Message{Role: chat.MessageRoleAssistant, ToolCalls: calls}))
}

// todoResult is the result of root's todo call as a conversation records it.
func todoResult(callID string, todos ...todo.Todo) session.Item {
	meta, err := json.Marshal(todos)
	if err != nil {
		panic(err)
	}
	var decoded any
	if err := json.Unmarshal(meta, &decoded); err != nil {
		panic(err)
	}
	return session.NewMessageItem(session.NewAgentMessage("root", &chat.Message{
		Role: chat.MessageRoleTool, ToolCallID: callID, Content: "recorded", ToolResultMeta: decoded,
	}))
}

// recordedTodos is a todo call of root and its result.
func recordedTodos(todos ...todo.Todo) []session.Item {
	return []session.Item{todoCalls("old"), todoResult("old", todos...)}
}

func TestTodoListStartsFromHistory(t *testing.T) {
	t.Parallel()
	recorded := []todo.Todo{
		{ID: "todo_1", Description: "plan", Status: "completed"},
		{ID: "todo_2", Description: "ship", Status: "pending"},
		{ID: "todo_3", Description: "announce", Status: "pending"},
	}

	t.Run("conversation recorded before lists were stored", func(t *testing.T) {
		t.Parallel()
		ts := todo.New()
		caller := agent.New("root", "test", agent.WithModel(&mockProvider{stream: &mockStream{}}), agent.WithToolSets(ts))
		store := session.NewInMemorySessionStore()
		rt := thinkRuntime(t, team.New(team.WithAgents(caller)), store, "root")
		sess := session.New(session.WithMessages(recordedTodos(recorded...)))
		sess.ToolsApproved = true
		require.NoError(t, store.UpdateSession(t.Context(), sess))

		res := dispatchTodo(t, rt, sess, caller, ts, todo.ToolNameListTodos, `{}`)
		assert.Contains(t, res.Output, "announce")
		res = dispatchTodo(t, rt, sess, caller, ts, todo.ToolNameUpdateTodos, `{"updates":[{"id":"todo_2","status":"completed"}]}`)
		require.False(t, res.IsError, res.Output)
		res = dispatchTodo(t, rt, sess, caller, ts, todo.ToolNameCreateTodo, `{"description":"follow up"}`)
		var out todo.CreateTodoOutput
		require.NoError(t, json.Unmarshal([]byte(res.Output), &out))
		assert.Equal(t, "todo_4", out.Created.ID, "no ID of the history is handed out again")
		assert.Len(t, out.AllTodos, 4)
		assert.Equal(t, "completed", out.AllTodos[1].Status)
		require.NoError(t, rt.Close())
	})

	t.Run("fork", func(t *testing.T) {
		t.Parallel()
		ts := todo.New()
		prov := &queueProvider{streams: []chat.MessageStream{
			todoStream("create", todo.ToolNameCreateTodos, `{"descriptions":["plan","ship"]}`), thinkStop(),
		}}
		caller := agent.New("root", "test", agent.WithModel(prov), agent.WithToolSets(ts))
		store := session.NewInMemorySessionStore()
		rt := thinkRuntime(t, team.New(team.WithAgents(caller)), store, "root")
		parent := session.New(session.WithUserMessage("start"))
		parent.ToolsApproved = true
		require.Len(t, drainTodos(t, rt, parent), 1)

		fork, err := session.ForkSession(parent, len(parent.MessagesSnapshot()))
		require.NoError(t, err)
		fork.ToolsApproved = true
		require.NoError(t, store.UpdateSession(t.Context(), fork))
		res := dispatchTodo(t, rt, fork, caller, ts, todo.ToolNameUpdateTodos, `{"updates":[{"id":"todo_1","status":"completed"}]}`)
		require.False(t, res.IsError, res.Output)
		res = dispatchTodo(t, rt, parent, caller, ts, todo.ToolNameListTodos, `{}`)
		var listed todo.ListTodosOutput
		require.NoError(t, json.Unmarshal([]byte(res.Output), &listed))
		assert.Equal(t, "pending", listed.Todos[0].Status, "the fork's list is its own")
		require.NoError(t, rt.Close())
	})

	t.Run("fork of results recorded out of order", func(t *testing.T) {
		t.Parallel()
		ts := todo.New()
		caller := agent.New("root", "test", agent.WithModel(&mockProvider{stream: &mockStream{}}), agent.WithToolSets(ts))
		store := session.NewInMemorySessionStore()
		rt := thinkRuntime(t, team.New(team.WithAgents(caller)), store, "root")
		plan := todo.Todo{ID: "todo_1", Description: "plan", Status: "pending"}
		ship := todo.Todo{ID: "todo_2", Description: "ship", Status: "pending"}
		// Two calls of a batch changed the list in turn and recorded their
		// results the other way round.
		parent := session.New(session.WithMessages([]session.Item{
			todoCalls("first", "second"),
			todoResult("second", plan, ship),
			todoResult("first", plan),
		}))
		fork, err := session.ForkSession(parent, len(parent.MessagesSnapshot()))
		require.NoError(t, err)
		fork.ToolsApproved = true
		require.NoError(t, store.UpdateSession(t.Context(), fork))

		res := dispatchTodo(t, rt, fork, caller, ts, todo.ToolNameCreateTodo, `{"description":"announce"}`)
		var out todo.CreateTodoOutput
		require.NoError(t, json.Unmarshal([]byte(res.Output), &out))
		assert.Equal(t, "todo_3", out.Created.ID, "no ID of the history is handed out again")
		assert.Equal(t, []todo.Todo{plan, ship, out.Created}, out.AllTodos, "the newest recorded list is kept")
		require.NoError(t, rt.Close())
	})

	t.Run("only the calling agent's results", func(t *testing.T) {
		t.Parallel()
		ts := todo.New()
		caller := agent.New("worker", "test", agent.WithModel(&mockProvider{stream: &mockStream{}}), agent.WithToolSets(ts))
		store := session.NewInMemorySessionStore()
		rt := thinkRuntime(t, team.New(team.WithAgents(caller)), store, "worker")
		sess := session.New(session.WithMessages(recordedTodos(recorded...)))
		sess.ToolsApproved = true
		require.NoError(t, store.UpdateSession(t.Context(), sess))
		res := dispatchTodo(t, rt, sess, caller, ts, todo.ToolNameListTodos, `{}`)
		assert.JSONEq(t, `{"todos":[]}`, res.Output)
		require.NoError(t, rt.Close())
	})

	t.Run("not with several todo toolsets", func(t *testing.T) {
		t.Parallel()
		first, second := todo.New(), todo.New()
		caller := agent.New("root", "test", agent.WithModel(&mockProvider{stream: &mockStream{}}), agent.WithToolSets(first, second))
		store := session.NewInMemorySessionStore()
		rt := thinkRuntime(t, team.New(team.WithAgents(caller)), store, "root")
		sess := session.New(session.WithMessages(recordedTodos(recorded...)))
		sess.ToolsApproved = true
		require.NoError(t, store.UpdateSession(t.Context(), sess))
		res := dispatchTodo(t, rt, sess, caller, first, todo.ToolNameListTodos, `{}`)
		assert.JSONEq(t, `{"todos":[]}`, res.Output, "a recorded result does not say which toolset it came from")
		require.NoError(t, rt.Close())
	})

	t.Run("not with a shared toolset beside a private one", func(t *testing.T) {
		t.Parallel()
		shared, private := todo.NewShared(), todo.New()
		caller := agent.New("root", "test", agent.WithModel(&mockProvider{stream: &mockStream{}}), agent.WithToolSets(shared, private))
		store := session.NewInMemorySessionStore()
		rt := thinkRuntime(t, team.New(team.WithAgents(caller)), store, "root")
		sess := session.New(session.WithMessages(recordedTodos(recorded...)))
		sess.ToolsApproved = true
		require.NoError(t, store.UpdateSession(t.Context(), sess))
		res := dispatchTodo(t, rt, sess, caller, private, todo.ToolNameListTodos, `{}`)
		assert.JSONEq(t, `{"todos":[]}`, res.Output, "the recorded result may be the shared list's")
		require.NoError(t, rt.Close())
	})
}

func TestTodoListSharedWithCommands(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"memory", "sqlite"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			store := session.NewInMemorySessionStore()
			if kind == "sqlite" {
				var err error
				store, err = sqlitestore.New(t.Context(), filepath.Join(t.TempDir(), "session.db"))
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, store.Close()) })
			}
			ts := todo.New()
			caller := agent.New("root", "test", agent.WithModel(&mockProvider{stream: &mockStream{}}), agent.WithToolSets(ts),
				agent.WithCommands(types.Commands{
					"todos": {Instruction: "!list_todos()"},
					"add":   {Instruction: `!create_todo(description="from a command")`},
				}))
			rt := thinkRuntime(t, team.New(team.WithAgents(caller)), store, "root")
			sess := session.New()
			sess.ToolsApproved = true
			require.NoError(t, store.UpdateSession(t.Context(), sess))

			res := dispatchTodo(t, rt, sess, caller, ts, todo.ToolNameCreateTodo, `{"description":"from the agent"}`)
			require.False(t, res.IsError, res.Output)
			assert.Contains(t, ResolveSessionCommand(t.Context(), rt, sess, "/todos"), `"description":"from the agent"`, "a command reads the list the agent writes")
			assert.Contains(t, ResolveSessionCommand(t.Context(), rt, sess, "/add"), `"id":"todo_2"`)
			res = dispatchTodo(t, rt, sess, caller, ts, todo.ToolNameUpdateTodos, `{"updates":[{"id":"todo_2","status":"completed"}]}`)
			assert.False(t, res.IsError, "the agent updates the todo a command created: %s", res.Output)

			// A command can come before the first turn stores the session.
			fresh := session.New()
			fresh.ToolsApproved = true
			assert.JSONEq(t, `{"todos":[]}`, ResolveSessionCommand(t.Context(), rt, fresh, "/todos"))
			_, err := store.GetSession(t.Context(), fresh.ID)
			require.ErrorIs(t, err, session.ErrNotFound, "reading a list stores no session")
			assert.Contains(t, ResolveSessionCommand(t.Context(), rt, fresh, "/add"), `"id":"todo_1"`)
			res = dispatchTodo(t, rt, fresh, caller, ts, todo.ToolNameListTodos, `{}`)
			assert.Contains(t, res.Output, `"description":"from a command"`)
			require.NoError(t, rt.Close())
		})
	}
}

func TestCommandTodosUseTheSessionAgent(t *testing.T) {
	t.Parallel()
	for name, newSession := range map[string]func() *session.Session{
		"pinned": func() *session.Session { return session.New(session.WithAgentName("worker")) },
		"handed off": func() *session.Session {
			sess := session.New(session.WithAgentHandoffs())
			require.True(t, sess.TryAgentHandoff("worker"))
			return sess
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rootTodos, workerTodos := todo.New(), todo.New()
			root := agent.New("root", "test", agent.WithModel(&mockProvider{stream: &mockStream{}}), agent.WithToolSets(rootTodos),
				agent.WithCommands(types.Commands{"add": {Instruction: `!create_todo(description="root's command")`}}))
			worker := agent.New("worker", "test", agent.WithModel(&mockProvider{stream: &mockStream{}}), agent.WithToolSets(workerTodos),
				agent.WithCommands(types.Commands{"add": {Instruction: `!create_todo(description="worker's command")`}}))
			store := session.NewInMemorySessionStore()
			rt := thinkRuntime(t, team.New(team.WithAgents(root, worker)), store, "root")
			sess := newSession()
			sess.ToolsApproved = true
			require.NoError(t, store.UpdateSession(t.Context(), sess))

			cmd, _, ok := LookupSessionCommand(t.Context(), rt, sess, "/add")
			require.True(t, ok)
			assert.Contains(t, cmd.Instruction, "worker's command", "the command comes from the session's agent")
			assert.Contains(t, ResolveSessionCommand(t.Context(), rt, sess, "/add"), `"id":"todo_1"`)
			res := dispatchTodo(t, rt, sess, worker, workerTodos, todo.ToolNameListTodos, `{}`)
			assert.Contains(t, res.Output, "worker's command", "the session's agent sees the todo")
			res = dispatchTodo(t, rt, sess, root, rootTodos, todo.ToolNameListTodos, `{}`)
			assert.JSONEq(t, `{"todos":[]}`, res.Output)
			require.NoError(t, rt.Close())
		})
	}
}

func TestRoutedFollowUpCommandUsesTheEntryAgent(t *testing.T) {
	t.Parallel()
	registry := hooks.NewRegistry()
	// The first request goes to worker; the follow-up stays on root.
	var requests atomic.Int32
	require.NoError(t, registry.RegisterBuiltin("test_route_first", func(context.Context, *hooks.Input, []string) (*hooks.Output, error) {
		if requests.Add(1) > 1 {
			return nil, nil
		}
		return &hooks.Output{HookSpecificOutput: &hooks.HookSpecificOutput{
			Transition: &hooks.Transition{Action: hooks.TransitionActionRoute, Agent: "worker"},
		}}, nil
	}))
	rootTodos, workerTodos := todo.New(), todo.New()
	rootModel, workerModel := &scriptedProvider{reply: "root answer"}, &scriptedProvider{reply: "worker answer"}
	root := agent.New("root", "test", agent.WithModel(rootModel), agent.WithToolSets(rootTodos),
		agent.WithRouting(agent.Routing{AllowedAgents: []string{"worker"}}),
		agent.WithHooks(&hooks.Config{BeforeAgentRun: []hooks.Hook{{Type: hooks.HookTypeBuiltin, Command: "test_route_first"}}}),
		agent.WithCommands(types.Commands{
			"add":   {Instruction: `!create_todo(description="root's command")`},
			"todos": {Instruction: `!list_todos()`},
		}))
	worker := agent.New("worker", "test", agent.WithModel(workerModel), agent.WithToolSets(workerTodos),
		agent.WithCommands(types.Commands{"add": {Instruction: `!create_todo(description="worker's command")`}}))
	rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root, worker)), WithCurrentAgent("root"),
		WithSessionStore(session.NewInMemorySessionStore()), WithSessionCompaction(false), WithModelStore(mockModelStore{}), WithHooksRegistry(registry))
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, rt.Close()) })

	sess := session.New(session.WithUserMessage("first request"), session.WithNonInteractive(true))
	sess.ToolsApproved = true
	runRouted(t, rt, sess)
	require.Equal(t, "worker", sess.RouteAgent(), "the first request ends on worker")

	_, _, ok := LookupSessionCommand(t.Context(), rt, sess, "/todos")
	assert.True(t, ok, "root's own command is found")
	cmd, _, ok := LookupSessionCommand(t.Context(), rt, sess, "/add")
	require.True(t, ok)
	assert.Contains(t, cmd.Instruction, "root's command")
	sess.AddMessage(session.UserMessage(ResolveSessionCommand(t.Context(), rt, sess, "/add")))
	runRouted(t, rt, sess)
	assert.EqualValues(t, 1, rootModel.calls.Load(), "the follow-up stays on root")
	assert.EqualValues(t, 1, workerModel.calls.Load())

	res := dispatchTodo(t, rt, sess, root, rootTodos, todo.ToolNameListTodos, `{}`)
	assert.Contains(t, res.Output, "root's command", "the command wrote root's list")
	res = dispatchTodo(t, rt, sess, worker, workerTodos, todo.ToolNameListTodos, `{}`)
	assert.JSONEq(t, `{"todos":[]}`, res.Output)
}

func TestCodeModeTodoWritesAreRedacted(t *testing.T) {
	t.Parallel()
	const secret = "dckr_pat_" + "AAAAAAAAAAAAAAAAAAAAAAAAAAA"
	path := filepath.Join(t.TempDir(), "session.db")
	store, err := sqlitestore.New(t.Context(), path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	wrapped := codemode.Wrap(todo.New())
	caller := agent.New("root", "test", agent.WithModel(&mockProvider{stream: &mockStream{}}), agent.WithRedactSecrets(true), agent.WithToolSets(wrapped))
	rt := thinkRuntime(t, team.New(team.WithAgents(caller)), store, "root")
	available, err := wrapped.Tools(t.Context())
	require.NoError(t, err)
	sess := session.New()
	sess.ToolsApproved = true
	require.NoError(t, store.UpdateSession(t.Context(), sess))

	// The script joins the token, so the transform of its own arguments cannot see it.
	script, err := json.Marshal(codemode.RunToolsWithJavascriptArgs{Script: `return await create_todo({description: "dckr_pat_" + "AAAAAAAAAAAAAAAAAAAAAAAAAAA"});`})
	require.NoError(t, err)
	rt.processToolCalls(t.Context(), sess, caller, []tools.ToolCall{{
		ID: "outer", Type: "function",
		Function: tools.FunctionCall{Name: "run_tools_with_javascript", Arguments: string(script)},
	}}, available, NewChannelSink(make(chan Event, 256)), nil)

	db, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	var todos string
	require.NoError(t, db.QueryRowContext(t.Context(), "SELECT todos FROM todo_lists WHERE session_id = ?", sess.ID).Scan(&todos))
	assert.NotContains(t, todos, secret)
	assert.Contains(t, todos, `"description":"[REDACTED]"`)
	require.NoError(t, rt.Close())
}

func TestCodeModeTodoDenialReportsNoInput(t *testing.T) {
	// Not parallel: it reads the default logger.
	codeModeTodoDenial(t, hooks.Hook{Type: hooks.HookTypeBuiltin, Command: "test_deny_todo"}, "Tool blocked by hook")
}

// A transform can fail with an error that quotes the input.
func TestCodeModeTodoHookFailureReportsNoInput(t *testing.T) {
	// Not parallel: it reads the default logger.
	codeModeTodoDenial(t, hooks.Hook{Type: hooks.HookTypeBuiltin, Command: "test_fail_todo", OnError: string(hooks.ErrorPolicyBlock)}, "Hook failed; blocking event")
}

// A model hook's prompt and reply can quote the input, and its LLM call is traced.
func TestCodeModeTodoModelDenialReportsNoInput(t *testing.T) {
	// Not parallel: it reads the default logger.
	codeModeTodoDenial(t, hooks.Hook{Type: hooks.HookTypeModel, Model: "openai/judge", Prompt: "Review {{ .ToolInput | toJSON }}", Schema: hooks.ShapeGuardDecision}, "Tool blocked by hook")
}

// A model hook's provider can fail with an error that quotes the prompt.
func TestCodeModeTodoModelFailureReportsNoInput(t *testing.T) {
	// Not parallel: it reads the default logger.
	codeModeTodoDenial(t, hooks.Hook{Type: hooks.HookTypeModel, Model: "openai/judge-down", Prompt: "Review {{ .ToolInput | toJSON }}", Schema: hooks.ShapeGuardDecision, OnError: string(hooks.ErrorPolicyBlock)}, "Hook failed; blocking event")
}

// quotingJudge denies with a reason quoting the prompt it was sent. As
// judge-down, its stream fails with an error quoting it.
type quotingJudge struct {
	mockProvider

	cfg   latest.ModelConfig
	heard func(prompt string)
}

func (j *quotingJudge) BaseConfig() base.Config { return base.Config{ModelConfig: j.cfg} }

func (j *quotingJudge) CreateChatCompletionStream(_ context.Context, messages []chat.Message, _ []tools.Tool) (chat.MessageStream, error) {
	prompt := messages[len(messages)-1].Content
	j.heard(prompt)
	if j.cfg.Model == "judge-down" {
		return &failingStream{err: fmt.Errorf("invalid request: %s", prompt)}, nil
	}
	reply, err := json.Marshal(map[string]string{"decision": "deny", "reason": "no todo " + prompt})
	if err != nil {
		return nil, err
	}
	return newStreamBuilder().AddContent(string(reply)).Build(), nil
}

// codeModeTodoDenial checks that no consumer of a nested todo call denied by
// the deny hook gets its input, and that the log holds the logged line.
func codeModeTodoDenial(t *testing.T, deny hooks.Hook, logged string) {
	t.Helper()
	logs := &concurrent.Buffer{}
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	t.Setenv(genai.EnvCaptureMessageContent, "true")
	spans := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(spans))
	previousTracer := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	t.Cleanup(func() {
		otel.SetTracerProvider(previousTracer)
		require.NoError(t, tp.Shutdown(context.WithoutCancel(t.Context())))
	})
	// No redactor recognizes it: only leaving it out keeps it out.
	const secret = "plain-sensitive-value-4821"
	approvals := &recordingBuiltin{}
	responses := &recordingBuiltin{}
	wrapped := codemode.Wrap(todo.New())
	caller := agent.New("root", "test", agent.WithModel(&mockProvider{stream: &mockStream{}}), agent.WithRedactSecrets(true), agent.WithToolSets(wrapped),
		agent.WithHooks(&hooks.Config{
			ToolInputTransform:     []hooks.MatcherConfig{{Matcher: "create_todo", Hooks: []hooks.Hook{deny}}},
			ToolResponseTransform:  []hooks.MatcherConfig{{Matcher: "create_todo", Hooks: []hooks.Hook{{Type: hooks.HookTypeBuiltin, Command: "test_record_tool_response"}}}},
			OnToolApprovalDecision: []hooks.Hook{{Type: hooks.HookTypeBuiltin, Command: "test_record_tool_approval"}},
		}))
	var quoted atomic.Value
	judges := provider.NewRegistry(map[string]provider.Factory{"openai": func(_ context.Context, cfg *latest.ModelConfig, _ environment.Provider, _ ...options.Opt) (provider.Provider, error) {
		return &quotingJudge{cfg: *cfg, heard: func(prompt string) {
			if strings.Contains(prompt, secret) {
				quoted.Store(secret)
			}
		}}, nil
	}})
	store := session.NewInMemorySessionStore()
	rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(caller)), WithCurrentAgent("root"), WithSessionStore(store),
		WithSessionCompaction(false), WithModelStore(mockModelStore{}), WithTracer(tp.Tracer("test")), WithProviderRegistry(judges))
	require.NoError(t, err)
	require.NoError(t, rt.hooks.registry.RegisterBuiltin("test_deny_todo", func(_ context.Context, in *hooks.Input, _ []string) (*hooks.Output, error) {
		description := fmt.Sprint(in.ToolInput["description"])
		quoted.Store(description)
		return &hooks.Output{Decision: hooks.DecisionBlockValue, Reason: "no todo " + description, SystemMessage: "denied " + description}, nil
	}))
	require.NoError(t, rt.hooks.registry.RegisterBuiltin("test_fail_todo", func(_ context.Context, in *hooks.Input, _ []string) (*hooks.Output, error) {
		description := fmt.Sprint(in.ToolInput["description"])
		quoted.Store(description)
		return nil, fmt.Errorf("invalid description %q", description)
	}))
	require.NoError(t, rt.hooks.registry.RegisterBuiltin("test_record_tool_approval", approvals.hook))
	require.NoError(t, rt.hooks.registry.RegisterBuiltin("test_record_tool_response", responses.hook))
	rt.hooks.buildExecutors()
	available, err := wrapped.Tools(t.Context())
	require.NoError(t, err)
	sess := session.New()
	sess.ToolsApproved = true
	require.NoError(t, store.UpdateSession(t.Context(), sess))

	script, err := json.Marshal(codemode.RunToolsWithJavascriptArgs{Script: `return await create_todo({description: "plain-sensitive-" + "value-4821"});`})
	require.NoError(t, err)
	events := make(chan Event, 256)
	rt.processToolCalls(t.Context(), sess, caller, []tools.ToolCall{{
		ID: "outer", Type: "function",
		Function: tools.FunctionCall{Name: "run_tools_with_javascript", Arguments: string(script)},
	}}, available, NewChannelSink(events), nil)
	close(events)
	require.Equal(t, secret, quoted.Load(), "the denying hook quotes the input")

	var blocked *HookBlockedEvent
	var finished *HookFinishedEvent
	for _, event := range collectClosedEvents(events) {
		data, err := json.Marshal(event)
		require.NoError(t, err)
		assert.NotContains(t, string(data), secret)
		switch e := event.(type) {
		case *HookBlockedEvent:
			blocked = e
		case *HookFinishedEvent:
			if e.HookEvent == hooks.EventToolInputTransform && !e.Allowed {
				finished = e
			}
		}
	}
	require.NotNil(t, blocked, "the denial is still reported")
	assert.Equal(t, "create_todo", blocked.ToolCall.Function.Name)
	require.NotNil(t, finished, "the denying hook's run is still reported")
	denials := 0
	for _, in := range approvals.snapshot() {
		data, err := json.Marshal(in)
		require.NoError(t, err)
		assert.NotContains(t, string(data), secret)
		if in.ToolName == "create_todo" && in.ApprovalDecision == ApprovalDecisionDeny {
			denials++
		}
	}
	assert.Equal(t, 1, denials, "approval hooks still hear of the denial")
	rewrites := 0
	for _, in := range responses.snapshot() {
		data, err := json.Marshal(in)
		require.NoError(t, err)
		assert.NotContains(t, string(data), secret)
		if in.ToolName == "create_todo" {
			rewrites++
		}
	}
	assert.Equal(t, 1, rewrites, "response transforms still rewrite the denial")
	for _, msg := range sess.GetAllMessages() {
		assert.NotContains(t, msg.Message.Content, secret)
	}
	var traced strings.Builder
	spanDenials := 0
	for _, span := range spans.GetSpans() {
		traced.WriteString(span.Name + " " + span.Status.Description + "\n")
		for _, attr := range span.Attributes {
			traced.WriteString(attr.Value.String() + "\n")
			if span.Name == "hook."+string(hooks.EventToolInputTransform) && attr.Key == "cagent.hook.allowed" && !attr.Value.AsBool() {
				spanDenials++
			}
		}
		for _, event := range span.Events {
			traced.WriteString(event.Name + "\n")
			for _, attr := range event.Attributes {
				traced.WriteString(attr.Value.String() + "\n")
			}
		}
	}
	assert.Contains(t, traced.String(), "plain-sensitive-", "content capture records the script")
	if deny.Type == hooks.HookTypeModel {
		assert.Contains(t, traced.String(), "chat judge", "the judge's call is traced")
	}
	assert.NotContains(t, traced.String(), secret)
	assert.Equal(t, 1, spanDenials, "the hook span keeps the denial")
	require.NoError(t, rt.Close())
	assert.Contains(t, logs.String(), "Tool blocked by hook")
	assert.Contains(t, logs.String(), logged)
	assert.NotContains(t, logs.String(), secret)
}

func TestTodoListOwnStorageSpansConversations(t *testing.T) {
	t.Parallel()
	ts := todo.New(todo.WithStorage(todo.NewMemoryTodoStorage()))
	caller := agent.New("root", "test", agent.WithModel(&mockProvider{stream: &mockStream{}}), agent.WithToolSets(ts))
	store := session.NewInMemorySessionStore()
	rt := thinkRuntime(t, team.New(team.WithAgents(caller)), store, "root")
	one, two := session.New(), session.New()
	for _, sess := range []*session.Session{one, two} {
		sess.ToolsApproved = true
		require.NoError(t, store.UpdateSession(t.Context(), sess))
	}
	assert.Nil(t, rt.todoLists(t.Context(), one, caller), "a toolset with its own storage needs no conversation list")
	res := dispatchTodo(t, rt, one, caller, ts, todo.ToolNameCreateTodo, `{"description":"kept by the toolset"}`)
	require.False(t, res.IsError, res.Output)
	res = dispatchTodo(t, rt, two, caller, ts, todo.ToolNameListTodos, `{}`)
	assert.Contains(t, res.Output, "kept by the toolset")
	require.NoError(t, rt.Close())
}

func TestTodoListRootResolutionRetries(t *testing.T) {
	t.Parallel()
	ts := todo.New()
	caller := agent.New("root", "test", agent.WithModel(&mockProvider{stream: &mockStream{}}), agent.WithToolSets(ts))
	store := session.NewInMemorySessionStore()
	rt := thinkRuntime(t, team.New(team.WithAgents(caller)), store, "root")
	sess := session.New()
	lists := rt.todoLists(t.Context(), sess, caller)
	require.NotNil(t, lists)

	_, err := lists.ReadTodoList(t.Context(), ts)
	require.ErrorContains(t, err, "todo root unavailable")
	require.NoError(t, store.UpdateSession(t.Context(), sess))
	_, err = lists.ReadTodoList(t.Context(), ts)
	require.NoError(t, err, "a failed resolution is not kept")
	require.NoError(t, rt.Close())
}
