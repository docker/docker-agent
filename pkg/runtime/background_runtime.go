package runtime

import (
	"context"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/docker/docker-agent/pkg/team"
)

// deriveBackground builds the runtime a background agent's session runs on.
// It is configured as d.rt was, then as a task of d.rt's: on its own queues and
// hook registry, sharing d.rt's stores and run budget, with d.rt as its parent.
// opts then say how the task differs, such as its working directory.
func (d *delegationRunner) deriveBackground(ctx context.Context, agents *team.Team, agentName string, opts ...Opt) (*LocalRuntime, error) {
	r := d.rt
	derived := append(slices.Clone(d.opts),
		WithCurrentAgent(agentName),
		WithSteerQueue(NewInMemoryMessageQueue(defaultSteerQueueCapacity)),
		WithFollowUpQueue(NewInMemoryMessageQueue(defaultFollowUpQueueCapacity)),
		// Runtime builtins capture their runtime: each registers its own.
		WithHooksRegistry(r.hooks.registry.Clone()),
		WithSessionStore(r.sessionStore),
		WithModelStore(r.models.store),
		withSharedBudget(r.ensureBudgetFor(ctx)),
		// Setup may have outlasted the conversation that dispatched the task.
		withParent(r, r.recallGenerationFrom(ctx)),
	)
	child, err := NewLocalRuntime(ctx, agents, append(derived, opts...)...)
	if err != nil {
		return nil, err
	}
	if durableModelRecoveryEnabled {
		child.bgBudget = r.liveRunBudgetFor(ctx)
	}
	child.OnBackgroundEventWithContext(d.emitEvent)
	return child, nil
}

// withParent makes r a background runtime of parent, dispatched from the
// conversation recallGen identifies. Rate limits are the provider's, so the
// task keeps to its parent's fallback cooldowns.
func withParent(parent *LocalRuntime, recallGen uint64) Opt {
	return func(r *LocalRuntime) {
		r.delegation.parent = parent
		r.delegation.parentRecallGen = recallGen
		r.fallback.cooldowns = parent.fallback.cooldowns
	}
}

// root is the runtime that started r's background task, or r itself. A
// task pauses with it and asks the user through it.
func (r *LocalRuntime) root() *LocalRuntime {
	if r.delegation.parent != nil {
		return r.delegation.parent.root()
	}
	return r
}

// withParentBackgroundTasks has r start background tasks as its parent:
// they run beside r's, on runtimes of the parent's, and outlive r.
func withParentBackgroundTasks() Opt {
	return func(r *LocalRuntime) { r.delegation.bgAgents = r.delegation.parent.delegation.bgAgents }
}

// ownsBackgroundTasks reports whether the runtime's background tasks end
// with it.
func (d *delegationRunner) ownsBackgroundTasks() bool {
	return d.parent == nil || d.bgAgents != d.parent.delegation.bgAgents
}

// recallHandOverRetryDelay spaces attempts to hand a finished task's
// accepted recalls to a parent that refuses them for now, e.g. with a full
// steer queue.
const recallHandOverRetryDelay = time.Second

// handOverRecalls sends the recalls a finished task left undelivered, and
// every later one, to its parent: a schedule can outlive the task that made
// it. The scheduler has already let go of the undelivered ones, so they are
// retried until the parent takes them.
func (d *delegationRunner) handOverRecalls(ctx context.Context) {
	r := d.rt
	parent := d.parent
	parentGen := d.parentRecallGen
	r.control.redirectRecalls(ctx, func(ctx context.Context, msg QueuedMessage) bool {
		return parent.recallForGeneration(ctx, msg, parentGen) == nil
	}, func(drained []QueuedMessage) {
		pending := parent.delegation.takeRecalls(ctx, drained, parentGen)
		if len(pending) == 0 {
			return
		}
		slog.WarnContext(ctx, "Parent refused a finished background task's recalls; retrying", "count", len(pending))
		retrying := parent.delegation.recallRetries.run(func(stop <-chan struct{}) {
			ticker := time.NewTicker(recallHandOverRetryDelay)
			defer ticker.Stop()
			for len(pending) > 0 {
				select {
				case <-stop:
					slog.WarnContext(ctx, "Dropping a finished background task's recalls: its parent closed", "count", len(pending))
					return
				case <-ticker.C:
					pending = parent.delegation.takeRecalls(ctx, pending, parentGen)
				}
			}
		})
		if !retrying {
			slog.WarnContext(ctx, "Dropping a finished background task's recalls: its parent closed", "count", len(pending))
		}
	})
}

// recallRetries are the retries of recalls a runtime's finished tasks
// handed over to it. They outlive the tasks but end with the runtime.
type recallRetries struct {
	mu      sync.Mutex
	wg      sync.WaitGroup
	stop    chan struct{}
	stopped bool
}

// run starts f, unless the runtime has closed. f returns once stop closes.
func (g *recallRetries) run(f func(stop <-chan struct{})) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.stopped {
		return false
	}
	if g.stop == nil {
		g.stop = make(chan struct{})
	}
	g.wg.Go(func() { f(g.stop) })
	return true
}

// close stops every retry and waits for them to return.
func (g *recallRetries) close() {
	g.mu.Lock()
	if !g.stopped {
		g.stopped = true
		if g.stop != nil {
			close(g.stop)
		}
	}
	g.mu.Unlock()
	g.wg.Wait()
}

// takeRecalls recalls msgs in order and returns those from the first refused
// one on.
func (d *delegationRunner) takeRecalls(ctx context.Context, msgs []QueuedMessage, gen uint64) []QueuedMessage {
	for len(msgs) > 0 && d.rt.recallForGeneration(ctx, msgs[0], gen) == nil {
		msgs = msgs[1:]
	}
	return msgs
}

// closeBackgroundRuntime releases a background task's runtime, and the team
// it ran when the task had one of its own.
func closeBackgroundRuntime(ctx context.Context, rt *LocalRuntime, ownsTeam bool) {
	rt.delegation.handOverRecalls(context.WithoutCancel(ctx))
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
