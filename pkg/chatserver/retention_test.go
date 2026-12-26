package chatserver

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/team"
	"github.com/docker/docker-agent/pkg/tools"
	agenttool "github.com/docker/docker-agent/pkg/tools/builtin/agent"
)

func TestChatCompletionReleasesStatelessSessions(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	root := agent.New("root", "", agent.WithModel(&replyModel{reply: "ok"}))
	s := newConvServer(t)
	s.runtimes = newRuntimePool(ctx, team.New(team.WithAgents(root)), 4)
	handler := newRouter(s, Options{})
	runner, err := s.runtimes.Get("root")
	require.NoError(t, err)
	s.runtimes.Put("root", runner)

	for _, tc := range []struct {
		max    int
		withID bool
		stream bool
	}{
		{},
		{withID: true, stream: true},
		{max: 2, stream: true},
	} {
		s.conversations = newConversationStore(tc.max, defaultConversationTTL)
		req := chatRequest(t, "question", tc.stream)
		if !tc.withID {
			req.Header.Del("X-Conversation-Id")
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code)
		assert.Contains(t, rec.Body.String(), `"content":"ok"`)
		assert.Zero(t, s.conversations.Len())

		reused, err := s.runtimes.Get("root")
		require.NoError(t, err)
		require.Same(t, runner, reused)
		sessions, err := reused.SessionStore().GetSessions(ctx)
		require.NoError(t, err)
		require.Empty(t, sessions)
		s.runtimes.Put("root", reused)
	}
}

func TestCanceledStatelessSessionPreservesCachedConversation(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s := newConvServer(t)
	s.runtimes = newRuntimePool(t.Context(), nil, 1)
	runner := &stubRunner{}
	store := runner.SessionStore()
	var interrupted string
	runner.onRun = func(runCtx context.Context, sess *session.Session) {
		require.NoError(t, store.AddSession(runCtx, sess))
		if sess.GetLastUserMessageContent() == "interrupt" {
			interrupted = sess.ID
			cancel()
		}
	}
	s.runtimes.Put("root", runner)
	handler := newRouter(s, Options{})
	handler.ServeHTTP(httptest.NewRecorder(), chatRequest(t, "keep", false))
	cached := s.conversations.Get("conversation")
	require.NotNil(t, cached)

	req := chatRequest(t, "interrupt", false).WithContext(ctx)
	req.Header.Del("X-Conversation-Id")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	require.Contains(t, rec.Body.String(), context.Canceled.Error())
	require.Same(t, runner, s.runtimes.takeIdle("root"))
	_, err := store.GetSession(t.Context(), interrupted)
	require.ErrorIs(t, err, session.ErrNotFound)
	kept, err := store.GetSession(t.Context(), cached.ID)
	require.NoError(t, err)
	assert.Equal(t, "keep", kept.GetLastUserMessageContent())
}

func TestChatCompletionRetainsSessionUntilBackgroundAgentDrains(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		release := make(chan struct{})
		unblock := sync.OnceFunc(func() { close(release) })
		defer unblock()
		worker := agent.New("worker", "", agent.WithModel(&replyModel{reply: "done", wait: release}))
		dispatch := &replyModel{reply: "ok", firstTool: &tools.ToolCall{
			ID: "run", Type: "function",
			Function: tools.FunctionCall{Name: agenttool.ToolNameRunBackgroundAgent, Arguments: `{"agent":"worker","task":"work"}`},
		}}
		root := agent.New("root", "", agent.WithModel(dispatch), agent.WithSubAgents(worker), agent.WithToolSets(agenttool.New()))
		s := newConvServer(t)
		s.safety = session.SafetyPolicyAutonomous
		s.runtimes = newRuntimePool(ctx, team.New(team.WithAgents(root, worker)), 1)
		handler := newRouter(s, Options{})
		send := func(prompt string) {
			t.Helper()
			req := chatRequest(t, prompt, false)
			req.Header.Del("X-Conversation-Id")
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			require.Equal(t, http.StatusOK, rec.Code)
			require.Contains(t, rec.Body.String(), `"content":"ok"`)
		}
		send("dispatch")
		synctest.Wait()
		rt := s.runtimes.takeIdle("root").(*runtime.LocalRuntime)
		require.True(t, rt.HasActiveWork())
		store := rt.SessionStore()
		s.runtimes.Put("root", rt)
		send("independent")
		require.Same(t, rt, s.runtimes.takeIdle("root"))
		sessions, err := store.GetSessions(ctx)
		require.NoError(t, err)
		require.Len(t, sessions, 1)
		assert.Equal(t, "dispatch", sessions[0].GetLastUserMessageContent())

		unblock()
		synctest.Wait()
		require.False(t, rt.HasActiveWork())
		sessions, err = store.GetSessions(ctx)
		require.NoError(t, err)
		assert.Empty(t, sessions)
	})
}
