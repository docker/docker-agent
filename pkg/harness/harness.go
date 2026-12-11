// Package harness defines the contract between the runtime and external
// coding harnesses (Claude Code, Codex, ...) that agents configured with
// `harness:` delegate to. It carries no driver: pkg/codingharness implements
// it, and the runtime only links a driver once one is registered with
// runtime.RegisterHarness.
package harness

import (
	"context"
	"sync/atomic"

	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/effort"
	"github.com/docker/docker-agent/pkg/tools"
)

// EventType identifies an Event.
type EventType string

const (
	EventText          EventType = "text"
	EventResult        EventType = "result"
	EventToolCallStart EventType = "tool_call_start"
	EventToolCallDelta EventType = "tool_call_delta"
	EventToolCall      EventType = "tool_call"
	EventToolResult    EventType = "tool_result"
	EventReasoning     EventType = "reasoning"
	EventSessionID     EventType = "session_id"
)

// Event is one streamed event from an external coding harness.
type Event struct {
	Type       EventType
	Text       string
	Result     string
	SessionID  string
	Usage      *Usage
	ToolID     string
	ToolName   string
	ToolArgs   string
	ToolOutput string
	ToolError  bool
	Reasoning  string
}

// Usage is the token and cost report a harness emits with its result.
type Usage struct {
	InputTokens              int
	OutputTokens             int
	CacheReadInputTokens     int
	CacheCreationInputTokens int
	TotalCostUSD             float64
}

// Provider drives one external coding harness for an agent.
type Provider interface {
	Name() string
	Run(ctx context.Context, prompt string, handle func(Event)) error
	Resume(ctx context.Context, sessionID, prompt string, handle func(Event)) error
}

// Completer is an optional Provider capability: answering a one-shot prompt
// without tools or a persisted harness session, as session titles need.
type Completer interface {
	Provider
	Complete(ctx context.Context, systemPrompt, prompt string) (string, error)
}

// Eliciter is an optional Provider capability: putting the questions a
// harness asks mid-turn (Claude Code's AskUserQuestion and plan approval) to
// the user through elicit. Without it, a harness asks in plain text and ends
// its turn.
type Eliciter interface {
	Provider
	WithElicitation(elicit tools.ElicitationHandler) Provider
}

// EffortCapabilities describes the selectable reasoning-effort levels for a
// harness configuration.
type EffortCapabilities struct {
	// Levels lists the supported effort levels in canonical ascending order.
	// Empty means interactive effort switching is unavailable.
	Levels []effort.Level
	// Current is the active effort level, or "" while the CLI picks its default.
	Current effort.Level
	// Model, when non-empty, is the normalized model ID that should be passed
	// alongside an explicit --effort (for example, stripping a confirmed tier
	// suffix such as "-high" so the CLI does not reject a conflict).
	Model string
}

// EffortResolver is an optional Provider capability for harnesses whose
// selectable reasoning-effort levels depend on the configured model or
// account (for example, Antigravity's per-model effort tiers).
type EffortResolver interface {
	Provider
	SupportedEffortLevels(ctx context.Context) (EffortCapabilities, error)
}

type nonBlockingDiscoveryKey struct{}

type nonBlockingDiscoveryState struct {
	pending atomic.Bool
}

// WithNonBlockingDiscovery marks ctx so optional harness capability lookups
// return cached data immediately and warm the cache asynchronously on a miss
// instead of blocking a UI update loop.
func WithNonBlockingDiscovery(ctx context.Context) context.Context {
	return context.WithValue(ctx, nonBlockingDiscoveryKey{}, &nonBlockingDiscoveryState{})
}

// NonBlockingDiscovery reports whether ctx requested non-blocking discovery.
func NonBlockingDiscovery(ctx context.Context) bool {
	_, ok := ctx.Value(nonBlockingDiscoveryKey{}).(*nonBlockingDiscoveryState)
	return ok
}

// MarkDiscoveryPending records on a non-blocking discovery context that a
// capability lookup missed its cache and started asynchronous discovery.
func MarkDiscoveryPending(ctx context.Context) {
	if state, ok := ctx.Value(nonBlockingDiscoveryKey{}).(*nonBlockingDiscoveryState); ok && state != nil {
		state.pending.Store(true)
	}
}

// DiscoveryPending reports whether a non-blocking lookup on ctx missed its
// cache and requires asynchronous completion.
func DiscoveryPending(ctx context.Context) bool {
	state, ok := ctx.Value(nonBlockingDiscoveryKey{}).(*nonBlockingDiscoveryState)
	return ok && state != nil && state.pending.Load()
}

// Factory builds the Provider for a harness configuration.
type Factory func(cfg *latest.HarnessConfig) (Provider, error)
