package agui

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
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
