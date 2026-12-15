package agui

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/environment"
	"github.com/docker/docker-agent/pkg/model/provider/openai"
	"github.com/docker/docker-agent/pkg/session"
)

// sentToolSchemas sends the state tools to an OpenAI client of api and
// returns each tool as the request carried it.
func sentToolSchemas(t *testing.T, api string) map[string]map[string]any {
	t.Helper()
	var sent []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sent, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer server.Close()
	client, err := openai.NewClient(t.Context(), &latest.ModelConfig{
		Provider: "openai", Model: "state-schema-test", BaseURL: server.URL,
		ProviderOpts: map[string]any{"api_type": api, "transport": "sse"},
	}, environment.NewMapEnvProvider(map[string]string{"OPENAI_API_KEY": "test"}))
	require.NoError(t, err)
	defer client.Close()

	list, err := (&stateToolSet{state: newSharedState(mustState(t, `{}`), false), sess: session.New()}).Tools(t.Context())
	require.NoError(t, err)
	stream, err := client.CreateChatCompletionStream(t.Context(), []chat.Message{{Role: chat.MessageRoleUser, Content: "go"}}, list)
	require.NoError(t, err)
	for {
		if _, err := stream.Recv(); err != nil {
			break
		}
	}
	stream.Close()

	var request struct {
		Tools []map[string]any `json:"tools"`
	}
	require.NoError(t, json.Unmarshal(sent, &request), string(sent))
	out := make(map[string]map[string]any)
	for _, tool := range request.Tools {
		if fn, ok := tool["function"].(map[string]any); ok {
			tool = fn
		}
		out[tool["name"].(string)] = tool
	}
	return out
}

// The state tools take any JSON value through the OpenAI schema conversion:
// non-empty objects and nested arrays too, with strict mode off where the API
// enforces it.
func TestStateTools_OpenAISchemaTakesAnyJSON(t *testing.T) {
	t.Parallel()

	values := []string{`{}`, `{"plan":{"steps":[{"title":"draft","done":false}]}}`, `[[1,2],[{"a":[null]}]]`, `"text"`, `1.5`, `true`, `null`}
	for _, api := range []string{"openai_responses", "openai_chatcompletions"} {
		t.Run(api, func(t *testing.T) {
			t.Parallel()
			sent := sentToolSchemas(t, api)
			for _, name := range stateToolNames {
				tool, ok := sent[name]
				require.True(t, ok, name)
				if api == "openai_responses" {
					assert.Equal(t, false, tool["strict"], name)
				}
				raw, err := json.Marshal(tool["parameters"])
				require.NoError(t, err)
				var schema jsonschema.Schema
				require.NoError(t, json.Unmarshal(raw, &schema), name)
				resolved, err := schema.Resolve(nil)
				require.NoError(t, err, name)

				for _, value := range values {
					args := `{"state":` + value + `}`
					if name == updateStateTool {
						// The conversion makes every member required, nullable.
						args = `{"patch":[{"op":"add","path":"/a","from":null,"value":` + value + `}]}`
					}
					var instance any
					require.NoError(t, json.Unmarshal([]byte(args), &instance))
					assert.NoError(t, resolved.Validate(instance), "%s %s", name, args)
					result := runStateTool(t, newSharedState(mustState(t, `{}`), false), name, args)
					assert.False(t, result.IsError, "%s %s: %s", name, args, result.Output)
				}
			}
		})
	}
}
