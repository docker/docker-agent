package gemini

import (
	"context"
	"log/slog"

	"google.golang.org/genai/interactions/models/interactions"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/model/provider/providerutil"
	"github.com/docker/docker-agent/pkg/modelinfo"
	"github.com/docker/docker-agent/pkg/tools"
)

// chatRequest is a chat completion request in Interactions form, plus what
// the pre-dispatch checks and diagnostics need to know about it.
type chatRequest struct {
	body               interactions.CreateModelInteraction
	functionToolCount  int
	imageOutputEnabled bool
}

func (c *Client) buildChatRequest(ctx context.Context, messages []chat.Message, requestTools []tools.Tool) (*chatRequest, error) {
	imageOutputEnabled := c.ImageOutputEnabled(ctx)
	if err := c.checkImageOutputRequestCompatibility(ctx, imageOutputEnabled, len(requestTools) > 0); err != nil {
		return nil, err
	}

	config := c.generationConfig(ctx)
	c.applyThinking(ctx, config)

	conv := convertMessages(ctx, messages, modelinfo.ResolveCaps(ctx, c.ModelOptions.ModelsDevStore(), c.ID(), c.CapsOverride()))
	body := c.newInteraction(conv, config)
	body.Stream = new(true)
	builtInTools := c.builtInTools()
	body.Tools = builtInTools

	if len(requestTools) > 0 {
		functions, err := convertTools(requestTools)
		if err != nil {
			return nil, err
		}
		body.Tools = append(body.Tools, functions...)
		// Interactions API rejects stream_function_call_arguments unless all tools are functions.
		if len(builtInTools) == 0 {
			config.StreamFunctionCallArguments = new(true)
		}
	}

	var formats []interactions.ResponseFormat
	if structuredOutput := c.ModelOptions.StructuredOutput(); structuredOutput != nil {
		formats = append(formats, jsonResponseFormat(structuredOutput.Schema))
	}
	if c.wantsImageOutput(imageOutputEnabled) {
		formats = append(formats,
			interactions.NewResponseFormat(interactions.TextResponseFormat{}),
			interactions.NewResponseFormat(interactions.ImageResponseFormat{}),
		)
		body.SystemInstruction = appendImageOutputMediaFileInstruction(body.SystemInstruction)
	}
	if len(formats) > 0 {
		body.ResponseFormat = new(interactions.NewCreateModelInteractionResponseFormat(formats))
	}

	return &chatRequest{body: body, functionToolCount: len(requestTools), imageOutputEnabled: imageOutputEnabled}, nil
}

// newInteraction builds the stateless request shared by every call.
func (c *Client) newInteraction(conv conversation, config *interactions.GenerationConfig) interactions.CreateModelInteraction {
	body := interactions.CreateModelInteraction{
		Model:            interactions.Model(c.ModelConfig.Model),
		GenerationConfig: config,
		// Conversations are replayed in full on every request; nothing is kept server-side.
		Store: new(false),
	}
	if len(conv.steps) > 0 {
		body.Input = new(interactions.NewInteractionsInput(conv.steps))
	}
	if conv.systemInstruction != "" {
		body.SystemInstruction = &conv.systemInstruction
	}
	if tier := serviceTier(c.ModelConfig.ProviderOpts); tier != "" {
		body.ServiceTier = new(interactions.ServiceTier(tier))
	}
	return body
}

// generationConfig maps the model's sampling settings. Thinking is applied
// separately because rerank and chat requests configure it differently.
func (c *Client) generationConfig(ctx context.Context) *interactions.GenerationConfig {
	config := &interactions.GenerationConfig{}
	if c.ModelConfig.MaxTokens != nil {
		config.MaxOutputTokens = new(int(*c.ModelConfig.MaxTokens))
	}
	// Deprecated by the Interactions API but still accepted; honor explicit settings.
	if c.ModelConfig.Temperature != nil {
		config.Temperature = new(float32(*c.ModelConfig.Temperature)) //nolint:staticcheck // see above
	}
	if c.ModelConfig.TopP != nil {
		config.TopP = new(float32(*c.ModelConfig.TopP)) //nolint:staticcheck // see above
	}

	var unsupported []string
	if c.ModelConfig.FrequencyPenalty != nil {
		unsupported = append(unsupported, "frequency_penalty")
	}
	if c.ModelConfig.PresencePenalty != nil {
		unsupported = append(unsupported, "presence_penalty")
	}
	if _, ok := providerutil.GetProviderOptFloat64(c.ModelConfig.ProviderOpts, "top_k"); ok {
		unsupported = append(unsupported, "provider_opts.top_k")
	}
	if len(unsupported) > 0 {
		c.unsupportedParamsWarnOnce.Do(func() {
			slog.WarnContext(ctx, "Gemini does not support these sampling parameters; ignoring them",
				"model", c.ModelConfig.Model, "parameters", unsupported)
		})
	}
	return config
}

func jsonResponseFormat(schema map[string]any) interactions.ResponseFormat {
	return interactions.NewResponseFormat(interactions.TextResponseFormat{
		MimeType: new(interactions.TextResponseFormatMimeTypeApplicationJSON),
		Schema:   schema,
	})
}

// builtInToolOptions maps provider_opts keys to Gemini server-side tools.
var builtInToolOptions = []struct {
	key  string
	tool interactions.Tool
}{
	{"google_search", interactions.NewTool(interactions.GoogleSearch{})},
	{"google_maps", interactions.NewTool(interactions.GoogleMaps{})},
	{"code_execution", interactions.NewTool(interactions.CodeExecution{})},
	{"url_context", interactions.NewTool(interactions.URLContext{})},
}

func (c *Client) builtInTools() []interactions.Tool {
	var builtIn []interactions.Tool
	for _, option := range builtInToolOptions {
		if enabled, ok := providerutil.GetProviderOptBool(c.ModelConfig.ProviderOpts, option.key); ok && enabled {
			builtIn = append(builtIn, option.tool)
		}
	}
	return builtIn
}

func convertTools(requestTools []tools.Tool) ([]interactions.Tool, error) {
	converted := make([]interactions.Tool, 0, len(requestTools))
	for _, tool := range requestTools {
		parameters, err := ConvertParametersToSchema(tool.Parameters)
		if err != nil {
			return nil, err
		}
		converted = append(converted, interactions.NewTool(interactions.Function{
			Name:        new(tool.Name),
			Description: optional(tool.Description),
			Parameters:  parameters,
		}))
	}
	return converted, nil
}

func optional(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}
