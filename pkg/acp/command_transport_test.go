package acp

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/require"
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
