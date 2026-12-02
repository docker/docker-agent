package runtime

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

// CompactionCommitGuard is called right before a compaction summary is
// persisted. It returns a release func, called once the commit is done, or
// an error to refuse the commit (e.g. because the session is being
// deleted). Embedders use it to serialise the commit with their own
// lifecycle operations, typically by taking a lock until release.
type CompactionCommitGuard func() (release func(), err error)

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
