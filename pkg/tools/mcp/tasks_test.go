package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	gomcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/config"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/environment"
	"github.com/docker/docker-agent/pkg/paths"
	"github.com/docker/docker-agent/pkg/tools"
	"github.com/docker/docker-agent/pkg/tools/lifecycle"
	"github.com/docker/docker-agent/pkg/userconfig"
)

func TestCreateToolSetExperimentalTasks(t *testing.T) {
	for _, tc := range []struct {
		name         string
		experimental *userconfig.ExperimentalSettings
		want         bool
	}{
		{name: "unset", experimental: nil, want: false},
		{name: "disabled", experimental: &userconfig.ExperimentalSettings{}, want: false},
		{name: "enabled", experimental: &userconfig.ExperimentalSettings{MCPTasks: true}, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			paths.SetConfigDir(t.TempDir())
			t.Cleanup(func() { paths.SetConfigDir("") })
			if tc.experimental != nil {
				require.NoError(t, (&userconfig.Config{
					Settings: &userconfig.Settings{Experimental: tc.experimental},
				}).Save())
			}

			runConfig := &config.RuntimeConfig{EnvProviderOverride: environment.NewMapEnvProvider(nil)}
			cfg := latest.Toolset{Type: "mcp", Remote: latest.Remote{URL: "https://example.com/mcp", TransportType: "streamable"}}
			toolset, err := CreateToolSet(t.Context(), cfg, runConfig)
			require.NoError(t, err)
			client := toolset.(*Toolset).mcpClient.(*remoteMCPClient)
			assert.Equal(t, tc.want, client.tasksEnabled())

			fromConfig := NewRemoteToolsetFromConfig(t.Context(), cfg, runConfig.EnvProvider())
			assert.Equal(t, tc.want, fromConfig.mcpClient.(*remoteMCPClient).tasksEnabled())
		})
	}
}

func TestGatewayToolsetExperimentalTasksSetter(t *testing.T) {
	t.Parallel()
	ts, err := NewGatewayToolset(t.Context(), "demo", "demo-server", nil, nil, environment.NewMapEnvProvider(nil), "")
	require.NoError(t, err)

	var iface any = ts
	setter, ok := iface.(interface{ SetExperimentalTasks(enabled bool) })
	require.True(t, ok, "GatewayToolset must satisfy the SetExperimentalTasks interface")
	setter.SetExperimentalTasks(true)
	client := ts.mcpClient.(*stdioMCPClient)
	assert.True(t, client.tasksEnabled())
	client.setExperimentalTasks(false)
	assert.False(t, client.tasksEnabled())
}

func TestTasksStreamableHTTP(t *testing.T) {
	t.Parallel()
	for _, contentType := range []string{"application/json", "text/event-stream"} {
		t.Run(contentType, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()

			var mu sync.Mutex
			polls := map[string]int{}
			updatedInputs := map[string]string{}
			cancelledTasks := map[string]bool{}
			seenHeaders := map[string]string{}
			var tasksCapAdvertised atomic.Bool
			var elicitCalls atomic.Int32
			cancelTaskPolled := make(chan struct{})
			var cancelTaskPolledOnce sync.Once

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req struct {
					ID     json.RawMessage `json:"id"`
					Method string          `json:"method"`
					Params json.RawMessage `json:"params"`
				}
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				if len(req.ID) == 0 {
					w.WriteHeader(http.StatusAccepted)
					return
				}

				var metaWrap struct {
					Meta map[string]json.RawMessage `json:"_meta"`
				}
				if json.Unmarshal(req.Params, &metaWrap) == nil {
					var caps gomcp.ClientCapabilities
					if json.Unmarshal(metaWrap.Meta["io.modelcontextprotocol/clientCapabilities"], &caps) == nil {
						if _, ok := caps.Extensions[tasksExtension]; ok {
							tasksCapAdvertised.Store(true)
						}
					}
				}

				writeResp := func(result any) {
					payload, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
					if contentType == "text/event-stream" && req.Method == "tools/call" {
						w.Header().Set("Content-Type", "text/event-stream")
						_, _ = fmt.Fprintf(w, "event: message\ndata: %s\n\n", payload)
						_ = http.NewResponseController(w).Flush()
						return
					}
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write(payload)
				}

				now := time.Now().UTC().Format(time.RFC3339Nano)
				switch req.Method {
				case "server/discover":
					writeResp(map[string]any{
						"resultType":        "complete",
						"supportedVersions": []string{"2026-07-28"},
						"capabilities": map[string]any{
							"tools":      map[string]any{},
							"extensions": map[string]any{tasksExtension: map[string]any{}},
						},
					})
				case "tools/list":
					writeResp(map[string]any{
						"resultType": "complete",
						"tools": []any{
							map[string]any{"name": "sync_tool", "inputSchema": map[string]any{"type": "object"}},
							map[string]any{"name": "async_elicit", "inputSchema": map[string]any{"type": "object"}},
							map[string]any{"name": "async_tool_error", "inputSchema": map[string]any{"type": "object"}},
							map[string]any{"name": "async_fail", "inputSchema": map[string]any{"type": "object"}},
							map[string]any{"name": "async_cancel", "inputSchema": map[string]any{"type": "object"}},
						},
					})
				case "tools/call":
					var p struct {
						Name string `json:"name"`
					}
					_ = json.Unmarshal(req.Params, &p)
					switch p.Name {
					case "sync_tool":
						writeResp(map[string]any{
							"resultType": "complete",
							"content":    []any{map[string]any{"type": "text", "text": "sync-ok"}},
						})
					case "async_elicit":
						writeResp(map[string]any{
							"resultType":     "task",
							"taskId":         "task-elicit",
							"status":         "working",
							"createdAt":      now,
							"lastUpdatedAt":  now,
							"ttlMs":          60000,
							"pollIntervalMs": 5,
						})
					case "async_tool_error":
						writeResp(map[string]any{
							"resultType":     "task",
							"taskId":         "task-tool-err",
							"status":         "working",
							"createdAt":      now,
							"lastUpdatedAt":  now,
							"ttlMs":          60000,
							"pollIntervalMs": 5,
						})
					case "async_fail":
						writeResp(map[string]any{
							"resultType":     "task",
							"taskId":         "task-fail",
							"status":         "working",
							"createdAt":      now,
							"lastUpdatedAt":  now,
							"ttlMs":          60000,
							"pollIntervalMs": 5,
						})
					case "async_cancel":
						writeResp(map[string]any{
							"resultType":     "task",
							"taskId":         "task-cancel",
							"status":         "working",
							"createdAt":      now,
							"lastUpdatedAt":  now,
							"ttlMs":          60000,
							"pollIntervalMs": 20,
						})
					}
				case "tasks/get":
					var p struct {
						TaskID string `json:"taskId"`
					}
					_ = json.Unmarshal(req.Params, &p)
					mu.Lock()
					seenHeaders["tasks/get:"+p.TaskID] = r.Header.Get(mcpNameHeader)
					polls[p.TaskID]++
					n := polls[p.TaskID]
					nameVal := updatedInputs[p.TaskID]
					mu.Unlock()

					switch p.TaskID {
					case "task-elicit":
						switch n {
						case 1:
							writeResp(map[string]any{
								"resultType":     "complete",
								"taskId":         p.TaskID,
								"status":         "working",
								"statusMessage":  "preparing",
								"createdAt":      now,
								"lastUpdatedAt":  now,
								"ttlMs":          60000,
								"pollIntervalMs": 5,
							})
						case 2, 3:
							// Return the same inputRequests key on poll 2 AND poll 3 to
							// verify client-side deduplication across eventual consistency.
							writeResp(map[string]any{
								"resultType":     "complete",
								"taskId":         p.TaskID,
								"status":         "input_required",
								"createdAt":      now,
								"lastUpdatedAt":  now,
								"ttlMs":          60000,
								"pollIntervalMs": 5,
								"inputRequests": map[string]any{
									"ask_name": map[string]any{
										"method": "elicitation/create",
										"params": map[string]any{
											"mode":    "form",
											"message": "Enter your name",
											"requestedSchema": map[string]any{
												"type":       "object",
												"properties": map[string]any{"name": map[string]any{"type": "string"}},
											},
										},
									},
								},
							})
						default:
							writeResp(map[string]any{
								"resultType":    "complete",
								"taskId":        p.TaskID,
								"status":        "completed",
								"createdAt":     now,
								"lastUpdatedAt": now,
								"ttlMs":         60000,
								"result": map[string]any{
									"content": []any{map[string]any{"type": "text", "text": "Hello, " + nameVal + "!"}},
								},
							})
						}
					case "task-tool-err":
						writeResp(map[string]any{
							"resultType":    "complete",
							"taskId":        p.TaskID,
							"status":        "completed",
							"createdAt":     now,
							"lastUpdatedAt": now,
							"ttlMs":         60000,
							"result": map[string]any{
								"content": []any{map[string]any{"type": "text", "text": "tool-level error"}},
								"isError": true,
							},
						})
					case "task-fail":
						writeResp(map[string]any{
							"resultType":    "complete",
							"taskId":        p.TaskID,
							"status":        "failed",
							"statusMessage": "rate limit exceeded",
							"createdAt":     now,
							"lastUpdatedAt": now,
							"ttlMs":         60000,
							"error": map[string]any{
								"code":    -32603,
								"message": "API rate limit exceeded",
							},
						})
					case "task-cancel":
						cancelTaskPolledOnce.Do(func() { close(cancelTaskPolled) })
						writeResp(map[string]any{
							"resultType":     "complete",
							"taskId":         p.TaskID,
							"status":         "working",
							"createdAt":      now,
							"lastUpdatedAt":  now,
							"ttlMs":          60000,
							"pollIntervalMs": 5000,
						})
					}
				case "tasks/update":
					var p struct {
						TaskID         string                    `json:"taskId"`
						InputResponses map[string]map[string]any `json:"inputResponses"`
					}
					_ = json.Unmarshal(req.Params, &p)
					mu.Lock()
					seenHeaders["tasks/update:"+p.TaskID] = r.Header.Get(mcpNameHeader)
					if resp, ok := p.InputResponses["ask_name"]; ok {
						if content, ok := resp["content"].(map[string]any); ok {
							if v, ok := content["name"].(string); ok {
								updatedInputs[p.TaskID] = v
							}
						}
					}
					mu.Unlock()
					writeResp(map[string]any{"resultType": "complete"})
				case "tasks/cancel":
					var p struct {
						TaskID string `json:"taskId"`
					}
					_ = json.Unmarshal(req.Params, &p)
					mu.Lock()
					seenHeaders["tasks/cancel:"+p.TaskID] = r.Header.Get(mcpNameHeader)
					cancelledTasks[p.TaskID] = true
					mu.Unlock()
					writeResp(map[string]any{"resultType": "complete"})
				default:
					writeResp(map[string]any{"resultType": "complete"})
				}
			}))
			defer srv.Close()

			ts := NewRemoteToolsetWithAllowPrivateIPs("demo", srv.URL, "streamable", nil, nil, true, lifecycle.Policy{Restart: lifecycle.RestartNever})
			ts.SetExperimentalTasks(true)
			ts.SetElicitationHandler(func(_ context.Context, req *gomcp.ElicitParams) (tools.ElicitationResult, error) {
				elicitCalls.Add(1)
				assert.Equal(t, "Enter your name", req.Message)
				return tools.ElicitationResult{
					Action:  tools.ElicitationActionAccept,
					Content: map[string]any{"name": "Ada"},
				}, nil
			})
			require.NoError(t, ts.Start(ctx))
			defer func() { _ = ts.Stop(t.Context()) }()

			toolList, err := ts.Tools(ctx)
			require.NoError(t, err)
			byName := map[string]tools.Tool{}
			for _, tl := range toolList {
				byName[tl.Name] = tl
			}

			// 1. Synchronous tool call still works when tasks are enabled.
			syncRes, err := byName["demo_sync_tool"].Handler(ctx, tools.ToolCall{Function: tools.FunctionCall{Name: "demo_sync_tool", Arguments: "{}"}}, nil)
			require.NoError(t, err)
			assert.Equal(t, "sync-ok", syncRes.Output)
			assert.True(t, tasksCapAdvertised.Load(), "client must advertise io.modelcontextprotocol/tasks")

			// 2. Async task with working -> input_required (deduplicated) -> tasks/update -> completed.
			elicitRes, err := byName["demo_async_elicit"].Handler(ctx, tools.ToolCall{Function: tools.FunctionCall{Name: "demo_async_elicit", Arguments: "{}"}}, nil)
			require.NoError(t, err)
			assert.Equal(t, "Hello, Ada!", elicitRes.Output)
			assert.Equal(t, int32(1), elicitCalls.Load(), "duplicate inputRequests key must only prompt once")

			// 3. Completed task carrying a tool-level error (isError: true).
			toolErrRes, err := byName["demo_async_tool_error"].Handler(ctx, tools.ToolCall{Function: tools.FunctionCall{Name: "demo_async_tool_error", Arguments: "{}"}}, nil)
			require.NoError(t, err)
			assert.Equal(t, "tool-level error", toolErrRes.Output)

			// 4. Failed task carrying a JSON-RPC error.
			_, err = byName["demo_async_fail"].Handler(ctx, tools.ToolCall{Function: tools.FunctionCall{Name: "demo_async_fail", Arguments: "{}"}}, nil)
			require.ErrorContains(t, err, "API rate limit exceeded")

			// 5. Caller cancellation sends tasks/cancel and returns context.Canceled.
			callCtx, callCancel := context.WithCancel(ctx)
			go func() {
				<-cancelTaskPolled
				callCancel()
			}()
			_, err = byName["demo_async_cancel"].Handler(callCtx, tools.ToolCall{Function: tools.FunctionCall{Name: "demo_async_cancel", Arguments: "{}"}}, nil)
			require.ErrorIs(t, err, context.Canceled)

			mu.Lock()
			defer mu.Unlock()
			assert.True(t, cancelledTasks["task-cancel"], "client must send tasks/cancel on context cancellation")
			assert.Equal(t, "task-elicit", seenHeaders["tasks/get:task-elicit"], "Mcp-Name header must equal taskId on tasks/get")
			assert.Equal(t, "task-elicit", seenHeaders["tasks/update:task-elicit"], "Mcp-Name header must equal taskId on tasks/update")
			assert.Equal(t, "task-cancel", seenHeaders["tasks/cancel:task-cancel"], "Mcp-Name header must equal taskId on tasks/cancel")
		})
	}
}

func TestTasksStdioTransportAndEdgeCases(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	clientTransport, serverTransport := gomcp.NewInMemoryTransports()

	// Start a lightweight raw JSON-RPC server over the in-memory server connection.
	serverConn, err := serverTransport.Connect(ctx)
	require.NoError(t, err)
	defer func() { _ = serverConn.Close() }()

	go func() {
		for {
			msg, err := serverConn.Read(ctx)
			if err != nil {
				return
			}
			req, ok := msg.(*jsonrpc.Request)
			if !ok || !req.IsCall() {
				continue
			}
			reply := func(result any) {
				raw, _ := json.Marshal(result)
				_ = serverConn.Write(ctx, &jsonrpc.Response{ID: req.ID, Result: raw})
			}
			now := time.Now().UTC().Format(time.RFC3339Nano)
			switch req.Method {
			case "server/discover":
				reply(map[string]any{
					"resultType":        "complete",
					"supportedVersions": []string{"2026-07-28"},
					"serverInfo":        map[string]any{"name": "test-stdio-tasks", "version": "1.0.0"},
					"capabilities": map[string]any{
						"tools":      map[string]any{},
						"extensions": map[string]any{tasksExtension: map[string]any{}},
					},
				})
			case "initialize":
				reply(map[string]any{
					"protocolVersion": "2026-07-28",
					"serverInfo":      map[string]any{"name": "test-stdio-tasks", "version": "1.0.0"},
					"capabilities": map[string]any{
						"tools":      map[string]any{},
						"extensions": map[string]any{tasksExtension: map[string]any{}},
					},
				})
			case "tools/call":
				var p struct {
					Name string `json:"name"`
				}
				_ = json.Unmarshal(req.Params, &p)
				switch p.Name {
				case "ok":
					reply(map[string]any{
						"resultType":     "task",
						"taskId":         "stdio-task-1",
						"status":         "working",
						"createdAt":      now,
						"lastUpdatedAt":  now,
						"ttlMs":          60000,
						"pollIntervalMs": 5,
					})
				case "expired":
					reply(map[string]any{
						"resultType":     "task",
						"taskId":         "stdio-task-expired",
						"status":         "working",
						"createdAt":      time.Now().Add(-2 * time.Second).UTC().Format(time.RFC3339Nano),
						"lastUpdatedAt":  now,
						"ttlMs":          100,
						"pollIntervalMs": 5,
					})
				case "expired_poll":
					reply(map[string]any{
						"resultType":     "task",
						"taskId":         "stdio-task-hang-poll",
						"status":         "working",
						"createdAt":      now,
						"lastUpdatedAt":  now,
						"ttlMs":          80,
						"pollIntervalMs": 10,
					})
				case "cancelled":
					reply(map[string]any{
						"resultType":    "task",
						"taskId":        "stdio-task-cancelled",
						"status":        "cancelled",
						"statusMessage": "stopped by server",
						"createdAt":     now,
						"lastUpdatedAt": now,
						"ttlMs":         60000,
					})
				}
			case "tasks/get":
				var p struct {
					TaskID string `json:"taskId"`
				}
				_ = json.Unmarshal(req.Params, &p)
				switch p.TaskID {
				case "stdio-task-cancelled":
					reply(map[string]any{
						"resultType":    "complete",
						"taskId":        p.TaskID,
						"status":        "cancelled",
						"statusMessage": "stopped by server",
						"createdAt":     now,
						"lastUpdatedAt": now,
						"ttlMs":         60000,
						"error": map[string]any{
							"code":    -32000,
							"message": "upstream job aborted",
						},
					})
				case "stdio-task-hang-poll":
					// Intentionally do not reply so TTL must bound tasks/get.
				default:
					reply(map[string]any{
						"resultType":    "complete",
						"taskId":        p.TaskID,
						"status":        "completed",
						"createdAt":     now,
						"lastUpdatedAt": now,
						"ttlMs":         60000,
						"result": map[string]any{
							"content": []any{map[string]any{"type": "text", "text": "stdio-done"}},
						},
					})
				}
			case "tools/list":
				// Invalid: returning CreateTaskResult for an unsupported method.
				reply(map[string]any{
					"resultType":    "task",
					"taskId":        "illegal",
					"status":        "working",
					"createdAt":     now,
					"lastUpdatedAt": now,
					"ttlMs":         60000,
				})
			}
		}
	}()

	opts := &gomcp.ClientOptions{Capabilities: &gomcp.ClientCapabilities{}}
	opts.Capabilities.AddExtension(tasksExtension, nil)
	client := gomcp.NewClient(&gomcp.Implementation{Name: "test", Version: "1.0.0"}, opts)
	tasks, err := newTaskClient(client)
	require.NoError(t, err)

	session, err := client.Connect(ctx, &taskTransport{Transport: clientTransport, tasks: tasks}, nil)
	require.NoError(t, err)
	defer func() { _ = session.Close() }()

	sc := &sessionClient{
		session:           session,
		tasks:             tasks,
		experimentalTasks: true,
	}

	// 1. Happy path over stdio transport.
	res, err := sc.CallTool(ctx, &gomcp.CallToolParams{Name: "ok"})
	require.NoError(t, err)
	require.Len(t, res.Content, 1)
	assert.Equal(t, "stdio-done", res.Content[0].(*gomcp.TextContent).Text)

	// 2. TTL expiration backstop (already expired and hanging tasks/get).
	_, err = sc.CallTool(ctx, &gomcp.CallToolParams{Name: "expired"})
	require.ErrorContains(t, err, "expired after TTL")
	_, err = sc.CallTool(ctx, &gomcp.CallToolParams{Name: "expired_poll"})
	require.ErrorContains(t, err, "expired after TTL")
	assert.True(t, isTaskExecutionError(err))

	// 3. Server-cancelled task fetches detailed error via tasks/get.
	_, err = sc.CallTool(ctx, &gomcp.CallToolParams{Name: "cancelled"})
	require.ErrorContains(t, err, "upstream job aborted")

	// 4. CreateTaskResult on unsupported method (tools/list) must be rejected.
	_, err = session.ListTools(ctx, &gomcp.ListToolsParams{})
	require.ErrorContains(t, err, "unexpected CreateTaskResult")
}

func TestTasksDisabledByDefaultDoesNotAdvertise(t *testing.T) {
	t.Parallel()
	var advertised atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				Meta map[string]json.RawMessage `json:"_meta"`
			} `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var caps gomcp.ClientCapabilities
		_ = json.Unmarshal(req.Params.Meta["io.modelcontextprotocol/clientCapabilities"], &caps)
		if _, ok := caps.Extensions[tasksExtension]; ok {
			advertised.Store(true)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      req.ID,
			"result": map[string]any{
				"resultType":        "complete",
				"supportedVersions": []string{"2026-07-28"},
				"capabilities": map[string]any{
					"extensions": map[string]any{tasksExtension: map[string]any{}},
				},
			},
		})
	}))
	defer srv.Close()

	client := newRemoteClient(srv.URL, "streamable", nil, nil, nil, true, nil)
	_, err := client.Initialize(t.Context(), nil)
	require.NoError(t, err)
	defer func() { _ = client.Close(t.Context()) }()
	assert.False(t, advertised.Load(), "io.modelcontextprotocol/tasks must not be advertised when disabled")
}

type taskState struct {
	retained, cancelBytes, created, pending int
	closed                                  bool
}

func taskStats(c *taskClient) taskState {
	c.mu.Lock()
	defer c.mu.Unlock()
	return taskState{c.retainedBytes, c.retainedCancelBytes, len(c.created), len(c.pending), c.closed}
}

func testTaskPayload(taskID, pad string) map[string]any {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	return map[string]any{"resultType": "task", "taskId": taskID, "status": "working", "statusMessage": pad, "createdAt": now, "lastUpdatedAt": now, "ttlMs": 60000, "pollIntervalMs": 5}
}

func completedTaskPayload(taskID, text string) map[string]any {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	return map[string]any{"resultType": "complete", "taskId": taskID, "status": "completed", "createdAt": now, "lastUpdatedAt": now, "ttlMs": 60000, "result": map[string]any{"content": []any{map[string]any{"type": "text", "text": text}}}}
}

func makeTestTaskResponse(t *testing.T, id int, taskID, pad string) *jsonrpc.Response {
	t.Helper()
	rpcID, _ := jsonrpc.MakeID(float64(id))
	raw, _ := json.Marshal(map[string]any{"resultType": "task", "taskId": taskID, "status": "working", "statusMessage": pad, "createdAt": "2026-01-01T00:00:00Z", "lastUpdatedAt": "2026-01-01T00:00:00Z", "ttlMs": 60000, "pollIntervalMs": 5})
	return &jsonrpc.Response{ID: rpcID, Result: raw}
}

func extractMetaString(t *testing.T, resp *jsonrpc.Response, key string) string {
	t.Helper()
	var body struct {
		Meta map[string]string `json:"_meta"`
	}
	require.NoError(t, json.Unmarshal(resp.Result, &body))
	return body.Meta[key]
}

type readHookTransport struct {
	gomcp.Transport

	onRead func(jsonrpc.Message)
}

func (t *readHookTransport) Connect(ctx context.Context) (gomcp.Connection, error) {
	conn, err := t.Transport.Connect(ctx)
	return &readHookConn{Connection: conn, onRead: t.onRead}, err
}

type readHookConn struct {
	gomcp.Connection

	onRead func(jsonrpc.Message)
}

func (c *readHookConn) Read(ctx context.Context) (jsonrpc.Message, error) {
	msg, err := c.Connection.Read(ctx)
	if err == nil && c.onRead != nil {
		c.onRead(msg)
	}
	return msg, err
}

func startTestTaskSession(t *testing.T, ctx context.Context, onToolCall func(jsonrpc.ID, string, func(jsonrpc.ID, any)), onRead func(jsonrpc.Message)) (*sessionClient, *gomcp.ClientSession, *taskClient) {
	t.Helper()
	clientTransport, serverTransport := gomcp.NewInMemoryTransports()
	serverConn, err := serverTransport.Connect(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = serverConn.Close() })

	var writeMu sync.Mutex
	reply := func(id jsonrpc.ID, result any) {
		raw, _ := json.Marshal(result)
		writeMu.Lock()
		defer writeMu.Unlock()
		_ = serverConn.Write(ctx, &jsonrpc.Response{ID: id, Result: raw})
	}
	go func() {
		caps := map[string]any{"tools": map[string]any{}, "extensions": map[string]any{tasksExtension: map[string]any{}}}
		for {
			msg, err := serverConn.Read(ctx)
			if err != nil {
				return
			}
			req, ok := msg.(*jsonrpc.Request)
			if !ok || !req.IsCall() {
				continue
			}
			var p struct {
				Name   string `json:"name"`
				TaskID string `json:"taskId"`
			}
			_ = json.Unmarshal(req.Params, &p)
			switch req.Method {
			case "server/discover":
				reply(req.ID, map[string]any{"resultType": "complete", "supportedVersions": []string{"2026-07-28"}, "capabilities": caps})
			case "tools/list":
				reply(req.ID, map[string]any{"resultType": "complete", "tools": []any{}})
			case "tools/call":
				onToolCall(req.ID, p.Name, reply)
			case "tasks/get":
				reply(req.ID, completedTaskPayload(p.TaskID, "done:"+p.TaskID))
			}
		}
	}()

	opts := &gomcp.ClientOptions{Capabilities: &gomcp.ClientCapabilities{}}
	opts.Capabilities.AddExtension(tasksExtension, nil)
	client := gomcp.NewClient(&gomcp.Implementation{Name: "test", Version: "1"}, opts)
	tasks, err := newTaskClient(client)
	require.NoError(t, err)
	var tr gomcp.Transport = &taskTransport{Transport: clientTransport, tasks: tasks}
	if onRead != nil {
		tr = &readHookTransport{Transport: tr, onRead: onRead}
	}
	session, err := client.Connect(ctx, tr, nil)
	require.NoError(t, err)
	return &sessionClient{session: session, tasks: tasks, experimentalTasks: true}, session, tasks
}

func TestTaskHandoffBudgetAndLifecycle(t *testing.T) {
	t.Parallel()
	resp1, resp2, resp3 := makeTestTaskResponse(t, 1, "t1", "aaaa"), makeTestTaskResponse(t, 2, "t2", "bbbb"), makeTestTaskResponse(t, 3, "t3", "cccc")
	limit := len(resp1.Result) + len(resp2.Result)
	tasks := &taskClient{created: make(map[string]taskHandoffEntry), pending: make(map[string]pendingTaskRequest), maxHandoffBytes: limit, maxCancelIDBytes: len("t3"), tokenPrefix: "test"}

	out1, _, err := tasks.inspectResponse("tools/call", nil, resp1)
	require.NoError(t, err)
	tok1 := extractMetaString(t, out1, internalTaskTokenMeta)
	out2, _, err := tasks.inspectResponse("tools/call", nil, resp2)
	require.NoError(t, err)
	tok2 := extractMetaString(t, out2, internalTaskTokenMeta)

	// Aggregate overflow keeps existing entries intact and caps rejectedTaskID cleanup bytes.
	_, rej1 := tasks.beginCall(t.Context())
	_, rej2 := tasks.beginCall(t.Context())
	for i, h := range []*taskCallHandle{rej1, rej2} {
		out, ch, err := tasks.inspectResponse("tools/call", h.call, resp3)
		require.NoError(t, err)
		require.True(t, ch && tasks.ownsRejectionMarker(extractMetaString(t, out, internalTaskRejectedMeta)))
		require.ErrorIs(t, h.state().rejectedErr, errTaskHandoffLimitExceeded)
		assert.Equal(t, i == 0, h.state().rejectedTaskID == "t3")
	}
	st := taskStats(tasks)
	assert.Equal(t, [3]int{limit, len("t3"), 2}, [3]int{st.retained, st.cancelBytes, st.created})
	rej1.release()
	rej2.release()
	assert.Zero(t, taskStats(tasks).cancelBytes)

	// Taking an entry frees budget so subsequent handoffs recover.
	got1, ok := tasks.takeCreatedTask(tok1)
	require.True(t, ok && got1.TaskID == "t1")
	out3, ch, err := tasks.inspectResponse("tools/call", nil, resp3)
	require.NoError(t, err)
	require.True(t, ch && tasks.ownsToken(extractMetaString(t, out3, internalTaskTokenMeta)))
	_, ok = tasks.takeCreatedTask(tok2)
	require.True(t, ok)

	// Close clears all retained state; late responses retain nothing and rewrite to rejection.
	_, active := tasks.beginCall(t.Context())
	defer active.release()
	tasks.close()
	for _, call := range []*activeTaskCall{nil, active.call} {
		out, ch, err := tasks.inspectResponse("tools/call", call, resp1)
		require.NoError(t, err)
		require.True(t, ch && tasks.ownsRejectionMarker(extractMetaString(t, out, internalTaskRejectedMeta)))
	}
	require.ErrorIs(t, active.state().rejectedErr, errTaskClientClosed)
	assert.Equal(t, taskState{closed: true}, taskStats(tasks))
}

func TestTaskHandoffConcurrentAndCancellation(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)

	t.Run("concurrent normal and canceled calls drain cleanly", func(t *testing.T) {
		cancelArrived, lateWritten := make(chan struct{}, 1), make(chan struct{}, 1)
		releaseLate := make(chan struct{})
		var releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(releaseLate) }) }
		defer release()

		sc, session, tasks := startTestTaskSession(t, ctx, func(id jsonrpc.ID, name string, reply func(jsonrpc.ID, any)) {
			if name == "cancel" {
				go func() {
					select {
					case cancelArrived <- struct{}{}:
					case <-ctx.Done():
						return
					}
					select {
					case <-releaseLate:
					case <-ctx.Done():
						return
					}
					reply(id, testTaskPayload("late-cancel", strings.Repeat("L", 512)))
					select {
					case lateWritten <- struct{}{}:
					case <-ctx.Done():
					}
				}()
				return
			}
			reply(id, testTaskPayload("ok-"+name, ""))
		}, nil)
		defer func() { _ = session.Close() }()

		var wg sync.WaitGroup
		cancelCtx, cancelCall := context.WithCancel(ctx)
		defer cancelCall()
		var cancelErr, normalErr error
		var normalRes *gomcp.CallToolResult
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, cancelErr = sc.CallTool(cancelCtx, &gomcp.CallToolParams{Name: "cancel"})
		}()
		go func() {
			defer wg.Done()
			normalRes, normalErr = sc.CallTool(ctx, &gomcp.CallToolParams{Name: "normal"})
		}()

		select {
		case <-cancelArrived:
		case <-ctx.Done():
			require.FailNow(t, "timed out waiting for canceled call")
		}
		cancelCall()
		release()
		select {
		case <-lateWritten:
		case <-ctx.Done():
			require.FailNow(t, "timed out waiting for late response")
		}
		wg.Wait()
		require.ErrorIs(t, cancelErr, context.Canceled)
		require.NoError(t, normalErr)
		assert.Equal(t, "done:ok-normal", normalRes.Content[0].(*gomcp.TextContent).Text)

		_, err := sc.CallTool(ctx, &gomcp.CallToolParams{Name: "final"})
		require.NoError(t, err)
		assert.Equal(t, taskState{}, taskStats(tasks))
	})

	t.Run("cancellation after rejection or acceptance", func(t *testing.T) {
		var onReadHook atomic.Pointer[func(jsonrpc.Message)]
		sc, session, tasks := startTestTaskSession(t, ctx, func(id jsonrpc.ID, name string, reply func(jsonrpc.ID, any)) {
			pad := "ok"
			if name == "big" {
				pad = strings.Repeat("X", 1024)
			}
			reply(id, testTaskPayload("cancel-"+name, pad))
		}, func(msg jsonrpc.Message) {
			if fn := onReadHook.Load(); fn != nil {
				(*fn)(msg)
			}
		})
		defer func() { _ = session.Close() }()

		for _, tc := range []struct {
			tool, metaKey  string
			maxBytes       int
			expectRetained bool
		}{
			{"big", internalTaskRejectedMeta, 256, false},
			{"ok", internalTaskTokenMeta, defaultMaxTaskHandoffBytes, true},
		} {
			tasks.mu.Lock()
			tasks.maxHandoffBytes = tc.maxBytes
			tasks.mu.Unlock()
			callCtx, callCancel := context.WithCancel(ctx)
			callDone := make(chan struct{})
			var retainedBefore atomic.Int64
			fn := func(msg jsonrpc.Message) {
				if resp, ok := msg.(*jsonrpc.Response); ok && strings.Contains(string(resp.Result), tc.metaKey) {
					retainedBefore.Store(int64(taskStats(tasks).retained))
					callCancel()
					<-callDone
				}
			}
			onReadHook.Store(&fn)
			_, err := sc.CallTool(callCtx, &gomcp.CallToolParams{Name: tc.tool})
			close(callDone)
			callCancel()
			require.ErrorIs(t, err, context.Canceled)
			assert.Equal(t, tc.expectRetained, retainedBefore.Load() > 0)
			assert.Equal(t, taskState{}, taskStats(tasks))
		}
	})

	t.Run("close during in-flight task rejects cleanly", func(t *testing.T) {
		callArrived, releaseResp := make(chan struct{}, 1), make(chan struct{})
		sc, oldSession, oldTasks := startTestTaskSession(t, ctx, func(id jsonrpc.ID, _ string, reply func(jsonrpc.ID, any)) {
			go func() {
				callArrived <- struct{}{}
				<-releaseResp
				reply(id, testTaskPayload("during-close", ""))
			}()
		}, nil)

		var gotRes *gomcp.CallToolResult
		var gotErr error
		callDone, closeDone := make(chan struct{}), make(chan error, 1)
		go func() {
			defer close(callDone)
			gotRes, gotErr = sc.CallTool(ctx, &gomcp.CallToolParams{Name: "slow"})
		}()
		select {
		case <-callArrived:
		case <-ctx.Done():
			require.FailNow(t, "timed out waiting for slow call")
		}

		_, err := oldSession.ListTools(ctx, nil)
		require.NoError(t, err)
		oldTasks.close()
		go func() { closeDone <- sc.Close(ctx) }()
		require.Eventually(t, func() bool {
			_, err := oldSession.ListTools(ctx, nil)
			return err != nil
		}, 5*time.Second, 2*time.Millisecond)

		replacement := &taskClient{created: make(map[string]taskHandoffEntry), pending: make(map[string]pendingTaskRequest), tokenPrefix: "new"}
		sc.setSessionWithTasks(nil, replacement)
		close(releaseResp)
		<-callDone
		require.NoError(t, <-closeDone)

		require.Error(t, gotErr)
		assert.True(t, isTaskExecutionError(gotErr), "expected taskExecutionError, got: %v", gotErr)
		assert.Nil(t, gotRes)
		assert.Equal(t, taskState{closed: true}, taskStats(oldTasks))
		assert.False(t, replacement.isClosed())
	})
}

type gateBody struct {
	io.ReadCloser

	onMatch func([]byte) bool
	onHit   func()
	once    sync.Once
}

func (g *gateBody) Read(p []byte) (int, error) {
	n, err := g.ReadCloser.Read(p)
	if n > 0 && g.onMatch != nil && g.onMatch(p[:n]) {
		g.once.Do(g.onHit)
	}
	return n, err
}

func TestTaskHandoffHTTPDuplicateAcrossStreams(t *testing.T) {
	t.Parallel()
	for _, dupMode := range []string{"text/event-stream", "application/json", "resumed-get"} {
		t.Run(dupMode, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()

			listIDCh := make(chan json.RawMessage, 1)
			callIDCh := make(chan json.RawMessage, 1)
			resumedCallIDCh := make(chan json.RawMessage, 1)
			getRewritten := make(chan struct{}, 1)
			releaseGet := make(chan struct{})
			var releaseOnce sync.Once
			release := func() { releaseOnce.Do(func() { close(releaseGet) }) }
			defer release()

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					w.Header().Set("Content-Type", "text/event-stream")
					rc := http.NewResponseController(w)
					_ = rc.Flush()
					if r.Header.Get("Last-Event-ID") == "call-prime" {
						// Resumed GET for tools/call: wait until the other GET claimed pending,
						// then deliver the duplicate CreateTaskResult and close without an event ID.
						select {
						case id := <-resumedCallIDCh:
							select {
							case <-getRewritten:
							case <-r.Context().Done():
								return
							}
							payload, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "result": testTaskPayload("dup", "")})
							_, _ = fmt.Fprintf(w, "data: %s\n\n", payload)
							_ = rc.Flush()
						case <-r.Context().Done():
						}
						return
					}
					// Complete the priming tools/list call, then keep GET open for dup_tool.
					select {
					case listID := <-listIDCh:
						listFrame, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": listID, "result": map[string]any{"resultType": "complete", "tools": []any{}}})
						_, _ = fmt.Fprintf(w, "data: %s\n\n", listFrame)
						_ = rc.Flush()
					case <-r.Context().Done():
						return
					}
					select {
					case id := <-callIDCh:
						// Send a colliding string ID first (must be ignored/dropped),
						// then the real numeric ID CreateTaskResult.
						strFrame, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": strings.TrimSpace(string(id)), "result": testTaskPayload("wrong", "")})
						numFrame, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "result": testTaskPayload("dup", "")})
						_, _ = fmt.Fprintf(w, "data: %s\n\ndata: %s\n\n", strFrame, numFrame)
						_ = rc.Flush()
						select {
						case <-releaseGet:
						case <-r.Context().Done():
						}
					case <-r.Context().Done():
					}
					return
				}
				var req struct {
					ID     json.RawMessage `json:"id"`
					Method string          `json:"method"`
					Params struct {
						TaskID string `json:"taskId"`
					} `json:"params"`
				}
				if json.NewDecoder(r.Body).Decode(&req) != nil || len(req.ID) == 0 {
					w.WriteHeader(http.StatusAccepted)
					return
				}
				writeJSON := func(result any) {
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
				}
				switch req.Method {
				case "server/discover":
					w.Header().Set("Mcp-Session-Id", "sess-1")
					writeJSON(map[string]any{"resultType": "complete", "supportedVersions": []string{"2026-07-28"}, "capabilities": map[string]any{"tools": map[string]any{}, "extensions": map[string]any{tasksExtension: map[string]any{}}}})
				case "tools/list":
					// End POST SSE after an event ID so go-sdk opens a resumed GET SSE stream.
					listIDCh <- req.ID
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = fmt.Fprint(w, "retry: 1\nid: prime-1\n\n")
				case "tools/call":
					callIDCh <- req.ID
					if dupMode == "resumed-get" {
						resumedCallIDCh <- req.ID
						w.Header().Set("Content-Type", "text/event-stream")
						_, _ = fmt.Fprint(w, "retry: 1\nid: call-prime\n\n")
						return
					}
					// Wait until GET has claimed pending and rewritten its frame (held before SDK delivery).
					select {
					case <-getRewritten:
					case <-r.Context().Done():
						return
					}
					if dupMode == "text/event-stream" {
						w.Header().Set("Content-Type", "text/event-stream")
						payload, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": testTaskPayload("dup", "")})
						_, _ = fmt.Fprintf(w, "data: %s\n\n", payload)
						return
					}
					writeJSON(testTaskPayload("dup", ""))
				case "tasks/get":
					writeJSON(completedTaskPayload(req.Params.TaskID, "done:"+req.Params.TaskID))
				default:
					writeJSON(map[string]any{"resultType": "complete"})
				}
			}))
			defer srv.Close()

			opts := &gomcp.ClientOptions{Capabilities: &gomcp.ClientCapabilities{}}
			opts.Capabilities.AddExtension(tasksExtension, nil)
			client := gomcp.NewClient(&gomcp.Implementation{Name: "test", Version: "1"}, opts)
			httpClient := srv.Client()
			sc := &sessionClient{experimentalTasks: true}
			tasks, err := sc.enableHTTPTasks(client, httpClient)
			require.NoError(t, err)
			innerRT := httpClient.Transport
			httpClient.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				resp, err := innerRT.RoundTrip(r)
				if err == nil && r.Method == http.MethodGet && r.Header.Get("Last-Event-ID") == "prime-1" && resp.StatusCode == http.StatusOK {
					resp.Body = &gateBody{
						ReadCloser: resp.Body,
						onMatch: func(buf []byte) bool {
							return bytes.Contains(buf, []byte(internalTaskTokenMeta))
						},
						onHit: func() {
							select {
							case getRewritten <- struct{}{}:
							default:
							}
							select {
							case <-releaseGet:
							case <-ctx.Done():
							}
						},
					}
				}
				return resp, err
			})

			session, err := client.Connect(ctx, &gomcp.StreamableClientTransport{
				Endpoint:   srv.URL,
				HTTPClient: httpClient,
			}, nil)
			require.NoError(t, err)
			defer func() {
				release()
				_ = session.Close()
			}()
			sc.setSessionWithTasks(session, tasks)

			// Prime the resumed GET SSE stream so it runs concurrently with tools/call.
			_, err = session.ListTools(ctx, nil)
			require.NoError(t, err)

			res, err := sc.CallTool(ctx, &gomcp.CallToolParams{Name: "dup_tool"})
			require.NoError(t, err)
			require.Len(t, res.Content, 1)
			assert.Equal(t, "done:dup", res.Content[0].(*gomcp.TextContent).Text)
			assert.Equal(t, taskState{}, taskStats(tasks))
		})
	}
}

func TestTaskHandoffHTTPNoReplayAndRecovery(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	var counts sync.Map
	var canceledTaskID atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				Name   string `json:"name"`
				TaskID string `json:"taskId"`
			} `json:"params"`
		}
		if json.NewDecoder(r.Body).Decode(&req) != nil || len(req.ID) == 0 {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		writeJSON := func(result any) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
		}
		switch req.Method {
		case "server/discover":
			writeJSON(map[string]any{"resultType": "complete", "supportedVersions": []string{"2026-07-28"}, "capabilities": map[string]any{"tools": map[string]any{}, "extensions": map[string]any{tasksExtension: map[string]any{}}}})
		case "tools/call":
			v, _ := counts.LoadOrStore(req.Params.Name, &atomic.Int32{})
			v.(*atomic.Int32).Add(1)
			bad := testTaskPayload("bad-meta", "")
			bad["ttlMs"] = "not-a-number"
			writeJSON(map[string]map[string]any{"big_tool": testTaskPayload("big", strings.Repeat("X", 2048)), "agg_tool": testTaskPayload("agg-task", ""), "bad_meta_tool": bad, "small_tool": testTaskPayload("small", "")}[req.Params.Name])
		case "tasks/cancel":
			canceledTaskID.Store(req.Params.TaskID)
			writeJSON(map[string]any{"resultType": "complete"})
		case "tasks/get":
			writeJSON(completedTaskPayload("small", "recovered"))
		default:
			writeJSON(map[string]any{"resultType": "complete"})
		}
	}))
	defer srv.Close()

	ts := NewRemoteToolsetWithAllowPrivateIPs("demo", srv.URL, "streamable", nil, nil, true, lifecycle.Policy{Restart: lifecycle.RestartOnFailure})
	ts.SetExperimentalTasks(true)
	require.NoError(t, ts.Start(ctx))
	defer func() { _ = ts.Stop(t.Context()) }()
	_, tasks := ts.mcpClient.(*remoteMCPClient).getSessionAndTasks()
	tasks.maxHandoffBytes = 512

	assertNoReplayErr := func(name string, wantErr error) {
		_, err := ts.callTool(ctx, tools.ToolCall{Function: tools.FunctionCall{Name: name, Arguments: "{}"}}, nil)
		require.Error(t, err)
		if wantErr != nil {
			require.ErrorIs(t, err, wantErr)
		}
		assert.True(t, isTaskExecutionError(err))
		v, _ := counts.Load(name)
		assert.Equal(t, int32(1), v.(*atomic.Int32).Load())
	}

	assertNoReplayErr("big_tool", errTaskHandoffLimitExceeded)

	heldOut, _, err := tasks.inspectResponse("tools/call", nil, makeTestTaskResponse(t, 99, "held", strings.Repeat("H", 240)))
	require.NoError(t, err)
	heldToken := extractMetaString(t, heldOut, internalTaskTokenMeta)
	heldBytes := taskStats(tasks).retained

	assertNoReplayErr("agg_tool", errTaskHandoffLimitExceeded)
	st := taskStats(tasks)
	assert.Equal(t, [2]int{heldBytes, 0}, [2]int{st.retained, st.cancelBytes})
	assert.Equal(t, "agg-task", canceledTaskID.Load())

	_, ok := tasks.takeCreatedTask(heldToken)
	require.True(t, ok)
	assertNoReplayErr("bad_meta_tool", nil)

	res, err := ts.callTool(ctx, tools.ToolCall{Function: tools.FunctionCall{Name: "small_tool", Arguments: "{}"}}, nil)
	require.NoError(t, err)
	assert.Equal(t, "recovered", res.Output)
	assert.Zero(t, taskStats(tasks).retained)
}

func TestTaskPollDelay(t *testing.T) {
	t.Parallel()
	const (
		maxDurationMs = math.MaxInt64 / int64(time.Millisecond)
		// 18446744073710 * 1e6 wraps uint64/int64 to a small positive duration (~448µs).
		wrapSmallPositiveMs = int64(18446744073710)
	)

	t.Run("defaults when unset or nonpositive", func(t *testing.T) {
		defaultClient := &taskClient{}
		customClient := &taskClient{defaultPollInterval: 250 * time.Millisecond}

		for _, tc := range []struct {
			name string
			task *taskData
		}{
			{name: "nil task", task: nil},
			{name: "nil hint", task: &taskData{}},
			{name: "zero", task: &taskData{PollIntervalMs: new(int64(0))}},
			{name: "negative", task: &taskData{PollIntervalMs: new(int64(-1))}},
			{name: "min int64", task: &taskData{PollIntervalMs: new(int64(math.MinInt64))}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				assert.Equal(t, defaultTaskPollInterval, defaultClient.pollDelay(tc.task))
				assert.Equal(t, 250*time.Millisecond, customClient.pollDelay(tc.task))
			})
		}
	})

	t.Run("positive hints including boundary and overflow", func(t *testing.T) {
		c := &taskClient{}
		for _, tc := range []struct {
			name string
			ms   int64
			want time.Duration
		}{
			{name: "one ms", ms: 1, want: time.Millisecond},
			{name: "normal", ms: 2500, want: 2500 * time.Millisecond},
			{name: "max representable ms", ms: maxDurationMs, want: time.Duration(maxDurationMs) * time.Millisecond},
			{name: "max representable ms plus one", ms: maxDurationMs + 1, want: time.Duration(math.MaxInt64)},
			{name: "wrap to small positive", ms: wrapSmallPositiveMs, want: time.Duration(math.MaxInt64)},
			{name: "max int64", ms: math.MaxInt64, want: time.Duration(math.MaxInt64)},
		} {
			t.Run(tc.name, func(t *testing.T) {
				got := c.pollDelay(&taskData{PollIntervalMs: new(tc.ms)})
				assert.Equal(t, tc.want, got)
			})
		}
	})
}

func TestTaskDeadline(t *testing.T) {
	t.Parallel()
	const (
		maxDurationMs       = math.MaxInt64 / int64(time.Millisecond)
		wrapSmallPositiveMs = int64(18446744073710)
	)

	t.Run("unset, nonpositive, or invalid createdAt", func(t *testing.T) {
		now := time.Now().UTC().Format(time.RFC3339Nano)
		for _, tc := range []struct {
			name string
			task *taskData
		}{
			{name: "nil task", task: nil},
			{name: "nil ttl", task: &taskData{CreatedAt: now}},
			{name: "zero ttl", task: &taskData{CreatedAt: now, TTLMs: new(int64(0))}},
			{name: "negative ttl", task: &taskData{CreatedAt: now, TTLMs: new(int64(-1))}},
			{name: "min int64 ttl", task: &taskData{CreatedAt: now, TTLMs: new(int64(math.MinInt64))}},
			{name: "empty createdAt", task: &taskData{TTLMs: new(int64(1000))}},
			{name: "invalid createdAt", task: &taskData{CreatedAt: "not-a-timestamp", TTLMs: new(int64(1000))}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				deadline, ok := taskDeadline(tc.task)
				assert.False(t, ok)
				assert.True(t, deadline.IsZero())
			})
		}
	})

	t.Run("normal, boundary, and oversized TTLs", func(t *testing.T) {
		createdAtStr := "2026-01-02T03:04:05.678901234Z"
		createdAt, err := time.Parse(time.RFC3339Nano, createdAtStr)
		require.NoError(t, err)

		maxBoundary := createdAt.Add(time.Duration(maxDurationMs) * time.Millisecond)

		for _, tc := range []struct {
			name string
			ms   int64
			want time.Time
		}{
			{
				name: "normal with subsecond carry",
				ms:   500,
				want: createdAt.Add(500 * time.Millisecond),
			},
			{
				name: "max representable duration ms",
				ms:   maxDurationMs,
				want: maxBoundary,
			},
			{
				name: "max representable duration ms plus one",
				ms:   maxDurationMs + 1,
				want: maxBoundary.Add(time.Millisecond),
			},
			{
				name: "wrap to small positive",
				ms:   wrapSmallPositiveMs,
				want: time.Unix(createdAt.Unix()+wrapSmallPositiveMs/1000, int64(createdAt.Nanosecond())+(wrapSmallPositiveMs%1000)*int64(time.Millisecond)).UTC(),
			},
			{
				name: "max int64",
				ms:   math.MaxInt64,
				want: time.Unix(createdAt.Unix()+math.MaxInt64/1000, int64(createdAt.Nanosecond())+(math.MaxInt64%1000)*int64(time.Millisecond)).UTC(),
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				got, ok := taskDeadline(&taskData{CreatedAt: createdAtStr, TTLMs: new(tc.ms)})
				require.True(t, ok)
				assert.True(t, got.Equal(tc.want), "got %v, want %v", got, tc.want)
				assert.True(t, got.After(createdAt))
			})
		}

		// Oversized TTL with a very old createdAt still does not spuriously expire.
		oldDeadline, ok := taskDeadline(&taskData{
			CreatedAt: "1700-01-01T00:00:00Z",
			TTLMs:     new(int64(math.MaxInt64)),
		})
		require.True(t, ok)
		assert.True(t, oldDeadline.After(time.Now()))
	})

	t.Run("withTaskDeadline preserves caller deadline and handles oversized TTL", func(t *testing.T) {
		task := &taskData{
			CreatedAt: time.Now().UTC().Format(time.RFC3339Nano),
			TTLMs:     new(int64(math.MaxInt64)),
		}

		callerCtx, callerCancel := context.WithTimeout(t.Context(), time.Second)
		defer callerCancel()
		callerDeadline, _ := callerCtx.Deadline()

		derived, cancel, hasTTL := withTaskDeadline(callerCtx, task)
		defer cancel()
		assert.False(t, hasTTL)
		gotDeadline, ok := derived.Deadline()
		require.True(t, ok)
		assert.Equal(t, callerDeadline, gotDeadline)

		// Without a caller deadline, oversized TTL sets a non-expired far-future deadline.
		_, hasCallerDeadline := t.Context().Deadline()
		require.False(t, hasCallerDeadline)
		noDeadlineCtx, noDeadlineCancel, hasTTL := withTaskDeadline(t.Context(), task)
		defer noDeadlineCancel()
		assert.True(t, hasTTL)
		require.NoError(t, noDeadlineCtx.Err())
		farDeadline, ok := noDeadlineCtx.Deadline()
		require.True(t, ok)
		assert.True(t, farDeadline.After(time.Now().Add(time.Hour)))
	})
}

func TestTasksTimingHintOverflow(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const (
			maxInt64            = int64(math.MaxInt64)
			maxDurationMs       = maxInt64 / int64(time.Millisecond)
			wrapSmallPositiveMs = int64(18446744073710)
		)

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		clientTransport, serverTransport := gomcp.NewInMemoryTransports()
		serverConn, err := serverTransport.Connect(ctx)
		require.NoError(t, err)

		var (
			mu        sync.Mutex
			getCounts = make(map[string]int)
			cancelled = make(map[string]chan struct{})
			serverWG  sync.WaitGroup
		)
		defer func() {
			cancel()
			_ = serverConn.Close()
			serverWG.Wait()
		}()
		recordGet := func(taskID string) int {
			mu.Lock()
			defer mu.Unlock()
			getCounts[taskID]++
			return getCounts[taskID]
		}
		getCount := func(taskID string) int {
			mu.Lock()
			defer mu.Unlock()
			return getCounts[taskID]
		}
		cancelCh := func(taskID string) chan struct{} {
			mu.Lock()
			defer mu.Unlock()
			ch, ok := cancelled[taskID]
			if !ok {
				ch = make(chan struct{})
				cancelled[taskID] = ch
			}
			return ch
		}

		serverWG.Go(func() {
			for {
				msg, err := serverConn.Read(ctx)
				if err != nil {
					return
				}
				req, ok := msg.(*jsonrpc.Request)
				if !ok || !req.IsCall() {
					continue
				}
				reply := func(result any) {
					raw, _ := json.Marshal(result)
					_ = serverConn.Write(ctx, &jsonrpc.Response{ID: req.ID, Result: raw})
				}
				now := time.Now().UTC().Format(time.RFC3339Nano)
				switch req.Method {
				case "server/discover":
					reply(map[string]any{
						"resultType":        "complete",
						"supportedVersions": []string{"2026-07-28"},
						"serverInfo":        map[string]any{"name": "test-timing-overflow", "version": "1.0.0"},
						"capabilities": map[string]any{
							"tools":      map[string]any{},
							"extensions": map[string]any{tasksExtension: map[string]any{}},
						},
					})
				case "initialize":
					reply(map[string]any{
						"protocolVersion": "2026-07-28",
						"serverInfo":      map[string]any{"name": "test-timing-overflow", "version": "1.0.0"},
						"capabilities": map[string]any{
							"tools":      map[string]any{},
							"extensions": map[string]any{tasksExtension: map[string]any{}},
						},
					})
				case "tools/call":
					var p struct {
						Name string `json:"name"`
					}
					_ = json.Unmarshal(req.Params, &p)
					switch p.Name {
					case "oversized_ttl_boundary":
						reply(map[string]any{
							"resultType":     "task",
							"taskId":         "task-ttl-boundary",
							"status":         "working",
							"createdAt":      now,
							"lastUpdatedAt":  now,
							"ttlMs":          maxDurationMs + 1,
							"pollIntervalMs": 5,
						})
					case "oversized_ttl_max":
						reply(map[string]any{
							"resultType":     "task",
							"taskId":         "task-ttl-max",
							"status":         "working",
							"createdAt":      now,
							"lastUpdatedAt":  now,
							"ttlMs":          maxInt64,
							"pollIntervalMs": 5,
						})
					case "oversized_poll_boundary":
						reply(map[string]any{
							"resultType":     "task",
							"taskId":         "task-poll-boundary",
							"status":         "working",
							"createdAt":      now,
							"lastUpdatedAt":  now,
							"ttlMs":          nil,
							"pollIntervalMs": maxDurationMs + 1,
						})
					case "oversized_poll_wrap_positive":
						reply(map[string]any{
							"resultType":     "task",
							"taskId":         "task-poll-wrap-pos",
							"status":         "working",
							"createdAt":      now,
							"lastUpdatedAt":  now,
							"ttlMs":          maxInt64,
							"pollIntervalMs": wrapSmallPositiveMs,
						})
					case "oversized_poll_short_ttl":
						reply(map[string]any{
							"resultType":     "task",
							"taskId":         "task-poll-short-ttl",
							"status":         "working",
							"createdAt":      now,
							"lastUpdatedAt":  now,
							"ttlMs":          30,
							"pollIntervalMs": maxInt64,
						})
					case "initially_terminal_oversized":
						reply(map[string]any{
							"resultType":     "task",
							"taskId":         "task-terminal-oversized",
							"status":         "completed",
							"createdAt":      now,
							"lastUpdatedAt":  now,
							"ttlMs":          maxInt64,
							"pollIntervalMs": maxInt64,
						})
					case "dynamic_poll_oversized":
						reply(map[string]any{
							"resultType":     "task",
							"taskId":         "task-dynamic-poll",
							"status":         "working",
							"createdAt":      now,
							"lastUpdatedAt":  now,
							"ttlMs":          maxInt64,
							"pollIntervalMs": 5,
						})
					}
				case "tasks/get":
					var p struct {
						TaskID string `json:"taskId"`
					}
					_ = json.Unmarshal(req.Params, &p)
					n := recordGet(p.TaskID)
					if p.TaskID == "task-dynamic-poll" && n == 1 {
						reply(map[string]any{
							"resultType":     "complete",
							"taskId":         p.TaskID,
							"status":         "working",
							"createdAt":      now,
							"lastUpdatedAt":  now,
							"ttlMs":          maxInt64,
							"pollIntervalMs": maxInt64,
						})
					} else {
						// Return a terminal result on expected final polls and on any unexpected
						// poll so an immediate-poll regression fails promptly instead of spinning.
						reply(map[string]any{
							"resultType":    "complete",
							"taskId":        p.TaskID,
							"status":        "completed",
							"createdAt":     now,
							"lastUpdatedAt": now,
							"ttlMs":         maxInt64,
							"result": map[string]any{
								"content": []any{map[string]any{"type": "text", "text": fmt.Sprintf("%s:%d", p.TaskID, n)}},
							},
						})
					}
				case "tasks/cancel":
					var p struct {
						TaskID string `json:"taskId"`
					}
					_ = json.Unmarshal(req.Params, &p)
					ch := cancelCh(p.TaskID)
					select {
					case <-ch:
					default:
						close(ch)
					}
					reply(map[string]any{"resultType": "complete"})
				}
			}
		})

		opts := &gomcp.ClientOptions{Capabilities: &gomcp.ClientCapabilities{}}
		opts.Capabilities.AddExtension(tasksExtension, nil)
		client := gomcp.NewClient(&gomcp.Implementation{Name: "test", Version: "1.0.0"}, opts)
		tasks, err := newTaskClient(client)
		require.NoError(t, err)

		session, err := client.Connect(ctx, &taskTransport{Transport: clientTransport, tasks: tasks}, nil)
		require.NoError(t, err)
		defer func() { _ = session.Close() }()

		sc := &sessionClient{
			session:           session,
			tasks:             tasks,
			experimentalTasks: true,
		}

		// 1. Oversized TTLs must not wrap into spurious expiry.
		for _, tc := range []struct {
			tool   string
			taskID string
		}{
			{tool: "oversized_ttl_boundary", taskID: "task-ttl-boundary"},
			{tool: "oversized_ttl_max", taskID: "task-ttl-max"},
		} {
			res, err := sc.CallTool(ctx, &gomcp.CallToolParams{Name: tc.tool})
			require.NoError(t, err, tc.tool)
			require.Len(t, res.Content, 1)
			assert.Equal(t, tc.taskID+":1", res.Content[0].(*gomcp.TextContent).Text)
		}

		// 2. Oversized pollIntervalMs must not wrap into immediate polling and must respect caller timeout + cancel.
		for _, tc := range []struct {
			tool   string
			taskID string
		}{
			{tool: "oversized_poll_boundary", taskID: "task-poll-boundary"},
			{tool: "oversized_poll_wrap_positive", taskID: "task-poll-wrap-pos"},
		} {
			ch := cancelCh(tc.taskID)
			callCtx, callCancel := context.WithTimeout(ctx, time.Hour)
			_, err := sc.CallTool(callCtx, &gomcp.CallToolParams{Name: tc.tool})
			callCancel()
			require.ErrorIs(t, err, context.DeadlineExceeded, tc.tool)
			assert.Zero(t, getCount(tc.taskID), "oversized pollIntervalMs must not trigger immediate polls (%s)", tc.tool)
			select {
			case <-ch:
			case <-ctx.Done():
				t.Fatalf("timed out waiting for best-effort cancel of %s", tc.taskID)
			}
		}

		// 3. Oversized pollIntervalMs with a short TTL still expires at the TTL without polling.
		_, err = sc.CallTool(ctx, &gomcp.CallToolParams{Name: "oversized_poll_short_ttl"})
		require.ErrorContains(t, err, "expired after TTL")
		assert.True(t, isTaskExecutionError(err))
		assert.Zero(t, getCount("task-poll-short-ttl"))

		// 4. Initially terminal task retrieves immediately even with oversized pollIntervalMs and TTLMs.
		termStart := time.Now()
		termCtx, termCancel := context.WithTimeout(ctx, time.Second)
		res, err := sc.CallTool(termCtx, &gomcp.CallToolParams{Name: "initially_terminal_oversized"})
		termCancel()
		require.NoError(t, err)
		assert.Equal(t, termStart, time.Now())
		require.Len(t, res.Content, 1)
		assert.Equal(t, "task-terminal-oversized:1", res.Content[0].(*gomcp.TextContent).Text)

		// 5. Dynamic pollIntervalMs update to an oversized hint stops further immediate polls.
		dynCancelCh := cancelCh("task-dynamic-poll")
		dynCtx, dynCancel := context.WithTimeout(ctx, time.Hour)
		_, err = sc.CallTool(dynCtx, &gomcp.CallToolParams{Name: "dynamic_poll_oversized"})
		dynCancel()
		require.ErrorIs(t, err, context.DeadlineExceeded)
		assert.Equal(t, 1, getCount("task-dynamic-poll"))
		select {
		case <-dynCancelCh:
		case <-ctx.Done():
			t.Fatal("timed out waiting for best-effort cancel of task-dynamic-poll")
		}
	})
}
