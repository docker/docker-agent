package agui

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/session"
)

// TestTSReplay replays frontend tool runs through @ag-ui/client; see
// examples/ag-ui/README.md.
func TestTSReplay(t *testing.T) {
	if os.Getenv("AGUI_TS_REPLAY") == "" {
		t.Skip("set AGUI_TS_REPLAY=1 to replay through @ag-ui/client")
	}
	node, err := exec.LookPath("node")
	require.NoError(t, err)

	prov := script(calls(call("c1", "pick_date", `{}`)), calls(call("c1", "pick_date", `{}`)), text("Booked"), calls(call("c1", "pick_date", `{}`)), text("Done"))
	server := startServer(t, singleAgentTeam(prov), session.NewInMemorySessionStore(), RunOptions{})

	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	out, err := exec.CommandContext(ctx, node, filepath.Join("..", "..", "examples", "ag-ui", "replay", "replay.mjs"), server.url).CombinedOutput()
	require.NoError(t, err, string(out))
	assert.Equal(t, []string{"c1: 2026-12-25", "c1: 2026-12-26"}, prov.toolResults(2))
	assert.Contains(t, prov.toolResults(4), "c1: 2026-12-27")
}

// TestTSReplayAttachments sends attachments through @ag-ui/client; see
// examples/ag-ui/README.md.
func TestTSReplayAttachments(t *testing.T) {
	if os.Getenv("AGUI_TS_REPLAY") == "" {
		t.Skip("set AGUI_TS_REPLAY=1 to replay through @ag-ui/client")
	}
	node, err := exec.LookPath("node")
	require.NoError(t, err)

	prov := multimodal(text("A red dot"), text("You're welcome"))
	server := startServer(t, singleAgentTeam(prov), session.NewInMemorySessionStore(), RunOptions{})

	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	out, err := exec.CommandContext(ctx, node, filepath.Join("..", "..", "examples", "ag-ui", "replay", "attachments.mjs"), server.url).CombinedOutput()
	require.NoError(t, err, string(out))
	prompt := []string{"text:What is this?", "document:image/png", "text:[Attachment: image 2 (content unavailable)]"}
	assert.Equal(t, [][]string{prompt}, prov.parts(0, chat.MessageRoleUser))
	assert.Equal(t, [][]string{prompt, nil}, prov.parts(1, chat.MessageRoleUser))
}

// TestTSReplayState replays shared state runs through @ag-ui/client: its
// reducer ends up with the state the server holds. See
// examples/ag-ui/README.md.
func TestTSReplayState(t *testing.T) {
	if os.Getenv("AGUI_TS_REPLAY") == "" {
		t.Skip("set AGUI_TS_REPLAY=1 to replay through @ag-ui/client")
	}
	node, err := exec.LookPath("node")
	require.NoError(t, err)

	prov := script(
		calls(update("c1", `[{"op":"add","path":"/plan/steps/-","value":{"title":"Draft","done":false}}]`)),
		// A null value and the root pointer stream as snapshots.
		calls(update("c2", `[{"op":"add","path":"/note","value":null}]`)),
		calls(update("c3", `[{"op":"replace","path":"","value":{"plan":{"steps":[{"title":"Draft","done":true}]},"note":null,"count":1}}]`)),
		calls(update("c4", `[{"op":"test","path":"/count","value":1.0},{"op":"replace","path":"/count","value":2}]`)),
		text("Planned"),
		calls(update("c5", `[{"op":"move","from":"/user","path":"/owner"}]`)),
		text("Done"),
	)
	server := startServer(t, singleAgentTeam(prov), session.NewInMemorySessionStore(), RunOptions{SharedState: true})

	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	out, err := exec.CommandContext(ctx, node, filepath.Join("..", "..", "examples", "ag-ui", "replay", "state.mjs"), server.url).CombinedOutput()
	require.NoError(t, err, string(out))

	// The second run starts from the client's state, setState included.
	sameJSON(t, `{"plan":{"steps":[{"title":"Draft","done":true}]},"note":null,"count":2,"user":"edit"}`, prov.stateShown(t, 5))
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	assert.JSONEq(t, prov.stateShown(t, 6), lines[len(lines)-1], "the client holds the server's state")
}
