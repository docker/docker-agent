package openai

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/environment"
	"github.com/docker/docker-agent/pkg/model/provider/base"
	"github.com/docker/docker-agent/pkg/model/provider/contracts"
	"github.com/docker/docker-agent/pkg/model/provider/options"
	"github.com/docker/docker-agent/pkg/tools"
)

type rerouteTransport struct {
	target *url.URL
	next   http.RoundTripper
}

func (r rerouteTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.URL.Scheme, req.URL.Host, req.Host = r.target.Scheme, r.target.Host, r.target.Host
	return r.next.RoundTrip(req)
}

// sendPrompt returns the Responses request a first-party client sends.
func sendPrompt(t *testing.T, cfg latest.ModelConfig, messages []chat.Message, requestTools ...tools.Tool) map[string]any {
	t.Helper()
	var body map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		assert.NoError(t, json.Unmarshal(data, &body))
		writeResponsesSSEResponse(w)
	}))
	defer server.Close()
	target, err := url.Parse(server.URL)
	require.NoError(t, err)

	cfg.Provider = "openai"
	client, err := NewClient(t.Context(), &cfg, environment.NewMapEnvProvider(map[string]string{"OPENAI_API_KEY": "secret"}),
		options.WithHTTPTransportWrapper(func(next http.RoundTripper) http.RoundTripper { return rerouteTransport{target, next} }))
	require.NoError(t, err)
	stream, err := client.CreateChatCompletionStream(t.Context(), messages, requestTools)
	require.NoError(t, err)
	defer stream.Close()
	for {
		if _, err := stream.Recv(); err != nil {
			require.ErrorIs(t, err, io.EOF)
			return body
		}
	}
}

func promptTool(name string) tools.Tool {
	return tools.Tool{Name: name, Description: "Tool " + name, Parameters: map[string]any{"type": "object", "properties": map[string]any{}}}
}

func promptUpdate(text string, update chat.PromptUpdate) chat.Message {
	return chat.Message{Role: chat.MessageRoleUser, Content: text, PromptUpdate: &update}
}

func inputItems(body map[string]any) []map[string]any {
	list, _ := body["input"].([]any)
	items := make([]map[string]any, 0, len(list))
	for _, item := range list {
		items = append(items, item.(map[string]any))
	}
	return items
}

func requestToolNames(body map[string]any) []string {
	list, _ := body["tools"].([]any)
	var names []string
	for _, tool := range list {
		names = append(names, tool.(map[string]any)["name"].(string))
	}
	return names
}

func TestPromptUpdateSupport(t *testing.T) {
	t.Parallel()
	high := &latest.ThinkingBudget{Effort: "high"}
	for name, tc := range map[string]struct {
		cfg  latest.ModelConfig
		want contracts.PromptUpdateSupport
		ok   bool
	}{
		"gpt-6":              {cfg: latest.ModelConfig{Provider: "openai", Model: "gpt-6.2-sol", ThinkingBudget: high}, want: contracts.PromptUpdateSupport{Effort: "high", EffortUpdates: true}, ok: true},
		"gpt-5.6":            {cfg: latest.ModelConfig{Provider: "openai", Model: "gpt-5.6-sol", ThinkingBudget: high}, want: contracts.PromptUpdateSupport{Effort: "high"}, ok: true},
		"older model":        {cfg: latest.ModelConfig{Provider: "openai", Model: "gpt-5.5"}},
		"other provider":     {cfg: latest.ModelConfig{Provider: "azure", Model: "gpt-6.2-sol"}},
		"custom endpoint":    {cfg: latest.ModelConfig{Provider: "openai", Model: "gpt-6.2-sol", BaseURL: "https://proxy.invalid/v1", CacheStablePrompts: new(true)}},
		"chat completions":   {cfg: latest.ModelConfig{Provider: "openai", Model: "gpt-6.2-sol", ProviderOpts: map[string]any{"api_type": "openai_chatcompletions"}}},
		"hosted tool search": {cfg: latest.ModelConfig{Provider: "openai", Model: "gpt-6.2-sol", ProviderOpts: map[string]any{"native_tool_search": true}}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got, ok := (&Client{Config: base.Config{ModelConfig: tc.cfg}}).PromptUpdateSupport()
			assert.Equal(t, tc.ok, ok)
			assert.Equal(t, tc.want, got)
		})
	}
}

// Each request only adds to the one before, whatever changes.
func TestPromptUpdates_RequestsOnlyGrow(t *testing.T) {
	t.Parallel()
	read, write := promptTool("read"), promptTool("write")
	user := func(text string) chat.Message { return chat.Message{Role: chat.MessageRoleUser, Content: text} }
	assistant := func(text string) chat.Message {
		return chat.Message{Role: chat.MessageRoleAssistant, Content: text}
	}
	history := []chat.Message{
		{Role: chat.MessageRoleSystem, Content: "A", PromptUpdate: &chat.PromptUpdate{ToolsAdded: []tools.Tool{read}, Effort: "high"}},
		user("u1"),
	}
	first := sendPrompt(t, latest.ModelConfig{Model: "gpt-6.2-sol", ThinkingBudget: &latest.ThinkingBudget{Effort: "high"}}, history, read)

	history = append(history, assistant("a1"), user("u2"), promptUpdate("now B", chat.PromptUpdate{ToolsAdded: []tools.Tool{write}}))
	second := sendPrompt(t, latest.ModelConfig{Model: "gpt-6.2-sol", ThinkingBudget: &latest.ThinkingBudget{Effort: "high"}}, history, read, write)

	history = append(history, assistant("a2"), user("u3"), promptUpdate("", chat.PromptUpdate{ToolsRemoved: []string{"read"}, Effort: "low"}))
	third := sendPrompt(t, latest.ModelConfig{Model: "gpt-6.2-sol", ThinkingBudget: &latest.ThinkingBudget{Effort: "low"}}, history, write)

	history = append(history, assistant("a3"), user("u4"), promptUpdate("", chat.PromptUpdate{ToolsAdded: []tools.Tool{read}}))
	fourth := sendPrompt(t, latest.ModelConfig{Model: "gpt-6.2-sol", ThinkingBudget: &latest.ThinkingBudget{Effort: "low"}}, history, write, read)

	sent := inputItems(first)
	for i, body := range []map[string]any{second, third, fourth} {
		next := inputItems(body)
		assert.Equal(t, first["tools"], body["tools"], "request %d keeps the tool list", i+2)
		assert.Equal(t, "high", body["reasoning"].(map[string]any)["effort"], "request %d keeps the starting effort", i+2)
		require.Greater(t, len(next), len(sent))
		assert.Equal(t, sent, next[:len(sent)], "request %d keeps what was sent", i+2)
		sent = next
	}

	added := inputItems(second)[4:]
	require.Len(t, added, 2)
	assert.Equal(t, "developer", added[0]["role"])
	assert.Contains(t, added[0]["content"], "now B")
	assert.Equal(t, "additional_tools", added[1]["type"])
	assert.Equal(t, "write", added[1]["tools"].([]any)[0].(map[string]any)["name"])
	assert.Equal(t, "auto", second["tool_choice"])

	removed := inputItems(third)[8:]
	require.Len(t, removed, 2)
	assert.Contains(t, removed[0]["content"], "no longer available. Do not call them: read.")
	assert.Equal(t, map[string]any{"type": "configuration_update", "reasoning": map[string]any{"effort": "low"}}, removed[1])
	assert.Equal(t, map[string]any{
		"type": "allowed_tools", "mode": "auto", "tools": []any{map[string]any{"type": "function", "name": "write"}},
	}, third["tool_choice"])

	back := inputItems(fourth)[12:]
	require.Len(t, back, 1, "a tool that is still declared is not declared again")
	assert.Contains(t, back[0]["content"], "now available: read.")
	assert.Equal(t, "auto", fourth["tool_choice"])
}

func TestPromptUpdates_NoToolLeft(t *testing.T) {
	t.Parallel()
	body := sendPrompt(t, latest.ModelConfig{Model: "gpt-6.2-sol"}, []chat.Message{
		{Role: chat.MessageRoleSystem, Content: "A", PromptUpdate: &chat.PromptUpdate{ToolsAdded: []tools.Tool{promptTool("read")}}},
		{Role: chat.MessageRoleUser, Content: "u1"},
		promptUpdate("", chat.PromptUpdate{ToolsRemoved: []string{"read"}}),
	})
	assert.Equal(t, []string{"read"}, requestToolNames(body))
	assert.Equal(t, "none", body["tool_choice"])
}

func TestPromptUpdates_AnotherModelsEffortIsNotReplayed(t *testing.T) {
	t.Parallel()
	body := sendPrompt(t, latest.ModelConfig{Model: "gpt-5.6-sol", ThinkingBudget: &latest.ThinkingBudget{Effort: "medium"}}, []chat.Message{
		{Role: chat.MessageRoleSystem, Content: "A", PromptUpdate: &chat.PromptUpdate{Effort: "high"}},
		{Role: chat.MessageRoleUser, Content: "u1"},
		promptUpdate("", chat.PromptUpdate{Effort: "low"}),
	})
	assert.Equal(t, "medium", body["reasoning"].(map[string]any)["effort"])
	assert.Len(t, inputItems(body), 2)
}

func TestPromptUpdates_LoweredOnOlderModels(t *testing.T) {
	t.Parallel()
	body := sendPrompt(t, latest.ModelConfig{Model: "gpt-5.5"}, []chat.Message{
		{Role: chat.MessageRoleSystem, Content: "A", PromptUpdate: &chat.PromptUpdate{ToolsAdded: []tools.Tool{promptTool("read")}}},
		{Role: chat.MessageRoleUser, Content: "u1"},
		promptUpdate("now B", chat.PromptUpdate{ToolsAdded: []tools.Tool{promptTool("write")}, ToolsRemoved: []string{"read"}}),
	}, promptTool("write"))
	items := inputItems(body)
	require.Len(t, items, 3)
	assert.Equal(t, "user", items[2]["role"])
	assert.Equal(t, "now B", items[2]["content"])
	assert.Equal(t, []string{"write"}, requestToolNames(body))
}
