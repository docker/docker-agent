package gemini

import (
	"google.golang.org/genai/interactions/models/interactions"
)

// These transport categories label diagnostics and the embedding route; they
// never contain request content.
const (
	apiSurfaceGeminiAPI = "gemini_api"
	apiSurfaceVertexAI  = "vertex_ai"
	apiSurfaceGateway   = "gateway"
)

// RequestShape summarizes a chat request without prompt, schema, payload, or
// credential fields.
type RequestShape struct {
	// ResponseFormats lists the requested output format kinds, e.g.
	// ["text", "image"]. Never their schemas.
	ResponseFormats []string

	// BuiltInToolKinds lists the enabled server-side tools (google_search,
	// google_maps, code_execution, url_context).
	BuiltInToolKinds []string

	// FunctionToolCount is the number of caller-supplied function tools.
	// Never their names, descriptions, or parameter schemas.
	FunctionToolCount int

	StreamFunctionCallArguments bool

	// StructuredOutputPresent reports whether a JSON response schema was
	// requested, never the schema itself.
	StructuredOutputPresent bool

	ThinkingLevel       string
	ThinkingSummaries   string
	NoThinkingRequested bool

	// APISurface is "gemini_api", "vertex_ai", or "gateway".
	APISurface string

	// OutputCapabilityKnown records whether image output was resolved from an
	// explicit configuration override instead of the catalogue.
	OutputCapabilityKnown   bool
	OutputCapabilityEnabled bool
}

func newRequestShape(c *Client, req *chatRequest) RequestShape {
	shape := RequestShape{
		FunctionToolCount:       req.functionToolCount,
		NoThinkingRequested:     c.ModelOptions.NoThinking(),
		APISurface:              c.apiSurface,
		OutputCapabilityKnown:   c.ModelConfig.OutputCapabilities != nil && c.ModelConfig.OutputCapabilities.Image != nil,
		OutputCapabilityEnabled: req.imageOutputEnabled,
	}

	body := req.body
	for _, tool := range body.Tools {
		if tool.Type != interactions.ToolTypeFunction {
			shape.BuiltInToolKinds = append(shape.BuiltInToolKinds, string(tool.Type))
		}
	}
	if body.ResponseFormat != nil {
		for _, format := range body.ResponseFormat.ArrayOfResponseFormat {
			switch {
			case format.TextResponseFormat != nil:
				shape.ResponseFormats = append(shape.ResponseFormats, "text")
				shape.StructuredOutputPresent = shape.StructuredOutputPresent || format.TextResponseFormat.Schema != nil
			case format.ImageResponseFormat != nil:
				shape.ResponseFormats = append(shape.ResponseFormats, "image")
			}
		}
	}
	if config := body.GenerationConfig; config != nil {
		shape.StreamFunctionCallArguments = config.StreamFunctionCallArguments != nil && *config.StreamFunctionCallArguments
		if config.ThinkingLevel != nil {
			shape.ThinkingLevel = string(*config.ThinkingLevel)
		}
		if config.ThinkingSummaries != nil {
			shape.ThinkingSummaries = string(*config.ThinkingSummaries)
		}
	}
	return shape
}

// LogAttrs renders the shape as a flat slog key/value list.
func (s RequestShape) LogAttrs() []any {
	return []any{
		"response_formats", s.ResponseFormats,
		"built_in_tool_kinds", s.BuiltInToolKinds,
		"function_tool_count", s.FunctionToolCount,
		"stream_function_call_arguments", s.StreamFunctionCallArguments,
		"structured_output_present", s.StructuredOutputPresent,
		"thinking_level", s.ThinkingLevel,
		"thinking_summaries", s.ThinkingSummaries,
		"no_thinking_requested", s.NoThinkingRequested,
		"api_surface", s.APISurface,
		"output_capability_known", s.OutputCapabilityKnown,
		"output_capability_enabled", s.OutputCapabilityEnabled,
	}
}
