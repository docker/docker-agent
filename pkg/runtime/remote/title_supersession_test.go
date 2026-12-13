package remote

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/api"
	agentruntime "github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
)

func TestRemoteRuntime_DelayedHTTPAndReplayedAutoTitleCannotOverrideManualPatch(t *testing.T) {
	t.Parallel()

	t.Run("delayed_run_stream_auto_title_dropped_after_manual_patch", func(t *testing.T) {
		t.Parallel()

		streamStarted := make(chan struct{})
		releaseDelayedAuto := make(chan struct{})

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/api/sessions/sess-1/agent/agent":
				w.Header().Set("Content-Type", "text/event-stream")
				flusher := w.(http.Flusher)

				startData, err := json.Marshal(agentruntime.StreamStarted("sess-1", "root"))
				if !assert.NoError(t, err) {
					return
				}
				fmt.Fprintf(w, "data: %s\n\n", startData)
				flusher.Flush()
				close(streamStarted)

				// Hold the earlier auto-title (version 1, source=auto) in transit until
				// after the client has completed PATCH /sessions/sess-1/title (version 2).
				<-releaseDelayedAuto

				staleData, err := json.Marshal(agentruntime.SessionTitleVersioned("sess-1", "Delayed Auto Title", 1, session.TitleSourceAuto))
				if !assert.NoError(t, err) {
					return
				}
				fmt.Fprintf(w, "data: %s\n\n", staleData)
				stopData, err := json.Marshal(agentruntime.StreamStopped("sess-1", "root", agentruntime.TurnEndReasonNormal))
				if !assert.NoError(t, err) {
					return
				}
				fmt.Fprintf(w, "data: %s\n\n", stopData)
				flusher.Flush()

			case r.Method == http.MethodPatch && r.URL.Path == "/api/sessions/sess-1/title":
				var req api.UpdateSessionTitleRequest
				if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&req)) {
					return
				}
				w.Header().Set("Content-Type", "application/json")
				assert.NoError(t, json.NewEncoder(w).Encode(api.UpdateSessionTitleResponse{
					ID:           "sess-1",
					Title:        req.Title,
					TitleVersion: 2,
					TitleSource:  session.TitleSourceManual,
				}))

			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		rt, err := NewRuntime(newTestClient(t, srv.URL), WithRemoteAgentFilename("agent"))
		require.NoError(t, err)
		rt.sessionID = "sess-1"
		defer func() { _ = rt.Close() }()

		sess := session.New(session.WithID("sess-1"))
		sess.AddMessage(session.UserMessage("hello"))

		stream := rt.RunStream(t.Context(), sess)
		<-streamStarted

		// Manual PATCH succeeds at server version 2 while the v1 auto-title is still in flight.
		require.NoError(t, rt.UpdateSessionTitle(t.Context(), sess, "Manual PATCH Title"))
		assert.Equal(t, "Manual PATCH Title", sess.TitleSnapshot())
		assert.Equal(t, int64(2), sess.TitleState().Version)
		assert.Equal(t, session.TitleSourceManual, sess.TitleState().Source)

		// Now release the delayed v1 auto-title SSE event.
		close(releaseDelayedAuto)

		var titles []*agentruntime.SessionTitleEvent
		for ev := range stream {
			if te, ok := ev.(*agentruntime.SessionTitleEvent); ok {
				titles = append(titles, te)
			}
		}

		assert.Empty(t, titles, "delayed lower-version auto-title from HTTP SSE must be suppressed after manual PATCH")
		assert.Equal(t, "Manual PATCH Title", sess.TitleSnapshot())
	})

	t.Run("replayed_background_events_auto_title_dropped_after_manual_patch", func(t *testing.T) {
		t.Parallel()

		releaseReplay := make(chan struct{})
		replayConnected := make(chan struct{})
		replayDone := make(chan struct{})

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/api/sessions/sess-2/snapshot":
				w.Header().Set("Content-Type", "application/json")
				assert.NoError(t, json.NewEncoder(w).Encode(api.SessionSnapshotResponse{
					ID:           "sess-2",
					LastEventSeq: 0,
				}))

			case r.Method == http.MethodGet && r.URL.Path == "/api/sessions/sess-2/events":
				w.Header().Set("Content-Type", "text/event-stream")
				flusher := w.(http.Flusher)
				flusher.Flush()
				select {
				case <-replayConnected:
				default:
					close(replayConnected)
				}
				<-releaseReplay

				// Replay an older auto-title (v1) followed by a newer manual edit (v3)
				// and a stale manual edit (v2).
				events := []struct {
					seq uint64
					ev  agentruntime.Event
				}{
					{1, agentruntime.SessionTitleVersioned("sess-2", "Replayed Auto V1", 1, session.TitleSourceAuto)},
					{2, agentruntime.SessionTitleVersioned("sess-2", "Stale Manual V2", 2, session.TitleSourceManual)},
					{3, agentruntime.SessionTitleVersioned("sess-2", "Newer Manual V3", 3, session.TitleSourceManual)},
				}
				for _, item := range events {
					data, err := json.Marshal(item.ev)
					if !assert.NoError(t, err) {
						return
					}
					fmt.Fprintf(w, "id: %d\ndata: %s\n\n", item.seq, data)
				}
				fmt.Fprint(w, "id: 4\ndata: {\"type\":\"session_exited\",\"reason\":\"done\"}\n\n")
				flusher.Flush()
				select {
				case <-replayDone:
				default:
					close(replayDone)
				}

			case r.Method == http.MethodPatch && r.URL.Path == "/api/sessions/sess-2/title":
				var req api.UpdateSessionTitleRequest
				if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&req)) {
					return
				}
				w.Header().Set("Content-Type", "application/json")
				assert.NoError(t, json.NewEncoder(w).Encode(api.UpdateSessionTitleResponse{
					ID:           "sess-2",
					Title:        req.Title,
					TitleVersion: 2,
					TitleSource:  session.TitleSourceManual,
				}))

			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		rt, err := NewRuntime(newTestClient(t, srv.URL), WithRemoteAgentFilename("agent"))
		require.NoError(t, err)
		rt.sessionID = "sess-2"
		defer func() { _ = rt.Close() }()

		var (
			mu         sync.Mutex
			bgTitles   []*agentruntime.SessionTitleEvent
			gotManual3 = make(chan struct{})
		)
		rt.OnBackgroundEvent(func(ev agentruntime.Event) {
			if te, ok := ev.(*agentruntime.SessionTitleEvent); ok {
				mu.Lock()
				bgTitles = append(bgTitles, te)
				mu.Unlock()
				if te.Title == "Newer Manual V3" {
					close(gotManual3)
				}
			}
		})

		rt.startBackgroundEvents(t.Context(), "sess-2")
		<-replayConnected

		sess := session.New(session.WithID("sess-2"))
		require.NoError(t, rt.UpdateSessionTitle(t.Context(), sess, "Manual PATCH V2"))

		close(releaseReplay)
		<-replayDone
		<-gotManual3

		mu.Lock()
		defer mu.Unlock()
		require.Len(t, bgTitles, 1, "replayed v1 auto and same-version v2 stale manual titles must be dropped")
		assert.Equal(t, "Newer Manual V3", bgTitles[0].Title)
		assert.Equal(t, int64(3), bgTitles[0].Version)
	})

	t.Run("legacy_unversioned_server_auto_title_still_blocked_after_manual_patch", func(t *testing.T) {
		t.Parallel()

		streamStarted := make(chan struct{})
		releaseLegacy := make(chan struct{})

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/api/sessions/sess-3/agent/agent":
				w.Header().Set("Content-Type", "text/event-stream")
				flusher := w.(http.Flusher)

				startData, err := json.Marshal(agentruntime.StreamStarted("sess-3", "root"))
				if !assert.NoError(t, err) {
					return
				}
				fmt.Fprintf(w, "data: %s\n\n", startData)
				flusher.Flush()
				close(streamStarted)

				<-releaseLegacy
				// Legacy server omits version and source.
				legacyData, err := json.Marshal(agentruntime.SessionTitle("sess-3", "Legacy Delayed Auto"))
				if !assert.NoError(t, err) {
					return
				}
				fmt.Fprintf(w, "data: %s\n\n", legacyData)
				stopData, err := json.Marshal(agentruntime.StreamStopped("sess-3", "root", agentruntime.TurnEndReasonNormal))
				if !assert.NoError(t, err) {
					return
				}
				fmt.Fprintf(w, "data: %s\n\n", stopData)
				flusher.Flush()

			case r.Method == http.MethodPatch && r.URL.Path == "/api/sessions/sess-3/title":
				var req api.UpdateSessionTitleRequest
				if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&req)) {
					return
				}
				w.Header().Set("Content-Type", "application/json")
				// Legacy server omits title_version and title_source.
				assert.NoError(t, json.NewEncoder(w).Encode(api.UpdateSessionTitleResponse{
					ID:    "sess-3",
					Title: req.Title,
				}))

			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		rt, err := NewRuntime(newTestClient(t, srv.URL), WithRemoteAgentFilename("agent"))
		require.NoError(t, err)
		rt.sessionID = "sess-3"
		defer func() { _ = rt.Close() }()

		sess := session.New(session.WithID("sess-3"))
		sess.AddMessage(session.UserMessage("hello"))

		stream := rt.RunStream(t.Context(), sess)
		<-streamStarted

		require.NoError(t, rt.UpdateSessionTitle(t.Context(), sess, "Manual On Legacy Server"))
		close(releaseLegacy)

		for ev := range stream {
			if te, ok := ev.(*agentruntime.SessionTitleEvent); ok {
				t.Fatalf("unexpected legacy delayed title event after manual PATCH: %+v", te)
			}
		}
		assert.Equal(t, "Manual On Legacy Server", sess.TitleSnapshot())
	})
}

func TestRemoteRuntime_UpdateSessionTitleFailureDoesNotMutateLocalSession(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer srv.Close()

	rt, err := NewRuntime(newTestClient(t, srv.URL), WithRemoteAgentFilename("agent"))
	require.NoError(t, err)
	rt.sessionID = "sess-err"
	defer func() { _ = rt.Close() }()

	sess := session.New(session.WithID("sess-err"))
	err = rt.UpdateSessionTitle(t.Context(), sess, "Should Not Persist")
	require.Error(t, err)
	assert.Empty(t, sess.TitleSnapshot())
	assert.Equal(t, session.TitleSourceUnset, sess.TitleState().Source)
}

func TestRemoteRuntime_VersionZeroMigratedAndForkedTitlesDelivered(t *testing.T) {
	t.Parallel()

	t.Run("migrated_manual_v0_delivered_after_snapshot_and_blocks_auto", func(t *testing.T) {
		t.Parallel()

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/api/sessions/sess-v0m/snapshot":
				w.Header().Set("Content-Type", "application/json")
				assert.NoError(t, json.NewEncoder(w).Encode(api.SessionSnapshotResponse{
					ID:           "sess-v0m",
					Title:        "Migrated Manual V0",
					TitleVersion: 0,
					TitleSource:  session.TitleSourceManual,
					LastEventSeq: 0,
				}))

			case r.Method == http.MethodGet && r.URL.Path == "/api/sessions/sess-v0m/events":
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, "id: 1\ndata: {\"type\":\"session_exited\",\"reason\":\"done\"}\n\n")

			case r.Method == http.MethodPost && r.URL.Path == "/api/sessions/sess-v0m/agent/agent":
				w.Header().Set("Content-Type", "text/event-stream")
				flusher := w.(http.Flusher)

				// Server re-emits the current version-0 migrated manual title, then a
				// hypothetical stale auto-title and conflicting legacy title.
				for _, ev := range []agentruntime.Event{
					agentruntime.SessionTitleVersioned("sess-v0m", "Migrated Manual V0", 0, session.TitleSourceManual),
					agentruntime.SessionTitleVersioned("sess-v0m", "Stale Auto", 1, session.TitleSourceAuto),
					agentruntime.SessionTitle("sess-v0m", "Legacy Conflict"),
					agentruntime.StreamStopped("sess-v0m", "root", agentruntime.TurnEndReasonNormal),
				} {
					data, err := json.Marshal(ev)
					if !assert.NoError(t, err) {
						return
					}
					fmt.Fprintf(w, "data: %s\n\n", data)
				}
				flusher.Flush()

			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		rt, err := NewRuntime(newTestClient(t, srv.URL), WithRemoteAgentFilename("agent"))
		require.NoError(t, err)
		rt.sessionID = "sess-v0m"
		defer func() { _ = rt.Close() }()
		rt.OnBackgroundEvent(func(agentruntime.Event) {})

		sess := session.New(session.WithID("sess-v0m"))
		sess.AddMessage(session.UserMessage("hello"))

		var titles []*agentruntime.SessionTitleEvent
		for ev := range rt.RunStream(t.Context(), sess) {
			if te, ok := ev.(*agentruntime.SessionTitleEvent); ok {
				titles = append(titles, te)
			}
		}

		require.Len(t, titles, 1, "remote runtime must deliver current version-0 migrated manual title and drop stale auto/legacy titles")
		assert.Equal(t, "Migrated Manual V0", titles[0].Title)
		assert.Equal(t, int64(0), titles[0].Version)
		assert.Equal(t, session.TitleSourceManual, titles[0].Source)
	})

	t.Run("forked_auto_v0_delivered_after_snapshot_and_allows_refinement_v1", func(t *testing.T) {
		t.Parallel()

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/api/sessions/sess-v0a/snapshot":
				w.Header().Set("Content-Type", "application/json")
				assert.NoError(t, json.NewEncoder(w).Encode(api.SessionSnapshotResponse{
					ID:           "sess-v0a",
					Title:        "Forked Auto V0",
					TitleVersion: 0,
					TitleSource:  session.TitleSourceAuto,
					LastEventSeq: 0,
				}))

			case r.Method == http.MethodGet && r.URL.Path == "/api/sessions/sess-v0a/events":
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, "id: 1\ndata: {\"type\":\"session_exited\",\"reason\":\"done\"}\n\n")

			case r.Method == http.MethodPost && r.URL.Path == "/api/sessions/sess-v0a/agent/agent":
				w.Header().Set("Content-Type", "text/event-stream")
				flusher := w.(http.Flusher)

				for _, ev := range []agentruntime.Event{
					agentruntime.SessionTitleVersioned("sess-v0a", "Forked Auto V0", 0, session.TitleSourceAuto),
					agentruntime.SessionTitleVersioned("sess-v0a", "Refined Auto V1", 1, session.TitleSourceAuto),
					agentruntime.SessionTitleVersioned("sess-v0a", "Forked Auto V0", 0, session.TitleSourceAuto),
					agentruntime.StreamStopped("sess-v0a", "root", agentruntime.TurnEndReasonNormal),
				} {
					data, err := json.Marshal(ev)
					if !assert.NoError(t, err) {
						return
					}
					fmt.Fprintf(w, "data: %s\n\n", data)
				}
				flusher.Flush()

			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		rt, err := NewRuntime(newTestClient(t, srv.URL), WithRemoteAgentFilename("agent"))
		require.NoError(t, err)
		rt.sessionID = "sess-v0a"
		defer func() { _ = rt.Close() }()
		rt.OnBackgroundEvent(func(agentruntime.Event) {})

		sess := session.New(session.WithID("sess-v0a"))
		sess.AddMessage(session.UserMessage("hello"))

		var titles []*agentruntime.SessionTitleEvent
		for ev := range rt.RunStream(t.Context(), sess) {
			if te, ok := ev.(*agentruntime.SessionTitleEvent); ok {
				titles = append(titles, te)
			}
		}

		require.Len(t, titles, 2, "must deliver version-0 forked auto title and version-1 refinement, dropping delayed version-0")
		assert.Equal(t, "Forked Auto V0", titles[0].Title)
		assert.Equal(t, "Refined Auto V1", titles[1].Title)
	})
}
