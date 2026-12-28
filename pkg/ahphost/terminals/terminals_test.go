package terminals

import (
	"runtime"
	"strings"
	"testing"

	"github.com/microsoft/agent-host-protocol/clients/go/ahp"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/ahphost/internal/ahptest"
	"github.com/docker/docker-agent/pkg/ahphost/internal/wire"
	"github.com/docker/docker-agent/pkg/ahphost/protocol"
	"github.com/docker/docker-agent/pkg/ahphost/trust"
)

const terminalURI = "ahp-terminal:/t1"

// noSessions has no sessions to claim terminals for.
type noSessions struct{}

func (noSessions) ChatSession(ahptypes.URI) (ahptypes.URI, bool) { return "", false }

func (noSessions) OnSessionDisposed(func(ahptypes.URI)) {}

// startHost serves terminals under workspace trust.
func startHost(t *testing.T) *ahptest.Host {
	t.Helper()
	return ahptest.Serve(t, func(s *protocol.Server) {
		folders := trust.New(s.Hub())
		folders.Register(s)
		New(s.Hub(), t.TempDir(), folders, noSessions{}).Register(s)
	})
}

func terminalText(s *ahptypes.TerminalState) string {
	var b strings.Builder
	for _, part := range s.Content {
		if u, ok := part.Value.(*ahptypes.TerminalUnclassifiedPart); ok {
			b.WriteString(u.Value)
		}
	}
	return b.String()
}

// mirrorTerminal applies a terminal's actions until done holds.
func mirrorTerminal(t *testing.T, sub *ahp.Subscription, state *ahptypes.TerminalState, done func(*ahptypes.TerminalState) bool) {
	t.Helper()
	for !done(state) {
		select {
		case ev := <-sub.Events():
			if a, ok := ev.(ahp.SubscriptionEventAction); ok && a.Envelope.RejectionReason == nil {
				ahp.ApplyActionToTerminal(state, a.Envelope.Action)
			}
		case <-t.Context().Done():
			t.Fatalf("timed out; terminal shows %q", terminalText(state))
		}
	}
}

func TestTerminalRunsAShell(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a POSIX shell")
	}
	t.Setenv("SHELL", "/bin/sh")
	h := startHost(t)
	client, init := h.Connect(t, ahptypes.RootResourceURI)
	root := *init.Snapshots[0].State.Root
	rootSub := client.AttachSubscription(ahptypes.RootResourceURI)

	require.NoError(t, client.Request(t.Context(), "createTerminal", ahptypes.CreateTerminalParams{
		Channel: terminalURI, Claim: ahptypes.TerminalClaim{Value: &ahptypes.TerminalClientClaim{Kind: ahptypes.TerminalClaimKindClient, ClientId: ahptest.ClientID}},
		Name: new("build"), Cwd: new(wire.FileURI(t.TempDir())), Cols: new(int64(100)), Rows: new(int64(30)),
	}, nil))
	err := client.Request(t.Context(), "createTerminal", ahptypes.CreateTerminalParams{
		Channel: "ahp-terminal:/t2", Claim: ahptypes.TerminalClaim{Value: &ahptypes.TerminalClientClaim{Kind: ahptypes.TerminalClaimKindClient, ClientId: "someone-else"}},
	}, nil)
	assert.Equal(t, ahptypes.ErrorCodeInvalidParams, ahptest.RPCCode(t, err))

	// The Go SDK reads a terminal snapshot as a session's (v1.1.0 guesses
	// the state's type from its keys): decode it here.
	sub := client.AttachSubscription(terminalURI)
	var raw struct {
		Snapshot struct {
			State ahptypes.TerminalState `json:"state"`
		} `json:"snapshot"`
	}
	require.NoError(t, client.Request(t.Context(), "subscribe", ahptypes.SubscribeParams{Channel: terminalURI}, &raw))
	state := raw.Snapshot.State
	assert.Equal(t, "build", state.Title)
	assert.True(t, *state.IsPty)

	ahptest.Dispatch(t, client, terminalURI, &ahptypes.TerminalResizedAction{Type: ahptypes.ActionTypeTerminalResized, Cols: 120, Rows: 40})
	ahptest.Dispatch(t, client, terminalURI, &ahptypes.TerminalInputAction{Type: ahptypes.ActionTypeTerminalInput, Data: "echo ahp-$((40+2))\n"})
	mirrorTerminal(t, sub, &state, func(s *ahptypes.TerminalState) bool { return strings.Contains(terminalText(s), "ahp-42") })
	assert.Equal(t, int64(120), *state.Cols)
	ahptest.Dispatch(t, client, terminalURI, &ahptypes.TerminalInputAction{Type: ahptypes.ActionTypeTerminalInput, Data: "stty size\n"})
	mirrorTerminal(t, sub, &state, func(s *ahptypes.TerminalState) bool { return strings.Contains(terminalText(s), "40 120") })

	ahptest.Dispatch(t, client, terminalURI, &ahptypes.TerminalInputAction{Type: ahptypes.ActionTypeTerminalInput, Data: "exit 3\n"})
	mirrorTerminal(t, sub, &state, func(s *ahptypes.TerminalState) bool {
		_, exited := s.Lifecycle.Value.(*ahptypes.TerminalExitedLifecycleState)
		return exited
	})
	assert.Equal(t, int64(3), *state.Lifecycle.Value.(*ahptypes.TerminalExitedLifecycleState).ExitCode)

	// The root catalogue follows the terminal.
	for {
		ev := <-rootSub.Events()
		if a, ok := ev.(ahp.SubscriptionEventAction); ok {
			ahp.ApplyActionToRoot(&root, a.Envelope.Action)
		}
		if len(root.Terminals) == 1 {
			if _, exited := root.Terminals[0].Lifecycle.Value.(*ahptypes.TerminalExitedLifecycleState); exited {
				break
			}
		}
	}
	require.NoError(t, client.Request(t.Context(), "disposeTerminal", ahptypes.DisposeTerminalParams{Channel: terminalURI}, nil))
	err = client.Request(t.Context(), "subscribe", ahptypes.SubscribeParams{Channel: terminalURI}, nil)
	assert.Equal(t, ahptypes.ErrorCodeNotFound, ahptest.RPCCode(t, err))
}
