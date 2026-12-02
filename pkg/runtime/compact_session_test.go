package runtime

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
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

	var err error
	events := collect(func(sink EventSink) { err = rt.CompactSession(t.Context(), sess, "", sink) })
	require.NoError(t, err)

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

	var err error
	events := collect(func(sink EventSink) { err = rt.CompactSession(t.Context(), sess, "", sink) })
	require.ErrorIs(t, err, ErrCompactionInProgress)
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
	events := collect(func(sink EventSink) { _ = rt.CompactSession(ctx, sess, "", sink) })

	for _, e := range events {
		_, isSummary := e.(*SessionSummaryEvent)
		assert.False(t, isSummary, "no summary must be applied")
	}
	assert.Empty(t, storedSummaries(t, store, sess.ID))
	assert.Empty(t, sess.LastSummary())
}
