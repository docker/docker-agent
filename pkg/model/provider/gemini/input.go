package gemini

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"log/slog"
	"slices"
	"strings"

	"google.golang.org/genai/interactions/models/interactions"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/modelinfo"
	"github.com/docker/docker-agent/pkg/tools"
)

// defaultThoughtSignature tells Gemini to skip thought-signature validation.
// It is needed when replaying tool calls produced by a non-Gemini model (e.g.
// during per-tool model routing).
// See https://ai.google.dev/gemini-api/docs/thought-signatures
var defaultThoughtSignature = []byte("skip_thought_signature_validator")

// conversation is the Interactions form of a chat history.
type conversation struct {
	systemInstruction string
	steps             []interactions.Step
}

// inputConverter turns chat messages into Interactions steps.
type inputConverter struct {
	caps modelinfo.ModelCapabilities

	conv conversation
	// calls are the tool calls of the open tool turn, used to resolve the
	// native call ID and name of the tool results that follow it.
	calls       []tools.ToolCall
	callIndex   map[string]int
	pendingTool []pendingToolResult
	// deferredSystem holds system messages sent during a tool turn: Gemini
	// expects results right after their calls, so they follow the results.
	deferredSystem []interactions.SystemInputStep
}

type pendingToolResult struct {
	step  interactions.FunctionResultStep
	order int
}

func convertMessages(ctx context.Context, messages []chat.Message, caps modelinfo.ModelCapabilities) conversation {
	c := &inputConverter{caps: caps, callIndex: map[string]int{}}
	for i := range messages {
		c.add(ctx, &messages[i])
	}
	c.endToolTurn()
	return c.conv
}

func (c *inputConverter) add(ctx context.Context, msg *chat.Message) {
	if msg.Content == "" && len(msg.MultiContent) == 0 && len(msg.ToolCalls) == 0 && msg.ToolCallID == "" {
		return
	}

	switch {
	case msg.Role == chat.MessageRoleTool && msg.ToolCallID != "":
		c.addToolResult(ctx, msg)
		return
	case msg.Role == chat.MessageRoleSystem:
		c.addSystem(ctx, msg)
		return
	}

	c.endToolTurn()
	switch msg.Role {
	case chat.MessageRoleAssistant:
		c.addAssistant(ctx, msg)
	default:
		if content := c.messageContent(ctx, msg); len(content) > 0 {
			appendStep(c, interactions.UserInputStep{Content: content})
		}
	}
}

// addSystem folds leading system messages into the system instruction, defers
// those sent during a tool turn, and keeps the others in place.
func (c *inputConverter) addSystem(ctx context.Context, msg *chat.Message) {
	content := c.messageContent(ctx, msg)
	if len(content) == 0 {
		return
	}
	if len(c.calls) > 0 {
		c.deferredSystem = append(c.deferredSystem, interactions.SystemInputStep{Content: content})
		return
	}
	if len(c.conv.steps) > 0 {
		appendStep(c, interactions.SystemInputStep{Content: content})
		return
	}
	var texts []string
	if c.conv.systemInstruction != "" {
		texts = append(texts, c.conv.systemInstruction)
	}
	for _, part := range content {
		if part.TextContent != nil {
			texts = append(texts, part.TextContent.Text)
		}
	}
	c.conv.systemInstruction = strings.Join(texts, "\n\n")
}

func (c *inputConverter) addAssistant(ctx context.Context, msg *chat.Message) {
	content := c.messageContent(ctx, msg)
	if len(content) == 0 && len(msg.ToolCalls) == 0 {
		return
	}

	signature := msg.ThoughtSignature
	if len(signature) == 0 && len(msg.ToolCalls) > 0 {
		signature = defaultThoughtSignature
	}
	if len(signature) > 0 {
		c.appendThought(signature)
	}
	if len(content) > 0 {
		appendStep(c, interactions.ModelOutputStep{Content: content})
	}

	c.calls = msg.ToolCalls
	for i, call := range msg.ToolCalls {
		c.callIndex[call.ID] = i
		args := map[string]any{}
		if call.Function.Arguments != "" {
			dec := json.NewDecoder(strings.NewReader(call.Function.Arguments))
			dec.UseNumber()
			if err := dec.Decode(&args); err != nil {
				slog.WarnContext(ctx, "Gemini: replaying tool call with unparsable arguments as empty", "tool", call.Function.Name, "error", err)
				args = map[string]any{}
			}
		}
		appendStep(c, interactions.FunctionCallStep{ID: nativeCallID(call), Name: call.Function.Name, Arguments: args})
	}
}

func (c *inputConverter) addToolResult(ctx context.Context, msg *chat.Message) {
	callID, name := msg.ToolCallID, ""
	order := len(c.calls) + len(c.pendingTool)
	if i, ok := c.callIndex[msg.ToolCallID]; ok {
		callID, name, order = nativeCallID(c.calls[i]), c.calls[i].Function.Name, i
	}

	step := interactions.FunctionResultStep{CallID: callID, Result: c.toolResult(ctx, msg)}
	if name != "" {
		step.Name = &name
	}
	if msg.IsError {
		step.IsError = new(true)
	}
	c.pendingTool = append(c.pendingTool, pendingToolResult{step: step, order: order})
}

func (c *inputConverter) toolResult(ctx context.Context, msg *chat.Message) interactions.FunctionResultStepResultUnion {
	var attachments []interactions.FunctionResultSubcontent
	for _, part := range msg.MultiContent {
		if part.Type == chat.MessagePartTypeText {
			continue
		}
		content, ok := c.partContent(ctx, part)
		if !ok {
			continue
		}
		if sub, ok := functionResultSubcontent(content); ok {
			attachments = append(attachments, sub)
		}
	}
	if len(attachments) == 0 {
		return interactions.NewFunctionResultStepResultUnion(msg.Content)
	}
	text := interactions.NewFunctionResultSubcontent(interactions.TextContent{Text: msg.Content})
	return interactions.NewFunctionResultStepResultUnion(append([]interactions.FunctionResultSubcontent{text}, attachments...))
}

// endToolTurn appends buffered tool results in call order, then the system
// messages deferred during the turn. Parallel tools finish out of order, but
// Gemini matches results to calls positionally.
func (c *inputConverter) endToolTurn() {
	slices.SortStableFunc(c.pendingTool, func(a, b pendingToolResult) int { return cmp.Compare(a.order, b.order) })
	for _, result := range c.pendingTool {
		appendStep(c, result.step)
	}
	for _, step := range c.deferredSystem {
		appendStep(c, step)
	}
	c.pendingTool = nil
	c.deferredSystem = nil
	clear(c.callIndex)
	c.calls = nil
}

func (c *inputConverter) appendThought(signature []byte) {
	encoded := base64.StdEncoding.EncodeToString(signature)
	appendStep(c, interactions.ThoughtStep{Signature: &encoded})
}

func appendStep[T interactions.StepMember](c *inputConverter, step T) {
	c.conv.steps = append(c.conv.steps, interactions.NewStep(step))
}

func (c *inputConverter) messageContent(ctx context.Context, msg *chat.Message) []interactions.Content {
	if len(msg.MultiContent) == 0 {
		if msg.Content == "" {
			return nil
		}
		return []interactions.Content{textContent(msg.Content)}
	}
	content := make([]interactions.Content, 0, len(msg.MultiContent))
	for _, part := range msg.MultiContent {
		if converted, ok := c.partContent(ctx, part); ok {
			content = append(content, converted)
		}
	}
	return content
}

func (c *inputConverter) partContent(ctx context.Context, part chat.MessagePart) (interactions.Content, bool) {
	switch part.Type {
	case chat.MessagePartTypeText:
		return textContent(part.Text), true
	case chat.MessagePartTypeImageURL:
		return imageURLContent(part.ImageURL)
	case chat.MessagePartTypeDocument:
		if part.Document == nil {
			return interactions.Content{}, false
		}
		content, err := convertDocument(ctx, *part.Document, c.caps)
		if err != nil {
			slog.WarnContext(ctx, "failed to convert document attachment", "error", err, "doc", part.Document.Name)
			return interactions.Content{}, false
		}
		if content == nil {
			return interactions.Content{}, false
		}
		return *content, true
	default:
		return interactions.Content{}, false
	}
}

// nativeCallID is the ID Gemini assigned to a call, falling back to ours for
// calls produced by another provider.
func nativeCallID(call tools.ToolCall) string {
	return cmp.Or(call.ProviderID, call.ID)
}
