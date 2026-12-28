package terminals

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"os/exec"
	goruntime "runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"unicode/utf8"

	"github.com/creack/pty"
	"github.com/microsoft/agent-host-protocol/clients/go/ahp"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"

	"github.com/docker/docker-agent/pkg/ahphost/internal/wire"
	"github.com/docker/docker-agent/pkg/ahphost/protocol"
	"github.com/docker/docker-agent/pkg/shellpath"
)

const (
	terminalScheme = "ahp-terminal:"

	// maxOutput bounds the output a terminal keeps. Past it, the terminal
	// is cleared down to its latest keptOutput bytes: its state stays small
	// and adding output to it cheap.
	maxOutput  = 1 << 20
	keptOutput = 64 << 10
)

// FolderPolicy says where shells may start.
type FolderPolicy interface {
	Check(dir string) error
}

// Sessions are the sessions terminals may be claimed for.
type Sessions interface {
	// ChatSession returns the session a chat belongs to.
	ChatSession(chat ahptypes.URI) (ahptypes.URI, bool)
	// OnSessionDisposed runs fn with each session disposed of.
	OnSessionDisposed(fn func(session ahptypes.URI))
}

// Terminals runs shells for clients, each behind a terminal channel, and
// lists them on the root channel.
type Terminals struct {
	hub        *protocol.Hub
	workingDir string
	trust      FolderPolicy
	sessions   Sessions

	mu        sync.Mutex
	terminals map[ahptypes.URI]*terminal
}

// New starts shells in workingDir unless told otherwise. A session's
// terminals go with it.
func New(hub *protocol.Hub, workingDir string, trust FolderPolicy, sessions Sessions) *Terminals {
	m := &Terminals{hub: hub, workingDir: workingDir, trust: trust, sessions: sessions, terminals: make(map[ahptypes.URI]*terminal)}
	sessions.OnSessionDisposed(m.disposeSessionTerminals)
	return m
}

func (m *Terminals) Register(s *protocol.Server) {
	protocol.HandleCommand(s, "createTerminal", m.createTerminal)
	protocol.HandleCommand(s, "disposeTerminal", func(_ context.Context, p ahptypes.DisposeTerminalParams) error {
		return m.disposeTerminal(p.Channel)
	})
	m.registerActions(s)
	s.OnClose(func(context.Context) { m.closeTerminals() })
}

// terminal is a shell the host runs for its clients.
type terminal struct {
	uri   ahptypes.URI
	state *ahptypes.TerminalState
	cmd   *exec.Cmd
	// input reaches the shell, output comes from it; they are the same pty
	// where there is one. resize is nil without a pty.
	input  io.WriteCloser
	output io.ReadCloser
	resize func(cols, rows int64) error
	exited chan struct{}
	// typed is input waiting for the shell, written in order by feed so a
	// shell that does not read never blocks the client's connection.
	typed      chan []byte
	typedBytes atomic.Int64
	// kept tracks the output the terminal's state holds; the hub lock guards it.
	kept retention
}

// maxTypedBytes bounds input waiting for a shell; past it input is dropped.
const maxTypedBytes = 1 << 20

// createTerminal starts a shell. Like a session, it runs only in a trusted
// folder once workspace trust is enabled.
// ctx bounds the shell: it ends with the server.
func (m *Terminals) createTerminal(ctx context.Context, p ahptypes.CreateTerminalParams) error {
	if !strings.HasPrefix(p.Channel, terminalScheme) || len(p.Channel) == len(terminalScheme) {
		return protocol.InvalidParams("terminal URIs use the %s scheme", terminalScheme)
	}
	if err := m.checkClaim(protocol.Caller(ctx), p.Claim); err != nil {
		return err
	}
	dir := m.workingDir
	if p.Cwd != nil {
		var err error
		if dir, err = wire.LocalDir(*p.Cwd); err != nil {
			return protocol.InvalidParams("cwd: %v", err)
		}
	}
	if err := m.trust.Check(dir); err != nil {
		return err
	}
	// Each dimension the client leaves out is the usual one.
	cols, rows := cmp.Or(deref(p.Cols), 80), cmp.Or(deref(p.Rows), 24)
	if !validSize(cols) || !validSize(rows) {
		return protocol.InvalidParams("invalid size")
	}

	title := "Terminal"
	if p.Name != nil && *p.Name != "" {
		title = *p.Name
	}
	t := &terminal{
		uri: p.Channel,
		state: &ahptypes.TerminalState{
			Title: title, Cwd: new(wire.FileURI(dir)), Cols: &cols, Rows: &rows,
			Content:   []ahptypes.TerminalContentPart{},
			Lifecycle: ahptypes.TerminalLifecycleState{Value: &ahptypes.TerminalRunningLifecycleState{Status: ahptypes.TerminalLifecycleStatusRunning}},
			Claim:     p.Claim,
		},
		exited: make(chan struct{}),
		typed:  make(chan []byte, 256),
	}
	err := t.start(ctx, dir)
	if err != nil {
		return protocol.Errorf(ahptypes.ErrorCodeInternalError, "start shell: %v", err)
	}
	t.state.IsPty = new(t.resize != nil)

	// Registered before the catalogue lists it: clients may type at once.
	m.hub.Do(func(tx *protocol.Tx) {
		if err = tx.Add(t.uri, t); err == nil {
			m.mu.Lock()
			m.terminals[t.uri] = t
			m.mu.Unlock()
			publishCatalogue(tx)
		}
	})
	if err != nil {
		t.abandon()
		if errors.Is(err, protocol.ErrChannelExists) {
			return protocol.Errorf(ahptypes.ErrorCodeAlreadyExists, "%s already exists", t.uri)
		}
		return err
	}
	go m.pump(t)
	go t.feed()
	return nil
}

// typeIn queues data for the shell, unless too much already waits.
func (t *terminal) typeIn(data []byte) bool {
	n := int64(len(data))
	if t.typedBytes.Add(n) > maxTypedBytes {
		t.typedBytes.Add(-n)
		return false
	}
	select {
	case t.typed <- data:
		return true
	default:
		t.typedBytes.Add(-n)
		return false
	}
}

// feed writes the typed input to the shell until it exits.
func (t *terminal) feed() {
	for {
		select {
		case data := <-t.typed:
			if _, err := t.input.Write(data); err != nil {
				slog.Debug("Terminal input lost", "terminal", t.uri, "error", err)
			}
			t.typedBytes.Add(-int64(len(data)))
		case <-t.exited:
			return
		}
	}
}

func (t *terminal) Snapshot() ahptypes.SnapshotState {
	return ahptypes.SnapshotState{Terminal: t.state}
}

func (t *terminal) Reduce(action ahptypes.StateAction) ahp.ReduceOutcome {
	return ahp.ApplyActionToTerminal(t.state, action)
}

// Applied keeps the root's catalogue in step with what it lists.
func (t *terminal) Applied(tx *protocol.Tx, action ahptypes.StateAction) {
	switch a := action.Value.(type) {
	case *ahptypes.TerminalTitleChangedAction, *ahptypes.TerminalClaimedAction, *ahptypes.TerminalExitedAction:
		publishCatalogue(tx)
	case *ahptypes.TerminalDataAction:
		t.kept.record(a.Data)
	case *ahptypes.TerminalClearedAction:
		t.kept = retention{}
	}
}

// start runs the user's shell in dir, on a pty where the platform has one.
func (t *terminal) start(ctx context.Context, dir string) error {
	cmd := shellCommand(ctx)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "TERM=xterm-256color")
	t.cmd = cmd

	size := &pty.Winsize{Cols: uint16(*t.state.Cols), Rows: uint16(*t.state.Rows)} //nolint:gosec // validated sizes
	f, err := pty.StartWithSize(cmd, size)
	if err == nil {
		t.input, t.output = f, f
		t.resize = func(cols, rows int64) error {
			return resizePty(f, &pty.Winsize{Cols: uint16(cols), Rows: uint16(rows)}) //nolint:gosec // validated sizes
		}
		return nil
	}
	if !errors.Is(err, pty.ErrUnsupported) {
		return err
	}
	// No pty: plain pipes, output and errors interleaved. The reader ends
	// once the shell, and whatever it left running, closes its end.
	cmd = exec.CommandContext(ctx, cmd.Path, cmd.Args[1:]...)
	cmd.Dir, cmd.Env = dir, os.Environ()
	t.cmd = cmd
	in, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	r, w, err := os.Pipe()
	if err != nil {
		return err
	}
	cmd.Stdout, cmd.Stderr = w, w
	err = cmd.Start()
	_ = w.Close()
	if err != nil {
		_ = r.Close()
		return err
	}
	t.input, t.output = in, r
	return nil
}

// resizePty resizes f within Control, which keeps f's descriptor from being
// closed, and reused by another shell, meanwhile.
func resizePty(f *os.File, size *pty.Winsize) error {
	conn, err := f.SyscallConn()
	if err != nil {
		return err
	}
	var resizeErr error
	if err := conn.Control(func(uintptr) { resizeErr = pty.Setsize(f, size) }); err != nil {
		return err
	}
	return resizeErr
}

// pump publishes the shell's output, then its exit.
func (m *Terminals) pump(t *terminal) {
	defer t.output.Close()
	buf := make([]byte, 32<<10)
	var carry []byte
	for {
		n, err := t.output.Read(buf)
		if n > 0 {
			data := append(carry, buf[:n]...)
			// A chunk may end inside a UTF-8 sequence: keep it for the next.
			whole := wire.TrimPartialRune(data)
			carry = slices.Clone(data[len(whole):])
			if len(whole) > 0 {
				m.publishOutput(t, strings.ToValidUTF8(string(whole), string(utf8.RuneError)))
			}
		}
		if err != nil {
			break
		}
	}
	exited := &ahptypes.TerminalExitedAction{Type: ahptypes.ActionTypeTerminalExited}
	_ = t.cmd.Wait()
	if t.cmd.ProcessState != nil {
		exited.ExitCode = new(int64(t.cmd.ProcessState.ExitCode()))
	}
	close(t.exited)
	m.publish(t, ahptypes.StateAction{Value: exited})
}

// retention tracks the output a terminal's state holds since it was last
// cleared, by whichever client or the host.
type retention struct {
	retained int
	// recent holds the latest output, at most 2*keptOutput bytes.
	recent []byte
}

func (r *retention) record(data string) {
	r.recent = append(r.recent, data...)
	if len(r.recent) > 2*keptOutput {
		r.recent = slices.Clone(r.recent[len(r.recent)-keptOutput:])
	}
	r.retained += len(data)
}

// output returns the actions that publish data: the data, or, once the
// terminal would keep too much, a clear and the latest lines.
func (r *retention) output(data string) []ahptypes.StateAction {
	if r.retained+len(data) <= maxOutput {
		return []ahptypes.StateAction{outputAction(data)}
	}
	latest := latestLines(append(slices.Clone(r.recent), data...), keptOutput)
	return []ahptypes.StateAction{
		{Value: &ahptypes.TerminalClearedAction{Type: ahptypes.ActionTypeTerminalCleared}},
		outputAction(string(latest)),
	}
}

// publishOutput publishes what the shell printed, bounded by what the
// terminal keeps.
func (m *Terminals) publishOutput(t *terminal, data string) {
	m.hub.Do(func(tx *protocol.Tx) {
		if tx.Channel(t.uri) != protocol.Channel(t) {
			return
		}
		for _, action := range t.kept.output(data) {
			tx.Dispatch(t.uri, action)
		}
	})
}

func outputAction(data string) ahptypes.StateAction {
	return ahptypes.StateAction{Value: &ahptypes.TerminalDataAction{Type: ahptypes.ActionTypeTerminalData, Data: data}}
}

// latestLines is the end of out, at most n bytes, from a line start, or
// at least a character start.
func latestLines(out []byte, n int) []byte {
	if len(out) > n {
		out = out[len(out)-n:]
	}
	if i := bytes.IndexByte(out, '\n'); i >= 0 {
		return out[i+1:]
	}
	for len(out) > 0 && !utf8.RuneStart(out[0]) {
		out = out[1:]
	}
	return out
}

// publish dispatches a terminal's actions while the terminal has its
// channel: once disposed of, its URI may name another terminal.
func (m *Terminals) publish(t *terminal, actions ...ahptypes.StateAction) {
	m.hub.Do(func(tx *protocol.Tx) {
		if tx.Channel(t.uri) != protocol.Channel(t) {
			return
		}
		for _, action := range actions {
			tx.Dispatch(t.uri, action)
		}
	})
}

// abandon stops a shell no channel shows, and reaps it.
func (t *terminal) abandon() {
	t.kill()
	_ = t.cmd.Wait()
}

// kill stops the shell, and closes its output: what it left running may
// hold the other end.
func (t *terminal) kill() {
	if t.cmd.Process != nil {
		_ = t.cmd.Process.Kill()
	}
	_ = t.input.Close()
	_ = t.output.Close()
}

func (m *Terminals) disposeTerminal(uri ahptypes.URI) error {
	var t *terminal
	removed := false
	m.hub.Do(func(tx *protocol.Tx) {
		t = m.terminal(uri)
		if removed = t != nil && m.remove(tx, t); removed {
			publishCatalogue(tx)
		}
	})
	if !removed {
		return protocol.Errorf(ahptypes.ErrorCodeNotFound, "no terminal %s", uri)
	}
	t.kill()
	return nil
}

// disposeSessionTerminals disposes the terminals a session holds. They are
// chosen and removed at once: none can be claimed or replaced in between.
func (m *Terminals) disposeSessionTerminals(session ahptypes.URI) {
	var removed []*terminal
	m.hub.Do(func(tx *protocol.Tx) {
		for _, ch := range tx.Channels() {
			if t, ok := ch.(*terminal); ok {
				if c, ok := t.state.Claim.Value.(*ahptypes.TerminalSessionClaim); ok && c.Session == session {
					removed = append(removed, t)
				}
			}
		}
		removed = slices.DeleteFunc(removed, func(t *terminal) bool { return !m.remove(tx, t) })
		if len(removed) > 0 {
			publishCatalogue(tx)
		}
	})
	for _, t := range removed {
		t.kill()
	}
}

// remove takes t off its URI, and reports whether t still had it. The
// caller kills t, outside the hub lock.
func (m *Terminals) remove(tx *protocol.Tx, t *terminal) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.terminals[t.uri] != t {
		return false
	}
	delete(m.terminals, t.uri)
	tx.Remove(t.uri)
	return true
}

// publishCatalogue lists the terminals, as they are, on the root channel.
func publishCatalogue(tx *protocol.Tx) {
	infos := []ahptypes.TerminalInfo{}
	for uri, ch := range tx.Channels() {
		if t, ok := ch.(*terminal); ok {
			infos = append(infos, ahptypes.TerminalInfo{Resource: uri, Title: t.state.Title, Claim: t.state.Claim, Lifecycle: t.state.Lifecycle})
		}
	}
	slices.SortFunc(infos, func(a, b ahptypes.TerminalInfo) int { return strings.Compare(a.Resource, b.Resource) })
	tx.Dispatch(ahptypes.RootResourceURI, ahptypes.StateAction{Value: &ahptypes.RootTerminalsChangedAction{
		Type: ahptypes.ActionTypeRootTerminalsChanged, Terminals: infos,
	}})
}

// checkClaim accepts a claim for the client itself, or for a chat of an
// existing session.
func (m *Terminals) checkClaim(clientID string, claim ahptypes.TerminalClaim) error {
	switch c := claim.Value.(type) {
	case *ahptypes.TerminalClientClaim:
		if c.ClientId != clientID {
			return protocol.InvalidParams("a client claims terminals only for itself")
		}
	case *ahptypes.TerminalSessionClaim:
		if owner, ok := m.sessions.ChatSession(c.Chat); !ok || owner != c.Session {
			return protocol.InvalidParams("no chat %s in session %s", c.Chat, c.Session)
		}
	default:
		return protocol.InvalidParams("unknown claim")
	}
	return nil
}

func (m *Terminals) terminal(uri ahptypes.URI) *terminal {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.terminals[uri]
}

// closeTerminals kills every shell, at shutdown.
func (m *Terminals) closeTerminals() {
	m.mu.Lock()
	terminals := m.terminals
	m.terminals = make(map[ahptypes.URI]*terminal)
	m.mu.Unlock()
	for _, t := range terminals {
		t.kill()
		<-t.exited
	}
}

// shellCommand starts the user's interactive shell.
func shellCommand(ctx context.Context) *exec.Cmd {
	if goruntime.GOOS == "windows" {
		shell, _ := shellpath.DetectWindowsShell()
		return exec.CommandContext(ctx, shell)
	}
	return exec.CommandContext(ctx, shellpath.DetectUnixShell(), "-l")
}

func deref[T any](p *T) T {
	var zero T
	if p != nil {
		return *p
	}
	return zero
}
