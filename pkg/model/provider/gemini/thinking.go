package gemini

import (
	"context"
	"log/slog"
	"strings"

	"google.golang.org/genai/interactions/models/interactions"

	"github.com/docker/docker-agent/pkg/effort"
	"github.com/docker/docker-agent/pkg/modelinfo"
)

// minNoThinkingOutputTokens keeps a small explicit max_output_tokens from
// being consumed by the reasoning Gemini always does, even at the lowest level.
const minNoThinkingOutputTokens = 512

func (c *Client) supportsThinking(ctx context.Context) bool {
	return modelinfo.ResolveGeminiThinkingSupport(ctx, c.ModelOptions.ModelsDevStore(), c.ID(), c.ModelConfig.Model)
}

// applyThinking maps the thinking configuration onto Gemini thinking levels.
// See https://ai.google.dev/gemini-api/docs/thinking
func (c *Client) applyThinking(ctx context.Context, config *interactions.GenerationConfig) {
	if c.ModelOptions.NoThinking() || c.ModelConfig.ThinkingBudget.IsDisabled() {
		if c.supportsThinking(ctx) {
			c.applyLowestThinking(config)
		}
		return
	}

	budget := c.ModelConfig.ThinkingBudget
	if budget == nil {
		return
	}
	config.ThinkingSummaries = new(interactions.ThinkingSummariesAuto)

	if budget.IsAdaptive() {
		// Plain "adaptive" leaves the level unset so the model uses its default.
		if sub, ok := strings.CutPrefix(strings.ToLower(strings.TrimSpace(budget.Effort)), "adaptive/"); ok {
			config.ThinkingLevel = c.thinkingLevel(ctx, sub)
		}
		return
	}

	if level := c.thinkingLevel(ctx, budget.Effort); level != nil {
		config.ThinkingLevel = level
		return
	}

	// -1 is the "dynamic" budget, which is the model default.
	if budget.Tokens > 0 {
		c.tokenBudgetWarnOnce.Do(func() {
			slog.WarnContext(ctx, "Gemini models only accept effort levels for thinking_budget; ignoring token budget so the model default applies",
				"model", c.ModelConfig.Model,
				"tokens", budget.Tokens,
			)
		})
	}
}

// applyLowestThinking is used where thinking should be off: Gemini models
// that think cannot disable it, so they get the lowest level instead.
func (c *Client) applyLowestThinking(config *interactions.GenerationConfig) {
	config.ThinkingLevel = new(interactions.ThinkingLevelLow)
	config.ThinkingSummaries = new(interactions.ThinkingSummariesNone)
	if config.MaxOutputTokens != nil && *config.MaxOutputTokens < minNoThinkingOutputTokens {
		config.MaxOutputTokens = new(minNoThinkingOutputTokens)
	}
}

// thinkingLevel maps an effort string to the nearest level the model supports.
func (c *Client) thinkingLevel(ctx context.Context, effortStr string) *interactions.ThinkingLevel {
	l, ok := effort.Parse(effortStr)
	if !ok || l == effort.None {
		return nil
	}
	clamped := effort.Clamp(modelinfo.SupportedThinkingLevels("google", c.ModelConfig.Model), l)
	if clamped != l {
		c.clampWarnOnce.Do(func() {
			slog.WarnContext(ctx, "Gemini: clamped unsupported thinking_budget effort to nearest model-supported level",
				"model", c.ModelConfig.Model,
				"requested", l,
				"effective", clamped,
			)
		})
	}
	level, ok := effort.ForGemini(clamped)
	if !ok {
		return nil
	}
	return new(interactions.ThinkingLevel(level))
}
