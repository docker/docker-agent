package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	gomcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/tools"
	"github.com/docker/docker-agent/pkg/tools/lifecycle"
)

func TestHTTPEventSubscriptions(t *testing.T) {
	t.Parallel()
	for _, owned := range []bool{false, true} {
		t.Run(fmt.Sprintf("sessionOwned=%t", owned), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			var active atomic.Int32
			var headersOK atomic.Bool
			headersOK.Store(true)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req struct {
					ID     json.RawMessage `json:"id"`
					Method string          `json:"method"`
					Params json.RawMessage `json:"params"`
				}
				if json.NewDecoder(r.Body).Decode(&req) != nil {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				if r.Header.Get("X-Event-Test") != "present" {
					headersOK.Store(false)
				}
				writeResult := func(result any) {
					_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
				}
				if len(req.ID) == 0 {
					w.WriteHeader(http.StatusAccepted)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				switch req.Method {
				case "server/discover":
					writeResult(map[string]any{"resultType": "complete", "supportedVersions": []string{"2026-07-28"}, "capabilities": map[string]any{"extensions": map[string]any{eventsExtension: map[string]any{}}}})
				case "events/list":
					writeResult(map[string]any{"resultType": "complete", "events": []any{map[string]any{"name": "demo.message", "delivery": []string{"push"}, "inputSchema": map[string]any{"type": "object"}, "payloadSchema": map[string]any{"type": "object"}}}})
				case "events/stream":
					if strings.Contains(string(req.Params), localSubscriptionMeta) {
						headersOK.Store(false)
					}
					var p eventParams
					if json.Unmarshal(req.Params, &p) != nil {
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					if r.Header.Get(mcpNameHeader) != p.Name {
						headersOK.Store(false)
					}
					var args struct {
						Label string `json:"label"`
					}
					_ = json.Unmarshal(p.Arguments, &args)
					label := args.Label
					w.Header().Set("Content-Type", "text/event-stream")
					active.Add(1)
					defer active.Add(-1)
					notify := func(method string, values map[string]any) {
						values["_meta"] = map[string]any{subscriptionIDMeta: req.ID}
						data, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": method, "params": values})
						_, _ = fmt.Fprintf(w, "event: message\r\ndata: %s\r\n\r\n", data)
						_ = http.NewResponseController(w).Flush()
					}
					notify("notifications/events/active", map[string]any{"cursor": nil})
					notify("notifications/events/heartbeat", map[string]any{"cursor": nil})
					notify("notifications/events/event", map[string]any{"eventId": "shared-id", "name": "demo.message", "timestamp": time.Now().UTC().Format(time.RFC3339Nano), "data": map[string]any{"label": label}})
					<-r.Context().Done()
				case "tools/list":
					writeResult(map[string]any{"resultType": "complete", "tools": []any{}})
				default:
					writeResult(map[string]any{"resultType": "complete"})
				}
			}))
			defer srv.Close()
			var sc *sessionClient
			var closeClient func(context.Context) error
			if owned {
				c := &sessionRemoteClient{endpoint: srv.URL, transport: "streamable", headers: map[string]string{"X-Event-Test": "present"}, base: http.DefaultTransport}
				c.setExperimentalEvents(true)
				_, err := c.Initialize(ctx, nil)
				require.NoError(t, err)
				sc, closeClient = &c.sessionClient, c.Close
			} else {
				c := newRemoteClient(srv.URL, "streamable", map[string]string{"X-Event-Test": "present"}, nil, nil, true, nil)
				c.setExperimentalEvents(true)
				_, err := c.Initialize(ctx, nil)
				require.NoError(t, err)
				sc, closeClient = &c.sessionClient, c.Close
			}
			defer func() { require.NoError(t, closeClient(ctx)) }()
			localTools := sc.eventTools("remote")
			require.Len(t, localTools, 3)
			runtimes := []*eventRuntime{{messages: make(chan string, 4)}, {messages: make(chan string, 4)}}
			for i, rt := range runtimes {
				args := fmt.Sprintf(`{"name":"demo.message","arguments":{"label":"stream-%d"}}`, i)
				_, err := localTools[1].Handler(ctx, tools.ToolCall{Function: tools.FunctionCall{Arguments: args}}, rt)
				require.NoError(t, err)
				select {
				case message := <-rt.messages:
					assert.Contains(t, message, fmt.Sprintf("stream-%d", i))
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
			}
			assert.EqualValues(t, 2, active.Load())
			// Ordinary RPCs must still work while both streams are open.
			_, err := sc.getSession().ListTools(ctx, nil)
			require.NoError(t, err)
			_, err = localTools[2].Handler(ctx, tools.ToolCall{Function: tools.FunctionCall{Arguments: `{"id":"event-1"}`}}, runtimes[0])
			require.NoError(t, err)
			require.Eventually(t, func() bool { return active.Load() == 1 }, 3*time.Second, 10*time.Millisecond)
			require.NoError(t, closeClient(ctx))
			require.Eventually(t, func() bool { return active.Load() == 0 }, 3*time.Second, 10*time.Millisecond)
			assert.True(t, headersOK.Load())
		})
	}
}

type chunkedReader struct {
	chunks []string
}

func (r *chunkedReader) Read(p []byte) (int, error) {
	for len(r.chunks) > 0 {
		if r.chunks[0] == "" {
			r.chunks = r.chunks[1:]
			continue
		}
		n := copy(p, r.chunks[0])
		r.chunks[0] = r.chunks[0][n:]
		return n, nil
	}
	return 0, io.EOF
}

func TestHTTPEventBody(t *testing.T) {
	t.Parallel()
	cancelCtx, cancel := context.WithCancel(t.Context())
	defer cancel()
	sub := &eventSubscription{wireID: "7", cancel: cancel, messages: make(chan *jsonrpc.Request, 2)}
	events := &eventClient{subscriptions: map[string]*eventSubscription{"test": sub}}
	notification := "event: message\r\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/events/active\",\r\ndata: \"params\":{\"_meta\":{\"io.modelcontextprotocol/subscriptionId\":7}}}\r\n\r\n"
	response := "data: {\"jsonrpc\":\"2.0\",\"id\":7,\"result\":{}}\n\n"
	body := io.NopCloser(strings.NewReader(": keepalive\n\n" + notification + response))
	filtered := newSSEBody(body, "event", events.inspectSSE)
	output, err := io.ReadAll(filtered)
	require.NoError(t, err)
	assert.Equal(t, ": keepalive\n\n"+response, string(output))
	assert.Len(t, sub.messages, 1)
	require.NoError(t, cancelCtx.Err())
	oversized := io.NopCloser(strings.NewReader("data: " + strings.Repeat("x", maxSSEFrameBytes+1)))
	_, err = io.ReadAll(newSSEBody(oversized, "event", events.inspectSSE))
	require.ErrorContains(t, err, "exceeds maximum size")

	// Passthrough SSE frames > 1 MiB (up to SDK's 16 MiB cap) must succeed.
	largeFrame := "data: " + strings.Repeat("a", 2*1024*1024) + "\n\n"
	largeOut, err := io.ReadAll(newSSEBody(io.NopCloser(strings.NewReader(largeFrame)), "event", events.inspectSSE))
	require.NoError(t, err)
	assert.Len(t, largeOut, len(largeFrame))

	// Optional UTF-8 BOM on the first line must be stripped before field parsing.
	bomFrame := "\uFEFFdata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/events/active\",\"params\":{\"_meta\":{\"io.modelcontextprotocol/subscriptionId\":7}}}\n\n"
	bomSub := &eventSubscription{wireID: "7", cancel: cancel, messages: make(chan *jsonrpc.Request, 2)}
	bomEvents := &eventClient{subscriptions: map[string]*eventSubscription{"bom": bomSub}}
	bomOut, err := io.ReadAll(newSSEBody(io.NopCloser(strings.NewReader(bomFrame)), "event", bomEvents.inspectSSE))
	require.NoError(t, err)
	assert.Empty(t, bomOut)
	assert.Len(t, bomSub.messages, 1)

	// Fragmented CRLF passthrough and CR-only passthrough must normalize to LF.
	fragReader := &chunkedReader{chunks: []string{
		"data: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{}}\r",
		"\n\r",
		"\ndata: {\"jsonrpc\":\"2.0\",\"id\":2,\"result\":{}}\r\r",
	}}
	fragBody := newSSEBody(io.NopCloser(fragReader), "event", events.inspectSSE)
	fragOut, err := io.ReadAll(fragBody)
	require.NoError(t, err)
	assert.Equal(t, "data: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{}}\n\ndata: {\"jsonrpc\":\"2.0\",\"id\":2,\"result\":{}}\n\n", string(fragOut))

	// Lone CR line terminators must dispatch immediately on an open stream
	// without waiting for another byte, and emit an unambiguous blank-line
	// terminated metadata frame.
	pr, pw := io.Pipe()
	crFiltered := newSSEBody(pr, "event", events.inspectSSE)
	crNotification := "id: evt-42\rretry: 2500\revent: message\rdata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/events/active\",\"params\":{\"_meta\":{\"io.modelcontextprotocol/subscriptionId\":7}}}\r\r"
	go func() {
		_, _ = io.WriteString(pw, crNotification)
	}()
	buf := make([]byte, 128)
	n, err := crFiltered.Read(buf)
	require.NoError(t, err)
	assert.Equal(t, "id: evt-42\nretry: 2500\n\n", string(buf[:n]))
	assert.Len(t, sub.messages, 2)
	_ = pw.Close()
}

func TestHTTPEventToolsReconnectAndUniqueIDs(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if json.NewDecoder(r.Body).Decode(&req) != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if len(req.ID) == 0 {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		writeResult := func(result any) {
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
		}
		switch req.Method {
		case "server/discover":
			writeResult(map[string]any{"resultType": "complete", "supportedVersions": []string{"2026-07-28"}, "capabilities": map[string]any{"extensions": map[string]any{eventsExtension: map[string]any{}}}})
		case "events/list":
			writeResult(map[string]any{"resultType": "complete", "events": []any{map[string]any{"name": "demo.message", "delivery": []string{"push"}, "inputSchema": map[string]any{"type": "object"}, "payloadSchema": map[string]any{"type": "object"}}}})
		case "events/stream":
			w.Header().Set("Content-Type", "text/event-stream")
			data, _ := json.Marshal(map[string]any{
				"jsonrpc": "2.0",
				"method":  "notifications/events/active",
				"params":  map[string]any{"cursor": nil, "_meta": map[string]any{subscriptionIDMeta: req.ID}},
			})
			_, _ = fmt.Fprintf(w, "event: message\ndata: %s\n\n", data)
			_ = http.NewResponseController(w).Flush()
			<-r.Context().Done()
		default:
			writeResult(map[string]any{"resultType": "complete"})
		}
	}))
	defer srv.Close()

	c := newRemoteClient(srv.URL, "streamable", nil, nil, nil, true, nil)
	c.setExperimentalEvents(true)
	_, err := c.Initialize(ctx, nil)
	require.NoError(t, err)

	// Capture tool handlers before reconnect.
	localTools := c.eventTools("remote")
	require.Len(t, localTools, 3)

	rt := &eventRuntime{messages: make(chan string, 4)}
	res1, err := localTools[1].Handler(ctx, tools.ToolCall{Function: tools.FunctionCall{Arguments: `{"name":"demo.message"}`}}, rt)
	require.NoError(t, err)
	assert.Equal(t, "Subscribed: event-1", res1.Output)

	// Close and reconnect.
	require.NoError(t, c.Close(ctx))
	_, err = c.Initialize(ctx, nil)
	require.NoError(t, err)
	defer func() { require.NoError(t, c.Close(ctx)) }()

	// Invoking previously listed handlers must use the new session and issue a unique ID.
	_, err = localTools[0].Handler(ctx, tools.ToolCall{}, rt)
	require.NoError(t, err)
	res2, err := localTools[1].Handler(ctx, tools.ToolCall{Function: tools.FunctionCall{Arguments: `{"name":"demo.message"}`}}, rt)
	require.NoError(t, err)
	assert.Equal(t, "Subscribed: event-2", res2.Output)

	// Stale ID from the closed connection must not cancel the new subscription.
	_, err = localTools[2].Handler(ctx, tools.ToolCall{Function: tools.FunctionCall{Arguments: `{"id":"event-1"}`}}, rt)
	require.ErrorContains(t, err, `unknown event subscription "event-1"`)
	_, err = localTools[2].Handler(ctx, tools.ToolCall{Function: tools.FunctionCall{Arguments: `{"id":"event-2"}`}}, rt)
	require.NoError(t, err)
}

func TestHTTPEventOversizedRequestRejected(t *testing.T) {
	t.Parallel()
	transport := &eventHTTPTransport{
		base:   http.DefaultTransport,
		events: &eventClient{subscriptions: make(map[string]*eventSubscription)},
	}
	payload := `{"jsonrpc":"2.0","id":1,"method":"events/stream","params":{"name":"demo.message","_meta":{"` + localSubscriptionMeta + `":"event-1"},"arguments":{"pad":"` + strings.Repeat("a", 1024*1024) + `"}}}`
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://127.0.0.1/mcp", strings.NewReader(payload))
	require.NoError(t, err)
	req.Header.Set("Mcp-Method", "events/stream")
	resp, err := transport.RoundTrip(req)
	if resp != nil {
		_ = resp.Body.Close()
	}
	require.ErrorContains(t, err, "exceeds 1 MiB")
}

func TestEventOnlyToolsetMethodNotFoundAndCallTimeout(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	var stallList atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		if json.NewDecoder(r.Body).Decode(&req) != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if len(req.ID) == 0 {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "server/discover":
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{
				"resultType": "complete", "supportedVersions": []string{"2026-07-28"},
				"capabilities": map[string]any{"extensions": map[string]any{eventsExtension: map[string]any{}}},
			}})
		case "tools/list":
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": map[string]any{
				"code": jsonrpc.CodeMethodNotFound, "message": "tools/list not supported",
			}})
		case "events/list":
			if stallList.Load() {
				<-r.Context().Done()
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{
				"resultType": "complete", "events": []any{},
			}})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"resultType": "complete"}})
		}
	}))
	defer srv.Close()

	for _, sessionOwned := range []bool{false, true} {
		t.Run(fmt.Sprintf("sessionOwned=%t", sessionOwned), func(t *testing.T) {
			stallList.Store(false)
			var ts *Toolset
			if sessionOwned {
				ts = NewSessionRemoteToolset("eventsonly", srv.URL, "streamable", nil)
				ts.mcpClient.(*sessionRemoteClient).base = http.DefaultTransport
				ts.callTimeout = 50 * time.Millisecond
			} else {
				ts = NewRemoteToolsetWithAllowPrivateIPs("eventsonly", srv.URL, "streamable", nil, nil, true, lifecycle.Policy{
					CallTimeout: 50 * time.Millisecond,
				})
			}
			ts.SetExperimentalEvents(true)
			require.NoError(t, ts.Start(ctx))
			defer func() { require.NoError(t, ts.Stop(ctx)) }()

			toolList, err := ts.Tools(ctx)
			require.NoError(t, err)
			require.Len(t, toolList, 3)
			assert.Equal(t, "eventsonly_mcp_events_list", toolList[0].Name)

			stallList.Store(true)
			_, err = toolList[0].Handler(ctx, tools.ToolCall{}, &eventRuntime{messages: make(chan string, 1)})
			require.ErrorIs(t, err, tools.ErrCallTimeout)
		})
	}
}

func TestEncodeMCPHeaderName(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "demo.message", encodeMCPHeaderName("demo.message"))
	assert.Equal(t, "=?base64?IGRlbW8=?=", encodeMCPHeaderName(" demo"))
	assert.Equal(t, "=?base64?ZGVtbyA=?=", encodeMCPHeaderName("demo "))
	assert.Equal(t, "=?base64?Y2Fmw6k=?=", encodeMCPHeaderName("café"))
	assert.Equal(t, "=?base64?PT9iYXNlNjQ/YWJjPz0=?=", encodeMCPHeaderName("=?base64?abc?="))
}

func TestHTTPEventResumedGET(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	var streamReqID atomic.Value
	var getResumed atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			if r.Header.Get("Last-Event-ID") != "prime-1" {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			getResumed.Store(true)
			id, _ := streamReqID.Load().(json.RawMessage)
			w.Header().Set("Content-Type", "text/event-stream")
			notify := func(method string, values map[string]any) {
				values["_meta"] = map[string]any{subscriptionIDMeta: id}
				data, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": method, "params": values})
				_, _ = fmt.Fprintf(w, "event: message\r\ndata: %s\r\n\r\n", data)
				_ = http.NewResponseController(w).Flush()
			}
			notify("notifications/events/active", map[string]any{"cursor": "c1"})
			notify("notifications/events/event", map[string]any{
				"eventId": "resumed-1", "name": "demo.message", "timestamp": time.Now().UTC().Format(time.RFC3339Nano),
				"cursor": "c2", "data": map[string]any{"via": "get"},
			})
			result, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"resultType": "complete"}})
			_, _ = fmt.Fprintf(w, "event: message\r\ndata: %s\r\n\r\n", result)
			_ = http.NewResponseController(w).Flush()
			return
		}
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if json.NewDecoder(r.Body).Decode(&req) != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if len(req.ID) == 0 {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		writeResult := func(result any) {
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
		}
		switch req.Method {
		case "server/discover":
			writeResult(map[string]any{"resultType": "complete", "supportedVersions": []string{"2026-07-28"}, "capabilities": map[string]any{"extensions": map[string]any{eventsExtension: map[string]any{}}}})
		case "events/list":
			writeResult(map[string]any{"resultType": "complete", "events": []any{map[string]any{"name": "demo.message", "delivery": []string{"push"}, "inputSchema": map[string]any{"type": "object"}, "payloadSchema": map[string]any{"type": "object"}}}})
		case "events/stream":
			streamReqID.Store(req.ID)
			w.Header().Set("Content-Type", "text/event-stream")
			// Send only an SSE priming event with an ID, then close so the SDK resumes via GET.
			_, _ = fmt.Fprint(w, "id: prime-1\nretry: 10\n\n")
			_ = http.NewResponseController(w).Flush()
		default:
			writeResult(map[string]any{"resultType": "complete"})
		}
	}))
	defer srv.Close()

	c := newRemoteClient(srv.URL, "streamable", nil, nil, nil, true, nil)
	c.setExperimentalEvents(true)
	_, err := c.Initialize(ctx, nil)
	require.NoError(t, err)
	defer func() { require.NoError(t, c.Close(ctx)) }()

	localTools := c.eventTools("remote")
	require.Len(t, localTools, 3)
	rt := &eventRuntime{messages: make(chan string, 4)}
	_, err = localTools[1].Handler(ctx, tools.ToolCall{Function: tools.FunctionCall{Arguments: `{"name":"demo.message"}`}}, rt)
	require.NoError(t, err)
	select {
	case msg := <-rt.messages:
		assert.Contains(t, msg, `"eventId":"resumed-1"`)
		assert.Contains(t, msg, `"via":"get"`)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	assert.True(t, getResumed.Load())
}

func TestHTTPEventErrorSanitization(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	var failList atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		if json.NewDecoder(r.Body).Decode(&req) != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if len(req.ID) == 0 {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		if req.Method == "events/list" && failList.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("boom"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{
			"resultType": "complete", "supportedVersions": []string{"2026-07-28"},
			"capabilities": map[string]any{"extensions": map[string]any{eventsExtension: map[string]any{}}},
		}})
	}))
	defer srv.Close()

	c := &sessionRemoteClient{
		sessionClient: sessionClient{sanitizeError: sessionRemoteError},
		endpoint:      srv.URL + "/mcp?api_key=top-secret-query",
		transport:     "streamable",
		base:          http.DefaultTransport,
	}
	c.setExperimentalEvents(true)
	_, err := c.Initialize(ctx, nil)
	require.NoError(t, err)
	defer func() { require.NoError(t, c.Close(ctx)) }()

	failList.Store(true)
	localTools := c.eventTools("remote")
	require.Len(t, localTools, 3)
	_, err = localTools[0].Handler(ctx, tools.ToolCall{}, &eventRuntime{messages: make(chan string, 1)})
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "top-secret-query")
	assert.Equal(t, "client remote MCP request failed", err.Error())
}

func TestHTTPEventHeartbeatReconnectWithCursor(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	var streamAttempts atomic.Int32
	var resumedCursor atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if json.NewDecoder(r.Body).Decode(&req) != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if len(req.ID) == 0 {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		writeResult := func(result any) {
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
		}
		switch req.Method {
		case "server/discover":
			writeResult(map[string]any{"resultType": "complete", "supportedVersions": []string{"2026-07-28"}, "capabilities": map[string]any{"extensions": map[string]any{eventsExtension: map[string]any{}}}})
		case "events/list":
			writeResult(map[string]any{"resultType": "complete", "events": []any{map[string]any{"name": "demo.message", "delivery": []string{"push"}, "inputSchema": map[string]any{"type": "object"}, "payloadSchema": map[string]any{"type": "object"}}}})
		case "events/stream":
			var p eventParams
			if json.Unmarshal(req.Params, &p) != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			notify := func(method string, values map[string]any) {
				values["_meta"] = map[string]any{subscriptionIDMeta: req.ID}
				data, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": method, "params": values})
				_, _ = fmt.Fprintf(w, "event: message\r\ndata: %s\r\n\r\n", data)
				_ = http.NewResponseController(w).Flush()
			}
			switch streamAttempts.Add(1) {
			case 1:
				notify("notifications/events/active", map[string]any{"cursor": "c1", "heartbeatMs": 25})
				notify("notifications/events/heartbeat", map[string]any{"cursor": "c2"})
				<-r.Context().Done()
			case 2:
				if p.Cursor != nil {
					resumedCursor.Store(*p.Cursor)
				}
				notify("notifications/events/active", map[string]any{"cursor": "c2", "heartbeatMs": 25})
				notify("notifications/events/event", map[string]any{
					"eventId":   "after-heartbeat-timeout",
					"name":      "demo.message",
					"timestamp": time.Now().UTC().Format(time.RFC3339Nano),
					"cursor":    "c3",
					"data":      map[string]any{"ok": true},
				})
				result, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"resultType": "complete"}})
				_, _ = fmt.Fprintf(w, "event: message\r\ndata: %s\r\n\r\n", result)
				_ = http.NewResponseController(w).Flush()
			}
		default:
			writeResult(map[string]any{"resultType": "complete"})
		}
	}))
	defer srv.Close()

	c := newRemoteClient(srv.URL, "streamable", nil, nil, nil, true, nil)
	c.setExperimentalEvents(true)
	_, err := c.Initialize(ctx, nil)
	require.NoError(t, err)
	defer func() { require.NoError(t, c.Close(ctx)) }()
	c.events.retryBaseDelay = 10 * time.Millisecond

	localTools := c.eventTools("remote")
	require.Len(t, localTools, 3)
	rt := &eventRuntime{messages: make(chan string, 4)}
	_, err = localTools[1].Handler(ctx, tools.ToolCall{Function: tools.FunctionCall{Arguments: `{"name":"demo.message"}`}}, rt)
	require.NoError(t, err)

	select {
	case msg := <-rt.messages:
		assert.Contains(t, msg, `"eventId":"after-heartbeat-timeout"`)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	assert.EqualValues(t, 2, streamAttempts.Load())
	assert.Equal(t, "c2", resumedCursor.Load())
}

func newEventParamTestServer(
	t *testing.T,
	listEventsFn func() []any,
	onStream func(w http.ResponseWriter, r *http.Request, id, rawBody, params json.RawMessage),
) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rawBody, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if json.Unmarshal(rawBody, &req) != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if len(req.ID) == 0 {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		writeResult := func(result any) {
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
		}
		switch req.Method {
		case "server/discover":
			writeResult(map[string]any{"resultType": "complete", "supportedVersions": []string{"2026-07-28"}, "capabilities": map[string]any{"extensions": map[string]any{eventsExtension: map[string]any{}}}})
		case "events/list":
			writeResult(map[string]any{"resultType": "complete", "events": listEventsFn()})
		case "events/stream":
			onStream(w, r, req.ID, rawBody, req.Params)
		default:
			writeResult(map[string]any{"resultType": "complete"})
		}
	}))
}

func TestHTTPEventDiscoveryFiltersInvalidAnnotations(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	deepUnannotated := map[string]any{"type": "string"}
	for range 75 {
		deepUnannotated = map[string]any{"type": "object", "properties": map[string]any{"nested": deepUnannotated}}
	}

	srv := newEventParamTestServer(t, func() []any {
		return []any{
			map[string]any{"name": "valid.event", "delivery": []string{"push"}, "inputSchema": map[string]any{"type": "object", "properties": map[string]any{"region": map[string]any{"type": "string", "x-mcp-header": "Region"}}}, "payloadSchema": map[string]any{"type": "object"}},
			map[string]any{"name": "valid.deep", "delivery": []string{"push"}, "inputSchema": deepUnannotated, "payloadSchema": map[string]any{"type": "object"}},
			map[string]any{"name": "invalid.header", "delivery": []string{"push"}, "inputSchema": map[string]any{"type": "object", "properties": map[string]any{"region": map[string]any{"type": "string", "x-mcp-header": "Bad Header"}}}, "payloadSchema": map[string]any{"type": "object"}},
		}
	}, nil)
	defer srv.Close()

	c := newRemoteClient(srv.URL, "streamable", nil, nil, nil, true, nil)
	c.setExperimentalEvents(true)
	_, err := c.Initialize(ctx, nil)
	require.NoError(t, err)
	defer func() { require.NoError(t, c.Close(ctx)) }()

	localTools := c.eventTools("remote")
	rt := &eventRuntime{messages: make(chan string, 4)}
	listRes, err := localTools[0].Handler(ctx, tools.ToolCall{}, rt)
	require.NoError(t, err)
	var listed []eventDescriptor
	require.NoError(t, json.Unmarshal([]byte(listRes.Output), &listed))
	require.Len(t, listed, 2)
	assert.Equal(t, "valid.event", listed[0].Name)
	assert.Equal(t, "valid.deep", listed[1].Name)

	_, err = localTools[1].Handler(ctx, tools.ToolCall{Function: tools.FunctionCall{Arguments: `{"name":"invalid.header"}`}}, rt)
	require.ErrorContains(t, err, `does not support push delivery`)
}

func TestHTTPEventParamHeadersWireAndReconnect(t *testing.T) {
	t.Parallel()
	schema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"region":   map[string]any{"type": "string", "x-mcp-header": "Region"},
			"empty":    map[string]any{"type": "string", "x-mcp-header": "Empty"},
			"count":    map[string]any{"type": "integer", "x-mcp-header": "Count"},
			"enabled":  map[string]any{"type": "boolean", "x-mcp-header": "Enabled"},
			"missing":  map[string]any{"type": "string", "x-mcp-header": "Missing"},
			"nullVal":  map[string]any{"type": "string", "x-mcp-header": "NullVal"},
			"tinyFrac": map[string]any{"type": "integer", "x-mcp-header": "TinyFrac"},
			"bigID":    map[string]any{"type": "integer"},
			"filter":   map[string]any{"type": "object", "properties": map[string]any{"tenant": map[string]any{"type": "string", "x-mcp-header": "Tenant"}}},
		},
	}

	for _, sessionOwned := range []bool{false, true} {
		t.Run(fmt.Sprintf("sessionOwned=%t", sessionOwned), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()

			type captured struct {
				headers http.Header
				rawBody string
				cursor  *string
			}
			var mu sync.Mutex
			var captures []captured
			var attempts atomic.Int32

			srv := newEventParamTestServer(t, func() []any {
				return []any{map[string]any{"name": "demo.event", "delivery": []string{"push"}, "inputSchema": schema, "payloadSchema": map[string]any{"type": "object"}}}
			}, func(w http.ResponseWriter, r *http.Request, id, rawBody, params json.RawMessage) {
				var p eventParams
				if json.Unmarshal(params, &p) != nil {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				mu.Lock()
				captures = append(captures, captured{headers: r.Header.Clone(), rawBody: string(rawBody), cursor: p.Cursor})
				mu.Unlock()
				w.Header().Set("Content-Type", "text/event-stream")
				notify := func(method string, values map[string]any) {
					values["_meta"] = map[string]any{subscriptionIDMeta: id}
					data, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": method, "params": values})
					_, _ = fmt.Fprintf(w, "event: message\r\ndata: %s\r\n\r\n", data)
					_ = http.NewResponseController(w).Flush()
				}
				switch attempts.Add(1) {
				case 1:
					notify("notifications/events/active", map[string]any{"cursor": "c1", "heartbeatMs": 25})
					<-r.Context().Done()
				case 2:
					notify("notifications/events/active", map[string]any{"cursor": "c1"})
					notify("notifications/events/event", map[string]any{"eventId": "ev-2", "name": "demo.event", "timestamp": time.Now().UTC().Format(time.RFC3339Nano), "cursor": "c2", "data": map[string]any{"ok": true}})
					result, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"resultType": "complete"}})
					_, _ = fmt.Fprintf(w, "event: message\r\ndata: %s\r\n\r\n", result)
					_ = http.NewResponseController(w).Flush()
				}
			})
			defer srv.Close()

			configured := map[string]string{
				"Authorization":     "Bearer tok",
				"Mcp-Param-Region":  "manual-stale",
				"Mcp-Param-Missing": "manual-missing",
				"Mcp-Param-NullVal": "manual-null",
			}
			var sc *sessionClient
			var closeClient func(context.Context) error
			if sessionOwned {
				c := &sessionRemoteClient{endpoint: srv.URL, transport: "streamable", headers: configured, base: http.DefaultTransport}
				c.setExperimentalEvents(true)
				_, err := c.Initialize(ctx, nil)
				require.NoError(t, err)
				sc, closeClient = &c.sessionClient, c.Close
			} else {
				c := newRemoteClient(srv.URL, "streamable", configured, nil, nil, true, nil)
				c.setExperimentalEvents(true)
				_, err := c.Initialize(ctx, nil)
				require.NoError(t, err)
				sc, closeClient = &c.sessionClient, c.Close
			}
			defer func() { require.NoError(t, closeClient(ctx)) }()
			sc.events.retryBaseDelay = 10 * time.Millisecond

			localTools := sc.eventTools("remote")
			rt := &eventRuntime{messages: make(chan string, 4)}
			_, err := localTools[1].Handler(ctx, tools.ToolCall{Function: tools.FunctionCall{
				Arguments: `{"name":"demo.event","arguments":{"filter":{"tenant":"a"},"filter":{}}}`,
			}}, rt)
			require.ErrorContains(t, err, `duplicate key "filter"`)

			args := `{"name":"demo.event","arguments":{"region":"café","empty":"","count":7,"enabled":true,"nullVal":null,"tinyFrac":1.00000000000000001,"bigID":9007199254740993,"filter":{"tenant":"acme"}}}`
			_, err = localTools[1].Handler(ctx, tools.ToolCall{Function: tools.FunctionCall{Arguments: args}}, rt)
			require.NoError(t, err)
			select {
			case msg := <-rt.messages:
				assert.Contains(t, msg, `"eventId":"ev-2"`)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}

			mu.Lock()
			defer mu.Unlock()
			require.Len(t, captures, 2)
			for i, captured := range captures {
				assert.Equal(t, "Bearer tok", captured.headers.Get("Authorization"))
				assert.Equal(t, "demo.event", captured.headers.Get(mcpNameHeader))
				assert.Equal(t, "=?base64?Y2Fmw6k=?=", captured.headers.Get("Mcp-Param-Region"))
				assert.Equal(t, []string{""}, captured.headers.Values("Mcp-Param-Empty"))
				assert.Equal(t, "7", captured.headers.Get("Mcp-Param-Count"))
				assert.Equal(t, "true", captured.headers.Get("Mcp-Param-Enabled"))
				assert.Equal(t, "acme", captured.headers.Get("Mcp-Param-Tenant"))
				assert.Empty(t, captured.headers.Values("Mcp-Param-Missing"))
				assert.Empty(t, captured.headers.Values("Mcp-Param-NullVal"))
				assert.Empty(t, captured.headers.Values("Mcp-Param-TinyFrac"))
				assert.Contains(t, captured.rawBody, `"tinyFrac":1.00000000000000001`)
				assert.Contains(t, captured.rawBody, `"bigID":9007199254740993`)
				if i == 1 {
					require.NotNil(t, captured.cursor)
					assert.Equal(t, "c1", *captured.cursor)
				}
			}
		})
	}
}

func TestHTTPEventHeaderMismatchRefreshAndRetry(t *testing.T) {
	t.Parallel()
	t.Run("initial subscribe refreshes once", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()

		var listCalls, streamCalls atomic.Int32
		var gotZone atomic.Value
		srv := newEventParamTestServer(t, func() []any {
			hdr := "Region"
			if listCalls.Add(1) >= 2 {
				hdr = "Zone"
			}
			return []any{map[string]any{
				"name": "demo.event", "delivery": []string{"push"},
				"inputSchema":   map[string]any{"type": "object", "properties": map[string]any{"region": map[string]any{"type": "string", "x-mcp-header": hdr}}},
				"payloadSchema": map[string]any{"type": "object"},
			}}
		}, func(w http.ResponseWriter, r *http.Request, id, _, _ json.RawMessage) {
			if streamCalls.Add(1) == 1 {
				w.WriteHeader(http.StatusBadRequest)
				// Exceed oauthTransport.logErrorResponse's 2 KiB preview cap to verify
				// the SDK still receives the full JSON-RPC -32020 error body.
				_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{
					"code":    gomcp.CodeHeaderMismatch,
					"message": "expected Mcp-Param-Zone: " + strings.Repeat("x", 3000),
				}})
				return
			}
			gotZone.Store(r.Header.Get("Mcp-Param-Zone"))
			w.Header().Set("Content-Type", "text/event-stream")
			active, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": "notifications/events/active", "params": map[string]any{"cursor": nil, "_meta": map[string]any{subscriptionIDMeta: id}}})
			result, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"resultType": "complete"}})
			_, _ = fmt.Fprintf(w, "event: message\ndata: %s\n\nevent: message\ndata: %s\n\n", active, result)
			_ = http.NewResponseController(w).Flush()
		})
		defer srv.Close()

		c := newRemoteClient(srv.URL, "streamable", nil, nil, nil, true, nil)
		c.setExperimentalEvents(true)
		_, err := c.Initialize(ctx, nil)
		require.NoError(t, err)
		defer func() { require.NoError(t, c.Close(ctx)) }()

		localTools := c.eventTools("remote")
		_, err = localTools[1].Handler(ctx, tools.ToolCall{Function: tools.FunctionCall{Arguments: `{"name":"demo.event","arguments":{"region":"eu-1"}}`}}, &eventRuntime{messages: make(chan string, 4)})
		require.NoError(t, err)
		assert.Equal(t, "eu-1", gotZone.Load())
		assert.EqualValues(t, 2, listCalls.Load())
		assert.EqualValues(t, 2, streamCalls.Load())
	})

	t.Run("oversized error body is rejected instead of forwarded unbounded", func(t *testing.T) {
		ot := &oauthTransport{}
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://127.0.0.1/mcp", http.NoBody)
		require.NoError(t, err)
		resp := &http.Response{
			StatusCode: http.StatusBadRequest,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(strings.Repeat("x", 300*1024))),
		}
		ot.logErrorResponse(req, resp)
		_, err = io.ReadAll(resp.Body)
		require.ErrorContains(t, err, "exceeds")
	})

	t.Run("partial error body still records status and Retry-After", func(t *testing.T) {
		ot := &oauthTransport{}
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://127.0.0.1/mcp", http.NoBody)
		require.NoError(t, err)
		resp := &http.Response{
			StatusCode: http.StatusServiceUnavailable,
			Header:     http.Header{"Retry-After": []string{"42"}},
			Body: io.NopCloser(io.MultiReader(
				strings.NewReader(strings.Repeat("x", 3000)),
				errReadCloser{err: io.ErrUnexpectedEOF},
			)),
		}
		ot.logErrorResponse(req, resp)
		status, _, retryAfter := ot.lastServerErrorSnapshot()
		assert.Equal(t, http.StatusServiceUnavailable, status)
		assert.Equal(t, "42", retryAfter)
	})

	t.Run("reconnect refreshes and active stream never retries", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()

		var attempts, listCalls atomic.Int32
		var events *eventClient
		events = &eventClient{
			subscriptions:  make(map[string]*eventSubscription),
			httpHeaders:    true,
			idleTimeout:    time.Second,
			retryBaseDelay: 5 * time.Millisecond,
			listCall: func(_ context.Context, _ *gomcp.ClientSession) ([]eventDescriptor, error) {
				listCalls.Add(1)
				return []eventDescriptor{{
					Name: "demo.event", Delivery: []string{"push"},
					InputSchema: map[string]any{"type": "object", "properties": map[string]any{"region": map[string]any{"type": "string", "x-mcp-header": "Zone"}}},
				}}, nil
			},
			streamCall: func(_ context.Context, _ *gomcp.ClientSession, p *eventParams) error {
				switch attempts.Add(1) {
				case 1:
					bindWireID(events, p, "w-1")
					events.receive(mustEventNotification(t, "notifications/events/active", "w-1", map[string]any{"cursor": "c1"}))
					return io.ErrUnexpectedEOF
				case 2:
					return &jsonrpc.Error{Code: gomcp.CodeHeaderMismatch, Message: "stale header"}
				case 3:
					bindWireID(events, p, "w-3")
					events.receive(mustEventNotification(t, "notifications/events/active", "w-3", map[string]any{"cursor": "c1"}))
					return &jsonrpc.Error{Code: gomcp.CodeHeaderMismatch, Message: "late mismatch"}
				default:
					t.Error("unexpected retry after active HeaderMismatch")
					return nil
				}
			},
		}

		initial := []eventParamHeaderBinding{{path: []string{"region"}, header: "Region", valueType: "string"}}
		_, err := events.subscribe(ctx, nil, &eventParams{Name: "demo.event"}, "demo", &eventRuntime{messages: make(chan string, 4)}, initial...)
		require.NoError(t, err)
		waitNoSubscriptions(t, events)
		assert.EqualValues(t, 3, attempts.Load())
		assert.EqualValues(t, 1, listCalls.Load())
	})
}

func TestEventParamHeaderRetentionByteCap(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	hold := make(chan struct{})
	defer close(hold)

	var events *eventClient
	events = &eventClient{
		subscriptions: make(map[string]*eventSubscription),
		httpHeaders:   true,
		idleTimeout:   time.Second,
		listCall: func(_ context.Context, _ *gomcp.ClientSession) ([]eventDescriptor, error) {
			return []eventDescriptor{{
				Name: "demo.event", Delivery: []string{"push"},
				InputSchema: map[string]any{"type": "object", "properties": map[string]any{"big": map[string]any{"type": "string", "x-mcp-header": strings.Repeat("Z", maxEventParamHeaderBytes)}}},
			}}, nil
		},
		streamCall: func(streamCtx context.Context, _ *gomcp.ClientSession, p *eventParams) error {
			bindWireID(events, p, "w-cap")
			events.receive(mustEventNotification(t, "notifications/events/active", "w-cap", map[string]any{"cursor": nil}))
			select {
			case <-hold:
				return nil
			case <-streamCtx.Done():
				return streamCtx.Err()
			}
		},
	}

	small := []eventParamHeaderBinding{{path: []string{"region"}, header: "Region", valueType: "string"}}
	smallBytes := eventParamHeaderBindingsBytes(small)
	rt := &eventRuntime{messages: make(chan string, 4)}
	id, err := events.subscribe(ctx, nil, &eventParams{Name: "demo.event"}, "demo", rt, small...)
	require.NoError(t, err)

	oversized := []eventParamHeaderBinding{{path: []string{"x"}, header: strings.Repeat("A", maxEventParamHeaderBytes), valueType: "string"}}
	_, err = events.subscribe(ctx, nil, &eventParams{Name: "demo.other"}, "demo", rt, oversized...)
	require.ErrorContains(t, err, "memory limit")

	var sub *eventSubscription
	func() {
		events.mu.Lock()
		defer events.mu.Unlock()
		sub = events.subscriptions[id]
		assert.Len(t, events.subscriptions, 1)
		assert.Equal(t, smallBytes, events.retainedHeaderBytes)
	}()

	assert.False(t, events.refreshParamBindings(ctx, nil, sub))
	func() {
		events.mu.Lock()
		defer events.mu.Unlock()
		assert.Equal(t, small, sub.paramBindings)
		assert.Equal(t, smallBytes, events.retainedHeaderBytes)
		sub.cancel()
	}()

	waitNoSubscriptions(t, events)
	events.mu.Lock()
	defer events.mu.Unlock()
	assert.Zero(t, events.retainedHeaderBytes)
}
