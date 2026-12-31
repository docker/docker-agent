package lsp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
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
	// unresponsiveLSPLauncherAddrEnv names a loopback address the launcher dials
	// after spawning its child and leaves open until the OS tears down the process.
	unresponsiveLSPLauncherAddrEnv = "DOCKER_AGENT_LSP_TEST_LAUNCHER_ADDR"
	// unresponsiveLSPReadyEnv names a file created once the hung server starts waiting.
	unresponsiveLSPReadyEnv = "DOCKER_AGENT_LSP_TEST_READY_FILE"
)

// launcherExitConn keeps the launcher's loopback connection alive until the OS
// closes all file descriptors on process exit (preventing GC finalization).
var launcherExitConn net.Conn

func runUnresponsiveLSPServer(mode string) {
	switch mode {
	case "launcher":
		// Exits at once, leaving a responsive server on its pipes.
		startChild("responsive", os.Stdin, os.Stdout, os.Stderr)
		if addr := os.Getenv(unresponsiveLSPLauncherAddrEnv); addr != "" {
			if conn, err := net.DialTimeout("tcp", addr, 5*time.Second); err == nil { //nolint:noctx // runs from TestMain, no test context
				launcherExitConn = conn
			}
		}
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
	case "hung":
		if p := os.Getenv(unresponsiveLSPReadyEnv); p != "" {
			_ = os.WriteFile(p, nil, 0o600)
		}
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

func waitSignal(t *testing.T, ch <-chan struct{}, label string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for %s", label)
	}
}

func waitErr(t *testing.T, ch <-chan error, label string) error {
	t.Helper()
	select {
	case err := <-ch:
		return err
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for %s", label)
		return nil
	}
}

func TestLSPConnector_CancelKillsHungServer(t *testing.T) {
	t.Parallel()

	tool, _ := newUnresponsiveTool(t, "hung", time.Minute)
	ready := filepath.Join(t.TempDir(), "ready")
	tool.handler.env = append(tool.handler.env, unresponsiveLSPReadyEnv+"="+ready)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	connected := make(chan error, 1)
	go func() {
		_, err := (&lspConnector{h: tool.handler}).Connect(ctx)
		connected <- err
	}()
	require.Eventually(t, func() bool {
		_, err := os.Stat(ready)
		return err == nil
	}, 5*time.Second, 5*time.Millisecond)
	cancel()

	require.ErrorIs(t, waitErr(t, connected, "Connect"), context.Canceled)
}

// The supervisor starts a replacement server as soon as Wait returns.
func TestLSPSession_WaitReturnsAfterClose(t *testing.T) {
	t.Parallel()

	tool, _ := newUnresponsiveTool(t, "server", 20*time.Millisecond)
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
	waitSignal(t, sess.waitDone, "sess.waitDone")

	select {
	case <-waited:
		t.Error("Wait returned before Close")
	case <-time.After(30 * time.Millisecond):
	}
	tool.handler.mu.Unlock()
	waitSignal(t, waited, "Wait")
}

func TestLSPSession_ConcurrentCloseWaits(t *testing.T) {
	t.Parallel()

	tool, _ := newUnresponsiveTool(t, "server", 30*time.Millisecond)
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

func TestLSPSession_LogsLastStderr(t *testing.T) {
	t.Parallel()

	var logs concurrent.Buffer
	tool, _ := newUnresponsiveTool(t, "crashing", 10*time.Second)
	tool.handler.stderrLogger = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))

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

func TestLSPSession_CloseDoesNotKillExitedServer(t *testing.T) {
	t.Parallel()

	logger := slowStderrLog{Handler: slog.DiscardHandler, blocked: make(chan struct{}, 10), release: make(chan struct{})}
	tool, _ := newUnresponsiveTool(t, "crashing", time.Millisecond)
	tool.handler.stderrLogger = slog.New(logger)

	conn, err := (&lspConnector{h: tool.handler}).Connect(t.Context())
	require.NoError(t, err)
	sess := conn.(*lspSession)
	var kills atomic.Int32
	sess.process.kill = func() { kills.Add(1) }
	timerFired := make(chan struct{})
	sess.onKillTimerFired = func() { close(timerFired) }

	sess.startWait()
	waitSignal(t, sess.process.exited, "sess.process.exited")
	waitSignal(t, logger.blocked, "logger.blocked")
	closed := make(chan error, 1)
	go func() { closed <- sess.Close(t.Context()) }()
	select {
	case err := <-closed:
		t.Fatalf("Close returned before the last logs were written: %v", err)
	case <-timerFired:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for kill timer callback")
	}
	close(logger.release)
	require.NoError(t, waitErr(t, closed, "Close"))
	assert.Zero(t, kills.Load())
}

func TestLSPTool_ServerOutlivesItsLauncher(t *testing.T) {
	t.Parallel()

	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })

	launcherExited := make(chan error, 1)
	go func() {
		_ = ln.(*net.TCPListener).SetDeadline(time.Now().Add(10 * time.Second))
		conn, err := ln.Accept()
		if err != nil {
			launcherExited <- err
			return
		}
		defer conn.Close()
		_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
		var buf [1]byte
		_, err = conn.Read(buf[:])
		if err == nil {
			launcherExited <- errors.New("unexpected data from launcher")
			return
		}
		if netErr, ok := errors.AsType[net.Error](err); ok && netErr.Timeout() {
			launcherExited <- fmt.Errorf("launcher did not exit before deadline: %w", err)
			return
		}
		launcherExited <- nil
	}()

	tool, _ := newUnresponsiveTool(t, "launcher", 10*time.Second)
	tool.handler.env = append(tool.handler.env,
		unresponsiveLSPLauncherAddrEnv+"="+ln.Addr().String(),
		"GORACE=atexit_sleep_ms=0",
	)

	require.NoError(t, tool.Start(t.Context()))
	require.NoError(t, waitErr(t, launcherExited, "launcher OS exit"))
	assert.Zero(t, tool.handler.cmd.WaitDelay)
	require.Never(t, func() bool {
		return tool.State().State != lifecycle.StateReady
	}, 150*time.Millisecond, 15*time.Millisecond, "the launcher's exit must not end the session")

	tool.handler.mu.Lock()
	_, err = tool.handler.sendRequestLocked("textDocument/hover", nil)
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

	require.Error(t, waitErr(t, started, "mux.Start"))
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
	require.NoError(t, waitErr(t, stopped, "mux.Stop"))
}
