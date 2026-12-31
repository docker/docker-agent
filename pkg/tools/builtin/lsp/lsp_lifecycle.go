package lsp

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"sync"
	"sync/atomic"
	"time"

	"github.com/docker/docker-agent/pkg/concurrent"
	"github.com/docker/docker-agent/pkg/telemetry/genai"
	"github.com/docker/docker-agent/pkg/tools/builtin/internal/processgroup"
	"github.com/docker/docker-agent/pkg/tools/lifecycle"
)

// defaultShutdownTimeout is how long a server gets to shut down and exit
// before it is killed. It must stay below the TUI's 5s forced exit, which
// would otherwise leave the server running.
const defaultShutdownTimeout = 2 * time.Second

// lspConnector adapts the LSP server lifecycle to lifecycle.Connector. It
// spawns the server process, runs the initialize/initialized handshake,
// and returns an lspSession the supervisor can Wait on and Close.
type lspConnector struct{ h *lspHandler }

// Connect spawns the LSP server, performs the LSP handshake, and returns
// a Session. On success the active session state (cmd, stdin, stdout,
// capabilities, serverInfo) is published on h under h.mu so per-request
// methods can use them without going through the supervisor.
func (c *lspConnector) Connect(ctx context.Context) (lifecycle.Session, error) {
	h := c.h
	slog.DebugContext(ctx, "Starting LSP server", "command", h.command, "args", h.args)

	p, err := spawnLSPProcess(ctx, h)
	if err != nil {
		return nil, err
	}

	h.publishSession(p.cmd, p.stdin, p.stdout, p.cancel)

	if err := h.runHandshake(ctx, p); err != nil {
		h.clearSession()
		_ = p.stdin.Close()
		p.kill()
		_ = p.wait()
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, err
		}
		return nil, lifecycle.Classify(err)
	}

	slog.DebugContext(ctx, "LSP server initialized", "command", h.command)
	h.fireToolsChanged()

	return &lspSession{
		h:         h,
		process:   p,
		waitDone:  make(chan struct{}),
		closeDone: make(chan struct{}),
	}, nil
}

// lspProcess is the cohesive set of resources produced by spawnLSPProcess.
// It does not store a Context (which would trip the containedctx lint);
// the process-bound context exists only inside spawnLSPProcess where it
// is consumed by the stderr drain goroutine before the function returns.
type lspProcess struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout *bufio.Reader
	cancel context.CancelFunc // terminates the process and the stderr drain.
	group  *processgroup.Group
	// kill ends the server and its children, which could otherwise keep the
	// pipes open and block wait.
	kill func()

	exited       chan struct{}   // closed by wait once the process is reaped.
	stderrLogged <-chan struct{} // closed once the stderr drain has ended.
}

func (p *lspProcess) wait() error {
	err := p.cmd.Wait()
	close(p.exited)
	p.group.Release()
	p.cancel()
	<-p.stderrLogged
	return err
}

// spawnLSPProcess starts the LSP server process, wires up stdio, and
// kicks off a stderr-drain goroutine bound to the process lifetime.
// Errors are mapped to typed lifecycle errors so the supervisor can
// apply the right policy.
func spawnLSPProcess(callerCtx context.Context, h *lspHandler) (*lspProcess, error) {
	// The process must outlive the caller's request context (which is
	// often cancelled when an HTTP/agent turn ends). WithoutCancel keeps
	// the caller's trace context (so spans/the env injection below chain
	// onto the agent trace) while detaching from its cancellation. The
	// supervisor calls Close to shut it down on Stop or restart.
	processCtx, processCancel := context.WithCancel(context.WithoutCancel(callerCtx))

	cmd := exec.CommandContext(processCtx, h.command, h.args...)
	// Inherit the caller's W3C trace context (the Connect call's
	// `toolset.start` or per-request span) so an OTel-aware LSP server
	// can chain its spans onto the agent trace. Most LSPs do not emit
	// OTel today, so this is defensive parity with sandbox.exec.
	cmd.Env = append(os.Environ(), h.env...)
	cmd.Env = append(cmd.Env, genai.InjectTraceContextEnv(callerCtx)...)
	cmd.Dir = h.workingDir
	cmd.SysProcAttr = processgroup.SysProcAttr()

	stdin, err := cmd.StdinPipe()
	if err != nil {
		processCancel()
		return nil, fmt.Errorf("%w: stdin pipe: %w", lifecycle.ErrServerUnavailable, err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		processCancel()
		return nil, fmt.Errorf("%w: stdout pipe: %w", lifecycle.ErrServerUnavailable, err)
	}
	stderrBuf := &concurrent.Buffer{}
	cmd.Stderr = stderrBuf

	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		processCancel()
		if errors.Is(err, exec.ErrNotFound) || errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%w: %w", lifecycle.ErrServerUnavailable, err)
		}
		return nil, fmt.Errorf("failed to start LSP server: %w", err)
	}
	group, err := processgroup.Attach(cmd)
	if err != nil {
		processCancel()
		return nil, fmt.Errorf("failed to create LSP server process group: %w", err)
	}

	// Drain stderr until the process context is cancelled. Started here
	// so the process-bound ctx never leaks out of this function.
	stderrLogged := make(chan struct{})
	go func() {
		defer close(stderrLogged)
		h.readNotifications(processCtx, stderrBuf)
	}()

	return &lspProcess{
		cmd:    cmd,
		stdin:  stdin,
		stdout: bufio.NewReader(stdout),
		cancel: processCancel,
		group:  group,
		kill:   func() { _ = processgroup.Terminate(cmd.Process, group, true) },

		exited:       make(chan struct{}),
		stderrLogged: stderrLogged,
	}, nil
}

// runHandshake performs the LSP initialize/initialized exchange under
// h.mu. Honours ctx cancellation by killing the server if the caller goes
// away during the handshake (e.g. user pressed Ctrl-C during Start).
func (h *lspHandler) runHandshake(ctx context.Context, p *lspProcess) error {
	stop := context.AfterFunc(ctx, p.kill)

	h.mu.Lock()
	defer h.mu.Unlock()
	err := h.initializeLocked()
	if !stop() {
		return ctx.Err()
	}
	return err
}

// publishSession atomically writes session state to the handler under
// h.mu so per-request methods see consistent fields. Open-files state is
// reset because a fresh server has no knowledge of previously-opened
// files.
func (h *lspHandler) publishSession(cmd *exec.Cmd, stdin io.WriteCloser, stdout *bufio.Reader, cancel context.CancelFunc) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.cmd = cmd
	h.cancel = cancel
	h.stdin = stdin
	h.stdout = stdout
	h.initialized.Store(false)
	h.capabilities = nil
	h.serverInfo = nil
	h.openFilesMu.Lock()
	defer h.openFilesMu.Unlock()
	h.openFiles = make(map[string]int)
}

// clearSession is the inverse of publishSession: it nils all session
// state on h. Called by Connect on handshake failure and by Close on
// teardown.
func (h *lspHandler) clearSession() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.clearSessionLocked()
}

// clearSessionLocked is the inner half of clearSession; the caller must
// already hold h.mu. Used by Close so the shutdown handshake and the
// state nilling happen atomically (no concurrent per-request method can
// slip in and write to a soon-to-be-closed stdin).
//
// initialized is cleared BEFORE the field nilling so a concurrent
// ensureInitialized fast-path (which only reads the atomic) sees
// initialized=false and falls through to the slow path that re-checks
// under h.mu.
func (h *lspHandler) clearSessionLocked() {
	h.initialized.Store(false)
	h.cmd = nil
	h.cancel = nil
	h.stdin = nil
	h.stdout = nil
	h.capabilities = nil
	h.serverInfo = nil
	h.openFilesMu.Lock()
	defer h.openFilesMu.Unlock()
	h.openFiles = make(map[string]int)
}

// fireToolsChanged invokes the registered tools-changed handlers, outside
// h.mu so the runtime is free to call back into the toolset.
func (h *lspHandler) fireToolsChanged() {
	h.toolsChangedSubs.Notify()
}

// lspSession is a single live LSP server session. cmd.Wait must be called
// exactly once per *exec.Cmd; both Wait and Close can race to be the
// caller. A shared sync.Once runs the wait body in one goroutine and
// exposes the result via the pre-allocated waitDone channel; both Wait
// and Close block on waitDone to observe the process exit.
type lspSession struct {
	h       *lspHandler
	process *lspProcess // captured at construction; never nilled by handler teardown.

	closed    atomic.Bool
	closeDone chan struct{} // closed when Close returns.

	waitOnce sync.Once
	waitErr  error
	waitDone chan struct{} // pre-allocated in Connect; closed by the wait goroutine.

	onKillTimerFired func() // test hook called after the Close kill timer callback runs
}

// Wait blocks until the LSP process exits. Safe to call concurrently with
// Close.
func (s *lspSession) Wait() error {
	s.startWait()
	<-s.waitDone
	if s.closed.Load() {
		// The supervisor reconnects when Wait returns: finish the teardown first.
		<-s.closeDone
	}
	return s.waitErr
}

// startWait launches a single goroutine to drive cmd.Wait. Idempotent
// via sync.Once; both Wait and Close call it.
func (s *lspSession) startWait() {
	s.waitOnce.Do(func() {
		go func() {
			defer close(s.waitDone)
			err := s.process.wait()
			if err == nil {
				return
			}
			// An *exec.ExitError after a signal-induced shutdown
			// (Close → kill) is expected; treat it as a clean exit
			// so the supervisor only restarts on real crashes.
			if s.closed.Load() {
				return
			}
			s.waitErr = fmt.Errorf("%w: %w", lifecycle.ErrServerCrashed, err)
		}()
	})
}

// Close performs the LSP shutdown handshake and tears down the process.
// Idempotent; safe to call concurrently with Wait.
func (s *lspSession) Close(ctx context.Context) error {
	if !s.closed.CompareAndSwap(false, true) {
		<-s.closeDone
		return nil
	}
	defer close(s.closeDone)

	select {
	case <-s.waitDone: // already exited: h may hold its replacement.
		return nil
	default:
	}

	slog.DebugContext(ctx, "Stopping LSP server")

	// Killing the server unblocks both the handshake below and any request
	// still holding h.mu while it waits for a reply.
	timer := time.AfterFunc(s.h.shutdownTimeout, func() {
		if s.onKillTimerFired != nil {
			defer s.onKillTimerFired()
		}
		select {
		case <-s.process.exited: // its process group ID may have been reused.
		default:
			slog.WarnContext(ctx, "LSP server did not shut down in time, killing it", "command", s.h.command)
			s.process.kill()
		}
	})
	defer timer.Stop()

	// Hold h.mu across the entire teardown (shutdown handshake AND state
	// clearing) so a concurrent per-request method can't slip in between
	// the two and write to a soon-to-be-closed stdin while the server
	// has already received "exit".
	s.h.mu.Lock()
	if s.h.initialized.Load() {
		// Best-effort: the process is going away regardless.
		_, _ = s.h.sendRequestLocked("shutdown", nil)
		_ = s.h.sendNotificationLocked("exit", nil)
	}
	s.h.clearSessionLocked()
	s.h.mu.Unlock()

	_ = s.process.stdin.Close()

	// Block until cmd.Wait completes (in startWait's goroutine) so Close
	// returns only after the OS process is reaped, by itself or by the timer.
	s.startWait()
	<-s.waitDone

	if ctx.Err() != nil {
		return nil
	}
	slog.DebugContext(ctx, "LSP server stopped")
	return nil
}
