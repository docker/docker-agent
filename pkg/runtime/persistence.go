package runtime

import (
	"context"
	"log/slog"
	"strings"
	"time"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/session"
)

// persist writes one change to the transcript of sess to the session store,
// before the change is announced. A failure stops a durable run at its next
// checkpoint. Sub-sessions are skipped: their parent stores them whole once
// they complete.
func (r *LocalRuntime) persist(ctx context.Context, sess *session.Session, what string, write func(context.Context, session.Store) error) {
	if sess.IsSubSession() {
		return
	}
	runRecordFrom(ctx).lose(r.writeStore(ctx, sess.ID, what, write))
}

// persistMetadata is persist for session metadata, which stays best-effort
// even in a durable run.
func (r *LocalRuntime) persistMetadata(ctx context.Context, sess *session.Session, what string, write func(context.Context, session.Store) error) {
	if sess.IsSubSession() {
		return
	}
	_ = r.writeStore(ctx, sess.ID, what, write)
}

// writeStore runs write against the session store and logs a failure. The
// write is bounded but not cancelled with the run, so a stopped run keeps
// what it did.
func (r *LocalRuntime) writeStore(ctx context.Context, sessionID, what string, write func(context.Context, session.Store) error) error {
	if r.sessionStore == nil {
		return nil
	}
	writeCtx, cancel := r.recordContext(ctx)
	defer cancel()
	err := write(writeCtx, r.sessionStore)
	if err != nil {
		slog.WarnContext(ctx, "Failed to persist "+what, "session_id", sessionID, "error", err)
	}
	return err
}

func (r *LocalRuntime) storeMessage(ctx context.Context, sess *session.Session, msg *session.Message) {
	r.persist(ctx, sess, "message", func(ctx context.Context, store session.Store) error {
		_, err := store.AddMessage(ctx, sess.ID, msg)
		return err
	})
}

// storeUsage stores the session's token counts and total cost, live
// sub-sessions included.
func (r *LocalRuntime) storeUsage(ctx context.Context, sess *session.Session) {
	r.persistMetadata(ctx, sess, "token usage", func(ctx context.Context, store session.Store) error {
		input, output := sess.Usage()
		return store.UpdateSessionTokens(ctx, sess.ID, input, output, sess.SyncCost())
	})
}

// storeSubSession links a finished sub-session, with its transcript, under
// its parent.
func (r *LocalRuntime) storeSubSession(ctx context.Context, parentID string, sub *session.Session) {
	runRecordFrom(ctx).lose(r.writeStore(ctx, parentID, "sub-session", func(ctx context.Context, store session.Store) error {
		return store.AddSubSession(ctx, parentID, sub)
	}))
}

// answerDraft is the stored copy of an answer while it streams: one row,
// added with the first chunk, updated with every chunk after it, and replaced
// by the recorded message once the answer completes. A reload or a crash mid
// answer shows what had streamed; an answer cut off stays as far as it got.
// The live session does not hold it: the model is not shown an answer it
// never finished.
//
// A nil draft stores nothing, and [LocalRuntime.storeAnswer] then stores the
// answer as any other message. Sub-sessions and runtimes without a store get
// one.
type answerDraft struct {
	r         *LocalRuntime
	sess      *session.Session
	agentName string
	// messageID is the answer the row holds, and row the row; 0 until the
	// first chunk is stored.
	messageID string
	row       int64
	retryOf   string
	content   strings.Builder
	reasoning strings.Builder
}

func (r *LocalRuntime) newAnswerDraft(sess *session.Session, agentName string) *answerDraft {
	if r.sessionStore == nil || sess.IsSubSession() {
		return nil
	}
	return &answerDraft{r: r, sess: sess, agentName: agentName}
}

// begin starts the draft of the answer messageID. The row of an earlier
// answer keeps what that answer streamed.
func (d *answerDraft) begin(messageID string) {
	if d == nil || d.messageID == messageID {
		return
	}
	d.messageID, d.row = messageID, 0
	d.content.Reset()
	d.reasoning.Reset()
}

func (d *answerDraft) addContent(ctx context.Context, text string) {
	if d == nil || text == "" {
		return
	}
	d.content.WriteString(text)
	d.save(ctx)
}

func (d *answerDraft) addReasoning(ctx context.Context, text string) {
	if d == nil || text == "" {
		return
	}
	d.reasoning.WriteString(text)
	d.save(ctx)
}

// dropReasoning forgets the reasoning streamed so far, which the model that
// produced it handed over.
func (d *answerDraft) dropReasoning(ctx context.Context) {
	if d == nil || d.reasoning.Len() == 0 {
		return
	}
	d.reasoning.Reset()
	d.save(ctx)
}

// save stores the draft. Losing a chunk loses nothing for good: the next one,
// or the recorded answer, stores it all again.
func (d *answerDraft) save(ctx context.Context) {
	msg := session.NewAgentMessage(d.agentName, &chat.Message{
		Role:             chat.MessageRoleAssistant,
		MessageID:        d.messageID,
		RetryOf:          d.retryOf,
		Content:          d.content.String(),
		ReasoningContent: d.reasoning.String(),
	})
	// A retry can replace a saved attempt once it has output or completes.
	if d.row == 0 && session.IsEmptyStreamRetry(&msg.Message) {
		return
	}
	_ = d.r.writeStore(ctx, d.sess.ID, "streamed answer", func(ctx context.Context, store session.Store) error {
		if d.row != 0 {
			return store.UpdateMessage(ctx, d.sess.ID, d.row, msg)
		}
		row, err := store.AddMessage(ctx, d.sess.ID, msg)
		d.row = row
		return err
	})
}

// storeAnswer stores msg, a recorded answer, in place of its draft.
func (r *LocalRuntime) storeAnswer(ctx context.Context, sess *session.Session, draft *answerDraft, msg *session.Message) {
	if draft == nil || draft.row == 0 || draft.messageID != msg.Message.MessageID {
		r.storeMessage(ctx, sess, msg)
		return
	}
	row := draft.row
	draft.messageID, draft.row = "", 0
	r.persist(ctx, sess, "message", func(ctx context.Context, store session.Store) error {
		return store.UpdateMessage(ctx, sess.ID, row, msg)
	})
}

// emitError records an agent failure in sess, so it survives a reload and
// travels with an export, and reports it.
func (r *LocalRuntime) emitError(ctx context.Context, sess *session.Session, code, msg string, events EventSink) {
	r.persist(ctx, sess, "error", func(ctx context.Context, store session.Store) error {
		return store.AddError(ctx, sess.ID, &session.Error{Message: msg, Code: code, CreatedAt: r.now().Format(time.RFC3339)})
	})
	events.Emit(ErrorWithCodeForSession(sess.ID, code, msg))
}
