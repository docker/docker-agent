package mcp

import (
	"context"
	"net"
	"net/http"
	"sync"
	"testing"

	"github.com/docker/docker-agent/pkg/tools/lifecycle"
)

type pipeAddr struct{}

func (pipeAddr) Network() string { return "pipe" }
func (pipeAddr) String() string  { return "pipe" }

// pipeListener is an in-memory net.Listener backed by net.Pipe so HTTP servers
// can run inside testing/synctest bubbles without real sockets.
type pipeListener struct {
	conns     chan net.Conn
	closed    chan struct{}
	closeOnce sync.Once
}

func newPipeListener() *pipeListener {
	return &pipeListener{
		conns:  make(chan net.Conn),
		closed: make(chan struct{}),
	}
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error {
	l.closeOnce.Do(func() { close(l.closed) })
	return nil
}

func (l *pipeListener) Addr() net.Addr { return pipeAddr{} }

func (l *pipeListener) DialContext(ctx context.Context, _, _ string) (net.Conn, error) {
	client, server := net.Pipe()
	select {
	case l.conns <- server:
		return client, nil
	case <-l.closed:
		_ = client.Close()
		_ = server.Close()
		return nil, net.ErrClosed
	case <-ctx.Done():
		_ = client.Close()
		_ = server.Close()
		return nil, ctx.Err()
	}
}

// newPipeHTTPServer serves handler over an in-memory net.Pipe listener for use
// inside testing/synctest bubbles. Callers must defer the returned cleanup
// inside the synctest.Test callback so all server goroutines exit before the
// bubble ends.
func newPipeHTTPServer(t *testing.T, handler http.Handler) (string, *http.Transport, func()) {
	t.Helper()
	ln := newPipeListener()
	srv := &http.Server{Handler: handler}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = srv.Serve(ln)
	}()
	tr := &http.Transport{
		DialContext: ln.DialContext,
		Proxy:       nil,
	}
	var closeOnce sync.Once
	cleanup := func() {
		closeOnce.Do(func() {
			tr.CloseIdleConnections()
			_ = srv.Close()
			_ = ln.Close()
			<-done
		})
	}
	return "http://pipe.test", tr, cleanup
}

// newTestToolset constructs a Toolset wired to the given mcpClient. It is
// for in-package tests only; callers do NOT call Start, so the supervisor
// starts in StateStopped. Helpers below let tests skip the supervisor
// where appropriate.
func newTestToolset(name, logID string, client mcpClient) *Toolset {
	ts := &Toolset{
		name:      name,
		mcpClient: client,
		logID:     logID,
	}
	ts.supervisor = newSupervisor(ts, lifecycle.Policy{})
	return ts
}

// markStartedForTesting forces the supervisor into StateReady without going
// through Connect. Tests that exercise per-request code paths (callTool,
// Tools, ListPrompts) but do not want to drive a full lifecycle use this.
func (ts *Toolset) markStartedForTesting() {
	ts.supervisor.MarkReadyForTesting()
}
