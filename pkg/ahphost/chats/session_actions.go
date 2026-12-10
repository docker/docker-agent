package chats

import (
	"context"
	"encoding/json"
	"errors"
	"maps"

	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"

	"github.com/docker/docker-agent/pkg/ahphost/protocol"
)

func (cs *Chats) registerSessionActions(s *protocol.Server) {
	sessionAction[*ahptypes.SessionTitleChangedAction](s)
	sessionAction[*ahptypes.SessionIsReadChangedAction](s)
	sessionAction[*ahptypes.SessionIsArchivedChangedAction](s)

	protocol.OnAction(s, func(ctx context.Context, channel ahptypes.URI, a *ahptypes.SessionActiveClientSetAction) protocol.Rule {
		claimErr := claimActive(ctx, a.ActiveClient)
		return protocol.Rule{
			Validate: onSession(func(*ahptypes.SessionState) error { return claimErr }),
			Effect:   func() { cs.applyClientTools(channel) },
		}
	})

	protocol.OnAction(s, func(ctx context.Context, channel ahptypes.URI, a *ahptypes.SessionActiveClientRemovedAction) protocol.Rule {
		clientID := protocol.Caller(ctx)
		return protocol.Rule{
			Validate: onSession(func(*ahptypes.SessionState) error {
				if a.ClientId != clientID {
					return errors.New("a client can only remove itself")
				}
				return nil
			}),
			Effect: func() { cs.removeActiveClient(channel, a.ClientId) },
		}
	})

	protocol.OnAction(s, func(_ context.Context, channel ahptypes.URI, a *ahptypes.SessionConfigChangedAction) protocol.Rule {
		return protocol.Rule{
			Validate: onSession(func(s *ahptypes.SessionState) error {
				if s.Config == nil {
					return errors.New("this session has no settings")
				}
				given := a.Config
				if a.Replace == nil || !*a.Replace {
					given = mergeValues(s.Config.Values, a.Config)
				}
				_, err := resolveSessionValues(cs.backend.Safety(s.Provider), given)
				return err
			}),
			Effect: func() { cs.applySessionSettings(channel) },
		}
	})

	protocol.OnAction(s, func(ctx context.Context, channel ahptypes.URI, a *ahptypes.SessionMcpServerStartRequestedAction) protocol.Rule {
		return protocol.Rule{
			Validate: onSession(func(s *ahptypes.SessionState) error {
				if !hasMcpServer(s, a.Id) {
					return errors.New("no such MCP server")
				}
				return nil
			}),
			Effect: func() { cs.restartMcpServer(ctx, channel, a.Id) },
		}
	})

	sharedServers[*ahptypes.SessionMcpServerStopRequestedAction](s)
	sharedServers[*ahptypes.SessionMcpServerBackgroundRequestedAction](s)
	sharedServers[*ahptypes.SessionCustomizationToggledAction](s)

	protocol.OnAction(s, func(_ context.Context, _ ahptypes.URI, a *ahptypes.SessionDefaultChatChangedAction) protocol.Rule {
		return protocol.Rule{Validate: onSession(func(s *ahptypes.SessionState) error {
			if a.DefaultChat != nil && !hasChat(s, *a.DefaultChat) {
				return errors.New("the chat is not in this session")
			}
			return nil
		})}
	})
}

// sessionAction accepts an action of type A on any session.
func sessionAction[A any](s *protocol.Server) {
	protocol.OnAction(s, func(context.Context, ahptypes.URI, A) protocol.Rule {
		return protocol.Rule{Validate: onSession(func(*ahptypes.SessionState) error { return nil })}
	})
}

// sharedServers refuses an action of type A, which would stop or toggle
// MCP servers every session shares.
func sharedServers[A any](s *protocol.Server) {
	protocol.OnAction(s, func(context.Context, ahptypes.URI, A) protocol.Rule {
		return protocol.Rule{Validate: onSession(func(*ahptypes.SessionState) error { return errors.New(errKeptServers) })}
	})
}

// claimActive accepts a client only as an active client of its own.
func claimActive(ctx context.Context, client ahptypes.SessionActiveClient) error {
	if client.ClientId != protocol.Caller(ctx) {
		return errors.New("a client can only set itself as active")
	}
	return nil
}

func onSession(validate func(*ahptypes.SessionState) error) func(protocol.Channel) error {
	return func(ch protocol.Channel) error {
		s, ok := ch.(*sessionChannel)
		if !ok {
			return errors.New("not a session channel")
		}
		return validate(s.state)
	}
}

func onChat(validate func(chat *ahptypes.ChatState, owner *ahptypes.SessionState) error) func(protocol.Channel) error {
	return func(ch protocol.Channel) error {
		c, ok := ch.(*chatChannel)
		if !ok {
			return errors.New("not a chat channel")
		}
		return validate(c.state, c.session.state)
	}
}

func mergeValues(base, changes map[string]json.RawMessage) map[string]json.RawMessage {
	merged := maps.Clone(base)
	if merged == nil {
		merged = make(map[string]json.RawMessage)
	}
	maps.Copy(merged, changes)
	return merged
}

func hasChat(s *ahptypes.SessionState, uri ahptypes.URI) bool {
	for _, c := range s.Chats {
		if c.Resource == uri {
			return true
		}
	}
	return false
}
