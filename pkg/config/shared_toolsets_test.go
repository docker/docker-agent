package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSharedToolsets_Resolve(t *testing.T) {
	t.Parallel()

	cfg, err := Load(t.Context(), NewFileSource("testdata/shared_toolsets.yaml"))
	require.NoError(t, err)

	dev, ok := cfg.Agents.Lookup("dev")
	require.True(t, ok)
	// Inline toolset comes first, followed by the referenced toolsets in order.
	require.Len(t, dev.Toolsets, 3)
	assert.Equal(t, "think", dev.Toolsets[0].Type)
	assert.Equal(t, "filesystem", dev.Toolsets[1].Type)
	assert.Equal(t, "fetch", dev.Toolsets[2].Type)
	assert.Equal(t, []string{"docker.com"}, dev.Toolsets[2].AllowedDomains)

	// The same definitions are reusable across agents.
	ops, ok := cfg.Agents.Lookup("ops")
	require.True(t, ok)
	require.Len(t, ops.Toolsets, 1)
	assert.Equal(t, "filesystem", ops.Toolsets[0].Type)
}

func TestSharedToolsets_MissingDefinition(t *testing.T) {
	t.Parallel()

	_, err := Load(t.Context(), NewFileSource("testdata/shared_toolsets_missing.yaml"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "non-existent toolset 'nonexistent'")
}

func TestSharedToolsets_InvalidDefinitionValidated(t *testing.T) {
	t.Parallel()

	// Top-level toolset definitions are validated even when no agent references them.
	_, err := Load(t.Context(), NewFileSource("testdata/shared_toolsets_invalid.yaml"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "allow_list can only be used with type 'filesystem'")
}

func TestSharedToolsets_ResolvesMCPAndRAGRefs(t *testing.T) {
	t.Parallel()

	cfg, err := Load(t.Context(), NewBytesSource("shared_refs.yaml", []byte(`mcps:
  github:
    remote:
      url: https://mcp.example.com/sse
      transport_type: sse
  search:
    ref: docker:duckduckgo
rag:
  kb:
    docs: [./docs]
    strategies:
      - type: bm25
        database: ./bm25.db
toolsets:
  code:
    type: mcp
    ref: github
    tools: [list_issues]
  web:
    type: mcp
    ref: search
  catalog:
    type: mcp
    ref: docker:context7
  docs:
    type: rag
    ref: kb
agents:
  root:
    model: openai/gpt-4o
    instruction: test
    use_toolsets: [code]
`)))
	require.NoError(t, err)

	code := cfg.Toolsets["code"]
	assert.Empty(t, code.Ref)
	assert.Equal(t, "https://mcp.example.com/sse", code.Remote.URL)
	assert.Equal(t, "sse", code.Remote.TransportType)
	assert.Equal(t, []string{"list_issues"}, code.Tools)
	assert.Equal(t, "docker:duckduckgo", cfg.Toolsets["web"].Ref)
	assert.Equal(t, "docker:context7", cfg.Toolsets["catalog"].Ref)

	docs := cfg.Toolsets["docs"]
	assert.Empty(t, docs.Ref)
	assert.Equal(t, "kb", docs.Name)
	require.NotNil(t, docs.RAGConfig)

	root, ok := cfg.Agents.Lookup("root")
	require.True(t, ok)
	require.Len(t, root.Toolsets, 1)
	assert.Equal(t, code, root.Toolsets[0])
}

func TestSharedToolsets_UnknownDefinitionRef(t *testing.T) {
	t.Parallel()

	for toolsetType, wantErr := range map[string]string{
		"mcp": "toolset 'shared' references non-existent MCP definition 'nope'",
		"rag": "toolset 'shared' references non-existent RAG definition 'nope'",
	} {
		t.Run(toolsetType, func(t *testing.T) {
			t.Parallel()

			_, err := Load(t.Context(), NewBytesSource("shared_refs.yaml", []byte(`toolsets:
  shared:
    type: `+toolsetType+`
    ref: nope
agents:
  root:
    model: openai/gpt-4o
    instruction: test
`)))
			require.ErrorContains(t, err, wantErr)
		})
	}
}
