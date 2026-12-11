package runtime

import (
	"context"
	"log/slog"
	"slices"
	"time"

	"github.com/docker/docker-agent/pkg/team"
)

// deriveBackground builds the runtime a background agent's session runs on.
// It is configured as r was, then as a task of r's: on its own queues and
// hook registry, sharing r's stores and run budget, with r as its parent.
// opts then say how the task differs, such as its working directory.
func (r *LocalRuntime) deriveBackground(ctx context.Context, agents *team.Team, agentName string, opts ...Opt) (*LocalRuntime, error) {
	r.ensureBudget()
	derived := append(slices.Clone(r.opts),
		WithCurrentAgent(agentName),
		WithSteerQueue(NewInMemoryMessageQueue(defaultSteerQueueCapacity)),
		WithFollowUpQueue(NewInMemoryMessageQueue(defaultFollowUpQueueCapacity)),
		// Runtime builtins capture their runtime: each registers its own.
		WithHooksRegistry(r.hooksRegistry.Clone()),
		WithSessionStore(r.sessionStore),
		WithModelStore(r.modelsStore),
		withSharedBudget(r.currentBudget()),
		withParent(r),
	)
	child, err := NewLocalRuntime(ctx, agents, append(derived, opts...)...)
	if err != nil {
		return nil, err
	}
	child.OnBackgroundEventWithContext(r.emitBackgroundEvent)
	return child, nil
}

// withParent makes r a background runtime of parent.
func withParent(parent *LocalRuntime) Opt {
	return func(r *LocalRuntime) { r.parent = parent }
}

// withParentBackgroundTasks has r start background tasks as its parent:
// they run beside r's, on runtimes of the parent's, and outlive r.
func withParentBackgroundTasks() Opt {
	return func(r *LocalRuntime) { r.bgAgents = r.parent.bgAgents }
}

// ownsBackgroundTasks reports whether the runtime's background tasks end
// with it.
func (r *LocalRuntime) ownsBackgroundTasks() bool {
	return r.parent == nil || r.bgAgents != r.parent.bgAgents
}

// closeBackgroundRuntime releases a background task's runtime, and the team
// it ran when the task had one of its own.
func closeBackgroundRuntime(ctx context.Context, rt *LocalRuntime, ownsTeam bool) {
	if err := rt.Close(); err != nil {
		slog.WarnContext(ctx, "Failed to close background runtime", "error", err)
	}
	if !ownsTeam {
		return
	}
	stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	if err := rt.team.Dispose(stopCtx); err != nil {
		slog.WarnContext(ctx, "Failed to stop background toolsets", "error", err)
	}
}
