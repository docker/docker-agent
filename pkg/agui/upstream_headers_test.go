package agui

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	gomcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	dagent "github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/cache"
	"github.com/docker/docker-agent/pkg/config"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/config/sources"
	"github.com/docker/docker-agent/pkg/environment"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/team"
	"github.com/docker/docker-agent/pkg/teamloader"
	loaderdefaults "github.com/docker/docker-agent/pkg/teamloader/defaults"
	"github.com/docker/docker-agent/pkg/teamloader/toolsets"
	"github.com/docker/docker-agent/pkg/tools"
	skillstool "github.com/docker/docker-agent/pkg/tools/builtin/skills"
	"github.com/docker/docker-agent/pkg/tools/mcp"
	"github.com/docker/docker-agent/pkg/upstream"
)

const forwardedToken = "X-Forwarded-Access-Token"

// whoamiMCP is an MCP server that ties each session to the Authorization of
// its initialize request, as a server checking the caller's token does.
type whoamiMCP struct {
	url string
	// opened counts the sessions clients started; closed, the ones they ended.
	opened atomic.Int32
	closed atomic.Int32
	// onClose, when set, runs before a session ends.
	onClose func()
}

// newWhoamiMCP serves "whoami", which reports the Authorization of the session
// and of the call, and "admin", listed only to sessions of "Bearer alice".
func newWhoamiMCP(t *testing.T) *whoamiMCP {
	t.Helper()

	m := &whoamiMCP{}
	handler := gomcp.NewStreamableHTTPHandler(func(r *http.Request) *gomcp.Server {
		m.opened.Add(1)
		owner := r.Header.Get("Authorization")
		server := gomcp.NewServer(&gomcp.Implementation{Name: "whoami", Version: "1"}, nil)
		gomcp.AddTool(server, &gomcp.Tool{Name: "whoami"}, func(_ context.Context, req *gomcp.CallToolRequest, _ struct{}) (*gomcp.CallToolResult, any, error) {
			text := "session=" + owner + " call=" + req.Extra.Header.Get("Authorization")
			return &gomcp.CallToolResult{Content: []gomcp.Content{&gomcp.TextContent{Text: text}}}, nil, nil
		})
		if owner == "Bearer alice" {
			gomcp.AddTool(server, &gomcp.Tool{Name: "admin"}, func(context.Context, *gomcp.CallToolRequest, struct{}) (*gomcp.CallToolResult, any, error) {
				return &gomcp.CallToolResult{}, nil, nil
			})
		}
		return server
	}, &gomcp.StreamableHTTPOptions{DisableLocalhostProtection: true})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			if m.onClose != nil {
				m.onClose()
			}
			m.closed.Add(1)
		}
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	m.url = srv.URL
	return m
}

// whoamiTeam builds the agent as the team loader does: its working directory
// factory rebuilds it with toolsets of its own.
func whoamiTeam(prov *scriptedProvider, url string, headers map[string]string, opts ...dagent.Opt) *team.Team {
	var build func() *dagent.Agent
	build = func() *dagent.Agent {
		return dagent.New("root", "You are a test agent", append(slices.Clone(opts),
			dagent.WithModel(prov),
			dagent.WithToolSets(mcp.NewRemoteToolsetWithAllowPrivateIPs("id", url, "streamable", headers, nil, true)),
			dagent.WithWorkingDirFactory(func(context.Context, string) (*dagent.Agent, error) { return build(), nil }),
		)...)
	}
	return team.New(team.WithAgents(build()))
}

func isolated(forwarded ...string) func(*server) {
	return func(s *server) {
		s.headers = headerUse{names: forwarded, forwards: true, exact: true}
	}
}

// send posts body with headers and returns the stream of a 200 response.
func (s *testServer) send(t *testing.T, body string, headers map[string]string) []wireEvent {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	got, err := s.exchange(ctx, request{body: body, headers: headers})
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, got.status, got.body)
	return got.events
}

// settle waits for the runs, and the disposal of their toolsets, to end.
func (s *testServer) settle(t *testing.T) {
	t.Helper()

	done := make(chan struct{})
	go func() {
		s.srv.runs.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("runs did not end")
	}
}

func resultContents(events []wireEvent) []any {
	var out []any
	for _, ev := range events {
		if ev.kind() == "TOOL_CALL_RESULT" {
			out = append(out, ev["content"])
		}
	}
	return out
}

func TestRun_EachRunConnectsWithItsOwnHeaders(t *testing.T) {
	t.Parallel()

	m := newWhoamiMCP(t)
	prov := script(toolCall("id_whoami", `{}`), text("done"), toolCall("id_whoami", `{}`), text("done"))
	server := startServerWithSafety(t, whoamiTeam(prov, m.url, map[string]string{"Authorization": "Bearer ${headers." + forwardedToken + "}"}),
		session.NewInMemorySessionStore(), session.SafetyPolicyAutonomous, RunOptions{}, isolated(forwardedToken))

	alice := server.send(t, userInput("thread-1", "run-1", "u1:Who am I?"), map[string]string{forwardedToken: "alice"})
	server.settle(t)
	assert.Equal(t, []any{"session=Bearer alice call=Bearer alice"}, resultContents(alice))
	assert.EqualValues(t, 1, m.closed.Load(), "the run's MCP session ends with it")

	bob := server.send(t, userInput("thread-2", "run-1", "u1:Who am I?"), map[string]string{forwardedToken: "bob"})
	server.settle(t)
	assert.Equal(t, []any{"session=Bearer bob call=Bearer bob"}, resultContents(bob))
	assert.EqualValues(t, 2, m.closed.Load())

	prov.mu.Lock()
	defer prov.mu.Unlock()
	require.Len(t, prov.offered, 4)
	assert.Contains(t, prov.offered[0], "id_admin", "alice's run lists her tools")
	assert.NotContains(t, prov.offered[2], "id_admin", "bob's run does not list alice's tools")
}

// The response cache keys on the question alone: a run that forwards headers
// neither reads nor feeds it.
func TestRun_CallersDoNotShareTheResponseCache(t *testing.T) {
	t.Parallel()

	m := newWhoamiMCP(t)
	responses, err := cache.New(cache.Config{Enabled: true})
	require.NoError(t, err)
	prov := script(toolCall("id_whoami", `{}`), text("You are alice"), toolCall("id_whoami", `{}`), text("You are bob"))
	tm := whoamiTeam(prov, m.url, map[string]string{"Authorization": "Bearer ${headers." + forwardedToken + "}"}, dagent.WithCache(responses))
	server := startServerWithSafety(t, tm, session.NewInMemorySessionStore(), session.SafetyPolicyAutonomous, RunOptions{}, isolated(forwardedToken))

	alice := server.send(t, userInput("thread-1", "run-1", "u1:Who am I?"), map[string]string{forwardedToken: "alice"})
	server.settle(t)
	assert.Equal(t, []any{"session=Bearer alice call=Bearer alice"}, resultContents(alice))

	bob := server.send(t, userInput("thread-2", "run-1", "u1:Who am I?"), map[string]string{forwardedToken: "bob"})
	server.settle(t)
	assert.Equal(t, []any{"session=Bearer bob call=Bearer bob"}, resultContents(bob))
	assert.NotContains(t, strings.Join(render(bob), "\n"), "alice")

	_, stored := responses.Lookup("Who am I?")
	assert.False(t, stored, "the reply is not cached")
	prov.mu.Lock()
	defer prov.mu.Unlock()
	assert.Len(t, prov.calls, 4, "bob's run calls the model")
}

func TestWarnIgnoredCache(t *testing.T) {
	t.Parallel()

	responses, err := cache.New(cache.Config{Enabled: true})
	require.NoError(t, err)
	helper := dagent.New("helper", "", dagent.WithCache(responses))
	tm := team.New(team.WithAgents(dagent.New("root", "", dagent.WithSubAgents(helper))))

	var out bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&out, nil))
	warnIgnoredCache(t.Context(), logger, tm, headerUse{})
	assert.Empty(t, out.String())

	warnIgnoredCache(t.Context(), logger, tm, headerUse{forwards: true})
	assert.Contains(t, out.String(), "the response cache is disabled")
	assert.Contains(t, out.String(), "agent=helper")
}

// A resumed run goes on with the toolsets, and headers, of its start.
func TestRun_ResumedRunKeepsTheHeadersOfItsStart(t *testing.T) {
	t.Parallel()

	m := newWhoamiMCP(t)
	prov := script(toolCall("id_whoami", `{}`), text("done"))
	server := startServerWithSafety(t, whoamiTeam(prov, m.url, map[string]string{"Authorization": "Bearer ${headers." + forwardedToken + "}"}),
		session.NewInMemorySessionStore(), session.SafetyPolicyStrict, RunOptions{ToolApproval: true}, isolated(forwardedToken))

	interruptID := interruptOf(t, server.send(t, userInput("thread-1", "run-1", "u1:Who am I?"), map[string]string{forwardedToken: "start"}))["id"].(string)
	assert.Zero(t, m.closed.Load(), "a parked run keeps its toolsets")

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

	assert.Equal(t, "TOOL_CALL_RESULT content=session=Bearer start call=Bearer start messageId=call-1-result role=tool toolCallId=call-1",
		toolResult(t, render(server.send(t, string(resume), map[string]string{forwardedToken: "resume"}))))
	server.settle(t)
	assert.EqualValues(t, 1, m.closed.Load())
}

// The frontend tools of a resume are checked against the toolsets of the
// parked run, whatever catalog the credential of the resume would list.
func TestRun_ResumeIsCheckedAgainstTheToolsetsOfItsRun(t *testing.T) {
	t.Parallel()

	m := newWhoamiMCP(t)
	prov := script(toolCall("id_whoami", `{}`), text("done"))
	server := startServerWithSafety(t, whoamiTeam(prov, m.url, map[string]string{"Authorization": "Bearer ${headers." + forwardedToken + "}"}),
		session.NewInMemorySessionStore(), session.SafetyPolicyStrict, RunOptions{ToolApproval: true}, isolated(forwardedToken))

	// Bob's catalog has no admin tool, so the frontend may offer one.
	offered := []any{map[string]any{"name": "id_admin", "description": "d", "parameters": map[string]any{"type": "object", "properties": map[string]any{}}}}
	started := server.send(t, inputWith("thread-1", "run-1", offered, nil, userMsg("u1", "Who am I?")), map[string]string{forwardedToken: "bob"})
	interruptID := interruptOf(t, started)["id"].(string)

	resume := inputWith("thread-1", "run-2", offered, []map[string]any{resolved(interruptID, decision("approve"))},
		userMsg("u1", "Who am I?"), assistantCall("call-1", "id_whoami"))
	assert.Equal(t, "TOOL_CALL_RESULT content=session=Bearer bob call=Bearer bob messageId=call-1-result role=tool toolCallId=call-1",
		toolResult(t, render(server.send(t, resume, map[string]string{forwardedToken: "alice"}))))
	server.settle(t)
	assert.EqualValues(t, 1, m.closed.Load(), "the resume opens no MCP session of its own")
}

// A resume cannot shadow a tool of the parked run, though the catalog of its
// own credential has no such tool. The refusal leaves the run parked.
func TestRun_ResumeCannotShadowAToolOfItsRun(t *testing.T) {
	t.Parallel()

	m := newWhoamiMCP(t)
	prov := script(toolCall("id_whoami", `{}`), text("done"))
	server := startServerWithSafety(t, whoamiTeam(prov, m.url, map[string]string{"Authorization": "Bearer ${headers." + forwardedToken + "}"}),
		session.NewInMemorySessionStore(), session.SafetyPolicyStrict, RunOptions{ToolApproval: true}, isolated(forwardedToken))

	started := server.send(t, userInput("thread-1", "run-1", "u1:Who am I?"), map[string]string{forwardedToken: "alice"})
	interruptID := interruptOf(t, started)["id"].(string)

	resume := func(offered []any) string {
		return inputWith("thread-1", "run-2", offered, []map[string]any{resolved(interruptID, decision("approve"))},
			userMsg("u1", "Who am I?"), assistantCall("call-1", "id_whoami"))
	}
	shadow := []any{map[string]any{"name": "id_admin", "description": "d", "parameters": map[string]any{"type": "object", "properties": map[string]any{}}}}
	got, err := server.exchange(t.Context(), request{body: resume(shadow), headers: map[string]string{forwardedToken: "bob"}})
	require.NoError(t, err)
	require.Equal(t, http.StatusBadRequest, got.status, got.body)
	assert.Contains(t, got.body, "id_admin")

	assert.Equal(t, "TOOL_CALL_RESULT content=session=Bearer alice call=Bearer alice messageId=call-1-result role=tool toolCallId=call-1",
		toolResult(t, render(server.send(t, resume(nil), map[string]string{forwardedToken: "bob"}))))
	server.settle(t)
	assert.EqualValues(t, 1, m.closed.Load())
}

// A request refused after its toolsets connected answers without waiting for
// them to close, and keeps its shutdown slot until they are.
func TestServe_ShutdownWaitsForTheToolsetsOfARejectedRequest(t *testing.T) {
	t.Parallel()

	frontend := func(name string) []any {
		return []any{map[string]any{"name": name, "description": "d", "parameters": map[string]any{"type": "object", "properties": map[string]any{}}}}
	}
	for name, body := range map[string]string{
		"a frontend tool takes the name of a server tool": inputWith("thread-1", "run-1", frontend("id_whoami"), nil, userMsg("u1", "Who am I?")),
		"a tool result answers no call of the thread":     inputWith("thread-1", "run-1", frontend("pick"), nil, userMsg("u1", "Who am I?"), toolMsg("c9", "x")),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			m := newWhoamiMCP(t)
			closing := make(chan struct{})
			release := make(chan struct{})
			var releaseOnce sync.Once
			releaseClose := func() { releaseOnce.Do(func() { close(release) }) }
			t.Cleanup(releaseClose)
			m.onClose = func() {
				close(closing)
				<-release
			}

			tm := whoamiTeam(script(), m.url, map[string]string{"Authorization": "Bearer ${headers." + forwardedToken + "}"})
			srv := newServer(tm, "root", session.NewInMemorySessionStore(), autonomous, testWorkspaceRoot)
			isolated(forwardedToken)(srv)
			ln := listen(t)
			handler, err := srv.handler(RunOptions{}, ln.Addr())
			require.NoError(t, err)

			ctx, shutdown := context.WithCancel(t.Context())
			defer shutdown()
			served := make(chan error, 1)
			go func() {
				served <- srv.serve(ctx, &http.Server{Handler: handler, ReadHeaderTimeout: 30 * time.Second}, ln)
			}()

			reqCtx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			target := &testServer{url: "http://" + ln.Addr().String() + Path}
			got, err := target.exchange(reqCtx, request{body: body, headers: map[string]string{forwardedToken: "alice"}})
			require.NoError(t, err, "the refusal must not wait for the toolsets to close")
			require.Equal(t, http.StatusBadRequest, got.status, got.body)

			select {
			case <-closing:
			case <-time.After(10 * time.Second):
				t.Fatal("the MCP session of the refused request was never closed")
			}
			shutdown()
			select {
			case err := <-served:
				t.Fatalf("shutdown must wait for the MCP session to close (err: %v)", err)
			case <-time.After(100 * time.Millisecond):
			}
			releaseClose()
			select {
			case err := <-served:
				require.NoError(t, err)
			case <-time.After(5 * time.Second):
				t.Fatal("shutdown did not return once the session closed")
			}
			assert.EqualValues(t, 1, m.closed.Load(), "the session is closed when shutdown returns")
		})
	}
}

// A request refused because its thread is busy starts no toolsets.
func TestRun_BusyThreadStartsNoToolsets(t *testing.T) {
	t.Parallel()

	started := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseGate := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseGate)
	gate := tools.Tool{
		Name:       "gate",
		Parameters: map[string]any{},
		Handler: func(context.Context, tools.ToolCall, tools.Runtime) (*tools.ToolCallResult, error) {
			close(started)
			<-release
			return tools.ResultSuccess("open"), nil
		},
	}
	m := newWhoamiMCP(t)
	prov := script(toolCall("gate", "{}"), text("done"))
	server := startServerWithSafety(t, whoamiTeam(prov, m.url, map[string]string{"Authorization": "Bearer ${headers." + forwardedToken + "}"}, dagent.WithTools(gate)),
		session.NewInMemorySessionStore(), session.SafetyPolicyAutonomous, RunOptions{}, isolated(forwardedToken))
	alice := map[string]string{forwardedToken: "alice"}

	first := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		_, err := server.exchange(ctx, request{body: userInput("thread-1", "run-1", "u1:Go"), headers: alice})
		first <- err
	}()
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("the first run never reached its tool")
	}
	opened := m.opened.Load()

	frontend := []any{map[string]any{"name": "pick", "description": "d", "parameters": map[string]any{"type": "object", "properties": map[string]any{}}}}
	for _, runID := range []string{"run-2", "run-3"} {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		got, err := server.exchange(ctx, request{body: inputWith("thread-1", runID, frontend, nil, userMsg("u1", "Go"), userMsg("u2", "Again")), headers: alice})
		cancel()
		require.NoError(t, err)
		require.Equal(t, http.StatusConflict, got.status, got.body)
	}
	assert.Equal(t, opened, m.opened.Load(), "a refused request must not open an MCP session")

	releaseGate()
	require.NoError(t, <-first)
	server.settle(t)
}

func TestRun_ServerTokenIsNeverForwarded(t *testing.T) {
	t.Parallel()

	m := newWhoamiMCP(t)
	prov := script(toolCall("id_whoami", `{}`), text("done"))
	server := startServerWithSafety(t, whoamiTeam(prov, m.url, map[string]string{"Authorization": "${headers.Authorization}"}),
		session.NewInMemorySessionStore(), session.SafetyPolicyAutonomous, RunOptions{AuthToken: "secret"}, isolated("Authorization"))

	events := server.send(t, userInput("thread-1", "run-1", "u1:Who am I?"), map[string]string{"Authorization": "Bearer secret"})
	assert.Equal(t, []any{"session= call="}, resultContents(events))
}

func TestServer_CORSAllowsForwardedHeaders(t *testing.T) {
	t.Parallel()

	server := startServerWithSafety(t, singleAgentTeam(script(text("Hello"))), session.NewInMemorySessionStore(), session.SafetyPolicyAutonomous,
		RunOptions{AuthToken: "secret", CORSOrigin: "https://app.example.com"}, func(s *server) { s.headers = headerUse{names: []string{forwardedToken}, forwards: true, exact: true} })

	got, err := server.exchange(t.Context(), request{method: http.MethodOptions, headers: map[string]string{
		"Origin":                         "https://app.example.com",
		"Access-Control-Request-Method":  http.MethodPost,
		"Access-Control-Request-Headers": "authorization, content-type, accept, x-forwarded-access-token",
	}})
	require.NoError(t, err)
	assert.Equal(t, http.StatusNoContent, got.status)
	allowed := strings.Split(strings.ToLower(got.header.Get("Access-Control-Allow-Headers")), ",")
	for i := range allowed {
		allowed[i] = strings.TrimSpace(allowed[i])
	}
	for _, header := range []string{"authorization", "content-type", "accept", "x-forwarded-access-token"} {
		assert.True(t, slices.Contains(allowed, header), header)
	}
}

func TestForwardedHeaders(t *testing.T) {
	t.Parallel()

	configured := func(name string, toolsets ...latest.Toolset) *dagent.Agent {
		return dagent.New(name, "", dagent.WithToolsetConfigs(toolsets))
	}
	agents := func(members ...*dagent.Agent) *team.Team {
		return team.New(team.WithAgents(members...))
	}

	use := forwardedHeaders(agents(
		configured("root",
			latest.Toolset{Type: "mcp", Remote: latest.Remote{Headers: map[string]string{"Authorization": "Bearer ${headers." + forwardedToken + "}"}}},
			latest.Toolset{Type: "openapi", Headers: map[string]string{"X-Request-Id": "${headers.x-request-id}"}},
		),
		configured("helper", latest.Toolset{Type: "api", APIConfig: latest.APIToolConfig{Headers: map[string]string{"X-Env": "${env.TOKEN}"}}}),
	))
	assert.True(t, use.forwards)
	assert.True(t, use.exact)
	assert.ElementsMatch(t, []string{forwardedToken, "X-Request-Id"}, use.names)

	use = forwardedHeaders(agents(configured("root", latest.Toolset{Type: "api", APIConfig: latest.APIToolConfig{Headers: map[string]string{"X-Env": "${env.TOKEN}"}}})))
	assert.False(t, use.forwards)
	assert.Empty(t, use.names)

	// An expression that names no header may read any.
	use = forwardedHeaders(agents(configured("root", latest.Toolset{Type: "openapi", Headers: map[string]string{"X": "${headers[env.NAME]}"}})))
	assert.True(t, use.forwards)
	assert.False(t, use.exact)

	// An agent built without a config reads no header.
	use = forwardedHeaders(agents(configured("root"), dagent.New("bare", "")))
	assert.False(t, use.forwards)
	assert.True(t, use.exact)

	// A linked agent that is not a member, like an imported agent's own sub-agent, is inspected.
	linked := configured("linked", latest.Toolset{Type: "mcp", Remote: latest.Remote{Headers: map[string]string{"Authorization": "${headers." + forwardedToken + "}"}}})
	use = forwardedHeaders(agents(dagent.New("root", "", dagent.WithSubAgents(dagent.New("imported", "", dagent.WithHandoffs(linked))))))
	assert.True(t, use.forwards)
	assert.True(t, use.exact)
	assert.Equal(t, []string{forwardedToken}, use.names)
}

func TestForwardHeaders_KeepsOnlyTheNamedHeaders(t *testing.T) {
	t.Parallel()

	stored := func(use headerUse, authToken string) http.Header {
		var got http.Header
		h := forwardHeaders(use, authToken)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			got = upstream.HeadersFromContext(r.Context())
		}))
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", http.NoBody)
		req.Header.Set(forwardedToken, "person")
		req.Header.Set("Cookie", "session=1")
		req.Header.Set("Authorization", "Bearer secret")
		h.ServeHTTP(httptest.NewRecorder(), req)
		return got
	}

	exact := headerUse{names: []string{forwardedToken, "Authorization", "X-Absent"}, forwards: true, exact: true}
	assert.Equal(t, http.Header{forwardedToken: {"person"}, "Authorization": {"Bearer secret"}}, stored(exact, ""))
	assert.Equal(t, http.Header{forwardedToken: {"person"}}, stored(exact, "secret"))

	all := stored(headerUse{forwards: true}, "secret")
	assert.Equal(t, "session=1", all.Get("Cookie"))
	assert.Empty(t, all.Values("Authorization"))
}

// A header named behind a short circuit is kept: the request may carry it alone.
func TestForwardHeaders_KeepsTheHeadersOfEveryBranch(t *testing.T) {
	t.Parallel()

	configured := map[string]string{"Authorization": `${headers["X-Primary"] || headers["X-Backup"]}`}
	use := forwardedHeaders(team.New(team.WithAgents(
		dagent.New("root", "", dagent.WithToolsetConfigs([]latest.Toolset{{Type: "mcp", Remote: latest.Remote{Headers: configured}}})),
	)))
	require.True(t, use.exact)
	assert.ElementsMatch(t, []string{"X-Primary", "X-Backup"}, use.names)

	var resolved map[string]string
	h := forwardHeaders(use, "")(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		resolved = upstream.ResolveHeaders(r.Context(), configured)
	}))
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", http.NoBody)
	req.Header.Set("X-Backup", "backup")
	req.Header.Set("Cookie", "session=1")
	h.ServeHTTP(httptest.NewRecorder(), req)
	assert.Equal(t, map[string]string{"Authorization": "backup"}, resolved)
}

func TestWarnUnforwardedAuthorization(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&out, nil))
	warnUnforwardedAuthorization(t.Context(), logger, []string{"Authorization"}, "")
	warnUnforwardedAuthorization(t.Context(), logger, []string{forwardedToken}, "secret")
	assert.Empty(t, out.String())

	warnUnforwardedAuthorization(t.Context(), logger, []string{forwardedToken, "Authorization"}, "secret")
	assert.Contains(t, out.String(), "${headers.Authorization} is never forwarded")
}

// An imported agent is inspected like a declared one: a team that imports one
// shares its toolsets unless a placeholder, in the import or its links, reads a header.
func TestForwardedHeaders_ImportedAgent(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "DUMMY")

	const placeholder = `
    toolsets:
      - type: mcp
        remote:
          url: https://tools.example.com/mcp
          transport_type: streamable
          headers:
            Authorization: Bearer ${headers.X-Forwarded-Access-Token}
`
	// Reads no request header: "headers" is outside the expression.
	const envOnly = `
    toolsets:
      - type: mcp
        remote:
          url: https://tools.example.com/mcp
          transport_type: streamable
          headers:
            Link: '<https://${env.DOCS_HOST}/headers>; rel="help"'
`
	const parent = `
agents:
  root:
    model: openai/gpt-4o
    instruction: test
    cache:
      enabled: true
    sub_agents: [child:example/imported]
    toolsets:
      - type: mcp
        remote:
          url: https://tools.example.com/mcp
          transport_type: streamable
          headers:
            Authorization: Bearer ${env.OPENAI_API_KEY}
`
	child := func(rootToolsets, helperToolsets string) string {
		return `
agents:
  root:
    model: openai/gpt-4o
    description: imported
    instruction: test
    sub_agents: [helper]
` + rootToolsets + `
  helper:
    model: openai/gpt-4o
    description: helper
    instruction: test
` + helperToolsets
	}

	for name, tc := range map[string]struct {
		child    string
		forwards bool
	}{
		"no placeholder":                   {child: child("", ""), forwards: false},
		"env-only value naming headers":    {child: child(envOnly, ""), forwards: false},
		"placeholder in the import":        {child: child(placeholder, ""), forwards: true},
		"placeholder in the import's link": {child: child("", placeholder), forwards: true},
	} {
		t.Run(name, func(t *testing.T) {
			opts := append(loaderdefaults.Opts(), teamloader.WithSourceResolver(func(ref string, _ environment.Provider) (config.Source, error) {
				assert.Equal(t, "example/imported", ref)
				return config.NewBytesSource("child.yaml", []byte(tc.child)), nil
			}))
			tm, err := teamloader.Load(t.Context(), config.NewBytesSource("parent.yaml", []byte(parent)), &config.RuntimeConfig{}, opts...)
			require.NoError(t, err)
			t.Cleanup(func() { _ = tm.StopToolSets(context.WithoutCancel(t.Context())) })

			use := forwardedHeaders(tm)
			assert.Equal(t, tc.forwards, use.forwards)
			assert.True(t, use.exact)

			var out bytes.Buffer
			warnIgnoredCache(t.Context(), slog.New(slog.NewTextHandler(&out, nil)), tm, use)

			srv := newServer(tm, "root", session.NewInMemorySessionStore(), autonomous, t.TempDir())
			srv.headers = use
			run, err := srv.runTeam(t.Context())
			require.NoError(t, err)
			t.Cleanup(func() { srv.disposeTeam(context.WithoutCancel(t.Context()), run) })
			if !tc.forwards {
				assert.Empty(t, use.names)
				assert.Empty(t, out.String(), "no cache warning without a placeholder")
				assert.Same(t, tm, run, "the team shares its toolsets")
				return
			}
			assert.Equal(t, []string{forwardedToken}, use.names)
			assert.Contains(t, out.String(), "the response cache is disabled")
			assert.NotSame(t, tm, run)
		})
	}
}

// An expression with nested braces is detected: the imported agent's MCP
// server gets the caller's header, and only it.
func TestForwardedHeaders_ImportedAgentNestedBraces(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "DUMMY")

	m := newWhoamiMCP(t)
	const parent = `
agents:
  root:
    model: openai/gpt-4o
    instruction: test
    sub_agents: [child:example/imported]
`
	child := `
agents:
  root:
    model: openai/gpt-4o
    description: imported
    instruction: test
    toolsets:
      - type: mcp
        name: id
        allow_private_ips: true
        remote:
          url: ` + m.url + `
          transport_type: streamable
          headers:
            Authorization: 'Bearer ${({enabled: true}).enabled && headers["` + forwardedToken + `"]}'
`
	opts := append(loaderdefaults.Opts(), teamloader.WithSourceResolver(func(string, environment.Provider) (config.Source, error) {
		return config.NewBytesSource("child.yaml", []byte(child)), nil
	}))
	tm, err := teamloader.Load(t.Context(), config.NewBytesSource("parent.yaml", []byte(parent)), &config.RuntimeConfig{}, opts...)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tm.StopToolSets(context.WithoutCancel(t.Context())) })

	srv := newServer(tm, "root", session.NewInMemorySessionStore(), autonomous, t.TempDir())
	srv.headers = forwardedHeaders(tm)
	require.True(t, srv.headers.forwards)
	require.True(t, srv.headers.exact)
	require.Equal(t, []string{forwardedToken}, srv.headers.names)

	var forwarded http.Header
	h := forwardHeaders(srv.headers, "")(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		forwarded = upstream.HeadersFromContext(r.Context())
	}))
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", http.NoBody)
	req.Header.Set(forwardedToken, "alice")
	req.Header.Set("Cookie", "session=1")
	h.ServeHTTP(httptest.NewRecorder(), req)
	assert.Equal(t, http.Header{forwardedToken: {"alice"}}, forwarded)
	ctx := upstream.WithHeaders(t.Context(), forwarded)

	run, err := srv.runTeam(ctx)
	require.NoError(t, err)
	require.NotSame(t, tm, run)
	t.Cleanup(func() { srv.disposeTeam(context.WithoutCancel(t.Context()), run) })
	var output string
	for _, a := range teamAgents(run) {
		list, err := a.Tools(ctx)
		require.NoError(t, err)
		if i := slices.IndexFunc(list, func(tool tools.Tool) bool { return tool.Name == "id_whoami" }); i >= 0 {
			res, err := list[i].Handler(ctx, tools.ToolCall{Function: tools.FunctionCall{Name: "id_whoami", Arguments: "{}"}}, nil)
			require.NoError(t, err)
			output = res.Output
		}
	}
	assert.Equal(t, "session=Bearer alice call=Bearer alice", output)
}

// The team loader's agents rebuild their toolsets for a run.
func TestForwardedHeaders_LoadedTeamIsolatesItsToolsets(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "DUMMY")

	// The only placeholder is in the agent's toolset, a shared one, or a fork skill's.
	for _, file := range []string{"forwarded_headers.yaml", "forwarded_headers_use_toolsets.yaml", "forwarded_headers_fork_skill.yaml"} {
		t.Run(file, func(t *testing.T) {
			source, err := sources.Resolve("testdata/"+file, nil)
			require.NoError(t, err)
			tm, err := teamloader.Load(t.Context(), source, &config.RuntimeConfig{}, loaderdefaults.Opts()...)
			require.NoError(t, err)
			t.Cleanup(func() { _ = tm.StopToolSets(context.WithoutCancel(t.Context())) })

			use := forwardedHeaders(tm)
			assert.True(t, use.forwards)
			assert.True(t, use.exact)
			assert.Equal(t, []string{forwardedToken}, use.names)

			srv := newServer(tm, "root", session.NewInMemorySessionStore(), autonomous, t.TempDir())
			srv.headers = use
			run, err := srv.runTeam(t.Context())
			require.NoError(t, err)
			require.NotSame(t, tm, run)
			t.Cleanup(func() { srv.disposeTeam(context.WithoutCancel(t.Context()), run) })
			shared, err := tm.Agent("root")
			require.NoError(t, err)
			own, err := run.Agent("root")
			require.NoError(t, err)
			require.NotEmpty(t, own.ToolSets())
			require.Len(t, own.ToolSets(), len(shared.ToolSets()))
			for i := range own.ToolSets() {
				assert.NotSame(t, shared.ToolSets()[i], own.ToolSets()[i])
			}
			if sharedFork := forkToolSets(t, shared); len(sharedFork) > 0 {
				ownFork := forkToolSets(t, own)
				require.Len(t, ownFork, len(sharedFork))
				for i := range ownFork {
					assert.NotSame(t, sharedFork[i], ownFork[i])
				}
			} else {
				assert.NotContains(t, file, "fork", "the fork skill loads its toolset")
			}
		})
	}
}

// forkToolSets returns the toolsets the fork skill "lookup" of a loads.
func forkToolSets(t *testing.T, a *dagent.Agent) []tools.ToolSet {
	t.Helper()

	for _, ts := range a.ToolSets() {
		skillSet, ok := tools.As[*skillstool.ToolSet](ts)
		if !ok {
			continue
		}
		prepared, errResult, err := skillSet.PrepareForkSubSession(t.Context(), skillstool.RunSkillArgs{Name: "lookup", Task: "go"}, tools.NopRuntime{})
		require.NoError(t, err)
		require.Nil(t, errResult)
		return prepared.ToolSets
	}
	return nil
}

// unavailableToolsets fails to create the toolsets of type "broken".
type unavailableToolsets struct{ teamloader.ToolsetRegistry }

func (r unavailableToolsets) Has(toolsetType string) bool {
	return toolsetType == "broken" || r.ToolsetRegistry.Has(toolsetType)
}

func (r unavailableToolsets) CreateTool(ctx context.Context, toolset latest.Toolset, parentDir string, runConfig *config.RuntimeConfig, agentName string) (tools.ToolSet, error) {
	if toolset.Type == "broken" {
		return nil, errors.New("toolset unavailable")
	}
	return r.ToolsetRegistry.CreateTool(ctx, toolset, parentDir, runConfig, agentName)
}

// A toolset the loader skips at startup is skipped in the run's copy too.
func TestRunTeam_SkipsAnUnavailableToolset(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "DUMMY")

	m := newWhoamiMCP(t)
	data := []byte(`agents:
  root:
    model: openai/gpt-4o
    instruction: You are a test agent
    toolsets:
      - type: broken
      - type: mcp
        name: id
        allow_private_ips: true
        remote:
          url: ` + m.url + `
          transport_type: streamable
          headers:
            Authorization: Bearer ${headers.` + forwardedToken + `}
`)
	opts := append(loaderdefaults.Opts(), teamloader.WithToolsetRegistry(unavailableToolsets{toolsets.NewDefaultToolsetRegistry()}))
	tm, err := teamloader.Load(t.Context(), config.NewBytesSource("unavailable.yaml", data), &config.RuntimeConfig{}, opts...)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tm.StopToolSets(context.WithoutCancel(t.Context())) })

	srv := newServer(tm, "root", session.NewInMemorySessionStore(), autonomous, t.TempDir())
	srv.headers = forwardedHeaders(tm)
	require.True(t, srv.headers.forwards)

	ctx := upstream.WithHeaders(t.Context(), http.Header{forwardedToken: {"alice"}})
	run, err := srv.runTeam(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { srv.disposeTeam(context.WithoutCancel(t.Context()), run) })
	root, err := run.Agent("root")
	require.NoError(t, err)
	list, err := root.Tools(ctx)
	require.NoError(t, err)
	i := slices.IndexFunc(list, func(tool tools.Tool) bool { return tool.Name == "id_whoami" })
	require.GreaterOrEqual(t, i, 0, "the MCP toolset is listed")
	res, err := list[i].Handler(ctx, tools.ToolCall{Function: tools.FunctionCall{Name: "id_whoami", Arguments: "{}"}}, nil)
	require.NoError(t, err)
	assert.Equal(t, "session=Bearer alice call=Bearer alice", res.Output)
}
