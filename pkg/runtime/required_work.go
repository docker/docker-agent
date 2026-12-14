package runtime

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tools"
)

type requiredWorkRegistry struct {
	mu       sync.Mutex
	sessions map[string][]tools.RequiredWork
}

func (r *requiredWorkRegistry) register(ctx context.Context, sessionID string, work tools.RequiredWork) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if work.ID == "" || work.Wait == nil || work.Deadline.IsZero() {
		return errors.New("required work needs an ID, deadline, and wait function")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.sessions == nil {
		r.sessions = make(map[string][]tools.RequiredWork)
	}
	r.sessions[sessionID] = append(r.sessions[sessionID], work)
	return nil
}

func (r *requiredWorkRegistry) take(sessionID string) []tools.RequiredWork {
	r.mu.Lock()
	defer r.mu.Unlock()
	work := r.sessions[sessionID]
	delete(r.sessions, sessionID)
	return work
}

func (r *LocalRuntime) resolveRequiredWork(ctx context.Context, sess *session.Session, events EventSink) (bool, error) {
	work := r.requiredWork.take(sess.ID)
	if len(work) == 0 {
		return false, nil
	}
	var results []string
	for _, item := range work {
		waitCtx, cancel := context.WithDeadline(ctx, item.Deadline)
		output, err := item.Wait(waitCtx)
		cancel()
		if ctx.Err() != nil {
			return true, ctx.Err()
		}
		if err != nil {
			return true, fmt.Errorf("required work %q did not resolve before normal completion: %w", item.ID, err)
		}
		results = append(results, fmt.Sprintf("Required work %s resolved:\n%s", item.ID, output))
	}
	r.addUserMessage(ctx, sess, QueuedMessage{Content: strings.Join(results, "\n\n") + "\nUse these results to finish the requested verification. A failed operation is not a successful verification."}, events)
	return true, nil
}
