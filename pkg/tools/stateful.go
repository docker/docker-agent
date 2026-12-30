package tools

import (
	"context"
	"time"
)

type (
	stateScopeKey       struct{}
	stateCallIDKey      struct{}
	discoveryTimeoutKey struct{}
)

// WithStateScope binds a session identifier to ctx so Stateful toolsets
// shared across sessions keep per-session state isolated.
func WithStateScope(ctx context.Context, scope string) context.Context {
	if scope == "" {
		return ctx
	}
	return context.WithValue(ctx, stateScopeKey{}, scope)
}

// StateScope returns the session scope identifier bound to ctx, or "".
func StateScope(ctx context.Context) string {
	scope, _ := ctx.Value(stateScopeKey{}).(string)
	return scope
}

// WithStateCallID binds the active tool call identifier to ctx so Stateful
// toolsets running under a durable journal can tie state mutations to the
// call's recorded result.
func WithStateCallID(ctx context.Context, callID string) context.Context {
	if callID == "" {
		return WithoutStateCallID(ctx)
	}
	return context.WithValue(ctx, stateCallIDKey{}, callID)
}

// WithoutStateCallID clears any inherited per-call journal correlation ID so
// nested streams or unjournaled tool calls commit activations immediately.
func WithoutStateCallID(ctx context.Context) context.Context {
	if StateCallID(ctx) == "" {
		return ctx
	}
	return context.WithValue(ctx, stateCallIDKey{}, "")
}

// StateCallID returns the tool call identifier bound to ctx, or "".
func StateCallID(ctx context.Context) string {
	callID, _ := ctx.Value(stateCallIDKey{}).(string)
	return callID
}

// WithDiscoveryTimeout bounds lazy source discovery inside a single list call
// so an unresponsive deferred source cannot block startup or resumed turns.
func WithDiscoveryTimeout(ctx context.Context, d time.Duration) context.Context {
	if d <= 0 {
		return ctx
	}
	return context.WithValue(ctx, discoveryTimeoutKey{}, d)
}

// DiscoveryTimeout returns the discovery bound attached to ctx, or 0.
func DiscoveryTimeout(ctx context.Context) time.Duration {
	d, _ := ctx.Value(discoveryTimeoutKey{}).(time.Duration)
	return d
}

// Stateful is implemented by toolsets whose in-memory state depends on the
// active session (for example, deferred tools activated with add_tool).
//
// Implementations provide a stable key plus snapshot and restore methods so the
// runtime can persist per-agent state on the session and re-apply it when
// resuming a session or continuing a durable run.
type Stateful interface {
	StateKey() string
	SnapshotState(ctx context.Context) (string, error)
	RestoreState(ctx context.Context, data string) error
}

type directActivationKey struct{}

// WithDirectActivation marks ctx as acting outside a run's tool calls, as a
// slash command does. Stateful toolsets record what they activate under it as
// state a run checkpoint does not own; see [StateRebaser].
func WithDirectActivation(ctx context.Context) context.Context {
	return context.WithValue(ctx, directActivationKey{}, true)
}

// IsDirectActivation reports whether ctx was marked by [WithDirectActivation].
func IsDirectActivation(ctx context.Context) bool {
	direct, _ := ctx.Value(directActivationKey{}).(bool)
	return direct
}

// StateRebaser is a Stateful toolset whose state has parts a run checkpoint
// does not own, such as what a slash command activated. RebaseState restores
// data as RestoreState does but keeps those parts of the scope's current
// state. The runtime rebases in throwaway scopes, so a StateRebaser should
// also be a [StateReleaser].
type StateRebaser interface {
	Stateful
	RebaseState(ctx context.Context, data string) error
}

// StateReleaser is an optional interface for Stateful toolsets that hold
// per-session in-memory state keyed by [StateScope]. Runtimes invoke
// ReleaseState once a session scope finishes running so short-lived sessions do
// not accumulate entries on shared toolsets.
type StateReleaser interface {
	ReleaseState(ctx context.Context)
}

// CallStateCommitter is an optional interface for Stateful toolsets whose
// in-memory mutations during a tool call must remain uncommitted in
// SnapshotState until the enclosing durable call's result is recorded.
type CallStateCommitter interface {
	CommitCallState(ctx context.Context, callID string)
	DiscardCallState(ctx context.Context, callID string)
}
