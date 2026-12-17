package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/api"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/config"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/model/provider"
	"github.com/docker/docker-agent/pkg/model/provider/base"
	"github.com/docker/docker-agent/pkg/model/provider/options"
	"github.com/docker/docker-agent/pkg/modelsdev"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/session/sqlitestore"
	"github.com/docker/docker-agent/pkg/sessiontitle"
	"github.com/docker/docker-agent/pkg/tools"
)

type scriptedTitleProvider struct {
	mu      sync.Mutex
	release <-chan struct{}
	replies []string
	errs    []error
	calls   int
}

func (p *scriptedTitleProvider) ID() modelsdev.ID { return modelsdev.NewID("test", "title") }

func (p *scriptedTitleProvider) BaseConfig() base.Config {
	return base.Config{RebuildProvider: func(context.Context, *latest.ModelConfig, ...options.Opt) (provider.Provider, error) {
		return p, nil
	}}
}

func (p *scriptedTitleProvider) CreateChatCompletionStream(context.Context, []chat.Message, []tools.Tool) (chat.MessageStream, error) {
	if p.release != nil {
		<-p.release
	}
	p.mu.Lock()
	idx := p.calls
	p.calls++
	var reply string
	var err error
	if idx < len(p.errs) {
		err = p.errs[idx]
	}
	if idx < len(p.replies) {
		reply = p.replies[idx]
	}
	p.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return &scriptedTitleStream{content: reply}, nil
}

type scriptedTitleStream struct {
	content string
	done    bool
}

func (s *scriptedTitleStream) Recv() (chat.MessageStreamResponse, error) {
	if s.done {
		return chat.MessageStreamResponse{}, io.EOF
	}
	s.done = true
	return chat.MessageStreamResponse{Choices: []chat.MessageStreamChoice{{Delta: chat.MessageDelta{Content: s.content}}}}, nil
}

func (s *scriptedTitleStream) Close() {}

type failingTitleStore struct {
	session.Store

	failManual bool
}

func (s *failingTitleStore) UpdateTitleState(ctx context.Context, id, origin string, change session.TitleChange) (session.TitleState, bool, error) {
	var state session.TitleState
	if s.failManual && change(&state) && state.Source == session.TitleSourceManual {
		return session.TitleState{}, false, errors.New("write failed")
	}
	return s.Store.UpdateTitleState(ctx, id, origin, change)
}

func TestServer_TitleLifecycleRefinementKeepReplayAndManualSupersession(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	store, err := sqlitestore.New(ctx, filepath.Join(t.TempDir(), "titles.db"))
	require.NoError(t, err)
	defer store.Close()

	sess := session.New()
	require.NoError(t, store.AddSession(ctx, sess))

	tp := &scriptedTitleProvider{replies: []string{"Initial Title", "KEEP"}}
	rt := &scriptedStreamRuntime{events: []runtime.Event{
		runtime.StreamStarted(sess.ID, "root"),
		runtime.StreamStopped(sess.ID, "root", "normal"),
	}}

	sm := newTestSessionManager(t, sess, rt)
	sm.sessionStore = store
	sm.runtimeSessions.Store(sess.ID, &activeRuntimes{
		runtime:  rt,
		session:  sess,
		titleGen: sessiontitle.New(tp),
	})

	// API sessions start without a replay log.
	ch, err := sm.RunSession(ctx, sess.ID, "agent.yaml", "root", []api.Message{{Content: "turn 1"}}, "")
	require.NoError(t, err)
	for range ch {
	}
	require.Eventually(t, func() bool { return sess.TitleSnapshot() == "Initial Title" }, 2*time.Second, 10*time.Millisecond)
	assert.Equal(t, int64(1), sess.TitleState().Version)

	// Turn 2: no refinement. Turn 3: KEEP refinement preserves v1 without breaking /events replay.
	for _, msg := range []string{"turn 2", "turn 3"} {
		ch, err = sm.RunSession(ctx, sess.ID, "agent.yaml", "root", []api.Message{{Content: msg}}, "")
		require.NoError(t, err)
		for range ch {
		}
	}
	require.Eventually(t, func() bool { return sess.TitleState().Refined }, 2*time.Second, 10*time.Millisecond)
	assert.Equal(t, "Initial Title", sess.TitleSnapshot())
	assert.Equal(t, int64(1), sess.TitleState().Version)

	seq, ok := sm.LastEventSeq(sess.ID)
	require.True(t, ok)
	replayed := collectEventLog(t, sm, sess.ID, int(seq))
	var replayedTitle *runtime.SessionTitleEvent
	for _, ev := range replayed {
		if te, ok := ev.(*runtime.SessionTitleEvent); ok {
			replayedTitle = te
		}
	}
	require.NotNil(t, replayedTitle)
	assert.Equal(t, "Initial Title", replayedTitle.Title)
	assert.Equal(t, int64(1), replayedTitle.Version)

	// Manual PATCH updates title_version/title_source via HTTP handler.
	addr := startAttachedServer(t, ctx, sm)
	req, err := http.NewRequestWithContext(ctx, http.MethodPatch, addr+"/api/sessions/"+sess.ID+"/title", strings.NewReader("{\"title\":\"  \"}"))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	response, err := newTestHTTPClient(t).Do(req)
	require.NoError(t, err)
	response.Body.Close()
	require.Equal(t, http.StatusBadRequest, response.StatusCode)
	assert.Equal(t, session.TitleSourceAuto, sess.TitleState().Source)

	body := httpDoTCP(t, ctx, http.MethodPatch, addr+"/api/sessions/"+sess.ID+"/title", api.UpdateSessionTitleRequest{Title: "Manual Name"})
	var resp api.UpdateSessionTitleResponse
	require.NoError(t, json.Unmarshal(body, &resp))
	assert.Equal(t, "Manual Name", resp.Title)
	assert.Equal(t, session.TitleSourceManual, resp.TitleSource)
	assert.Equal(t, int64(2), resp.TitleVersion)
}

func TestServer_CancelledTurnDeliversCommittedTitleAndFailedPatchPreservesJob(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	baseStore := session.NewInMemorySessionStore()
	store := &failingTitleStore{Store: baseStore, failManual: true}
	sess := session.New()
	require.NoError(t, store.AddSession(ctx, sess))

	tp := &delayedTitleProvider{started: make(chan struct{}), release: make(chan struct{})}
	rt := &fakeRuntime{release: make(chan struct{})}
	sm := newTestSessionManager(t, sess, rt)
	sm.sessionStore = store
	sm.ensureEventLog(sess.ID)
	sm.runtimeSessions.Store(sess.ID, &activeRuntimes{
		runtime:  rt,
		session:  sess,
		titleGen: sessiontitle.New(tp),
	})

	reqCtx, cancelReq := context.WithCancel(ctx)
	ch, err := sm.RunSession(reqCtx, sess.ID, "agent.yaml", "root", []api.Message{{Content: "hello"}}, "")
	require.NoError(t, err)
	<-tp.started

	// Failed manual PATCH must keep the running title job alive.
	_, err = sm.UpdateSessionTitleWithState(ctx, sess.ID, "Failed Manual")
	require.Error(t, err)

	// Cancel the HTTP RunSession request BEFORE the title provider finishes.
	cancelReq()
	close(rt.release)
	for range ch {
	}

	// Title still commits and reaches existing /events subscribers.
	close(tp.release)
	require.Eventually(t, func() bool { return sess.TitleSnapshot() == "Delayed title" }, 2*time.Second, 10*time.Millisecond)
	seq, ok := sm.LastEventSeq(sess.ID)
	require.True(t, ok)
	replayed := collectEventLog(t, sm, sess.ID, int(seq))
	var titles []string
	for _, ev := range replayed {
		if te, ok := ev.(*runtime.SessionTitleEvent); ok {
			titles = append(titles, te.Title)
		}
	}
	assert.Contains(t, titles, "Delayed title")
}

func TestLateTitleFailureReplaysSpinnerCompletion(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		sess := session.New()
		rt := &scriptedStreamRuntime{events: []runtime.Event{runtime.StreamStarted(sess.ID, "root"), runtime.StreamStopped(sess.ID, "root", "normal")}}
		sm := newTestSessionManager(t, sess, rt)
		rs, ok := sm.runtimeSessions.Load(sess.ID)
		require.True(t, ok)
		release := make(chan struct{})
		rs.titleGen = sessiontitle.New(&scriptedTitleProvider{release: release, errs: []error{errors.New("provider failed")}})
		stream, err := sm.RunSession(t.Context(), sess.ID, "agent.yaml", "root", []api.Message{{Content: "hello"}}, "")
		require.NoError(t, err)
		for range stream {
		}
		// Clients can tail /events while the job is pending.
		require.True(t, sm.HasEventSource(sess.ID))
		close(release)
		synctest.Wait()
		assert.Equal(t, []any{runtime.SessionTitle(sess.ID, "")}, collectEventLog(t, sm, sess.ID, 1))
	})
}

func TestServer_RefinesWhenInitialTitleLandsAfterRefinementTurn(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		sess := session.New()
		rt := &fakeRuntime{release: make(chan struct{})}
		sm := newTestSessionManager(t, sess, rt)
		rs, ok := sm.runtimeSessions.Load(sess.ID)
		require.True(t, ok)
		tp := &scriptedTitleProvider{replies: []string{"Initial Title", "Refined Title"}}
		rs.titleGen = sessiontitle.New(tp)

		stream, err := sm.RunSession(t.Context(), sess.ID, "agent.yaml", "root", []api.Message{{Content: "one"}, {Content: "two"}, {Content: "three"}}, "")
		require.NoError(t, err)
		// Both titles reach the still-open turn stream.
		var titles []string
		for len(titles) < 2 {
			if te, ok := (<-stream).(*runtime.SessionTitleEvent); ok {
				titles = append(titles, te.Title)
			}
		}
		assert.Equal(t, []string{"Initial Title", "Refined Title"}, titles)
		assert.True(t, sess.TitleState().Refined)
		close(rt.release)
		for range stream {
		}
	})
}

func TestServer_RenamesAttachedSessionBeforeFirstTurn(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	sess := session.New()
	sm := newTestSessionManager(t, session.New(), &scriptedStreamRuntime{})
	sm.runtimeSessions.Store(sess.ID, &activeRuntimes{runtime: &scriptedStreamRuntime{}, session: sess, done: make(chan struct{})})

	st, err := sm.UpdateSessionTitleWithState(ctx, sess.ID, "Named Early")
	require.NoError(t, err)
	assert.Equal(t, session.TitleSourceManual, st.Source)
	stored, err := sm.sessionStore.GetSession(ctx, sess.ID)
	require.NoError(t, err)
	assert.Equal(t, st, stored.TitleState())
}

func TestServer_InactivePatchStaysNonStreamingAndExhaustedEmitsClear(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	store := session.NewInMemorySessionStore()
	inactive := session.New()
	require.NoError(t, store.AddSession(ctx, inactive))

	sm := NewSessionManager(ctx, config.Sources{}, store, 0, &config.RuntimeConfig{})

	// Inactive/detached PATCH must NOT create an event log or mark Streaming=true.
	st, err := sm.UpdateSessionTitleWithState(ctx, inactive.ID, "Renamed Offline")
	require.NoError(t, err)
	assert.Equal(t, session.TitleSourceManual, st.Source)
	_, hasLog := sm.LastEventSeq(inactive.ID)
	assert.False(t, hasLog)
	snap, err := sm.GetSessionSnapshot(ctx, inactive.ID)
	require.NoError(t, err)
	assert.False(t, snap.Streaming)
	assert.Equal(t, "Renamed Offline", snap.Title)

	// Exhausted untitled session must emit empty spinner-clear AFTER StreamStartedEvent.
	exhausted := session.New()
	for range session.MaxAutoTitleAttempts {
		_, ok, err := exhausted.ClaimAutoTitle(ctx, nil, exhausted.TitleState())
		require.NoError(t, err)
		require.True(t, ok)
	}
	require.NoError(t, store.AddSession(ctx, exhausted))
	rt := &scriptedStreamRuntime{events: []runtime.Event{
		runtime.StreamStarted(exhausted.ID, "root"),
		runtime.StreamStopped(exhausted.ID, "root", "normal"),
	}}
	sm.runtimeSessions.Store(exhausted.ID, &activeRuntimes{
		runtime:  rt,
		session:  exhausted,
		titleGen: sessiontitle.New(&scriptedTitleProvider{errs: []error{errors.New("boom")}}),
	})

	ch, err := sm.RunSession(ctx, exhausted.ID, "agent.yaml", "root", []api.Message{{Content: "hi"}}, "")
	require.NoError(t, err)
	var order []string
	for ev := range ch {
		switch e := ev.(type) {
		case *runtime.StreamStartedEvent:
			order = append(order, "start")
		case *runtime.SessionTitleEvent:
			order = append(order, "title:"+e.Title)
		}
	}
	assert.Equal(t, []string{"start", "title:"}, order)
}

func collectEventLog(t *testing.T, sm *SessionManager, sessionID string, want int) []any {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var events []any
	since := uint64(0)
	sm.StreamEvents(ctx, sessionID, &since, func(_ uint64, ev any) {
		events = append(events, ev)
		if len(events) >= want {
			cancel()
		}
	})
	require.Len(t, events, want)
	return events
}
