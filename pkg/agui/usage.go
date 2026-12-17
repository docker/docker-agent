package agui

import (
	"strings"

	"github.com/ag-ui-protocol/ag-ui/sdks/community/go/pkg/core/events"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/modelsdev"
	"github.com/docker/docker-agent/pkg/runtime"
)

// usageKey names a model: AG-UI reports usage per provider and model.
type usageKey struct {
	provider string
	model    string
}

// usageTotals sums the token counts of the responses of one model. Input
// excludes cache reads and writes, as chat.Usage counts them. A count one
// response left unreported makes its sum unknown.
type usageTotals struct {
	input, output, cached, cacheWrite, reasoning int64
	inputUnknown, outputUnknown                  bool
}

// runUsage sums the model calls a run reported, sub-sessions included: the
// responses of its agents, the compactions of their sessions and the calls of
// their hook evaluators.
type runUsage struct {
	order  []usageKey
	totals map[usageKey]*usageTotals
}

// add counts the response a TokenUsageEvent reports. A snapshot refreshes
// totals without reporting a response, as the event after a compaction does.
func (u *runUsage) add(e *runtime.TokenUsageEvent) {
	if e.Usage == nil || e.Usage.SnapshotOnly || e.Usage.LastMessage == nil {
		return
	}
	m := e.Usage.LastMessage
	if len(m.Attempts) == 0 {
		u.count(m.Model, m.Usage)
		return
	}
	// A server fallback spread the response across models: the message's own
	// usage repeats the last one. A hop the provider did not bill charged no
	// token.
	for _, attempt := range m.Attempts {
		if attempt.Billed {
			u.count(attempt.Model, *attempt.Usage())
		}
	}
}

// addCompaction counts the model call that wrote a compaction summary: its
// usage comes with the summary, not with a response.
func (u *runUsage) addCompaction(e *runtime.SessionSummaryEvent) {
	if e.Usage != nil {
		u.count(e.Model, *e.Usage)
	}
}

// addEvaluation counts the model call of a hook evaluator, when it reported
// its usage.
func (u *runUsage) addEvaluation(e *runtime.EvaluationUsageEvent) {
	if e.Evaluation != nil && e.Evaluation.Usage != nil {
		u.count(e.Evaluation.Model, *e.Evaluation.Usage)
	}
}

func (u *runUsage) count(model string, m chat.Usage) {
	key := usageKey{model: model}
	if id, err := modelsdev.ParseID(model); err == nil {
		key = usageKey{provider: strings.ToLower(id.Provider), model: id.Model}
	}
	if u.totals == nil {
		u.totals = make(map[usageKey]*usageTotals)
	}
	t := u.totals[key]
	if t == nil {
		t = &usageTotals{}
		u.totals[key] = t
		u.order = append(u.order, key)
	}
	t.input += m.InputTokens
	t.output += m.OutputTokens
	t.cached += m.CachedInputTokens
	t.cacheWrite += m.CacheWriteTokens
	t.reasoning += m.ReasoningTokens
	t.inputUnknown = t.inputUnknown || m.InputUnreported
	t.outputUnknown = t.outputUnknown || m.OutputUnreported
}

// entries returns the usage of the run as AG-UI reports it: input counts
// every prompt token charged, and output includes reasoning, as every
// provider adapter reports it. AG-UI forbids a zero without data: a count a
// provider left unreported is not sent, nor the total it is part of, and
// parts, whose absence chat.Usage cannot tell from a zero, only when positive.
func (u *runUsage) entries() []events.TokenUsage {
	out := make([]events.TokenUsage, 0, len(u.order))
	for _, key := range u.order {
		t := u.totals[key]
		// The SDK refuses a negative count, and with it the terminal event.
		input, output := max(t.input+t.cached+t.cacheWrite, 0), max(t.output, 0)
		entry := events.TokenUsage{Provider: key.provider, Model: key.model}
		if !t.inputUnknown {
			entry.InputTokens = new(input)
		}
		if !t.outputUnknown {
			entry.OutputTokens = new(output)
		}
		if !t.inputUnknown && !t.outputUnknown {
			entry.TotalTokens = new(input + output)
		}
		if t.cached > 0 {
			entry.CachedInputTokens = new(t.cached)
		}
		if t.cacheWrite > 0 {
			entry.CacheWriteInputTokens = new(t.cacheWrite)
		}
		if t.reasoning > 0 {
			entry.ReasoningTokens = new(t.reasoning)
		}
		if entry == (events.TokenUsage{Provider: key.provider, Model: key.model}) {
			continue
		}
		out = append(out, entry)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
