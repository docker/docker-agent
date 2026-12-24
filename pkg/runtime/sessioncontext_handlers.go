package runtime

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tools"
	"github.com/docker/docker-agent/pkg/tools/builtin/sessioncontext"
)

// previousSessions leaves the running session out of a store, so that
// list_sessions and references such as "-1" agree.
type previousSessions struct {
	session.Store

	currentID string
}

func (p previousSessions) GetSessionSummaries(ctx context.Context) ([]session.Summary, error) {
	summaries, err := p.Store.GetSessionSummaries(ctx)
	return slices.DeleteFunc(summaries, func(s session.Summary) bool { return s.ID == p.currentID }), err
}

func (r *LocalRuntime) handleListSessions(ctx context.Context, sess *session.Session, toolCall tools.ToolCall, _ EventSink, _ tools.Runtime) (*tools.ToolCallResult, error) {
	if r.sessionStore == nil {
		return tools.ResultError("session history is not available in this runtime"), nil
	}

	var args sessioncontext.ListSessionsArgs
	if strings.TrimSpace(toolCall.Function.Arguments) != "" {
		if err := tools.UnmarshalToolArguments(ctx, toolCall, &args); err != nil {
			return nil, fmt.Errorf("invalid arguments: %w", err)
		}
	}

	summaries, err := previousSessions{r.sessionStore, sess.ID}.GetSessionSummaries(ctx)
	if err != nil {
		return nil, fmt.Errorf("listing sessions: %w", err)
	}

	limit := sessioncontext.ClampLimit(args.Limit)
	infos := make([]sessioncontext.SessionInfo, 0, limit)
	for _, s := range summaries {
		infos = append(infos, sessioncontext.SessionInfo{
			ID:          s.ID,
			Title:       s.Title,
			CreatedAt:   s.CreatedAt.Format(time.RFC3339),
			NumMessages: s.NumMessages,
			Starred:     s.Starred,
		})
		if len(infos) >= limit {
			break
		}
	}

	return tools.ResultJSON(infos), nil
}

func (r *LocalRuntime) handleReadSession(ctx context.Context, sess *session.Session, toolCall tools.ToolCall, _ EventSink, _ tools.Runtime) (*tools.ToolCallResult, error) {
	if r.sessionStore == nil {
		return tools.ResultError("session history is not available in this runtime"), nil
	}

	var args sessioncontext.ReadSessionArgs
	if err := tools.UnmarshalToolArguments(ctx, toolCall, &args); err != nil {
		return nil, fmt.Errorf("invalid arguments: %w", err)
	}
	ref := strings.TrimSpace(args.SessionID)
	if ref == "" {
		return tools.ResultError("session_id must not be empty"), nil
	}

	id, err := session.ResolveSessionID(ctx, previousSessions{r.sessionStore, sess.ID}, ref)
	if err != nil {
		return tools.ResultError(fmt.Sprintf("cannot resolve session %q: %v", ref, err)), nil
	}
	if id == sess.ID {
		return tools.ResultError("cannot read the current session; reference a different one"), nil
	}

	target, err := r.sessionStore.GetSession(ctx, id)
	if errors.Is(err, session.ErrNotFound) {
		return tools.ResultError(fmt.Sprintf("session %q not found", id)), nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading session %q: %w", id, err)
	}

	messages := target.GetAllConversationMessages()
	msgs := make([]chat.Message, len(messages))
	for i := range messages {
		msgs[i] = messages[i].Message
	}

	transcript := sessioncontext.RenderTranscript(sessioncontext.Header{
		ID:          target.ID,
		Title:       target.Title,
		CreatedAt:   target.CreatedAt,
		NumMessages: len(msgs),
	}, msgs, sessioncontext.DefaultMaxChars)

	return tools.ResultSuccess(transcript), nil
}
