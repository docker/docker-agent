package config

import (
	"encoding/json"
	"testing"

	"github.com/goccy/go-yaml"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/config/legacy"
)

func TestMCPDefinitions_BasicRef(t *testing.T) {
	t.Parallel()

	cfg, err := Load(t.Context(), NewFileSource("testdata/mcp_definitions.yaml"))
	require.NoError(t, err)

	root, ok := cfg.Agents.Lookup("root")
	require.True(t, ok)
	require.Len(t, root.Toolsets, 2)

	// context7 definition (docker ref) is resolved onto the toolset.
	ts0 := root.Toolsets[0]
	assert.Equal(t, "mcp", ts0.Type)
	assert.Equal(t, "docker:context7", ts0.Ref)

	// custom_mcp definition (command) is resolved onto the toolset.
	ts1 := root.Toolsets[1]
	assert.Equal(t, "mcp", ts1.Type)
	assert.Equal(t, "my-mcp-server", ts1.Command)
	assert.Equal(t, []string{"--port", "8080"}, ts1.Args)
	assert.Equal(t, map[string]string{"MY_VAR": "my_value"}, ts1.Env)
	assert.Empty(t, ts1.Ref)

	// The same definition is reusable across agents.
	other, ok := cfg.Agents.Lookup("other")
	require.True(t, ok)
	require.Len(t, other.Toolsets, 1)
	assert.Equal(t, "docker:context7", other.Toolsets[0].Ref)
}

func TestMCPDefinitions_OverrideFields(t *testing.T) {
	t.Parallel()

	cfg, err := Load(t.Context(), NewFileSource("testdata/mcp_definitions_override.yaml"))
	require.NoError(t, err)

	root, ok := cfg.Agents.Lookup("root")
	require.True(t, ok)
	require.Len(t, root.Toolsets, 1)

	ts := root.Toolsets[0]
	assert.Equal(t, "docker:github", ts.Ref)

	// Toolset-level tools override the definition.
	assert.Equal(t, []string{"create_issue"}, ts.Tools)

	// Unset fields fall back to the definition.
	assert.Equal(t, "Use this for GitHub operations", ts.Instruction)
	assert.Equal(t, "GitHub MCP", ts.Name)

	// Env is merged: definition + toolset, toolset wins on conflicts.
	assert.Equal(t, "token123", ts.Env["GITHUB_TOKEN"])
	assert.Equal(t, "extra", ts.Env["EXTRA_VAR"])
}

func TestMCPDefinitions_InvalidRef(t *testing.T) {
	t.Parallel()

	_, err := Load(t.Context(), NewFileSource("testdata/mcp_definitions_invalid_ref.yaml"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "non-existent MCP definition 'nonexistent'")
}

func TestMCPDefinitions_InvalidDefinition(t *testing.T) {
	t.Parallel()

	_, err := Load(t.Context(), NewFileSource("testdata/mcp_definitions_invalid_def.yaml"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "either command, remote or ref must be set")
}

func TestMCPDefinitions_Remote(t *testing.T) {
	t.Parallel()

	cfg, err := Load(t.Context(), NewFileSource("testdata/mcp_definitions_remote.yaml"))
	require.NoError(t, err)

	root, ok := cfg.Agents.Lookup("root")
	require.True(t, ok)
	require.Len(t, root.Toolsets, 1)

	ts := root.Toolsets[0]
	assert.Equal(t, "https://mcp.example.com/mcp", ts.Remote.URL)
	assert.Equal(t, "Bearer token123", ts.Remote.Headers["Authorization"])
	assert.True(t, ts.AllowPrivateIPsEnabled())
	assert.Empty(t, ts.Ref)

	override, ok := cfg.Agents.Lookup("override")
	require.True(t, ok)
	require.Len(t, override.Toolsets, 1)

	ts = override.Toolsets[0]
	require.NotNil(t, ts.AllowPrivateIPs)
	assert.False(t, ts.AllowPrivateIPsEnabled())
}

func TestMCPDefinitions_NoMCPsSection(t *testing.T) {
	t.Parallel()

	cfg, err := Load(t.Context(), NewFileSource("testdata/autoregister.yaml"))
	require.NoError(t, err)
	assert.Nil(t, cfg.MCPs)
}

func TestMCPDefinitions_RejectsNonsenseFields(t *testing.T) {
	t.Parallel()

	_, err := Load(t.Context(), NewFileSource("testdata/mcp_definitions_invalid_fields.yaml"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "shared can only be used with type 'todo'")
}

func TestMCPDefinitions_RejectsMultipleSources(t *testing.T) {
	t.Parallel()

	_, err := Load(t.Context(), NewFileSource("testdata/mcp_definitions_multiple_sources.yaml"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "either command, remote or ref must be set, but only one of those")
}

func TestMCPDefinitions_EnvMerge(t *testing.T) {
	t.Parallel()

	cfg, err := Load(t.Context(), NewFileSource("testdata/mcp_definitions_env_merge.yaml"))
	require.NoError(t, err)

	root, ok := cfg.Agents.Lookup("root")
	require.True(t, ok)
	require.Len(t, root.Toolsets, 1)

	ts := root.Toolsets[0]
	// Toolset value wins on key conflict
	assert.Equal(t, "from_toolset", ts.Env["KEY"])
	// Definition-only key is preserved
	assert.Equal(t, "from_definition", ts.Env["SHARED"])
	// Toolset-only key is preserved
	assert.Equal(t, "from_toolset", ts.Env["EXTRA"])
}

func TestMCPDefinitions_WorkingDir(t *testing.T) {
	t.Parallel()

	cfg, err := Load(t.Context(), NewFileSource("testdata/mcp_definitions_working_dir.yaml"), WithVersions(legacy.Register))
	require.NoError(t, err)

	// WorkingDir from the definition is inherited by the referencing toolset.
	root, ok := cfg.Agents.Lookup("root")
	require.True(t, ok)
	require.Len(t, root.Toolsets, 1)
	ts := root.Toolsets[0]
	assert.Equal(t, "my-mcp-server", ts.Command)
	assert.Equal(t, "./tools/mcp", ts.WorkingDir)

	// A toolset-level working_dir overrides the definition's value.
	override, ok := cfg.Agents.Lookup("override")
	require.True(t, ok)
	require.Len(t, override.Toolsets, 1)
	tsOverride := override.Toolsets[0]
	assert.Equal(t, "./override/path", tsOverride.WorkingDir)
}

func TestMCPDefinitions_AllowedPaths(t *testing.T) {
	t.Parallel()

	cfg, err := Load(t.Context(), NewFileSource("testdata/mcp_definitions_allowed_paths.yaml"))
	require.NoError(t, err)

	root, ok := cfg.Agents.Lookup("root")
	require.True(t, ok)
	require.Len(t, root.Toolsets, 1)
	assert.Equal(t, "docker:markitdown", root.Toolsets[0].Ref)
	assert.Equal(t, []latest.MCPAllowedPath{{Path: "./docs"}, {Path: "./shared", ReadOnly: new(false)}}, root.Toolsets[0].AllowedPaths, "an omitted list inherits the definition's grants")

	// A toolset-level list replaces the definition's list.
	override, ok := cfg.Agents.Lookup("override")
	require.True(t, ok)
	require.Len(t, override.Toolsets, 1)
	assert.Equal(t, []latest.MCPAllowedPath{{Path: "./out", ReadOnly: new(false)}}, override.Toolsets[0].AllowedPaths)

	optOut, ok := cfg.Agents.Lookup("opt_out")
	require.True(t, ok)
	require.Len(t, optOut.Toolsets, 1)
	assert.Empty(t, optOut.Toolsets[0].AllowedPaths, "an explicit empty list drops the definition's grants")
}

func TestMCPAllowedPaths_EmptyListSurvivesMarshaling(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name  string
		paths []latest.MCPAllowedPath
	}{
		{name: "omitted", paths: nil},
		{name: "empty", paths: []latest.MCPAllowedPath{}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			toolset := latest.Toolset{Type: "mcp", Ref: "markitdown", AllowedPaths: tt.paths}

			data, err := yaml.Marshal(toolset)
			require.NoError(t, err)
			var fromYAML latest.Toolset
			require.NoError(t, yaml.Unmarshal(data, &fromYAML))
			assert.Equal(t, tt.paths, fromYAML.AllowedPaths)

			data, err = json.Marshal(toolset)
			require.NoError(t, err)
			var fromJSON latest.Toolset
			require.NoError(t, json.Unmarshal(data, &fromJSON))
			assert.Equal(t, tt.paths, fromJSON.AllowedPaths)
		})
	}
}

func TestMCPDefinitions_AllowedPathsRequireDockerRef(t *testing.T) {
	t.Parallel()

	_, err := Load(t.Context(), NewFileSource("testdata/mcp_definitions_allowed_paths_local.yaml"))
	require.ErrorContains(t, err, "allowed_paths is only valid for Docker MCP toolsets, but MCP definition 'local' has no docker ref")
}
