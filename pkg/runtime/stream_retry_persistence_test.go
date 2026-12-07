package runtime

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/modelerrors"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/sqliteutil"
	"github.com/docker/docker-agent/pkg/team"
	"github.com/docker/docker-agent/pkg/tools"
)

type failingReplyStream struct {
	*mockStream

	err error
}

func (s *failingReplyStream) Recv() (chat.MessageStreamResponse, error) {
	delta, err := s.mockStream.Recv()
	if errors.Is(err, io.EOF) {
		return delta, s.err
	}
	return delta, err
}

func TestOverflowRetryPersistsOnlyActualReplacement(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name               string
		maxIterations      int
		retryReply         string
		wantPrimaryCalls   int
		wantAnswer         string
		wantPartialVisible bool
	}{
		{
			name:               "iteration cap",
			maxIterations:      1,
			retryReply:         "unused",
			wantPrimaryCalls:   1,
			wantAnswer:         "Execution stopped after reaching the configured max_iterations limit (1).",
			wantPartialVisible: true,
		},
		{
			name:               "retry after compaction",
			maxIterations:      2,
			retryReply:         "replacement answer",
			wantPrimaryCalls:   2,
			wantAnswer:         "replacement answer",
			wantPartialVisible: false,
		},
		{
			name:             "usage-only retry",
			maxIterations:    2,
			wantPrimaryCalls: 2,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			store := openSessionStore(t, filepath.Join(t.TempDir(), "session.db"))
			primary := &queueProvider{id: "test/main", streams: []chat.MessageStream{
				&failingReplyStream{
					mockStream: newStreamBuilder().AddContent("unfinished answer").Build(),
					err:        modelerrors.NewContextOverflowError(errors.New("context window exceeded")),
				},
				newStreamBuilder().AddContent(tc.retryReply).AddStopWithUsage(12, 3).Build(),
			}}
			summarizer := &queueProvider{id: "test/summary", streams: []chat.MessageStream{
				newStreamBuilder().AddContent("compacted context").AddStopWithUsage(15, 3).Build(),
			}}
			root := agent.New("root", "test", agent.WithModel(primary), agent.WithCompactionModel(summarizer))
			rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root)), WithSessionStore(store),
				WithModelStore(mockModelStoreWithLimit{limit: 100_000}), WithSessionCompaction(true))
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, rt.Close()) })

			sess := session.New(session.WithUserMessage("prompt"), session.WithMaxIterations(tc.maxIterations), session.WithNonInteractive(true))
			queuedReplies := len(primary.streams)
			requireNoErrorEvents(t, drainRunStream(t, rt, sess))
			require.Equal(t, tc.wantPrimaryCalls, queuedReplies-len(primary.streams))
			reloaded, err := store.GetSession(t.Context(), sess.ID)
			require.NoError(t, err)
			require.Equal(t, "compacted context", reloaded.LastSummary())
			raw := reloaded.GetAllMessages()
			require.Len(t, raw, 3)
			assert.Equal(t, "unfinished answer", raw[1].Message.Content)
			assert.Equal(t, tc.wantAnswer, raw[2].Message.Content)
			wantVisible := raw
			var wantRetryOf string
			if !tc.wantPartialVisible {
				wantVisible = []session.Message{raw[0]}
				if tc.wantAnswer != "" {
					wantVisible = append(wantVisible, raw[2])
				}
				wantRetryOf = raw[1].Message.MessageID
				synctest.Test(t, func(t *testing.T) {
					assert.Equal(t, sess.GetMessages(root), reloaded.GetMessages(root))
				})
			}
			assert.Equal(t, wantRetryOf, raw[2].Message.RetryOf)
			assert.Equal(t, wantVisible, reloaded.OwnMessages())
		})
	}
}

func TestEmptyStreamRetryPersistsCompletion(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		content string
		usage   bool
	}{
		{name: "empty with usage", usage: true},
		{name: "empty without usage"},
		{name: "whitespace with usage", content: " \n ", usage: true},
		{name: "whitespace without usage", content: " \n "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			store := openSessionStore(t, filepath.Join(t.TempDir(), "session.db"))
			retry := newStreamBuilder().AddContent(tc.content)
			if tc.usage {
				retry.AddStopWithUsage(12, 3)
			}
			model := &queueProvider{id: "test/main", streams: []chat.MessageStream{
				&failingReplyStream{mockStream: newStreamBuilder().AddContent("first partial").Build(), err: io.ErrUnexpectedEOF},
				retry.Build(),
			}}
			root := agent.New("root", "test", agent.WithModel(model), agent.WithFallbackRetries(1))
			rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root)), WithSessionStore(store))
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, rt.Close()) })

			sess := session.New(session.WithUserMessage("prompt"))
			requireNoErrorEvents(t, drainRunStream(t, rt, sess))
			require.Empty(t, model.streams)
			reloaded, err := store.GetSession(t.Context(), sess.ID)
			require.NoError(t, err)
			raw := reloaded.GetAllMessages()
			require.Len(t, raw, 3)
			require.Equal(t, "first partial", raw[1].Message.Content)
			assert.Equal(t, raw[1].Message.MessageID, raw[2].Message.RetryOf)
			assert.Empty(t, raw[2].Message.Content)
			assert.Equal(t, tc.usage, raw[2].Message.Usage != nil)

			assert.Equal(t, raw[:1], reloaded.OwnMessages())
			assert.Equal(t, sess.GetMessages(root), reloaded.GetMessages(root))
			assert.Equal(t, 1, reloaded.OwnMessageCount())
			compaction, _, count := reloaded.CompactionInput()
			assert.Equal(t, 1, count)
			assert.Len(t, compaction, 1)
		})
	}
}

func TestStreamRetryWaitsForOutputBeforeReplacingPartial(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	store := openSessionStore(t, filepath.Join(t.TempDir(), "session.db"))
	sess := session.New()
	require.NoError(t, store.AddSession(ctx, sess))
	obs := newPersistenceObserver(store)
	obs.OnEvent(ctx, sess, AgentChoice("root", sess.ID, "first partial", "first"))
	retry := retryStreamEvents(EventSinkFunc(func(e Event) { obs.OnEvent(ctx, sess, e) }), "first")

	retry.Emit(AgentChoice("root", sess.ID, " \n ", "retry"))
	saved, err := store.GetSession(ctx, sess.ID)
	require.NoError(t, err)
	require.Len(t, saved.GetAllMessages(), 1)
	assert.Equal(t, "first partial", saved.GetLastAssistantMessageContent())

	retry.Emit(AgentChoiceReasoning("root", sess.ID, "new reasoning", "retry"))
	saved, err = store.GetSession(ctx, sess.ID)
	require.NoError(t, err)
	visible := saved.OwnMessages()
	require.Len(t, visible, 1)
	assert.Equal(t, "new reasoning", visible[0].Message.ReasoningContent)

	retry.Emit(AgentChoice("root", sess.ID, "replacement", "retry"))
	saved, err = store.GetSession(ctx, sess.ID)
	require.NoError(t, err)
	raw := saved.GetAllMessages()
	require.Len(t, raw, 2)
	assert.Equal(t, " \n replacement", raw[1].Message.Content)
	assert.Equal(t, "first", raw[1].Message.RetryOf)
	assert.Equal(t, "replacement", saved.GetLastAssistantMessageContent())
}

func TestStreamRetryReasoningResetKeepsPreviousPartialOnFailure(t *testing.T) {
	t.Parallel()
	store := openSessionStore(t, filepath.Join(t.TempDir(), "session.db"))
	first := newStreamBuilder().AddContent("first partial").Build()
	retry := newStreamBuilder().
		AddReasoning("discarded reasoning").
		AddServerFallback("test/main", "test/fallback").
		Build()
	model := &queueProvider{id: "test/main", streams: []chat.MessageStream{
		&failingReplyStream{mockStream: first, err: io.ErrUnexpectedEOF},
		&failingReplyStream{mockStream: retry, err: io.ErrUnexpectedEOF},
	}}
	root := agent.New("root", "test", agent.WithModel(model), agent.WithFallbackRetries(1))
	rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root)), WithSessionStore(store))
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, rt.Close()) })

	sess := session.New(session.WithUserMessage("prompt"))
	events := drainRunStream(t, rt, sess)
	require.True(t, hasEventOfType[*AgentChoiceReasoningResetEvent](events))
	require.True(t, hasEventOfType[*ErrorEvent](events))

	reloaded, err := store.GetSession(t.Context(), sess.ID)
	require.NoError(t, err)
	raw := reloaded.GetAllMessages()
	require.Len(t, raw, 3)
	assert.Equal(t, "first partial", raw[1].Message.Content)
	assert.Empty(t, raw[2].Message.ReasoningContent)
	assert.Equal(t, raw[1].Message.MessageID, raw[2].Message.RetryOf)
	assert.Equal(t, raw[:2], reloaded.OwnMessages())
	prompt := reloaded.GetMessages(root)
	require.Len(t, prompt, 3)
	assert.Equal(t, "first partial", prompt[2].Content)
}

func TestSQLiteRetryInsertFailure(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		retryText   string
		replacement bool
	}{
		{name: "failed replacement leaves the partial reply", retryText: "unwritable reply"},
		{name: "failed empty retry leaves the partial reply"},
		{name: "tool-only fallback replaces a partial reply after a failed retry write", retryText: "unwritable reply", replacement: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			db, err := sqliteutil.OpenDB(ctx, filepath.Join(t.TempDir(), "session.db"))
			require.NoError(t, err)
			store, err := session.NewSQLiteSessionStoreFromDB(ctx, db)
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, store.Close()) })
			_, err = db.ExecContext(ctx, `
				CREATE TRIGGER fail_retry_insert
				BEFORE INSERT ON session_items
				WHEN NEW.item_type = 'message' AND json_extract(NEW.message_json, '$.retry_of') IS NOT NULL
					AND json_extract(NEW.message_json, '$.content') IN ('', 'unwritable reply')
					AND json_extract(NEW.message_json, '$.tool_calls') IS NULL
				BEGIN
					SELECT RAISE(ABORT, 'injected retry insert failure');
				END`)
			require.NoError(t, err)

			first := &failingReplyStream{mockStream: newStreamBuilder().AddContent("first partial").Build(), err: io.ErrUnexpectedEOF}
			second := newStreamBuilder().AddContent(tc.retryText)
			primary := &queueProvider{id: "test/main", streams: []chat.MessageStream{first}}
			opts := []agent.Opt{agent.WithModel(primary), agent.WithFallbackRetries(1)}
			if tc.replacement {
				primary.streams = append(primary.streams, &failingReplyStream{
					mockStream: second.Build(),
					err:        modelerrors.NewContextOverflowError(errors.New("context window exceeded")),
				})
				fallback := &queueProvider{id: "test/fallback", streams: []chat.MessageStream{
					newStreamBuilder().AddToolCallName("call", "lookup").AddToolCallArguments("call", "{}").AddToolCallStopWithUsage(12, 3).Build(),
					newStreamBuilder().AddContent("done").AddStopWithUsage(15, 3).Build(),
				}}
				opts = append(opts, agent.WithFallbackModel(fallback), agent.WithToolSets(newStubToolSet(nil, []tools.Tool{{
					Name: "lookup",
					Handler: func(context.Context, tools.ToolCall, tools.Runtime) (*tools.ToolCallResult, error) {
						return tools.ResultSuccess("found"), nil
					},
				}}, nil)))
			} else {
				primary.streams = append(primary.streams, second.AddStopWithUsage(12, 3).Build())
			}
			root := agent.New("root", "test", opts...)
			rt, err := NewLocalRuntime(ctx, team.New(team.WithAgents(root)), WithSessionStore(store),
				WithModelStore(mockModelStore{}), WithSessionCompaction(false))
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, rt.Close()) })

			sess := session.New(session.WithUserMessage("prompt"), session.WithToolsApproved(true))
			requireNoErrorEvents(t, drainRunStream(t, rt, sess))
			require.Empty(t, primary.streams)

			reloaded, err := store.GetSession(ctx, sess.ID)
			require.NoError(t, err)
			raw := reloaded.GetAllMessages()
			if tc.replacement {
				require.Len(t, raw, 5)
				assert.Equal(t, "first partial", raw[1].Message.Content)
				assert.Equal(t, raw[1].Message.MessageID, raw[2].Message.RetryOf)
				require.Len(t, raw[2].Message.ToolCalls, 1)
				assert.Equal(t, "found", raw[3].Message.Content)
				assert.Equal(t, "done", raw[4].Message.Content)
				assert.Empty(t, raw[4].Message.RetryOf, "the model step after a tool result is a new step")
				history := reloaded.GetMessages(root)
				require.Len(t, history, 5)
				assert.Equal(t, raw[2].Message.ToolCalls, history[2].ToolCalls)
				assert.Equal(t, "found", history[3].Content)
				assert.Equal(t, "done", history[4].Content)
			} else {
				require.Len(t, raw, 2)
				assert.Equal(t, "first partial", raw[1].Message.Content)
				live := sess.GetAllMessages()
				require.Len(t, live, 2)
				assert.Equal(t, raw[1].Message.MessageID, live[1].Message.RetryOf)
				assert.Contains(t, reloaded.GetMessages(root), raw[1].Message)
			}
		})
	}
}

func TestDurableRetrySurvivesCheckpointRollback(t *testing.T) {
	t.Parallel()
	store := durableStore(t)
	id := leftAt(t, store, checkpoint{Phase: phaseModel, State: runState{PrevAgentName: "root", RetryOf: "first"}},
		session.NewAgentMessage("root", &chat.Message{Role: chat.MessageRoleAssistant, MessageID: "first", Content: "kept partial"}))
	_, err := store.AddMessage(t.Context(), id, session.NewAgentMessage("root", &chat.Message{
		Role: chat.MessageRoleAssistant, MessageID: "retry", RetryOf: "first", Content: "uncheckpointed partial",
	}))
	require.NoError(t, err)
	before, err := store.GetSession(t.Context(), id)
	require.NoError(t, err)
	assert.Equal(t, "uncheckpointed partial", before.GetLastAssistantMessageContent())
	require.Len(t, before.OwnMessages(), 2)

	_, err = store.(session.RunStore).ResumeRun(t.Context(), id)
	require.NoError(t, err)
	rolledBack, err := store.GetSession(t.Context(), id)
	require.NoError(t, err)
	assert.Equal(t, "kept partial", rolledBack.GetLastAssistantMessageContent())
	require.Len(t, rolledBack.OwnMessages(), 2)

	model := &transcriptProvider{}
	root := rootAgent(model)
	rt := durableRuntime(t, store, root)
	requireNoErrorEvents(t, continued(t, rt, id))

	requests := model.received()
	require.Len(t, requests, 1)
	require.Len(t, requests[0], 1, "the active retry resumes the original model step")
	assert.Equal(t, "build it", requests[0][0].Content)
	reloaded, err := store.GetSession(t.Context(), id)
	require.NoError(t, err)
	raw := reloaded.GetAllMessages()
	require.Len(t, raw, 3)
	assert.Equal(t, "kept partial", raw[1].Message.Content)
	assert.Equal(t, "done", raw[2].Message.Content)
	assert.Equal(t, raw[1].Message.MessageID, raw[2].Message.RetryOf)
	assert.Equal(t, []session.Message{raw[0], raw[2]}, reloaded.OwnMessages())
}
