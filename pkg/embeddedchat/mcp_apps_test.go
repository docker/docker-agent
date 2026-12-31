//go:build !js

package embeddedchat

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/internal/portcullistest"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/team"
	"github.com/docker/docker-agent/pkg/tools"
	mcptools "github.com/docker/docker-agent/pkg/tools/mcp"
)

func TestMCPApps(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	const uri = "ui://board/view.html"
	const mime = "text/html;profile=mcp-app"
	backend := mcp.NewServer(&mcp.Implementation{Name: "board", Version: "1"}, nil)
	backend.AddResource(&mcp.Resource{Name: "board", URI: uri, MIMEType: mime}, func(context.Context, *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{URI: uri, MIMEType: mime, Text: "<!doctype html><button>Refresh</button>"}}}, nil
	})
	var refreshArgs json.RawMessage
	for name, ui := range map[string]map[string]any{
		"show":    {"resourceUri": uri},
		"refresh": {"visibility": []string{"app"}},
	} {
		tool := &mcp.Tool{Name: name, Meta: mcp.Meta{"ui": ui}, InputSchema: map[string]any{"type": "object"}}
		backend.AddTool(tool, func(_ context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			assert.Equal(t, map[string]any{"mimeTypes": []any{mime}}, req.ClientCapabilities().Extensions["io.modelcontextprotocol/ui"])
			if name == "refresh" {
				refreshArgs = slices.Clone(req.Params.Arguments)
			}
			return &mcp.CallToolResult{
				Meta:              mcp.Meta{"private": "view-only"},
				Content:           []mcp.Content{&mcp.TextContent{Text: name}},
				StructuredContent: map[string]any{"action": name},
			}, nil
		})
	}
	server := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return backend }, nil))
	defer server.Close()
	set := mcptools.NewRemoteToolsetWithAllowPrivateIPs("demo", server.URL, "streamable", nil, nil, true)
	root := agent.New("root", "Show the board.", agent.WithModel(&appModel{t: t}), agent.WithRedactSecrets(true), agent.WithToolSets(set))
	tm := team.New(team.WithAgents(root))
	defer func() { require.NoError(t, tm.Dispose(ctx)) }()
	s, err := New(ctx, Config{Team: tm, MCPApps: true, SessionOptions: []session.Opt{session.WithSafetyPolicy(session.SafetyPolicyStrict)}})
	require.NoError(t, err)
	defer func() { require.NoError(t, s.Close()) }()
	var confirmed []string
	var app *runtime.MCPAppEvent
	var reply *runtime.MCPAppResultEvent
	drain := func(events <-chan Event, err error) {
		require.NoError(t, err)
		for ev := range events {
			require.NoError(t, ev.Err)
			switch {
			case ev.Tool != nil && ev.Tool.NeedsConfirmation:
				confirmed = append(confirmed, ev.Tool.Call.Function.Name)
				require.NoError(t, s.Confirm(ctx, runtime.ResumeApprove()))
			case ev.App != nil:
				app = ev.App
			case ev.AppResult != nil:
				reply = ev.AppResult
			}
		}
	}
	drain(s.Send(ctx, "Show my board"))
	require.NotNil(t, app)
	assert.Equal(t, "call_board", app.ToolCallID)
	assert.Equal(t, uri, app.ResourceURI)
	assert.Contains(t, string(app.Result), "view-only")
	page, err := s.ReadMCPApp(ctx, app.AppID)
	require.NoError(t, err)
	assert.Contains(t, page.Contents[0].Text, "Refresh")
	before := s.Conversation().MessageCount()
	secret := portcullistest.FakeGitHubPAT("cxLeRrvbJfmYdUtr70xnNE3Q7Gvli4")
	drain(s.CallMCPAppTool(ctx, app.AppID, "refresh", map[string]any{
		"id":       json.Number("9007199254740993"),
		"overflow": json.Number("1e400"),
		"note":     "token " + secret,
		"nested":   map[string]any{"snowflake": json.Number("1234567890123456789")},
	}))
	require.NotNil(t, reply)
	assert.Contains(t, string(reply.Result), `"structuredContent":{"action":"refresh"}`)
	assert.Equal(t, []string{"demo_show", "demo_refresh"}, confirmed)
	assert.Equal(t, before, s.Conversation().MessageCount())

	var got map[string]any
	dec := json.NewDecoder(bytes.NewReader(refreshArgs))
	dec.UseNumber()
	require.NoError(t, dec.Decode(&got))
	assert.Equal(t, json.Number("9007199254740993"), got["id"])
	assert.Equal(t, json.Number("1e400"), got["overflow"])
	assert.NotContains(t, got["note"], secret)
	nested, ok := got["nested"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, json.Number("1234567890123456789"), nested["snowflake"])
}

type appModel struct {
	stubProvider

	t      *testing.T
	called bool
}

func (m *appModel) CreateChatCompletionStream(_ context.Context, messages []chat.Message, available []tools.Tool) (chat.MessageStream, error) {
	for _, tool := range available {
		assert.NotEqual(m.t, "demo_refresh", tool.Name)
	}
	history, err := json.Marshal(messages)
	if err != nil {
		return nil, err
	}
	assert.NotContains(m.t, string(history), "view-only")
	if m.called {
		return &appStream{chat.MessageStreamChoice{Delta: chat.MessageDelta{Content: "Ready"}, FinishReason: chat.FinishReasonStop}}, nil
	}
	m.called = true
	call := tools.ToolCall{ID: "call_board", Type: "function", Function: tools.FunctionCall{Name: "demo_show", Arguments: `{}`}}
	return &appStream{chat.MessageStreamChoice{Delta: chat.MessageDelta{ToolCalls: []tools.ToolCall{call}}, FinishReason: chat.FinishReasonToolCalls}}, nil
}

type appStream struct{ choice chat.MessageStreamChoice }

func (s *appStream) Recv() (chat.MessageStreamResponse, error) {
	if s.choice.FinishReason == "" {
		return chat.MessageStreamResponse{}, io.EOF
	}
	response := chat.MessageStreamResponse{Choices: []chat.MessageStreamChoice{s.choice}}
	s.choice = chat.MessageStreamChoice{}
	return response, nil
}

func (*appStream) Close() {}
