package telemetry

import (
	"encoding/json"
	"log/slog"
	"regexp"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"

	"github.com/docker/docker-agent/pkg/ahphost/internal/ahptest"
	"github.com/docker/docker-agent/pkg/ahphost/protocol"
)

// rawMessage is a JSON-RPC message as the raw client reads it.
type rawMessage struct {
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
	Result json.RawMessage `json:"result"`
	Error  json.RawMessage `json:"error"`
}

// rawClient speaks JSON-RPC directly: the Go SDK drops otlp/* notifications.
type rawClient struct {
	t  *testing.T
	ws *websocket.Conn
	id int
}

func dialRaw(t *testing.T, url string) *rawClient {
	t.Helper()
	ws, resp, err := websocket.DefaultDialer.DialContext(t.Context(), url, nil)
	require.NoError(t, err)
	_ = resp.Body.Close()
	t.Cleanup(func() { _ = ws.Close() })
	return &rawClient{t: t, ws: ws}
}

// call sends a request and returns its result, skipping notifications.
func (c *rawClient) call(method string, params any) json.RawMessage {
	c.t.Helper()
	c.id++
	require.NoError(c.t, c.ws.WriteJSON(map[string]any{"jsonrpc": "2.0", "id": c.id, "method": method, "params": params}))
	for {
		msg := c.read()
		if msg.Method == "" {
			require.Nil(c.t, msg.Error)
			return msg.Result
		}
	}
}

func (c *rawClient) read() rawMessage {
	c.t.Helper()
	require.NoError(c.t, c.ws.SetReadDeadline(time.Now().Add(ahptest.WaitTimeout)))
	var msg rawMessage
	require.NoError(c.t, c.ws.ReadJSON(&msg))
	return msg
}

// await reads until a notification of method, and returns its payload.
func (c *rawClient) await(method string, match func(string) bool) string {
	c.t.Helper()
	for {
		msg := c.read()
		if msg.Method != method {
			continue
		}
		var params struct {
			Payload json.RawMessage `json:"payload"`
		}
		require.NoError(c.t, json.Unmarshal(msg.Params, &params))
		if match(string(params.Payload)) {
			return string(params.Payload)
		}
	}
}

func TestTelemetryChannelsRelayOTLP(t *testing.T) {
	h := ahptest.Serve(t, func(s *protocol.Server) {
		relay, err := Start(t.Context(), s.Hub(), 20*time.Millisecond)
		require.NoError(t, err)
		relay.Register(s)
	})

	c := dialRaw(t, h.URL)
	var init ahptypes.InitializeResult
	require.NoError(t, json.Unmarshal(c.call("initialize", ahptypes.InitializeParams{
		Channel: ahptypes.RootResourceURI, ProtocolVersions: []string{"1.0.0"}, ClientId: ahptest.ClientID,
	}), &init))
	require.NotNil(t, init.Telemetry)
	assert.Equal(t, tracesChannel, *init.Telemetry.Traces)
	c.call("subscribe", ahptypes.SubscribeParams{Channel: tracesChannel})
	c.call("subscribe", ahptypes.SubscribeParams{Channel: logsChannel})

	_, span := otel.Tracer("github.com/docker/docker-agent/pkg/ahphost/telemetry").Start(t.Context(), "ahp-test-span")
	span.End()
	traces := c.await("otlp/exportTraces", func(p string) bool { return regexp.MustCompile(`ahp-test-span`).MatchString(p) })
	assert.Regexp(t, `"traceId":"[0-9a-f]{32}"`, traces, "OTLP/JSON spells IDs in hex")
	assert.Regexp(t, `"kind":\d`, traces, "and enums as numbers")

	slog.Info("ahp test log line")
	logs := c.await("otlp/exportLogs", func(p string) bool { return regexp.MustCompile(`ahp test log line`).MatchString(p) })
	assert.Contains(t, logs, `"severityNumber":9`)
}
