package chats

import (
	"context"
	"encoding/json"
	"log/slog"

	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"

	"github.com/docker/docker-agent/pkg/tools"
)

// publishServerTools lists, on the session, the tools its agent may call.
func (cs *Chats) publishServerTools(ctx context.Context, sessionURI, chatURI ahptypes.URI) {
	r := cs.runner(chatURI)
	if r == nil {
		return
	}
	agentTools, err := r.chat.Tools(ctx)
	if err != nil {
		slog.WarnContext(ctx, "Failed to list the agent's tools", "session", sessionURI, "error", err)
		return
	}
	// Published only while the chat is the session's: it may be replaced
	// while its tools load.
	r.publish(sessionURI, ahptypes.StateAction{Value: &ahptypes.SessionServerToolsChangedAction{
		Type: ahptypes.ActionTypeSessionServerToolsChanged, Tools: toolDefinitions(agentTools),
	}})
}

func toolDefinitions(agentTools []tools.Tool) []ahptypes.ToolDefinition {
	defs := make([]ahptypes.ToolDefinition, 0, len(agentTools))
	for _, t := range agentTools {
		def := ahptypes.ToolDefinition{Name: t.Name}
		if title := t.DisplayName(); title != "" && title != t.Name {
			def.Title = &title
		}
		if t.Description != "" {
			def.Description = new(t.Description)
		}
		if t.Parameters != nil {
			if raw, err := json.Marshal(t.Parameters); err == nil {
				def.InputSchema = new(json.RawMessage(raw))
			}
		}
		// MCP annotations, which AHP shares.
		if raw, err := json.Marshal(t.Annotations); err == nil {
			var annotations ahptypes.ToolAnnotations
			if json.Unmarshal(raw, &annotations) == nil {
				def.Annotations = &annotations
			}
		}
		defs = append(defs, def)
	}
	return defs
}
