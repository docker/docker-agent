package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/api"
	"github.com/docker/docker-agent/pkg/config"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/hooks"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
)

type compactResult struct {
	status int
	body   []byte
}

// postCompactAsync POSTs to /compact in the background.
func postCompactAsync(t *testing.T, addr, sessionID string) <-chan compactResult {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, addr+"/api/sessions/"+sessionID+"/compact", http.NoBody)
	require.NoError(t, err)
	client := newTestHTTPClient(t)
	ch := make(chan compactResult, 1)
	go func() {
		resp, err := client.Do(req)
		if err != nil {
			ch <- compactResult{body: []byte(err.Error())}
			return
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		ch <- compactResult{resp.StatusCode, body}
	}()
	return ch
}

func waitEntered(t *testing.T, m *summaryModel) {
	t.Helper()
	select {
	case <-m.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("summary model was never called")
	}
}

func waitResult(t *testing.T, ch <-chan compactResult) compactResult {
	t.Helper()
	select {
	case r := <-ch:
		return r
	case <-time.After(10 * time.Second):
		t.Fatal("compaction request did not return")
		return compactResult{}
	}
}

func decodeErrorCode(t *testing.T, body []byte) string {
	t.Helper()
	var e api.ErrorResponse
	require.NoError(t, json.Unmarshal(body, &e), string(body))
	return e.Code
}

// hasSummary uses the session's locked accessor: the in-memory store hands
// out the live session, which the compaction mutates concurrently.
func hasSummary(sess *session.Session) bool {
	return sess.LastSummary() != ""
}

// TestCompactSession_DeleteCancelsCompaction: deleting the session while a
// compaction is generating its summary aborts it, and nothing is persisted.
func TestCompactSession_DeleteCancelsCompaction(t *testing.T) {
	t.Parallel()

	for _, serverOwned := range []bool{false, true} {
		name := "attached"
		if serverOwned {
			name = "server-owned"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			model, release := gatedSummaryModel("late summary")
			t.Cleanup(release)
			s := newCompactServer(t, model, conversationSession())
			if serverOwned {
				// A runtime built by the server (RunSession) has no
				// attach-lifetime done channel.
				s.sm.mux.Lock()
				s.sm.runtimeSessions.Store(s.sess.ID, &activeRuntimes{runtime: s.rt, session: s.sess})
				s.sm.mux.Unlock()
			}

			result := postCompactAsync(t, s.addr, s.sess.ID)
			waitEntered(t, model)

			req, err := http.NewRequestWithContext(t.Context(), http.MethodDelete, s.addr+"/api/sessions/"+s.sess.ID, http.NoBody)
			require.NoError(t, err)
			resp, err := newTestHTTPClient(t).Do(req)
			require.NoError(t, err)
			_ = resp.Body.Close()
			require.Equal(t, http.StatusOK, resp.StatusCode)

			// The compaction is canceled without the gate being released.
			r := waitResult(t, result)
			assert.Equal(t, http.StatusConflict, r.status, string(r.body))
			assert.Equal(t, api.ErrCodeSessionNotRunning, decodeErrorCode(t, r.body))

			release()
			_, err = s.store.GetSession(t.Context(), s.sess.ID)
			require.ErrorIs(t, err, session.ErrNotFound, "the deleted session must not be resurrected")
			assert.False(t, hasSummary(s.sess), "a canceled compaction must not apply its summary")
		})
	}
}

// TestCompactSession_ClientDisconnectDoesNotAbort: the compaction is detached
// from the request, so a client giving up does not throw the summary away.
func TestCompactSession_ClientDisconnectDoesNotAbort(t *testing.T) {
	t.Parallel()

	model, release := gatedSummaryModel("summary after disconnect")
	t.Cleanup(release)
	s := newCompactServer(t, model, conversationSession())

	ctx, cancel := context.WithCancel(t.Context())
	client := newTestHTTPClient(t)
	done := make(chan struct{})
	go func() {
		defer close(done)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.addr+"/api/sessions/"+s.sess.ID+"/compact", http.NoBody)
		if err != nil {
			return
		}
		if resp, err := client.Do(req); err == nil {
			_ = resp.Body.Close()
		}
	}()
	waitEntered(t, model)
	cancel()
	<-done
	release()

	assert.Eventually(t, func() bool {
		stored, err := s.store.GetSession(t.Context(), s.sess.ID)
		return err == nil && hasSummary(stored)
	}, 10*time.Second, 10*time.Millisecond, "the summary must be persisted despite the disconnect")
	// The detached compaction must be over before the runtime is closed.
	waitStreamIdle(t, s.sm, s.sess.ID, s.att.rs)
}

// TestCompactSession_ConcurrentRequests: a second compaction while the first
// is still summarizing is rejected as busy; the first one completes.
func TestCompactSession_ConcurrentRequests(t *testing.T) {
	t.Parallel()

	model, release := gatedSummaryModel("first wins")
	t.Cleanup(release)
	s := newCompactServer(t, model, conversationSession())

	first := postCompactAsync(t, s.addr, s.sess.ID)
	waitEntered(t, model)

	status, body := postCompact(t, s.addr, s.sess.ID, nil, "")
	assert.Equal(t, http.StatusConflict, status, string(body))
	assert.Equal(t, api.ErrCodeSessionBusy, decodeErrorCode(t, body))

	release()
	r := waitResult(t, first)
	require.Equal(t, http.StatusOK, r.status, string(r.body))
	var got api.CompactSessionResponse
	require.NoError(t, json.Unmarshal(r.body, &got))
	assert.Equal(t, api.CompactionStatusCompacted, got.Status)
	assert.Equal(t, int32(1), model.calls.Load())
}

// TestCompactSession_HookVetoIsSkipped: a pre_compact hook veto is a 200
// "skipped" with the fixed veto reason (not the hook's free-form message).
func TestCompactSession_HookVetoIsSkipped(t *testing.T) {
	t.Parallel()

	reg := hooks.NewRegistry()
	require.NoError(t, reg.RegisterBuiltin("test-veto-compact",
		func(context.Context, *hooks.Input, []string) (*hooks.Output, error) {
			return &hooks.Output{Decision: hooks.DecisionBlockValue, Reason: "no compaction today"}, nil
		}))
	model := &summaryModel{reply: "unused"}
	s := newCompactServerWith(t, model, conversationSession(),
		[]agent.Opt{agent.WithHooks(&latest.HooksConfig{
			PreCompact: []latest.HookDefinition{{Type: "builtin", Command: "test-veto-compact"}},
		})},
		runtime.WithHooksRegistry(reg))

	status, body := postCompact(t, s.addr, s.sess.ID, nil, "")
	require.Equal(t, http.StatusOK, status, string(body))
	var got api.CompactSessionResponse
	require.NoError(t, json.Unmarshal(body, &got))
	assert.Equal(t, api.CompactionStatusSkipped, got.Status)
	assert.Equal(t, skipReasonVetoed, got.Reason)
	assert.Zero(t, model.calls.Load())
}

// TestCompactSession_RequestBodies covers malformed, chunked, empty-object
// and oversized bodies.
func TestCompactSession_RequestBodies(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	store := session.NewInMemorySessionStore()
	sess := conversationSession()
	require.NoError(t, store.AddSession(ctx, sess))
	fake := &compactingRuntime{}
	sm := NewSessionManager(ctx, config.Sources{}, store, 0, &config.RuntimeConfig{})
	sm.AttachRuntime(ctx, sess.ID, fake, sess)
	addr := startAttachedServer(t, ctx, sm)

	post := func(body io.Reader) (int, string) {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, addr+"/api/sessions/"+sess.ID+"/compact", body)
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		resp, err := newTestHTTPClient(t).Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		out, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		return resp.StatusCode, string(out)
	}

	status, body := post(strings.NewReader("{not json"))
	assert.Equal(t, http.StatusBadRequest, status, body)

	status, body = post(strings.NewReader("{}"))
	assert.Equal(t, http.StatusOK, status, body)
	assert.Empty(t, fake.prompt.Load())

	// An io.Reader without a known length is sent chunked.
	status, body = post(io.MultiReader(strings.NewReader(`{"additional_prompt":"chunked"}`)))
	assert.Equal(t, http.StatusOK, status, body)
	assert.Equal(t, "chunked", fake.prompt.Load())

	big, err := json.Marshal(api.CompactSessionRequest{AdditionalPrompt: strings.Repeat("x", api.MaxCompactAdditionalPromptBytes+1)})
	require.NoError(t, err)
	status, body = post(strings.NewReader(string(big)))
	assert.Equal(t, http.StatusBadRequest, status, body)
}
