package runtime

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"time"

	"github.com/docker/docker-agent/pkg/runtime/toolexec"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tools"
)

// errExtraToolsetStarting reports a start that is still in flight: it keeps
// running and a later turn picks the toolset up.
var errExtraToolsetStarting = errors.New("toolset is still starting")

// errExtraToolsetStartBudget is errExtraToolsetStarting for the caller whose
// wait ran out, as opposed to one that did not wait at all.
var errExtraToolsetStartBudget = fmt.Errorf("%w after %s", errExtraToolsetStarting, tools.DefaultStartTimeout)

var errRuntimeClosed = errors.New("runtime is closed")

// extraToolsetRuns owns raw runnable extras; prewrapped extras remain borrowed
// from their team or embedder. Only lifecycle is cached, never filtered tools.
type extraToolsetRuns struct {
	mu      sync.Mutex
	entries []extraToolsetRun
	starts  map[*tools.StartableToolSet]*extraStart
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

// extraStart is a start in flight, shared by the sessions that use the toolset.
type extraStart struct {
	begin   time.Time
	cancel  context.CancelCauseFunc
	done    chan struct{}
	started bool
	err     error
}

func (e *extraToolsetRuns) start(ctx context.Context, sess *session.Session, slot int, ts tools.ToolSet) error {
	if startable, ok := tools.As[tools.Startable](ts); ok {
		if managed, ok := startable.(*tools.StartableToolSet); ok {
			return e.startBounded(ctx, managed)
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
		return errRuntimeClosed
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
// wait: the user may need more time to sign in than the budget, the tool batch
// that runs the fork, or the whole run. Canceling the run or closing the runtime
// ends the start.
// Sessions sharing the toolset join the start in flight; once it is older than
// the budget nobody waits for it again.
func (e *extraToolsetRuns) startBounded(ctx context.Context, ts *tools.StartableToolSet) error {
	giveUp := time.Now().Add(tools.DefaultStartTimeout)
	for {
		start, own, err := e.joinStart(ctx, ts)
		if err != nil {
			return err
		}
		wait := min(time.Until(giveUp), time.Until(start.begin.Add(tools.DefaultStartTimeout)))
		if wait <= 0 {
			return errExtraToolsetStarting
		}
		budget := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			budget.Stop()
			return ctx.Err()
		case <-budget.C:
			return errExtraToolsetStartBudget
		case <-start.done:
			budget.Stop()
		}
		if !own {
			// Settled: take the latched result, or retry under this run's context.
			continue
		}
		if start.err == nil && !start.started {
			return errExtraToolsetStarting
		}
		return start.err
	}
}

func (e *extraToolsetRuns) joinStart(ctx context.Context, ts *tools.StartableToolSet) (_ *extraStart, own bool, err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return nil, false, errRuntimeClosed
	}
	if start := e.starts[ts]; start != nil {
		return start, false, nil
	}
	startCtx, cancel, release := outliveRun(ctx)
	start := &extraStart{begin: time.Now(), cancel: cancel, done: make(chan struct{})}
	if e.starts == nil {
		e.starts = make(map[*tools.StartableToolSet]*extraStart)
	}
	e.starts[ts] = start
	go func() {
		defer release()
		start.started, start.err = ts.TryStart(startCtx)
		if start.err == nil && !start.started {
			// A sibling listing tools holds the lifecycle lock for an instant.
			ts.IsStarted()
			start.started, start.err = ts.TryStart(startCtx)
		}
		e.mu.Lock()
		delete(e.starts, ts)
		e.mu.Unlock()
		close(start.done)
	}()
	return start, true, nil
}

// outliveRun returns a context that is canceled like ctx, except that the
// normal end of a tool batch hands it over to the context the batch ran under,
// and the normal end of the run leaves it to cancel.
// release stops following without canceling: what was started may keep using it.
func outliveRun(ctx context.Context) (_ context.Context, cancel context.CancelCauseFunc, release func()) {
	out, cancel := context.WithCancelCause(context.WithoutCancel(ctx))
	released := make(chan struct{})
	ended := runEnded(ctx)
	go func() {
		for parent := ctx; ; {
			select {
			case <-released:
				return
			case <-ended:
				return
			case <-parent.Done():
			}
			if next := toolexec.AfterBatch(parent); next != nil {
				parent = next
				continue
			}
			select {
			case <-ended:
				// Canceled as part of the ended run's cleanup.
			default:
				cancel(context.Cause(parent))
			}
			return
		}
	}()
	return out, cancel, func() { close(released) }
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
	// Not waited for: a start may ignore cancellation (RAG indexing).
	for _, start := range e.starts {
		start.cancel(nil)
	}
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
