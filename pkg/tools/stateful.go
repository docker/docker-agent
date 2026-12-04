package tools

import "context"

// Stateful is implemented by toolsets whose in-memory state depends on the
// active session (for example, deferred tools activated with add_tool).
//
// Implementations provide a stable key plus snapshot and restore methods so the
// runtime can persist per-agent state on the session and re-apply it when
// resuming a session or continuing a durable run.
type Stateful interface {
	StateKey() string
	SnapshotState() (string, error)
	RestoreState(ctx context.Context, data string) error
}
