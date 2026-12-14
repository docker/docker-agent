package agui

import (
	"strings"

	"github.com/ag-ui-protocol/ag-ui/sdks/community/go/pkg/core/events"

	"github.com/docker/docker-agent/pkg/modelsdev"
	"github.com/docker/docker-agent/pkg/runtime"
)

// usageKey names a model: AG-UI reports usage per provider and model.
type usageKey struct {
	provider string
	model    string
}

// usageTotals sums the token counts of the responses of one model. Input
// excludes cache reads and writes, as chat.Usage counts them.
type usageTotals struct {
	input, output, cached, cacheWrite, reasoning int64
}

// runUsage sums the model responses a run reported, sub-sessions included.
type runUsage struct {
	order  []usageKey
	totals map[usageKey]*usageTotals
}

// add counts the response a TokenUsageEvent reports. A snapshot refreshes
// totals without reporting a response.
func (u *runUsage) add(e *runtime.TokenUsageEvent) {
	if e.Usage == nil || e.Usage.SnapshotOnly || e.Usage.LastMessage == nil {
		return
	}
	m := e.Usage.LastMessage
	key := usageKey{model: m.Model}
	if id, err := modelsdev.ParseID(m.Model); err == nil {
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
}

// entries returns the usage of the run as AG-UI reports it: input counts
// every prompt token charged, and output includes reasoning, as every
// provider adapter reports it. chat.Usage cannot tell an unreported part
// from a zero, and AG-UI forbids a zero without data: parts are sent only
// when positive.
func (u *runUsage) entries() []events.TokenUsage {
	out := make([]events.TokenUsage, 0, len(u.order))
	for _, key := range u.order {
		t := u.totals[key]
		// The SDK refuses a negative count, and with it the terminal event.
		input, output := max(t.input+t.cached+t.cacheWrite, 0), max(t.output, 0)
		entry := events.TokenUsage{
			Provider:     key.provider,
			Model:        key.model,
			InputTokens:  new(input),
			OutputTokens: new(output),
			TotalTokens:  new(input + output),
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
		out = append(out, entry)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
