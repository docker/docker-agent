package openai

import (
	"log/slog"
	"slices"
	"strings"

	"github.com/openai/openai-go/v3/packages/param"
	"github.com/openai/openai-go/v3/responses"
	"github.com/openai/openai-go/v3/shared"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/model/provider/contracts"
	"github.com/docker/docker-agent/pkg/modelinfo"
	"github.com/docker/docker-agent/pkg/tools"
)

// PromptUpdateSupport implements [contracts.PromptUpdateRenderer] for the
// Responses API of OpenAI itself. Hosted tool search manages its own tool
// list, so it is left out. See
// https://developers.openai.com/api/docs/guides/keep-prefix-unchanged
func (c *Client) PromptUpdateSupport() (contracts.PromptUpdateSupport, bool) {
	if c.ModelConfig.Provider != "openai" || !c.firstPartyResponses() ||
		c.ModelConfig.ProviderOpts["api_type"] == "openai_chatcompletions" ||
		c.NativeToolSearchEnabled() ||
		!modelinfo.SupportsAdditionalTools(c.ModelConfig.Model) {
		return contracts.PromptUpdateSupport{}, false
	}
	effort, err := c.responseEffort()
	if err != nil {
		return contracts.PromptUpdateSupport{}, false
	}
	return contracts.PromptUpdateSupport{Effort: effort, EffortUpdates: modelinfo.SupportsConfigurationUpdate(c.ModelConfig.Model)}, true
}

// responseEffort returns the reasoning.effort of a Responses request, empty
// for the model default.
func (c *Client) responseEffort() (string, error) {
	switch {
	case !modelinfo.UsesReasoningEffort(c.ModelConfig.Model):
		return "", nil
	case c.ModelOptions.NoThinking():
		// Send an explicit effort so the model spends as few output tokens
		// as possible on reasoning, leaving room for visible text: "none"
		// on a genuine OpenAI vendor endpoint whose model has a real off
		// switch (see [sendsRealNoneEffort]), "low" otherwise —
		// older models (o3-mini, o1) only accept low/medium/high.
		if sendsRealNoneEffort(&c.ModelConfig, c.ModelOptions.OpenAIVendor()) {
			return "none", nil
		}
		return "low", nil
	case c.ModelConfig.ThinkingBudget != nil:
		return openAIReasoningEffort(c.ModelConfig.ThinkingBudget)
	default:
		return "", nil
	}
}

// planPromptUpdates returns the messages to convert and the history their
// updates add up to, nil when the request is an ordinary one.
func (c *Client) planPromptUpdates(messages []chat.Message) ([]chat.Message, *chat.PromptHistory) {
	support, ok := c.PromptUpdateSupport()
	if !ok {
		return chat.LowerPromptUpdates(messages), nil
	}
	history, ok := chat.ReadPromptHistory(messages)
	if !ok {
		return chat.LowerPromptUpdates(messages), nil
	}
	// The recorded level is another model's when a fallback or a per-tool
	// model takes the turn.
	if history.Effort != support.Effort || !support.EffortUpdates {
		history.StartEffort = support.Effort
		messages = chat.WithoutEffortUpdates(messages)
	}
	return messages, &history
}

// promptUpdateRenderer turns the prompt updates of one request into input
// items. A tool stays declared for good: taking it away is said in text and
// enforced by [allowedTools].
type promptUpdateRenderer struct {
	declared map[string]bool
}

func newPromptUpdateRenderer(messages []chat.Message) *promptUpdateRenderer {
	r := &promptUpdateRenderer{declared: make(map[string]bool)}
	if history, ok := chat.ReadPromptHistory(messages); ok {
		for _, tool := range history.StartTools {
			r.declared[tool.Name] = true
		}
	}
	return r
}

func (r *promptUpdateRenderer) render(msg *chat.Message) []responses.ResponseInputItemUnionParam {
	var texts, available []string
	var added []responses.ToolUnionParam
	if text := strings.TrimSpace(msg.Content); text != "" {
		texts = append(texts, text)
	}
	for _, tool := range msg.PromptUpdate.ToolsAdded {
		available = append(available, tool.Name)
		if r.declared[tool.Name] {
			continue
		}
		function, err := responseFunctionTool(tool)
		if err != nil {
			slog.Warn("OpenAI: leaving out a tool with an invalid schema", "tool_name", tool.Name, "error", err)
			continue
		}
		r.declared[tool.Name] = true
		added = append(added, responses.ToolUnionParam{OfFunction: function})
	}
	if len(available) > 0 {
		// Without this, models can take the new tools for the complete list.
		texts = append(texts, "These tools are now available: "+strings.Join(available, ", ")+". Earlier tools stay available unless marked unavailable.")
	}
	if removed := msg.PromptUpdate.ToolsRemoved; len(removed) > 0 {
		texts = append(texts, "These tools are no longer available. Do not call them: "+strings.Join(removed, ", ")+".")
	}

	var items []responses.ResponseInputItemUnionParam
	if len(texts) > 0 {
		items = append(items, responses.ResponseInputItemUnionParam{OfMessage: &responses.EasyInputMessageParam{
			Role:    responses.EasyInputMessageRoleDeveloper,
			Content: responses.EasyInputMessageContentUnionParam{OfString: param.NewOpt(strings.Join(texts, "\n\n"))},
		}})
	}
	if len(added) > 0 {
		items = append(items, responses.ResponseInputItemParamOfAdditionalTools(added))
	}
	if level := msg.PromptUpdate.Effort; level != "" {
		items = append(items, responses.ResponseInputItemUnionParam{OfConfigurationUpdate: &responses.ResponseConfigurationUpdateItemParam{
			Reasoning: responses.ResponseConfigurationUpdateItemParamReasoning{Effort: shared.ReasoningEffort(level)},
		}})
	}
	return items
}

// allowedTools restricts a request to the tools still on offer. It returns
// false when none was taken away.
func allowedTools(history *chat.PromptHistory) (responses.ResponseNewParamsToolChoiceUnion, bool) {
	if history == nil || len(history.Unavailable) == 0 {
		return responses.ResponseNewParamsToolChoiceUnion{}, false
	}
	var allowed []map[string]any
	for _, tool := range slices.Concat(history.StartTools, history.LaterTools) {
		if !slices.Contains(history.Unavailable, tool.Name) {
			allowed = append(allowed, map[string]any{"type": "function", "name": tool.Name})
		}
	}
	if len(allowed) == 0 {
		return responses.ResponseNewParamsToolChoiceUnion{OfToolChoiceMode: param.NewOpt(responses.ToolChoiceOptionsNone)}, true
	}
	return responses.ResponseNewParamsToolChoiceUnion{OfAllowedTools: &responses.ToolChoiceAllowedParam{
		Mode: responses.ToolChoiceAllowedModeAuto, Tools: allowed,
	}}, true
}

func responseFunctionTool(tool tools.Tool) (*responses.FunctionToolParam, error) {
	parameters, strict, err := ConvertParametersToSchema(tool.Parameters)
	if err != nil {
		return nil, err
	}
	tools.OrderedSchemaProperties(parameters)
	return &responses.FunctionToolParam{
		Name:        tool.Name,
		Description: param.NewOpt(tool.Description),
		Parameters:  parameters,
		Strict:      param.NewOpt(strict),
	}, nil
}
