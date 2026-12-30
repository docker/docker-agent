package app

import (
	"context"
	"sync"
	"sync/atomic"

	tea "charm.land/bubbletea/v2"

	"github.com/docker/docker-agent/pkg/runtime"
)

type operationKey struct{}

// deletableStreamGuard is optionally implemented by a streamGuard backed by a
// SessionManager attachment so direct runs abort when the attachment was torn
// down by a session deletion (including one inherited from a handoff).
type deletableStreamGuard interface {
	Deleted() bool
}

// streamController owns foreground operation-ID tracking, active-run
// cancellation, session-transition admission, and the stream guard serialized
// around direct RunStream calls.
type streamController struct {
	operation      atomic.Uint64
	mu             sync.Mutex
	transitionDone chan struct{} // Non-nil while a session/guard transition is in progress; closed on completion
	cancel         context.CancelFunc
	streamGuardMu  sync.RWMutex
	streamGuard    sync.Locker // Held for the duration of every direct RunStream call; nil when not attached to a SessionManager (see WithStreamGuard)
}

// beginOperation binds asynchronous lifecycle events to accepted foreground work.
func (c *streamController) beginOperation(ctx context.Context) context.Context {
	return context.WithValue(ctx, operationKey{}, c.operation.Add(1))
}

func (c *streamController) operationContext(ctx context.Context) context.Context {
	if _, ok := ctx.Value(operationKey{}).(uint64); ok {
		return ctx
	}
	return c.beginOperation(ctx)
}

// isCurrentOperation rejects events tagged with a replaced foreground run.
func (c *streamController) isCurrentOperation(msg tea.Msg) bool {
	event, ok := msg.(interface{ Operation() uint64 })
	if !ok || event.Operation() == 0 {
		return true
	}
	return c != nil && event.Operation() == c.operation.Load()
}

func (c *streamController) storeCancel(cancel context.CancelFunc) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cancel = cancel
}

func (c *streamController) takeCancel() context.CancelFunc {
	c.mu.Lock()
	defer c.mu.Unlock()
	cancel := c.cancel
	c.cancel = nil
	return cancel
}

func (c *streamController) cancelActive() {
	if cancel := c.takeCancel(); cancel != nil {
		cancel()
	}
}

// prepareRun binds ctx to an operation ID and records cancel as the active run.
func (c *streamController) prepareRun(ctx context.Context, cancel context.CancelFunc) context.Context {
	ctx = c.operationContext(ctx)
	c.storeCancel(cancel)
	return ctx
}

// withTransition serializes overlapping session/guard replacements via a
// channel-based phase without holding a lock across fn. Overlapping
// NewSession/ReplaceSession calls wait synchronously for the active transition
// to finish before running, while direct-run admission defers asynchronously on
// transitionDone so hooks can start runs without deadlocking. Hooks must not
// synchronously call NewSession or ReplaceSession.
func (c *streamController) withTransition(fn func()) {
	done := c.enterTransition()
	defer c.leaveTransition(done)
	fn()
}

func (c *streamController) tryEnterTransition() (done chan struct{}, wait <-chan struct{}) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.transitionDone != nil {
		return nil, c.transitionDone
	}
	done = make(chan struct{})
	c.transitionDone = done
	return done, nil
}

func (c *streamController) enterTransition() chan struct{} {
	for {
		done, wait := c.tryEnterTransition()
		if wait == nil {
			return done
		}
		<-wait
	}
}

func (c *streamController) leaveTransition(done chan struct{}) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.transitionDone == done {
		c.transitionDone = nil
	}
	close(done)
}

// tryAdmitRun attempts to admit a direct run atomically with respect to
// session transitions. If a transition is in progress it returns wait != nil
// without blocking so callers can defer admission until rebinding completes.
func (c *streamController) tryAdmitRun(cancel context.CancelFunc, capture func() bool) (guard sync.Locker, wait <-chan struct{}, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.transitionDone != nil {
		return nil, c.transitionDone, false
	}
	if capture != nil && !capture() {
		return nil, nil, false
	}
	c.cancel = cancel
	return c.currentStreamGuard(), nil, true
}

func (c *streamController) setStreamGuard(l sync.Locker) {
	c.streamGuardMu.Lock()
	defer c.streamGuardMu.Unlock()
	c.streamGuard = l
}

func (c *streamController) currentStreamGuard() sync.Locker {
	c.streamGuardMu.RLock()
	defer c.streamGuardMu.RUnlock()
	return c.streamGuard
}

// acquireStreamGuardFor locks guard and returns the matching release func and
// whether the run may proceed, or a no-op release and true when no guard is
// attached (a bare App with no SessionManager to race against). Callers must
// hold the lock for the entire direct RunStream call — acquire it before
// mutating the session and defer the release only after the stream ends —
// mirroring the order SessionManager.RunSession already uses so a concurrent
// AddMessage/UpdateMessage/RunSession sees this stream as busy the same way (#3590).
func (c *streamController) acquireStreamGuardFor(guard sync.Locker) (func(), bool) {
	if guard == nil {
		return func() {}, true
	}
	guard.Lock()
	if g, ok := guard.(deletableStreamGuard); ok && g.Deleted() {
		guard.Unlock()
		return func() {}, false
	}
	return guard.Unlock, true
}

func (c *streamController) runGuarded(
	ctx context.Context,
	cancel context.CancelFunc,
	admit func() bool,
	stillValid func() bool,
	run func(ctx context.Context),
	onReject func(ctx context.Context),
) {
	execute := func(guard sync.Locker) {
		if ctx.Err() != nil {
			return
		}
		release, ok := c.acquireStreamGuardFor(guard)
		if !ok {
			if onReject != nil {
				onReject(ctx)
			}
			return
		}
		defer release()
		if ctx.Err() != nil || (stillValid != nil && !stillValid()) {
			return
		}
		run(ctx)
	}

	guard, wait, ok := c.tryAdmitRun(cancel, admit)
	if ok {
		go execute(guard)
		return
	}
	if wait == nil {
		return
	}
	go func() {
		for {
			select {
			case <-wait:
			case <-ctx.Done():
				return
			}
			guard, wait, ok = c.tryAdmitRun(cancel, admit)
			if ok {
				execute(guard)
				return
			}
			if wait == nil {
				return
			}
		}
	}()
}

func operationEvent(ctx context.Context, msg tea.Msg) tea.Msg {
	id, _ := ctx.Value(operationKey{}).(uint64)
	if id == 0 {
		return msg
	}
	switch event := msg.(type) {
	case *runtime.StreamStartedEvent:
		tagged := *event
		tagged.OperationID = id
		return &tagged
	case *runtime.RoutingDecisionEvent:
		tagged := *event
		tagged.OperationID = id
		return &tagged
	case *runtime.AgentRouteEvent:
		tagged := *event
		tagged.OperationID = id
		return &tagged
	case *runtime.StreamStoppedEvent:
		tagged := *event
		tagged.OperationID = id
		return &tagged
	case *runtime.ErrorEvent:
		tagged := *event
		tagged.OperationID = id
		return &tagged
	case *runtime.SessionCompactionEvent:
		tagged := *event
		tagged.OperationID = id
		return &tagged
	default:
		return msg
	}
}
