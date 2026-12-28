package terminals

import (
	"io"
	"os/exec"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/ahphost/internal/ahptest"
	"github.com/docker/docker-agent/pkg/ahphost/protocol"
)

const (
	otherURI = "ahp-terminal:/t2"
	sessionA = "ahp-session:/a"
	sessionB = "ahp-session:/b"
)

type size struct{ cols, rows int64 }

// fakeTerminal is a terminal without a shell: its input stays in typed.
type fakeTerminal struct {
	*terminal

	sizes  chan size
	killed atomic.Bool
}

// fakeInput is the input of a fake terminal, closed when it is killed.
type fakeInput struct {
	io.Writer

	close func()
}

func (i fakeInput) Close() error {
	i.close()
	return nil
}

// newFake makes a running terminal; onKill, if any, runs each time it is killed.
func newFake(uri ahptypes.URI, claim ahptypes.TerminalClaim, onKill func()) *fakeTerminal {
	f := &fakeTerminal{sizes: make(chan size, 8)}
	exited := make(chan struct{})
	exit := sync.OnceFunc(func() { close(exited) })
	f.terminal = &terminal{
		uri: uri,
		state: &ahptypes.TerminalState{
			Content:   []ahptypes.TerminalContentPart{},
			Lifecycle: ahptypes.TerminalLifecycleState{Value: &ahptypes.TerminalRunningLifecycleState{Status: ahptypes.TerminalLifecycleStatusRunning}},
			Claim:     claim,
		},
		cmd: &exec.Cmd{},
		input: fakeInput{Writer: io.Discard, close: func() {
			f.killed.Store(true)
			if onKill != nil {
				onKill()
			}
			exit()
		}},
		output: io.NopCloser(nil),
		resize: func(cols, rows int64) error {
			f.sizes <- size{cols, rows}
			return nil
		},
		exited: exited,
		typed:  make(chan []byte, 8),
	}
	return f
}

func clientClaim() ahptypes.TerminalClaim {
	return ahptypes.TerminalClaim{Value: &ahptypes.TerminalClientClaim{Kind: ahptypes.TerminalClaimKindClient, ClientId: ahptest.ClientID}}
}

func sessionClaim(session ahptypes.URI) ahptypes.TerminalClaim {
	return ahptypes.TerminalClaim{Value: &ahptypes.TerminalSessionClaim{Kind: ahptypes.TerminalClaimKindSession, Session: session}}
}

func newTerminals(t *testing.T) *Terminals {
	t.Helper()
	s := protocol.NewServer(&ahptypes.Implementation{Name: "test"})
	return New(s.Hub(), t.TempDir(), nil, noSessions{})
}

// add registers f the way createTerminal does.
func add(m *Terminals, f *fakeTerminal) error {
	var err error
	m.hub.Do(func(tx *protocol.Tx) {
		if err = tx.Add(f.uri, f.terminal); err == nil {
			m.mu.Lock()
			m.terminals[f.uri] = f.terminal
			m.mu.Unlock()
			publishCatalogue(tx)
		}
	})
	return err
}

func validate(m *Terminals, uri ahptypes.URI, rule protocol.Rule) error {
	var err error
	m.hub.Do(func(tx *protocol.Tx) { err = rule.Validate(tx.Channel(uri)) })
	return err
}

func channel(m *Terminals, uri ahptypes.URI) protocol.Channel {
	var ch protocol.Channel
	m.hub.Do(func(tx *protocol.Tx) { ch = tx.Channel(uri) })
	return ch
}

// disposeSessionA fails the test if disposal deadlocks: killing a terminal
// under the hub lock does, once its onKill uses the hub.
func disposeSessionA(t *testing.T, m *Terminals) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		m.disposeSessionTerminals(sessionA)
	}()
	receive(t, done)
}

func receive[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(ahptest.WaitTimeout):
		t.Fatal("timed out")
		panic("unreachable")
	}
}

// effectRules are the rules whose effects reach the shell.
var effectRules = map[string]func(*Terminals) protocol.Rule{
	"input": func(m *Terminals) protocol.Rule {
		return m.inputRule(&ahptypes.TerminalInputAction{Type: ahptypes.ActionTypeTerminalInput, Data: "ls\n"})
	},
	"resize": func(m *Terminals) protocol.Rule {
		return m.resizeRule(&ahptypes.TerminalResizedAction{Type: ahptypes.ActionTypeTerminalResized, Cols: 120, Rows: 40})
	},
}

func TestEffectsReachTheValidatedTerminal(t *testing.T) {
	m := newTerminals(t)
	f := newFake(terminalURI, clientClaim(), nil)
	require.NoError(t, add(m, f))

	for _, newRule := range effectRules {
		rule := newRule(m)
		require.NoError(t, validate(m, terminalURI, rule))
		rule.Effect()
	}

	assert.Equal(t, "ls\n", string(receive(t, f.typed)))
	assert.Equal(t, size{120, 40}, receive(t, f.sizes))
	assert.Empty(t, f.typed)
	assert.Empty(t, f.sizes)
}

func TestEffectsSkipAReplacedTerminal(t *testing.T) {
	for name, newRule := range effectRules {
		t.Run(name, func(t *testing.T) {
			m := newTerminals(t)
			original := newFake(terminalURI, clientClaim(), nil)
			require.NoError(t, add(m, original))
			rule := newRule(m)
			require.NoError(t, validate(m, terminalURI, rule))

			require.NoError(t, m.disposeTerminal(terminalURI))
			replacement := newFake(terminalURI, clientClaim(), nil)
			require.NoError(t, add(m, replacement))
			rule.Effect()

			for _, f := range []*fakeTerminal{original, replacement} {
				assert.Empty(t, f.typed)
				assert.Empty(t, f.sizes)
			}
		})
	}
}

func TestEffectsSkipADisposedTerminal(t *testing.T) {
	for name, newRule := range effectRules {
		t.Run(name, func(t *testing.T) {
			m := newTerminals(t)
			f := newFake(terminalURI, clientClaim(), nil)
			require.NoError(t, add(m, f))
			rule := newRule(m)
			require.NoError(t, validate(m, terminalURI, rule))

			require.NoError(t, m.disposeTerminal(terminalURI))
			rule.Effect()

			assert.True(t, f.killed.Load())
			assert.Empty(t, f.typed)
			assert.Empty(t, f.sizes)
		})
	}
}

// An effect may wait behind another client's: its terminal may be replaced
// meanwhile.
func TestQueuedInputSkipsAReplacement(t *testing.T) {
	var m *Terminals
	h := ahptest.Serve(t, func(s *protocol.Server) {
		m = New(s.Hub(), t.TempDir(), nil, noSessions{})
		m.Register(s)
	})
	resizing, unblock := make(chan struct{}), make(chan struct{})
	unblockOnce := sync.OnceFunc(func() { close(unblock) })
	t.Cleanup(unblockOnce)
	original := newFake(terminalURI, clientClaim(), nil)
	original.resize = func(int64, int64) error {
		close(resizing)
		<-unblock
		return nil
	}
	require.NoError(t, add(m, original))

	first, _ := h.Connect(t)
	second := h.Dial(t)
	_, err := second.Initialize(t.Context(), "c2", []string{"1.0.0"}, nil)
	require.NoError(t, err)
	sub := second.AttachSubscription(terminalURI)

	ahptest.Dispatch(t, first, terminalURI, &ahptypes.TerminalResizedAction{Type: ahptypes.ActionTypeTerminalResized, Cols: 120, Rows: 40})
	receive(t, resizing)
	require.True(t, ahptest.Accepted(t, second, sub, terminalURI, &ahptypes.TerminalInputAction{Type: ahptypes.ActionTypeTerminalInput, Data: "stale"}))

	require.NoError(t, m.disposeTerminal(terminalURI))
	replacement := newFake(terminalURI, clientClaim(), nil)
	require.NoError(t, add(m, replacement))
	unblockOnce()

	require.True(t, ahptest.Accepted(t, second, sub, terminalURI, &ahptypes.TerminalInputAction{Type: ahptypes.ActionTypeTerminalInput, Data: "fresh"}))
	assert.Equal(t, "fresh", string(receive(t, replacement.typed)))
	assert.Empty(t, replacement.typed)
	assert.Empty(t, original.typed)
}

func TestSessionDisposalKillsOnlyItsTerminals(t *testing.T) {
	m := newTerminals(t)
	mine := []*fakeTerminal{
		newFake("ahp-terminal:/a1", sessionClaim(sessionA), nil),
		newFake("ahp-terminal:/a2", sessionClaim(sessionA), nil),
	}
	others := []*fakeTerminal{
		newFake("ahp-terminal:/b", sessionClaim(sessionB), nil),
		newFake("ahp-terminal:/c", clientClaim(), nil),
	}
	for _, f := range append(mine, others...) {
		require.NoError(t, add(m, f))
	}

	disposeSessionA(t, m)

	for _, f := range mine {
		assert.True(t, f.killed.Load())
		assert.Nil(t, channel(m, f.uri))
		assert.Nil(t, m.terminal(f.uri))
	}
	for _, f := range others {
		assert.False(t, f.killed.Load())
		assert.Same(t, f.terminal, channel(m, f.uri))
		assert.Same(t, f.terminal, m.terminal(f.uri))
	}
	var listed []ahptypes.URI
	m.hub.Do(func(tx *protocol.Tx) {
		for _, info := range tx.Root().Terminals {
			listed = append(listed, info.Resource)
		}
	})
	assert.Equal(t, []ahptypes.URI{"ahp-terminal:/b", "ahp-terminal:/c"}, listed)
}

// addPair adds two terminals of sessionA. As the first is killed, between
// can act on the URI of the other: disposal kills them in no set order.
func addPair(t *testing.T, m *Terminals, between func(other ahptypes.URI)) {
	t.Helper()
	var killed atomic.Bool // not a sync.Once: between may kill the other
	for uri, other := range map[ahptypes.URI]ahptypes.URI{terminalURI: otherURI, otherURI: terminalURI} {
		require.NoError(t, add(m, newFake(uri, sessionClaim(sessionA), func() {
			if !killed.Swap(true) {
				between(other)
			}
		})))
	}
}

func TestSessionDisposalSparesAReplacement(t *testing.T) {
	m := newTerminals(t)
	var replacement *fakeTerminal
	var addErr error
	addPair(t, m, func(other ahptypes.URI) {
		_ = m.disposeTerminal(other)
		replacement = newFake(other, sessionClaim(sessionA), nil)
		addErr = add(m, replacement)
	})

	disposeSessionA(t, m)

	require.NotNil(t, replacement)
	require.NoError(t, addErr)
	assert.False(t, replacement.killed.Load())
	assert.Same(t, replacement.terminal, channel(m, replacement.uri))
	assert.Same(t, replacement.terminal, m.terminal(replacement.uri))
}

func TestSessionDisposalSparesAReclaimedTerminal(t *testing.T) {
	reclaim := &ahptypes.TerminalClaimedAction{Type: ahptypes.ActionTypeTerminalClaimed, Claim: clientClaim()}

	t.Run("claimed before", func(t *testing.T) {
		m := newTerminals(t)
		f := newFake(terminalURI, sessionClaim(sessionA), nil)
		require.NoError(t, add(m, f))
		m.hub.Dispatch(terminalURI, ahptypes.StateAction{Value: reclaim})

		disposeSessionA(t, m)

		assert.False(t, f.killed.Load())
		assert.Same(t, f.terminal, channel(m, terminalURI))
	})

	t.Run("too late to claim", func(t *testing.T) {
		m := newTerminals(t)
		claimable := true
		addPair(t, m, func(other ahptypes.URI) { claimable = channel(m, other) != nil })

		disposeSessionA(t, m)

		assert.False(t, claimable, "a terminal about to be killed could still be claimed")
	})
}

func TestRemoveIgnoresAReplacement(t *testing.T) {
	m := newTerminals(t)
	original := newFake(terminalURI, clientClaim(), nil)
	require.NoError(t, add(m, original))
	require.NoError(t, m.disposeTerminal(terminalURI))
	replacement := newFake(terminalURI, clientClaim(), nil)
	require.NoError(t, add(m, replacement))

	m.hub.Do(func(tx *protocol.Tx) { assert.False(t, m.remove(tx, original.terminal)) })

	assert.Same(t, replacement.terminal, channel(m, terminalURI))
	assert.Same(t, replacement.terminal, m.terminal(terminalURI))
}
