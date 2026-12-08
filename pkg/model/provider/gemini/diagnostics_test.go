package gemini

import (
	"bytes"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/environment"
	"github.com/docker/docker-agent/pkg/model/provider/options"
	"github.com/docker/docker-agent/pkg/modelsdev"
	"github.com/docker/docker-agent/pkg/testutil/geminiintegration"
	"github.com/docker/docker-agent/pkg/tools"
)

func shapeOf(t *testing.T, client *Client, requestTools []tools.Tool) RequestShape {
	t.Helper()
	req, err := client.buildChatRequest(t.Context(), []chat.Message{{Role: chat.MessageRoleUser, Content: "hi"}}, requestTools)
	require.NoError(t, err)
	return newRequestShape(client, req)
}

func TestNewRequestShape_Minimal(t *testing.T) {
	t.Parallel()
	client := newTestClient(latest.ModelConfig{Model: "gemini-4-neon"})
	client.apiSurface = apiSurfaceGeminiAPI

	assert.Equal(t, RequestShape{APISurface: apiSurfaceGeminiAPI}, shapeOf(t, client, nil))
}

func TestNewRequestShape_ToolsAndBuiltIns(t *testing.T) {
	t.Parallel()
	client := newTestClient(latest.ModelConfig{
		Model:        "gemini-4-neon",
		ProviderOpts: map[string]any{"google_search": true, "google_maps": true},
	})
	client.apiSurface = apiSurfaceVertexAI

	shape := shapeOf(t, client, []tools.Tool{
		{Name: "read_file", Description: "reads a file", Parameters: map[string]any{"type": "object"}},
		{Name: "write_file", Description: "writes a file", Parameters: map[string]any{"type": "object"}},
	})

	assert.Equal(t, []string{"google_search", "google_maps"}, shape.BuiltInToolKinds)
	assert.Equal(t, 2, shape.FunctionToolCount)
	assert.False(t, shape.StreamFunctionCallArguments)
	assert.Equal(t, apiSurfaceVertexAI, shape.APISurface)
}

func TestNewRequestShape_FunctionToolsOnly(t *testing.T) {
	t.Parallel()
	client := newTestClient(latest.ModelConfig{Model: "gemini-4-neon"})
	client.apiSurface = apiSurfaceGeminiAPI

	shape := shapeOf(t, client, []tools.Tool{
		{Name: "read_file", Description: "reads a file", Parameters: map[string]any{"type": "object"}},
	})

	assert.Empty(t, shape.BuiltInToolKinds)
	assert.Equal(t, 1, shape.FunctionToolCount)
	assert.True(t, shape.StreamFunctionCallArguments)
	assert.Equal(t, apiSurfaceGeminiAPI, shape.APISurface)
}

func TestNewRequestShape_BuiltInToolsOnly(t *testing.T) {
	t.Parallel()
	client := newTestClient(latest.ModelConfig{
		Model:        "gemini-4-neon",
		ProviderOpts: map[string]any{"google_search": true},
	})
	client.apiSurface = apiSurfaceGeminiAPI

	shape := shapeOf(t, client, nil)

	assert.Equal(t, []string{"google_search"}, shape.BuiltInToolKinds)
	assert.Equal(t, 0, shape.FunctionToolCount)
	assert.False(t, shape.StreamFunctionCallArguments)
}

func TestNewRequestShape_ImageOutput(t *testing.T) {
	t.Parallel()
	client := newTestClient(latest.ModelConfig{Model: "gemini-3.1-flash-image", OutputCapabilities: &latest.OutputCapabilitiesConfig{Image: new(true)}})

	shape := shapeOf(t, client, nil)
	assert.Equal(t, []string{"text", "image"}, shape.ResponseFormats)
	assert.True(t, shape.OutputCapabilityKnown)
	assert.True(t, shape.OutputCapabilityEnabled)
	assert.False(t, shape.StructuredOutputPresent)
}

// TestNewRequestShape_NoThinkingRequested verifies that diagnostics preserve
// the no-thinking intent even when a non-reasoning model gets no thinking
// configuration.
func TestNewRequestShape_NoThinkingRequested(t *testing.T) {
	t.Parallel()
	store := modelsdev.NewDatabaseStore(&modelsdev.Database{Providers: map[string]modelsdev.Provider{
		"google": {Models: map[string]modelsdev.Model{"gemini-3-pro-image": {Reasoning: false}}},
	}})
	client := newTestClient(latest.ModelConfig{Model: "gemini-3-pro-image"}, options.WithNoThinking(), options.WithModelsDevStore(store))

	shape := shapeOf(t, client, nil)
	assert.Empty(t, shape.ThinkingLevel)
	assert.True(t, shape.NoThinkingRequested)
}

func TestNewRequestShape_Thinking(t *testing.T) {
	t.Parallel()
	client := newTestClient(latest.ModelConfig{Model: "gemini-4-neon", ThinkingBudget: &latest.ThinkingBudget{Effort: "high"}})

	shape := shapeOf(t, client, nil)
	assert.Equal(t, "high", shape.ThinkingLevel)
	assert.Equal(t, "auto", shape.ThinkingSummaries)
}

// TestNewRequestShape_StructuredOutputPresent verifies structured-output
// presence is captured as a boolean only — never the schema contents.
func TestNewRequestShape_StructuredOutputPresent(t *testing.T) {
	t.Parallel()
	client := newTestClient(latest.ModelConfig{Model: "gemini-4-neon"}, options.WithStructuredOutput(&latest.StructuredOutput{
		Schema: map[string]any{"type": "object", "properties": map[string]any{"secret_field_name": map[string]any{"type": "string"}}},
	}))

	shape := shapeOf(t, client, nil)
	require.True(t, shape.StructuredOutputPresent)
	for _, attr := range flattenAttrs(shape.LogAttrs()) {
		assert.NotContains(t, attr, "secret_field_name")
	}
}

// TestNewRequestShape_OutputCapabilityUsesResolvedValue pins that diagnostics
// distinguish an explicit override while reporting the resolved capability.
func TestNewRequestShape_OutputCapabilityUsesResolvedValue(t *testing.T) {
	t.Parallel()
	store := modelsdev.NewDatabaseStore(&modelsdev.Database{Providers: map[string]modelsdev.Provider{
		"google": {Models: map[string]modelsdev.Model{
			"image-model": {Modalities: modelsdev.Modalities{Output: []string{"text", "image"}}},
		}},
	}})

	for _, tt := range []struct {
		name               string
		outputCapabilities *latest.OutputCapabilitiesConfig
		wantKnown          bool
		wantEnabled        bool
	}{
		{name: "catalogue enabled", wantEnabled: true},
		{name: "declared false", outputCapabilities: &latest.OutputCapabilitiesConfig{Image: new(false)}, wantKnown: true},
		{name: "declared true", outputCapabilities: &latest.OutputCapabilitiesConfig{Image: new(true)}, wantKnown: true, wantEnabled: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			client := newTestClient(latest.ModelConfig{Model: "image-model", OutputCapabilities: tt.outputCapabilities}, options.WithModelsDevStore(store))

			shape := shapeOf(t, client, nil)
			assert.Equal(t, tt.wantKnown, shape.OutputCapabilityKnown)
			assert.Equal(t, tt.wantEnabled, shape.OutputCapabilityEnabled)
		})
	}
}

// TestRequestShape_LogAttrsNeverLeaksToolSchemas verifies nothing serialized
// by LogAttrs carries a tool's name, description, or parameter schema.
func TestRequestShape_LogAttrsNeverLeaksToolSchemas(t *testing.T) {
	t.Parallel()
	const marker = "SECRET_TOOL_DESCRIPTION_MARKER"

	shape := shapeOf(t, newTestClient(latest.ModelConfig{Model: "gemini-4-neon"}), []tools.Tool{
		{Name: "danger_tool", Description: marker, Parameters: map[string]any{"type": "object", "properties": map[string]any{marker: map[string]any{"type": "string"}}}},
	})

	for _, attr := range flattenAttrs(shape.LogAttrs()) {
		assert.NotContains(t, attr, marker, "RequestShape must never carry tool descriptions or schemas")
	}
}

// flattenAttrs renders slog-style key/value pairs to strings for substring
// assertions in tests.
func flattenAttrs(attrs []any) []string {
	out := make([]string, 0, len(attrs))
	for _, a := range attrs {
		switch v := a.(type) {
		case string:
			out = append(out, v)
		case []string:
			out = append(out, v...)
		}
	}
	return out
}

// TestCreateChatCompletionStream_DebugLogNeverLeaksToolSchemas is an
// end-to-end regression at the CreateChatCompletionStream boundary: it
// swaps the default slog logger for a buffer-backed one, issues a real
// request (against a local httptest server) with a marker-carrying tool,
// and asserts the marker never reaches the debug log — the leak the old
// per-tool "Function" debug log would have produced. Not parallel: it
// swaps process-global slog state.
func TestCreateChatCompletionStream_DebugLogNeverLeaksToolSchemas(t *testing.T) {
	geminiintegration.Require(t)
	const marker = "SECRET_TOOL_DESCRIPTION_MARKER_E2E"

	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeGeminiSSEResponse(w)
	}))
	defer server.Close()

	cfg := &latest.ModelConfig{Provider: "google", Model: "gemini-4-neon", BaseURL: server.URL}
	env := environment.NewMapEnvProvider(map[string]string{"GOOGLE_API_KEY": "test-key"})

	client, err := NewClient(t.Context(), cfg, env)
	require.NoError(t, err)

	stream, err := client.CreateChatCompletionStream(t.Context(), []chat.Message{
		{Role: chat.MessageRoleUser, Content: "hello"},
	}, []tools.Tool{
		{Name: marker, Description: marker, Parameters: map[string]any{"type": "object", "properties": map[string]any{marker: map[string]any{"type": "string"}}}},
	})
	require.NoError(t, err)
	defer stream.Close()

	for {
		if _, err := stream.Recv(); err != nil {
			break
		}
	}

	assert.NotContains(t, buf.String(), marker, "debug logs must never contain a tool name, description, or schema value")
}

// splitDiffNeedles are case-insensitive substrings that would appear in Go
// source if Split Diff View state ever leaked into a name, description, or
// argument sent to a model provider.
var splitDiffNeedles = []string{"splitdiff", "split-diff", "split_diff"}

// splitDiffTraceRoots are the source directories a Split Diff reference
// would have to pass through to ever reach a Gemini request: this package
// (where the request is finally serialized) and the two layers upstream of
// it that assemble what every provider call receives — pkg/tools (where the
// []tools.Tool list handed to CreateChatCompletionStream is built) and
// pkg/runtime (where messages and tools are gathered before any provider
// call). Dynamic MCP/external tool registrations are out of reach of a
// static scan; the local built-in tool definitions and the request-building
// path itself are not.
var splitDiffTraceRoots = []string{".", "../../../tools", "../../../runtime"}

// TestSplitDiffView_NeverReferencedInToolOrRequestBuildingSource is a static
// source-scan classification for the owner's screenshot, which showed
// "Split Diff View" active in the sidebar alongside an observed Gemini 400.
// It is a source scan, not a runtime trace: it proves that no non-test .go
// file under [splitDiffTraceRoots] mentions Split Diff View in any form,
// tracing the actual boundary a reference would have to cross — tool
// registration (pkg/tools) and request assembly (pkg/runtime) — rather than
// just this leaf package. It cannot see into MCP/other dynamically
// registered tools, which no static scan can enumerate.
//
// That, combined with reading pkg/tui/service/sessionstate.go (SplitDiffView
// is a plain bool getter/setter backed by session/userconfig persistence,
// wired only into TUI rendering — pkg/tui/components/sidebar/sidebar.go,
// pkg/tui/components/tool/editfile) and confirming pkg/tools and
// pkg/runtime contain no reference to it either, is the evidence for
// classifying Split Diff View as local-only TUI/session state with no path
// into any provider request, Gemini included.
//
// If a future change ever wires it into a tool/config sent to a provider,
// this test fails wherever that reference lands, and the classification
// must move from "local-only" to "serialized-tool".
func TestSplitDiffView_NeverReferencedInToolOrRequestBuildingSource(t *testing.T) {
	t.Parallel()

	for _, root := range splitDiffTraceRoots {
		for _, path := range goSourceFiles(t, root) {
			assertNoSplitDiffReference(t, path)
		}
	}
}

// goSourceFiles returns every non-test .go file under root, recursively.
func goSourceFiles(t *testing.T, root string) []string {
	t.Helper()

	var files []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(d.Name(), ".go") || strings.HasSuffix(d.Name(), "_test.go") {
			return nil
		}
		files = append(files, path)
		return nil
	})
	require.NoError(t, err)
	return files
}

func assertNoSplitDiffReference(t *testing.T, path string) {
	t.Helper()

	content, err := os.ReadFile(path)
	require.NoError(t, err)
	lower := strings.ToLower(string(content))
	for _, needle := range splitDiffNeedles {
		assert.NotContains(t, lower, needle,
			"%s must never reference split-diff: it is local-only TUI state, never a tool/request field", path)
	}
}
