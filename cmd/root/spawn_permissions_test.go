package root

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/app"
	"github.com/docker/docker-agent/pkg/config"
	"github.com/docker/docker-agent/pkg/permissions"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tools"
)

func TestSessionSpawnerUsesSpawnWorkspaceIgnoreAndGlobalPermissions(t *testing.T) {
	f, _ := newCLIRuntimeConfig(t)
	initial, spawned := f.runConfig.WorkingDir, t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(initial, ".agentsignore"), []byte("initial-secret\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(spawned, ".agentsignore"), []byte("spawned-secret\n"), 0o600))
	f.globalPermissions = permissions.NewCheckerFromRules([]string{"read_file"}, nil, []string{"shell"})
	store := session.NewInMemorySessionStore()
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	source := config.NewBytesSource("agent.yaml", []byte(fmt.Sprintf(cliRuntimeConfigYAML, f.runConfig.ModelsGateway)))
	a, sess, cleanup, err := f.createSessionSpawner(source, store)(t.Context(), spawned)
	require.NoError(t, err)
	t.Cleanup(cleanup)
	assert.Equal(t, spawned, sess.WorkingDir)
	info := a.PermissionsInfo()
	require.NotNil(t, info)
	checker := permissions.NewCheckerFromRules(info.Allow, info.Ask, info.Deny)
	assert.Equal(t, permissions.Deny, checker.CheckWithArgs("read_file", map[string]any{"path": "spawned-secret"}))
	assert.Equal(t, permissions.Allow, checker.CheckWithArgs("read_file", map[string]any{"path": "initial-secret"}))
	assert.Equal(t, permissions.Deny, checker.Check("shell"))
}

func TestInitialAndSpawnedRuntimeUseWorkspaceIgnoreAndPreserveNegation(t *testing.T) {
	f, _ := newCLIRuntimeConfig(t)
	initial, spawned := f.runConfig.WorkingDir, t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(initial, ".agentsignore"), []byte("initial-secret\n*.key\n!public.key\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(initial, "private.key"), []byte("secret"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(initial, "public.key"), []byte("shareable-initial"), 0o600))

	require.NoError(t, os.WriteFile(filepath.Join(spawned, ".agentsignore"), []byte("spawned-secret\n*.key\n!public.key\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(spawned, "private.key"), []byte("secret"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(spawned, "public.key"), []byte("shareable-spawned"), 0o600))

	store := session.NewInMemorySessionStore()
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	yaml := fmt.Sprintf(cliRuntimeConfigYAML, f.runConfig.ModelsGateway)
	loaded := loadCLIRuntimeConfig(t, f, yaml)
	rt, sess, err := f.createLocalRuntimeAndSession(t.Context(), loaded, runtime.CreateSessionRequest{WorkingDir: initial}, store)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, rt.Close()) })

	// Live team permissions must not merge the lossy .agentsignore display summary,
	// otherwise "*.key" denies "public.key" before "!public.key" can re-include it.
	assert.True(t, loaded.Team.Permissions().IsEmpty())

	// Editing .agentsignore on disk after startup must not drift /permissions
	// display away from the snapshot actually enforced by the running toolset.
	require.NoError(t, os.WriteFile(filepath.Join(initial, ".agentsignore"), []byte("initial-secret\n*.key\n!public.key\nadded-after-startup.env\n"), 0o600))

	initialApp := app.New(t.Context(), rt, sess)
	first := initialApp.PermissionsInfo()
	require.NotNil(t, first)
	firstChecker := permissions.NewCheckerFromRules(first.Allow, first.Ask, first.Deny)
	assert.Equal(t, permissions.Deny, firstChecker.CheckWithArgs("read_file", map[string]any{"path": "initial-secret"}))
	assert.NotEqual(t, permissions.Deny, firstChecker.CheckWithArgs("read_file", map[string]any{"path": "spawned-secret"}))
	assert.NotEqual(t, permissions.Deny, firstChecker.CheckWithArgs("read_file", map[string]any{"path": "added-after-startup.env"}))

	assertReadFileNegation(t, initialApp, filepath.Join(initial, "public.key"), filepath.Join(initial, "private.key"), "shareable-initial")

	spawnedApp, _, cleanup, err := f.createSessionSpawner(config.NewBytesSource("agent.yaml", []byte(yaml)), store)(t.Context(), spawned)
	require.NoError(t, err)
	t.Cleanup(cleanup)
	second := spawnedApp.PermissionsInfo()
	require.NotNil(t, second)
	secondChecker := permissions.NewCheckerFromRules(second.Allow, second.Ask, second.Deny)
	assert.Equal(t, permissions.Deny, secondChecker.CheckWithArgs("read_file", map[string]any{"path": "spawned-secret"}))
	assert.NotEqual(t, permissions.Deny, secondChecker.CheckWithArgs("read_file", map[string]any{"path": "initial-secret"}))

	assertReadFileNegation(t, spawnedApp, filepath.Join(spawned, "public.key"), filepath.Join(spawned, "private.key"), "shareable-spawned")
}

func assertReadFileNegation(t *testing.T, a *app.App, allowedPath, blockedPath, wantContent string) {
	t.Helper()
	agentTools, err := a.CurrentAgentTools(t.Context())
	require.NoError(t, err)
	idx := slices.IndexFunc(agentTools, func(tool tools.Tool) bool { return tool.Name == "read_file" })
	require.NotEqual(t, -1, idx)
	readTool := agentTools[idx]

	allowedRes, err := readTool.Handler(t.Context(), tools.ToolCall{
		Function: tools.FunctionCall{
			Name:      "read_file",
			Arguments: fmt.Sprintf(`{"path":%q}`, allowedPath),
		},
	}, nil)
	require.NoError(t, err)
	require.NotNil(t, allowedRes)
	assert.False(t, allowedRes.IsError, "negated path !public.key must remain readable: %s", allowedRes.Output)
	assert.Contains(t, allowedRes.Output, wantContent)

	blockedRes, err := readTool.Handler(t.Context(), tools.ToolCall{
		Function: tools.FunctionCall{
			Name:      "read_file",
			Arguments: fmt.Sprintf(`{"path":%q}`, blockedPath),
		},
	}, nil)
	require.NoError(t, err)
	require.NotNil(t, blockedRes)
	assert.True(t, blockedRes.IsError, "non-negated *.key path must stay blocked")
}
