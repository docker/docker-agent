package runtime

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	sessionprompt "github.com/docker/docker-agent/pkg/prompt"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/session/sqlitestore"
	"github.com/docker/docker-agent/pkg/team"
)

func TestStoreUsageKeepsSubSessionCostAfterCompaction(t *testing.T) {
	t.Parallel()

	store, err := sqlitestore.New(t.Context(), filepath.Join(t.TempDir(), "session.db"))
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, store.Close()) })
	r := &LocalRuntime{sessionStore: store, now: time.Now}

	sess := session.New(session.WithUserMessage("hi"))
	require.NoError(t, store.AddSession(t.Context(), sess))
	sess.AddMessage(session.NewAgentMessage("root", &chat.Message{Role: chat.MessageRoleAssistant, Content: "answer", Cost: 0.5}))
	sub := session.New()
	sub.AddMessage(session.NewAgentMessage("child", &chat.Message{Role: chat.MessageRoleAssistant, Content: "done", Cost: 2}))
	sess.AddLiveSubSession(sub)
	require.NoError(t, store.PersistCompaction(t.Context(), sess, 10, 0, session.Item{Summary: "summary", Cost: 0.25}))
	r.storeUsage(t.Context(), sess)

	storedCost := func() float64 {
		row, err := store.GetSession(t.Context(), sess.ID)
		require.NoError(t, err)
		_, _, cost := row.TokensAndCost()
		return cost
	}
	assert.InDelta(t, 2.75, storedCost(), 1e-9, "after compaction")

	require.NoError(t, store.UpdateSession(t.Context(), sess))
	assert.InDelta(t, 2.75, storedCost(), 1e-9, "after UpdateSession")
}

func TestEmitErrorPersistsErrorItem(t *testing.T) {
	t.Parallel()

	store := session.NewInMemorySessionStore()
	r := &LocalRuntime{sessionStore: store, now: time.Now}
	sess := session.New(session.WithUserMessage("hi"))
	require.NoError(t, store.AddSession(t.Context(), sess))

	var events []Event
	r.emitError(t.Context(), sess, ErrorCodeModelError, "model stream failed", EventSinkFunc(func(e Event) { events = append(events, e) }))
	require.Len(t, events, 1)

	reloaded, err := store.GetSession(t.Context(), sess.ID)
	require.NoError(t, err)
	var errItem *session.Error
	for _, item := range reloaded.Messages {
		if item.IsError() {
			errItem = item.Error
		}
	}
	require.NotNil(t, errItem, "the error must survive a reload")
	assert.Equal(t, "model stream failed", errItem.Message)
	assert.Equal(t, ErrorCodeModelError, errItem.Code)
}

func TestRunStreamPersistsPromptCreatedAt(t *testing.T) {
	t.Parallel()

	store := openSessionStore(t, filepath.Join(t.TempDir(), "session.db"))
	model := &queueProvider{id: "test/main", streams: []chat.MessageStream{
		newStreamBuilder().AddContent("reply").AddStopWithUsage(10, 5).Build(),
	}}
	root := agent.New("root", "test", agent.WithModel(model))
	rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root)), WithSessionStore(store))
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, rt.Close()) })

	fixed := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	sess := session.New()
	sess.AddMessage(session.UserMessageAt(fixed, "prompt"))

	requireNoErrorEvents(t, drainRunStream(t, rt, sess))

	reloaded, err := store.GetSession(t.Context(), sess.ID)
	require.NoError(t, err)
	msgs := reloaded.GetAllMessages()
	require.Len(t, msgs, 2)
	assert.Equal(t, "2020-01-02T03:04:05Z", msgs[0].Message.CreatedAt)
	assert.Equal(t, sessionprompt.Messages(sess, root), sessionprompt.Messages(reloaded, root))
}

func TestRunStreamPersistsPromptRecall(t *testing.T) {
	t.Parallel()

	store := openSessionStore(t, filepath.Join(t.TempDir(), "session.db"))
	model := &queueProvider{id: "test/main", streams: []chat.MessageStream{
		newStreamBuilder().AddContent("reply").AddStopWithUsage(10, 5).Build(),
	}}
	root := agent.New("root", "test", agent.WithModel(model))
	rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root)), WithSessionStore(store))
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, rt.Close()) })

	sess := session.New()
	prompt := session.UserMessage("job finished")
	prompt.Message.Recall = true
	sess.AddMessage(prompt)

	requireNoErrorEvents(t, drainRunStream(t, rt, sess))

	reloaded, err := store.GetSession(t.Context(), sess.ID)
	require.NoError(t, err)
	assert.True(t, reloaded.GetAllMessages()[0].Message.Recall)
}

func TestRunStreamPersistsPromptCreatedAt_EdgeCases(t *testing.T) {
	t.Parallel()

	t.Run("empty CreatedAt gets fallback timestamp", func(t *testing.T) {
		t.Parallel()

		store := openSessionStore(t, filepath.Join(t.TempDir(), "session.db"))
		model := &queueProvider{id: "test/main", streams: []chat.MessageStream{
			newStreamBuilder().AddContent("reply").AddStopWithUsage(10, 5).Build(),
		}}
		root := agent.New("root", "test", agent.WithModel(model))
		rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root)), WithSessionStore(store))
		require.NoError(t, err)
		t.Cleanup(func() { assert.NoError(t, rt.Close()) })

		sess := session.New()
		sess.AddMessage(&session.Message{Message: chat.Message{
			Role:    chat.MessageRoleUser,
			Content: "unstamped",
		}})

		requireNoErrorEvents(t, drainRunStream(t, rt, sess))

		reloaded, err := store.GetSession(t.Context(), sess.ID)
		require.NoError(t, err)
		msgs := reloaded.GetAllMessages()
		require.Len(t, msgs, 2)
		_, parseErr := time.Parse(time.RFC3339, msgs[0].Message.CreatedAt)
		assert.NoError(t, parseErr, "expected valid RFC3339 fallback timestamp")
	})

	t.Run("request-assembly marks do not leak into storage", func(t *testing.T) {
		t.Parallel()

		store := openSessionStore(t, filepath.Join(t.TempDir(), "session.db"))
		model := &queueProvider{id: "test/main", streams: []chat.MessageStream{
			newStreamBuilder().AddContent("reply").AddStopWithUsage(10, 5).Build(),
		}}
		root := agent.New("root", "test", agent.WithModel(model))
		rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root)), WithSessionStore(store))
		require.NoError(t, err)
		t.Cleanup(func() { assert.NoError(t, rt.Close()) })

		sess := session.New()
		// Bypass AddMessage (which strips these marks) so the prompt itself carries them.
		sess.Messages = append(sess.Messages, session.NewMessageItem(&session.Message{
			Message: chat.Message{
				Role:         chat.MessageRoleUser,
				Content:      "prompt",
				CreatedAt:    "2020-01-02T03:04:05Z",
				CacheControl: true,
				TurnScoped:   true,
			},
		}))

		requireNoErrorEvents(t, drainRunStream(t, rt, sess))

		reloaded, err := store.GetSession(t.Context(), sess.ID)
		require.NoError(t, err)
		msgs := reloaded.GetAllMessages()
		require.Len(t, msgs, 2)
		assert.Equal(t, "2020-01-02T03:04:05Z", msgs[0].Message.CreatedAt)
		assert.False(t, msgs[0].Message.CacheControl)
		assert.False(t, msgs[0].Message.TurnScoped)
	})
}

func TestDurableRunStreamPersistsPromptCreatedAt(t *testing.T) {
	t.Parallel()

	store := durableStore(t)
	root := rootAgent(&transcriptProvider{})
	rt := durableRuntime(t, store, root)
	t.Cleanup(func() { assert.NoError(t, rt.Close()) })

	// Turn 1 persists the initial snapshot; turn 2 exercises BeginRun's input path.
	sess := session.New(session.WithUserMessage("first prompt"))
	requireNoErrorEvents(t, drain(rt.RunStream(t.Context(), sess)))

	fixed := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	sess.AddMessage(session.UserMessageAt(fixed, "second prompt"))
	requireNoErrorEvents(t, drain(rt.RunStream(t.Context(), sess)))

	reloaded, err := store.GetSession(t.Context(), sess.ID)
	require.NoError(t, err)
	msgs := reloaded.GetAllMessages()
	require.Len(t, msgs, 4)
	assert.Equal(t, "2020-01-02T03:04:05Z", msgs[2].Message.CreatedAt)
	assert.Equal(t, sessionprompt.Messages(sess, root), sessionprompt.Messages(reloaded, root))
}
