package mcp

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/goccy/go-yaml"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/config"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/environment"
	"github.com/docker/docker-agent/pkg/gateway"
)

func TestResolveHostPathConfig(t *testing.T) {
	cwd := t.TempDir()
	home, err := os.UserHomeDir()
	require.NoError(t, err)
	t.Setenv("DA_TEST_PROJECT", filepath.Join(cwd, "project"))

	original := map[string]any{
		"paths":     []any{"./docs", "${env.DA_TEST_PROJECT}/src", "~/notes", cwd, "named-volume", 42},
		"output":    "../out",
		"untouched": "./not-a-mount",
		"volume":    map[string]any{"host_share": "share/dir"},
	}

	got, err := resolveHostPathConfig(original, []string{"paths", "output", "volume.host_share", "missing", "untouched.deeper"}, cwd)
	require.NoError(t, err)

	assert.Equal(t, map[string]any{
		"paths": []any{
			filepath.Join(cwd, "docs"),
			filepath.Join(cwd, "project", "src"),
			filepath.Join(home, "notes"),
			cwd,
			"named-volume",
			42,
		},
		"output":    filepath.Join(filepath.Dir(cwd), "out"),
		"untouched": "./not-a-mount",
		"volume":    map[string]any{"host_share": filepath.Join(cwd, "share", "dir")},
	}, got)

	assert.Equal(t, "./docs", original["paths"].([]any)[0], "shared config must not be mutated")
	assert.Equal(t, "share/dir", original["volume"].(map[string]any)["host_share"])
}

func TestResolveHostPathConfig_KeepsLiteralDollar(t *testing.T) {
	cwd := t.TempDir()
	t.Setenv("draft", "")
	t.Setenv("DA_TEST_REPORTS", filepath.Join(cwd, "reports"))

	got, err := resolveHostPathConfig(map[string]any{"paths": []any{
		filepath.Join(cwd, "reports", "$draft"),
		filepath.Join(cwd, "reports", "${draft}"),
		"${env.DA_TEST_REPORTS}/$draft",
		"./$draft",
	}}, []string{"paths"}, cwd)
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"paths": []any{
		filepath.Join(cwd, "reports", "$draft"),
		filepath.Join(cwd, "reports", "${draft}"),
		filepath.Join(cwd, "reports", "$draft"),
		filepath.Join(cwd, "$draft"),
	}}, got)
}

func TestIsNamedVolume(t *testing.T) {
	t.Parallel()

	for _, name := range []string{"data", "mcp-sqlite", "claude_memory.v2", "9vol"} {
		assert.Truef(t, isNamedVolume(name), "%q", name)
	}
	for _, p := range []string{"", ".", "..", "./data", "-data", "_data", "a/b", `a\b`, "~", "${env.X}", "C:/x", "dätä"} {
		assert.Falsef(t, isNamedVolume(p), "%q", p)
	}
}

func TestResolveHostPathConfig_NonMapConfigIsReturnedAsIs(t *testing.T) {
	t.Parallel()

	for _, cfg := range []any{nil, "scalar", []any{"./a"}} {
		got, err := resolveHostPathConfig(cfg, []string{"paths"}, t.TempDir())
		require.NoError(t, err)
		assert.Equal(t, cfg, got)
	}
}

func TestResolveHostPathConfig_UnsetVariableIsAnError(t *testing.T) {
	t.Parallel()

	_, err := resolveHostPathConfig(map[string]any{"paths": []any{"./ok", "${env.DA_TEST_SURELY_UNSET_VAR}"}}, []string{"paths"}, t.TempDir())
	require.ErrorContains(t, err, "config.paths: [1]: path")
	require.ErrorContains(t, err, "expands to an empty string")
}

func TestGatewayBindEnv(t *testing.T) {
	t.Parallel()

	cwd := t.TempDir()
	readOnly, writable := true, false
	sep := string(os.PathListSeparator)
	inherited := map[string]string{
		gatewayBindAllowedPathsEnv: "/inherited" + sep + sep + filepath.Join(cwd, "docs"),
	}

	env, err := gatewayBindEnv([]latest.MCPAllowedPath{
		{Path: "."},
		{Path: "./docs", ReadOnly: &readOnly},
		{Path: "./out", ReadOnly: &writable},
		{Path: "out", ReadOnly: &writable},
	}, cwd, func(name string) string { return inherited[name] })
	require.NoError(t, err)

	assert.Equal(t, []string{
		gatewayBindAllowedPathsEnv + "=" + strings.Join([]string{"/inherited", "", filepath.Join(cwd, "docs"), cwd}, sep),
		gatewayBindWritablePathsEnv + "=" + filepath.Join(cwd, "out"),
	}, env)
}

func TestGatewayBindEnv_RejectsPathsThatAreNotOneGrant(t *testing.T) {
	cwd := t.TempDir()
	sep := string(os.PathListSeparator)
	t.Setenv("DA_TEST_PATH_LIST", filepath.Join(cwd, "a")+sep+filepath.Join(cwd, "b"))

	paths := []string{"./a" + sep + "b", "./a" + sep, "${env.DA_TEST_PATH_LIST}"}
	if runtime.GOOS != "windows" {
		// Windows drops trailing spaces when it resolves the path.
		paths = append(paths, "./trailing-space ")
	}
	for _, p := range paths {
		for _, readOnly := range []bool{true, false} {
			env, err := gatewayBindEnv([]latest.MCPAllowedPath{{Path: "."}, {Path: p, ReadOnly: &readOnly}}, cwd, func(string) string { return "" })
			require.ErrorContainsf(t, err, "allowed_paths[1]", "%q", p)
			require.ErrorContainsf(t, err, "cannot be passed to the MCP Gateway as one path", "%q", p)
			assert.Empty(t, env)
		}
	}
}

func TestGatewayBindEnv_PreservesInheritedValue(t *testing.T) {
	t.Parallel()

	cwd := t.TempDir()
	sep := string(os.PathListSeparator)
	inherited := `/inherited/"quoted"` + sep + " /spaced " + sep + sep + "/last"
	if runtime.GOOS == "windows" {
		inherited = `"C:\data;archive"` + sep + `C:\last`
	}

	env, err := gatewayBindEnv([]latest.MCPAllowedPath{{Path: "."}, {Path: "./out", ReadOnly: new(false)}}, cwd, func(string) string { return inherited })
	require.NoError(t, err)
	assert.Equal(t, []string{
		gatewayBindAllowedPathsEnv + "=" + inherited + sep + cwd,
		gatewayBindWritablePathsEnv + "=" + inherited + sep + filepath.Join(cwd, "out"),
	}, env)
}

func TestGatewayBindEnv_KeepsLiteralDollar(t *testing.T) {
	t.Setenv("draft", "")
	cwd := t.TempDir()

	env, err := gatewayBindEnv([]latest.MCPAllowedPath{{Path: filepath.Join(cwd, "$draft")}}, cwd, func(string) string { return "" })
	require.NoError(t, err)
	assert.Equal(t, []string{gatewayBindAllowedPathsEnv + "=" + filepath.Join(cwd, "$draft")}, env)
}

func TestGatewayBindEnv_Empty(t *testing.T) {
	t.Parallel()

	env, err := gatewayBindEnv(nil, t.TempDir(), func(string) string { return "/inherited" })
	require.NoError(t, err)
	assert.Empty(t, env, "the gateway must inherit the environment untouched")
}

func TestGatewayBindEnv_UnsetVariableIsAnError(t *testing.T) {
	t.Parallel()

	_, err := gatewayBindEnv([]latest.MCPAllowedPath{{Path: "${env.DA_TEST_SURELY_UNSET_VAR}"}}, t.TempDir(), os.Getenv)
	require.ErrorContains(t, err, "allowed_paths[0]")
	require.ErrorContains(t, err, "expands to an empty string")
}

func TestCreateToolSet_DockerRefFilesystemAccess(t *testing.T) {
	agentDir := t.TempDir()
	t.Setenv(gatewayBindAllowedPathsEnv, "")
	t.Setenv(gatewayBindWritablePathsEnv, "")

	ctx := gateway.WithLoader(t.Context(), gateway.NewStaticLoader(gateway.Catalog{
		"markitdown": {Type: "server", Volumes: []string{"{{markitdown.paths|volume|into}}"}},
		"remote-fs":  {Type: "remote", Remote: gateway.Remote{URL: "https://example.com/mcp"}},
	}))
	runConfig := &config.RuntimeConfig{
		Config:              config.Config{WorkingDir: agentDir},
		EnvProviderOverride: environment.NewMapEnvProvider(nil),
	}
	writable := false

	ts, err := CreateToolSet(ctx, latest.Toolset{
		Type:         "mcp",
		Ref:          "docker:markitdown",
		Config:       map[string]any{"paths": []any{"./docs"}},
		AllowedPaths: []latest.MCPAllowedPath{{Path: "."}, {Path: "./docs/out", ReadOnly: &writable}},
	}, runConfig)
	require.NoError(t, err)

	gw := ts.(*GatewayToolset)
	var serverConfig map[string]map[string][]string
	require.NoError(t, yaml.Unmarshal(gw.config, &serverConfig))
	assert.Equal(t, []string{filepath.Join(agentDir, "docs")}, serverConfig["markitdown"]["paths"])

	env := gw.mcpClient.(*stdioMCPClient).env
	assert.Contains(t, env, gatewayBindAllowedPathsEnv+"="+agentDir)
	assert.Contains(t, env, gatewayBindWritablePathsEnv+"="+filepath.Join(agentDir, "docs", "out"))
	assert.Contains(t, env, "PATH="+os.Getenv("PATH"), "the gateway must keep the parent environment")

	_, err = CreateToolSet(ctx, latest.Toolset{
		Type:         "mcp",
		Ref:          "docker:remote-fs",
		AllowedPaths: []latest.MCPAllowedPath{{Path: "."}},
	}, runConfig)
	require.ErrorContains(t, err, "allowed_paths is not supported")
}

func TestCreateToolSet_DockerRefWithoutAllowedPathsInheritsEnvironment(t *testing.T) {
	t.Parallel()

	ctx := gateway.WithLoader(t.Context(), gateway.NewStaticLoader(gateway.Catalog{
		"duckduckgo": {Type: "server"},
	}))
	ts, err := CreateToolSet(ctx, latest.Toolset{Type: "mcp", Ref: "docker:duckduckgo"}, &config.RuntimeConfig{
		EnvProviderOverride: environment.NewMapEnvProvider(nil),
	})
	require.NoError(t, err)
	assert.Nil(t, ts.(*GatewayToolset).mcpClient.(*stdioMCPClient).env)
}
