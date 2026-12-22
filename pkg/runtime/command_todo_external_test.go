package runtime_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/concurrent"
	"github.com/docker/docker-agent/pkg/config/types"
	"github.com/docker/docker-agent/pkg/hooks"
	"github.com/docker/docker-agent/pkg/model/provider/base"
	"github.com/docker/docker-agent/pkg/modelsdev"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/runtime/jscommands"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/session/sqlitestore"
	"github.com/docker/docker-agent/pkg/team"
	"github.com/docker/docker-agent/pkg/tools"
	"github.com/docker/docker-agent/pkg/tools/builtin/todo"
	"github.com/docker/docker-agent/pkg/tools/codemode"
)

// idleModel satisfies the runtime's model check; commands never call it.
type idleModel struct{}

func (idleModel) ID() modelsdev.ID { return modelsdev.ParseIDOrZero("test/idle") }

func (idleModel) CreateChatCompletionStream(context.Context, []chat.Message, []tools.Tool) (chat.MessageStream, error) {
	return nil, errors.New("idle model")
}

func (idleModel) BaseConfig() base.Config { return base.Config{} }
func (idleModel) MaxTokens() int          { return 0 }

func TestCommandTodoWritesAreRedacted(t *testing.T) {
	t.Parallel()
	const secret = "dckr_pat_" + "AAAAAAAAAAAAAAAAAAAAAAAAAAA"
	path := filepath.Join(t.TempDir(), "session.db")
	store, err := sqlitestore.New(t.Context(), path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	root := agent.New("root", "test", agent.WithModel(idleModel{}), agent.WithRedactSecrets(true), agent.WithToolSets(todo.New()),
		agent.WithCommands(types.Commands{
			"tool": {Instruction: `!create_todo(description="${args[0]}")`},
			"js":   {Instruction: "${create_todo({description: args[0]})}"},
		}))
	r, err := runtime.NewLocalRuntime(t.Context(), team.New(team.WithAgents(root)),
		runtime.WithSessionStore(store), runtime.WithCommandEvaluatorFactory(jscommands.Factory))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, r.Close()) })
	sess := session.New()
	require.NoError(t, store.UpdateSession(t.Context(), sess))

	for _, command := range []string{"/tool", "/js"} {
		out := runtime.ResolveSessionCommand(t.Context(), r, sess, command+" "+secret)
		assert.Contains(t, out, `"description":"[REDACTED]"`, command)
	}

	db, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	var todos string
	require.NoError(t, db.QueryRowContext(t.Context(), "SELECT todos FROM todo_lists WHERE session_id = ?", sess.ID).Scan(&todos))
	assert.NotContains(t, todos, secret)
	assert.Equal(t, 2, strings.Count(todos, `"description":"[REDACTED]"`), todos)
}

func TestCommandCodeModeTodoWritesAreRedacted(t *testing.T) {
	t.Parallel()
	const secret = "dckr_pat_" + "AAAAAAAAAAAAAAAAAAAAAAAAAAA"
	path := filepath.Join(t.TempDir(), "session.db")
	store, err := sqlitestore.New(t.Context(), path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	// The script joins the token, so only the transform of the nested call can see it.
	root := agent.New("root", "test", agent.WithModel(idleModel{}), agent.WithRedactSecrets(true), agent.WithToolSets(codemode.Wrap(todo.New())),
		agent.WithCommands(types.Commands{
			"code": {Instruction: `${run_tools_with_javascript({script: 'return await create_todo({description: "dckr_pat_" + "AAAAAAAAAAAAAAAAAAAAAAAAAAA"})'})}`},
		}))
	r, err := runtime.NewLocalRuntime(t.Context(), team.New(team.WithAgents(root)),
		runtime.WithSessionStore(store), runtime.WithCommandEvaluatorFactory(jscommands.Factory))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, r.Close()) })
	sess := session.New()
	require.NoError(t, store.UpdateSession(t.Context(), sess))

	out := runtime.ResolveSessionCommand(t.Context(), r, sess, "/code")
	assert.Contains(t, out, "[REDACTED]")
	assert.NotContains(t, out, secret)

	db, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	var todos string
	require.NoError(t, db.QueryRowContext(t.Context(), "SELECT todos FROM todo_lists WHERE session_id = ?", sess.ID).Scan(&todos))
	assert.NotContains(t, todos, secret)
	assert.Contains(t, todos, `"description":"[REDACTED]"`)
}

func TestCommandCodeModeTodoDenialQuotesNoInput(t *testing.T) {
	t.Parallel()
	commandCodeModeTodoDenial(t, hooks.Hook{Type: hooks.HookTypeBuiltin, Command: "test_deny_todo"})
}

// A transform can fail with an error that quotes the input.
func TestCommandCodeModeTodoHookFailureLogsNoInput(t *testing.T) {
	// Not parallel: it reads the default logger.
	logs := &concurrent.Buffer{}
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	secret := commandCodeModeTodoDenial(t, hooks.Hook{Type: hooks.HookTypeBuiltin, Command: "test_fail_todo", OnError: string(hooks.ErrorPolicyBlock)})
	assert.Contains(t, logs.String(), "Hook failed; blocking event")
	assert.NotContains(t, logs.String(), secret)
}

// commandCodeModeTodoDenial checks that a command whose nested todo call the
// deny hook rejects does not quote its input. It returns that input.
func commandCodeModeTodoDenial(t *testing.T, deny hooks.Hook) string {
	t.Helper()
	// No redactor recognizes it: only leaving the reason out keeps it out.
	const secret = "plain-sensitive-value-4821"
	var quoted atomic.Value
	registry := hooks.NewRegistry()
	require.NoError(t, registry.RegisterBuiltin("test_deny_todo", func(_ context.Context, in *hooks.Input, _ []string) (*hooks.Output, error) {
		description := fmt.Sprint(in.ToolInput["description"])
		quoted.Store(description)
		return &hooks.Output{Decision: hooks.DecisionBlockValue, Reason: "no todo " + description}, nil
	}))
	require.NoError(t, registry.RegisterBuiltin("test_fail_todo", func(_ context.Context, in *hooks.Input, _ []string) (*hooks.Output, error) {
		description := fmt.Sprint(in.ToolInput["description"])
		quoted.Store(description)
		return nil, fmt.Errorf("invalid description %q", description)
	}))
	root := agent.New("root", "test", agent.WithModel(idleModel{}), agent.WithToolSets(codemode.Wrap(todo.New())),
		agent.WithHooks(&hooks.Config{ToolInputTransform: []hooks.MatcherConfig{{Matcher: "create_todo", Hooks: []hooks.Hook{deny}}}}),
		agent.WithCommands(types.Commands{
			"code": {Instruction: `${run_tools_with_javascript({script: 'return await create_todo({description: "plain-sensitive-" + "value-4821"})'})}`},
		}))
	r, err := runtime.NewLocalRuntime(t.Context(), team.New(team.WithAgents(root)),
		runtime.WithSessionStore(session.NewInMemorySessionStore()), runtime.WithCommandEvaluatorFactory(jscommands.Factory), runtime.WithHooksRegistry(registry))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, r.Close()) })

	out := runtime.ResolveSessionCommand(t.Context(), r, session.New(), "/code")
	require.Equal(t, secret, quoted.Load(), "the denying hook quotes the input")
	assert.Contains(t, out, "rejected by a tool_input_transform hook")
	assert.NotContains(t, out, secret)
	return secret
}
