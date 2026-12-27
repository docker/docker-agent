package chat

import (
	"encoding/json"
	"log/slog"
	"slices"

	"github.com/docker/docker-agent/pkg/tools"
)

// Clone returns a deep copy of the message, duplicating all slice and pointer
// fields that would otherwise alias the original.
func (m *Message) Clone() Message {
	cp := *m
	cp.ToolResultMeta = cloneToolResultMeta(cp.ToolResultMeta)
	cp.OpenAIResponse = cp.OpenAIResponse.Clone()
	if cp.MultiContent != nil {
		orig := cp.MultiContent
		cp.MultiContent = make([]MessagePart, len(orig))
		for i, part := range orig {
			if part.ImageURL != nil {
				imgCopy := *part.ImageURL
				part.ImageURL = &imgCopy
			}
			if part.File != nil {
				fileCopy := *part.File
				part.File = &fileCopy
			}
			if part.Document != nil {
				docCopy := *part.Document
				if part.Document.Source.InlineData != nil {
					docCopy.Source.InlineData = slices.Clone(part.Document.Source.InlineData)
				}
				part.Document = &docCopy
			}
			cp.MultiContent[i] = part
		}
	}
	if cp.FunctionCall != nil {
		fcCopy := *cp.FunctionCall
		cp.FunctionCall = &fcCopy
	}
	if cp.ToolCalls != nil {
		cp.ToolCalls = slices.Clone(cp.ToolCalls)
	}
	if cp.ToolDefinitions != nil {
		cp.ToolDefinitions = cloneToolDefinitions(cp.ToolDefinitions)
	}
	if cp.Usage != nil {
		usageCopy := *cp.Usage
		cp.Usage = &usageCopy
	}
	if cp.ThoughtSignature != nil {
		cp.ThoughtSignature = slices.Clone(cp.ThoughtSignature)
	}
	cp.ProviderState = cp.ProviderState.Clone()
	cp.Compaction = cp.Compaction.Clone()
	return cp
}

// cloneToolResultMeta snapshots display data as JSON, matching persisted session metadata.
func cloneToolResultMeta(meta any) any {
	if meta == nil {
		return nil
	}
	if raw, ok := meta.(json.RawMessage); ok {
		return slices.Clone(raw)
	}
	data, err := json.Marshal(meta)
	if err != nil {
		// Invalid display metadata must not alias mutable state in the source message.
		slog.Warn("Dropping unserializable tool result metadata from message snapshot", "error", err)
		return nil
	}
	return json.RawMessage(data)
}

func cloneToolDefinitions(src []tools.Tool) []tools.Tool {
	if src == nil {
		return nil
	}
	out := make([]tools.Tool, len(src))
	for i, tool := range src {
		out[i] = tool
		out[i].Parameters = cloneSchemaValue(tool.Parameters)
		out[i].OutputSchema = cloneSchemaValue(tool.OutputSchema)
		out[i].Annotations = cloneToolAnnotations(tool.Annotations)
	}
	return out
}

func cloneToolAnnotations(src tools.ToolAnnotations) tools.ToolAnnotations {
	cp := src
	if src.DestructiveHint != nil {
		hint := *src.DestructiveHint
		cp.DestructiveHint = &hint
	}
	if src.OpenWorldHint != nil {
		hint := *src.OpenWorldHint
		cp.OpenWorldHint = &hint
	}
	return cp
}

func cloneSchemaValue(v any) any {
	switch x := v.(type) {
	case map[string]any:
		cp := make(map[string]any, len(x))
		for k, v := range x {
			cp[k] = cloneSchemaValue(v)
		}
		return cp
	case []any:
		cp := make([]any, len(x))
		for i, v := range x {
			cp[i] = cloneSchemaValue(v)
		}
		return cp
	default:
		return v
	}
}
