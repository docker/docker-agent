package server

import (
	"context"
	"errors"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/runtime/remote"
	"github.com/docker/docker-agent/pkg/session"
)

func TestRecallSession_CreatesReplayableEventLogBeforeFirstEvent(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		sess := session.New()
		events := []runtime.Event{runtime.StreamStarted(sess.ID, "root"), runtime.Warning("recall answer", "root"), runtime.StreamStopped(sess.ID, "root", "")}
		fake := &scriptedStreamRuntime{events: events}
		sm := newTestSessionManager(t, sess, fake)
		require.False(t, sm.HasEventSource(sess.ID))
		require.NoError(t, sm.recallSession(t.Context(), sess.ID, runtime.QueuedMessage{Content: "wake up"}))
		require.True(t, sm.HasEventSource(sess.ID), "GET /events must be available as soon as recall starts")
		waitSessionIdle(t, sm, sess.ID)
		seq, ok := sm.LastEventSeq(sess.ID)
		require.True(t, ok)
		assert.Equal(t, uint64(len(events)), seq)
		got := replaySessionEvents(t, sm, sess.ID, len(events))
		for i := range events {
			assert.Same(t, events[i], got[i])
		}
		require.NoError(t, sm.DeleteSession(t.Context(), sess.ID))
		require.False(t, sm.HasEventSource(sess.ID))
		sm.appendSessionEvent(sess.ID, runtime.Warning("late event", "root"))
		assert.False(t, sm.HasEventSource(sess.ID), "late recalls must not resurrect deleted logs")
	})
}

func TestRecallSession_RemoteRuntimeReceivesIdleRecallAfterTurnCancellation(t *testing.T) {
	t.Parallel()

	sess := session.New()
	fake := &scriptedStreamRuntime{events: []runtime.Event{runtime.Warning("answer", "root")}}
	sm := newTestSessionManager(t, sess, fake)
	srv := httptest.NewServer(NewWithManager(sm, "").e)
	t.Cleanup(srv.Close)
	client, err := remote.NewClient(srv.URL)
	require.NoError(t, err)
	rt, err := remote.NewRuntime(client)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, rt.Close()) })
	background := make(chan runtime.Event, 4)
	rt.OnBackgroundEvent(func(event runtime.Event) { background <- event })

	turnCtx, cancel := context.WithCancel(t.Context())
	for range rt.RunStream(turnCtx, &session.Session{ID: sess.ID}) {
	}
	cancel()
	require.False(t, sm.HasEventSource(sess.ID), "ordinary RunSession must not duplicate its foreground events in the log")
	require.NoError(t, sm.recallSession(t.Context(), sess.ID, runtime.QueuedMessage{Content: "wake up"}))
	select {
	case event := <-background:
		warning, ok := event.(*runtime.WarningEvent)
		require.True(t, ok, "got %T", event)
		assert.Equal(t, "answer", warning.Message)
	case <-time.After(3 * time.Second):
		t.Fatal("remote runtime missed server-owned idle recall")
	}
	assert.Empty(t, background, "foreground answer must not be delivered again")
}

func TestRecallSession_KeepsRecallProvenance(t *testing.T) {
	t.Parallel()

	recall := runtime.QueuedMessage{Content: "job finished", Recall: true}

	t.Run("headless session appends a flagged message", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			sess := session.New()
			sm := newTestSessionManager(t, sess, &scriptedStreamRuntime{})
			require.NoError(t, sm.recallSession(t.Context(), sess.ID, recall))
			waitSessionIdle(t, sm, sess.ID)

			msgs := sess.GetAllMessages()
			require.NotEmpty(t, msgs)
			assert.True(t, msgs[len(msgs)-1].Message.Recall)
		})
	})

	t.Run("attached session marks injector context as recall", func(t *testing.T) {
		t.Parallel()
		sess := session.New()
		sm := newTestSessionManager(t, sess, &fakeRuntime{})
		var gotContent string
		var gotRecall bool
		sm.RegisterFollowUpInjector(sess.ID, func(ctx context.Context, content string) {
			gotContent = content
			gotRecall = runtime.IsRecall(ctx)
		})
		require.NoError(t, sm.recallSession(t.Context(), sess.ID, recall))
		assert.Equal(t, "job finished", gotContent)
		assert.True(t, gotRecall)
	})

	t.Run("attached session propagates recall injector error", func(t *testing.T) {
		t.Parallel()
		sess := session.New()
		sm := newTestSessionManager(t, sess, &fakeRuntime{})
		wantErr := errors.New("recall queue is full")
		sm.RegisterFollowUpInjector(sess.ID, func(context.Context, string) {
			t.Fatal("follow-up injector must not be called when recall injector is registered")
		})
		sm.RegisterRecallInjector(sess.ID, func(ctx context.Context, content string) error {
			assert.Equal(t, "job finished", content)
			assert.True(t, runtime.IsRecall(ctx))
			return wantErr
		})
		require.ErrorIs(t, sm.recallSession(t.Context(), sess.ID, recall), wantErr)
	})
}

type failOnceUpdateStore struct {
	session.Store

	failErr     error
	failed      bool
	duringWrite func() // called while the failing write is in flight
}

func (s *failOnceUpdateStore) UpdateSession(ctx context.Context, sess *session.Session) error {
	if !s.failed {
		s.failed = true
		if s.duringWrite != nil {
			s.duringWrite()
		}
		return s.failErr
	}
	return s.Store.UpdateSession(ctx, sess)
}

func TestRecallSession_MetadataWriteFailureAndRecoveryHasSingleCopy(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		sess := session.New()
		sm := newTestSessionManager(t, sess, &scriptedStreamRuntime{})
		writeErr := errors.New("metadata write failed")
		sm.sessionStore = &failOnceUpdateStore{Store: sm.sessionStore, failErr: writeErr}

		recall := runtime.QueuedMessage{Content: "job finished", Recall: true}
		require.ErrorIs(t, sm.recallSession(t.Context(), sess.ID, recall), writeErr)
		require.NoError(t, sm.recallSession(t.Context(), sess.ID, recall))
		waitSessionIdle(t, sm, sess.ID)

		var recallCount int
		for _, m := range sess.GetAllMessages() {
			if m.Message.Content == "job finished" {
				recallCount++
			}
		}
		assert.Equal(t, 1, recallCount, "retried recall after metadata write failure must appear once in transcript")
	})
}

func TestRecallSession_MetadataWriteFailureKeepsConcurrentBackgroundResult(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		sess := session.New()
		sm := newTestSessionManager(t, sess, &scriptedStreamRuntime{})
		background := session.New()
		writeErr := errors.New("metadata write failed")
		sm.sessionStore = &failOnceUpdateStore{
			Store:       sm.sessionStore,
			failErr:     writeErr,
			duringWrite: func() { sess.AddLiveSubSession(background) },
		}

		recall := runtime.QueuedMessage{Content: "job finished", Recall: true}
		require.ErrorIs(t, sm.recallSession(t.Context(), sess.ID, recall), writeErr)
		require.NoError(t, sm.recallSession(t.Context(), sess.ID, recall))
		waitSessionIdle(t, sm, sess.ID)

		items := sess.MessagesSnapshotFrom(0)
		require.Len(t, items, 2)
		assert.Same(t, background, items[0].SubSession, "the background result must survive the failed write")
		require.NotNil(t, items[1].Message)
		assert.Equal(t, "job finished", items[1].Message.Message.Content)
	})
}
