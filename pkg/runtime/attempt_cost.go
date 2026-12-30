package runtime

import (
	"context"
	"slices"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/model/provider"
	"github.com/docker/docker-agent/pkg/model/provider/base"
	"github.com/docker/docker-agent/pkg/runtime/pricing"
)

// attemptsCost prices a response a server fallback spread across models: each
// billed attempt at its own model's rates, never the top-level usage, which
// only repeats the last attempt. The dispatched attempt keeps its config,
// display alias and cost override; other models are priced from the
// catalogue. Nil when any billed attempt cannot be priced.
func attemptsCost(ctx context.Context, attempts []chat.UsageAttempt, dispatched base.Config, store ModelStore) *float64 {
	var total float64
	for _, attempt := range attempts {
		if !attempt.Billed {
			continue
		}
		cfg := attemptConfig(attempt, dispatched)
		id := cfg.ID()
		m, err := store.GetModel(ctx, id)
		if err != nil {
			m = nil
		}
		usage := attempt.Usage()
		cost := pricing.ComputeMessageCost(usage, pricing.ApplyModelCost(m, id, usage, cfg))
		if cost == nil {
			return nil
		}
		total += *cost
	}
	return &total
}

// failedAttemptCost prices what a failed attempt used, at the rates of the
// model that served it. Nil when it reported no usage or has no price.
func (r *LocalRuntime) failedAttemptCost(ctx context.Context, failed streamResult, model provider.Provider) *float64 {
	// The attempt may have failed because ctx was canceled.
	ctx = context.WithoutCancel(ctx)
	if len(failed.UsageAttempts) > 0 {
		return attemptsCost(ctx, failed.UsageAttempts, dispatchedConfig(failed, model.BaseConfig()), r.models.store)
	}
	if failed.Usage == nil {
		return nil
	}
	id, cfg := model.ID(), model.BaseConfig()
	if failed.Serving != nil {
		id, cfg = failed.Serving.ID, failed.Serving.Config
	}
	m, err := r.models.store.GetModel(ctx, id)
	if err != nil {
		m = nil
	}
	return pricing.ComputeMessageCost(failed.Usage, pricing.ApplyModelCost(m, id, failed.Usage, cfg))
}

// attemptConfig is the config of the model an attempt ran on: the requested
// model's for the dispatched attempt, whose reported ID may be a resolved
// form of the configured one.
func attemptConfig(attempt chat.UsageAttempt, dispatched base.Config) base.Config {
	cfg := dispatched
	if !attempt.Dispatched {
		cfg.ModelConfig.Model = attempt.Model
		cfg.ModelConfig.DisplayModel = ""
		cfg.ModelConfig.Cost = nil
	}
	return cfg
}

// reportedAttempts returns attempts with each model named by its
// provider-qualified ID, as [MessageUsage.Attempts] reports them.
func reportedAttempts(attempts []chat.UsageAttempt, dispatched base.Config) []chat.UsageAttempt {
	if len(attempts) == 0 {
		return nil
	}
	out := slices.Clone(attempts)
	for i := range out {
		cfg := attemptConfig(out[i], dispatched)
		out[i].Model = cfg.ID().String()
	}
	return out
}
