package server

import (
	"context"
	"errors"
	"io"
	"net/http"
	goruntime "runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/config"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/team"
)

// persistGateStore pauses PersistCompaction until gate is closed.
type persistGateStore struct {
	session.Store

	entered chan struct{}
	gate    chan struct{}
	once    sync.Once
}

func (s *persistGateStore) PersistCompaction(ctx context.Context, sess *session.Session, input, output int64, item session.Item) error {
	s.once.Do(func() { close(s.entered) })
	<-s.gate
	return s.Store.PersistCompaction(ctx, sess, input, output, item)
}

// TestCompactSession_DeleteDuringPersistDoesNotResurrect pauses the
// compaction inside PersistCompaction, deletes the session, and checks the
// deletion is serialised after the commit so the row stays deleted.
func TestCompactSession_DeleteDuringPersistDoesNotResurrect(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	store := session.NewInMemorySessionStore()
	sess := conversationSession()
	require.NoError(t, store.AddSession(ctx, sess))
	gated := &persistGateStore{Store: store, entered: make(chan struct{}), gate: make(chan struct{})}
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(gated.gate) }) }
	t.Cleanup(release)

	model := &summaryModel{reply: "summary racing a delete"}
	tm := team.New(team.WithAgents(agent.New("root", "root", agent.WithModel(model))))
	rt, err := runtime.NewLocalRuntime(ctx, tm,
		runtime.WithSessionCompaction(false),
		runtime.WithModelStore(knownContextStore{}),
		runtime.WithSessionStore(gated))
	require.NoError(t, err)
	t.Cleanup(func() { _ = rt.Close() })

	sm := NewSessionManager(ctx, config.Sources{}, store, 0, &config.RuntimeConfig{})
	att := sm.AttachRuntime(ctx, sess.ID, rt, sess)
	addr := startAttachedServer(t, ctx, sm)

	compaction := postCompactAsync(t, addr, sess.ID)
	select {
	case <-gated.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("compaction never reached PersistCompaction")
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, addr+"/api/sessions/"+sess.ID, http.NoBody)
	require.NoError(t, err)
	client := newTestHTTPClient(t)
	deleted := make(chan int, 1)
	go func() {
		resp, err := client.Do(req)
		if err != nil {
			deleted <- 0
			return
		}
		_ = resp.Body.Close()
		deleted <- resp.StatusCode
	}()

	// The delete has started (deleting is set) but must wait for the commit.
	require.Eventually(t, att.rs.deleting.Load, 10*time.Second, 5*time.Millisecond)
	select {
	case status := <-deleted:
		t.Fatalf("DELETE returned %d while the compaction commit was in flight", status)
	case <-time.After(100 * time.Millisecond):
	}

	release()
	select {
	case status := <-deleted:
		assert.Equal(t, http.StatusOK, status)
	case <-time.After(10 * time.Second):
		t.Fatal("DELETE never returned")
	}
	waitResult(t, compaction)

	_, err = store.GetSession(ctx, sess.ID)
	require.ErrorIs(t, err, session.ErrNotFound, "the compaction must not resurrect the deleted session")
}

// TestCompactSession_ResumesFollowUpQueuedDuringCompaction: a follow-up
// accepted while the compaction holds the stream guard is processed once the
// compaction is done, instead of waiting for an unrelated next turn.
func TestCompactSession_ResumesFollowUpQueuedDuringCompaction(t *testing.T) {
	t.Parallel()

	model, release := gatedSummaryModel("compacted, then answered")
	t.Cleanup(release)
	s := newCompactServer(t, model, conversationSession())

	compaction := postCompactAsync(t, s.addr, s.sess.ID)
	waitEntered(t, model)

	status, body := postFollowUp(t, s.addr, s.sess.ID, "and now the docs")
	require.Equal(t, http.StatusAccepted, status, body)
	assert.Contains(t, body, "queued_streaming")

	release()
	r := waitResult(t, compaction)
	require.Equal(t, http.StatusOK, r.status, string(r.body))

	waitAnswered(t, s, "and now the docs")
}

// TestCompactSession_ProbeAtReleaseDoesNotStrandQueuedInput: a probe that
// grabs the stream guard the instant the compaction frees it (as status,
// snapshot or AddMessage do) must not strand a follow-up queued during the
// compaction: the guard goes straight to the resumed turn.
func TestCompactSession_ProbeAtReleaseDoesNotStrandQueuedInput(t *testing.T) {
	t.Parallel()

	model, release := gatedSummaryModel("answered despite the probe")
	t.Cleanup(release)
	s := newCompactServer(t, model, conversationSession())
	rs := s.att.rs

	probeDone := make(chan struct{})
	s.sm.setBeforeCompactionRelease(func(string, *activeRuntimes) {
		// A status/busy probe that grabs the guard the moment it is free
		// and holds it for a while. It holds snapshotBoundary until it has
		// the guard so that, if the guard were released before the resumed
		// turn takes it, the probe would deterministically win the race
		// against the recall path (which takes snapshotBoundary first).
		rs.snapshotBoundary.Lock()
		go func() {
			defer close(probeDone)
			for !rs.streaming.TryLock() {
				gosched()
			}
			rs.snapshotBoundary.Unlock()
			// Hold the guard across a would-be recall's TryLock; there is no
			// event to synchronise on when the bug is absent (the probe
			// only gets here once the resumed turn is over).
			time.Sleep(50 * time.Millisecond) //nolint:forbidigo // simulates a slow probe holding the guard
			rs.unlockStream(s.sm, s.sess.ID)
		}()
	})

	compaction := postCompactAsync(t, s.addr, s.sess.ID)
	waitEntered(t, model)
	status, body := postFollowUp(t, s.addr, s.sess.ID, "still there?")
	require.Equal(t, http.StatusAccepted, status, body)

	release()
	r := waitResult(t, compaction)
	require.Equal(t, http.StatusOK, r.status, string(r.body))
	<-probeDone

	waitAnswered(t, s, "still there?")
	assert.Zero(t, s.rt.QueueStatus().SteerDepth, "the follow-up must not be turned into a stranded steer message")
}

// failingGetStore fails GetSession while fail is set.
type failingGetStore struct {
	session.Store

	fail atomic.Bool
}

func (s *failingGetStore) GetSession(ctx context.Context, id string) (*session.Session, error) {
	if s.fail.Load() {
		return nil, errors.New("store unavailable")
	}
	return s.Store.GetSession(ctx, id)
}

// TestCompactSession_ResumeFailureRequeuesIntoOriginalQueue: when the turn
// for queued input cannot start, the message goes back to the front of the
// queue it came from, so neither its kind nor the order is lost.
func TestCompactSession_ResumeFailureRequeuesIntoOriginalQueue(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	store := session.NewInMemorySessionStore()
	sess := conversationSession()
	require.NoError(t, store.AddSession(ctx, sess))
	smStore := &failingGetStore{Store: store}

	model, release := gatedSummaryModel("summary")
	t.Cleanup(release)
	tm := team.New(team.WithAgents(agent.New("root", "root", agent.WithModel(model))))
	rt, err := runtime.NewLocalRuntime(ctx, tm,
		runtime.WithSessionCompaction(false),
		runtime.WithModelStore(knownContextStore{}),
		runtime.WithSessionStore(store))
	require.NoError(t, err)
	t.Cleanup(func() { _ = rt.Close() })

	sm := NewSessionManager(ctx, config.Sources{}, smStore, 0, &config.RuntimeConfig{})
	att := sm.AttachRuntime(ctx, sess.ID, rt, sess)
	addr := startAttachedServer(t, ctx, sm)

	// Make starting the resumed turn fail: it has to reload the session
	// from a store that is now unavailable.
	sm.setBeforeCompactionRelease(func(_ string, rs *activeRuntimes) {
		rs.modelSwitch.Lock()
		rs.session = nil
		rs.modelSwitch.Unlock()
		smStore.fail.Store(true)
	})

	compaction := postCompactAsync(t, addr, sess.ID)
	waitEntered(t, model)
	require.NoError(t, rt.FollowUp(ctx, runtime.QueuedMessage{Content: "f1"}))
	require.NoError(t, rt.FollowUp(ctx, runtime.QueuedMessage{Content: "f2"}))
	require.NoError(t, rt.Steer(ctx, runtime.QueuedMessage{Content: "s1"}))

	release()
	r := waitResult(t, compaction)
	require.Equal(t, http.StatusOK, r.status, string(r.body))

	// The guard was released and no turn ran.
	require.True(t, att.rs.streaming.TryLock(), "the stream guard must be released after a failed resume")
	att.rs.unlockStream(sm, sess.ID)
	assert.Equal(t, int32(1), model.calls.Load())

	status := rt.QueueStatus()
	assert.Equal(t, 1, status.SteerDepth)
	assert.Equal(t, 2, status.FollowupDepth)
	var got []string
	for {
		msg, kind, ok := rt.TakeQueuedMessage(ctx)
		if !ok {
			break
		}
		got = append(got, string(kind)+":"+msg.Content)
	}
	assert.Equal(t, []string{"steer:s1", "follow_up:f1", "follow_up:f2"}, got)
}

// waitAnswered waits until the resumed turn has answered content and has
// fully ended (stream guard free), so no turn outlives the test.
func waitAnswered(t *testing.T, s *compactServer, content string) {
	t.Helper()
	require.Eventually(t, func() bool {
		msgs := s.sess.GetAllMessages()
		for i, m := range msgs {
			if m.Message.Role == chat.MessageRoleUser && m.Message.Content == content {
				return i+1 < len(msgs) && msgs[i+1].Message.Role == chat.MessageRoleAssistant
			}
		}
		return false
	}, 10*time.Second, 10*time.Millisecond, "the queued input must start a turn after the compaction")
	waitStreamIdle(t, s.sm, s.sess.ID, s.att.rs)
}

// waitStreamIdle waits until no turn or compaction holds the stream guard.
func waitStreamIdle(t *testing.T, sm *SessionManager, sessionID string, rs *activeRuntimes) {
	t.Helper()
	require.Eventually(t, func() bool {
		if !rs.streaming.TryLock() {
			return false
		}
		rs.unlockStream(sm, sessionID)
		return true
	}, 10*time.Second, 10*time.Millisecond, "the session must become idle")
}

func postFollowUp(t *testing.T, addr, sessionID, content string) (int, string) {
	t.Helper()
	payload := `{"messages":[{"role":"user","content":"` + content + `"}]}`
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, addr+"/api/sessions/"+sessionID+"/followup", strings.NewReader(payload))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	resp, err := newTestHTTPClient(t).Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	out, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, string(out)
}

func gosched() { goruntime.Gosched() }

func (sm *SessionManager) setBeforeCompactionRelease(fn func(string, *activeRuntimes)) {
	sm.beforeCompactionRelease.Store(&fn)
}
