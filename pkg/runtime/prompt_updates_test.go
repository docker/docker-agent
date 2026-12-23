package runtime

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/model/provider/anthropic/anthropictest"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/team"
	"github.com/docker/docker-agent/pkg/tools"
)

// changingToolSet is a toolset whose tools and instructions change.
type changingToolSet struct {
	tools        []tools.Tool
	instructions string
}

func (s *changingToolSet) Tools(context.Context) ([]tools.Tool, error) { return s.tools, nil }
func (s *changingToolSet) Instructions() string                        { return s.instructions }

func namedTool(name string) tools.Tool {
	return tools.Tool{Name: name, Description: "Tool " + name, Parameters: map[string]any{
		"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}},
	}}
}

// sentPrefix is what a thinking block is bound to: system, the tools offered
// from the start, and each message, without cache breakpoints.
func sentPrefix(t *testing.T, req anthropictest.Request) (head string, messages []string) {
	t.Helper()
	var strip func(any) any
	strip = func(v any) any {
		switch v := v.(type) {
		case map[string]any:
			out := map[string]any{}
			for key, child := range v {
				if key != "cache_control" {
					out[key] = strip(child)
				}
			}
			return out
		case []any:
			out := []any{}
			for _, child := range v {
				if tool, ok := child.(map[string]any); ok && tool["defer_loading"] == true {
					continue
				}
				out = append(out, strip(child))
			}
			return out
		}
		return v
	}
	encode := func(v any) string {
		data, err := json.Marshal(strip(v))
		require.NoError(t, err)
		return string(data)
	}
	list, _ := req.Body["messages"].([]any)
	for _, message := range list {
		messages = append(messages, encode(message))
	}
	return encode(map[string]any{"system": req.Body["system"], "tools": req.Body["tools"]}), messages
}

// With cache_stable_prompts, a request only ever adds to the one before,
// whatever changes and also after a reload: replayed thinking stays valid.
func TestCacheStablePrompts_RequestsOnlyGrow(t *testing.T) {
	t.Parallel()

	server := anthropictest.NewServer(t,
		anthropictest.ThinkingTextReply("msg_1", "p1", "sig-1", "a1", 10),
		anthropictest.ThinkingTextReply("msg_2", "p2", "sig-2", "a2", 10),
		anthropictest.ThinkingTextReply("msg_3", "p3", "sig-3", "a3", 10),
		anthropictest.ThinkingTextReply("msg_4", "p4", "sig-4", "a4", 10),
	)
	dbPath := filepath.Join(t.TempDir(), "sessions.db")
	set := &changingToolSet{tools: []tools.Tool{namedTool("read")}, instructions: "Use read."}
	status := "clean"
	effort := "high"
	start := func() *LocalRuntime {
		model := anthropicModel(t, server, latest.ModelConfig{
			Provider: "anthropic", Model: "claude-opus-5-6", CacheStablePrompts: new(true), ThinkingBudget: &latest.ThinkingBudget{Effort: effort},
		})
		root := agent.New("root", "You are terse.", agent.WithModel(model), agent.WithToolSets(set))
		rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root)),
			WithSessionStore(openSessionStore(t, dbPath)),
			WithModelStore(mockModelStoreWithLimit{limit: 200_000}),
			WithInstructions(func(context.Context, string) []session.InstructionSource {
				return []session.InstructionSource{{Key: "status", Label: "git status", Content: "Status: " + status, Available: true}}
			}))
		require.NoError(t, err)
		t.Cleanup(func() { assert.NoError(t, rt.Close()) })
		return rt
	}

	rt := start()
	sess := session.New(session.WithUserMessage("u1"))
	requireNoErrorEvents(t, drainRunStream(t, rt, sess))

	status = "dirty"
	set.tools = append(set.tools, namedTool("write"))
	set.instructions = "Use read and write."
	sess.AddMessage(session.UserMessage("u2"))
	requireNoErrorEvents(t, drainRunStream(t, rt, sess))

	// A new process, with another effort and without the first tool.
	effort = "low"
	set.tools = set.tools[1:]
	loaded, err := openSessionStore(t, dbPath).GetSession(t.Context(), sess.ID)
	require.NoError(t, err)
	rt = start()
	loaded.AddMessage(session.UserMessage("u3"))
	requireNoErrorEvents(t, drainRunStream(t, rt, loaded))

	loaded.AddMessage(session.UserMessage("u4"))
	requireNoErrorEvents(t, drainRunStream(t, rt, loaded))

	requests := server.Requests()
	require.Len(t, requests, 4)
	head, sent := sentPrefix(t, requests[0])
	for i, req := range requests[1:] {
		nextHead, next := sentPrefix(t, req)
		assert.Equal(t, head, nextHead, "request %d keeps system and tools", i+2)
		require.Greater(t, len(next), len(sent))
		assert.Equal(t, sent, next[:len(sent)], "request %d keeps what was sent", i+2)
		sent = next
	}
	assert.Contains(t, requests[1].Raw, "Status: dirty")
	assert.Contains(t, requests[1].Raw, "tool_addition")
	assert.Contains(t, requests[2].Raw, "tool_removal")
	assert.Contains(t, requests[2].Raw, `"output_config":{"effort":"low"}`)
}

func TestCacheStablePrompts_ModelOverridesUserSetting(t *testing.T) {
	server := anthropictest.NewServer(t)
	for _, userSetting := range []bool{false, true} {
		t.Run(fmt.Sprintf("user setting %t", userSetting), func(t *testing.T) {
			promptGuardMode(t, userSetting)
			stable := func(own *bool) bool {
				return cacheStablePrompts(anthropicModel(t, server, latest.ModelConfig{Provider: "anthropic", Model: "claude-opus-5-6", CacheStablePrompts: own}))
			}
			assert.Equal(t, userSetting, stable(nil))
			assert.False(t, stable(new(false)))
			assert.True(t, stable(new(true)))
		})
	}
}

// A provider without native updates gets the changed text as a message, and
// the current tools with the request.
func TestPromptUpdatesFor_OtherProviders(t *testing.T) {
	t.Parallel()
	messages := []chat.Message{
		{Role: chat.MessageRoleSystem, Content: "A", PromptUpdate: &chat.PromptUpdate{Effort: "high"}},
		{Role: chat.MessageRoleUser, Content: "now B", PromptUpdate: &chat.PromptUpdate{ToolsRemoved: []string{"read"}}},
		{Role: chat.MessageRoleUser, PromptUpdate: &chat.PromptUpdate{ToolsAdded: []tools.Tool{namedTool("write")}}},
	}
	assert.Equal(t, []chat.Message{
		{Role: chat.MessageRoleSystem, Content: "A"},
		{Role: chat.MessageRoleUser, Content: "now B"},
	}, promptUpdatesFor(&queueProvider{id: "test/main"}, messages))
	assert.NotNil(t, messages[0].PromptUpdate, "the input is not mutated")
}
