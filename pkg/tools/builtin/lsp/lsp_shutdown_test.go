package lsp

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/concurrent"
	"github.com/docker/docker-agent/pkg/tools/lifecycle"
)

const (
	// unresponsiveLSPServerEnv makes the re-executed test binary act as a
	// server. Unless noted, it ignores everything after the handshake.
	unresponsiveLSPServerEnv = "DOCKER_AGENT_LSP_TEST_UNRESPONSIVE_SERVER"
	// unresponsiveLSPAliveEnv names a file whose removal ends the fake processes.
	unresponsiveLSPAliveEnv = "DOCKER_AGENT_LSP_TEST_ALIVE_FILE"
)

func runUnresponsiveLSPServer(mode string) {
	switch mode {
	case "launcher":
		// Exits at once, leaving a responsive server on its pipes.
		startChild("responsive", os.Stdin, os.Stdout, os.Stderr)
		return
	case "responsive":
		for r := bufio.NewReader(os.Stdin); answerRequest(r); {
		}
		time.Sleep(50 * time.Millisecond) //nolint:forbidigo // fake server process, cleaning up before it exits
		_ = os.Remove(os.Getenv(unresponsiveLSPAliveEnv))
		return
	case "crashing":
		r := bufio.NewReader(os.Stdin)
		answerRequest(r)
		_, _ = readFramedMessage(r) // "initialized"
		_, _ = os.Stderr.WriteString("last words")
		os.Exit(1)
	case "wrapper":
		// The child inherits the pipes and survives the server's death.
		startChild("child", nil, os.Stdout, os.Stderr)
		answerRequest(bufio.NewReader(os.Stdin))
	case "server":
		answerRequest(bufio.NewReader(os.Stdin))
	}

	for range 3000 {
		if _, err := os.Stat(os.Getenv(unresponsiveLSPAliveEnv)); err != nil {
			return
		}
		time.Sleep(10 * time.Millisecond) //nolint:forbidigo // fake server process, polling for the test to end
	}
}

func startChild(mode string, stdin io.Reader, stdout, stderr io.Writer) {
	child := exec.Command(os.Args[0]) //nolint:noctx // runs from TestMain, no test context
	child.Env = append(os.Environ(), unresponsiveLSPServerEnv+"="+mode)
	child.Dir = os.TempDir()
	child.Stdin, child.Stdout, child.Stderr = stdin, stdout, stderr
	if err := child.Start(); err != nil {
		os.Exit(1)
	}
}

// answerRequest answers the next request with an empty result, skipping
// notifications. It returns false once stdin is closed.
func answerRequest(r *bufio.Reader) bool {
	for {
		body, err := readFramedMessage(r)
		if err != nil {
			return false
		}
		var req struct {
			ID *int64 `json:"id"`
		}
		if json.Unmarshal(body, &req) != nil || req.ID == nil {
			continue
		}
		resp, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      *req.ID,
			"result":  map[string]any{"capabilities": map[string]any{}},
		})
		return writeFramedMessage(os.Stdout, resp) == nil
	}
}

// newUnresponsiveTool returns a tool for the given fake server, and the file
// whose removal ends the server's processes.
func newUnresponsiveTool(t *testing.T, mode string, shutdownTimeout time.Duration) (*ToolSet, string) {
	t.Helper()

	alive := filepath.Join(t.TempDir(), "alive")
	require.NoError(t, os.WriteFile(alive, nil, 0o600))
	t.Cleanup(func() { _ = os.Remove(alive) })

	env := []string{unresponsiveLSPServerEnv + "=" + mode, unresponsiveLSPAliveEnv + "=" + alive}
	tool := New(os.Args[0], nil, env, t.TempDir())
	tool.handler.shutdownTimeout = shutdownTimeout
	return tool, alive
}

func TestLSPTool_StopKillsUnresponsiveServer(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name     string
		mode     string
		inFlight bool
	}{
		{name: "shutdown ignored", mode: "server"},
		{name: "request in flight", mode: "server", inFlight: true},
		{name: "child keeps the pipes open", mode: "wrapper"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			tool, _ := newUnresponsiveTool(t, tc.mode, 50*time.Millisecond)
			require.NoError(t, tool.Start(t.Context()))
			cmd := tool.handler.cmd

			if tc.inFlight {
				tool.handler.mu.Lock()
				go func() {
					defer tool.handler.mu.Unlock()
					_, _ = tool.handler.sendRequestLocked("textDocument/hover", nil)
				}()
			}

			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			require.NoError(t, tool.Stop(ctx))
			assert.NotNil(t, cmd.ProcessState, "the server process must be reaped")
		})
	}
}

func TestLSPTool_StopLetsServerExit(t *testing.T) {
	t.Parallel()

	tool, alive := newUnresponsiveTool(t, "responsive", 10*time.Second)
	require.NoError(t, tool.Start(t.Context()))
	require.NoError(t, tool.Stop(t.Context()))
	assert.NoFileExists(t, alive, "the server must finish its cleanup")
}

func TestLSPConnector_CancelKillsHungServer(t *testing.T) {
	t.Parallel()

	tool, _ := newUnresponsiveTool(t, "hung", time.Minute)
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()

	connected := make(chan error, 1)
	go func() {
		_, err := (&lspConnector{h: tool.handler}).Connect(ctx)
		connected <- err
	}()
	select {
	case err := <-connected:
		require.ErrorIs(t, err, context.DeadlineExceeded)
	case <-time.After(10 * time.Second):
		t.Fatal("Connect is blocked")
	}
}

// The supervisor starts a replacement server as soon as Wait returns.
func TestLSPSession_WaitReturnsAfterClose(t *testing.T) {
	t.Parallel()

	tool, _ := newUnresponsiveTool(t, "server", 50*time.Millisecond)
	conn, err := (&lspConnector{h: tool.handler}).Connect(t.Context())
	require.NoError(t, err)
	sess := conn.(*lspSession)

	waited := make(chan struct{})
	go func() {
		defer close(waited)
		_ = sess.Wait()
	}()
	tool.handler.mu.Lock() // blocks Close, but not the kill timer
	go func() { _ = sess.Close(t.Context()) }()
	<-sess.waitDone

	select {
	case <-waited:
		t.Error("Wait returned before Close")
	case <-time.After(100 * time.Millisecond):
	}
	tool.handler.mu.Unlock()
	<-waited
}

func TestLSPSession_ConcurrentCloseWaits(t *testing.T) {
	t.Parallel()

	tool, _ := newUnresponsiveTool(t, "server", 100*time.Millisecond)
	conn, err := (&lspConnector{h: tool.handler}).Connect(t.Context())
	require.NoError(t, err)
	sess := conn.(*lspSession)

	go func() { _ = sess.Close(t.Context()) }()
	require.Eventually(t, sess.closed.Load, 10*time.Second, time.Millisecond)
	require.NoError(t, sess.Close(t.Context()))
	select {
	case <-sess.waitDone:
	default:
		t.Error("Close returned before the server exited")
	}
}

// A Close that comes after the server died can find its replacement running.
func TestLSPSession_CloseSparesReplacement(t *testing.T) {
	t.Parallel()

	tool, _ := newUnresponsiveTool(t, "responsive", 10*time.Second)
	connector := &lspConnector{h: tool.handler}
	old, err := connector.Connect(t.Context())
	require.NoError(t, err)
	require.NoError(t, tool.handler.cmd.Process.Kill())
	require.Error(t, old.Wait())

	replacement, err := connector.Connect(t.Context())
	require.NoError(t, err)
	cmd := tool.handler.cmd

	tool.handler.mu.Lock() // a request to the replacement
	closed := make(chan error, 1)
	go func() { closed <- old.Close(t.Context()) }()
	select {
	case err := <-closed:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Error("Close waits for the replacement")
	}
	tool.handler.mu.Unlock()
	assert.Same(t, cmd, tool.handler.cmd)
	assert.True(t, tool.handler.initialized.Load())
	require.NoError(t, replacement.Close(t.Context()))
}

func TestLSPSession_LogsLastStderr(t *testing.T) { //nolint:paralleltest // replaces the default logger
	var logs concurrent.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })

	tool, _ := newUnresponsiveTool(t, "crashing", 10*time.Second)
	conn, err := (&lspConnector{h: tool.handler}).Connect(t.Context())
	require.NoError(t, err)
	sess := conn.(*lspSession)
	released := false
	cancel := sess.process.cancel
	sess.process.cancel = func() {
		released = true
		cancel()
	}

	require.ErrorIs(t, sess.Wait(), lifecycle.ErrServerCrashed)
	assert.True(t, released, "the process context must end with the server")
	assert.Contains(t, logs.String(), "last words")
}

// slowStderrLog blocks the logging of a server's stderr until released.
type slowStderrLog struct {
	slog.Handler

	blocked, release chan struct{}
}

func (slowStderrLog) Enabled(context.Context, slog.Level) bool { return true }

func (h slowStderrLog) Handle(_ context.Context, r slog.Record) error {
	if r.Message == "LSP stderr" {
		h.blocked <- struct{}{}
		<-h.release
	}
	return nil
}

func TestLSPSession_CloseDoesNotKillExitedServer(t *testing.T) { //nolint:paralleltest // replaces the default logger
	logger := slowStderrLog{Handler: slog.DiscardHandler, blocked: make(chan struct{}, 10), release: make(chan struct{})}
	previous := slog.Default()
	slog.SetDefault(slog.New(logger))
	t.Cleanup(func() { slog.SetDefault(previous) })

	tool, _ := newUnresponsiveTool(t, "crashing", time.Millisecond)
	conn, err := (&lspConnector{h: tool.handler}).Connect(t.Context())
	require.NoError(t, err)
	sess := conn.(*lspSession)
	var kills atomic.Int32
	sess.process.kill = func() { kills.Add(1) }

	sess.startWait()
	<-sess.process.exited
	<-logger.blocked
	closed := make(chan error, 1)
	go func() { closed <- sess.Close(t.Context()) }()
	select {
	case <-closed:
		t.Error("Close returned before the last logs were written")
	case <-time.After(100 * time.Millisecond): // the kill timer has fired
	}
	close(logger.release)
	require.NoError(t, <-closed)
	assert.Zero(t, kills.Load())
}

func TestLSPTool_ServerOutlivesItsLauncher(t *testing.T) {
	t.Parallel()

	tool, _ := newUnresponsiveTool(t, "launcher", 10*time.Second)
	require.NoError(t, tool.Start(t.Context()))
	require.Never(t, func() bool {
		return tool.State().State != lifecycle.StateReady
	}, 1500*time.Millisecond, 50*time.Millisecond, "the launcher's exit must not end the session")

	tool.handler.mu.Lock()
	_, err := tool.handler.sendRequestLocked("textDocument/hover", nil)
	tool.handler.mu.Unlock()
	require.NoError(t, err)
	require.NoError(t, tool.Stop(t.Context()))
}

func TestLSPMultiplexer_CancelledStartStopsBackends(t *testing.T) {
	t.Parallel()

	first, alive := newUnresponsiveTool(t, "responsive", 10*time.Second)
	hung, _ := newUnresponsiveTool(t, "hung", 10*time.Second)
	mux := NewLSPMultiplexer([]Backend{{LSP: first, Toolset: first}, {LSP: hung, Toolset: hung}})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	started := make(chan error, 1)
	go func() { started <- mux.Start(ctx) }()
	assert.Eventually(t, func() bool {
		return first.State().State == lifecycle.StateReady
	}, 10*time.Second, 5*time.Millisecond)
	cancel()

	require.Error(t, <-started)
	assert.NoFileExists(t, alive, "the first server must have exited")
}

func TestLSPMultiplexer_StopsBackendsConcurrently(t *testing.T) {
	t.Parallel()

	stuck, alive := newUnresponsiveTool(t, "server", time.Minute)
	other, _ := newUnresponsiveTool(t, "server", 50*time.Millisecond)
	mux := NewLSPMultiplexer([]Backend{{LSP: stuck, Toolset: stuck}, {LSP: other, Toolset: other}})
	require.NoError(t, mux.Start(t.Context()))

	stopped := make(chan error, 1)
	go func() { stopped <- mux.Stop(t.Context()) }()

	assert.Eventually(t, func() bool {
		return other.State().State == lifecycle.StateStopped
	}, 10*time.Second, 5*time.Millisecond, "a stuck backend must not delay the others")
	require.NoError(t, os.Remove(alive))
	require.NoError(t, <-stopped)
}
