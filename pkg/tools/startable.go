package tools

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// Describer can be implemented by a ToolSet to provide a short, user-visible
// description that uniquely identifies the toolset instance (e.g. for use in
// error messages and warnings). The string must never contain secrets.
type Describer interface {
	Describe() string
}

// SourceIdentifier can be implemented by a ToolSet to provide a stable,
// non-secret identity string for persisting activation source bindings across
// restarts and configuration reordering.
type SourceIdentifier interface {
	SourceIdentity() string
}

// ToolSetSourceIdentity returns a stable, non-secret source identifier for ts
// by walking wrappers via [As], falling back to [DescribeToolSet] and the
// configured name, which tells apart toolsets of one type.
func ToolSetSourceIdentity(ts ToolSet) string {
	if id, ok := As[SourceIdentifier](ts); ok {
		if s := id.SourceIdentity(); s != "" {
			if _, selfNamed := id.(Named); !selfNamed {
				if name := GetName(ts); name != "" && name != s && !containsSourceName(s, name) {
					return s + " name=" + name
				}
			}
			return s
		}
	}
	desc := DescribeToolSet(ts)
	if name := GetName(ts); name != "" && name != desc {
		return desc + " name=" + name
	}
	return desc
}

func containsSourceName(identity, name string) bool {
	token := "name=" + name
	return strings.Contains(identity, token+" ") ||
		strings.Contains(identity, token+")") ||
		strings.HasSuffix(identity, token)
}

// DescribeToolSet returns a short description for ts suitable for user-visible
// messages. It walks the wrapper chain (e.g. through WithName /
// StartableToolSet) so any inner Describer is reachable; falls back to
// the Go type name when no inner toolset implements Describer.
func DescribeToolSet(ts ToolSet) string {
	if d, ok := As[Describer](ts); ok {
		if desc := d.Describe(); desc != "" {
			return desc
		}
	}
	// Unwrap once for the type-name fallback so wrappers don't show up
	// as e.g. "*tools.namedToolSet".
	if u, ok := ts.(Unwrapper); ok {
		ts = u.Unwrap()
	}
	if ts == nil {
		return "<nil>"
	}
	return reflect.TypeOf(ts).String()
}

// failureStreak implements once-per-streak warning de-duplication. A streak
// begins on the first fail() and ends on reset() (a success or a Stop).
// shouldReport() returns true exactly once per streak — for the first failure —
// so repeated failures don't re-queue duplicate warnings.
type failureStreak struct {
	active  bool // true between the first failure and the next reset
	pending bool // true if the current streak's first failure is unreported
}

func (f *failureStreak) fail() {
	if !f.active {
		f.active = true
		f.pending = true
	}
}

func (f *failureStreak) reset() {
	f.active = false
	f.pending = false
}

func (f *failureStreak) shouldReport() bool {
	if !f.pending {
		return false
	}
	f.pending = false
	return true
}

// PartialStartError is returned from Start by composite toolsets (toolsets
// aggregating several inner toolsets, e.g. Code Mode) when only part of
// their inner toolsets came up. StartableToolSet treats it specially: the
// wrapper is latched as started so the healthy subset stays listed and
// usable, while the error still propagates so callers can warn about the
// failed subset. The composite must also implement StartReporter, returning
// false while degraded, so the next Start call takes the recovery path and
// retries the failed inner toolsets.
//
// PartialStartError is only for genuinely partial outcomes: a composite
// whose inner toolsets all failed should return a TotalStartError instead,
// so the wrapper stays unlatched and the next Start is a cold retry.
//
// Use NewPartialStartError so AuthOnly is classified from the causes.
type PartialStartError struct {
	// Err aggregates the individual inner-toolset failures (usually an
	// errors.Join of one error per failed toolset).
	Err error
	// AuthOnly is true when every individual cause is an
	// authorization-required deferral (see IsAuthorizationRequired). A mixed
	// batch (auth + real failure) must stay false so the non-auth cause is
	// surfaced as a failure instead of being hidden behind the silent
	// auth-deferral handling.
	AuthOnly bool
	// LostAfterStart is true when at least one failed inner toolset had
	// previously started successfully and was lost since (died in the
	// background or failed to recover). The composite sets it so
	// StartableToolSet can tell a real recovery failure — worth the targeted
	// re-auth notice — from a retried initial failure (e.g. an OAuth
	// deferral), which must stay silent across turns even though the
	// wrapper latched started on an earlier partial start.
	LostAfterStart bool
}

// allCausesAuthorizationRequired reports whether there is at least one
// non-nil cause and every one of them classifies as authorization-required.
// Aggregate start errors must be classified with these all-causes semantics:
// matching the batch through plain errors.As (ANY semantics) would let a
// single OAuth deferral hide the real failures joined next to it behind the
// silent auth-deferral handling.
func allCausesAuthorizationRequired(causes []error) bool {
	authOnly := false
	for _, cause := range causes {
		if cause == nil {
			continue
		}
		if !IsAuthorizationRequired(cause) {
			return false
		}
		authOnly = true
	}
	return authOnly
}

// NewPartialStartError joins the given per-toolset start failures and
// classifies the batch as auth-only when every (non-nil) cause reports
// IsAuthorizationRequired. LostAfterStart is left false: the composite must
// set it afterwards when a failed inner had already started successfully.
func NewPartialStartError(causes ...error) *PartialStartError {
	return &PartialStartError{Err: errors.Join(causes...), AuthOnly: allCausesAuthorizationRequired(causes)}
}

func (e *PartialStartError) Error() string {
	if e == nil || e.Err == nil {
		return "partial toolset start failure"
	}
	return e.Err.Error()
}

// Unwrap exposes the underlying error(s) to errors.Is/errors.As, e.g. so
// IsAuthorizationRequired can detect a deferred-OAuth inner toolset.
func (e *PartialStartError) Unwrap() error { return e.Err }

// IsPartialStart reports whether err (or any error wrapped by it) signals
// that a composite toolset started with only part of its inner toolsets
// available.
func IsPartialStart(err error) bool {
	_, ok := errors.AsType[*PartialStartError](err)
	return ok
}

// TotalStartError is the total-failure counterpart of PartialStartError,
// returned from Start by composite toolsets when every inner toolset
// failed. It is deliberately not a PartialStartError: with no healthy
// subset to preserve, StartableToolSet must not latch the wrapper as
// started, so the composite's own tool is not listed and the next Start
// retries from cold.
//
// The dedicated type exists so IsAuthorizationRequired applies the same
// all-causes classification as for partial failures: a bare errors.Join
// would match a single OAuth deferral via errors.As (ANY semantics) and
// silently suppress the real failures joined next to it.
//
// Use NewTotalStartError so AuthOnly is classified from the causes.
type TotalStartError struct {
	// Err aggregates the individual inner-toolset failures (usually an
	// errors.Join of one error per failed toolset).
	Err error
	// AuthOnly is true when every individual cause is an
	// authorization-required deferral — same contract as
	// PartialStartError.AuthOnly.
	AuthOnly bool
}

// NewTotalStartError joins the given per-toolset start failures and
// classifies the batch as auth-only when every (non-nil) cause reports
// IsAuthorizationRequired.
func NewTotalStartError(causes ...error) *TotalStartError {
	return &TotalStartError{Err: errors.Join(causes...), AuthOnly: allCausesAuthorizationRequired(causes)}
}

func (e *TotalStartError) Error() string {
	if e == nil || e.Err == nil {
		return "total toolset start failure"
	}
	return e.Err.Error()
}

// Unwrap exposes the underlying error(s) to errors.Is/errors.As so the
// individual causes stay reachable.
func (e *TotalStartError) Unwrap() error { return e.Err }

// lifecycleMutex is a mutex built on a 1-buffered channel: the lock is held
// while the buffer is full. Unlike sync.Mutex, acquisition can be bounded by
// a context, which the shutdown path needs when an in-flight Start ignores
// cancellation and never releases the lock (#4001). The zero value is ready
// to use; like sync.Mutex, a lifecycleMutex must not be copied after first
// use.
type lifecycleMutex struct {
	once sync.Once
	ch   chan struct{}
}

// init makes the zero value usable; every method calls it before touching ch.
func (m *lifecycleMutex) init() {
	m.once.Do(func() { m.ch = make(chan struct{}, 1) })
}

func (m *lifecycleMutex) Lock() {
	m.init()
	m.ch <- struct{}{}
}

// LockContext acquires the lock unless ctx ends first, in which case it
// returns ctx.Err() without acquiring. An uncontended lock is always
// acquired, even when ctx is already done, so a shutdown arriving with an
// expired deadline still stops responsive toolsets.
func (m *lifecycleMutex) LockContext(ctx context.Context) error {
	m.init()
	select {
	case m.ch <- struct{}{}:
		return nil
	default:
	}
	select {
	case m.ch <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// TryLock acquires the lock only when it is immediately available.
func (m *lifecycleMutex) TryLock() bool {
	m.init()
	select {
	case m.ch <- struct{}{}:
		return true
	default:
		return false
	}
}

func (m *lifecycleMutex) Unlock() {
	m.init()
	select {
	case <-m.ch:
	default:
		panic("tools: Unlock of an unlocked lifecycleMutex")
	}
}

// StartableToolSet wraps a ToolSet with lazy, single-flight start semantics.
// This is the canonical way to manage toolset lifecycle.
//
// It also de-duplicates failure warnings: when Start() fails repeatedly
// (e.g. an MCP server is down), only the *first* failure of each streak is
// reported via ShouldReportFailure(). A successful Start() automatically
// clears the streak, so a future failure is again reported as fresh — no
// caller-visible "recovery" event is needed. The same once-per-streak guard
// applies to Tools() listing failures via ShouldReportListFailure(); a remote
// MCP server stuck returning "toolset not started" therefore surfaces a single
// warning per streak instead of one on every conversation turn.
type StartableToolSet struct {
	ToolSet

	// mu serializes lifecycle operations (Start/Stop) and guards started
	// and the failure streaks. TryStart, TryIsStarted and TryState use
	// TryLock to detect an in-flight lifecycle operation without blocking
	// (#4001); StopIfStarted uses LockContext so shutdown deadlines are
	// honored even when an in-flight Start ignores cancellation and keeps
	// the lock past them. Holders release through unlock so pending stop
	// requests are consumed. Final disposal can defer this handshake while
	// acquiring the complete owner graph.
	mu         lifecycleMutex
	started    bool
	attempted  bool
	recovering bool
	run        *toolsetRun
	stopErr    error // Retained until a successful start; pending-stop handoffs must not lose failures.
	stopped    bool
	disposed   bool
	disposeErr error

	// listingMu gates new work during disposal without waiting for lifecycle I/O.
	listingMu    sync.Mutex
	disposing    bool
	listings     int
	listingsDone chan struct{}

	// stopRequestMu guards the stop request that StopIfStarted publishes
	// before waiting for mu. A requester that times out waiting leaves the
	// request behind for the current holder's unlock handshake, so it can
	// neither go stale (leaking a started toolset) nor linger to reap a
	// start a later caller deliberately performs. Lock order: mu may be
	// held when taking stopRequestMu; stopRequestMu is never held while
	// acquiring mu.
	stopRequestMu  sync.Mutex
	stopRequested  bool
	stopRequestCtx context.Context //nolint:containedctx // carries the requester's values into a late stop; set iff stopRequested

	startStreak failureStreak // Start() failures
	listStreak  failureStreak // Tools() listing failures
	// recoveryStreak tracks once-per-streak notices specifically for
	// recovery failures (the toolset was previously started and working,
	// then Start failed again). Distinct from startStreak so callers can
	// emit a different, more targeted message (e.g. "needs re-auth" vs
	// "start failed") for the recovery case.
	recoveryStreak failureStreak

	// startBackoff throttles retryable start failures via a wall-clock gate
	// enforced in tryStartLocked (#4060). All fields guarded by mu.
	startBackoffUntil   time.Time                         // zero means no active window
	startBackoffAttempt int                               // consecutive retryable failures
	startBackoffErr     error                             // retained cause returned while throttled
	startJitter         func(time.Duration) time.Duration // nil uses additiveJitter; tests override via WithStartRetryJitter
	now                 func() time.Time                  // nil uses time.Now; tests override via WithStartRetryClock
}

// StartableOption is a functional option for NewStartable.
type StartableOption func(*StartableToolSet)

// WithStartRetryJitter sets the jitter function for backoff delays; for testing.
func WithStartRetryJitter(fn func(time.Duration) time.Duration) StartableOption {
	return func(s *StartableToolSet) { s.startJitter = fn }
}

// WithStartRetryClock sets the clock used by the backoff gate; for testing.
func WithStartRetryClock(now func() time.Time) StartableOption {
	return func(s *StartableToolSet) { s.now = now }
}

// NewStartable wraps a ToolSet for lazy initialization.
func NewStartable(ts ToolSet, opts ...StartableOption) *StartableToolSet {
	s := &StartableToolSet{ToolSet: ts}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// nowFn returns s.now if set, otherwise time.Now.
func (s *StartableToolSet) nowFn() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

// IsStarted returns whether the toolset has been successfully started.
// Runnable toolsets report false after Run returns.
// It waits for any in-flight lifecycle operation (Start/Stop) to settle,
// so callers deciding whether a Stop is needed observe the final state;
// use TryIsStarted on paths that must never block. Releasing the lifecycle
// lock on return can settle a pending StopIfStarted request, so a call may
// invoke — and block on — the underlying Stop.
func (s *StartableToolSet) IsStarted() bool {
	s.mu.Lock()
	defer s.unlock()
	return !s.disposed && s.isStartedLocked(true)
}

// TryIsStarted is the non-blocking variant of IsStarted: when another
// lifecycle operation (Start/Stop) holds the single-flight lock it returns
// false immediately instead of waiting for it to settle. false therefore
// means "unstarted, or a lifecycle operation is in flight". It exists for
// callers that must skip a toolset that isn't immediately ready (e.g.
// collecting tools for a turn) rather than stall behind a wedged Start
// (#4001); callers that need the settled state must use IsStarted.
func (s *StartableToolSet) TryIsStarted() bool {
	started, _ := s.TryState()
	return started
}

// TryState is the non-blocking status probe backing TryIsStarted, returning
// the extra inFlight bit callers need to distinguish "not started" from
// "a lifecycle operation is running right now" — most notably a Start that
// legitimately keeps running for a long time (e.g. RAG indexing a large
// knowledge base) past the caller's own wait budget. Status/introspection
// surfaces that must never block behind such a Start use TryState instead
// of the blocking IsStarted.
//
// Outcomes:
//   - (false, true): another lifecycle operation (Start/Stop/Tools) holds
//     the single-flight lock; started carries no information.
//   - (false, false): settled and not started.
//   - (true, false): settled and started.
//
// As with TryIsStarted, the release handshake may consume a pending
// StopIfStarted request and stop the toolset this probe just observed
// started: that case reports (false, false) — reaped, not in flight —
// rather than a started toolset that no longer is.
func (s *StartableToolSet) TryState() (started, inFlight bool) {
	if !s.mu.TryLock() {
		return false, true
	}
	started = s.isStartedLocked(false)
	if s.unlock() {
		return false, false
	}
	return started, false
}

// TryIsHealthy reports whether the last start succeeded and any live reporter
// still considers the underlying toolset ready, without waiting for lifecycle
// I/O.
func (s *StartableToolSet) TryIsHealthy() bool {
	if !s.mu.TryLock() {
		return false
	}
	healthy := s.isStartedLocked(false)
	if healthy {
		if reporter, ok := As[StartReporter](s.ToolSet); ok {
			healthy = nonblockingReporterStarted(reporter)
		}
	}
	if s.unlock() {
		return false
	}
	return healthy
}

// TryIsAvailable reports whether the toolset may contribute tools without
// waiting for lifecycle I/O. Never-started toolsets remain available for
// direct listing; a failed or unhealthy started toolset does not. An in-flight
// operation is unavailable until its state settles.
func (s *StartableToolSet) TryIsAvailable() bool {
	if !s.mu.TryLock() {
		return false
	}
	available := !s.disposalRequested() && (!s.attempted || s.isStartedLocked(false))
	if available && s.started {
		if reporter, ok := As[StartReporter](s.ToolSet); ok {
			available = nonblockingReporterStarted(reporter)
		}
	}
	if s.unlock() {
		return false
	}
	return available
}

// Start starts the toolset with single-flight semantics.
// Concurrent callers block until the start attempt completes.
// If start fails, a future call will retry.
// Runnable toolsets run until Stop, independent of the startup context.
// Without Startable or Runnable, this is a no-op.
func (s *StartableToolSet) Start(ctx context.Context) error {
	s.mu.Lock()
	defer s.unlock()
	return s.startLocked(ctx)
}

// TryStart is the non-blocking variant of Start for turn-critical callers:
// it never joins an in-flight lifecycle operation. When another Start or
// Stop holds the single-flight lock it returns (false, nil) immediately —
// start already in progress, not ready yet — without recording a failure
// streak. Otherwise it runs exactly the same start logic as Start:
// (true, nil) when the toolset is started (freshly or already latched),
// (false, err) when the attempt ran and failed, and (false, nil) also when
// a pending shutdown (StopIfStarted) reaped the toolset within the attempt.
func (s *StartableToolSet) TryStart(ctx context.Context) (started bool, err error) {
	if !s.mu.TryLock() {
		return false, nil
	}
	// Return values are computed before deferred calls run, and the release
	// handshake in unlock may consume a pending shutdown request and stop
	// the toolset this attempt just started: re-check after the release so
	// a reaped start is reported as (false, nil), not as started.
	defer func() {
		s.unlock()
		if started {
			started = s.TryIsStarted()
		}
	}()
	if err := s.tryStartLocked(ctx); err != nil {
		return false, err
	}
	return s.started, nil
}

// DefaultStartTimeout bounds a toolset start when the caller supplies no
// budget of its own. It is shared by the agent's turn path and the runtime's
// startup probe so both give up on a wedged toolset after the same grace
// period; it is deliberately generous because a cold start can legitimately
// include an image pull.
//
// This is a *wait* budget, not a bound on the start itself: a toolset whose
// Start legitimately outlives it (e.g. RAG indexing a large knowledge base,
// bounded by its own indexing_timeout) is expected to keep running past this
// deadline by design — see TryStartWithTimeout below for the abandon-and-
// resume contract that makes that safe.
const DefaultStartTimeout = 30 * time.Second

// TryStartWithTimeout runs TryStart bounded by timeout (DefaultStartTimeout
// when non-positive). The attempt runs in its own goroutine raced against
// the bound — not only under the derived context — because a wedged toolset
// can ignore cancellation (the MCP connector detaches the context it is
// handed). Outcomes:
//
//   - (true, nil): the toolset is started (freshly, latched or recovered).
//   - (false, nil): skipped — another lifecycle operation holds the
//     single-flight lock, or a pending shutdown reaped the fresh start.
//   - (false, ctx.Err() of the bound): the attempt outlived the budget and
//     was abandoned. It keeps running in the background holding the
//     single-flight lock, so later Start/Stop calls wait for it rather than
//     race it; if it eventually completes, a later call picks the toolset up.
//   - (false, err): the attempt ran and failed with err.
func (s *StartableToolSet) TryStartWithTimeout(ctx context.Context, timeout time.Duration) (bool, error) {
	if timeout <= 0 {
		timeout = DefaultStartTimeout
	}
	startCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	type startResult struct {
		started bool
		err     error
	}
	done := make(chan startResult, 1) // buffered so a late send never blocks
	go func() {
		started, err := s.TryStart(startCtx)
		done <- startResult{started: started, err: err}
	}()

	select {
	case <-startCtx.Done():
		return false, startCtx.Err()
	case res := <-done:
		return res.started, res.err
	}
}

// resetStartBackoff clears all backoff state. s.mu must be held.
func (s *StartableToolSet) resetStartBackoff() {
	s.startBackoffUntil = time.Time{}
	s.startBackoffAttempt = 0
	s.startBackoffErr = nil
}

// setStartBackoff records a retryable start failure and arms the cooldown
// gate. Non-retryable errors clear the window so the next attempt runs
// immediately (preserving today’s prompt-fail behaviour for auth/config
// errors). s.mu must be held.
func (s *StartableToolSet) setStartBackoff(err error) {
	if !startBackoffRetryable(err) {
		s.resetStartBackoff()
		return
	}
	s.startBackoffAttempt++
	delay := computeStartBackoff(s.startBackoffAttempt, s.startJitter)
	// Honor the server's Retry-After hint when it exceeds the computed window,
	// but cap it at startBackoffMax so a misbehaving server cannot stall indefinitely.
	// Apply the same jitter to spread simultaneous Retry-After clients.
	if hint := retryAfterHint(err); hint > delay {
		if s.startJitter != nil {
			delay = s.startJitter(min(hint, startBackoffMax))
		} else {
			delay = additiveJitter(min(hint, startBackoffMax))
		}
	}
	s.startBackoffUntil = s.nowFn().Add(delay)
	s.startBackoffErr = err
}

// tryStartLocked enforces the backoff gate. Only called from TryStart —
// blocking Start() must never be gated. s.mu must be held.
func (s *StartableToolSet) tryStartLocked(ctx context.Context) error {
	// Gate: only the non-blocking TryStart paths enforce the schedule.
	if !s.startBackoffUntil.IsZero() && s.nowFn().Before(s.startBackoffUntil) {
		return s.startBackoffErr
	}
	return s.startLocked(ctx)
}

// startLocked implements the start sequence shared by Start and TryStart.
// s.mu must be held.
func (s *StartableToolSet) startLocked(ctx context.Context) (err error) {
	if s.disposalRequested() {
		return errors.New("toolset is disposed")
	}
	s.stopped = false
	if s.run != nil {
		if !s.run.finished() {
			return nil
		}
		s.run = nil
		s.started = false
	}
	recovering := s.recovering
	if recovering {
		if reporter, ok := As[StartReporter](s.ToolSet); ok && blockingReporterStarted(reporter) {
			s.started = true
			s.stopErr = nil
			s.recovering = false
			s.startStreak.reset()
			s.recoveryStreak.reset()
			s.resetStartBackoff()
			return nil
		}
	}
	if s.started {
		if reporter, ok := As[StartReporter](s.ToolSet); !ok || blockingReporterStarted(reporter) {
			return nil
		}
		s.started = false
		recovering = true
		s.recovering = true
	}

	// Gate is in tryStartLocked (TryStart only); blocking Start() always
	// attempts the underlying to avoid delaying explicit starts.

	// Span the toolset startup — MCP handshake, OAuth probes,
	// tool discovery, etc. can take seconds to minutes and the
	// "tools loading…" UI was previously unattributable. Only
	// fires when the toolset has work to do (Restartable on a
	// recovering run, or Startable on a cold start); cheap
	// toolsets without either skip the span entirely.
	//
	// Unwrap once so the kind attribute names the underlying toolset
	// (e.g. *mcp.Toolset, *shell.ToolSet) instead of the
	// *tools.namedToolSet wrapper that every toolset gets in the
	// registry — same pattern DescribeToolSet uses.
	inner := s.ToolSet
	if u, ok := inner.(Unwrapper); ok {
		inner = u.Unwrap()
	}
	if restart, hasRestarter := s.restartFunc(); recovering && hasRestarter {
		s.attempted = true
		ctx, span := otel.Tracer("github.com/docker/docker-agent/pkg/tools").Start(
			ctx,
			"toolset.start",
			trace.WithSpanKind(trace.SpanKindInternal),
			trace.WithAttributes(attribute.String("cagent.toolset.kind", fmt.Sprintf("%T", inner))),
		)
		defer func() {
			if err != nil {
				span.RecordError(err)
				span.SetStatus(codes.Error, err.Error())
			}
			span.End()
		}()
		if err := restart(ctx); err != nil {
			s.recovering = true
			s.startStreak.fail()
			s.recoveryStreak.fail()
			s.setStartBackoff(err)
			return err
		}
	} else if startable, ok := As[Startable](s.ToolSet); ok {
		s.attempted = true
		ctx, span := otel.Tracer("github.com/docker/docker-agent/pkg/tools").Start(
			ctx,
			"toolset.start",
			trace.WithSpanKind(trace.SpanKindInternal),
			trace.WithAttributes(attribute.String("cagent.toolset.kind", fmt.Sprintf("%T", inner))),
		)
		defer func() {
			if err != nil {
				span.RecordError(err)
				span.SetStatus(codes.Error, err.Error())
			}
			span.End()
		}()
		if err := startable.Start(ctx); err != nil {
			s.startStreak.fail()
			var partial *PartialStartError
			switch {
			case errors.As(err, &partial):
				// A partial start still latches started: the composite's
				// healthy inner toolsets must stay listed and usable, and
				// its StartReporter keeps returning false while degraded,
				// so the failed subset is retried on the next Start.
				s.started = true
				// setStartBackoff arms the gate when the aggregated cause is
				// retryable (errors.As walks the errors.Join tree, so any one
				// retryable inner cause is enough) and otherwise resets it,
				// so a degraded subset (e.g. a RAG toolset hitting 429s) is
				// paced like any other retryable failure (#4067) without
				// slowing down a non-retryable one.
				s.setStartBackoff(err)
				// The latch makes every later Start a recovery run, so
				// recovering alone cannot tell an inner that was started
				// and lost from one that never came up (e.g. an initial
				// OAuth deferral retried each turn, which must stay
				// silent). Only actual post-start loss, as classified by
				// the composite, marks the recovery streak.
				if partial.LostAfterStart {
					s.recoveryStreak.fail()
				}
			case recovering:
				s.recovering = true
				// A failed recovery marks the recovery streak here too, not
				// only in the Restartable branch above: toolsets recovering
				// through plain Start (a StartReporter without Restartable,
				// or a composite whose inner toolsets all went down) need
				// the targeted re-auth notice as well.
				s.recoveryStreak.fail()
				s.setStartBackoff(err)
			default:
				s.setStartBackoff(err)
			}
			return err
		}
	} else if runnable, ok := As[Runnable](s.ToolSet); ok {
		s.attempted = true
		s.run = startToolsetRun(ctx, runnable)
	}

	// Successful start: clear streaks and backoff so any future failure is
	// reported as fresh. This is the recovery path — it is intentionally silent.
	s.started = true
	s.stopErr = nil
	s.recovering = false
	s.startStreak.reset()
	s.recoveryStreak.reset()
	s.resetStartBackoff()
	return nil
}

// Tools lists the underlying toolset's tools and tracks listing-failure
// streaks so callers can de-duplicate warnings via ShouldReportListFailure().
// A successful listing clears the streak so a future failure is reported as
// fresh. Releasing the lifecycle lock on return can settle a pending
// StopIfStarted request, so a call may invoke — and block on — the
// underlying Stop.
func (s *StartableToolSet) Tools(ctx context.Context) ([]Tool, error) {
	watch, ok := ctx.Value(listWatchKey{}).(listWatch)
	// The children of a composite are listed in turn: each has its own limit.
	if _, composite := As[Composite](s.ToolSet); composite || !ok {
		return s.listTools(ctx)
	}

	// The toolsets inside this one share its limit and its report.
	ctx, cancel := context.WithTimeout(context.WithValue(ctx, listWatchKey{}, nil), watch.timeout)
	defer cancel()
	type listing struct {
		tools []Tool
		err   error
	}
	done := make(chan listing, 1)
	go func() {
		ta, err := s.listTools(ctx)
		done <- listing{ta, err}
	}()
	var l listing
	select {
	case l = <-done:
	case <-ctx.Done():
	}
	if l.err == nil {
		l.err = ctx.Err() // too late, even if the toolset did not notice
	}
	if l.err != nil {
		watch.failed(s, l.err)
	}
	return l.tools, l.err
}

type listWatchKey struct{}

type listWatch struct {
	timeout time.Duration
	failed  func(*StartableToolSet, error)
}

// WithListWatch returns a context that limits how long each
// StartableToolSet.Tools call waits, even for a toolset that ignores the
// cancellation. Calls that fail or time out are passed to failed, possibly
// from several goroutines at once.
func WithListWatch(ctx context.Context, timeout time.Duration, failed func(*StartableToolSet, error)) context.Context {
	return context.WithValue(ctx, listWatchKey{}, listWatch{timeout, failed})
}

func (s *StartableToolSet) listTools(ctx context.Context) ([]Tool, error) {
	s.listingMu.Lock()
	if s.disposing {
		s.listingMu.Unlock()
		return nil, errors.New("toolset is disposed")
	}
	if s.listings == 0 {
		s.listingsDone = make(chan struct{})
	}
	s.listings++
	s.listingMu.Unlock()
	defer func() {
		s.listingMu.Lock()
		defer s.listingMu.Unlock()
		s.listings--
		if s.listings == 0 {
			close(s.listingsDone)
		}
	}()

	ta, err := s.ToolSet.Tools(ctx)

	s.mu.Lock()
	defer s.unlock()
	// Listing may create resources even after an earlier Stop.
	s.stopped = false
	if err != nil {
		s.listStreak.fail()
		return nil, err
	}

	s.listStreak.reset()
	return ta, nil
}

// CanRestart reports whether the wrapped toolset supports an explicit restart.
// Callers must use Restart on this wrapper so the lifecycle latch, failure
// streaks, and retry gate stay synchronized with the underlying toolset.
func (s *StartableToolSet) CanRestart() bool {
	_, ok := s.restartFunc()
	return ok
}

// restartFunc must not discover capabilities past another lifecycle owner.
func (s *StartableToolSet) restartFunc() (func(context.Context) error, bool) {
	if _, startable := As[Startable](s.ToolSet); !startable {
		if _, runnable := As[Runnable](s.ToolSet); runnable {
			return nil, false
		}
	}
	for ts := s.ToolSet; ts != nil; {
		if owner, ok := ts.(*StartableToolSet); ok {
			return owner.RestartIfSupported, owner.CanRestart()
		}
		if restarter, ok := ts.(Restartable); ok {
			return restarter.Restart, true
		}
		unwrapper, ok := ts.(Unwrapper)
		if !ok {
			break
		}
		ts = unwrapper.Unwrap()
	}
	return nil, false
}

// RestartIfSupported restarts the underlying toolset under the canonical
// lifecycle lock. It bypasses the retry gate because an explicit operator
// action must run immediately, then synchronizes all wrapper-owned state.
func (s *StartableToolSet) RestartIfSupported(ctx context.Context) error {
	s.mu.Lock()
	defer s.unlock()
	if s.disposalRequested() {
		return errors.New("toolset is disposed")
	}
	s.stopped = false

	restart, ok := s.restartFunc()
	if !ok {
		return errors.New("toolset does not support restart")
	}

	wasStarted := s.started
	s.attempted = true
	s.started = false
	if err := restart(ctx); err != nil {
		s.recovering = wasStarted || s.recovering
		s.startStreak.fail()
		if wasStarted {
			s.recoveryStreak.fail()
		}
		s.setStartBackoff(err)
		return err
	}

	s.started = true
	s.stopErr = nil
	s.recovering = false
	s.startStreak.reset()
	s.listStreak.reset()
	s.recoveryStreak.reset()
	s.resetStartBackoff()
	return nil
}

// Stop stops and joins the toolset and resets
// the started flag so that a subsequent Start will re-initialize.
func (s *StartableToolSet) Stop(ctx context.Context) error {
	s.mu.Lock()
	defer s.unlock()
	return s.stopLocked(ctx)
}

// StopIfStarted stops the toolset only when it has been started, waiting —
// bounded by ctx — for an in-flight lifecycle operation to settle first.
// It is the shutdown-path variant of Stop:
//
//   - When an in-flight Start settles before ctx is done, check-then-stop
//     runs atomically under the lifecycle lock: a start that completes in
//     time is stopped, never leaked, and a never-started toolset is left
//     untouched.
//   - When ctx ends first (a wedged Start ignoring cancellation, #4001), it
//     returns ctx.Err() without blocking further. The published request
//     stays pending and is consumed by the current lock holder's release
//     handshake (see unlock), which stops the toolset when that holder
//     leaves it started — so a start that settles after the deadline is
//     still reaped, and a later deliberate start is never affected.
func (s *StartableToolSet) StopIfStarted(ctx context.Context) error {
	// Publish the request before waiting so it cannot be lost to a holder
	// that releases the lock only after the deadline below.
	s.stopRequestMu.Lock()
	s.stopRequested = true
	s.stopRequestCtx = ctx
	s.stopRequestMu.Unlock()

	if err := s.mu.LockContext(ctx); err != nil {
		return err
	}
	defer s.unlock()

	// Claim the request — ours, or a concurrent caller's; one stop settles
	// both — so it cannot linger past this shutdown.
	s.stopRequestMu.Lock()
	s.stopRequested = false
	s.stopRequestCtx = nil
	s.stopRequestMu.Unlock()

	if !s.started && s.run == nil {
		return s.stopErr
	}
	return s.stopLocked(ctx)
}

// stopLocked implements the stop sequence shared by Stop, StopIfStarted and
// the unlock release handshake; s.mu must be held.
func (s *StartableToolSet) stopLocked(ctx context.Context) error {
	if s.disposed {
		return s.disposeErr
	}
	s.stopped = true
	s.started = false
	s.attempted = false
	s.recovering = false
	s.startStreak.reset()
	s.listStreak.reset()
	s.recoveryStreak.reset()
	s.resetStartBackoff()
	s.stopErr = nil
	if s.run != nil {
		s.run.stop()
		s.run = nil
	} else if startable, ok := As[Startable](s.ToolSet); ok {
		s.stopErr = startable.Stop(ctx)
	}
	return s.stopErr
}

// unlock releases the lifecycle lock after a handshake that settles any
// pending StopIfStarted request — no matter whether this holder was Start,
// Tools, a reporter or Stop: while still holding mu it consumes the request
// and, when the toolset is started, stops it. The requester may have timed
// out and returned long ago, so the stop runs under context.WithoutCancel
// of the request ctx. Failures are retained for waiting shutdown callers and
// logged for callers that already timed out. It reports whether
// any request was settled, so non-blocking probes (TryIsStarted, TryState)
// can avoid reporting a started toolset this very release just reaped.
//
// Each round settles one request; the lock is released by the round that
// finds none. Re-checking after a stop keeps stopRequestMu holds brief
// (never across stopLocked) while still consuming a request published
// during that stop, whose publisher may have timed out behind it.
func (s *StartableToolSet) unlock() (settled bool) {
	for !s.settleStopRequestAndRelease() {
		settled = true
	}
	return settled
}

// settleStopRequestAndRelease performs one round of the unlock handshake:
// when no stop request is pending it releases the lifecycle lock and reports
// true; otherwise it consumes the request, stops a started toolset on the
// requester's behalf, and reports false so unlock checks again.
func (s *StartableToolSet) settleStopRequestAndRelease() bool {
	s.stopRequestMu.Lock()
	if !s.stopRequested {
		// Releasing mu before stopRequestMu closes the publish/consume
		// race: a request published after this check finds mu free, so the
		// requester's own LockContext — or the next holder's unlock —
		// settles it.
		s.mu.Unlock()
		s.stopRequestMu.Unlock()
		return true
	}
	s.stopRequested = false
	ctx := context.WithoutCancel(s.stopRequestCtx)
	s.stopRequestCtx = nil
	s.stopRequestMu.Unlock()
	if s.started || s.run != nil {
		if err := s.stopLocked(ctx); err != nil {
			slog.WarnContext(ctx, "Failed to stop toolset for a pending shutdown request", "toolset", DescribeToolSet(s), "error", err)
		}
	}
	return false
}

// ShouldReportFailure returns true exactly once per failure streak — after
// the first failed Start() and before the streak ends (a successful
// Start() or Stop()). Subsequent calls return false until a new streak
// begins. Calling it when no failure is pending always returns false.
func (s *StartableToolSet) ShouldReportFailure() bool {
	s.mu.Lock()
	defer s.unlock()
	return s.startStreak.shouldReport()
}

// ShouldReportListFailure returns true exactly once per Tools() listing-failure
// streak — after the first failed listing and before the streak ends (a
// successful Tools() or Stop()). Subsequent calls return false until a new
// streak begins. Calling it when no failure is pending always returns false.
func (s *StartableToolSet) ShouldReportListFailure() bool {
	s.mu.Lock()
	defer s.unlock()
	return s.listStreak.shouldReport()
}

// ShouldReportRecoveryFailure returns true exactly once per recovery-failure
// streak — when a toolset that was previously started and working fails to
// restart (e.g. because the server revoked the OAuth token in the background).
//
// Unlike ShouldReportFailure (which fires for both initial and recovery
// failures), this method fires only for recovery failures so callers can
// emit a targeted "needs re-authentication" notice instead of a generic
// "start failed" one. Returns false for initial-startup auth deferral
// (those are silent pending prompts and the dialog appears naturally on
// the first interactive turn).
func (s *StartableToolSet) ShouldReportRecoveryFailure() bool {
	s.mu.Lock()
	defer s.unlock()
	return s.recoveryStreak.shouldReport()
}

// Unwrap returns the underlying ToolSet.
func (s *StartableToolSet) Unwrap() ToolSet {
	return s.ToolSet
}

// Unwrapper is implemented by toolset wrappers that decorate another ToolSet.
// This allows As to walk the wrapper chain and find inner capabilities.
type Unwrapper interface {
	Unwrap() ToolSet
}

// As performs a type assertion on a ToolSet, walking the wrapper chain if needed.
// It checks the outermost toolset first, then recursively unwraps through any
// Unwrapper implementations (including StartableToolSet and decorator wrappers)
// until it finds a match or reaches the end of the chain.
//
// Example:
//
//	if pp, ok := tools.As[tools.PromptProvider](toolset); ok {
//	    prompts, _ := pp.ListPrompts(ctx)
//	}
func As[T any](ts ToolSet) (T, bool) {
	for ts != nil {
		if result, ok := ts.(T); ok {
			return result, true
		}
		if u, ok := ts.(Unwrapper); ok {
			ts = u.Unwrap()
		} else {
			break
		}
	}
	var zero T
	return zero, false
}
