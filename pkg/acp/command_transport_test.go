package acp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/config"
	"github.com/docker/docker-agent/pkg/modelsdev"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/skills"
	"github.com/docker/docker-agent/pkg/team"
	"github.com/docker/docker-agent/pkg/teamloader"
	skillstool "github.com/docker/docker-agent/pkg/tools/builtin/skills"
)

func TestSessionCommandOrderWriterInterleavesSessions(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	w := &sessionCommandOrderWriter{output: &out, pending: make(map[acp.SessionId][]byte)}
	write := func(message string) {
		t.Helper()
		p := []byte(message + "\n")
		n, err := w.Write(p)
		require.NoError(t, err)
		require.Equal(t, len(p), n)
		// The SDK may reuse its input buffer after Write returns.
		clear(p)
	}
	update := func(id, name string) string {
		return fmt.Sprintf(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":%q,"update":{"sessionUpdate":"available_commands_update","availableCommands":[{"name":%q,"description":"demo"}]}}}`, id, name)
	}
	response := func(id int, sessionID string) string {
		return fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"result":{"sessionId":%q}}`, id, sessionID)
	}

	w.deferForNewSession("a")
	w.deferForNewSession("b")
	write(update("a", "old"))
	write(update("b", "b"))
	write(update("a", "latest"))
	otherUpdate := `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"a","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"hello"}}}}`
	otherResponse := `{"jsonrpc":"2.0","id":9,"result":{}}`
	write(otherUpdate)
	write(update("existing", "existing"))
	write(otherResponse)
	require.Equal(t, otherUpdate+"\n"+update("existing", "existing")+"\n"+otherResponse+"\n", out.String())
	out.Reset()

	write(response(2, "b"))
	write(response(1, "a"))
	write(update("b", "refresh"))
	require.Equal(t, response(2, "b")+"\n"+update("b", "b")+"\n"+response(1, "a")+"\n"+update("a", "latest")+"\n"+update("b", "refresh")+"\n", out.String())
	require.Empty(t, w.pending)
}

func commandUpdateFrame(id, name, desc string) string {
	return fmt.Sprintf(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":%q,"update":{"sessionUpdate":"available_commands_update","availableCommands":[{"name":%q,"description":%q}]}}}`+"\n", id, name, desc)
}

func newSessionResponseFrame(id int, sessionID string) string {
	return fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"result":{"sessionId":%q}}`+"\n", id, sessionID)
}

func TestSessionCommandOrderWriterBoundsCombinedFrames(t *testing.T) {
	t.Parallel()
	frameA := commandUpdateFrame("a", "cmd-a", "demo")
	frameB := commandUpdateFrame("b", "cmd-b", "demo")

	var out bytes.Buffer
	w := &sessionCommandOrderWriter{
		output:           &out,
		pending:          make(map[acp.SessionId][]byte),
		maxRetainedBytes: len(frameA) + len(frameB) - 1,
	}

	w.deferForNewSession("a")
	w.deferForNewSession("b")

	n, err := w.Write([]byte(frameA))
	require.NoError(t, err)
	require.Equal(t, len(frameA), n)
	require.Equal(t, len(frameA), w.retainedBytes)

	n, err = w.Write([]byte(frameB))
	require.NoError(t, err)
	require.Equal(t, len(frameB), n)
	require.Empty(t, out.String())
	require.Equal(t, len(frameA), w.retainedBytes)
	require.Equal(t, []byte(frameA), w.pending["a"])
	require.Nil(t, w.pending["b"])

	respB := newSessionResponseFrame(2, "b")
	n, err = w.Write([]byte(respB))
	require.NoError(t, err)
	require.Equal(t, len(respB), n)
	require.Equal(t, respB, out.String())
	require.Equal(t, len(frameA), w.retainedBytes)

	out.Reset()
	respA := newSessionResponseFrame(1, "a")
	n, err = w.Write([]byte(respA))
	require.NoError(t, err)
	require.Equal(t, len(respA), n)
	require.Equal(t, respA+frameA, out.String())
	require.Empty(t, w.pending)
	require.Zero(t, w.retainedBytes)
}

func TestSessionCommandOrderWriterOversizedReplacementPreservesPrevious(t *testing.T) {
	t.Parallel()
	initial := commandUpdateFrame("a", "cmd", "short")
	replacement := commandUpdateFrame("a", "cmd", "fits!")
	oversized := commandUpdateFrame("a", "cmd", strings.Repeat("x", 32))

	var out bytes.Buffer
	w := &sessionCommandOrderWriter{
		output:           &out,
		pending:          make(map[acp.SessionId][]byte),
		maxRetainedBytes: len(replacement),
	}

	w.deferForNewSession("a")

	n, err := w.Write([]byte(initial))
	require.NoError(t, err)
	require.Equal(t, len(initial), n)
	require.Equal(t, len(initial), w.retainedBytes)

	n, err = w.Write([]byte(oversized))
	require.NoError(t, err)
	require.Equal(t, len(oversized), n)
	require.Empty(t, out.String())
	require.Equal(t, []byte(initial), w.pending["a"])
	require.Equal(t, len(initial), w.retainedBytes)

	resp := newSessionResponseFrame(1, "a")
	n, err = w.Write([]byte(resp))
	require.NoError(t, err)
	require.Equal(t, len(resp), n)
	require.Equal(t, resp+initial, out.String())
	require.Empty(t, w.pending)
	require.Zero(t, w.retainedBytes)

	// A replacement that fits once the previous frame's bytes are reclaimed succeeds.
	out.Reset()
	w.deferForNewSession("b")
	frameB1 := commandUpdateFrame("b", "cmd", "short")
	frameB2 := commandUpdateFrame("b", "cmd", "fits!")
	_, err = w.Write([]byte(frameB1))
	require.NoError(t, err)
	_, err = w.Write([]byte(frameB2))
	require.NoError(t, err)
	require.Equal(t, len(frameB2), w.retainedBytes)

	respB := newSessionResponseFrame(2, "b")
	_, err = w.Write([]byte(respB))
	require.NoError(t, err)
	require.Equal(t, respB+frameB2, out.String())
	require.Zero(t, w.retainedBytes)
}

type failOnCallWriter struct {
	failAt int
	calls  int
	err    error
	buf    bytes.Buffer
}

func (f *failOnCallWriter) Write(p []byte) (int, error) {
	f.calls++
	if f.calls == f.failAt {
		return 0, f.err
	}
	return f.buf.Write(p)
}

func TestSessionCommandOrderWriterReclaimsBudgetAfterResponseAndWriteFailure(t *testing.T) {
	t.Parallel()
	frameA := commandUpdateFrame("a", "cmd", "demo")
	frameC := commandUpdateFrame("c", "cmd", "demo")

	var out bytes.Buffer
	w := &sessionCommandOrderWriter{
		output:           &out,
		pending:          make(map[acp.SessionId][]byte),
		maxRetainedBytes: len(frameA),
	}

	w.deferForNewSession("a")
	_, err := w.Write([]byte(frameA))
	require.NoError(t, err)
	require.Equal(t, len(frameA), w.retainedBytes)

	respA := newSessionResponseFrame(1, "a")
	_, err = w.Write([]byte(respA))
	require.NoError(t, err)
	require.Zero(t, w.retainedBytes)

	// Full budget is reusable after session/new response drains the slot.
	out.Reset()
	w.deferForNewSession("c")
	_, err = w.Write([]byte(frameC))
	require.NoError(t, err)
	require.Equal(t, len(frameC), w.retainedBytes)
	respC := newSessionResponseFrame(2, "c")
	_, err = w.Write([]byte(respC))
	require.NoError(t, err)
	require.Equal(t, respC+frameC, out.String())
	require.Zero(t, w.retainedBytes)

	for _, tc := range []struct {
		name   string
		failAt int
	}{
		{name: "response write fails", failAt: 1},
		{name: "flushed update write fails", failAt: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			writeErr := errors.New("boom")
			fw := &failOnCallWriter{failAt: tc.failAt, err: writeErr}
			w := &sessionCommandOrderWriter{
				output:           fw,
				pending:          make(map[acp.SessionId][]byte),
				maxRetainedBytes: len(frameA),
			}
			w.deferForNewSession("a")
			_, err := w.Write([]byte(frameA))
			require.NoError(t, err)

			_, err = w.Write([]byte(respA))
			require.ErrorIs(t, err, writeErr)
			require.Empty(t, w.pending)
			require.Zero(t, w.retainedBytes)

			// Subsequent session can reuse the full budget.
			w.deferForNewSession("c")
			_, err = w.Write([]byte(frameC))
			require.NoError(t, err)
			require.Equal(t, len(frameC), w.retainedBytes)
		})
	}
}

func TestSessionCommandOrderWriterRegistrationEdgeCases(t *testing.T) {
	t.Parallel()
	frameA := commandUpdateFrame("a", "cmd", "demo")
	var out bytes.Buffer
	w := &sessionCommandOrderWriter{output: &out, maxRetainedBytes: len(frameA)}

	w.deferForNewSession("")
	require.Empty(t, w.pending)

	w.deferForNewSession("a")
	_, err := w.Write([]byte(frameA))
	require.NoError(t, err)
	require.Equal(t, len(frameA), w.retainedBytes)

	// Re-registering the same session reclaims previously buffered bytes.
	w.deferForNewSession("a")
	require.Zero(t, w.retainedBytes)
	require.Nil(t, w.pending["a"])
}

func TestNewSessionNotificationDoesNotStrandCommandBudget(t *testing.T) {
	t.Parallel()
	wd := t.TempDir()
	// Make each advertisement > half of maxPendingCommandBytes so a single stranded
	// notification would block a subsequent valid session/new from advertising commands.
	largeDesc := strings.Repeat("d", maxPendingCommandBytes/2+1024)
	a := NewAgent(nil, &config.RuntimeConfig{}, session.NewInMemorySessionStore())
	a.loadTeam = func(context.Context, string) (*teamloader.LoadResult, error) {
		root := agent.New("root", "test",
			agent.WithModel(&mockProvider{id: modelsdev.NewID("test", "commands")}),
			agent.WithToolSets(skillstool.New([]skills.Skill{{Name: "demo", Description: largeDesc}}, wd)),
		)
		return &teamloader.LoadResult{Team: team.New(team.WithAgents(root))}, nil
	}

	input, send := io.Pipe()
	out := &captureWriter{}
	conn := a.NewConnection(out, input)
	t.Cleanup(func() {
		_ = send.Close()
		select {
		case <-conn.Done():
		case <-time.After(5 * time.Second):
			t.Error("timed out waiting for ACP connection shutdown")
		}
		require.NoError(t, a.Stop(t.Context()))
	})

	encoder := json.NewEncoder(send)
	require.NoError(t, encoder.Encode(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "initialize",
		"params":  map[string]any{"protocolVersion": 1, "clientCapabilities": map[string]any{}},
	}))
	require.Eventually(t, func() bool { return len(out.lines()) >= 1 }, 5*time.Second, 10*time.Millisecond)

	// Send session/new without an id and with a null id; neither can receive a JSON-RPC response.
	require.NoError(t, encoder.Encode(map[string]any{
		"jsonrpc": "2.0",
		"method":  "session/new",
		"params":  map[string]any{"cwd": wd, "mcpServers": []any{}},
	}))
	require.NoError(t, encoder.Encode(map[string]any{
		"jsonrpc": "2.0",
		"id":      nil,
		"method":  "session/new",
		"params":  map[string]any{"cwd": wd, "mcpServers": []any{}},
	}))

	// A subsequent valid session/new must still get its response before its command list.
	require.NoError(t, encoder.Encode(map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "session/new",
		"params":  map[string]any{"cwd": wd, "mcpServers": []any{}},
	}))
	require.Eventually(t, func() bool { return len(out.lines()) >= 3 }, 5*time.Second, 10*time.Millisecond)

	lines := out.lines()
	require.Len(t, lines, 3)

	type wireMessage struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Result json.RawMessage `json:"result"`
		Params json.RawMessage `json:"params"`
	}
	messages := make([]wireMessage, 0, len(lines))
	for _, line := range lines {
		var msg wireMessage
		require.NoError(t, json.Unmarshal([]byte(line), &msg))
		messages = append(messages, msg)
	}

	assert.Empty(t, messages[1].Method, "session/new response must precede command advertisement")
	assert.JSONEq(t, "2", string(messages[1].ID))
	var created acp.NewSessionResponse
	require.NoError(t, json.Unmarshal(messages[1].Result, &created))
	require.NotEmpty(t, created.SessionId)

	assert.Equal(t, "session/update", messages[2].Method)
	var notification acp.SessionNotification
	require.NoError(t, json.Unmarshal(messages[2].Params, &notification))
	assert.Equal(t, created.SessionId, notification.SessionId)
	require.NotNil(t, notification.Update.AvailableCommandsUpdate)
	var names []string
	for _, command := range notification.Update.AvailableCommandsUpdate.AvailableCommands {
		names = append(names, command.Name)
	}
	assert.Equal(t, []string{"compact", "usage", "demo"}, names)
}
