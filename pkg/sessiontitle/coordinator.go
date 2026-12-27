package sessiontitle

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"

	"github.com/docker/docker-agent/pkg/session"
)

// ErrTitleGenerating is returned when a manual title regeneration is requested
// while another manual title job is already in flight for the session.
var ErrTitleGenerating = errors.New("title generation in progress, please wait")

// Hooks customizes persistence, staleness checks, spinner-clear waiting, and
// event publication for a Coordinator job. None of the callbacks are invoked
// while Coordinator's internal mutex is held.
type Hooks struct {
	// Owner optionally scopes the job to an arbitrary comparable token (such as
	// a runtime attachment pointer). Jobs with different owners for the same
	// session ID do not block one another, and owner-scoped queries/cancels
	// (HasSpinnerForOwner, CancelOwner) target only that owner's job.
	Owner any

	// OnStart runs synchronously after the job is registered and before the
	// background goroutine starts.
	OnStart func()

	// RefinementHooks, when non-nil, builds fresh hooks for a refinement job
	// chained after an automatic title commits. If nil, the current hooks are
	// reused.
	RefinementHooks func() Hooks

	// Persist wraps saving a non-empty generated title and committing it.
	// save persists to the session/store and reports whether a new title
	// version was applied. When committed, Persist must invoke
	// onCommitted(state), which retires the job before calling OnTitle.
	// When uncommitted, Persist may invoke onFailed to retire the job
	// immediately under the caller's lock; onFailed returns true if the
	// caller should clear a spinner (job was current, showed a spinner, and
	// the title version did not advance). Returning false aborts any
	// subsequent spinner clear or refinement chaining.
	// Callers supplying Persist must coordinate StartManual and Cancel/CancelOwner
	// with their own transaction boundary so a superseded or cancelled save
	// cannot commit after a new manual version snapshot or suppress OnTitle for
	// an already-persisted write. If nil, the coordinator serializes save and
	// retirement against StartManual, Cancel, and CancelOwner.
	Persist func(ctx context.Context, save func() (session.TitleState, bool, error), onCommitted func(session.TitleState), onFailed func() bool) bool

	// WaitClear, when non-nil, blocks before clearing a spinner for a job
	// that did not commit a new title. Returning false aborts the clear.
	WaitClear func(ctx context.Context) bool

	// Clear, when non-nil, wraps the spinner-clear check/lock and invokes
	// doClear(), which verifies the title version has not advanced and retires
	// the job before calling OnClear. doClear returns true if the job was
	// retired. If nil, clears when sess.TitleState().Version matches the
	// version recorded when the job started.
	Clear func(ctx context.Context, doClear func() bool)

	// OnTitle is invoked after the job is retired when a new title version
	// was committed.
	OnTitle func(ctx context.Context, state session.TitleState)

	// OnClear is invoked after the job is retired when a spinner-showing job
	// finishes without committing a new title version.
	OnClear func(ctx context.Context)
}

type jobKey struct {
	sessionID string
	owner     any
}

type titleJob struct {
	cancel   context.CancelFunc
	showSpin bool
	manual   bool
	version  int64
}

// Coordinator tracks per-session title generation jobs and runs automatic,
// refinement, and manual regeneration workflows. The zero value is ready to use.
type Coordinator struct {
	persistMu sync.Mutex // Serializes auto-title claims and default save+retire with StartManual and Cancel/CancelOwner
	mu        sync.Mutex
	jobs      map[jobKey]*titleJob
}

// HasSpinner reports whether a spinner-showing title job with a nil owner is
// currently active for sessionID.
func (c *Coordinator) HasSpinner(sessionID string) bool {
	return c.HasSpinnerForOwner(sessionID, nil)
}

// HasSpinnerForOwner reports whether a spinner-showing title job scoped to
// (sessionID, owner) is currently active.
func (c *Coordinator) HasSpinnerForOwner(sessionID string, owner any) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	job := c.jobs[jobKey{sessionID: sessionID, owner: owner}]
	return job != nil && job.showSpin
}

// Cancel cancels and removes all active title jobs for sessionID across all
// owners.
func (c *Coordinator) Cancel(sessionID string) {
	c.persistMu.Lock()
	c.mu.Lock()
	var cancelled []*titleJob
	for key, job := range c.jobs {
		if key.sessionID == sessionID {
			delete(c.jobs, key)
			cancelled = append(cancelled, job)
		}
	}
	c.mu.Unlock()
	c.persistMu.Unlock()
	for _, job := range cancelled {
		job.cancel()
	}
}

// CancelOwner cancels and removes an active title job scoped to
// (sessionID, owner).
func (c *Coordinator) CancelOwner(sessionID string, owner any) {
	key := jobKey{sessionID: sessionID, owner: owner}
	c.persistMu.Lock()
	c.mu.Lock()
	job := c.jobs[key]
	if job == nil {
		c.mu.Unlock()
		c.persistMu.Unlock()
		return
	}
	delete(c.jobs, key)
	c.mu.Unlock()
	c.persistMu.Unlock()
	job.cancel()
}

// StartAuto starts an eligible automatic title generation or refinement job.
// It returns true if a background job was started.
func (c *Coordinator) StartAuto(ctx context.Context, sess *session.Session, gen Source, store session.Store, hooks Hooks) bool {
	if sess == nil {
		return false
	}
	attempt := Prepare(sess, gen)
	if attempt == nil {
		return false
	}
	key := jobKey{sessionID: sess.ID, owner: hooks.Owner}
	jobCtx, job := c.start(ctx, key, attempt.Start.Version, attempt.Start.Source == session.TitleSourceUnset, false)
	if job == nil {
		return false
	}
	if hooks.OnStart != nil {
		hooks.OnStart()
	}
	go c.runJob(jobCtx, key, sess, gen, store, job, attempt, nil, hooks)
	return true
}

// StartRefinement starts an automatic refinement job when the session currently
// has an automatically generated title eligible for refinement.
func (c *Coordinator) StartRefinement(ctx context.Context, sess *session.Session, gen Source, store session.Store, hooks Hooks) bool {
	if sess == nil || sess.TitleState().Source != session.TitleSourceAuto {
		return false
	}
	return c.StartAuto(ctx, sess, gen, store, hooks)
}

// StartManual starts a manual title regeneration job. It supersedes any
// in-flight automatic job, but returns ErrTitleGenerating if another manual
// job is already running for the session.
func (c *Coordinator) StartManual(ctx context.Context, sess *session.Session, gen Source, store session.Store, hooks Hooks) error {
	if sess == nil {
		return errors.New("no active session")
	}
	if gen == nil || gen == (*Generator)(nil) {
		return errors.New("title regeneration not available")
	}
	key := jobKey{sessionID: sess.ID, owner: hooks.Owner}
	c.persistMu.Lock()
	jobCtx, job := c.start(ctx, key, sess.TitleState().Version, true, true)
	c.persistMu.Unlock()
	if job == nil {
		return ErrTitleGenerating
	}
	conversation, _ := sess.TitleConversationMessages()
	if hooks.OnStart != nil {
		hooks.OnStart()
	}
	go c.runJob(jobCtx, key, sess, gen, store, job, nil, BuildInitialMessages(conversation), hooks)
	return nil
}

func (c *Coordinator) start(ctx context.Context, key jobKey, version int64, showSpin, manual bool) (context.Context, *titleJob) {
	c.mu.Lock()
	var prev *titleJob
	if existing := c.jobs[key]; existing != nil {
		if !manual || existing.manual {
			c.mu.Unlock()
			return nil, nil
		}
		prev = existing
	}
	if c.jobs == nil {
		c.jobs = make(map[jobKey]*titleJob)
	}
	jobCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	job := &titleJob{
		cancel:   cancel,
		showSpin: showSpin,
		manual:   manual,
		version:  version,
	}
	c.jobs[key] = job
	c.mu.Unlock()

	if prev != nil {
		prev.cancel()
	}
	return jobCtx, job
}

func (c *Coordinator) isCurrent(key jobKey, job *titleJob) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.jobs[key] == job
}

func (c *Coordinator) retire(key jobKey, job *titleJob) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.jobs[key] != job {
		return false
	}
	delete(c.jobs, key)
	return true
}

func (c *Coordinator) runJob(
	ctx context.Context,
	key jobKey,
	sess *session.Session,
	gen Source,
	store session.Store,
	job *titleJob,
	attempt *Attempt,
	manualMessages []string,
	hooks Hooks,
) {
	defer job.cancel()
	defer c.retire(key, job)

	var (
		claim      session.TitleState
		title      string
		minVersion = job.version
	)
	if job.manual {
		if !c.isCurrent(key, job) {
			return
		}
		var err error
		title, err = gen.Generate(ctx, sess.ID, manualMessages)
		if err != nil {
			if ctx.Err() == nil {
				slog.ErrorContext(ctx, "Failed to regenerate session title", "session_id", sess.ID, "error", err)
			}
			title = ""
		}
	} else {
		var claimed bool
		c.persistMu.Lock()
		if c.isCurrent(key, job) && ctx.Err() == nil {
			claim, claimed = attempt.claim(ctx, sess, store)
		}
		c.persistMu.Unlock()
		if claimed {
			if !c.isCurrent(key, job) {
				return
			}
			minVersion = claim.Version
			title = attempt.generateTitle(ctx, sess)
		}
	}

	if !c.isCurrent(key, job) {
		return
	}

	committed := false
	proceed := true
	if strings.TrimSpace(title) != "" {
		save := func() (session.TitleState, bool, error) {
			if !c.isCurrent(key, job) {
				return session.TitleState{}, false, nil
			}
			var (
				state   session.TitleState
				applied bool
				err     error
			)
			if job.manual {
				state, applied, err = sess.SaveManualTitle(ctx, store, title, job.version)
			} else {
				state, applied, err = sess.SaveAutoTitle(ctx, store, claim, title)
			}
			return state, applied && state.Version > minVersion, err
		}
		onCommitted := func(state session.TitleState) {
			if !c.retire(key, job) {
				return
			}
			committed = true
			if hooks.OnTitle != nil {
				hooks.OnTitle(ctx, state)
			}
		}
		onFailed := func() bool {
			if !c.retire(key, job) {
				return false
			}
			return job.showSpin && sess.TitleState().Version == job.version
		}
		if hooks.Persist != nil {
			proceed = hooks.Persist(ctx, save, onCommitted, onFailed)
		} else {
			state, retired, err := func() (session.TitleState, bool, error) {
				c.persistMu.Lock()
				defer c.persistMu.Unlock()
				state, ok, err := save()
				if !ok {
					return state, false, err
				}
				return state, c.retire(key, job), err
			}()
			if err != nil {
				slog.ErrorContext(ctx, "Failed to persist session title", "session_id", sess.ID, "error", err)
			}
			if retired {
				committed = true
				if hooks.OnTitle != nil {
					hooks.OnTitle(ctx, state)
				}
			}
		}
	}

	if committed {
		if proceed && !job.manual {
			// The refinement turn may have arrived while this job ran.
			nextHooks := hooks
			if hooks.RefinementHooks != nil {
				nextHooks = hooks.RefinementHooks()
			}
			c.StartRefinement(ctx, sess, gen, store, nextHooks)
		}
		return
	}

	if !proceed || !job.showSpin {
		return
	}
	if hooks.WaitClear != nil && !hooks.WaitClear(ctx) {
		return
	}

	clearSpinner := func() bool {
		if !c.retire(key, job) {
			return false
		}
		if sess.TitleState().Version != job.version {
			return false
		}
		if hooks.OnClear != nil {
			hooks.OnClear(ctx)
		}
		return true
	}
	if hooks.Clear != nil {
		hooks.Clear(ctx, clearSpinner)
		return
	}
	clearSpinner()
}
