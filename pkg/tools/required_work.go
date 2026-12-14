package tools

import (
	"context"
	"time"
)

// RequiredWork is finite work that must be resolved before normal completion.
// Wait must honor cancellation and return the terminal result, including failures.
// Registration and process ownership are in-memory, not restart-durable.
type RequiredWork struct {
	ID       string
	Deadline time.Time
	Wait     func(context.Context) (string, error)
}

// RequiredWorkRegistrar is an optional tool runtime capability. A tool must
// check for support before starting work that requires this guarantee.
type RequiredWorkRegistrar interface {
	RegisterRequiredWork(ctx context.Context, work RequiredWork) error
}
