package runtime

import "context"

func (c *streamControl) togglePause() bool {
	c.pauseMu.Lock()
	defer c.pauseMu.Unlock()
	if c.pauseCh != nil {
		close(c.pauseCh)
		c.pauseCh = nil
		return false
	}
	c.pauseCh = make(chan struct{})
	return true
}

func (c *streamControl) isPaused() bool {
	c.pauseMu.Lock()
	defer c.pauseMu.Unlock()
	return c.pauseCh != nil
}

func (c *streamControl) pauseChannel() <-chan struct{} {
	c.pauseMu.Lock()
	defer c.pauseMu.Unlock()
	return c.pauseCh
}

func (c *streamControl) waitIfPaused(ctx context.Context) error {
	ch := c.pauseChannel()
	if ch == nil {
		return nil
	}
	select {
	case <-ch:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// TogglePause toggles whether runStreamLoop pauses at iteration boundaries.
// Returns true if now paused. The pause takes effect as soon as the in-flight
// LLM request and its tool calls complete.
//
// The error return is reserved for runtimes that need to talk to a remote
// service to flip the flag; LocalRuntime always returns nil.
//
// Internally, pauseCh is non-nil and open while paused; closing it on resume
// wakes every goroutine waiting in waitIfPaused. A background task's runtime
// pauses with the runtime that started it (see root).
func (r *LocalRuntime) TogglePause(context.Context) (bool, error) {
	return r.root().control.togglePause(), nil
}

// isPaused reports whether /pause is currently armed (the run loop will
// block at the next iteration boundary).
func (r *LocalRuntime) isPaused() bool {
	return r.root().control.isPaused()
}

// waitIfPaused blocks until the runtime is resumed or ctx is cancelled.
func (r *LocalRuntime) waitIfPaused(ctx context.Context) error {
	return r.root().control.waitIfPaused(ctx)
}
