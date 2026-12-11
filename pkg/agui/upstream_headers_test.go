package agui

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	gomcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	dagent "github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tools/mcp"
)

// whoamiMCPServer serves a "whoami" tool that returns the Authorization header
// of the tools/call request it answers.
func whoamiMCPServer(t *testing.T) string {
	t.Helper()

	handler := gomcp.NewStreamableHTTPHandler(func(r *http.Request) *gomcp.Server {
		server := gomcp.NewServer(&gomcp.Implementation{Name: "whoami", Version: "1"}, nil)
		gomcp.AddTool(server, &gomcp.Tool{Name: "whoami"}, func(_ context.Context, req *gomcp.CallToolRequest, _ struct{}) (*gomcp.CallToolResult, any, error) {
			return &gomcp.CallToolResult{Content: []gomcp.Content{&gomcp.TextContent{Text: req.Extra.Header.Get("Authorization")}}}, nil, nil
		})
		return server
	}, &gomcp.StreamableHTTPOptions{DisableLocalhostProtection: true})
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return srv.URL
}

func TestRun_ForwardsRequestHeadersToToolsets(t *testing.T) {
	t.Parallel()

	toolset := mcp.NewRemoteToolsetWithAllowPrivateIPs("id", whoamiMCPServer(t), "streamable",
		map[string]string{"Authorization": "Bearer ${headers.X-Forwarded-Access-Token}"}, nil, true)
	prov := script(toolCall("id_whoami", `{}`), text("done"), toolCall("id_whoami", `{}`), text("done"))
	server := startServer(t, singleAgentTeam(prov, dagent.WithToolSets(toolset)), session.NewInMemorySessionStore(), RunOptions{})

	for thread, token := range map[string]string{"thread-1": "alice-token", "thread-2": "bob-token"} {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		got, err := server.exchange(ctx, request{
			body:    userInput(thread, "run-1", "u1:Who am I?"),
			headers: map[string]string{"X-Forwarded-Access-Token": token},
		})
		cancel()
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, got.status, got.body)

		var results []any
		for _, ev := range got.events {
			if ev.kind() == "TOOL_CALL_RESULT" {
				results = append(results, ev["content"])
			}
		}
		assert.Equal(t, []any{"Bearer " + token}, results, thread)
	}
}

// A resumed run goes on with the headers of the request that started it.
func TestRun_ResumedRunKeepsTheHeadersOfItsStart(t *testing.T) {
	t.Parallel()

	toolset := mcp.NewRemoteToolsetWithAllowPrivateIPs("id", whoamiMCPServer(t), "streamable",
		map[string]string{"Authorization": "Bearer ${headers.X-Forwarded-Access-Token}"}, nil, true)
	prov := script(toolCall("id_whoami", `{}`), text("done"))
	server := startServerWithSafety(t, singleAgentTeam(prov, dagent.WithToolSets(toolset)), session.NewInMemorySessionStore(),
		session.SafetyPolicyStrict, RunOptions{ToolApproval: true})

	send := func(body, token string) []wireEvent {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		got, err := server.exchange(ctx, request{body: body, headers: map[string]string{"X-Forwarded-Access-Token": token}})
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, got.status, got.body)
		return got.events
	}

	interruptID := interruptOf(t, send(userInput("thread-1", "run-1", "u1:Who am I?"), "start-token"))["id"].(string)
	resume, err := json.Marshal(map[string]any{
		"threadId": "thread-1",
		"runId":    "run-2",
		"messages": []map[string]any{
			{"id": "u1", "role": "user", "content": "Who am I?"},
			{"id": "a1", "role": "assistant", "toolCalls": []map[string]any{{
				"id": "call-1", "type": "function", "function": map[string]any{"name": "id_whoami", "arguments": "{}"},
			}}},
		},
		"resume": []map[string]any{resolved(interruptID, decision("approve"))},
	})
	require.NoError(t, err)

	assert.Equal(t, "TOOL_CALL_RESULT content=Bearer start-token messageId=call-1-result role=tool toolCallId=call-1",
		toolResult(t, render(send(string(resume), "resume-token"))))
}
