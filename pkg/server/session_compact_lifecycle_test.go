package server

import (
	"context"
	"io"
	"net/http"
	goruntime "runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/api"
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
	s.sm.setAfterCompactionQueueCheck(func(string, *activeRuntimes) {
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

// TestCompactSession_NoQueuedInputStartsNoRun: with the default queues known
// to be empty, the compaction releases the guard without starting a run.
func TestCompactSession_NoQueuedInputStartsNoRun(t *testing.T) {
	t.Parallel()

	s := newCompactServer(t, &summaryModel{reply: "summary"}, conversationSession())
	status, body := postCompact(t, s.addr, s.sess.ID, nil, "")
	require.Equal(t, http.StatusOK, status, string(body))

	waitStreamIdle(t, s.sm, s.sess.ID, s.att.rs)
	assert.Equal(t, int32(1), s.model.calls.Load(), "only the summary call")
	assert.NotContains(t, loggedEventTypes(t, s.sm, s.sess.ID), "stream_started")
}

// TestCompactSession_InputRacingReleaseIsNotStranded: input sent while the
// compaction checks the queues and releases the guard, with a probe taking
// the guard as soon as it is free, is serialised after the release: it finds
// the session idle and is never told a run takes it when none does.
func TestCompactSession_InputRacingReleaseIsNotStranded(t *testing.T) {
	t.Parallel()

	// raceRelease runs send concurrently with the compaction's release, and
	// a snapshot probe in a loop, and returns once send is done.
	raceRelease := func(t *testing.T, s *compactServer, send func()) {
		t.Helper()
		sent := make(chan struct{})
		s.sm.setAfterCompactionQueueCheck(func(sessionID string, _ *activeRuntimes) {
			go func() {
				defer close(sent)
				send()
			}()
			go func() {
				for {
					select {
					case <-sent:
						return
					default:
						_, _ = s.sm.GetSessionSnapshot(context.WithoutCancel(t.Context()), sessionID)
					}
				}
			}()
		})
		status, body := postCompact(t, s.addr, s.sess.ID, nil, "")
		require.Equal(t, http.StatusOK, status, string(body))
		<-sent
	}

	t.Run("follow-up", func(t *testing.T) {
		t.Parallel()
		s := newCompactServer(t, &summaryModel{reply: "summary"}, conversationSession())
		var streaming bool
		var err error
		raceRelease(t, s, func() {
			streaming, _, err = s.sm.FollowUpSession(t.Context(), s.sess.ID, []api.Message{{Content: "late"}}, "")
		})
		require.NoError(t, err)
		assert.False(t, streaming, "the follow-up lands once the compaction released the guard")
		waitStreamIdle(t, s.sm, s.sess.ID, s.att.rs)
		assert.Equal(t, 1, s.rt.QueueStatus().FollowupDepth, "an idle follow-up waits for the next run")
	})

	t.Run("recall", func(t *testing.T) {
		t.Parallel()
		s := newCompactServer(t, &summaryModel{reply: "recall answered"}, conversationSession())
		var err error
		raceRelease(t, s, func() {
			err = s.sm.recallSession(t.Context(), s.sess.ID, runtime.QueuedMessage{Content: "recalled"})
		})
		require.NoError(t, err)
		waitAnswered(t, s, "recalled")
	})
}

// TestCompactSession_RunStartFailureKeepsInputQueued: when the run for input
// queued during the compaction cannot start, the guard is released and the
// input stays queued for the session's next run.
func TestCompactSession_RunStartFailureKeepsInputQueued(t *testing.T) {
	t.Parallel()

	model, release := gatedSummaryModel("summary")
	t.Cleanup(release)
	s := newCompactServer(t, model, conversationSession())
	// Starting the run has to reload the session from the store, which no
	// longer has it.
	s.sm.setAfterCompactionQueueCheck(func(sessionID string, rs *activeRuntimes) {
		rs.modelSwitch.Lock()
		rs.session = nil
		rs.modelSwitch.Unlock()
		assert.NoError(t, s.store.DeleteSession(t.Context(), sessionID))
	})

	compaction := postCompactAsync(t, s.addr, s.sess.ID)
	waitEntered(t, model)
	status, body := postFollowUp(t, s.addr, s.sess.ID, "f")
	require.Equal(t, http.StatusAccepted, status, body)

	release()
	r := waitResult(t, compaction)
	require.Equal(t, http.StatusOK, r.status, string(r.body))

	waitStreamIdle(t, s.sm, s.sess.ID, s.att.rs)
	assert.Equal(t, int32(1), model.calls.Load(), "only the summary call")
	assert.Equal(t, 1, s.rt.QueueStatus().FollowupDepth)
}

// TestCompactSession_DetachDuringCompactionDropsLateEvents: events the
// compaction emits after its attachment was detached, here once a
// replacement is attached under the same ID, neither recreate the detached
// event log nor reach the replacement's.
func TestCompactSession_DetachDuringCompactionDropsLateEvents(t *testing.T) {
	t.Parallel()

	model, release := gatedSummaryModel("summary")
	t.Cleanup(release)
	s := newCompactServer(t, model, conversationSession())

	compaction := postCompactAsync(t, s.addr, s.sess.ID)
	waitEntered(t, model)
	require.True(t, s.sm.HasEventSource(s.sess.ID))

	s.att.Detach()
	require.False(t, s.sm.HasEventSource(s.sess.ID))
	s.sm.AttachRuntime(t.Context(), s.sess.ID, s.rt, s.sess)

	release()
	r := waitResult(t, compaction)
	require.Equal(t, http.StatusConflict, r.status, string(r.body))
	assert.False(t, s.sm.HasEventSource(s.sess.ID), "late compaction events must not create an event log")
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

func (sm *SessionManager) setAfterCompactionQueueCheck(fn func(string, *activeRuntimes)) {
	sm.afterCompactionQueueCheck.Store(&fn)
}
