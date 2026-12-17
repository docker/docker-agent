package chats

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/url"
	"strings"

	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"

	"github.com/docker/docker-agent/pkg/tools"
	"github.com/docker/docker-agent/pkg/tools/lifecycle"
)

// errKeptServers explains why a session cannot stop or toggle its MCP servers.
const errKeptServers = "this host keeps a session's MCP servers running: it only restarts them"

// mcpCustomizations lists an agent's MCP toolsets as MCP server
// customizations, by toolset name.
func mcpCustomizations(provider string, statuses []tools.ToolsetStatus) []ahptypes.Customization {
	var out []ahptypes.Customization
	for _, ts := range statuses {
		if !strings.Contains(ts.Kind, "MCP") {
			continue
		}
		out = append(out, ahptypes.Customization{Value: &ahptypes.McpServerCustomization{
			Id: ts.Name, Name: ts.Name, Type: ahptypes.CustomizationTypeMcpServer,
			Uri:   "docker-agent:/agents/" + url.PathEscape(provider) + "/toolsets/" + url.PathEscape(ts.Name),
			State: mcpState(ts),
		}})
	}
	return out
}

func mcpState(ts tools.ToolsetStatus) ahptypes.McpServerState {
	switch ts.State {
	case lifecycle.StateStarting, lifecycle.StateRestarting:
		return ahptypes.McpServerState{Value: &ahptypes.McpServerStartingState{Kind: ahptypes.McpServerStatusStarting}}
	case lifecycle.StateReady, lifecycle.StateDegraded:
		return ahptypes.McpServerState{Value: &ahptypes.McpServerReadyState{Kind: ahptypes.McpServerStatusReady}}
	case lifecycle.StateFailed:
		message := "the server failed"
		if ts.LastError != nil {
			message = ts.LastError.Error()
		}
		return ahptypes.McpServerState{Value: &ahptypes.McpServerErrorState{
			Kind: ahptypes.McpServerStatusError, Error: ahptypes.ErrorInfo{ErrorType: "mcpServerFailed", Message: message},
		}}
	}
	return ahptypes.McpServerState{Value: &ahptypes.McpServerStoppedState{Kind: ahptypes.McpServerStatusStopped}}
}

// refreshCustomizations publishes the state of a session's MCP servers:
// the whole list the first time, then the servers whose state changed.
// Every chat runs its own servers; the session shows its default chat's.
func (cs *Chats) refreshCustomizations(session ahptypes.URI) {
	var defaultChat ahptypes.URI
	cs.store.sessionState(session, func(s *ahptypes.SessionState) {
		if s.DefaultChat != nil {
			defaultChat = *s.DefaultChat
		}
	})
	r := cs.runner(defaultChat)
	if r == nil {
		return
	}
	// Encoded under the hub lock: reducers change the published states.
	var provider string
	var listed bool
	published := make(map[string][]byte)
	known := cs.store.sessionState(session, func(s *ahptypes.SessionState) {
		provider, listed = s.Provider, s.Customizations != nil
		for _, c := range s.Customizations {
			if m, ok := c.Value.(*ahptypes.McpServerCustomization); ok {
				published[m.Id], _ = json.Marshal(m.State)
			}
		}
	})
	if !known {
		return
	}
	next := mcpCustomizations(provider, r.chat.Toolsets())
	if !listed {
		if next == nil {
			next = []ahptypes.Customization{}
		}
		cs.hub.Dispatch(session, ahptypes.StateAction{Value: &ahptypes.SessionCustomizationsChangedAction{
			Type: ahptypes.ActionTypeSessionCustomizationsChanged, Customizations: next,
		}})
		return
	}
	for _, c := range next {
		m := c.Value.(*ahptypes.McpServerCustomization)
		state, _ := json.Marshal(m.State)
		if !bytes.Equal(state, published[m.Id]) {
			cs.hub.Dispatch(session, ahptypes.StateAction{Value: &ahptypes.SessionMcpServerStateChangedAction{
				Type: ahptypes.ActionTypeSessionMcpServerStateChanged, Id: m.Id, State: m.State,
			}})
		}
	}
}

// restartMcpServer restarts an MCP server in every chat of a session,
// then publishes its state.
func (cs *Chats) restartMcpServer(ctx context.Context, session ahptypes.URI, name string) {
	runners := cs.sessionRunners(session)
	go func() {
		for _, r := range runners {
			if err := r.chat.RestartToolset(ctx, name); err != nil {
				slog.WarnContext(ctx, "Failed to restart MCP server", "session", session, "chat", r.uri, "server", name, "error", err)
			}
		}
		cs.refreshCustomizations(session)
	}()
}

// sessionRunners returns the runners of a session's chats.
func (cs *Chats) sessionRunners(session ahptypes.URI) []*chatRunner {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	var runners []*chatRunner
	for _, r := range cs.runners {
		if r.session == session {
			runners = append(runners, r)
		}
	}
	return runners
}

// hasMcpServer reports whether a session lists an MCP server.
func hasMcpServer(s *ahptypes.SessionState, id string) bool {
	for _, c := range s.Customizations {
		if m, ok := c.Value.(*ahptypes.McpServerCustomization); ok && m.Id == id {
			return true
		}
	}
	return false
}
