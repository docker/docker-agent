package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"

	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/sessiontitle"
)

// ErrTitleGenerating is returned when attempting to set a title while generation is in progress.
var ErrTitleGenerating = sessiontitle.ErrTitleGenerating

// titlePersistenceGuard is optionally implemented by a streamGuard backed by a
// SessionManager attachment. PersistIfLive runs persist serialized with
// session deletion, and not at all once the session has been deleted or the
// attachment detached.
type titlePersistenceGuard interface {
	PersistIfLive(persist func() error, committed func(*session.Session)) (bool, error)
}

func (a *App) persistGeneratedTitle(guard sync.Locker, persist func() (session.TitleState, bool, error)) (session.TitleState, bool, error) {
	var state session.TitleState
	var applied bool
	if g, ok := guard.(titlePersistenceGuard); ok {
		persisted, err := g.PersistIfLive(
			func() error {
				var persistErr error
				state, applied, persistErr = persist()
				return persistErr
			},
			func(s *session.Session) {
				if applied {
					s.MergeTitleState(state)
				}
			},
		)
		if !persisted {
			return session.TitleState{}, false, nil
		}
		return state, applied, err
	}
	return persist()
}

// UpdateSessionTitle updates the current session's title and persists it.
// It works with both local and remote runtimes, and supersedes any in-flight
// automatic title job once persistence succeeds.
func (a *App) UpdateSessionTitle(ctx context.Context, title string) error {
	if a.session == nil {
		return errors.New("no active session")
	}
	sess := a.session

	// Persist BEFORE cancelling any in-flight job so a failed save never strands
	// a running initial title spinner without a completion event.
	a.titleCommitMu.Lock()
	if err := a.runtime.UpdateSessionTitle(ctx, sess, title); err != nil {
		a.titleCommitMu.Unlock()
		return fmt.Errorf("failed to update session title: %w", err)
	}
	a.titleJobs.Cancel(sess.ID)
	st := sess.TitleState()
	a.titleCommitMu.Unlock()
	a.sendEvent(ctx, runtime.SessionTitleVersioned(sess.ID, st.Title, st.Version, st.Source))
	return nil
}

// IsTitleGenerating returns true if a visible title generation job is running
// for the current session.
func (a *App) IsTitleGenerating() bool {
	if a.session == nil {
		return false
	}
	return a.titleJobs.HasSpinner(a.session.ID)
}

func (a *App) maybeStartAutoTitle(ctx context.Context, sess *session.Session) {
	if a.titleGen == nil {
		return
	}
	a.titleCommitMu.Lock()
	defer a.titleCommitMu.Unlock()
	a.titleJobs.StartAuto(ctx, sess, a.titleGen, a.SessionStore(), a.titleHooks(sess, a.streams.currentStreamGuard()))
}

// maybeRefineTitle catches the refinement turn when steer or follow-up messages
// reached it mid-stream, or when the initial title job was still running.
func (a *App) maybeRefineTitle(ctx context.Context, sess *session.Session) {
	if a.titleGen == nil {
		return
	}
	a.titleCommitMu.Lock()
	defer a.titleCommitMu.Unlock()
	a.titleJobs.StartRefinement(ctx, sess, a.titleGen, a.SessionStore(), a.titleHooks(sess, a.streams.currentStreamGuard()))
}

// RegenerateSessionTitle supersedes automatic generation but never another manual request.
func (a *App) RegenerateSessionTitle(ctx context.Context) error {
	sess := a.session
	if sess == nil {
		return errors.New("no active session")
	}
	if a.titleGen == nil {
		return errors.New("title regeneration not available")
	}
	// Stamp the job so a result landing after the session is replaced is discarded.
	ctx = a.events.ensureEventContext(ctx)
	return a.titleJobs.StartManual(ctx, sess, a.titleGen, a.SessionStore(), a.titleHooks(sess, a.streams.currentStreamGuard()))
}

func (a *App) titleHooks(sess *session.Session, guard sync.Locker) sessiontitle.Hooks {
	return sessiontitle.Hooks{
		RefinementHooks: func() sessiontitle.Hooks {
			return a.titleHooks(sess, a.streams.currentStreamGuard())
		},
		SyncManual: func(fn func()) {
			a.titleCommitMu.Lock()
			defer a.titleCommitMu.Unlock()
			fn()
		},
		Persist: func(ctx context.Context, save func() (session.TitleState, bool, error), onCommitted func(session.TitleState) bool, onFailed func() (session.TitleState, bool)) bool {
			a.titleCommitMu.Lock()
			state, applied, err := a.persistGeneratedTitle(guard, save)
			var (
				committed    bool
				clearSpinner bool
				fallback     session.TitleState
			)
			if applied {
				committed = onCommitted(state)
			} else {
				fallback, clearSpinner = onFailed()
			}
			a.titleCommitMu.Unlock()

			if err != nil {
				slog.ErrorContext(ctx, "Failed to persist title", "session_id", sess.ID, "error", err)
			}
			if committed {
				a.sendEvent(ctx, runtime.SessionTitleVersioned(sess.ID, state.Title, state.Version, state.Source))
				return true
			}
			if clearSpinner {
				a.sendTitleClearOrFallback(ctx, sess.ID, fallback)
			}
			return false
		},
		Clear: func(ctx context.Context, doClear func() (session.TitleState, bool)) {
			a.titleCommitMu.Lock()
			fallback, cleared := doClear()
			a.titleCommitMu.Unlock()
			if cleared {
				a.sendTitleClearOrFallback(ctx, sess.ID, fallback)
			}
		},
	}
}

func (a *App) sendTitleClearOrFallback(ctx context.Context, sessionID string, fallback session.TitleState) {
	if fallback.Title != "" {
		a.sendEvent(ctx, runtime.SessionTitleVersioned(sessionID, fallback.Title, fallback.Version, fallback.Source))
		return
	}
	a.sendEvent(ctx, runtime.SessionTitle(sessionID, ""))
}
