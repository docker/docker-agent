package anthropic

import (
	"context"
	"log/slog"
	"slices"
	"strings"

	"github.com/anthropics/anthropic-sdk-go"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/model/provider/contracts"
	"github.com/docker/docker-agent/pkg/tools"
)

// toolsChangedText stands in for an update without text where the API needs a
// user turn in front of a system message.
const toolsChangedText = "<system-update>\nThe available tools changed.\n</system-update>"

func warnRemovedOptions(cfg *latest.ModelConfig) {
	if _, ok := cfg.ProviderOpts["cache_preserving_updates"]; ok {
		slog.Warn("provider_opts.cache_preserving_updates was removed and has no effect; set cache_stable_prompts on the model instead", "model", cfg.Model)
	}
}

// supportsPromptUpdates reports whether the model accepts and follows
// mid-conversation system messages and tool changes: Claude Opus 4.8+, Sonnet
// 5.6+, Fable 5+ and Mythos 5+. Sonnet 5.5 and Haiku 5.5 accept them but might
// ignore one that follows a tool result, so they are left out:
// https://platform.claude.com/docs/en/build-with-claude/mid-conversation-system-messages#relay-input-in-the-user-turn
func supportsPromptUpdates(model string) bool {
	m, ok := parseClaudeModel(model)
	return ok && (m.atLeast("opus", 4, 8) || m.atLeast("sonnet", 5, 6) || m.atLeast("fable", 5, 0) || m.atLeast("mythos", 5, 0))
}

// supportsPerMessageEffort reports whether the model accepts
// `output_config.effort` on a system message: Claude Opus 5+, Sonnet 5.5+,
// Fable 5.1+ and Mythos 5.1+.
func supportsPerMessageEffort(model string) bool {
	m, ok := parseClaudeModel(model)
	return ok && (m.atLeast("opus", 5, 0) || m.atLeast("sonnet", 5, 5) || m.atLeast("fable", 5, 1) || m.atLeast("mythos", 5, 1))
}

// PromptUpdateSupport implements [contracts.PromptUpdateRenderer]. Server-side
// fallback models get the same request, so they must support it too. Other
// hosts may lack the betas: there, only the model's own cache_stable_prompts
// turns native updates on.
func (c *Client) PromptUpdateSupport() (contracts.PromptUpdateSupport, bool) {
	cfg := &c.ModelConfig
	firstParty := cfg.Provider == "anthropic" && cfg.BaseURL == ""
	if !firstParty && (cfg.CacheStablePrompts == nil || !*cfg.CacheStablePrompts) {
		return contracts.PromptUpdateSupport{}, false
	}
	models := append([]string{cfg.Model}, fallbackTargets(cfg.ProviderOpts)...)
	unsupported := func(supports func(string) bool) bool {
		return slices.ContainsFunc(models, func(model string) bool { return !supports(model) })
	}
	if unsupported(supportsPromptUpdates) {
		return contracts.PromptUpdateSupport{}, false
	}
	return contracts.PromptUpdateSupport{Effort: c.requestEffort(), EffortUpdates: !unsupported(supportsPerMessageEffort)}, true
}

// promptPlan is a request whose prefix stays what the conversation started
// with, and whose messages carry the changes since.
type promptPlan struct {
	messages []chat.Message
	// tools holds every definition of the conversation: the starting ones, then
	// the later ones, deferred so they stay withheld until their tool_addition.
	tools  []tools.Tool
	effort string
}

// planPromptUpdates returns nil when messages carry no updates to render
// natively; they are then lowered for an ordinary request.
func (c *Client) planPromptUpdates(messages []chat.Message) *promptPlan {
	support, ok := c.PromptUpdateSupport()
	if !ok {
		return nil
	}
	history, ok := chat.ReadPromptHistory(messages)
	// The API rejects a tool list where every tool is deferred.
	if !ok || len(history.StartTools) == 0 && len(history.LaterTools) > 0 {
		return nil
	}

	plan := &promptPlan{messages: messages, tools: slices.Clone(history.StartTools), effort: history.StartEffort}
	for _, tool := range history.LaterTools {
		tool.Deferred = true
		plan.tools = append(plan.tools, tool)
	}
	// The recorded level is another model's when a fallback or a per-tool
	// model takes the turn.
	if history.Effort != support.Effort || !support.EffortUpdates {
		plan.effort = support.Effort
		plan.messages = chat.WithoutEffortUpdates(messages)
	}
	return plan
}

// prepareRequest returns the messages and tools to convert, and the plan to
// apply to the request, nil for an ordinary one.
func (c *Client) prepareRequest(ctx context.Context, messages []chat.Message, requestTools []tools.Tool) ([]chat.Message, []tools.Tool, *promptPlan) {
	if plan := c.planPromptUpdates(messages); plan != nil {
		return plan.messages, plan.tools, plan
	}
	messages = chat.LowerPromptUpdates(messages)
	return messages, c.toolsWithSupportedDeferral(ctx, requestTools, messages), nil
}

func (p *promptPlan) apply(params *anthropic.BetaMessageNewParams) {
	if p == nil {
		return
	}
	params.OutputConfig.Effort = anthropic.BetaOutputConfigEffort(p.effort)
	params.Betas = appendPromptUpdateBetas(params.Betas, params.Messages)
}

// promptUpdateMessages renders consecutive updates for the place right after
// previous. A system message must follow a user turn, so after anything else
// the text goes in one.
func promptUpdateMessages(updates []*chat.Message, previous anthropic.BetaMessageParamRole) []anthropic.BetaMessageParam {
	var texts, blocks []anthropic.BetaContentBlockParamUnion
	var effort string
	for _, update := range updates {
		if text := strings.TrimSpace(update.Content); text != "" {
			texts = append(texts, anthropic.NewBetaTextBlock(text))
		}
		for _, tool := range update.PromptUpdate.ToolsAdded {
			blocks = append(blocks, anthropic.NewBetaToolAdditionBlock(anthropic.BetaToolChangeToolReferenceParam{Name: tool.Name}))
		}
		for _, name := range update.PromptUpdate.ToolsRemoved {
			blocks = append(blocks, anthropic.NewBetaToolRemovalBlock(anthropic.BetaToolChangeToolReferenceParam{Name: name}))
		}
		if update.PromptUpdate.Effort != "" {
			effort = update.PromptUpdate.Effort
		}
	}

	var out []anthropic.BetaMessageParam
	if previous == anthropic.BetaMessageParamRoleUser {
		blocks = append(texts, blocks...)
	} else if len(texts)+len(blocks) > 0 {
		if len(texts) == 0 {
			texts = append(texts, anthropic.NewBetaTextBlock(toolsChangedText))
		}
		out = append(out, anthropic.NewBetaUserMessage(texts...))
	}
	if len(blocks) > 0 || effort != "" {
		out = append(out, anthropic.NewBetaSystemMessage(
			anthropic.BetaSystemMessageOutputConfigParam{Effort: anthropic.BetaSystemMessageOutputConfigEffort(effort)},
			blocks...))
	}
	return out
}

func appendPromptUpdateBetas(betas []anthropic.AnthropicBeta, messages []anthropic.BetaMessageParam) []anthropic.AnthropicBeta {
	var toolChanges, effort bool
	for _, msg := range messages {
		if msg.Role != anthropic.BetaMessageParamRoleSystem {
			continue
		}
		effort = effort || msg.OutputConfig.Effort != ""
		for _, block := range msg.Content {
			toolChanges = toolChanges || block.OfToolAddition != nil || block.OfToolRemoval != nil
		}
	}
	if toolChanges {
		betas = append(betas, anthropic.AnthropicBetaMidConversationToolChanges2026_07_01)
	}
	if effort {
		betas = append(betas, anthropic.AnthropicBetaMidConversationOutputConfig2026_07_01)
	}
	return betas
}
