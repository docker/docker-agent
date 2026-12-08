package chats

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"strings"
	"sync"

	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"

	"github.com/docker/docker-agent/pkg/ahphost/translate"
	"github.com/docker/docker-agent/pkg/tools"
)

// clientCalls hands results that clients send to the tool calls waiting
// for them. Either may come first.
type clientCalls struct {
	mu    sync.Mutex
	calls map[string]*clientCall
}

type clientCall struct {
	// client runs the call; empty until the call waits.
	client string
	result chan *tools.ToolCallResult
}

func (c *clientCalls) call(id string) *clientCall {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.calls == nil {
		c.calls = make(map[string]*clientCall)
	}
	call := c.calls[id]
	if call == nil {
		call = &clientCall{result: make(chan *tools.ToolCallResult, 1)}
		c.calls[id] = call
	}
	return call
}

func (c *clientCalls) deliver(id string, result *tools.ToolCallResult) {
	select {
	case c.call(id).result <- result:
	default:
	}
}

// abandon fails the waiting calls of a client that left: it will not
// complete them.
func (c *clientCalls) abandon(client string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, call := range c.calls {
		if call.client != client {
			continue
		}
		select {
		case call.result <- &tools.ToolCallResult{Output: "the client that runs this tool left the session", IsError: true}:
		default:
		}
	}
}

func (c *clientCalls) forget(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.calls, id)
}

// await waits for the result of a call that client runs.
func (c *clientCalls) await(ctx context.Context, id, client string) (*tools.ToolCallResult, error) {
	call := c.call(id)
	c.mu.Lock()
	call.client = client
	c.mu.Unlock()
	defer c.forget(id)
	select {
	case result := <-call.result:
		return result, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// clientToolList turns the tools a session's active clients declare into
// tools of the agent, whose calls wait for the clients' results.
func clientToolList(clients []ahptypes.SessionActiveClient, calls *clientCalls) []tools.Tool {
	var list []tools.Tool
	for _, client := range clients {
		for _, def := range client.Tools {
			t := tools.Tool{
				Name:     def.Name,
				Category: translate.ClientToolCategory(client.ClientId),
				Handler: func(ctx context.Context, call tools.ToolCall, _ tools.Runtime) (*tools.ToolCallResult, error) {
					return calls.await(ctx, call.ID, client.ClientId)
				},
			}
			if def.Description != nil {
				t.Description = *def.Description
			}
			if def.InputSchema != nil {
				var schema any
				if json.Unmarshal(*def.InputSchema, &schema) == nil {
					t.Parameters = schema
				}
			}
			if t.Parameters == nil {
				t.Parameters = map[string]any{"type": "object", "properties": map[string]any{}}
			}
			if def.Annotations != nil {
				if raw, err := json.Marshal(def.Annotations); err == nil {
					_ = json.Unmarshal(raw, &t.Annotations)
				}
			}
			list = append(list, t)
		}
	}
	return list
}

// toolResult turns a client's result into the agent's. Its content maps
// as the MCP client maps the content of MCP results, which it mirrors.
func toolResult(r ahptypes.ToolCallResult) *tools.ToolCallResult {
	result := &tools.ToolCallResult{IsError: !r.Success}
	var texts []string
	for _, c := range r.Content {
		switch v := c.Value.(type) {
		case *ahptypes.ToolResultTextContent:
			texts = append(texts, v.Text)
		case *ahptypes.ToolResultResourceContent:
			texts = append(texts, v.Uri)
		case *ahptypes.ToolResultEmbeddedResourceContent:
			switch {
			case strings.HasPrefix(v.ContentType, "image/"), v.ContentType == "application/pdf":
				result.Documents = append(result.Documents, tools.DocumentContent{Name: resourceName(v.ContentType), MimeType: v.ContentType, Data: v.Data})
			case strings.HasPrefix(v.ContentType, "text/"):
				text, err := base64.StdEncoding.DecodeString(v.Data)
				if err != nil {
					continue
				}
				result.Documents = append(result.Documents, tools.DocumentContent{Name: resourceName(v.ContentType), MimeType: v.ContentType, Text: string(text)})
			case strings.HasPrefix(v.ContentType, "audio/"):
				result.Audios = append(result.Audios, tools.MediaContent{Data: v.Data, MimeType: v.ContentType})
			default:
				texts = append(texts, fmt.Sprintf("[embedded resource (%s, %d base64 bytes)]", v.ContentType, len(v.Data)))
			}
		}
	}
	result.Output = cmp.Or(strings.Join(texts, "\n"), r.PastTenseMessage.AsText())
	if r.StructuredContent != nil {
		if raw, err := json.Marshal(r.StructuredContent); err == nil {
			_ = json.Unmarshal(raw, &result.StructuredContent)
		}
	}
	return result
}

// resourceName names embedded content, which has no name of its own.
func resourceName(contentType string) string {
	if exts, _ := mime.ExtensionsByType(contentType); len(exts) > 0 {
		return "resource" + exts[0]
	}
	return "resource"
}

// applyClientTools gives every chat of a session the tools of its active clients.
func (cs *Chats) applyClientTools(session ahptypes.URI) {
	var clients []ahptypes.SessionActiveClient
	if !cs.store.sessionState(session, func(s *ahptypes.SessionState) {
		raw, _ := json.Marshal(s.ActiveClients)
		_ = json.Unmarshal(raw, &clients)
	}) {
		return
	}
	for _, r := range cs.sessionRunners(session) {
		r.chat.SetClientTools(clientToolList(clients, &r.clientCalls))
	}
}

// removeActiveClient takes a departed client's tools from the session's
// chats, and fails its calls in flight.
func (cs *Chats) removeActiveClient(session ahptypes.URI, client string) {
	cs.applyClientTools(session)
	for _, r := range cs.sessionRunners(session) {
		r.clientCalls.abandon(client)
	}
}

// clientToolCall finds a running call a client runs.
func clientToolCall(chat *ahptypes.ChatState, turnID, toolCallID string) (*ahptypes.ToolCallRunningState, error) {
	if chat.ActiveTurn == nil || chat.ActiveTurn.Id != turnID {
		return nil, errors.New("no such active turn")
	}
	for _, part := range chat.ActiveTurn.ResponseParts {
		if tc, ok := part.Value.(*ahptypes.ToolCallResponsePart); ok {
			if running, ok := tc.ToolCall.Value.(*ahptypes.ToolCallRunningState); ok && running.ToolCallId == toolCallID {
				return running, nil
			}
		}
	}
	return nil, errors.New("the tool call is not running")
}

// runBy reports whether a running call is the client's to run.
func runBy(call *ahptypes.ToolCallRunningState, clientID string) bool {
	if call.Contributor == nil {
		return false
	}
	c, ok := call.Contributor.Value.(*ahptypes.ToolCallClientContributor)
	return ok && c.ClientId == clientID
}
