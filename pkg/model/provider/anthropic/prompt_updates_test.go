package anthropic

import (
	"encoding/json"
	"testing"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/model/provider/contracts"
	"github.com/docker/docker-agent/pkg/tools"
)

func cuTool(name string) tools.Tool {
	return tools.Tool{
		Name:        name,
		Description: "Tool " + name,
		Parameters:  map[string]any{"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}}},
	}
}

func cuTools(names ...string) []tools.Tool {
	out := make([]tools.Tool, 0, len(names))
	for _, n := range names {
		out = append(out, cuTool(n))
	}
	return out
}

func toolCall(id, name string) tools.ToolCall {
	return tools.ToolCall{ID: id, Type: "function", Function: tools.FunctionCall{Name: name, Arguments: `{"path":"a"}`}}
}

func wire(t *testing.T, params anthropic.BetaMessageNewParams) map[string]any {
	t.Helper()
	data, err := params.MarshalJSON()
	require.NoError(t, err)
	var body map[string]any
	require.NoError(t, json.Unmarshal(data, &body))
	return body
}

func wireBytes(t *testing.T, params anthropic.BetaMessageNewParams) string {
	t.Helper()
	data, err := params.MarshalJSON()
	require.NoError(t, err)
	return string(data)
}

func systemTexts(body map[string]any) []string {
	blocks, _ := body["system"].([]any)
	var out []string
	for _, b := range blocks {
		out = append(out, b.(map[string]any)["text"].(string))
	}
	return out
}

func toolNames(body map[string]any) []string {
	list, _ := body["tools"].([]any)
	var out []string
	for _, tl := range list {
		out = append(out, tl.(map[string]any)["name"].(string))
	}
	return out
}

func wireMessages(body map[string]any) []map[string]any {
	list, _ := body["messages"].([]any)
	out := make([]map[string]any, 0, len(list))
	for _, m := range list {
		out = append(out, m.(map[string]any))
	}
	return out
}

func roles(body map[string]any) []string {
	var out []string
	for _, m := range wireMessages(body) {
		out = append(out, m["role"].(string))
	}
	return out
}

// blockSummary renders a system message's content as "text:...",
// "add:name", "remove:name" for compact assertions.
func blockSummary(msg map[string]any) []string {
	blocks, _ := msg["content"].([]any)
	out := []string{}
	for _, b := range blocks {
		block := b.(map[string]any)
		switch block["type"] {
		case "text":
			out = append(out, "text:"+block["text"].(string))
		case "tool_addition":
			out = append(out, "add:"+block["tool"].(map[string]any)["name"].(string))
		case "tool_removal":
			out = append(out, "remove:"+block["tool"].(map[string]any)["name"].(string))
		}
	}
	return out
}

func TestSupportsPromptUpdates(t *testing.T) {
	t.Parallel()
	tests := []struct {
		model           string
		updates, effort bool
	}{
		{"claude-opus-4-8", true, false},
		{"claude-opus-4-8-20260501", true, false},
		{"claude-opus-4.8", true, false},
		{"claude-opus-5", true, true},
		{"claude-opus-5-20260724", true, true},
		{"claude-opus-4-7", false, false},
		{"claude-opus-4-5-20251101", false, false},
		{"claude-fable-5", true, false},
		{"claude-fable-5-1", true, true},
		{"claude-mythos-5", true, false},
		{"claude-mythos-5-1", true, true},
		{"claude-sonnet-5", false, false},
		{"claude-sonnet-5-5", false, true},
		{"claude-sonnet-5-6", true, true},
		{"claude-opus-5-6", true, true},
		{"claude-sonnet-4-6", false, false},
		{"claude-haiku-4-5", false, false},
		{"claude-3-opus-20240229", false, false},
		{"us.anthropic.claude-opus-5-v1:0", true, true},
		{"global.anthropic.claude-fable-5-1", true, true},
		{"claude-opus-5@20260724", true, true},
		{"openrouter/anthropic/claude-opus-4-8", true, false},
		{"gpt-5", false, false},
		{"", false, false},
	}
	for _, tt := range tests {
		t.Run(tt.model, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.updates, supportsPromptUpdates(tt.model), "updates")
			assert.Equal(t, tt.effort, supportsPerMessageEffort(tt.model), "effort")
		})
	}
}

// startingPrompt is the system message that opens a tracked conversation.
func startingPrompt(effort string, requestTools ...tools.Tool) chat.Message {
	msg := system("A")
	msg.PromptUpdate = &chat.PromptUpdate{ToolsAdded: requestTools, Effort: effort}
	return msg
}

func promptUpdate(text string, update chat.PromptUpdate) chat.Message {
	msg := user(text)
	msg.PromptUpdate = &update
	return msg
}

func TestPromptUpdateSupport(t *testing.T) {
	t.Parallel()
	high := &latest.ThinkingBudget{Effort: "high"}
	for name, tc := range map[string]struct {
		cfg  latest.ModelConfig
		want contracts.PromptUpdateSupport
		ok   bool
	}{
		"supported":                {cfg: latest.ModelConfig{Provider: "anthropic", Model: "claude-opus-5-6", ThinkingBudget: high}, want: contracts.PromptUpdateSupport{Effort: "high", EffortUpdates: true}, ok: true},
		"model default effort":     {cfg: latest.ModelConfig{Provider: "anthropic", Model: "claude-opus-5-6"}, want: contracts.PromptUpdateSupport{EffortUpdates: true}, ok: true},
		"no per-message effort":    {cfg: latest.ModelConfig{Provider: "anthropic", Model: "claude-opus-4-8"}, ok: true},
		"unsupported model":        {cfg: latest.ModelConfig{Provider: "anthropic", Model: "claude-sonnet-5-5"}},
		"unsupported fallback":     {cfg: latest.ModelConfig{Provider: "anthropic", Model: "claude-opus-5-6", ProviderOpts: map[string]any{"fallbacks": []any{"claude-sonnet-4-6"}}}},
		"fallback without effort":  {cfg: latest.ModelConfig{Provider: "anthropic", Model: "claude-opus-5-6", ProviderOpts: map[string]any{"fallbacks": []any{"claude-opus-4-8"}}}, ok: true},
		"custom host":              {cfg: latest.ModelConfig{Provider: "anthropic", Model: "claude-opus-5-6", BaseURL: "https://proxy.invalid"}},
		"custom host set on model": {cfg: latest.ModelConfig{Provider: "anthropic", Model: "claude-opus-5-6", BaseURL: "https://proxy.invalid", CacheStablePrompts: new(true)}, want: contracts.PromptUpdateSupport{EffortUpdates: true}, ok: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := &Client{}
			c.ModelConfig = tc.cfg
			got, ok := c.PromptUpdateSupport()
			assert.Equal(t, tc.ok, ok)
			assert.Equal(t, tc.want, got)
		})
	}
}

func sendPrompt(t *testing.T, cfg latest.ModelConfig, messages []chat.Message, requestTools ...tools.Tool) capturedRequest {
	t.Helper()
	srv := newScriptedServer(t, textReply("msg", "ok"))
	client := newScriptedClient(srv, cfg)
	// The scripted server is not a custom host.
	client.ModelConfig.BaseURL = ""
	before := rawJSON(t, messages)
	chatTurn(t, client, messages, requestTools)
	assert.Equal(t, before, rawJSON(t, messages), "the caller's messages are not mutated")
	return srv.request(t, 0)
}

func TestPromptUpdates_RenderedInPlace(t *testing.T) {
	t.Parallel()
	read, write := cuTool("read"), cuTool("write")
	cfg := latest.ModelConfig{Provider: "anthropic", Model: "claude-opus-5-6", ThinkingBudget: &latest.ThinkingBudget{Effort: "low"}}
	calling := chat.Message{Role: chat.MessageRoleAssistant, ToolCalls: []tools.ToolCall{toolCall("t1", "read")}}

	req := sendPrompt(t, cfg, []chat.Message{
		startingPrompt("high", read), user("u1"), calling, toolResult("t1"),
		promptUpdate("now B", chat.PromptUpdate{ToolsAdded: []tools.Tool{write}, ToolsRemoved: []string{"read"}}),
		{Role: chat.MessageRoleAssistant, Content: "a1"},
		user("u2"),
		promptUpdate("", chat.PromptUpdate{Effort: "low"}),
	}, write)

	assert.Equal(t, []string{"A"}, systemTexts(req.body))
	assert.Equal(t, []string{"read", "write"}, toolNames(req.body), "a removed tool stays declared")
	assert.NotContains(t, req.tools()[0], "defer_loading")
	assert.Equal(t, true, req.tools()[1]["defer_loading"], "a later tool is withheld until its addition")
	assert.Equal(t, "high", req.outputConfig()["effort"], "the starting effort stays at the top")
	assert.Equal(t, []string{"user", "assistant", "user", "system", "assistant", "user", "system"}, roles(req.body))
	assert.Equal(t, []string{"text:now B", "add:write", "remove:read"}, blockSummary(req.messages()[3]))
	assert.Equal(t, map[string]any{"effort": "low"}, req.messages()[6]["output_config"])
	assert.Contains(t, req.betas, anthropic.AnthropicBetaMidConversationToolChanges2026_07_01)
	assert.Contains(t, req.betas, anthropic.AnthropicBetaMidConversationOutputConfig2026_07_01)
}

// The API rejects a system message in front of a user message or after an
// assistant one.
func TestPromptUpdates_Placement(t *testing.T) {
	t.Parallel()
	read, write := cuTool("read"), cuTool("write")
	add := chat.PromptUpdate{ToolsAdded: []tools.Tool{write}}

	t.Run("waits for the next assistant turn", func(t *testing.T) {
		t.Parallel()
		req := sendPrompt(t, latest.ModelConfig{Provider: "anthropic", Model: "claude-opus-5-6"}, []chat.Message{
			startingPrompt("", read), user("u1"), promptUpdate("one", add), promptUpdate("two", chat.PromptUpdate{}), user("retry"),
		}, read, write)
		assert.Equal(t, []string{"user", "user", "system"}, roles(req.body))
		assert.Equal(t, []string{"text:one", "text:two", "add:write"}, blockSummary(req.messages()[2]))
	})

	t.Run("follows a user turn after an assistant one", func(t *testing.T) {
		t.Parallel()
		req := sendPrompt(t, latest.ModelConfig{Provider: "anthropic", Model: "claude-opus-4-8"}, []chat.Message{
			startingPrompt("", read), user("u1"), {Role: chat.MessageRoleAssistant, Content: "a1"}, promptUpdate("", add),
		}, read, write)
		assert.Equal(t, []string{"user", "assistant", "user", "system"}, roles(req.body))
		assert.Equal(t, []string{"add:write"}, blockSummary(req.messages()[3]))
	})
}

func TestPromptUpdates_AnotherModelsEffortIsNotReplayed(t *testing.T) {
	t.Parallel()
	req := sendPrompt(t, latest.ModelConfig{Provider: "anthropic", Model: "claude-opus-4-8", ThinkingBudget: &latest.ThinkingBudget{Effort: "medium"}}, []chat.Message{
		startingPrompt("high"), user("u1"), promptUpdate("", chat.PromptUpdate{Effort: "low"}),
	})
	assert.Equal(t, "medium", req.outputConfig()["effort"])
	assert.Equal(t, []string{"user"}, roles(req.body))
}

func TestPromptUpdates_LoweredWhenNotNative(t *testing.T) {
	t.Parallel()
	read, write := cuTool("read"), cuTool("write")
	for name, tc := range map[string]struct {
		model string
		start chat.Message
	}{
		"unsupported model": {"claude-sonnet-5-5", startingPrompt("", read)},
		"no starting tools": {"claude-opus-5-6", startingPrompt("")},
		"start removed":     {"claude-opus-5-6", system("A")},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			req := sendPrompt(t, latest.ModelConfig{Provider: "anthropic", Model: tc.model}, []chat.Message{
				tc.start, user("u1"),
				promptUpdate("now B", chat.PromptUpdate{ToolsAdded: []tools.Tool{write}}),
				promptUpdate("", chat.PromptUpdate{ToolsRemoved: []string{"read"}}),
			}, write)
			assert.Equal(t, []string{"user", "user"}, roles(req.body))
			assert.Equal(t, []string{"write"}, toolNames(req.body), "the current tools are sent")
			assert.NotContains(t, req.tools()[0], "defer_loading")
		})
	}
}

func TestPromptUpdates_Compaction(t *testing.T) {
	t.Parallel()
	read, write := cuTool("read"), cuTool("write")
	srv := newScriptedServer(t, compactionReply("msg_c", "Summary.", "sig-c"))
	client := compactionClient(srv, map[string]any{"native_compaction": true})
	client.ModelConfig.Model, client.ModelConfig.CacheStablePrompts = "claude-opus-5-6", new(true)

	_, err := client.CompactConversation(t.Context(), []chat.Message{
		startingPrompt("", read), user("u1"), promptUpdate("now B", chat.PromptUpdate{ToolsAdded: []tools.Tool{write}}),
		{Role: chat.MessageRoleAssistant, Content: "a1"},
	}, []tools.Tool{read, write}, "")
	require.NoError(t, err)
	req := srv.request(t, 0)
	assert.Equal(t, []string{"A"}, systemTexts(req.body))
	assert.Equal(t, []string{"user", "system", "assistant"}, roles(req.body))
	assert.Equal(t, []string{"text:now B", "add:write"}, blockSummary(req.messages()[1]))
}
