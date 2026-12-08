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
	protocol.OnAction(s, func(_ context.Context, channel ahptypes.URI, a *ahptypes.TerminalInputAction) protocol.Rule {
		return protocol.Rule{
			Validate: onTerminal(func(t *terminal) error {
				if _, running := t.state.Lifecycle.Value.(*ahptypes.TerminalRunningLifecycleState); !running {
					return errors.New("the terminal has exited")
				}
				return nil
			}),
			Effect: m.withTerminal(channel, func(t *terminal) {
				if _, err := t.input.Write([]byte(a.Data)); err != nil {
					slog.Debug("Terminal input lost", "terminal", channel, "error", err)
				}
			}),
		}
	})

	protocol.OnAction(s, func(_ context.Context, channel ahptypes.URI, a *ahptypes.TerminalResizedAction) protocol.Rule {
		return protocol.Rule{
			Validate: onTerminal(func(*terminal) error {
				if !validSize(a.Cols) || !validSize(a.Rows) {
					return errors.New("invalid size")
				}
				return nil
			}),
			Effect: m.withTerminal(channel, func(t *terminal) {
				if t.resize == nil {
					return
				}
				if err := t.resize(a.Cols, a.Rows); err != nil {
					slog.Debug("Terminal resize failed", "terminal", channel, "error", err)
				}
			}),
		}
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

// withTerminal runs effect on a terminal that is still open.
func (m *Terminals) withTerminal(uri ahptypes.URI, effect func(*terminal)) func() {
	return func() {
		if t := m.terminal(uri); t != nil {
			effect(t)
		}
	}
}
