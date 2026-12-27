package sessiontitle

import (
	"context"
	"log/slog"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/session"
)

type refiner interface {
	SupportsRefinement() bool
	Refine(ctx context.Context, sessionID, title string, messages []chat.Message) (string, bool, error)
}

type autoGenerator interface {
	GenerateAuto(ctx context.Context, sessionID string, messages []string) (string, error)
}

// Attempt captures the title and conversation used by a background job.
type Attempt struct {
	Start    session.TitleState
	generate func(context.Context) (string, error)
}

// Source generates titles from user messages.
type Source interface {
	Generate(ctx context.Context, sessionID string, messages []string) (string, error)
}

// Prepare snapshots the conversation only when a title is eligible.
func Prepare(sess *session.Session, gen Source) *Attempt {
	if gen == nil || gen == (*Generator)(nil) {
		return nil
	}
	state := sess.TitleState()
	ref, ok := gen.(refiner)
	turn := state.AutoTitleTurn(ok && ref.SupportsRefinement())
	if turn == 0 {
		return nil
	}
	messages, turns := sess.TitleConversationMessages()
	if turns < turn {
		return nil
	}
	if state.Source == session.TitleSourceAuto {
		return &Attempt{state, func(ctx context.Context) (string, error) {
			title, changed, err := ref.Refine(ctx, sess.ID, state.Title, messages)
			if !changed {
				title = state.Title
			}
			return title, err
		}}
	}
	generate := gen.Generate
	if auto, ok := gen.(autoGenerator); ok {
		generate = auto.GenerateAuto
	}
	return &Attempt{state, func(ctx context.Context) (string, error) {
		return generate(ctx, sess.ID, BuildInitialMessages(messages))
	}}
}

// Generate spends the attempt before provider I/O. The caller checks job
// ownership again before saving the result.
func (a *Attempt) Generate(ctx context.Context, sess *session.Session, store session.Store) (session.TitleState, string) {
	claim, ok := a.claim(ctx, sess, store)
	if !ok {
		return session.TitleState{}, ""
	}
	return claim, a.generateTitle(ctx, sess)
}

func (a *Attempt) claim(ctx context.Context, sess *session.Session, store session.Store) (session.TitleState, bool) {
	claim, ok, err := sess.ClaimAutoTitle(ctx, store, a.Start)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to claim title attempt", "session_id", sess.ID, "error", err)
	}
	if !ok || ctx.Err() != nil {
		return session.TitleState{}, false
	}
	return claim, true
}

func (a *Attempt) generateTitle(ctx context.Context, sess *session.Session) string {
	title, err := a.generate(ctx)
	if err != nil {
		if ctx.Err() == nil {
			slog.ErrorContext(ctx, "Failed to generate session title", "session_id", sess.ID, "error", err)
		}
		return ""
	}
	return title
}
