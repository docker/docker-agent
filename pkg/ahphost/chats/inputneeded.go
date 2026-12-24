package chats

import "github.com/microsoft/agent-host-protocol/clients/go/ahptypes"

// inputNeeded lists what a chat's active turn waits for from the user:
// unanswered questions and tool calls awaiting confirmation.
func inputNeeded(chat *ahptypes.ChatState) []ahptypes.SessionInputRequest {
	turn := chat.ActiveTurn
	if turn == nil {
		return nil
	}
	var out []ahptypes.SessionInputRequest
	for _, part := range turn.ResponseParts {
		switch p := part.Value.(type) {
		case *ahptypes.InputRequestResponsePart:
			if p.Response == nil {
				out = append(out, ahptypes.SessionInputRequest{Value: &ahptypes.SessionChatInputRequest{
					Id: chat.Resource + "#" + p.Request.Id, Chat: chat.Resource,
					Kind: ahptypes.SessionInputRequestKindChatInput, Request: p.Request,
				}})
			}
		case *ahptypes.ToolCallResponsePart:
			if running, ok := p.ToolCall.Value.(*ahptypes.ToolCallRunningState); ok && running.Contributor != nil {
				if c, ok := running.Contributor.Value.(*ahptypes.ToolCallClientContributor); ok {
					out = append(out, ahptypes.SessionInputRequest{Value: &ahptypes.SessionToolClientExecutionRequest{
						Id: chat.Resource + "#" + running.ToolCallId, Chat: chat.Resource,
						Kind: ahptypes.SessionInputRequestKindToolClientExecution, TurnId: turn.Id, ClientId: c.ClientId, ToolCall: *running,
					}})
				}
				continue
			}
			var confirmation ahptypes.ToolCallConfirmationState
			var toolCallID string
			switch tc := p.ToolCall.Value.(type) {
			case *ahptypes.ToolCallPendingConfirmationState:
				confirmation.Value, toolCallID = tc, tc.ToolCallId
			case *ahptypes.ToolCallPendingResultConfirmationState:
				confirmation.Value, toolCallID = tc, tc.ToolCallId
			default:
				continue
			}
			out = append(out, ahptypes.SessionInputRequest{Value: &ahptypes.SessionToolConfirmationRequest{
				Id: chat.Resource + "#" + toolCallID, Chat: chat.Resource,
				Kind: ahptypes.SessionInputRequestKindToolConfirmation, TurnId: turn.Id, ToolCall: confirmation,
			}})
		}
	}
	return out
}

func inputNeededID(r ahptypes.SessionInputRequest) (string, bool) {
	switch v := r.Value.(type) {
	case *ahptypes.SessionChatInputRequest:
		return v.Id, true
	case *ahptypes.SessionToolConfirmationRequest:
		return v.Id, true
	case *ahptypes.SessionToolClientExecutionRequest:
		return v.Id, true
	case *ahptypes.SessionToolAuthenticationRequest:
		return v.Id, true
	}
	return "", false
}
