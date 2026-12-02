package runtime

import (
	"context"
	"errors"
)

// CompactionStatus is the outcome of [LocalRuntime.CompactSession].
type CompactionStatus string

const (
	// CompactionCompacted means a summary was persisted and applied.
	CompactionCompacted CompactionStatus = "compacted"
	// CompactionSkipped means the compaction was a no-op; see
	// [CompactionResult.SkipReason].
	CompactionSkipped CompactionStatus = "skipped"
	// CompactionFailed means the compaction started but could not be
	// applied; see [CompactionResult.Err].
	CompactionFailed CompactionStatus = "failed"
)

// CompactionSkipReason qualifies a [CompactionSkipped] result.
type CompactionSkipReason string

const (
	// CompactionSkipVetoed: a pre_compact or before_compaction hook vetoed it.
	CompactionSkipVetoed CompactionSkipReason = "vetoed"
	// CompactionSkipNothingToCompact: empty history, empty model summary or
	// exhausted compaction budget.
	CompactionSkipNothingToCompact CompactionSkipReason = "nothing_to_compact"
)

// CompactionResult reports what a compaction did. Token counts are the
// session's input/output tallies right before and after the attempt.
// Summary, FirstKeptEntry, Cost and Model are only set when Status is
// [CompactionCompacted].
type CompactionResult struct {
	Status     CompactionStatus
	SkipReason CompactionSkipReason
	// Err explains a [CompactionFailed] result. The failure has also been
	// reported through the event sink.
	Err error

	Summary        string
	FirstKeptEntry int
	Cost           float64
	Model          string

	InputTokensBefore  int64
	OutputTokensBefore int64
	InputTokensAfter   int64
	OutputTokensAfter  int64
}

// errCompactionCommitRefused is reported when a [CompactionCommitGuard]
// refuses to let a compaction persist.
var errCompactionCommitRefused = errors.New("session compaction was not persisted")

// CompactionCommitGuard wraps the step that persists a compaction summary.
// It must call commit at most once and return its error, or return a
// non-nil error without calling it to refuse the commit (e.g. because the
// session is being deleted). Embedders use it to serialise the commit with
// their own lifecycle operations.
type CompactionCommitGuard func(commit func() error) error

// CompactOption configures [LocalRuntime.CompactSession].
type CompactOption func(*compactOptions)

type compactOptions struct {
	commitGuard CompactionCommitGuard
}

// WithCompactionCommitGuard runs the persistence of the compaction summary
// through guard.
func WithCompactionCommitGuard(guard CompactionCommitGuard) CompactOption {
	return func(o *compactOptions) { o.commitGuard = guard }
}

type commitGuardKey struct{}

func contextWithCommitGuard(ctx context.Context, guard CompactionCommitGuard) context.Context {
	if guard == nil {
		return ctx
	}
	return context.WithValue(ctx, commitGuardKey{}, guard)
}

// commitCompaction runs commit through the guard carried by ctx, if any,
// and refuses to commit once ctx is canceled.
func commitCompaction(ctx context.Context, commit func() error) error {
	guarded := func() error {
		if err := ctx.Err(); err != nil {
			return errors.Join(errCompactionCommitRefused, err)
		}
		return commit()
	}
	if guard, ok := ctx.Value(commitGuardKey{}).(CompactionCommitGuard); ok {
		return guard(guarded)
	}
	return guarded()
}
