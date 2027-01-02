package bedrock

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime/document"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/modelinfo"
	"github.com/docker/docker-agent/pkg/modelsdev"
	"github.com/docker/docker-agent/pkg/tools"
)

// convertMessages handles Bedrock's Converse API constraints:
// - Tool results must immediately follow the assistant message with tool_use
// - Multiple consecutive tool results must be grouped into a single user message
//
// thinks reports whether the request thinks, which makes the API require the
// recorded reasoning of the active tool loop.
func convertMessages(ctx context.Context, messages []chat.Message, id modelsdev.ID, store *modelsdev.Store, override *modelinfo.CapsOverride, enableCaching, thinks bool) ([]types.Message, []types.SystemContentBlock) {
	var bedrockMessages []types.Message
	var systemBlocks []types.SystemContentBlock
	loopStart := chat.ActiveToolLoopStart(messages)

	for i := 0; i < len(messages); i++ {
		msg := &messages[i]

		switch msg.Role {
		case chat.MessageRoleSystem:
			// Extract system messages into separate system blocks
			if len(msg.MultiContent) > 0 {
				for _, part := range msg.MultiContent {
					if part.Type == chat.MessagePartTypeText {
						systemBlocks = append(systemBlocks, &types.SystemContentBlockMemberText{
							Value: part.Text,
						})
					}
				}
			} else {
				systemBlocks = append(systemBlocks, &types.SystemContentBlockMemberText{
					Value: msg.Content,
				})
			}

		case chat.MessageRoleUser:
			contentBlocks := convertUserContent(ctx, msg, id, store, override)
			if len(contentBlocks) > 0 {
				bedrockMessages = append(bedrockMessages, types.Message{
					Role:    types.ConversationRoleUser,
					Content: contentBlocks,
				})
			}

		case chat.MessageRoleAssistant:
			contentBlocks := convertAssistantContent(msg, thinks && i >= loopStart)
			if len(contentBlocks) > 0 {
				bedrockMessages = append(bedrockMessages, types.Message{
					Role:    types.ConversationRoleAssistant,
					Content: contentBlocks,
				})
			}

		case chat.MessageRoleTool:
			// Group consecutive tool results into a single user message
			// This satisfies Bedrock's requirement that tool results immediately follow
			// the assistant message with tool_use blocks
			var toolResultBlocks []types.ContentBlock
			j := i
			for j < len(messages) && messages[j].Role == chat.MessageRoleTool {
				if messages[j].ToolCallID != "" {
					toolResultBlocks = append(toolResultBlocks, &types.ContentBlockMemberToolResult{
						Value: types.ToolResultBlock{
							ToolUseId: new(messages[j].ToolCallID),
							Content:   convertToolResultContent(ctx, &messages[j], id, store, override),
						},
					})
				}
				j++
			}
			if len(toolResultBlocks) > 0 {
				bedrockMessages = append(bedrockMessages, types.Message{
					Role:    types.ConversationRoleUser,
					Content: toolResultBlocks,
				})
			}
			// Skip the messages we already processed
			i = j - 1
		}
	}

	// Cache points after system and on last 2 messages optimize multi-turn conversations:
	// the stable prefix (system + tools + older context) gets cached while recent messages change.
	if enableCaching {
		if len(systemBlocks) > 0 {
			systemBlocks = append(systemBlocks, &types.SystemContentBlockMemberCachePoint{
				Value: types.CachePointBlock{Type: types.CachePointTypeDefault},
			})
		}
		applyCachePointsToMessages(bedrockMessages)
	}

	return bedrockMessages, systemBlocks
}

func applyCachePointsToMessages(messages []types.Message) {
	// Add cache points to the last 2 messages (or all if fewer exist)
	start := max(0, len(messages)-2)
	for i := len(messages) - 1; i >= start; i-- {
		msg := &messages[i]
		if len(msg.Content) == 0 {
			continue
		}
		msg.Content = append(msg.Content, &types.ContentBlockMemberCachePoint{
			Value: types.CachePointBlock{Type: types.CachePointTypeDefault},
		})
	}
}

func convertUserContent(ctx context.Context, msg *chat.Message, id modelsdev.ID, store *modelsdev.Store, override *modelinfo.CapsOverride) []types.ContentBlock {
	var blocks []types.ContentBlock

	if len(msg.MultiContent) > 0 {
		for _, part := range msg.MultiContent {
			switch part.Type {
			case chat.MessagePartTypeText:
				blocks = append(blocks, &types.ContentBlockMemberText{
					Value: part.Text,
				})
			case chat.MessagePartTypeImageURL:
				// Note: superseded by MessagePartTypeDocument.
				if part.ImageURL != nil {
					if imageBlock := convertImageURL(part.ImageURL); imageBlock != nil {
						blocks = append(blocks, imageBlock)
					}
				}
			case chat.MessagePartTypeDocument:
				if part.Document != nil {
					docBlocks, err := convertDocument(ctx, *part.Document, id, store, override)
					if err != nil {
						slog.WarnContext(ctx, "failed to convert document attachment", "error", err, "doc", part.Document.Name)
						continue
					}
					blocks = append(blocks, docBlocks...)
				}
			}
		}
	} else {
		blocks = append(blocks, &types.ContentBlockMemberText{
			Value: msg.Content,
		})
	}

	return blocks
}

func convertToolResultContent(ctx context.Context, msg *chat.Message, id modelsdev.ID, store *modelsdev.Store, override *modelinfo.CapsOverride) []types.ToolResultContentBlock {
	if len(msg.MultiContent) == 0 {
		return []types.ToolResultContentBlock{&types.ToolResultContentBlockMemberText{Value: msg.Content}}
	}

	var blocks []types.ToolResultContentBlock
	for _, part := range msg.MultiContent {
		switch part.Type {
		case chat.MessagePartTypeText:
			blocks = append(blocks, &types.ToolResultContentBlockMemberText{Value: part.Text})
		case chat.MessagePartTypeImageURL:
			if part.ImageURL != nil {
				if imageBlock := convertImageURL(part.ImageURL); imageBlock != nil {
					if image, ok := imageBlock.(*types.ContentBlockMemberImage); ok {
						blocks = append(blocks, &types.ToolResultContentBlockMemberImage{Value: image.Value})
					}
				}
			}
		case chat.MessagePartTypeDocument:
			if part.Document == nil {
				continue
			}
			docBlocks, err := convertDocument(ctx, *part.Document, id, store, override)
			if err != nil {
				slog.WarnContext(ctx, "failed to convert tool result document attachment", "error", err, "doc", part.Document.Name)
				continue
			}
			blocks = append(blocks, contentBlocksToToolResultBlocks(docBlocks)...)
		}
	}
	if len(blocks) == 0 {
		blocks = append(blocks, &types.ToolResultContentBlockMemberText{Value: msg.Content})
	}
	return blocks
}

func contentBlocksToToolResultBlocks(contentBlocks []types.ContentBlock) []types.ToolResultContentBlock {
	blocks := make([]types.ToolResultContentBlock, 0, len(contentBlocks))
	for _, block := range contentBlocks {
		switch block := block.(type) {
		case *types.ContentBlockMemberText:
			blocks = append(blocks, &types.ToolResultContentBlockMemberText{Value: block.Value})
		case *types.ContentBlockMemberImage:
			blocks = append(blocks, &types.ToolResultContentBlockMemberImage{Value: block.Value})
		case *types.ContentBlockMemberDocument:
			blocks = append(blocks, &types.ToolResultContentBlockMemberDocument{Value: block.Value})
		}
	}
	return blocks
}

func convertImageURL(imageURL *chat.MessageImageURL) types.ContentBlock {
	if !strings.HasPrefix(imageURL.URL, "data:") {
		return nil
	}

	parts := strings.SplitN(imageURL.URL, ",", 2)
	if len(parts) != 2 {
		return nil
	}

	// Decode base64 data
	imageData, err := base64.StdEncoding.DecodeString(parts[1])
	if err != nil {
		return nil
	}

	// Determine format from media type
	var format types.ImageFormat
	switch {
	case strings.Contains(parts[0], "image/jpeg"):
		format = types.ImageFormatJpeg
	case strings.Contains(parts[0], "image/png"):
		format = types.ImageFormatPng
	case strings.Contains(parts[0], "image/gif"):
		format = types.ImageFormatGif
	case strings.Contains(parts[0], "image/webp"):
		format = types.ImageFormatWebp
	default:
		format = types.ImageFormatJpeg
	}

	return &types.ContentBlockMemberImage{
		Value: types.ImageBlock{
			Format: format,
			Source: &types.ImageSourceMemberBytes{
				Value: imageData,
			},
		},
	}
}

// convertAssistantContent converts an assistant turn. keepReasoning replays its
// recorded reasoning even when the flattened copy changed; see
// recoveredNativeBlocks.
func convertAssistantContent(msg *chat.Message, keepReasoning bool) []types.ContentBlock {
	if blocks, ok := replayNativeBlocks(msg); ok {
		return blocks
	}

	var blocks []types.ContentBlock

	// Flattened fallback (order: thinking, text, tool_use). A signature without
	// text is signed thinking whose display was omitted, not redacted content.
	// A turn whose reasoning changed since it was recorded loses it.
	if recovered, ok := recoveredNativeBlocks(msg, keepReasoning); ok {
		return recovered
	}
	recorded := msg.HasOwnRawContent(providerName)
	if recorded && recordedReasoning(msg) {
		slog.Warn("Bedrock: omitting thinking that changed after it was recorded")
	}
	if msg.ThinkingSignature != "" && !recorded {
		blocks = append(blocks, &types.ContentBlockMemberReasoningContent{
			Value: &types.ReasoningContentBlockMemberReasoningText{
				Value: types.ReasoningTextBlock{
					Text:      new(msg.ReasoningContent),
					Signature: new(msg.ThinkingSignature),
				},
			},
		})
	}

	// Add text content if present
	if msg.Content != "" {
		blocks = append(blocks, &types.ContentBlockMemberText{
			Value: msg.Content,
		})
	}

	// Add tool use blocks for tool calls
	for _, tc := range msg.ToolCalls {
		var input map[string]any
		if err := decodeJSON([]byte(tc.Function.Arguments), &input); err != nil || input == nil {
			input = make(map[string]any)
		}

		// Convert input map to document (required by Bedrock)
		inputDoc := toolInputDocument(input)

		blocks = append(blocks, &types.ContentBlockMemberToolUse{
			Value: types.ToolUseBlock{
				ToolUseId: new(tc.ID),
				Name:      new(tc.Function.Name),
				Input:     inputDoc,
			},
		})
	}

	return blocks
}

// withoutToolBlocks renders the tool traffic of a request without tools (a
// compaction, or an agent that has none) as text: Converse rejects toolUse and
// toolResult blocks without a toolConfig.
func withoutToolBlocks(messages []chat.Message) []chat.Message {
	names := map[string]string{}
	out := slices.Clone(messages)
	for i := range out {
		msg := &out[i]
		switch {
		case msg.Role == chat.MessageRoleTool:
			text := fmt.Sprintf("[Result of tool %s]", names[msg.ToolCallID])
			parts := msg.MultiContent
			if !slices.ContainsFunc(parts, func(p chat.MessagePart) bool { return p.Type == chat.MessagePartTypeText }) {
				text += "\n" + msg.Content
			}
			if len(parts) > 0 {
				parts = append([]chat.MessagePart{{Type: chat.MessagePartTypeText, Text: text}}, parts...)
			}
			*msg = chat.Message{Role: chat.MessageRoleUser, Content: text, MultiContent: parts}
		case msg.Role == chat.MessageRoleAssistant && len(msg.ToolCalls) > 0:
			var text strings.Builder
			text.WriteString(msg.Content)
			for _, call := range msg.ToolCalls {
				names[call.ID] = call.Function.Name
				fmt.Fprintf(&text, "\n[Called tool %s with %s]", call.Function.Name, call.Function.Arguments)
			}
			*msg = chat.Message{Role: msg.Role, Content: strings.TrimSpace(text.String())}
		}
	}
	return out
}

func convertToolConfig(requestTools []tools.Tool, enableCaching bool) *types.ToolConfiguration {
	if len(requestTools) == 0 {
		return nil
	}

	toolSpecs := make([]types.Tool, 0, len(requestTools)+1)
	for _, tool := range requestTools {
		schema := convertToolSchema(tool.Parameters)
		toolSpecs = append(toolSpecs, &types.ToolMemberToolSpec{
			Value: types.ToolSpecification{
				Name:        new(tool.Name),
				Description: new(tool.Description),
				InputSchema: &types.ToolInputSchemaMemberJson{
					Value: schema,
				},
			},
		})
	}

	// Cache point after tools: tool definitions remain stable across conversation turns
	if enableCaching {
		toolSpecs = append(toolSpecs, &types.ToolMemberCachePoint{
			Value: types.CachePointBlock{Type: types.CachePointTypeDefault},
		})
	}

	return &types.ToolConfiguration{
		Tools:      toolSpecs,
		ToolChoice: &types.ToolChoiceMemberAuto{Value: types.AutoToolChoice{}},
	}
}

func convertToolSchema(params any) document.Interface {
	schema, err := tools.SchemaToMap(params)
	if err != nil {
		slog.Debug("Bedrock tool schema conversion failed, using empty schema", "error", err)
		schema = map[string]any{
			"type":       "object",
			"properties": map[string]any{},
		}
	}
	tools.OrderedSchemaProperties(schema)
	return orderedToolSchema{Interface: document.NewLazyDocument(schema), schema: schema}
}

// orderedToolSchema supplies JSON bytes directly; Smithy's map encoder does not
// honor encoding/json.Marshaler and would discard the declaration order.
type orderedToolSchema struct {
	document.Interface

	schema map[string]any
}

func (s orderedToolSchema) MarshalSmithyDocument() ([]byte, error) {
	return json.Marshal(s.schema)
}
