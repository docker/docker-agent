package server

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/api"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/config"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
)

type snapshotBarrierRuntime struct {
	fakeRuntime

	once    sync.Once
	reading chan struct{}
	release chan struct{}
}

func (r *snapshotBarrierRuntime) CurrentAgentName(context.Context) string {
	r.once.Do(func() {
		close(r.reading)
		<-r.release
	})
	return "root"
}

func TestGetSessionSnapshotHoldsIdleBoundaryThroughMessagesAndCursor(t *testing.T) {
	t.Parallel()
	sess := session.New()
	sess.AddMessage(&session.Message{Message: chat.Message{Role: chat.MessageRoleAssistant, MessageID: "before", Content: "before"}})
	rt := &snapshotBarrierRuntime{reading: make(chan struct{}), release: make(chan struct{})}
	sm := newTestSessionManager(t, sess, rt)
	sm.appendSessionEvent(sess.ID, runtime.StreamStopped(sess.ID, "root", ""))
	done := make(chan struct{})
	go func() {
		defer close(done)
		snapshot, err := sm.GetSessionSnapshot(t.Context(), sess.ID)
		assert.NoError(t, err)
		if assert.NotNil(t, snapshot) {
			assert.False(t, snapshot.Streaming)
			assert.Equal(t, uint64(1), snapshot.LastEventSeq)
			if assert.Len(t, snapshot.Messages, 1) {
				assert.Equal(t, "before", snapshot.Messages[0].Message.Content)
			}
		}
	}()
	<-rt.reading
	rs, ok := sm.runtimeSessions.Load(sess.ID)
	require.True(t, ok)
	unlocked := rs.state.probeStreamIdle()
	assert.False(t, unlocked, "new recall/run must not change messages or cursor during an idle snapshot")
	close(rt.release)
	<-done
	require.True(t, rs.state.probeStreamIdle(), "snapshot must release ownership")
}

func TestGetSessionSnapshotRunningCannotSupplyIdleCursor(t *testing.T) {
	t.Parallel()
	sess := session.New()
	sm := newTestSessionManager(t, sess, &fakeRuntime{})
	rs, ok := sm.runtimeSessions.Load(sess.ID)
	require.True(t, ok)
	rs.state.streaming.Lock()
	defer rs.state.streaming.Unlock()
	snapshot, err := sm.GetSessionSnapshot(t.Context(), sess.ID)
	require.NoError(t, err)
	assert.True(t, snapshot.Streaming)
}

type snapshotRecallRuntime struct {
	snapshotBarrierRuntime

	runs   chan struct{}
	steers atomic.Int32
}

func (r *snapshotRecallRuntime) RunStream(context.Context, *session.Session) <-chan runtime.Event {
	r.runs <- struct{}{}
	events := make(chan runtime.Event)
	close(events)
	return events
}

func (r *snapshotRecallRuntime) Steer(context.Context, runtime.QueuedMessage) error {
	r.steers.Add(1)
	return nil
}

func TestRecallWaitsForIdleSnapshotInsteadOfSteeringAbsentRun(t *testing.T) {
	t.Parallel()
	sess := session.New()
	rt := &snapshotRecallRuntime{snapshotBarrierRuntime: snapshotBarrierRuntime{reading: make(chan struct{}), release: make(chan struct{})}, runs: make(chan struct{}, 1)}
	sm := newTestSessionManager(t, sess, rt)
	snapshotDone := make(chan struct{})
	go func() {
		defer close(snapshotDone)
		_, err := sm.GetSessionSnapshot(t.Context(), sess.ID)
		assert.NoError(t, err)
	}()
	<-rt.reading
	recalled := make(chan error, 1)
	go func() { recalled <- sm.recallSession(t.Context(), sess.ID, runtime.QueuedMessage{Content: "wake up"}) }()
	close(rt.release)
	<-snapshotDone
	require.NoError(t, <-recalled)
	select {
	case <-rt.runs:
	case <-time.After(5 * time.Second):
		t.Fatal("idle recall never started")
	}
	require.Zero(t, rt.steers.Load())
}

type pausingGetSessionStore struct {
	session.Store

	once     sync.Once
	captured chan struct{}
	release  chan struct{}
}

func (s *pausingGetSessionStore) GetSession(ctx context.Context, id string) (*session.Session, error) {
	sess, err := s.Store.GetSession(ctx, id)
	if err != nil {
		return nil, err
	}
	s.once.Do(func() {
		close(s.captured)
		<-s.release
	})
	return sess, nil
}

type recallEventRuntime struct {
	fakeRuntime

	runs chan struct{}
}

func (r *recallEventRuntime) RunStream(_ context.Context, s *session.Session) <-chan runtime.Event {
	r.runs <- struct{}{}
	events := make(chan runtime.Event, 1)
	events <- runtime.StreamStopped(s.ID, "root", "")
	close(events)
	return events
}

func TestGetSessionSnapshotNilSessionFallbackHoldsIdleBoundary(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	mem := session.NewInMemorySessionStore()
	saved := session.New()
	saved.AddMessage(&session.Message{Message: chat.Message{Role: chat.MessageRoleAssistant, MessageID: "before", Content: "before"}})
	require.NoError(t, mem.AddSession(ctx, saved))

	store := &pausingGetSessionStore{
		Store:    mem,
		captured: make(chan struct{}),
		release:  make(chan struct{}),
	}
	sm := NewSessionManager(ctx, config.Sources{}, store, 0, &config.RuntimeConfig{})
	rt := &recallEventRuntime{runs: make(chan struct{}, 1)}
	att := sm.AttachRuntime(ctx, saved.ID, rt, nil)
	defer att.Detach()

	sm.appendSessionEvent(saved.ID, runtime.StreamStopped(saved.ID, "root", ""))

	snapshotDone := make(chan struct{})
	var (
		snapshot *api.SessionSnapshotResponse
		snapErr  error
	)
	go func() {
		defer close(snapshotDone)
		snapshot, snapErr = sm.GetSessionSnapshot(ctx, saved.ID)
	}()

	// Wait until the store fallback has captured the stored session and paused.
	select {
	case <-store.captured:
	case <-time.After(5 * time.Second):
		t.Fatal("snapshot never entered store fallback")
	}

	rs, ok := sm.runtimeSessions.Load(saved.ID)
	require.True(t, ok)
	assert.False(t, rs.state.probeStreamIdle(), "nil-session fallback must keep holding the idle stream guard")

	// Start a recall while the fallback is paused: it must wait for the snapshot
	// instead of persisting a message and advancing LastEventSeq before cursor capture.
	recalled := make(chan error, 1)
	go func() {
		recalled <- sm.recallSession(ctx, saved.ID, runtime.QueuedMessage{Content: "after"})
	}()

	close(store.release)
	select {
	case <-snapshotDone:
	case <-time.After(5 * time.Second):
		t.Fatal("snapshot did not finish")
	}

	require.NoError(t, snapErr)
	require.NotNil(t, snapshot)
	assert.False(t, snapshot.Streaming)
	assert.Equal(t, uint64(1), snapshot.LastEventSeq, "cursor must not advance past the captured messages")
	require.Len(t, snapshot.Messages, 1)
	assert.Equal(t, "before", snapshot.Messages[0].Message.Content)

	select {
	case err := <-recalled:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("recall did not finish after snapshot")
	}
	select {
	case <-rt.runs:
	case <-time.After(5 * time.Second):
		t.Fatal("recalled run never started")
	}
}
