package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
)

type appRuntime struct{ fakeRuntime }

func (*appRuntime) RunStream(context.Context, *session.Session) <-chan runtime.Event {
	stream := make(chan runtime.Event, 1)
	stream <- &runtime.MCPAppEvent{Type: "mcp_app", AppID: "board", ToolCallID: "show-1"}
	close(stream)
	return stream
}

func (*appRuntime) ReadMCPApp(_ context.Context, _ *session.Session, id string) (*mcp.ReadResourceResult, error) {
	return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{URI: "ui://" + id, Text: "<button>Refresh</button>"}}}, nil
}

func (*appRuntime) CallMCPAppTool(_ context.Context, _ *session.Session, id, name string, args map[string]any) (<-chan runtime.Event, error) {
	result, err := json.Marshal(map[string]any{"app": id, "name": name, "args": args})
	if err != nil {
		return nil, err
	}
	stream := make(chan runtime.Event, 1)
	stream <- &runtime.MCPAppResultEvent{Type: "mcp_app_result", ToolCallID: "refresh-1", Result: result}
	close(stream)
	return stream, nil
}

func TestMCPAppsAPI(t *testing.T) {
	t.Parallel()
	sess := session.New()
	sm := newTestSessionManager(t, sess, &appRuntime{})
	WithMCPApps(true)(sm)
	rs, ok := sm.runtimeSessions.Load(sess.ID)
	require.True(t, ok)
	rs.mcpApps = true
	srv := NewWithManager(sm, "")
	request := func(method, path, body string, apps bool) string {
		req := httptest.NewRequestWithContext(t.Context(), method, "/api/sessions/"+sess.ID+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if apps {
			req.Header.Set("X-MCP-Apps", "1")
		}
		rec := httptest.NewRecorder()
		srv.e.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		return rec.Body.String()
	}
	const prompt = `{"messages":[{"role":"user","content":"show"}]}`
	assert.NotContains(t, request(http.MethodPost, "/agent/demo", prompt, false), `"mcp_app"`)
	assert.Contains(t, request(http.MethodPost, "/agent/demo", prompt, true), `"app_id":"board"`)
	assert.Contains(t, request(http.MethodGet, "/mcp-apps/board/resource", "", false), `"uri":"ui://board"`)
	stream := request(http.MethodPost, "/mcp-apps/board/tools/call", `{"name":"refresh","arguments":{"id":7}}`, false)
	assert.Contains(t, stream, `"type":"mcp_app_result"`)
	assert.Contains(t, stream, `"result":{"app":"board","args":{"id":7},"name":"refresh"}`)
}

func TestCallMCPAppToolPreservesLargeIntegers(t *testing.T) {
	t.Parallel()
	sess := session.New()
	sm := newTestSessionManager(t, sess, &appRuntime{})
	WithMCPApps(true)(sm)
	rs, ok := sm.runtimeSessions.Load(sess.ID)
	require.True(t, ok)
	rs.mcpApps = true
	srv := NewWithManager(sm, "")

	call := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/sessions/"+sess.ID+"/mcp-apps/board/tools/call", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.e.ServeHTTP(rec, req)
		return rec
	}

	rec := call(`{"name":"refresh","arguments":{"id":9007199254740993,"nested":{"snowflake":1234567890123456789,"ids":[9007199254740995]},"optional":null}}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), `"id":9007199254740993`)
	assert.Contains(t, rec.Body.String(), `"snowflake":1234567890123456789`)
	assert.Contains(t, rec.Body.String(), `"ids":[9007199254740995]`)
	assert.Contains(t, rec.Body.String(), `"optional":null`)

	omitted := call(`{"name":"refresh"}`)
	require.Equal(t, http.StatusOK, omitted.Code, omitted.Body.String())
	assert.Contains(t, omitted.Body.String(), `"args":null`)

	invalid := call(`{"name":"refresh","arguments":"not-an-object"}`)
	assert.Equal(t, http.StatusBadRequest, invalid.Code)
}
