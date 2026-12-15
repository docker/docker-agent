package mcp

import (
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
