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
			live, store := persistRetryHistory(t, reply)
			reloaded, err := store.GetSession(t.Context(), live.ID)
			require.NoError(t, err)
			raw := reloaded.GetAllMessages()
			require.Len(t, raw, len(live.GetAllMessages())+2)
			assert.Equal(t, "half an answer", raw[1].Message.Content)
			assert.Equal(t, "another attempt", raw[2].Message.ReasoningContent)

			a := agent.New("root", "test")
			assert.Equal(t, live.GetMessages(a), reloaded.GetMessages(a))
			assert.Equal(t, live.VisibleExchanges(), reloaded.VisibleExchanges())
			assert.Equal(t, live.OwnMessageCount(), reloaded.OwnMessageCount())
			assert.Len(t, reloaded.OwnMessages(), live.OwnMessageCount())

			t.Run("compaction input", func(t *testing.T) {
				messages, indices, count := live.CompactionInput()
				storedMessages, storedIndices, storedCount := reloaded.CompactionInput()
				assert.Equal(t, messages, storedMessages)
				assert.Equal(t, indices, storedIndices)
				assert.Equal(t, count, storedCount)
			})
		})
	}
}

func TestReloadedCompactionAfterStreamRetry(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	live, store := persistRetryHistory(t, chat.Message{FinishReason: chat.FinishReasonStop, Content: "the whole answer"})
	summary := session.Item{Summary: "turn complete", FirstKeptEntry: 1}
	live.ApplyCompaction(0, 0, summary)
	require.NoError(t, store.AddSummary(ctx, live.ID, summary))
	for _, instruction := range []string{"original", "updated"} {
		require.True(t, live.PrepareInstructionContext([]session.InstructionSource{{Key: "test", Content: instruction, Available: true}}))
	}
	require.NoError(t, store.UpdateSession(ctx, live))
	next := session.UserMessage("continue")
	live.AddMessage(next)
	_, err := store.AddMessage(ctx, live.ID, next)
	require.NoError(t, err)
	reloaded, err := store.GetSession(ctx, live.ID)
	require.NoError(t, err)

	state := reloaded.InstructionContextSnapshot()
	require.NotNil(t, state)
	require.Len(t, state.Updates, 1)
	assert.Equal(t, 3, state.Updates[0].Position)
	a := agent.New("root", "test")
	// The synthetic summary is timestamped when the prompt is built.
	synctest.Test(t, func(t *testing.T) {
		history := reloaded.GetMessages(a)
		assert.Equal(t, live.GetMessages(a), history)
		require.Len(t, history, 6)
		assert.Equal(t, session.SummaryMessageContent(summary.Summary), history[2].Content)
		assert.Equal(t, "the whole answer", history[3].Content)
		assert.Equal(t, state.Updates[0].Content, history[4].Content)
		assert.Equal(t, "continue", history[5].Content)
	})
}

func TestSideQueryAfterStreamRetry(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	live, store := persistRetryHistory(t, chat.Message{FinishReason: chat.FinishReasonStop, Content: "the whole answer"})
	summary := session.Item{Summary: "turn complete", FirstKeptEntry: 1}
	live.ApplyCompaction(0, 0, summary)
	require.NoError(t, store.AddSummary(ctx, live.ID, summary))
	reloaded, err := store.GetSession(ctx, live.ID)
	require.NoError(t, err)

	server := anthropictest.NewServer(t, anthropictest.TextReply("side", "ok", 10))
	rt := claude5Runtime(t, server, nil, store)
	for _, sess := range []*session.Session{live, reloaded} {
		q, err := rt.PrepareSideQuery(ctx, sess)
		require.NoError(t, err)
		require.NoError(t, q.Run(ctx, "What happened?", func(string) {}))
	}
	requests := server.Requests()
	require.Len(t, requests, 2)
	assert.Contains(t, requests[1].Raw, summary.Summary)
	assert.Contains(t, requests[1].Raw, "the whole answer")
	assert.NotContains(t, requests[1].Raw, "half an answer")
	assert.Equal(t, requests[0].Body["messages"], requests[1].Body["messages"])
}

func persistRetryHistory(t *testing.T, reply chat.Message) (*session.Session, session.Store) {
	t.Helper()
	ctx := t.Context()
	store := openSessionStore(t, filepath.Join(t.TempDir(), "session.db"))
	live := session.New()
	require.NoError(t, store.AddSession(ctx, live))
	obs := newPersistenceObserver(store)
	user := session.UserMessage("build it")
	live.AddMessage(user)
	_, err := store.AddMessage(ctx, live.ID, user)
	require.NoError(t, err)
	obs.OnEvent(ctx, live, AgentChoice("root", live.ID, "half an answer", "first"))
	retryEvents := retryStreamEvents(EventSinkFunc(func(e Event) { obs.OnEvent(ctx, live, e) }), "first")
	retryEvents.Emit(AgentChoiceReasoning("root", live.ID, "another attempt", "second"))

	reply.Role = chat.MessageRoleAssistant
	reply.MessageID = "last"
	reply.RetryOf = "first"
	if reply.Content != "" {
		retryEvents.Emit(AgentChoice("root", live.ID, reply.Content, reply.MessageID))
	}
	final := session.NewAgentMessage("root", &reply)
	live.AddMessage(final)
	obs.OnEvent(ctx, live, MessageAdded(live.ID, final, "root"))
	for _, call := range reply.ToolCalls {
		result := session.NewAgentMessage("root", &chat.Message{Role: chat.MessageRoleTool, ToolCallID: call.ID, Content: "found"})
		live.AddMessage(result)
		obs.OnEvent(ctx, live, MessageAdded(live.ID, result, "root"))
	}
	require.NoError(t, obs.Err())
	return live, store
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
