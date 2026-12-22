package runtime

import "context"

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
	p := r.root()
	p.pauseMu.Lock()
	defer p.pauseMu.Unlock()
	if p.pauseCh != nil {
		close(p.pauseCh)
		p.pauseCh = nil
		return false, nil
	}
	p.pauseCh = make(chan struct{})
	return true, nil
}

// isPaused reports whether /pause is currently armed (the run loop will
// block at the next iteration boundary).
func (r *LocalRuntime) isPaused() bool {
	p := r.root()
	p.pauseMu.Lock()
	defer p.pauseMu.Unlock()
	return p.pauseCh != nil
}

// waitIfPaused blocks until the runtime is resumed or ctx is cancelled.
func (r *LocalRuntime) waitIfPaused(ctx context.Context) error {
	p := r.root()
	p.pauseMu.Lock()
	ch := p.pauseCh
	p.pauseMu.Unlock()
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
