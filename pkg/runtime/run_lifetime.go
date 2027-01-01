package runtime

import (
	"context"

	"github.com/docker/docker-agent/pkg/session"
)

// runLifetime tells work that outlives a run whether the run ended or was
// canceled: embedders cancel a run's context in both cases.
type runLifetime struct {
	r     *LocalRuntime
	ended chan struct{}
}

type runLifetimeKey struct{}

// withRunLifetime gives a root run, or a background task's run, its own
// lifetime. The sub-sessions it waits for share it. own is nil for them.
func withRunLifetime(ctx context.Context, r *LocalRuntime, sess *session.Session) (_ context.Context, own *runLifetime) {
	if current, _ := ctx.Value(runLifetimeKey{}).(*runLifetime); current != nil && current.r == r && sess.IsSubSession() {
		return ctx, nil
	}
	own = &runLifetime{r: r, ended: make(chan struct{})}
	return context.WithValue(ctx, runLifetimeKey{}, own), own
}

// runEnded is closed when the run ctx belongs to ends without being canceled.
// It is nil outside a run.
func runEnded(ctx context.Context) <-chan struct{} {
	if l, _ := ctx.Value(runLifetimeKey{}).(*runLifetime); l != nil {
		return l.ended
	}
	return nil
}

// end must run before the client can see that the stream stopped: it may hang
// up at once, which cancels ctx.
func (l *runLifetime) end(ctx context.Context) {
	if l != nil && ctx.Err() == nil {
		close(l.ended)
	}
}
