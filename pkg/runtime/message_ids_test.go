package runtime

import (
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/model/provider/anthropic/anthropictest"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/session/sqlitestore"
	"github.com/docker/docker-agent/pkg/tools"
)

func TestPersistentMessageIDsSeparateStreamAttempts(t *testing.T) {
	t.Parallel()
	store, err := sqlitestore.New(t.Context(), filepath.Join(t.TempDir(), "session.db"))
	require.NoError(t, err)
	defer func() { require.NoError(t, store.Close()) }()
	sess := session.New()
	require.NoError(t, store.AddSession(t.Context(), sess))
	obs := newPersistenceObserver(store)
	for _, event := range []Event{
		userMessageEvent(chat.Message{Role: chat.MessageRoleUser, Content: "user", MessageID: "user-id"}, sess.ID, 0),
		AgentChoice("root", sess.ID, "partial", "attempt-one"),
		AgentChoiceReasoning("root", sess.ID, "think", "attempt-two"),
		AgentChoice("root", sess.ID, "answer", "attempt-two"),
		MessageAdded(sess.ID, session.NewAgentMessage("root", &chat.Message{Role: chat.MessageRoleAssistant, MessageID: "attempt-two", Content: "answer", ReasoningContent: "think"}), "root"),
		AgentChoice("root", sess.ID, "unfinished", "attempt-three"),
		MessageAdded(sess.ID, session.NewAgentMessage("root", &chat.Message{Role: chat.MessageRoleTool, Content: "tool result"}), "root"),
	} {
		obs.OnEvent(t.Context(), sess, event)
	}
	saved, err := store.GetSession(t.Context(), sess.ID)
	require.NoError(t, err)
	msgs := saved.GetAllMessages()
	require.Len(t, msgs, 5)
	assert.Equal(t, "user-id", msgs[0].Message.MessageID)
	assert.Equal(t, "attempt-one", msgs[1].Message.MessageID)
	assert.Equal(t, "partial", msgs[1].Message.Content)
	assert.Equal(t, "attempt-two", msgs[2].Message.MessageID)
	assert.Equal(t, "think", msgs[2].Message.ReasoningContent)
	assert.Equal(t, "attempt-three", msgs[3].Message.MessageID)
	assert.Equal(t, "unfinished", msgs[3].Message.Content)
	assert.Equal(t, chat.MessageRoleTool, msgs[4].Message.Role)

	a := agent.New("root", "test")
	history := saved.GetMessages(a)
	assert.Contains(t, history, msgs[1].Message, "a different message ID alone does not indicate a retry")
	assert.Contains(t, history, msgs[3].Message, "an interrupted stream with no replacement remains available")
}

func TestReloadedHistoryAfterStreamRetry(t *testing.T) {
	t.Parallel()
	for _, reply := range []chat.Message{
		{FinishReason: chat.FinishReasonStop, Content: "the whole answer"},
		{
			FinishReason: chat.FinishReasonToolCalls,
			ToolCalls: []tools.ToolCall{{
				ID: "lookup", Type: "function", Function: tools.FunctionCall{Name: "lookup", Arguments: "{}"},
			}},
		},
	} {
		t.Run(string(reply.FinishReason), func(t *testing.T) {
			store := openSessionStore(t, filepath.Join(t.TempDir(), "session.db"))
			live := session.New()
			require.NoError(t, store.AddSession(t.Context(), live))
			obs := newPersistenceObserver(store)
			user := session.UserMessage("build it")
			live.AddMessage(user)
			_, err := store.AddMessage(t.Context(), live.ID, user)
			require.NoError(t, err)
			obs.OnEvent(t.Context(), live, AgentChoice("root", live.ID, "half an answer", "first"))
			retryEvents := retryStreamEvents(EventSinkFunc(func(e Event) { obs.OnEvent(t.Context(), live, e) }), "first")
			retryEvents.Emit(AgentChoiceReasoning("root", live.ID, "another attempt", "second"))
			interim, err := store.GetSession(t.Context(), live.ID)
			require.NoError(t, err)
			visible := interim.OwnMessages()
			require.Len(t, visible, 2)
			assert.Equal(t, "another attempt", visible[1].Message.ReasoningContent)

			reply.Role = chat.MessageRoleAssistant
			reply.MessageID = "last"
			reply.RetryOf = "first"
			final := session.NewAgentMessage("root", &reply)
			if reply.Content != "" {
				retryEvents.Emit(AgentChoice("root", live.ID, reply.Content, reply.MessageID))
			}
			live.AddMessage(final)
			obs.OnEvent(t.Context(), live, MessageAdded(live.ID, final, "root"))
			if len(reply.ToolCalls) > 0 {
				result := session.NewAgentMessage("root", &chat.Message{Role: chat.MessageRoleTool, ToolCallID: "lookup", Content: "found"})
				live.AddMessage(result)
				obs.OnEvent(t.Context(), live, MessageAdded(live.ID, result, "root"))
			}
			require.NoError(t, obs.Err())
			reloaded, err := store.GetSession(t.Context(), live.ID)
			require.NoError(t, err)
			raw := reloaded.GetAllMessages()
			require.GreaterOrEqual(t, len(raw), 4)
			assert.Equal(t, "half an answer", raw[1].Message.Content)
			assert.Equal(t, "another attempt", raw[2].Message.ReasoningContent)

			a := agent.New("root", "test")
			assert.Equal(t, live.GetMessages(a), reloaded.GetMessages(a))
			assert.Equal(t, live.VisibleExchanges(), reloaded.VisibleExchanges())
			assert.Equal(t, live.OwnMessageCount(), reloaded.OwnMessageCount())
			assert.Len(t, reloaded.OwnMessages(), live.OwnMessageCount())
			messages, indices, count := live.CompactionInput()
			storedMessages, storedIndices, storedCount := reloaded.CompactionInput()
			assert.Equal(t, messages, storedMessages)
			assert.Equal(t, indices, storedIndices)
			assert.Equal(t, count, storedCount)

			// A summary taken in the live session must cover the same history after reload.
			summary := session.Item{Summary: "turn complete", FirstKeptEntry: count}
			for _, sess := range []*session.Session{live, reloaded} {
				sess.ApplyCompaction(0, 0, summary)
				for _, instruction := range []string{"original", "updated"} {
					sess.PrepareInstructionContext([]session.InstructionSource{{Key: "test", Content: instruction, Available: true}})
				}
			}
			assert.Equal(t, live.InstructionContextSnapshot(), reloaded.InstructionContextSnapshot())
			// The synthetic summary is timestamped when the prompt is built.
			synctest.Test(t, func(t *testing.T) {
				assert.Equal(t, live.GetMessages(a), reloaded.GetMessages(a))
			})

			// Both reply types use the same compacted history for this request.
			if reply.FinishReason != chat.FinishReasonStop {
				return
			}
			server := anthropictest.NewServer(t, anthropictest.TextReply("side", "ok", 10))
			rt := claude5Runtime(t, server, nil, store)
			for _, sess := range []*session.Session{live, reloaded} {
				q, err := rt.PrepareSideQuery(t.Context(), sess)
				require.NoError(t, err)
				require.NoError(t, q.Run(t.Context(), "What happened?", func(string) {}))
			}
			requests := server.Requests()
			require.Len(t, requests, 2)
			assert.Contains(t, requests[0].Raw, summary.Summary)
			assert.Equal(t, requests[0].Body["messages"], requests[1].Body["messages"])
		})
	}
}

func TestPersistentMessageIDsStreamEvents(t *testing.T) {
	t.Parallel()
	a := agent.New("root", "test")
	sess := session.New()
	var ids []string
	for range 2 {
		var events []Event
		stream := newStreamBuilder().AddReasoning("thinking").AddContent("hello ").AddContent("world").AddStopWithUsage(1, 1).Build()
		result, err := handleStream(t.Context(), nil, stream, a, nil, sess, EventSinkFunc(func(e Event) { events = append(events, e) }), time.Second)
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

func TestPersistentMessageIDsObserverStateIsRunLocal(t *testing.T) {
	t.Parallel()
	store, err := sqlitestore.New(t.Context(), filepath.Join(t.TempDir(), "session.db"))
	require.NoError(t, err)
	defer func() { require.NoError(t, store.Close()) }()
	sess := session.New()
	r := &LocalRuntime{observers: []func() EventObserver{func() EventObserver { return newPersistenceObserver(store) }}}
	for _, content := range []string{"one", "two"} {
		input := make(chan Event, 1)
		input <- AgentChoice("root", sess.ID, content)
		close(input)
		for range r.observe(t.Context(), sess, input) {
		}
	}
	saved, err := store.GetSession(t.Context(), sess.ID)
	require.NoError(t, err)
	msgs := saved.OwnMessages()
	require.Len(t, msgs, 2)
	assert.Equal(t, "one", msgs[0].Message.Content)
	assert.Equal(t, "two", msgs[1].Message.Content)
}

func TestPersistentMessageIDsHarnessFinalization(t *testing.T) {
	t.Parallel()
	store, err := sqlitestore.New(t.Context(), filepath.Join(t.TempDir(), "session.db"))
	require.NoError(t, err)
	defer func() { require.NoError(t, store.Close()) }()
	sess := session.New()
	require.NoError(t, store.AddSession(t.Context(), sess))
	obs := newPersistenceObserver(store)
	obs.OnEvent(t.Context(), sess, AgentChoiceReasoning("root", sess.ID, "thought", "harness-id"))
	obs.OnEvent(t.Context(), sess, AgentChoice("root", sess.ID, "answer", "harness-id"))
	r := &LocalRuntime{now: time.Now}
	r.recordHarnessAssistantMessage(sess, agent.New("root", "test"), "answer", "thought", "harness-id", "harness", nil, 0, EventSinkFunc(func(ev Event) { obs.OnEvent(t.Context(), sess, ev) }))
	saved, err := store.GetSession(t.Context(), sess.ID)
	require.NoError(t, err)
	msgs := saved.OwnMessages()
	require.Len(t, msgs, 1)
	assert.Equal(t, "harness-id", msgs[0].Message.MessageID)
	assert.Equal(t, "thought", msgs[0].Message.ReasoningContent)
}
