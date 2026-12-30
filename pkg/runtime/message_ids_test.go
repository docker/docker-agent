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
	"github.com/docker/docker-agent/pkg/prompt"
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
	msgs := saved.GetAllMessages()
	require.Len(t, msgs, 3)
	assert.Equal(t, "attempt-one", msgs[0].Message.MessageID)
	assert.Equal(t, "partial", msgs[0].Message.Content)
	assert.Equal(t, "attempt-two", msgs[1].Message.MessageID)
	assert.Equal(t, "think", msgs[1].Message.ReasoningContent)
	assert.Equal(t, "attempt-three", msgs[2].Message.MessageID)
	assert.Equal(t, "unfinished", msgs[2].Message.Content)

	history := prompt.Messages(saved, root)
	assert.Contains(t, history, msgs[0].Message, "a different message ID alone does not indicate a retry")
	assert.Contains(t, history, msgs[2].Message, "an interrupted stream with no replacement remains available")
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
			assert.Equal(t, prompt.Messages(live, a), prompt.Messages(reloaded, a))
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
		history := prompt.Messages(reloaded, a)
		assert.Equal(t, prompt.Messages(live, a), history)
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
	user := session.UserMessage("build it")
	live.AddMessage(user)
	_, err := store.AddMessage(ctx, live.ID, user)
	require.NoError(t, err)
	r := &LocalRuntime{sessionStore: store}
	root := agent.New("root", "test")
	draft := r.newAnswerDraft(live, root.Name())
	draft.begin("first")
	draft.addContent(ctx, "half an answer")
	draft.retryOf = "first"
	draft.begin("second")
	draft.addReasoning(ctx, "another attempt")

	reply.Role = chat.MessageRoleAssistant
	reply.MessageID = "last"
	reply.RetryOf = "first"
	draft.begin(reply.MessageID)
	draft.addContent(ctx, reply.Content)
	events := EventSinkFunc(func(Event) {})
	r.addAgentMessage(ctx, live, root, draft, &reply, events)
	for _, call := range reply.ToolCalls {
		result := &chat.Message{Role: chat.MessageRoleTool, ToolCallID: call.ID, Content: "found"}
		r.addAgentMessage(ctx, live, root, nil, result, events)
	}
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
	r.recordHarnessAssistantMessage(t.Context(), sess, agent.New("root", "test"), draft, "answer", "thought", "harness-id", "harness", nil, nil, EventSinkFunc(func(Event) {}))
	saved, err := store.GetSession(t.Context(), sess.ID)
	require.NoError(t, err)
	msgs := saved.OwnMessages()
	require.Len(t, msgs, 1)
	assert.Equal(t, "harness-id", msgs[0].Message.MessageID)
	assert.Equal(t, "thought", msgs[0].Message.ReasoningContent)
}
