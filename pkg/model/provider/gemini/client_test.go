package gemini

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"log/slog"
	"math"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/genai/interactions/models/interactions"
	"google.golang.org/genai/interactions/models/operations"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/model/provider/base"
	"github.com/docker/docker-agent/pkg/model/provider/options"
	"github.com/docker/docker-agent/pkg/modelinfo"
	"github.com/docker/docker-agent/pkg/modelsdev"
	ragtypes "github.com/docker/docker-agent/pkg/rag/types"
	"github.com/docker/docker-agent/pkg/tools"
)

func newTestClient(cfg latest.ModelConfig, opts ...options.Opt) *Client {
	cfg.Provider = "google"
	return &Client{Config: base.Config{ModelConfig: cfg, ModelOptions: options.Apply(opts...)}}
}

// wireRequest serializes a request body the way the SDK sends it.
func wireRequest(t *testing.T, body interactions.CreateModelInteraction) interactionRequest {
	t.Helper()
	data, err := json.Marshal(operations.NewCreateInteractionRequestBody(body))
	require.NoError(t, err)
	return decodeInteractionRequest(t, data)
}

func wireSteps(t *testing.T, conv conversation) []map[string]any {
	t.Helper()
	return wireRequest(t, newTestClient(latest.ModelConfig{Model: "gemini-test"}).newInteraction(conv, nil)).Input
}

func signatureOf(sig []byte) string {
	return base64.StdEncoding.EncodeToString(sig)
}

func TestConvertMessages_ToolCallsReplayWithNativeIDsInCallOrder(t *testing.T) {
	t.Parallel()
	messages := []chat.Message{
		{Role: chat.MessageRoleUser, Content: "read both"},
		{Role: chat.MessageRoleAssistant, Content: "Reading.", ThoughtSignature: []byte("signature"), ToolCalls: []tools.ToolCall{
			{ID: "A", ProviderID: "native-A", Function: tools.FunctionCall{Name: "read_a", Arguments: `{"path":"a"}`}},
			{ID: "B", ProviderID: "native-B", Function: tools.FunctionCall{Name: "read_b", Arguments: `{}`}},
		}},
		{Role: chat.MessageRoleTool, ToolCallID: "B", Content: "B", MultiContent: chat.BuildToolResultMultiContent("B", []tools.MediaContent{{MimeType: "image/png", Data: "Ag=="}}, nil)},
		{Role: chat.MessageRoleTool, ToolCallID: "A", Content: "A"},
		{Role: chat.MessageRoleUser, Content: "continue"},
	}
	before, err := json.Marshal(messages)
	require.NoError(t, err)

	steps := wireSteps(t, convertMessages(t.Context(), messages, modelinfo.CapsWith(true, true, false, false)))

	assert.Equal(t, []map[string]any{
		{"type": "user_input", "content": []any{map[string]any{"type": "text", "text": "read both"}}},
		{"type": "thought", "signature": signatureOf([]byte("signature"))},
		{"type": "model_output", "content": []any{map[string]any{"type": "text", "text": "Reading."}}},
		{"type": "function_call", "id": "native-A", "name": "read_a", "arguments": map[string]any{"path": "a"}},
		{"type": "function_call", "id": "native-B", "name": "read_b", "arguments": map[string]any{}},
		{"type": "function_result", "call_id": "native-A", "name": "read_a", "result": "A"},
		{"type": "function_result", "call_id": "native-B", "name": "read_b", "result": []any{
			map[string]any{"type": "text", "text": "B"},
			map[string]any{"type": "image", "mime_type": "image/png", "data": "Ag=="},
		}},
		{"type": "user_input", "content": []any{map[string]any{"type": "text", "text": "continue"}}},
	}, steps)

	after, err := json.Marshal(messages)
	require.NoError(t, err)
	assert.JSONEq(t, string(before), string(after), "conversion must not mutate the history")
}

func TestConvertMessages_ThoughtSignature(t *testing.T) {
	t.Parallel()
	realSig := []byte("real-thought-signature-from-gemini")
	call := tools.ToolCall{ID: "call-1", Function: tools.FunctionCall{Name: "my_tool", Arguments: `{"key":"value"}`}}

	for _, tc := range []struct {
		name      string
		message   chat.Message
		wantTypes []string
		wantSig   []byte
	}{
		{
			name:      "tool calls keep their signature",
			message:   chat.Message{Role: chat.MessageRoleAssistant, ThoughtSignature: realSig, ToolCalls: []tools.ToolCall{call}},
			wantTypes: []string{"thought", "function_call"},
			wantSig:   realSig,
		},
		{
			name:      "tool calls without signature use the skip sentinel (cross-model)",
			message:   chat.Message{Role: chat.MessageRoleAssistant, ToolCalls: []tools.ToolCall{call}},
			wantTypes: []string{"thought", "function_call"},
			wantSig:   defaultThoughtSignature,
		},
		{
			name:      "empty signature uses the skip sentinel",
			message:   chat.Message{Role: chat.MessageRoleAssistant, ThoughtSignature: []byte{}, Content: "calling", ToolCalls: []tools.ToolCall{call, call}},
			wantTypes: []string{"thought", "model_output", "function_call", "function_call"},
			wantSig:   defaultThoughtSignature,
		},
		{
			name:      "text keeps its signature",
			message:   chat.Message{Role: chat.MessageRoleAssistant, Content: "done", ThoughtSignature: realSig},
			wantTypes: []string{"thought", "model_output"},
			wantSig:   realSig,
		},
		{
			name:      "text without signature has no thought",
			message:   chat.Message{Role: chat.MessageRoleAssistant, Content: "done"},
			wantTypes: []string{"model_output"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			steps := wireSteps(t, convertMessages(t.Context(), []chat.Message{tc.message}, modelinfo.ModelCapabilities{}))

			var types []string
			for _, step := range steps {
				types = append(types, step["type"].(string))
			}
			assert.Equal(t, tc.wantTypes, types)
			if tc.wantSig != nil {
				assert.Equal(t, signatureOf(tc.wantSig), steps[0]["signature"])
			}
		})
	}
}

func TestConvertMessages_ToolResultMatching(t *testing.T) {
	t.Parallel()
	result := chat.Message{Role: chat.MessageRoleTool, ToolCallID: "call-1", Content: "result"}
	messages := []chat.Message{
		{Role: chat.MessageRoleUser, Content: "go"},
		{Role: chat.MessageRoleAssistant, ToolCalls: []tools.ToolCall{{ID: "call-1", ProviderID: "native-1", Function: tools.FunctionCall{Name: "first_tool"}}}},
		result,
		{Role: chat.MessageRoleAssistant, ToolCalls: []tools.ToolCall{{ID: "call-1", Function: tools.FunctionCall{Name: "second_tool"}}}},
		result,
		{Role: chat.MessageRoleUser, Content: "next turn"},
		result,
	}

	var results []map[string]any
	for _, step := range wireSteps(t, convertMessages(t.Context(), messages, modelinfo.ModelCapabilities{})) {
		if step["type"] == "function_result" {
			results = append(results, step)
		}
	}
	assert.Equal(t, []map[string]any{
		{"type": "function_result", "call_id": "native-1", "name": "first_tool", "result": "result"},
		// Calls from another provider have no native ID; ours stands in on both sides.
		{"type": "function_result", "call_id": "call-1", "name": "second_tool", "result": "result"},
		// An unmatched result must not use a previous turn's metadata.
		{"type": "function_result", "call_id": "call-1", "result": "result"},
	}, results)
}

func TestConvertMessages_ToolErrorAndUnparsableArguments(t *testing.T) {
	t.Parallel()
	messages := []chat.Message{
		{Role: chat.MessageRoleAssistant, ToolCalls: []tools.ToolCall{{ID: "call-1", Function: tools.FunctionCall{Name: "broken", Arguments: `{"truncated":`}}}},
		{Role: chat.MessageRoleTool, ToolCallID: "call-1", Content: "boom", IsError: true},
	}

	steps := wireSteps(t, convertMessages(t.Context(), messages, modelinfo.ModelCapabilities{}))
	require.Len(t, steps, 3)
	assert.Equal(t, map[string]any{}, steps[1]["arguments"])
	assert.Equal(t, true, steps[2]["is_error"])
}

func TestConvertMessages_SystemMessages(t *testing.T) {
	t.Parallel()
	messages := []chat.Message{
		{Role: chat.MessageRoleSystem, Content: "You are helpful."},
		{Role: chat.MessageRoleSystem, MultiContent: []chat.MessagePart{{Type: chat.MessagePartTypeText, Text: "Be brief."}}},
		{Role: chat.MessageRoleUser, Content: "hi"},
		{Role: chat.MessageRoleSystem, Content: "The user is back."},
		{Role: chat.MessageRoleSystem},
	}

	conv := convertMessages(t.Context(), messages, modelinfo.ModelCapabilities{})
	assert.Equal(t, "You are helpful.\n\nBe brief.", conv.systemInstruction)
	assert.Equal(t, []map[string]any{
		{"type": "user_input", "content": []any{map[string]any{"type": "text", "text": "hi"}}},
		{"type": "system_input", "content": []any{map[string]any{"type": "text", "text": "The user is back."}}},
	}, wireSteps(t, conv))
}

func TestApplyThinking_NoThinking(t *testing.T) {
	t.Parallel()
	store := modelsdev.NewDatabaseStore(&modelsdev.Database{Providers: map[string]modelsdev.Provider{
		"google": {Models: map[string]modelsdev.Model{
			"gemini-3-flash":         {Reasoning: true},
			"gemini-3.1-flash-image": {Reasoning: true},
			"gemini-3-pro-image":     {Reasoning: false},
		}},
	}})

	for _, tc := range []struct {
		name          string
		model         string
		maxTokens     *int64
		opts          []options.Opt
		wantLowLevel  bool
		wantMaxTokens *int
	}{
		{name: "title on a thinking model uses low and floors max tokens", model: "gemini-3-flash", maxTokens: new(int64(128)), opts: []options.Opt{options.WithGeneratingTitle()}, wantLowLevel: true, wantMaxTokens: new(512)},
		{name: "title on gemini 4 uses low", model: "gemini-4-neon", maxTokens: new(int64(128)), wantLowLevel: true, wantMaxTokens: new(512)},
		{name: "non-thinking image model gets no thinking config", model: "gemini-3-pro-image", maxTokens: new(int64(128)), wantMaxTokens: new(128)},
		{name: "reasoning image model uses low", model: "gemini-3.1-flash-image", wantLowLevel: true},
		{name: "unset max tokens stay unset", model: "gemini-3-flash", wantLowLevel: true},
		{name: "large max tokens are kept", model: "gemini-4-neon", maxTokens: new(int64(4096)), wantLowLevel: true, wantMaxTokens: new(4096)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client := newTestClient(
				latest.ModelConfig{Model: tc.model, MaxTokens: tc.maxTokens, ThinkingBudget: &latest.ThinkingBudget{Effort: "high"}},
				append(tc.opts, options.WithNoThinking(), options.WithModelsDevStore(store))...,
			)
			config := client.generationConfig(t.Context())
			client.applyThinking(t.Context(), config)

			assert.Equal(t, tc.wantMaxTokens, config.MaxOutputTokens)
			if !tc.wantLowLevel {
				assert.Nil(t, config.ThinkingLevel)
				assert.Nil(t, config.ThinkingSummaries)
				return
			}
			assert.Equal(t, new(interactions.ThinkingLevelLow), config.ThinkingLevel)
			assert.Equal(t, new(interactions.ThinkingSummariesNone), config.ThinkingSummaries)
		})
	}
}

func TestApplyThinking_Levels(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		model  string
		effort string
		want   interactions.ThinkingLevel
	}{
		{"gemini-3-pro", "high", interactions.ThinkingLevelHigh},
		{"gemini-3-pro", "low", interactions.ThinkingLevelLow},
		{"gemini-3-flash", "medium", interactions.ThinkingLevelMedium},
		{"gemini-3-flash", "minimal", interactions.ThinkingLevelMinimal},
		{"gemini-3.1-pro-preview", "high", interactions.ThinkingLevelHigh},
		{"gemini-4-hydrogen", "xhigh", interactions.ThinkingLevelXhigh},
		{"gemini-4-neon", "xhigh", interactions.ThinkingLevelXhigh},
		{"gemini-4-argon", "medium", interactions.ThinkingLevelMedium},
		{"GEMINI-3-PRO", "high", interactions.ThinkingLevelHigh},
		// Unsupported efforts clamp to the nearest supported level.
		{"gemini-3-pro", "xhigh", interactions.ThinkingLevelHigh},
		{"gemini-4-carbon", "xhigh", interactions.ThinkingLevelHigh},
		{"gemini-4-carbon", "minimal", interactions.ThinkingLevelLow},
		{"gemini-4-hydrogen", "max", interactions.ThinkingLevelXhigh},
		{"gemini-4-neon", "adaptive/low", interactions.ThinkingLevelLow},
		{"gemini-4-neon", "adaptive/max", interactions.ThinkingLevelXhigh},
		{"gemini-4-carbon", "adaptive/xhigh", interactions.ThinkingLevelHigh},
	} {
		t.Run(tc.model+"/"+tc.effort, func(t *testing.T) {
			t.Parallel()
			client := newTestClient(latest.ModelConfig{Model: tc.model, ThinkingBudget: &latest.ThinkingBudget{Effort: tc.effort}})
			config := &interactions.GenerationConfig{}
			client.applyThinking(t.Context(), config)
			assert.Equal(t, &tc.want, config.ThinkingLevel)
			assert.Equal(t, new(interactions.ThinkingSummariesAuto), config.ThinkingSummaries)
		})
	}
}

func TestApplyThinking_ModelDefaultLevel(t *testing.T) {
	t.Parallel()
	for name, budget := range map[string]*latest.ThinkingBudget{
		"plain adaptive":       {Effort: "adaptive"},
		"dynamic token budget": {Tokens: -1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			client := newTestClient(latest.ModelConfig{Model: "gemini-4-neon", ThinkingBudget: budget})
			config := &interactions.GenerationConfig{}
			client.applyThinking(t.Context(), config)
			assert.Nil(t, config.ThinkingLevel)
			assert.Equal(t, new(interactions.ThinkingSummariesAuto), config.ThinkingSummaries)
		})
	}

	client := newTestClient(latest.ModelConfig{Model: "gemini-4-neon"})
	config := &interactions.GenerationConfig{}
	client.applyThinking(t.Context(), config)
	assert.Equal(t, &interactions.GenerationConfig{}, config, "no thinking_budget sends no thinking configuration")
}

// captureWarnings swaps the process-global logger, so callers must not be parallel.
func captureWarnings(t *testing.T) *bytes.Buffer {
	t.Helper()
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &logs
}

func TestApplyThinking_WarnsOnce(t *testing.T) {
	logs := captureWarnings(t)

	for _, tc := range []struct {
		budget  latest.ThinkingBudget
		warning string
	}{
		{latest.ThinkingBudget{Tokens: 8192}, "only accept effort levels"},
		{latest.ThinkingBudget{Effort: "xhigh"}, "clamped unsupported thinking_budget effort"},
	} {
		logs.Reset()
		client := newTestClient(latest.ModelConfig{Model: "gemini-4-carbon", ThinkingBudget: &tc.budget})
		for range 2 {
			client.applyThinking(t.Context(), &interactions.GenerationConfig{})
		}
		assert.Equal(t, 1, strings.Count(logs.String(), tc.warning), logs.String())
	}
}

func TestGenerationConfig(t *testing.T) {
	logs := captureWarnings(t)

	client := newTestClient(latest.ModelConfig{
		Model:            "gemini-4-neon",
		MaxTokens:        new(int64(1000)),
		Temperature:      new(0.5),
		TopP:             new(0.9),
		FrequencyPenalty: new(0.1),
		ProviderOpts:     map[string]any{"top_k": 40},
	})
	for range 2 {
		wire := wireRequest(t, client.newInteraction(conversation{}, client.generationConfig(t.Context())))
		assert.Equal(t, map[string]any{"max_output_tokens": 1000.0, "temperature": 0.5, "top_p": 0.9}, roundFloats(wire.GenerationConfig))
	}
	assert.Equal(t, 1, strings.Count(logs.String(), "does not support these sampling parameters"))
	assert.Contains(t, logs.String(), "frequency_penalty")
	assert.Contains(t, logs.String(), "provider_opts.top_k")
}

func TestBuildChatRequest(t *testing.T) {
	t.Parallel()
	schema := map[string]any{"type": "object", "properties": map[string]any{"answer": map[string]any{"type": "string"}}}
	client := newTestClient(
		latest.ModelConfig{Model: "gemini-4-neon", ProviderOpts: map[string]any{"google_search": true}},
		options.WithStructuredOutput(&latest.StructuredOutput{Schema: schema}),
	)
	requestTools := []tools.Tool{{Name: "lookup", Description: "Look things up", Parameters: map[string]any{
		"type":       "object",
		"properties": map[string]any{"q": map[string]any{"type": "string"}},
	}}}

	req, err := client.buildChatRequest(t.Context(), []chat.Message{
		{Role: chat.MessageRoleSystem, Content: "Be helpful."},
		{Role: chat.MessageRoleUser, Content: "hi"},
	}, requestTools)
	require.NoError(t, err)
	wire := wireRequest(t, req.body)

	assert.Equal(t, "gemini-4-neon", wire.Model)
	assert.Equal(t, new(false), wire.Store, "requests must be stateless")
	assert.Equal(t, new(true), wire.Stream)
	assert.Equal(t, "Be helpful.", wire.SystemInstruction)
	assert.Equal(t, []string{"google_search", "function"}, toolTypes(wire))
	assert.Equal(t, map[string]any{
		"type":        "function",
		"name":        "lookup",
		"description": "Look things up",
		"parameters":  map[string]any{"type": "object", "properties": map[string]any{"q": map[string]any{"type": "string"}}},
	}, wire.Tools[1])
	assert.NotContains(t, wire.GenerationConfig, "stream_function_call_arguments")
	assert.Equal(t, []map[string]any{{"type": "text", "mime_type": "application/json", "schema": schema}}, wire.ResponseFormat)
	assert.Equal(t, 1, req.functionToolCount)
}

func TestBuildChatRequest_StreamFunctionCallArguments(t *testing.T) {
	t.Parallel()
	requestTools := []tools.Tool{{Name: "lookup", Description: "Look things up", Parameters: map[string]any{
		"type":       "object",
		"properties": map[string]any{"q": map[string]any{"type": "string"}},
	}}}

	for _, tc := range []struct {
		name           string
		opts           map[string]any
		tools          []tools.Tool
		wantToolTypes  []string
		wantStreamArgs bool
	}{
		{
			name: "no tools",
		},
		{
			name:           "function tools only",
			tools:          requestTools,
			wantToolTypes:  []string{"function"},
			wantStreamArgs: true,
		},
		{
			name:           "function tools with disabled built-ins",
			opts:           map[string]any{"google_search": false, "url_context": "true"},
			tools:          requestTools,
			wantToolTypes:  []string{"function"},
			wantStreamArgs: true,
		},
		{
			name:          "built-in tool only (google_search)",
			opts:          map[string]any{"google_search": true},
			wantToolTypes: []string{"google_search"},
		},
		{
			name:          "built-in tools only (all)",
			opts:          map[string]any{"google_search": true, "google_maps": true, "code_execution": true, "url_context": true},
			wantToolTypes: []string{"google_search", "google_maps", "code_execution", "url_context"},
		},
		{
			name:          "google_search + function tools",
			opts:          map[string]any{"google_search": true},
			tools:         requestTools,
			wantToolTypes: []string{"google_search", "function"},
		},
		{
			name:          "google_maps + function tools",
			opts:          map[string]any{"google_maps": true},
			tools:         requestTools,
			wantToolTypes: []string{"google_maps", "function"},
		},
		{
			name:          "code_execution + function tools",
			opts:          map[string]any{"code_execution": true},
			tools:         requestTools,
			wantToolTypes: []string{"code_execution", "function"},
		},
		{
			name:          "url_context + function tools",
			opts:          map[string]any{"url_context": true},
			tools:         requestTools,
			wantToolTypes: []string{"url_context", "function"},
		},
		{
			name:          "multiple built-ins + function tools",
			opts:          map[string]any{"google_search": true, "url_context": true},
			tools:         requestTools,
			wantToolTypes: []string{"google_search", "url_context", "function"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client := newTestClient(latest.ModelConfig{Model: "gemini-4-neon", ProviderOpts: tc.opts})
			req, err := client.buildChatRequest(t.Context(), []chat.Message{{Role: chat.MessageRoleUser, Content: "hi"}}, tc.tools)
			require.NoError(t, err)
			wire := wireRequest(t, req.body)

			assert.Equal(t, tc.wantToolTypes, toolTypes(wire))
			assert.Empty(t, wire.ResponseFormat)
			if tc.wantStreamArgs {
				assert.Equal(t, true, wire.GenerationConfig["stream_function_call_arguments"])
			} else {
				assert.NotContains(t, wire.GenerationConfig, "stream_function_call_arguments")
			}
		})
	}
}

func TestBuildRerankRequest(t *testing.T) {
	t.Parallel()
	store := modelsdev.NewDatabaseStore(&modelsdev.Database{Providers: map[string]modelsdev.Provider{
		"google": {Models: map[string]modelsdev.Model{
			"gemini-4-neon":      {Reasoning: true},
			"gemini-3-pro-image": {Reasoning: false},
		}},
	}})
	documents := []ragtypes.Document{{Content: "doc one"}, {Content: "doc two"}}

	t.Run("thinking model uses the lowest level", func(t *testing.T) {
		t.Parallel()
		client := newTestClient(latest.ModelConfig{Model: "gemini-4-neon", ThinkingBudget: &latest.ThinkingBudget{Effort: "xhigh"}}, options.WithModelsDevStore(store))
		wire := wireRequest(t, client.buildRerankRequest(t.Context(), "query", documents, ""))

		assert.Equal(t, "low", wire.GenerationConfig["thinking_level"])
		assert.Equal(t, "none", wire.GenerationConfig["thinking_summaries"])
		assert.NotContains(t, wire.GenerationConfig, "temperature")
		assert.Equal(t, new(false), wire.Store)
		assert.Nil(t, wire.Stream)
		assert.Equal(t, []string{"text"}, responseFormatTypes(wire))
		assert.Equal(t, "application/json", wire.ResponseFormat[0]["mime_type"])
		assert.Contains(t, wire.SystemInstruction, `"scores"`)
		require.Len(t, wire.Input, 1)
		assert.Equal(t, "user_input", wire.Input[0]["type"])
	})

	t.Run("non-thinking model gets no thinking configuration", func(t *testing.T) {
		t.Parallel()
		client := newTestClient(latest.ModelConfig{Model: "gemini-3-pro-image"}, options.WithModelsDevStore(store))
		wire := wireRequest(t, client.buildRerankRequest(t.Context(), "query", documents, ""))
		assert.NotContains(t, wire.GenerationConfig, "thinking_level")
		assert.NotContains(t, wire.GenerationConfig, "temperature")
	})
}

func TestBuiltInTools(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		opts map[string]any
		want []interactions.ToolType
	}{
		{name: "none by default"},
		{name: "explicitly disabled", opts: map[string]any{"google_search": false, "google_maps": false}},
		{name: "non-boolean values are ignored", opts: map[string]any{"url_context": "true", "google_search": nil}},
		{name: "google_search", opts: map[string]any{"google_search": true}, want: []interactions.ToolType{interactions.ToolTypeGoogleSearch}},
		{
			name: "all of them",
			opts: map[string]any{"google_search": true, "google_maps": true, "code_execution": true, "url_context": true},
			want: []interactions.ToolType{interactions.ToolTypeGoogleSearch, interactions.ToolTypeGoogleMaps, interactions.ToolTypeCodeExecution, interactions.ToolTypeURLContext},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var got []interactions.ToolType
			for _, tool := range newTestClient(latest.ModelConfig{Model: "gemini-4-neon", ProviderOpts: tc.opts}).builtInTools() {
				got = append(got, tool.Type)
			}
			assert.Equal(t, tc.want, got)
		})
	}
}

// roundFloats undoes float32 widening noise in decoded JSON numbers.
func roundFloats(m map[string]any) map[string]any {
	for k, v := range m {
		if f, ok := v.(float64); ok {
			m[k] = math.Round(f*1e6) / 1e6
		}
	}
	return m
}

func TestConvertMessages_ToolCallArgumentsKeepLargeIntegers(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name, arguments, want string
	}{
		{
			name:      "large integers",
			arguments: `{"id":9007199254740993,"nested":{"ids":[1234567890123456789]}}`,
			want:      `{"id":9007199254740993,"nested":{"ids":[1234567890123456789]}}`,
		},
		{
			name:      "empty",
			arguments: ``,
			want:      `{}`,
		},
		{
			name:      "unparsable",
			arguments: `{invalid`,
			want:      `{}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			msgs := []chat.Message{
				{Role: chat.MessageRoleUser, Content: "go"},
				{Role: chat.MessageRoleAssistant, ToolCalls: []tools.ToolCall{{
					ID:       "call_1",
					Function: tools.FunctionCall{Name: "get", Arguments: tt.arguments},
				}}},
				{Role: chat.MessageRoleTool, ToolCallID: "call_1", Content: "ok"},
			}

			conv := convertMessages(t.Context(), msgs, modelinfo.CapsWith(true, true, false, false))
			body := newTestClient(latest.ModelConfig{Model: "gemini-test"}).newInteraction(conv, nil)
			data, err := json.Marshal(operations.NewCreateInteractionRequestBody(body))
			require.NoError(t, err)

			var req struct {
				Input []struct {
					Type      string          `json:"type"`
					Arguments json.RawMessage `json:"arguments"`
				} `json:"input"`
			}
			require.NoError(t, json.Unmarshal(data, &req))

			var got json.RawMessage
			for _, step := range req.Input {
				if step.Type == "function_call" {
					got = step.Arguments
					break
				}
			}
			require.NotEmpty(t, got)
			assert.Equal(t, tt.want, string(got))
		})
	}
}
