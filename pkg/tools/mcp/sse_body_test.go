package mcp

import (
	"encoding/json"
	"io"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTaskSSEFraming(t *testing.T) {
	t.Parallel()
	transport := &taskHTTPTransport{tasks: &taskClient{}, pendingMethods: map[string]string{"7": "tools/list"}}
	const response = "data: {\"jsonrpc\":\"2.0\",\"id\":7,\"result\":{}}"
	r := &chunkedReader{chunks: []string{
		"\uFEFFid: 42\r", "\nretry: 1000\revent: message\r", response + "\r", "\n\r\n", response,
	}}
	body := transport.wrapSSE(io.NopCloser(r), "")
	defer body.Close()
	data, err := io.ReadAll(body)
	require.NoError(t, err)
	assert.Equal(t, "id: 42\nretry: 1000\nevent: message\n"+response+"\n\n"+response, string(data))
	assert.Empty(t, transport.pendingMethods)
}

func TestSSEInspectorOnlyReceivesCompleteMessages(t *testing.T) {
	t.Parallel()
	const message = "data: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{}}"
	input := "event: custom\n" + message + "\n\n" + "data: malformed\n\n" + message + "\n\n" + message
	calls := 0
	body := newSSEBody(io.NopCloser(strings.NewReader(input)), "test", func(msg jsonrpc.Message) (jsonrpc.Message, bool, error) {
		calls++
		return msg, false, nil
	})
	defer body.Close()
	output, err := io.ReadAll(body)
	require.NoError(t, err)
	assert.Equal(t, input, string(output))
	assert.Equal(t, 1, calls)
}

func TestTaskSSEResponseRouting(t *testing.T) {
	t.Parallel()
	const headers = "id: 42\nretry: 1000\nevent: message\ndata: "
	const response = `{"jsonrpc":"2.0","id":7,"result":{"resultType":"task","taskId":"job-7","status":"working","createdAt":"2026-01-01T00:00:00Z","lastUpdatedAt":"2026-01-01T00:00:00Z","ttlMs":60000}}`
	for _, tc := range []struct {
		name, tracked, stream string
	}{
		{"resumed", "tools/call", ""},
		{"different stream", "tools/call", "tools/list"},
		{"unsupported request", "tools/list", "tools/call"},
		{"untracked GET resume", "", ""},
		{"untracked POST", "", "tools/call"},
		{"unsupported POST", "", "tools/list"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tasks := &taskClient{created: make(map[string]*taskData), tokenPrefix: "test"}
			transport := &taskHTTPTransport{tasks: tasks, pendingMethods: map[string]string{"8": "tools/list"}}
			if tc.tracked != "" {
				transport.trackPendingMethod("7", tc.tracked)
			}
			body := transport.wrapSSE(io.NopCloser(strings.NewReader(headers+response+"\n\n")), tc.stream)
			defer body.Close()
			data, err := io.ReadAll(body)
			assert.Equal(t, map[string]string{"8": "tools/list"}, transport.pendingMethods)
			switch {
			case tc.tracked == "" && tc.stream == "":
				require.NoError(t, err)
				assert.Equal(t, headers+response+"\n\n", string(data))
				assert.Empty(t, tasks.created)
				return
			case tc.tracked == "tools/list" || (tc.tracked == "" && tc.stream == "tools/list"):
				require.ErrorContains(t, err, `unexpected CreateTaskResult for method "tools/list"`)
				assert.Empty(t, data)
				assert.Empty(t, tasks.created)
				return
			}
			require.NoError(t, err)
			payload, ok := strings.CutPrefix(string(data), headers)
			require.True(t, ok, "lost SSE metadata in %q", data)
			payload, ok = strings.CutSuffix(payload, "\n\n")
			require.True(t, ok)
			var msg struct {
				ID     int `json:"id"`
				Result struct {
					Meta map[string]string `json:"_meta"`
				} `json:"result"`
			}
			require.NoError(t, json.Unmarshal([]byte(payload), &msg))
			assert.Equal(t, 7, msg.ID)
			assert.NotContains(t, payload, "job-7")
			task, ok := tasks.takeCreatedTask(msg.Result.Meta[internalTaskTokenMeta])
			require.True(t, ok)
			assert.Equal(t, "job-7", task.TaskID)
		})
	}
}
