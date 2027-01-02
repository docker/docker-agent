package server

import (
	"context"

	"github.com/docker/docker-agent/pkg/api"
	"github.com/docker/docker-agent/pkg/concurrent"
	"github.com/docker/docker-agent/pkg/runtime"
)

// FollowUpInjector delivers a follow-up or idle recall message to the
// session's owner as if a user had submitted it, starting a real turn.
// Registered by the attached control plane via
// [SessionManager.RegisterFollowUpInjector].
type FollowUpInjector func(ctx context.Context, content string)

// RecallInjector delivers a background recall message to the session's owner
// and returns an error if the owner cannot accept it (e.g. its recall backlog
// is full) so the caller can retry later. Registered via
// [SessionManager.RegisterRecallInjector].
type RecallInjector func(ctx context.Context, content string) error

// turnInputRouter owns per-session follow-up/recall injectors, follow-up
// idempotency caches, and steer/follow-up/recall dispatch.
type turnInputRouter struct {
	injectors       *concurrent.Map[string, FollowUpInjector]
	recallInjectors *concurrent.Map[string, RecallInjector]
	idempotencyKeys *concurrent.Map[string, *idempotencyCache]
}

func newTurnInputRouter() *turnInputRouter {
	return &turnInputRouter{
		injectors:       concurrent.NewMap[string, FollowUpInjector](),
		recallInjectors: concurrent.NewMap[string, RecallInjector](),
		idempotencyKeys: concurrent.NewMap[string, *idempotencyCache](),
	}
}

func (r *turnInputRouter) RegisterInjector(sessionID string, fn FollowUpInjector) {
	if r == nil {
		return
	}
	if fn == nil {
		r.injectors.Delete(sessionID)
		return
	}
	r.injectors.Store(sessionID, fn)
}

func (r *turnInputRouter) RegisterRecallInjector(sessionID string, fn RecallInjector) {
	if r == nil {
		return
	}
	if fn == nil {
		r.recallInjectors.Delete(sessionID)
		return
	}
	r.recallInjectors.Store(sessionID, fn)
}

// Drop removes all injectors and idempotency state for sessionID.
func (r *turnInputRouter) Drop(sessionID string) {
	if r == nil {
		return
	}
	r.injectors.Delete(sessionID)
	r.recallInjectors.Delete(sessionID)
	r.idempotencyKeys.Delete(sessionID)
}

func (r *turnInputRouter) Steer(ctx context.Context, rt *activeRuntimes, messages []api.Message) error {
	if rt == nil || rt.state.isClosing() {
		return ErrSessionNotRunning
	}

	for _, msg := range messages {
		if err := rt.runtime.Steer(ctx, runtime.QueuedMessage{
			Content:      msg.Content,
			MultiContent: msg.MultiContent,
		}); err != nil {
			return err
		}
	}

	return nil
}

func (r *turnInputRouter) FollowUp(ctx context.Context, sessionID string, rt *activeRuntimes, isStreaming func() bool, messages []api.Message, idempotencyKey string) (streaming, duplicate bool, err error) {
	if rt == nil || rt.state.isClosing() {
		return false, false, ErrSessionNotRunning
	}

	if idempotencyKey != "" {
		cache, _ := r.idempotencyKeys.LoadOrStore(sessionID, newIdempotencyCache(defaultIdempotencyCapacity))
		if cache.reserve(idempotencyKey) {
			return false, true, nil
		}
		// Roll back on error so a failed request remains retryable.
		defer func() {
			if err != nil {
				cache.release(idempotencyKey)
			}
		}()
	}

	// Attached session: hand the follow-up to its owner so a real turn starts
	// and events reach all subscribers.
	if inject, ok := r.injectors.Load(sessionID); ok {
		for _, msg := range messages {
			inject(ctx, msg.Content)
		}
		return true, false, nil
	}

	for _, msg := range messages {
		if err := rt.runtime.FollowUp(ctx, runtime.QueuedMessage{
			Content:      msg.Content,
			MultiContent: msg.MultiContent,
		}); err != nil {
			return false, false, err
		}
	}

	if isStreaming != nil {
		streaming = isStreaming()
	}

	return streaming, false, nil
}

func (r *turnInputRouter) Recall(ctx context.Context, sessionID string, msg runtime.QueuedMessage, fallback func(context.Context, runtime.QueuedMessage) error) error {
	if inject, ok := r.recallInjectors.Load(sessionID); ok {
		return inject(runtime.WithRecall(ctx, msg.Recall), msg.Content)
	}
	if inject, ok := r.injectors.Load(sessionID); ok {
		inject(runtime.WithRecall(ctx, msg.Recall), msg.Content)
		return nil
	}
	if fallback == nil {
		return ErrSessionNotRunning
	}
	return fallback(ctx, msg)
}
