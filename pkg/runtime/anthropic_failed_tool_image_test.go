package runtime

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	gomcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/environment"
	"github.com/docker/docker-agent/pkg/model/provider/providers"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/team"
	"github.com/docker/docker-agent/pkg/tools/mcp"
)

const askForScreenshot = `event: message_start
data: {"type":"message_start","message":{"id":"m1","type":"message","role":"assistant","model":"m","content":[],"stop_reason":null,"usage":{"input_tokens":1,"output_tokens":1}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":"%s","input":{}}}

event: content_block_stop
data: {"type":"content_block_stop","index":0}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":5}}

event: message_stop
data: {"type":"message_stop"}

`

const plainAnswer = `event: message_start
data: {"type":"message_start","message":{"id":"resp-1","type":"message","role":"assistant","model":"served-model","content":[],"stop_reason":null,"usage":{"input_tokens":100,"cache_read_input_tokens":900,"cache_creation_input_tokens":0,"output_tokens":1}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hi"}}

event: content_block_stop
data: {"type":"content_block_stop","index":0}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"input_tokens":100,"cache_read_input_tokens":900,"cache_creation_input_tokens":0,"output_tokens":5}}

event: message_stop
data: {"type":"message_stop"}

`

// One MCP tool returns a screenshot; the fake API applies the rule quoted in issue 4671.
func TestBugFailedToolWithScreenshot(t *testing.T) {
	for _, failed := range []bool{false, true} {
		t.Run(fmt.Sprintf("isError=%v", failed), func(t *testing.T) {
			mcpServer := gomcp.NewServer(&gomcp.Implementation{Name: "browser", Version: "1"}, nil)
			mcpServer.AddTool(&gomcp.Tool{Name: "click", InputSchema: map[string]any{"type": "object"}},
				func(context.Context, *gomcp.CallToolRequest) (*gomcp.CallToolResult, error) {
					return &gomcp.CallToolResult{IsError: failed, Content: []gomcp.Content{
						&gomcp.TextContent{Text: "button not found"},
						&gomcp.ImageContent{MIMEType: "image/png", Data: []byte("\x89PNG\r\n\x1a\n0000")},
					}}, nil
				})
			mcpHTTP := httptest.NewServer(gomcp.NewStreamableHTTPHandler(func(*http.Request) *gomcp.Server { return mcpServer }, nil))
			t.Cleanup(mcpHTTP.Close)

			var calls, rejected, sawResult, sawImage, sawError, sawErrorText, sawNonTextError atomic.Int32
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				var body struct {
					Tools    []struct{ Name string }
					Messages []struct{ Content json.RawMessage }
				}
				_ = json.Unmarshal(raw, &body)
				for _, m := range body.Messages {
					var blocks []struct {
						Type    string
						IsError bool `json:"is_error"`
						Content json.RawMessage
					}
					_ = json.Unmarshal(m.Content, &blocks)
					for _, b := range blocks {
						if b.Type != "tool_result" {
							continue
						}
						sawResult.Add(1)
						if b.IsError {
							sawError.Add(1)
						}
						var inner []struct{ Type string }
						_ = json.Unmarshal(b.Content, &inner)
						for _, c := range inner {
							if b.IsError && c.Type == "text" {
								sawErrorText.Add(1)
							}
							if c.Type == "image" {
								sawImage.Add(1)
							}
							if b.IsError && c.Type != "text" {
								sawNonTextError.Add(1)
								rejected.Add(1)
								w.Header().Set("Content-Type", "application/json")
								w.WriteHeader(http.StatusBadRequest)
								fmt.Fprint(w, `{"type":"error","error":{"type":"invalid_request_error","message":"messages.2.content.0.tool_result: all content must be type `+"`text` if `is_error`"+` is true"}}`)
								return
							}
						}
					}
				}
				w.Header().Set("Content-Type", "text/event-stream")
				if calls.Add(1) == 1 {
					name := "click"
					for _, tool := range body.Tools {
						if tool.Name != "" {
							name = tool.Name
						}
					}
					fmt.Fprintf(w, askForScreenshot, name)
					return
				}
				fmt.Fprint(w, plainAnswer)
			}))
			t.Cleanup(api.Close)

			env := environment.NewMapEnvProvider(map[string]string{"ANTHROPIC_API_KEY": "k"})
			model, err := providers.NewDefaultRegistry().New(t.Context(), &latest.ModelConfig{Provider: "anthropic", Model: "claude-sonnet-4-5", BaseURL: api.URL}, env)
			require.NoError(t, err)
			toolset := mcp.NewRemoteToolsetWithAllowPrivateIPs("browser", mcpHTTP.URL, "streamable", nil, nil, true)
			root := agent.New("root", "root agent", agent.WithModel(model), agent.WithToolSets(toolset))
			rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root)), WithSessionCompaction(false), WithModelStore(mockModelStore{}))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, rt.Close()) })

			sess := session.New(session.WithTitle("t"), session.WithUserMessage("click it"), session.WithToolsApproved(true))
			var failures []string
			run := func() {
				for ev := range rt.RunStream(t.Context(), sess) {
					if e, ok := ev.(*ErrorEvent); ok {
						failures = append(failures, e.Error)
					}
				}
			}
			run()
			sess.AddMessage(session.UserMessage("never mind, just say hi"))
			run()
			require.Positive(t, sawResult.Load(), "the tool ran")
			if failed {
				assert.Positive(t, sawError.Load(), "failed result must retain is_error")
				assert.Positive(t, sawErrorText.Load(), "failed result must contain text")
				assert.Zero(t, sawNonTextError.Load(), "failed result must contain only text")
			} else {
				assert.Positive(t, sawImage.Load(), "successful result must contain the image")
				assert.Zero(t, sawError.Load())
			}
			assert.Zero(t, rejected.Load(), "requests rejected by the API")
			assert.Empty(t, failures)
		})
	}
}
