package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/trace"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/compaction"
	"github.com/docker/docker-agent/pkg/config"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/hooks"
	"github.com/docker/docker-agent/pkg/httpclient"
	"github.com/docker/docker-agent/pkg/model/provider"
	providerbase "github.com/docker/docker-agent/pkg/model/provider/base"
	"github.com/docker/docker-agent/pkg/modelsdev"
	"github.com/docker/docker-agent/pkg/prompt"
	"github.com/docker/docker-agent/pkg/runtime/compactor"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/team"
	"github.com/docker/docker-agent/pkg/tools"
	agenttool "github.com/docker/docker-agent/pkg/tools/builtin/agent"
	"github.com/docker/docker-agent/pkg/tools/builtin/backgroundjobs"
)

// TestSessionGetMessages_WithFirstKeptEntry covers the session-side
// reconstruction of a compacted conversation: when a Summary item has
// FirstKeptEntry set, the session's GetMessages must surface the summary
// followed by the kept tail. This is what makes the compactor's
// FirstKeptEntry actually work in the next LLM turn.
func TestSessionGetMessages_WithFirstKeptEntry(t *testing.T) {
	t.Parallel()

	items := []session.Item{
		session.NewMessageItem(&session.Message{
			Message: chat.Message{Role: chat.MessageRoleUser, Content: "m1"},
		}),
		session.NewMessageItem(&session.Message{
			Message: chat.Message{Role: chat.MessageRoleAssistant, Content: "m2"},
		}),
		session.NewMessageItem(&session.Message{
			Message: chat.Message{Role: chat.MessageRoleUser, Content: "m3"},
		}),
		session.NewMessageItem(&session.Message{
			Message: chat.Message{Role: chat.MessageRoleAssistant, Content: "m4"},
		}),
		session.NewMessageItem(&session.Message{
			Message: chat.Message{Role: chat.MessageRoleUser, Content: "m5"},
		}),
	}

	// Add summary that says "first kept entry is index 3" (m4).
	// So we expect: [system...] + [summary] + [m4, m5]
	items = append(items, session.Item{
		Summary:        "This is a summary of m1-m3",
		FirstKeptEntry: 3, // index of m4 in the Messages slice
	})

	sess := session.New(session.WithMessages(items))
	a := agent.New("test", "test instruction")

	messages := prompt.Messages(sess, a)

	var conversationMessages []chat.Message
	for _, msg := range messages {
		if msg.Role != chat.MessageRoleSystem {
			conversationMessages = append(conversationMessages, msg)
		}
	}

	require.Len(t, conversationMessages, 3, "expected summary + 2 kept messages")
	assert.Contains(t, conversationMessages[0].Content, "Session Summary:")
	assert.Equal(t, "m4", conversationMessages[1].Content)
	assert.Equal(t, "m5", conversationMessages[2].Content)
}

// TestSessionGetMessages_SummaryWithoutFirstKeptEntry pins backward
// compatibility: a summary with no FirstKeptEntry must still work, with
// the conversation continuing from messages that follow the summary item.
func TestSessionGetMessages_SummaryWithoutFirstKeptEntry(t *testing.T) {
	t.Parallel()

	items := []session.Item{
		session.NewMessageItem(&session.Message{
			Message: chat.Message{Role: chat.MessageRoleUser, Content: "m1"},
		}),
		session.NewMessageItem(&session.Message{
			Message: chat.Message{Role: chat.MessageRoleAssistant, Content: "m2"},
		}),
		{Summary: "This is a summary"},
		session.NewMessageItem(&session.Message{
			Message: chat.Message{Role: chat.MessageRoleUser, Content: "m3"},
		}),
	}

	sess := session.New(session.WithMessages(items))
	a := agent.New("test", "test instruction")

	messages := prompt.Messages(sess, a)

	var conversationMessages []chat.Message
	for _, msg := range messages {
		if msg.Role != chat.MessageRoleSystem {
			conversationMessages = append(conversationMessages, msg)
		}
	}

	require.Len(t, conversationMessages, 2)
	assert.Contains(t, conversationMessages[0].Content, "Session Summary:")
	assert.Equal(t, "m3", conversationMessages[1].Content)
}

// TestDoCompactBeforeHookDeniesSkipsCompaction verifies that a
// before_compaction hook returning exit code 2 (deny) prevents any
// compaction work: no SessionCompactionEvent, no Summary item appended
// to the session, and no model call.
func TestDoCompactBeforeHookDeniesSkipsCompaction(t *testing.T) {
	t.Parallel()

	if runtime.GOOS == "windows" {
		t.Skip("skipping test relying on POSIX shell commands on Windows")
	}

	denyingHooks := &latest.HooksConfig{
		BeforeCompaction: []latest.HookDefinition{
			{Type: "command", Command: "echo 'denied for safety' >&2; exit 2", Timeout: 5},
		},
	}

	prov := &mockProvider{id: "test/mock-model", stream: &mockStream{}}
	root := agent.New("root", "test",
		agent.WithModel(prov),
		agent.WithHooks(denyingHooks),
	)
	tm := team.New(team.WithAgents(root))

	rt, err := NewLocalRuntime(t.Context(), tm,
		WithSessionCompaction(false),
		WithModelStore(mockModelStoreWithLimit{limit: 100_000}),
	)
	require.NoError(t, err)

	sess := session.New(session.WithMessages([]session.Item{
		session.NewMessageItem(&session.Message{Message: chat.Message{Role: chat.MessageRoleUser, Content: "hi"}}),
		session.NewMessageItem(&session.Message{Message: chat.Message{Role: chat.MessageRoleAssistant, Content: "hello"}}),
	}))
	originalLen := len(sess.Messages)

	events := make(chan Event, 32)
	require.NoError(t, rt.compaction.compactWithReason(t.Context(), sess, "", compactionReasonManual, NewChannelSink(events)))
	close(events)

	var sawCompactionEvent, sawSummaryEvent bool
	for ev := range events {
		switch ev.(type) {
		case *SessionCompactionEvent:
			sawCompactionEvent = true
		case *SessionSummaryEvent:
			sawSummaryEvent = true
		}
	}

	assert.False(t, sawCompactionEvent,
		"a denied before_compaction must not emit SessionCompaction events")
	assert.False(t, sawSummaryEvent,
		"a denied before_compaction must not emit a summary event")
	assert.Len(t, sess.Messages, originalLen,
		"a denied before_compaction must leave the session unmodified")
}

// TestDoCompactBeforeHookSuppliesSummary verifies that a
// before_compaction hook returning HookSpecificOutput.Summary causes
// the runtime to apply that summary verbatim and to skip the LLM-based
// summarization (no new model call).
func TestDoCompactBeforeHookSuppliesSummary(t *testing.T) {
	t.Parallel()

	if runtime.GOOS == "windows" {
		t.Skip("skipping test relying on POSIX shell commands on Windows")
	}

	const customSummary = "custom hook-supplied summary"
	jsonOutput := `{"hook_specific_output":{"hook_event_name":"before_compaction","summary":"` + customSummary + `"}}`

	hookCfg := &latest.HooksConfig{
		BeforeCompaction: []latest.HookDefinition{
			{Type: "command", Command: "echo '" + jsonOutput + "'", Timeout: 5},
		},
	}

	// The provider must NOT be called — if it is, we'll consume from
	// the (empty) mockStream and the test will catch it.
	prov := &cloneFailureProvider{Config: providerbase.Config{ModelConfig: latest.ModelConfig{Provider: "test", Model: "unclonable"}}}
	root := agent.New("root", "test",
		agent.WithModel(prov),
		agent.WithHooks(hookCfg),
	)
	tm := team.New(team.WithAgents(root))

	rt, err := NewLocalRuntime(t.Context(), tm,
		WithSessionCompaction(false),
		WithModelStore(mockModelStoreWithLimit{limit: 100_000}),
	)
	require.NoError(t, err)

	sess := session.New(session.WithMessages([]session.Item{
		session.NewMessageItem(&session.Message{Message: chat.Message{Role: chat.MessageRoleUser, Content: "hi"}}),
		session.NewMessageItem(&session.Message{Message: chat.Message{Role: chat.MessageRoleAssistant, Content: "hello"}}),
	}))

	events := make(chan Event, 32)
	require.NoError(t, rt.compaction.compactWithReason(t.Context(), sess, "", compactionReasonManual, NewChannelSink(events)))
	close(events)

	var summaryEvent *SessionSummaryEvent
	var compactionStartCount, compactionDoneCount int
	for ev := range events {
		switch e := ev.(type) {
		case *SessionCompactionEvent:
			switch e.Status {
			case "started":
				compactionStartCount++
			case "completed":
				compactionDoneCount++
			}
		case *SessionSummaryEvent:
			summaryEvent = e
		}
	}

	require.NotNil(t, summaryEvent, "expected a SessionSummary event")
	assert.Equal(t, customSummary, summaryEvent.Summary,
		"the runtime must apply the hook-supplied summary verbatim")
	assert.Equal(t, 1, compactionStartCount, "expected exactly one compaction-started event")
	assert.Equal(t, 1, compactionDoneCount, "expected exactly one compaction-completed event")

	last := sess.Messages[len(sess.Messages)-1]
	assert.Equal(t, customSummary, last.Summary,
		"the session must record the hook-supplied summary as its last item")
	assert.InDelta(t, 0.0, last.Cost, 0.0001,
		"hook-supplied summaries cost nothing — no LLM was called")
	assert.InDelta(t, 0.0, summaryEvent.Cost, 0.0001,
		"the summary event carries the same zero cost")
}

// TestDoCompactAfterHookFires verifies that after_compaction fires
// when a summary was applied (LLM-path or hook-path), and that the
// hook receives the produced summary text together with the
// *pre-compaction* token counts (so observability handlers can
// express "compacted from X to Y").
func TestDoCompactAfterHookFires(t *testing.T) {
	t.Parallel()

	if runtime.GOOS == "windows" {
		t.Skip("skipping test relying on POSIX shell commands on Windows")
	}

	dir := t.TempDir()
	logFile := dir + "/after.json"

	const customSummary = "summary from the before hook"
	beforeJSON := `{"hook_specific_output":{"hook_event_name":"before_compaction","summary":"` + customSummary + `"}}`

	hookCfg := &latest.HooksConfig{
		BeforeCompaction: []latest.HookDefinition{
			{Type: "command", Command: "echo '" + beforeJSON + "'", Timeout: 5},
		},
		AfterCompaction: []latest.HookDefinition{
			// Capture summary plus pre-compaction tokens; if the runtime
			// regresses to passing post-compaction values we'll see
			// input_tokens == EstimateMessageTokens(summary) instead of
			// the pre-compaction 1234.
			{Type: "command", Command: "cat > " + logFile, Timeout: 5},
		},
	}

	prov := &mockProvider{id: "test/mock-model", stream: &mockStream{}}
	root := agent.New("root", "test",
		agent.WithModel(prov),
		agent.WithHooks(hookCfg),
	)
	tm := team.New(team.WithAgents(root))

	rt, err := NewLocalRuntime(t.Context(), tm,
		WithSessionCompaction(false),
		WithModelStore(mockModelStoreWithLimit{limit: 100_000}),
	)
	require.NoError(t, err)

	sess := session.New(session.WithMessages([]session.Item{
		session.NewMessageItem(&session.Message{Message: chat.Message{Role: chat.MessageRoleUser, Content: "hi"}}),
	}))
	// Seed pre-compaction token counts so we can verify the hook
	// receives them rather than the post-compaction values (which
	// would be approximately EstimateMessageTokens(summary) and 0).
	sess.InputTokens = 1234
	sess.OutputTokens = 567

	events := make(chan Event, 32)
	require.NoError(t, rt.compaction.compactWithReason(t.Context(), sess, "", compactionReasonThreshold, NewChannelSink(events)))
	close(events)
	for range events {
	}

	logged, readErr := os.ReadFile(logFile)
	require.NoError(t, readErr, "after_compaction hook must have run and produced the log file")
	var input hooks.Input
	require.NoError(t, json.Unmarshal(logged, &input))
	assert.Equal(t, customSummary, input.Summary, "after_compaction must receive the produced summary")
	assert.EqualValues(t, 1234, input.InputTokens, "after_compaction must receive the *pre-compaction* input tokens")
	assert.EqualValues(t, 567, input.OutputTokens, "after_compaction must receive the *pre-compaction* output tokens")
}

type failingCompactionStore struct {
	session.Store

	err error
}

func (s failingCompactionStore) PersistCompaction(context.Context, *session.Session, int64, int64, session.Item) error {
	return s.err
}

func TestDoCompactInMemoryStoreAppendsSummaryOnce(t *testing.T) {
	store := session.NewInMemorySessionStore()
	summaryStream := newStreamBuilder().AddContent("one summary").AddStopWithUsage(1, 1).Build()
	prov := &queueProvider{id: "test/mock-model", streams: []chat.MessageStream{summaryStream}}
	root := agent.New("root", "test", agent.WithModel(prov))
	rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root)),
		WithSessionCompaction(false), WithSessionStore(store),
		WithModelStore(mockModelStoreWithLimit{limit: 100_000}))
	require.NoError(t, err)

	sess := session.New(session.WithID("compact-memory"), session.WithMessages([]session.Item{
		session.NewMessageItem(session.UserMessage("hi")),
		session.NewMessageItem(&session.Message{Message: chat.Message{Role: chat.MessageRoleAssistant, Content: "hello"}}),
	}))
	require.NoError(t, store.AddSession(t.Context(), sess))

	events := make(chan Event, 32)
	rt.Summarize(t.Context(), sess, "", NewChannelSink(events))
	close(events)
	for range events {
	}

	reloaded, err := store.GetSession(t.Context(), sess.ID)
	require.NoError(t, err)
	var summaries int
	for _, item := range reloaded.Messages {
		if item.Summary != "" {
			summaries++
		}
	}
	assert.Equal(t, 1, summaries)
	assert.Same(t, sess, reloaded, "aliasing store must mutate the live session exactly once")
}

func TestDoCompactPersistenceFailureReportsFailedWithoutApplying(t *testing.T) {
	base := session.NewInMemorySessionStore()
	persistErr := errors.New("disk full")
	store := failingCompactionStore{Store: base, err: persistErr}
	summaryStream := newStreamBuilder().AddContent("lost summary").AddStopWithUsage(1, 1).Build()
	prov := &queueProvider{id: "test/mock-model", streams: []chat.MessageStream{summaryStream}}
	root := agent.New("root", "test", agent.WithModel(prov))
	rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root)),
		WithSessionCompaction(false), WithSessionStore(store),
		WithModelStore(mockModelStoreWithLimit{limit: 100_000}))
	require.NoError(t, err)

	sess := session.New(session.WithID("compact-fails"), session.WithMessages([]session.Item{
		session.NewMessageItem(session.UserMessage("hi")),
		session.NewMessageItem(&session.Message{Message: chat.Message{Role: chat.MessageRoleAssistant, Content: "hello"}}),
	}))
	require.NoError(t, base.AddSession(t.Context(), sess.Clone()))
	before := len(sess.Messages)

	events := make(chan Event, 32)
	rt.Summarize(t.Context(), sess, "", NewChannelSink(events))
	close(events)
	var outcome string
	var sawError, sawSummary bool
	for ev := range events {
		switch e := ev.(type) {
		case *SessionCompactionEvent:
			if e.Status == "completed" {
				outcome = e.Outcome
			}
		case *ErrorEvent:
			sawError = true
		case *SessionSummaryEvent:
			sawSummary = true
		}
	}
	assert.Equal(t, CompactionOutcomeFailed, outcome)
	assert.True(t, sawError)
	assert.False(t, sawSummary, "an unpersisted summary must not be announced as successful")
	assert.Len(t, sess.Messages, before, "failed persistence must leave live continuation unchanged")
}

func TestDoCompactPersistsSummaryForSQLiteReload(t *testing.T) {
	t.Parallel()
	dbPath := filepath.Join(t.TempDir(), "sessions.db")
	store := openFileSQLiteStore(t, dbPath)

	summaryStream := newStreamBuilder().AddContent("persisted summary").AddStopWithUsage(12, 3).Build()
	prov := &queueProvider{id: "test/mock-model", streams: []chat.MessageStream{summaryStream}}
	root := agent.New("root", "test", agent.WithModel(prov))
	rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root)),
		WithSessionCompaction(false),
		WithSessionStore(store),
		WithModelStore(mockModelStoreWithLimit{limit: 100_000}),
	)
	require.NoError(t, err)

	sess := session.New(
		session.WithID("compact-reload"),
		session.WithMessages([]session.Item{
			session.NewMessageItem(session.UserMessage("old question")),
			session.NewMessageItem(&session.Message{Message: chat.Message{Role: chat.MessageRoleAssistant, Content: "old answer"}}),
		}),
	)
	require.NoError(t, store.AddSession(t.Context(), sess))

	events := make(chan Event, 32)
	rt.Summarize(t.Context(), sess, "", NewChannelSink(events))
	close(events)
	for range events {
	}
	require.NoError(t, store.Close())

	reopened := openFileSQLiteStore(t, dbPath)
	reloaded, err := reopened.GetSession(t.Context(), sess.ID)
	require.NoError(t, err)
	require.Len(t, reloaded.Messages, 3)
	assert.Equal(t, "persisted summary", reloaded.Messages[2].Summary)

	messages := prompt.Messages(reloaded, root)
	var continuation strings.Builder
	for _, msg := range messages {
		continuation.WriteString(msg.Content)
	}
	assert.Contains(t, continuation.String(), "persisted summary")
	assert.NotContains(t, continuation.String(), "old question", "reload must continue from the compacted view")
}

// TestDoCompactNoHooksMatchesPriorBehavior is a regression guard: with
// no compaction-related hooks configured, compactWithReason must still
// emit the same SessionCompaction started/completed pair that all
// existing UIs depend on.
func TestDoCompactNoHooksMatchesPriorBehavior(t *testing.T) {
	t.Parallel()

	summaryStream := newStreamBuilder().
		AddContent("summary").
		AddStopWithUsage(1, 1).
		Build()

	prov := &queueProvider{id: "test/mock-model", streams: []chat.MessageStream{summaryStream}}
	root := agent.New("root", "test", agent.WithModel(prov))
	tm := team.New(team.WithAgents(root))

	rt, err := NewLocalRuntime(t.Context(), tm,
		WithSessionCompaction(false),
		WithModelStore(mockModelStoreWithLimit{limit: 100_000}),
	)
	require.NoError(t, err)

	sess := session.New(session.WithMessages([]session.Item{
		session.NewMessageItem(&session.Message{Message: chat.Message{Role: chat.MessageRoleUser, Content: "hi"}}),
		session.NewMessageItem(&session.Message{Message: chat.Message{Role: chat.MessageRoleAssistant, Content: "hello"}}),
	}))

	events := make(chan Event, 32)
	require.NoError(t, rt.compaction.compactWithReason(t.Context(), sess, "", compactionReasonManual, NewChannelSink(events)))
	close(events)

	var startCount, doneCount int
	var summaryEvent *SessionSummaryEvent
	for ev := range events {
		switch e := ev.(type) {
		case *SessionCompactionEvent:
			switch e.Status {
			case "started":
				startCount++
			case "completed":
				doneCount++
			}
		case *SessionSummaryEvent:
			summaryEvent = e
		}
	}

	assert.Equal(t, 1, startCount, "expected exactly one started event")
	assert.Equal(t, 1, doneCount, "expected exactly one completed event")
	require.NotNil(t, summaryEvent, "expected a SessionSummary event from the LLM path")
	assert.Equal(t, "summary", summaryEvent.Summary)
}

// TestDoCompactSummaryEventCarriesCost pins the cost plumbing of the LLM
// compaction path: the summarization stream's billed cost
// (compactor.Result.Cost) must land on the applied summary item and on the
// emitted SessionSummaryEvent.
// The compaction sub-runtime inherits the parent's model store, which is
// what prices the summary call here.
func TestDoCompactSummaryEventCarriesCost(t *testing.T) {
	t.Parallel()

	summaryStream := newStreamBuilder().AddContent("the summary").AddStopWithUsage(100, 50).Build()
	prov := &queueProvider{id: "test/mock-model", streams: []chat.MessageStream{summaryStream}}
	root := agent.New("root", "test", agent.WithModel(prov))

	rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root)),
		WithSessionCompaction(false),
		WithModelStore(mockModelStoreWithCostAndLimit{limit: 100_000, cost: modelsdev.Cost{Input: 10, Output: 20}}),
	)
	require.NoError(t, err)

	sess := session.New(session.WithMessages([]session.Item{
		session.NewMessageItem(&session.Message{Message: chat.Message{Role: chat.MessageRoleUser, Content: "hi"}}),
		session.NewMessageItem(&session.Message{Message: chat.Message{Role: chat.MessageRoleAssistant, Content: "hello"}}),
	}))

	events := make(chan Event, 32)
	require.NoError(t, rt.compaction.compactWithReason(t.Context(), sess, "", compactionReasonManual, NewChannelSink(events)))
	close(events)

	var summaryEvent *SessionSummaryEvent
	for ev := range events {
		if e, ok := ev.(*SessionSummaryEvent); ok {
			summaryEvent = e
		}
	}
	require.NotNil(t, summaryEvent, "expected a SessionSummary event from the LLM path")

	// The summary stream billed 100 input × $10/M + 50 output × $20/M = $0.002.
	last := sess.Messages[len(sess.Messages)-1]
	require.Equal(t, "the summary", last.Summary)
	assert.InDelta(t, 0.002, last.Cost, 1e-9,
		"the summary item records the summarization stream's cost")
	assert.InDelta(t, last.Cost, summaryEvent.Cost, 1e-9,
		"the emitted event must carry the same cost that was applied to the session")
}

func TestCompactionWaitsForPendingObserverWrites(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		store := &pendingMessageStore{Store: session.NewInMemorySessionStore(), release: make(chan struct{})}
		prov := &mockCompactor{id: "anthropic/claude-test", opts: nativeOpts, result: nativeResult()}
		root := agent.New("root", "test", agent.WithModel(prov))
		rt := newNativeRuntime(t, root, WithSessionStore(store), WithSessionCompaction(true))
		t.Cleanup(func() { require.NoError(t, rt.Close()) })
		sess := session.New(session.WithMessages([]session.Item{
			session.NewMessageItem(session.UserMessage("earlier question")),
			session.NewMessageItem(&session.Message{Message: chat.Message{Role: chat.MessageRoleAssistant, Content: "earlier answer"}}),
		}))
		require.NoError(t, store.AddSession(t.Context(), sess.Clone()))
		sess.AddMessage(session.UserMessage("already compacted"))
		sess.SetUsage(95_000, 0)
		observed := rt.RunStream(t.Context(), sess)
		finished := make(chan struct{})
		go func() {
			defer close(finished)
			for event := range observed {
				if e, ok := event.(*ErrorEvent); ok {
					t.Errorf("unexpected error event: %s", e.Error)
				}
			}
		}()
		synctest.Wait()
		assert.False(t, store.compacted, "summary persistence must wait for the preceding user message")
		close(store.release)
		<-finished
		assert.True(t, store.compacted)
		synctest.Wait()

		saved, err := store.GetSession(t.Context(), sess.ID)
		require.NoError(t, err)
		require.GreaterOrEqual(t, len(saved.Messages), 4)
		require.True(t, saved.Messages[2].IsMessage(), "the user message must precede the summary")
		assert.Equal(t, "already compacted", saved.Messages[2].Message.Message.Content)
		assert.Equal(t, "native summary", saved.Messages[3].Summary)
	})
}

type pendingMessageStore struct {
	session.Store

	release   chan struct{}
	compacted bool
}

func (s *pendingMessageStore) AddMessage(ctx context.Context, id string, msg *session.Message) (int64, error) {
	<-s.release
	return s.Store.AddMessage(ctx, id, msg)
}

func (s *pendingMessageStore) PersistCompaction(ctx context.Context, sess *session.Session, input, output int64, item session.Item) error {
	s.compacted = true
	return s.Store.PersistCompaction(ctx, sess, input, output, item)
}

func TestCompactionCoordinatorStandalone(t *testing.T) {
	t.Parallel()

	var c compactionCoordinator
	enabledAgent := agent.New("enabled", "test", agent.WithSessionCompaction(true))
	disabledAgent := agent.New("disabled", "test", agent.WithSessionCompaction(false))

	assert.False(t, c.isEnabled(enabledAgent))
	c.setEnabled(true)
	assert.True(t, c.isEnabled(enabledAgent))
	assert.False(t, c.isEnabled(disabledAgent))

	sess := session.New(session.WithUserMessage("hello"))
	assert.False(t, c.isActive(sess.ID))
	assert.True(t, c.acquire(sess.ID))
	assert.True(t, c.isActive(sess.ID))
	assert.False(t, c.acquire(sess.ID))
	require.ErrorIs(t, c.compactWithReason(t.Context(), sess, "", compactionReasonManual, EventSinkFunc(func(Event) {})), ErrCompactionInProgress)
	c.release(sess.ID)
	assert.False(t, c.isActive(sess.ID))

	// Budget checkExceeded callback stops native compaction without a LocalRuntime.
	var checked bool
	var hooksRunner hookRunner
	c.init(compactionDeps{
		hooks: &hooksRunner,
		getTools: func(context.Context, *session.Session, *agent.Agent, trace.Span, EventSink, bool) ([]tools.Tool, error) {
			return nil, nil
		},
		prepareMessages: func(_ context.Context, _ *session.Session, _ *agent.Agent, _ provider.Provider, msgs []chat.Message) []chat.Message {
			return msgs
		},
		budget: compactionBudget{
			checkExceeded: func(context.Context, *agent.Agent, EventSink) error {
				checked = true
				return errCompactionBudgetExceeded
			},
		},
	})
	comp := &mockCompactor{id: "anthropic/claude-test", opts: nativeOpts, result: nativeResult()}
	res, err := c.compactNatively(t.Context(), sess, enabledAgent, comp, "", EventSinkFunc(func(Event) {}))
	assert.True(t, checked)
	require.ErrorIs(t, err, errCompactionBudgetExceeded)
	assert.Nil(t, res)
	assert.Zero(t, comp.callCount())
}

func TestDoCompactStampsMatchingCompactionIDOnItemAndEvent(t *testing.T) {
	t.Parallel()

	t.Run("committed compaction carries matching opaque ID", func(t *testing.T) {
		t.Parallel()
		store := session.NewInMemorySessionStore()
		summaryStream := newStreamBuilder().AddContent("summary text").AddStopWithUsage(10, 5).Build()
		prov := &queueProvider{id: "test/mock-model", streams: []chat.MessageStream{summaryStream}}
		root := agent.New("root", "test", agent.WithModel(prov))

		rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root)),
			WithSessionStore(store),
			WithSessionCompaction(false),
			WithModelStore(mockModelStoreWithLimit{limit: 100_000}),
		)
		require.NoError(t, err)

		sess := session.New(session.WithMessages([]session.Item{
			session.NewMessageItem(session.UserMessage("hi")),
			session.NewMessageItem(&session.Message{Message: chat.Message{Role: chat.MessageRoleAssistant, Content: "hello"}}),
		}))
		require.NoError(t, store.AddSession(t.Context(), sess))

		events := make(chan Event, 16)
		require.NoError(t, rt.compaction.compactWithReason(t.Context(), sess, "", compactionReasonManual, NewChannelSink(events)))
		close(events)

		var summaryEvent *SessionSummaryEvent
		for ev := range events {
			if e, ok := ev.(*SessionSummaryEvent); ok {
				summaryEvent = e
			}
		}
		require.NotNil(t, summaryEvent)
		require.NotEmpty(t, summaryEvent.CompactionID)

		stored, err := store.GetSession(t.Context(), sess.ID)
		require.NoError(t, err)
		last := stored.Messages[len(stored.Messages)-1]
		assert.Equal(t, summaryEvent.CompactionID, last.CompactionID)
		assert.Equal(t, "summary text", last.Summary)
	})

	t.Run("failed persistence emits no summary event", func(t *testing.T) {
		t.Parallel()
		store := &failingCompactionStore{Store: session.NewInMemorySessionStore(), err: errors.New("disk full")}
		summaryStream := newStreamBuilder().AddContent("summary text").AddStopWithUsage(10, 5).Build()
		prov := &queueProvider{id: "test/mock-model", streams: []chat.MessageStream{summaryStream}}
		root := agent.New("root", "test", agent.WithModel(prov))

		rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root)),
			WithSessionStore(store),
			WithSessionCompaction(false),
			WithModelStore(mockModelStoreWithLimit{limit: 100_000}),
		)
		require.NoError(t, err)

		sess := session.New(session.WithMessages([]session.Item{
			session.NewMessageItem(session.UserMessage("hi")),
		}))
		require.NoError(t, store.AddSession(t.Context(), sess))

		events := make(chan Event, 16)
		require.NoError(t, rt.compaction.compactWithReason(t.Context(), sess, "", compactionReasonManual, NewChannelSink(events)))
		close(events)

		var gotSummary bool
		var gotFailed bool
		for ev := range events {
			switch e := ev.(type) {
			case *SessionSummaryEvent:
				gotSummary = true
			case *SessionCompactionEvent:
				if e.Status == "completed" && e.Outcome == CompactionOutcomeFailed {
					gotFailed = true
				}
			}
		}
		assert.False(t, gotSummary, "failed persistence must not emit SessionSummaryEvent")
		assert.True(t, gotFailed)
	})
}

type blockingAgentRunner struct {
	subAgents []string
	started   chan string
	release   chan struct{}
}

func (r *blockingAgentRunner) CurrentAgentSubAgentNames() []string { return r.subAgents }

func (r *blockingAgentRunner) RunAgent(ctx context.Context, params agenttool.RunParams) *agenttool.RunResult {
	r.started <- params.AgentName
	select {
	case <-r.release:
		return &agenttool.RunResult{Result: "done"}
	case <-ctx.Done():
		return &agenttool.RunResult{}
	}
}

func TestApplyResult_PreservesActiveBackgroundWork(t *testing.T) {
	t.Parallel()

	fixedNow := time.Date(2026, 4, 1, 12, 5, 0, 0, time.UTC)

	t.Run("no active background work leaves summary unchanged", func(t *testing.T) {
		t.Parallel()
		root := agent.New("root", "test", agent.WithModel(&queueProvider{id: "test/mock-model"}))
		store := session.NewInMemorySessionStore()
		rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root)),
			WithSessionStore(store),
			WithClock(func() time.Time { return fixedNow }),
		)
		require.NoError(t, err)

		sess := session.New()
		require.NoError(t, store.AddSession(t.Context(), sess))

		events := make(chan Event, 8)
		outcome := rt.compaction.applyResult(t.Context(), sess, root, &compactor.Result{
			Summary:     "Original summary.",
			InputTokens: 50,
		}, compactionReasonManual, NewChannelSink(events))
		close(events)

		require.Equal(t, CompactionOutcomeApplied, outcome)
		require.Len(t, sess.Messages, 1)
		assert.Equal(t, "Original summary.", sess.Messages[0].Summary)
		assert.Equal(t, int64(50), sess.InputTokens)

		var summaryEv *SessionSummaryEvent
		for ev := range events {
			if e, ok := ev.(*SessionSummaryEvent); ok {
				summaryEv = e
			}
		}
		require.NotNil(t, summaryEv)
		assert.Equal(t, "Original summary.", summaryEv.Summary)
	})

	t.Run("appends running jobs and subagents with IDs and tool hints without leaking raw commands", func(t *testing.T) {
		t.Parallel()
		root := agent.New("root", "test", agent.WithModel(&queueProvider{id: "test/mock-model"}))
		store := session.NewInMemorySessionStore()
		rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root)),
			WithSessionStore(store),
			WithClock(func() time.Time { return fixedNow }),
		)
		require.NoError(t, err)

		rt.compaction.deps.activeBackgroundWork = func(*session.Session, *agent.Agent) ([]activeBackgroundJob, []agenttool.RunningTask) {
			return []activeBackgroundJob{
				{job: backgroundjobs.RunningJob{ID: "job_1", Cmd: "curl -H 'Authorization: Bearer secret-token' https://example.com", StartTime: fixedNow.Add(-45 * time.Second)}},
				{job: backgroundjobs.RunningJob{ID: "job_2", Cmd: "export API_KEY=topsecret && sleep 30", StartTime: fixedNow.Add(-12 * time.Second)}},
			}, []agenttool.RunningTask{
				{ID: "agent_task_1", AgentName: "researcher", StartTime: fixedNow.Add(-90 * time.Second)},
			}
		}

		sess := session.New()
		require.NoError(t, store.AddSession(t.Context(), sess))

		events := make(chan Event, 8)
		res := &compactor.Result{
			Summary:     "Original summary.",
			InputTokens: 50,
		}
		outcome := rt.compaction.applyResult(t.Context(), sess, root, res, compactionReasonManual, NewChannelSink(events))
		close(events)

		require.Equal(t, CompactionOutcomeApplied, outcome)
		assert.Equal(t, "Original summary.", res.Summary, "applyResult must not mutate caller result")
		require.Len(t, sess.Messages, 1)

		got := sess.Messages[0].Summary
		assert.True(t, strings.HasPrefix(got, "Original summary.\n\n## Active Background Work\n"))
		assert.Contains(t, got, "view_background_job")
		assert.Contains(t, got, "wait_background_job")
		assert.Contains(t, got, "- `job_1` (running for 45s)")
		assert.Contains(t, got, "- `job_2` (running for 12s)")
		assert.NotContains(t, got, "secret-token", "raw command text must not be restored into compaction summaries")
		assert.NotContains(t, got, "topsecret", "raw command text must not be restored into compaction summaries")
		assert.Contains(t, got, "view_background_agent")
		assert.Contains(t, got, "wait_background_agents")
		assert.Contains(t, got, "- `agent_task_1`: agent `researcher` (running for 1m30s)")
		assert.Greater(t, sess.InputTokens, int64(50))

		var summaryEv *SessionSummaryEvent
		for ev := range events {
			if e, ok := ev.(*SessionSummaryEvent); ok {
				summaryEv = e
			}
		}
		require.NotNil(t, summaryEv)
		assert.Equal(t, got, summaryEv.Summary)
	})

	t.Run("discovers wrapped backgroundjobs toolset and filters subagents by session", func(t *testing.T) {
		t.Parallel()
		bgTool := backgroundjobs.New(nil, &config.RuntimeConfig{Config: config.Config{WorkingDir: t.TempDir()}})
		t.Cleanup(func() { _ = bgTool.Stop(t.Context()) })

		wrappedBG := tools.NewStartable(tools.WithName(bgTool, "background_jobs"))
		root := agent.New("root", "test", agent.WithModel(&queueProvider{id: "test/mock-model"}), agent.WithToolSets(wrappedBG))

		agentRunner := &blockingAgentRunner{
			subAgents: []string{"worker-own", "worker-other"},
			started:   make(chan string, 2),
			release:   make(chan struct{}),
		}
		bgAgents := agenttool.NewHandler(agentRunner)
		t.Cleanup(bgAgents.StopAll)

		store := session.NewInMemorySessionStore()
		rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root)),
			WithSessionStore(store),
		)
		require.NoError(t, err)
		rt.delegation.bgAgents = bgAgents

		sess := session.New()
		otherSess := session.New()
		require.NoError(t, store.AddSession(t.Context(), sess))

		// Start a real short-lived background job owned by sess.
		allTools, err := bgTool.Tools(t.Context())
		require.NoError(t, err)
		var runJob tools.Tool
		for _, tl := range allTools {
			if tl.Name == backgroundjobs.ToolNameRunBackgroundJob {
				runJob = tl
				break
			}
		}
		cmd := "sleep 30"
		if runtime.GOOS == "windows" {
			cmd = "ping -n 30 127.0.0.1"
		}
		runRes, err := runJob.Handler(httpclient.ContextWithSessionID(t.Context(), sess.ID), tools.ToolCall{
			Function: tools.FunctionCall{Arguments: `{"cmd":"` + cmd + `"}`},
		}, nil)
		require.NoError(t, err)
		require.False(t, runRes.IsError, runRes.Output)
		runningJobs := bgTool.RunningJobs()
		require.Len(t, runningJobs, 1)

		for _, tc := range []struct {
			sess  *session.Session
			agent string
		}{
			{sess: sess, agent: "worker-own"},
			{sess: otherSess, agent: "worker-other"},
		} {
			res, err := bgAgents.HandleRun(t.Context(), tc.sess, tools.ToolCall{
				Function: tools.FunctionCall{Arguments: `{"agent":"` + tc.agent + `","task":"work"}`},
			})
			require.NoError(t, err)
			require.False(t, res.IsError, res.Output)
			select {
			case <-agentRunner.started:
			case <-t.Context().Done():
				t.Fatal("timed out waiting for background agent to start")
			}
		}

		// First assert discovery when only the wrapped toolset is attached (no ExtraToolSets).
		events := make(chan Event, 8)
		outcome := rt.compaction.applyResult(t.Context(), sess, root, &compactor.Result{
			Summary:     "Compacted.",
			InputTokens: 20,
		}, compactionReasonManual, NewChannelSink(events))
		close(events)

		require.Equal(t, CompactionOutcomeApplied, outcome)
		require.Len(t, sess.Messages, 1)
		got := sess.Messages[0].Summary
		assert.Equal(t, 1, strings.Count(got, runningJobs[0].ID))
		assert.Contains(t, got, "worker-own")
		assert.NotContains(t, got, "worker-other")

		// Now also attach the raw toolset to ExtraToolSets and verify deduplication.
		sess.ExtraToolSets = []tools.ToolSet{bgTool}
		eventsDedup := make(chan Event, 8)
		outcomeDedup := rt.compaction.applyResult(t.Context(), sess, root, &compactor.Result{
			Summary:     "Deduped.",
			InputTokens: 20,
		}, compactionReasonManual, NewChannelSink(eventsDedup))
		close(eventsDedup)

		require.Equal(t, CompactionOutcomeApplied, outcomeDedup)
		require.Len(t, sess.Messages, 2)
		assert.Equal(t, 1, strings.Count(sess.Messages[1].Summary, runningJobs[0].ID))

		// Once background work finishes, a subsequent compaction adds nothing.
		require.NoError(t, bgTool.Stop(t.Context()))
		close(agentRunner.release)
		bgAgents.StopAll()

		events2 := make(chan Event, 8)
		outcome2 := rt.compaction.applyResult(t.Context(), sess, root, &compactor.Result{
			Summary:     "Clean compaction.",
			InputTokens: 20,
		}, compactionReasonManual, NewChannelSink(events2))
		close(events2)

		require.Equal(t, CompactionOutcomeApplied, outcome2)
		require.Len(t, sess.Messages, 3)
		assert.Equal(t, "Clean compaction.", sess.Messages[2].Summary)
	})

	t.Run("shared backgroundjobs toolset scopes jobs to compacting session and excludes unowned jobs", func(t *testing.T) {
		t.Parallel()
		bgTool := backgroundjobs.New(nil, &config.RuntimeConfig{Config: config.Config{WorkingDir: t.TempDir()}})
		t.Cleanup(func() { _ = bgTool.Stop(t.Context()) })

		root := agent.New("root", "test", agent.WithModel(&queueProvider{id: "test/mock-model"}), agent.WithToolSets(bgTool))
		sharedTeam := team.New(team.WithAgents(root))

		storeA := session.NewInMemorySessionStore()
		rtA, err := NewLocalRuntime(t.Context(), sharedTeam, WithSessionStore(storeA))
		require.NoError(t, err)
		storeB := session.NewInMemorySessionStore()
		rtB, err := NewLocalRuntime(t.Context(), sharedTeam, WithSessionStore(storeB))
		require.NoError(t, err)

		sessA := session.New()
		sessB := session.New()
		require.NoError(t, storeA.AddSession(t.Context(), sessA))
		require.NoError(t, storeB.AddSession(t.Context(), sessB))

		allTools, err := bgTool.Tools(t.Context())
		require.NoError(t, err)
		var runJob tools.Tool
		for _, tl := range allTools {
			if tl.Name == backgroundjobs.ToolNameRunBackgroundJob {
				runJob = tl
				break
			}
		}

		sleepCmd := func(tag string) string {
			if runtime.GOOS == "windows" {
				return "echo " + tag + " && ping -n 30 127.0.0.1"
			}
			return "echo " + tag + " && sleep 30"
		}
		startJob := func(ctx context.Context, tag string) {
			res, err := runJob.Handler(ctx, tools.ToolCall{
				Function: tools.FunctionCall{Arguments: `{"cmd":"` + sleepCmd(tag) + `"}`},
			}, nil)
			require.NoError(t, err)
			require.False(t, res.IsError, res.Output)
		}

		startJob(httpclient.ContextWithSessionID(t.Context(), sessA.ID), "job-for-A")
		startJob(httpclient.ContextWithSessionID(t.Context(), sessB.ID), "job-for-B")
		startJob(t.Context(), "job-unowned")
		running := bgTool.RunningJobs()
		require.Len(t, running, 3)

		var jobAID, jobBID, unownedID string
		for _, j := range running {
			switch j.SessionID {
			case sessA.ID:
				jobAID = j.ID
			case sessB.ID:
				jobBID = j.ID
			case "":
				unownedID = j.ID
			}
		}
		require.NotEmpty(t, jobAID)
		require.NotEmpty(t, jobBID)
		require.NotEmpty(t, unownedID)

		eventsA := make(chan Event, 8)
		require.Equal(t, CompactionOutcomeApplied, rtA.compaction.applyResult(t.Context(), sessA, root, &compactor.Result{
			Summary:     "Summary A.",
			InputTokens: 10,
		}, compactionReasonManual, NewChannelSink(eventsA)))
		close(eventsA)
		require.Len(t, sessA.Messages, 1)
		assert.Contains(t, sessA.Messages[0].Summary, jobAID)
		assert.NotContains(t, sessA.Messages[0].Summary, jobBID)
		assert.NotContains(t, sessA.Messages[0].Summary, unownedID)
		assert.NotContains(t, sessA.Messages[0].Summary, "job-for-A")

		eventsB := make(chan Event, 8)
		require.Equal(t, CompactionOutcomeApplied, rtB.compaction.applyResult(t.Context(), sessB, root, &compactor.Result{
			Summary:     "Summary B.",
			InputTokens: 10,
		}, compactionReasonManual, NewChannelSink(eventsB)))
		close(eventsB)
		require.Len(t, sessB.Messages, 1)
		assert.Contains(t, sessB.Messages[0].Summary, jobBID)
		assert.NotContains(t, sessB.Messages[0].Summary, jobAID)
		assert.NotContains(t, sessB.Messages[0].Summary, unownedID)
		assert.NotContains(t, sessB.Messages[0].Summary, "job-for-B")
	})

	t.Run("retains pre-handoff jobs owned by another agent and only recommends handing back when reachable", func(t *testing.T) {
		t.Parallel()
		bgToolA := backgroundjobs.New(nil, &config.RuntimeConfig{Config: config.Config{WorkingDir: t.TempDir()}})
		t.Cleanup(func() { _ = bgToolA.Stop(t.Context()) })
		bgToolB := backgroundjobs.New(nil, &config.RuntimeConfig{Config: config.Config{WorkingDir: t.TempDir()}})
		t.Cleanup(func() { _ = bgToolB.Stop(t.Context()) })

		agentB := agent.New("reviewer", "test", agent.WithModel(&queueProvider{id: "test/mock-model"}), agent.WithToolSets(bgToolB))
		agentA := agent.New("builder", "test", agent.WithModel(&queueProvider{id: "test/mock-model"}), agent.WithToolSets(bgToolA), agent.WithHandoffs(agentB))

		store := session.NewInMemorySessionStore()
		rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(agentA, agentB)),
			WithSessionStore(store),
		)
		require.NoError(t, err)

		sess := session.New()
		require.NoError(t, store.AddSession(t.Context(), sess))

		startJobOn := func(ts *backgroundjobs.ToolSet, tag string) {
			allTools, err := ts.Tools(t.Context())
			require.NoError(t, err)
			var runJob tools.Tool
			for _, tl := range allTools {
				if tl.Name == backgroundjobs.ToolNameRunBackgroundJob {
					runJob = tl
					break
				}
			}
			cmd := "echo " + tag + " && sleep 30"
			if runtime.GOOS == "windows" {
				cmd = "echo " + tag + " && ping -n 30 127.0.0.1"
			}
			res, err := runJob.Handler(httpclient.ContextWithSessionID(t.Context(), sess.ID), tools.ToolCall{
				Function: tools.FunctionCall{Arguments: `{"cmd":"` + cmd + `"}`},
			}, nil)
			require.NoError(t, err)
			require.False(t, res.IsError, res.Output)
		}

		// One-way handoff (builder -> reviewer): reviewer cannot hand back to builder.
		startJobOn(bgToolA, "pre-handoff-secret")
		builderJobs := bgToolA.RunningJobs()
		require.Len(t, builderJobs, 1)

		events := make(chan Event, 8)
		require.Equal(t, CompactionOutcomeApplied, rt.compaction.applyResult(t.Context(), sess, agentB, &compactor.Result{
			Summary:     "After one-way handoff.",
			InputTokens: 10,
		}, compactionReasonManual, NewChannelSink(events)))
		close(events)

		require.Len(t, sess.Messages, 1)
		got := sess.Messages[0].Summary
		assert.Contains(t, got, builderJobs[0].ID)
		assert.Contains(t, got, "owner agent `builder`")
		assert.NotContains(t, got, "pre-handoff-secret", "raw command text must not be restored into compaction summaries")
		assert.NotContains(t, got, "hand back", "must not recommend handing back when no return route is configured")
		assert.NotContains(t, got, "view_background_job", "must not imply receiving agent's own tools can access another agent's job")
		assert.NotContains(t, got, "wait_background_job")

		// When reviewer also starts its own job, both subsections appear.
		startJobOn(bgToolB, "post-handoff-check")
		reviewerJobs := bgToolB.RunningJobs()
		require.Len(t, reviewerJobs, 1)

		events2 := make(chan Event, 8)
		require.Equal(t, CompactionOutcomeApplied, rt.compaction.applyResult(t.Context(), sess, agentB, &compactor.Result{
			Summary:     "With both.",
			InputTokens: 10,
		}, compactionReasonManual, NewChannelSink(events2)))
		close(events2)

		require.Len(t, sess.Messages, 2)
		gotBoth := sess.Messages[1].Summary
		assert.Contains(t, gotBoth, "view_background_job")
		assert.Contains(t, gotBoth, reviewerJobs[0].ID)
		assert.Contains(t, gotBoth, builderJobs[0].ID)
		assert.Contains(t, gotBoth, "owner agent `builder`")
		assert.NotContains(t, gotBoth, "hand back")
		assert.NotContains(t, gotBoth, "post-handoff-check")

		// Two-way handoff (reviewer -> builder configured): hand-back guidance is included.
		agentBWithReturn := agent.New("reviewer", "test", agent.WithModel(&queueProvider{id: "test/mock-model"}), agent.WithToolSets(bgToolB), agent.WithHandoffs(agentA))
		rtTwoWay, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(agentA, agentBWithReturn)),
			WithSessionStore(store),
		)
		require.NoError(t, err)

		events3 := make(chan Event, 8)
		require.Equal(t, CompactionOutcomeApplied, rtTwoWay.compaction.applyResult(t.Context(), sess, agentBWithReturn, &compactor.Result{
			Summary:     "After two-way handoff.",
			InputTokens: 10,
		}, compactionReasonManual, NewChannelSink(events3)))
		close(events3)

		require.Len(t, sess.Messages, 3)
		gotTwoWay := sess.Messages[2].Summary
		assert.Contains(t, gotTwoWay, builderJobs[0].ID)
		assert.Contains(t, gotTwoWay, "owner agent `builder`; hand back to `builder` to inspect or wait")
		assert.NotContains(t, gotTwoWay, "pre-handoff-secret")
	})

	t.Run("preserves before_compaction hook-supplied summary verbatim even when background work is active", func(t *testing.T) {
		t.Parallel()
		const hookSummary = "Exact hook-supplied summary."
		bgTool := backgroundjobs.New(nil, &config.RuntimeConfig{Config: config.Config{WorkingDir: t.TempDir()}})
		t.Cleanup(func() { _ = bgTool.Stop(t.Context()) })

		var hookCfg *latest.HooksConfig
		if runtime.GOOS != "windows" {
			jsonOutput := `{"hook_specific_output":{"hook_event_name":"before_compaction","summary":"` + hookSummary + `"}}`
			hookCfg = &latest.HooksConfig{
				BeforeCompaction: []latest.HookDefinition{
					{Type: "command", Command: "echo '" + jsonOutput + "'", Timeout: 5},
				},
			}
		}

		root := agent.New("root", "test",
			agent.WithModel(&queueProvider{id: "test/mock-model"}),
			agent.WithToolSets(bgTool),
			agent.WithHooks(hookCfg),
		)
		store := session.NewInMemorySessionStore()
		rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root)),
			WithSessionStore(store),
			WithModelStore(mockModelStoreWithLimit{limit: 100_000}),
		)
		require.NoError(t, err)

		sess := session.New(session.WithMessages([]session.Item{
			session.NewMessageItem(session.UserMessage("hi")),
		}))
		require.NoError(t, store.AddSession(t.Context(), sess))

		allTools, err := bgTool.Tools(t.Context())
		require.NoError(t, err)
		var runJob tools.Tool
		for _, tl := range allTools {
			if tl.Name == backgroundjobs.ToolNameRunBackgroundJob {
				runJob = tl
				break
			}
		}
		cmd := "sleep 30"
		if runtime.GOOS == "windows" {
			cmd = "ping -n 30 127.0.0.1"
		}
		res, err := runJob.Handler(httpclient.ContextWithSessionID(t.Context(), sess.ID), tools.ToolCall{
			Function: tools.FunctionCall{Arguments: `{"cmd":"` + cmd + `"}`},
		}, nil)
		require.NoError(t, err)
		require.False(t, res.IsError, res.Output)
		require.Len(t, bgTool.RunningJobs(), 1)

		// Verify summaryFromHook -> applyResult preserves verbatim text on all platforms.
		hookResult := summaryFromHook(sess, root, &hooks.Result{Allowed: true, Summary: hookSummary}, 100_000, 0, compaction.Estimator{})
		require.NotNil(t, hookResult)
		require.True(t, hookResult.Verbatim)

		events := make(chan Event, 16)
		require.Equal(t, CompactionOutcomeApplied, rt.compaction.applyResult(t.Context(), sess, root, hookResult, compactionReasonManual, NewChannelSink(events)))
		close(events)

		require.Len(t, sess.Messages, 2)
		assert.Equal(t, hookSummary, sess.Messages[1].Summary)

		var summaryEv *SessionSummaryEvent
		for ev := range events {
			if e, ok := ev.(*SessionSummaryEvent); ok {
				summaryEv = e
			}
		}
		require.NotNil(t, summaryEv)
		assert.Equal(t, hookSummary, summaryEv.Summary)

		// Also exercise the full before_compaction hook pipeline on POSIX platforms.
		if runtime.GOOS != "windows" {
			eventsHook := make(chan Event, 16)
			require.NoError(t, rt.compaction.compactWithReason(t.Context(), sess, "", compactionReasonManual, NewChannelSink(eventsHook)))
			close(eventsHook)

			require.Len(t, sess.Messages, 3)
			assert.Equal(t, hookSummary, sess.Messages[2].Summary)

			var hookSummaryEv *SessionSummaryEvent
			for ev := range eventsHook {
				if e, ok := ev.(*SessionSummaryEvent); ok {
					hookSummaryEv = e
				}
			}
			require.NotNil(t, hookSummaryEv)
			assert.Equal(t, hookSummary, hookSummaryEv.Summary)
		}
	})

	t.Run("native compaction falls back to readable text only when background work is active", func(t *testing.T) {
		t.Parallel()
		root := agent.New("root", "test", agent.WithModel(&queueProvider{id: "test/mock-model"}))
		store := session.NewInMemorySessionStore()
		rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root)),
			WithSessionStore(store),
			WithClock(func() time.Time { return fixedNow }),
		)
		require.NoError(t, err)

		nativeCompaction := &chat.CompactionResult{
			Provider: "anthropic",
			Summary:  "Native summary.",
			Block:    json.RawMessage(`{"type":"compaction","content":"opaque"}`),
		}

		// Without active background work: opaque compaction block stays replayable.
		sessClean := session.New()
		require.NoError(t, store.AddSession(t.Context(), sessClean))
		eventsClean := make(chan Event, 8)
		outcome := rt.compaction.applyResult(t.Context(), sessClean, root, &compactor.Result{
			Summary:     "Native summary.",
			InputTokens: 30,
			Compaction:  nativeCompaction,
		}, compactionReasonManual, NewChannelSink(eventsClean))
		close(eventsClean)
		require.Equal(t, CompactionOutcomeApplied, outcome)

		cleanMsgs := prompt.Messages(sessClean, root)
		var cleanSummaryMsg *chat.Message
		for i := range cleanMsgs {
			if cleanMsgs[i].Role == chat.MessageRoleUser {
				cleanSummaryMsg = &cleanMsgs[i]
				break
			}
		}
		require.NotNil(t, cleanSummaryMsg)
		assert.NotNil(t, cleanSummaryMsg.ReplayableCompaction("anthropic"))

		// With active background work: summary includes the block and ReplayableCompaction returns nil.
		rt.compaction.deps.activeBackgroundWork = func(*session.Session, *agent.Agent) ([]activeBackgroundJob, []agenttool.RunningTask) {
			return []activeBackgroundJob{
				{job: backgroundjobs.RunningJob{ID: "job_live", Cmd: "make watch", StartTime: fixedNow.Add(-10 * time.Second)}},
			}, nil
		}
		sessActive := session.New()
		require.NoError(t, store.AddSession(t.Context(), sessActive))
		eventsActive := make(chan Event, 8)
		outcome = rt.compaction.applyResult(t.Context(), sessActive, root, &compactor.Result{
			Summary:     "Native summary.",
			InputTokens: 30,
			Compaction:  nativeCompaction,
		}, compactionReasonManual, NewChannelSink(eventsActive))
		close(eventsActive)
		require.Equal(t, CompactionOutcomeApplied, outcome)

		activeMsgs := prompt.Messages(sessActive, root)
		var activeSummaryMsg *chat.Message
		for i := range activeMsgs {
			if activeMsgs[i].Role == chat.MessageRoleUser {
				activeSummaryMsg = &activeMsgs[i]
				break
			}
		}
		require.NotNil(t, activeSummaryMsg)
		assert.Contains(t, activeSummaryMsg.Content, "job_live")
		assert.Nil(t, activeSummaryMsg.ReplayableCompaction("anthropic"))
	})
}
