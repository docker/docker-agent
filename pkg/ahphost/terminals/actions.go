package terminals

import (
	"context"
	"errors"
	"log/slog"
	"math"

	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"

	"github.com/docker/docker-agent/pkg/ahphost/protocol"
)

func (m *Terminals) registerActions(s *protocol.Server) {
	protocol.OnAction(s, func(_ context.Context, _ ahptypes.URI, a *ahptypes.TerminalInputAction) protocol.Rule {
		return m.inputRule(a)
	})

	protocol.OnAction(s, func(_ context.Context, _ ahptypes.URI, a *ahptypes.TerminalResizedAction) protocol.Rule {
		return m.resizeRule(a)
	})

	protocol.OnAction(s, func(ctx context.Context, _ ahptypes.URI, a *ahptypes.TerminalClaimedAction) protocol.Rule {
		// Checked before the hub lock: the claim names a chat of a session.
		claimErr := m.checkClaim(protocol.Caller(ctx), a.Claim)
		return protocol.Rule{Validate: onTerminal(func(*terminal) error { return claimErr })}
	})

	protocol.OnAction(s, func(context.Context, ahptypes.URI, *ahptypes.TerminalTitleChangedAction) protocol.Rule {
		return protocol.Rule{Validate: onTerminal(accept)}
	})

	protocol.OnAction(s, func(context.Context, ahptypes.URI, *ahptypes.TerminalClearedAction) protocol.Rule {
		return protocol.Rule{Validate: onTerminal(accept)}
	})
}

func (m *Terminals) inputRule(a *ahptypes.TerminalInputAction) protocol.Rule {
	return m.boundRule(func(t *terminal) error {
		if _, running := t.state.Lifecycle.Value.(*ahptypes.TerminalRunningLifecycleState); !running {
			return errors.New("the terminal has exited")
		}
		return nil
	}, func(t *terminal) {
		if !t.typeIn([]byte(a.Data)) {
			slog.Debug("Terminal input dropped: the shell is not reading it", "terminal", t.uri)
		}
	})
}

func (m *Terminals) resizeRule(a *ahptypes.TerminalResizedAction) protocol.Rule {
	return m.boundRule(func(*terminal) error {
		if !validSize(a.Cols) || !validSize(a.Rows) {
			return errors.New("invalid size")
		}
		return nil
	}, func(t *terminal) {
		if t.resize == nil {
			return
		}
		if err := t.resize(a.Cols, a.Rows); err != nil {
			slog.Debug("Terminal resize failed", "terminal", t.uri, "error", err)
		}
	})
}

func accept(*terminal) error { return nil }

// validSize is a terminal dimension a pty takes.
func validSize(n int64) bool { return n > 0 && n <= math.MaxUint16 }

func onTerminal(validate func(*terminal) error) func(protocol.Channel) error {
	return func(ch protocol.Channel) error {
		t, ok := ch.(*terminal)
		if !ok {
			return errors.New("not a terminal channel")
		}
		return validate(t)
	}
}

// boundRule runs effect on the terminal validate accepted, unless it was
// disposed of since: its URI may name another terminal by then.
func (m *Terminals) boundRule(validate func(*terminal) error, effect func(*terminal)) protocol.Rule {
	var bound *terminal
	return protocol.Rule{
		Validate: onTerminal(func(t *terminal) error {
			if err := validate(t); err != nil {
				return err
			}
			bound = t
			return nil
		}),
		Effect: func() {
			if bound != nil && m.terminal(bound.uri) == bound {
				effect(bound)
			}
		},
	}
}
