package runtime

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/session/sqlitestore"
)

func TestPersistentMessageIDsSeparateStreamAttempts(t *testing.T) {
	t.Parallel()
	store, err := sqlitestore.New(t.Context(), filepath.Join(t.TempDir(), "session.db"))
	require.NoError(t, err)
	defer func() { require.NoError(t, store.Close()) }()
	sess := session.New()
	require.NoError(t, store.AddSession(t.Context(), sess))
	r := &LocalRuntime{now: time.Now, sessionStore: store}
	root := agent.New("root", "test")
	draft := r.newAnswerDraft(sess, "root")
	draft.begin("attempt-one")
	draft.addContent(t.Context(), "partial")
	draft.begin("attempt-two")
	draft.addReasoning(t.Context(), "think")
	draft.addContent(t.Context(), "answer")
	r.addAgentMessage(t.Context(), sess, root, draft, &chat.Message{Role: chat.MessageRoleAssistant, MessageID: "attempt-two", Content: "answer", ReasoningContent: "think"}, EventSinkFunc(func(Event) {}))
	draft.begin("attempt-three")
	draft.addContent(t.Context(), "unfinished")
	saved, err := store.GetSession(t.Context(), sess.ID)
	require.NoError(t, err)
	msgs := saved.OwnMessages()
	require.Len(t, msgs, 3)
	assert.Equal(t, "partial", msgs[0].Message.Content)
	assert.Equal(t, "attempt-two", msgs[1].Message.MessageID)
	assert.Equal(t, "think", msgs[1].Message.ReasoningContent)
	assert.Equal(t, "unfinished", msgs[2].Message.Content)
}

func TestPersistentMessageIDsStreamEvents(t *testing.T) {
	t.Parallel()
	a := agent.New("root", "test")
	sess := session.New()
	var ids []string
	for range 2 {
		var events []Event
		stream := newStreamBuilder().AddReasoning("thinking").AddContent("hello ").AddContent("world").AddStopWithUsage(1, 1).Build()
		result, err := handleStream(t.Context(), nil, stream, a, nil, sess, EventSinkFunc(func(e Event) { events = append(events, e) }), nil, time.Second)
		require.NoError(t, err)
		require.NotEmpty(t, result.MessageID)
		var count int
		for _, ev := range events {
			switch e := ev.(type) {
			case *AgentChoiceEvent:
				assert.Equal(t, result.MessageID, e.MessageID)
				count++
			case *AgentChoiceReasoningEvent:
				assert.Equal(t, result.MessageID, e.MessageID)
				count++
			}
		}
		assert.Equal(t, 3, count)
		ids = append(ids, result.MessageID)
	}
	assert.NotEqual(t, ids[0], ids[1])
}

func TestPersistentMessageIDsHarnessFinalization(t *testing.T) {
	t.Parallel()
	store, err := sqlitestore.New(t.Context(), filepath.Join(t.TempDir(), "session.db"))
	require.NoError(t, err)
	defer func() { require.NoError(t, store.Close()) }()
	sess := session.New()
	require.NoError(t, store.AddSession(t.Context(), sess))
	r := &LocalRuntime{now: time.Now, sessionStore: store}
	draft := r.newAnswerDraft(sess, "root")
	draft.begin("harness-id")
	draft.addReasoning(t.Context(), "thought")
	draft.addContent(t.Context(), "answer")
	r.recordHarnessAssistantMessage(t.Context(), sess, agent.New("root", "test"), draft, "answer", "thought", "harness-id", "harness", nil, 0, EventSinkFunc(func(Event) {}))
	saved, err := store.GetSession(t.Context(), sess.ID)
	require.NoError(t, err)
	msgs := saved.OwnMessages()
	require.Len(t, msgs, 1)
	assert.Equal(t, "harness-id", msgs[0].Message.MessageID)
	assert.Equal(t, "thought", msgs[0].Message.ReasoningContent)
}
