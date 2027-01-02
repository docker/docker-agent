package runtime

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/environment"
	"github.com/docker/docker-agent/pkg/model/provider/options"
	"github.com/docker/docker-agent/pkg/model/provider/providers"
	"github.com/docker/docker-agent/pkg/modelsdev"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/team"
	"github.com/docker/docker-agent/pkg/tools"
)

// compactOnFakeBedrock runs a manual compaction of history on Bedrock. The fake endpoint
// answers like Converse: 400 for tool blocks without toolConfig, and 403 for a
// request it would have accepted. It returns the error the user sees.
func compactOnFakeBedrock(t *testing.T, history ...chat.Message) string {
	t.Helper()
	reply := func(req *http.Request, status int, kind, message string) *http.Response {
		header := http.Header{"Content-Type": []string{"application/json"}, "X-Amzn-Errortype": []string{kind}}
		return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(strings.NewReader(`{"message":"` + message + `"}`)), Request: req}
	}
	transport := options.WithHTTPTransportWrapper(func(http.RoundTripper) http.RoundTripper {
		return roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			body, err := io.ReadAll(req.Body)
			if err != nil {
				return nil, err
			}
			var request map[string]json.RawMessage
			if err := json.Unmarshal(body, &request); err != nil {
				return nil, err
			}
			messages := string(request["messages"])
			if _, ok := request["toolConfig"]; !ok && (strings.Contains(messages, `"toolUse"`) || strings.Contains(messages, `"toolResult"`)) {
				return reply(req, http.StatusBadRequest, "ValidationException", "The toolConfig field must be defined when using toolUse and toolResult content blocks."), nil
			}
			return reply(req, http.StatusForbidden, "AccessDeniedException", "request accepted"), nil
		})
	})
	env := environment.NewMapEnvProvider(map[string]string{"AWS_BEARER_TOKEN_BEDROCK": "token", "AWS_REGION": "us-east-1"})
	model, err := providers.NewDefaultRegistry().New(t.Context(), &latest.ModelConfig{Provider: "amazon-bedrock", Model: "anthropic.claude-sonnet-4-6"}, env, transport)
	require.NoError(t, err)

	list := tools.Tool{Name: "list_directory", Parameters: map[string]any{"type": "object"}}
	root := agent.New("root", "You are terse.", agent.WithModel(model), agent.WithTools(list))
	rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root)), WithModelStore(mockModelStoreWithCostAndLimit{limit: 40_000, cost: modelsdev.Cost{Input: 1, Output: 2}}))
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, rt.Close()) })

	var items []session.Item
	for _, msg := range history {
		items = append(items, session.NewMessageItem(&session.Message{Message: msg}))
	}
	events := make(chan Event, 128)
	rt.Summarize(t.Context(), session.New(session.WithMessages(items)), "", NewChannelSink(events))
	close(events)
	var seen []string
	for ev := range events {
		switch e := ev.(type) {
		case *ErrorEvent:
			seen = append(seen, e.Error)
		case *WarningEvent:
			seen = append(seen, e.Message)
		}
	}
	return strings.Join(seen, "\n")
}

func TestBugBedrockCompactionWithToolHistory(t *testing.T) {
	t.Parallel()
	background := strings.Repeat("background ", 6_000)

	t.Run("control: history without tool calls", func(t *testing.T) {
		t.Parallel()
		got := compactOnFakeBedrock(t,
			chat.Message{Role: chat.MessageRoleUser, Content: background},
			chat.Message{Role: chat.MessageRoleAssistant, Content: "noted"},
			chat.Message{Role: chat.MessageRoleUser, Content: background},
		)
		assert.Contains(t, got, "request accepted")
	})
	t.Run("history with a tool call", func(t *testing.T) {
		t.Parallel()
		got := compactOnFakeBedrock(t,
			chat.Message{Role: chat.MessageRoleUser, Content: "list the files"},
			chat.Message{Role: chat.MessageRoleAssistant, ToolCalls: []tools.ToolCall{{ID: "t1", Type: "function", Function: tools.FunctionCall{Name: "list_directory", Arguments: `{}`}}}},
			chat.Message{Role: chat.MessageRoleTool, ToolCallID: "t1", Content: "main.go"},
			chat.Message{Role: chat.MessageRoleAssistant, Content: "one file"},
			chat.Message{Role: chat.MessageRoleUser, Content: background},
		)
		assert.Contains(t, got, "request accepted")
	})
}
