package runtime

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"time"

	"github.com/docker/docker-agent/pkg/runtime/toolexec"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tools"
)

// errExtraToolsetStarting reports a start that outlived its wait budget or is
// already in flight: it keeps running and a later turn picks the toolset up.
var errExtraToolsetStarting = errors.New("toolset is still starting")

// extraToolsetRuns owns raw runnable extras; prewrapped extras remain borrowed
// from their team or embedder. Only lifecycle is cached, never filtered tools.
type extraToolsetRuns struct {
	mu      sync.Mutex
	entries []extraToolsetRun
	closed  bool
	done    chan struct{}
	err     error
}

type extraToolsetRun struct {
	provider tools.Runnable
	sess     *session.Session
	slot     int
	managed  *tools.StartableToolSet
}

func (e *extraToolsetRuns) start(ctx context.Context, sess *session.Session, slot int, ts tools.ToolSet) error {
	if startable, ok := tools.As[tools.Startable](ts); ok {
		if managed, ok := startable.(*tools.StartableToolSet); ok {
			return startBounded(ctx, managed)
		}
		return startable.Start(ctx)
	}
	provider, ok := tools.As[tools.Runnable](ts)
	if !ok {
		return nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return errors.New("runtime is closed")
	}
	keyComparable := reflect.ValueOf(provider).Comparable()
	for _, entry := range e.entries {
		if keyComparable && reflect.ValueOf(entry.provider).Comparable() {
			if entry.provider == provider {
				return entry.managed.Start(ctx)
			}
		} else if !keyComparable && entry.sess == sess && entry.slot == slot {
			return entry.managed.Start(ctx)
		}
	}
	managed := tools.NewStartable(ts)
	e.entries = append(e.entries, extraToolsetRun{provider: provider, sess: sess, slot: slot, managed: managed})
	// Runnable has no startup handshake, so Start never waits for Run here.
	return managed.Start(ctx)
}

// startBounded waits as long as an agent toolset would, but bounds only the
// wait: an OAuth sign-in lasts until the start's context ends, and the user may
// need more than the budget, or than the tool batch that runs the fork.
func startBounded(ctx context.Context, ts *tools.StartableToolSet) error {
	type result struct {
		started bool
		err     error
	}
	done := make(chan result, 1) // buffered so a late send never blocks
	startCtx, release := outliveBatch(ctx)
	go func() {
		defer release()
		started, err := ts.TryStart(startCtx)
		done <- result{started, err}
	}()

	budget := time.NewTimer(tools.DefaultStartTimeout)
	defer budget.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-budget.C:
		return errExtraToolsetStarting
	case res := <-done:
		if res.err == nil && !res.started {
			return errExtraToolsetStarting
		}
		return res.err
	}
}

// outliveBatch returns a context that is canceled like ctx, except that the
// normal end of a tool batch hands it over to the context the batch ran under.
// release stops following without canceling: what was started may keep using it.
func outliveBatch(ctx context.Context) (_ context.Context, release func()) {
	out, cancel := context.WithCancelCause(context.WithoutCancel(ctx))
	released := make(chan struct{})
	go func() {
		for parent := ctx; ; {
			select {
			case <-released:
				return
			case <-parent.Done():
			}
			next := toolexec.AfterBatch(parent)
			if next == nil {
				cancel(context.Cause(parent))
				return
			}
			parent = next
		}
	}()
	return out, func() { close(released) }
}

func (e *extraToolsetRuns) close(ctx context.Context) error {
	e.mu.Lock()
	if e.closed {
		done := e.done
		e.mu.Unlock()
		<-done
		return e.err
	}
	e.closed = true
	e.done = make(chan struct{})
	entries := e.entries
	e.entries = nil
	e.mu.Unlock()

	var errs []error
	for _, entry := range entries {
		if err := entry.managed.Stop(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	e.err = errors.Join(errs...)
	close(e.done)
	return e.err
}
