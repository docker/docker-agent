// Package sessioncleanup ties a session's cleanup to its foreground and detached runs.
package sessioncleanup

import (
	"context"
	"sync/atomic"
)

// CompletedTreeKey carries the live root of a fully drained, request-owned
// session tree. All delegated sessions have been attached to their parents.
type CompletedTreeKey struct{}

type key struct{}

type lifetime struct {
	users   atomic.Int64
	cleanup func()
}

// WithCleanup returns the foreground release function. The last release runs cleanup.
func WithCleanup(ctx context.Context, cleanup func()) (context.Context, func()) {
	l := &lifetime{cleanup: cleanup}
	l.users.Store(1)
	return context.WithValue(ctx, key{}, l), l.release
}

// Retain must run before launching a detached task, while its caller still owns the session.
func Retain(ctx context.Context) func() {
	l, _ := ctx.Value(key{}).(*lifetime)
	if l == nil {
		return func() {}
	}
	l.users.Add(1)
	return l.release
}

func (l *lifetime) release() {
	if l.users.Add(-1) == 0 {
		l.cleanup()
		l.cleanup = nil
	}
}
