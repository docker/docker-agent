package runtime

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/hooks"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/team"
)

func newCompactSessionRuntime(t *testing.T, summary string) (*LocalRuntime, session.Store, *session.Session) {
	t.Helper()
	store := session.NewInMemorySessionStore()
	stream := newStreamBuilder().AddContent(summary).AddStopWithUsage(1, 1).Build()
	prov := &queueProvider{id: "test/mock-model", streams: []chat.MessageStream{stream}}
	root := agent.New("root", "test", agent.WithModel(prov))
	rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root)),
		WithSessionCompaction(false), WithSessionStore(store),
		WithModelStore(mockModelStoreWithLimit{limit: 100_000}))
	require.NoError(t, err)

	sess := session.New(session.WithMessages([]session.Item{
		session.NewMessageItem(session.UserMessage("hi")),
		session.NewMessageItem(&session.Message{Message: chat.Message{Role: chat.MessageRoleAssistant, Content: "hello"}}),
	}))
	require.NoError(t, store.AddSession(t.Context(), sess))
	return rt, store, sess
}

func collect(run func(EventSink)) []Event {
	ch := make(chan Event, 64)
	run(NewChannelSink(ch))
	close(ch)
	var out []Event
	for e := range ch {
		out = append(out, e)
	}
	return out
}

func storedSummaries(t *testing.T, store session.Store, id string) []string {
	t.Helper()
	sess, err := store.GetSession(t.Context(), id)
	require.NoError(t, err)
	var out []string
	for _, item := range sess.Messages {
		if item.Summary != "" {
			out = append(out, item.Summary)
		}
	}
	return out
}

func TestLocalRuntimeCompactSession_Applies(t *testing.T) {
	t.Parallel()
	rt, store, sess := newCompactSessionRuntime(t, "the summary")

	sess.SetUsage(5_000, 700)
	var (
		res *CompactionResult
		err error
	)
	events := collect(func(sink EventSink) { res, err = rt.CompactSession(t.Context(), sess, "", sink) })
	require.NoError(t, err)
	require.NotNil(t, res)
	assert.Equal(t, CompactionCompacted, res.Status)
	assert.Empty(t, res.SkipReason)
	require.NoError(t, res.Err)
	assert.Equal(t, "the summary", res.Summary)
	assert.Equal(t, int64(5_000), res.InputTokensBefore)
	assert.Equal(t, int64(700), res.OutputTokensBefore)
	assert.Less(t, res.InputTokensAfter, res.InputTokensBefore)
	assert.Zero(t, res.OutputTokensAfter)

	var summary, usage bool
	for _, e := range events {
		switch e.(type) {
		case *SessionSummaryEvent:
			summary = true
		case *TokenUsageEvent:
			usage = true
		case *ErrorEvent:
			t.Fatalf("unexpected error event: %+v", e)
		}
	}
	assert.True(t, summary, "a SessionSummaryEvent must be emitted")
	assert.True(t, usage, "a TokenUsageEvent must be emitted")
	assert.Equal(t, []string{"the summary"}, storedSummaries(t, store, sess.ID))
}

// TestLocalRuntimeCompactSession_InProgress: CompactSession returns the
// precondition error, while Summarize keeps reporting it as an ErrorEvent.
func TestLocalRuntimeCompactSession_InProgress(t *testing.T) {
	t.Parallel()
	rt, _, sess := newCompactSessionRuntime(t, "unused")
	require.True(t, rt.acquireCompaction(sess.ID))

	var (
		res *CompactionResult
		err error
	)
	events := collect(func(sink EventSink) { res, err = rt.CompactSession(t.Context(), sess, "", sink) })
	require.ErrorIs(t, err, ErrCompactionInProgress)
	assert.Nil(t, res)
	assert.Empty(t, events, "CompactSession must not emit the precondition error")

	events = collect(func(sink EventSink) { rt.Summarize(t.Context(), sess, "", sink) })
	require.Len(t, events, 1)
	errEvent, ok := events[0].(*ErrorEvent)
	require.True(t, ok, "Summarize must emit an ErrorEvent, got %T", events[0])
	assert.Equal(t, ErrCompactionInProgress.Error(), errEvent.Error)
}

// TestLocalRuntimeCompactSession_CanceledDoesNotPersist: a compaction whose
// caller gave up (e.g. the session was deleted) never persists its summary.
func TestLocalRuntimeCompactSession_CanceledDoesNotPersist(t *testing.T) {
	t.Parallel()
	rt, store, sess := newCompactSessionRuntime(t, "too late")

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	var res *CompactionResult
	events := collect(func(sink EventSink) { res, _ = rt.CompactSession(ctx, sess, "", sink) })
	require.NotNil(t, res)
	assert.Equal(t, CompactionFailed, res.Status)
	require.Error(t, res.Err)

	for _, e := range events {
		_, isSummary := e.(*SessionSummaryEvent)
		assert.False(t, isSummary, "no summary must be applied")
	}
	assert.Empty(t, storedSummaries(t, store, sess.ID))
	assert.Empty(t, sess.LastSummary())
}

func TestLocalRuntimeCompactSession_NothingToCompact(t *testing.T) {
	t.Parallel()
	rt, _, _ := newCompactSessionRuntime(t, "unused")
	empty := session.New()

	res, err := rt.CompactSession(t.Context(), empty, "", NewChannelSink(make(chan Event, 64)))
	require.NoError(t, err)
	assert.Equal(t, CompactionSkipped, res.Status)
	assert.Equal(t, CompactionSkipNothingToCompact, res.SkipReason)
}

func TestLocalRuntimeCompactSession_HookVeto(t *testing.T) {
	t.Parallel()
	reg := hooks.NewRegistry()
	require.NoError(t, reg.RegisterBuiltin("veto", func(context.Context, *hooks.Input, []string) (*hooks.Output, error) {
		return &hooks.Output{Decision: hooks.DecisionBlockValue, Reason: "no"}, nil
	}))
	prov := &queueProvider{id: "test/mock-model"}
	root := agent.New("root", "test", agent.WithModel(prov), agent.WithHooks(&latest.HooksConfig{
		PreCompact: []latest.HookDefinition{{Type: "builtin", Command: "veto"}},
	}))
	rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root)),
		WithSessionCompaction(false), WithHooksRegistry(reg),
		WithModelStore(mockModelStoreWithLimit{limit: 100_000}))
	require.NoError(t, err)
	sess := session.New(session.WithUserMessage("hi"))

	res, err := rt.CompactSession(t.Context(), sess, "", NewChannelSink(make(chan Event, 64)))
	require.NoError(t, err)
	assert.Equal(t, CompactionSkipped, res.Status)
	assert.Equal(t, CompactionSkipVetoed, res.SkipReason)
}

// TestLocalRuntimeCompactSession_CommitGuard: the guard wraps the persist
// step, and a refusal fails the compaction without applying it.
func TestLocalRuntimeCompactSession_CommitGuard(t *testing.T) {
	t.Parallel()

	t.Run("commits through the guard", func(t *testing.T) {
		t.Parallel()
		rt, store, sess := newCompactSessionRuntime(t, "guarded")
		var calls int
		var released bool
		guard := WithCompactionCommitGuard(func() (func(), error) {
			calls++
			return func() { released = true }, nil
		})
		res, err := rt.CompactSession(t.Context(), sess, "", NewChannelSink(make(chan Event, 64)), guard)
		require.NoError(t, err)
		assert.Equal(t, CompactionCompacted, res.Status)
		assert.Equal(t, 1, calls)
		assert.True(t, released, "the guard must be released after the commit")
		assert.Equal(t, []string{"guarded"}, storedSummaries(t, store, sess.ID))
	})

	t.Run("refusal fails the compaction", func(t *testing.T) {
		t.Parallel()
		rt, store, sess := newCompactSessionRuntime(t, "refused")
		refused := errors.New("session is being deleted")
		guard := WithCompactionCommitGuard(func() (func(), error) { return nil, refused })
		res, err := rt.CompactSession(t.Context(), sess, "", NewChannelSink(make(chan Event, 64)), guard)
		require.NoError(t, err)
		assert.Equal(t, CompactionFailed, res.Status)
		require.ErrorIs(t, res.Err, refused)
		assert.Empty(t, storedSummaries(t, store, sess.ID))
		assert.Empty(t, sess.LastSummary())
	})
}

func TestLocalRuntimeTakeQueuedMessage(t *testing.T) {
	t.Parallel()
	rt, _, _ := newCompactSessionRuntime(t, "unused")
	ctx := t.Context()

	_, _, ok := rt.TakeQueuedMessage(ctx)
	assert.False(t, ok)

	require.NoError(t, rt.FollowUp(ctx, QueuedMessage{Content: "f1"}))
	require.NoError(t, rt.FollowUp(ctx, QueuedMessage{Content: "f2"}))
	require.NoError(t, rt.Steer(ctx, QueuedMessage{Content: "s1"}))

	msg, kind, ok := rt.TakeQueuedMessage(ctx)
	require.True(t, ok)
	assert.Equal(t, "s1", msg.Content, "steer messages come first")
	assert.Equal(t, QueueSteer, kind)

	msg, kind, ok = rt.TakeQueuedMessage(ctx)
	require.True(t, ok)
	assert.Equal(t, "f1", msg.Content)
	assert.Equal(t, QueueFollowUp, kind)

	// Giving it back restores it at the front of its own queue.
	require.NoError(t, rt.RequeueQueuedMessage(ctx, msg, kind))
	assert.Equal(t, 2, rt.QueueStatus().FollowupDepth)
	assert.Zero(t, rt.QueueStatus().SteerDepth)
	msg, kind, ok = rt.TakeQueuedMessage(ctx)
	require.True(t, ok)
	assert.Equal(t, "f1", msg.Content, "requeue must preserve order")
	assert.Equal(t, QueueFollowUp, kind)

	require.Error(t, rt.RequeueQueuedMessage(ctx, msg, "bogus"))
}

// compactErr drops the outcome of compactWithReason for tests that only
// check its error.
func compactErr(_ compactOutcome, err error) error { return err }
