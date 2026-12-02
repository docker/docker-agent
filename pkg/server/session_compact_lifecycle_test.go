package server

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/agent"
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

	assert.Eventually(t, func() bool {
		for _, m := range s.sess.GetAllMessages() {
			if m.Message.Role == "user" && m.Message.Content == "and now the docs" {
				return model.calls.Load() >= 2
			}
		}
		return false
	}, 10*time.Second, 10*time.Millisecond, "the queued follow-up must start a turn after the compaction")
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
