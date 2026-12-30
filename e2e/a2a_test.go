package e2e_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	a2aserver "github.com/docker/docker-agent/pkg/a2a"
	"github.com/docker/docker-agent/pkg/config"
)

// a2aResponse is a simplified representation of a JSON-RPC response
// that only captures the fields we care about in tests.
type a2aResponse struct {
	Jsonrpc string `json:"jsonrpc"`
	ID      string `json:"id"`
	Error   any    `json:"error,omitempty"`

	// Result holds the produced event, e.g. the task with its artifacts.
	Result *a2a.StreamResponse `json:"result,omitempty"`
}

// textParts returns all text parts across every artifact in the response.
func (r *a2aResponse) textParts() []string {
	if r.Result == nil {
		return nil
	}
	task, ok := r.Result.Event.(*a2a.Task)
	if !ok {
		return nil
	}
	var texts []string
	for _, a := range task.Artifacts {
		for _, p := range a.Parts {
			if _, ok := p.Content.(a2a.Text); ok {
				texts = append(texts, p.Text())
			}
		}
	}
	return texts
}

func TestA2AServer_AgentCard(t *testing.T) {
	t.Parallel()

	_, runConfig := startRecordingAIProxy(t)
	agentCard := startA2AServer(t, "testdata/basic.yaml", runConfig)

	assert.Equal(t, "basic", agentCard.Name)
	assert.NotEmpty(t, agentCard.Description)
	require.Len(t, agentCard.SupportedInterfaces, 1)
	assert.Equal(t, a2a.TransportProtocolJSONRPC, agentCard.SupportedInterfaces[0].ProtocolBinding)
	assert.Contains(t, agentCard.SupportedInterfaces[0].URL, "/invoke")
	assert.True(t, agentCard.Capabilities.Streaming)
	assert.NotEmpty(t, agentCard.Version)
}

func TestA2AServer_Invoke(t *testing.T) {
	t.Parallel()

	_, runConfig := startRecordingAIProxy(t)
	agentCard := startA2AServer(t, "testdata/basic.yaml", runConfig)

	resp := sendA2AMessage(t, invokeURL(t, agentCard), "test-request-1", "msg-1", "What is 2+2? Answer with just the number.")

	assert.Equal(t, "2.0", resp.Jsonrpc)
	assert.Equal(t, "test-request-1", resp.ID)
	assert.Nil(t, resp.Error)
	require.NotNil(t, resp.Result)

	texts := resp.textParts()
	require.NotEmpty(t, texts)
	for _, text := range texts {
		assert.Equal(t, "4", text)
	}
}

func TestA2AServer_MultipleRequests(t *testing.T) {
	t.Parallel()

	_, runConfig := startRecordingAIProxy(t)
	agentCard := startA2AServer(t, "testdata/basic.yaml", runConfig)

	messages := []string{
		"Say 'hello' in one word.",
		"Say 'goodbye' in one word.",
	}

	for i, message := range messages {
		t.Run(fmt.Sprintf("request_%d", i), func(t *testing.T) {
			requestID := fmt.Sprintf("test-request-%d", i)
			msgID := fmt.Sprintf("msg-%d", i)

			resp := sendA2AMessage(t, invokeURL(t, agentCard), requestID, msgID, message)

			assert.Equal(t, requestID, resp.ID)
			assert.Nil(t, resp.Error)
			assert.NotNil(t, resp.Result)
		})
	}
}

func TestA2AServer_MultiAgent(t *testing.T) {
	t.Parallel()

	_, runConfig := startRecordingAIProxy(t)
	agentCard := startA2AServer(t, "testdata/multi.yaml", runConfig)

	resp := sendA2AMessage(t, invokeURL(t, agentCard), "test-multi-1", "msg-multi-1", "Say hello.")

	assert.Equal(t, "test-multi-1", resp.ID)
	assert.Nil(t, resp.Error)
	require.NotNil(t, resp.Result)

	texts := resp.textParts()
	require.NotEmpty(t, texts)
	assert.Contains(t, texts[len(texts)-1], "Hello")
}

// invokeURL returns the JSON-RPC endpoint advertised by the agent card.
func invokeURL(t *testing.T, card a2a.AgentCard) string {
	t.Helper()

	require.NotEmpty(t, card.SupportedInterfaces)
	return card.SupportedInterfaces[0].URL
}

// sendA2AMessage sends a SendMessage JSON-RPC request and returns the parsed response.
func sendA2AMessage(t *testing.T, url, requestID, messageID, text string) a2aResponse {
	t.Helper()

	message := a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart(text))
	message.ID = messageID
	body, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      requestID,
		"method":  "SendMessage",
		"params":  &a2a.SendMessageRequest{Message: message},
	})
	require.NoError(t, err)

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url, bytes.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(a2a.SvcParamVersion, string(a2a.Version))

	resp, err := newTestHTTPClient(t).Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()

	require.Equal(t, http.StatusOK, resp.StatusCode)

	data, err := io.ReadAll(resp.Body)
	require.NoError(t, err)

	var parsed a2aResponse
	require.NoError(t, json.Unmarshal(data, &parsed))

	return parsed
}

func startA2AServer(t *testing.T, agentFile string, runConfig *config.RuntimeConfig) a2a.AgentCard {
	t.Helper()

	// Not ":0": on macOS that dual-stack bind can take a port another test
	// already holds on 127.0.0.1, which then answers our requests.
	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)

	sessionDB := newEmptySessionDB(t)

	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = a2aserver.Run(t.Context(), agentFile, "root", sessionDB, runConfig, ln, a2aserver.RunOptions{})
	}()
	// Run stops when t.Context() is canceled (just before cleanups run);
	// closing the listener also covers the window before Serve starts. Wait
	// for Run to return so session.db is closed before t.TempDir cleanup
	// removes it — Windows refuses to delete open files.
	t.Cleanup(func() {
		_ = ln.Close()
		select {
		case <-done:
		case <-time.After(30 * time.Second):
			t.Fatal("A2A server did not stop during cleanup")
		}
	})

	serverURL := "http://" + ln.Addr().String()

	cardReq, err := http.NewRequestWithContext(t.Context(), http.MethodGet, serverURL+a2asrv.WellKnownAgentCardPath, http.NoBody)
	require.NoError(t, err)

	resp, err := newTestHTTPClient(t).Do(cardReq)
	require.NoError(t, err)
	defer resp.Body.Close()

	require.Equal(t, http.StatusOK, resp.StatusCode)

	var agentCard a2a.AgentCard
	err = json.NewDecoder(resp.Body).Decode(&agentCard)
	require.NoError(t, err)

	return agentCard
}
