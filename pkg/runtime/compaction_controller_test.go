package runtime

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/trace/noop"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/compaction"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/hooks"
	"github.com/docker/docker-agent/pkg/modelerrors"
	"github.com/docker/docker-agent/pkg/prompt"
	"github.com/docker/docker-agent/pkg/runtime/compactor"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/team"
	"github.com/docker/docker-agent/pkg/tools"
	"github.com/docker/docker-agent/pkg/userconfig"
)

func TestCompactionControllerWaitsAtBlockingThreshold(t *testing.T) {
	t.Parallel()
	entered, release := make(chan struct{}), make(chan struct{})
	prov := &mockCompactor{id: "anthropic/claude-test", opts: map[string]any{nativeCompactionOpt: true}, result: nativeResult(), onCall: func() { close(entered); <-release }}
	root := agent.New("root", "help", agent.WithModel(prov))
	rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root)), WithModelStore(mockModelStoreWithLimit{limit: 100_000}))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, rt.Close()) })
	sess := nativeTestSession()
	sess.SetUsage(75_000, 0)
	c := newCompactionController(&rt.compaction, sess, EventSinkFunc(func(Event) {}), &userconfig.Settings{BackgroundCompaction: true})
	defer c.Close(t.Context())
	c.BeforeTurn(t.Context(), root, 100_000)
	require.NotNil(t, c.job)
	<-entered
	sess.SetUsage(95_000, 0)
	before := sess.OwnMessageCount()
	sess.AddMessage(session.UserMessage("new tail"))
	go func() { close(release) }()
	c.AfterMessages(t.Context(), root, 100_000, before)
	assert.Nil(t, c.job)
	assert.Equal(t, "native summary", sess.LastSummary())
	assert.Equal(t, 1, prov.callCount(), "reuse the background summary rather than compacting twice")
}

func TestCompactionControllerRejectsConcurrentCompaction(t *testing.T) {
	t.Parallel()
	for _, background := range []bool{false, true} {
		for _, reason := range []string{compactionReasonManual, compactionReasonOverflow} {
			t.Run(fmt.Sprintf("background=%t/%s", background, reason), func(t *testing.T) {
				t.Parallel()
				entered, release := make(chan struct{}), make(chan struct{})
				prov := &mockCompactor{id: "anthropic/claude-test", opts: map[string]any{nativeCompactionOpt: true}, result: nativeResult()}
				prov.onCall = func() { close(entered); <-release }
				root := agent.New("root", "help", agent.WithModel(prov))
				rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root)), WithModelStore(mockModelStoreWithLimit{limit: 100_000}))
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, rt.Close()) })
				sess := nativeTestSession()
				sess.SetUsage(75_000, 0)
				sink := EventSinkFunc(func(Event) {})
				c := newCompactionController(&rt.compaction, sess, sink, &userconfig.Settings{BackgroundCompaction: background})
				defer c.Close(t.Context())
				c.BeforeTurn(t.Context(), root, 100_000)
				finished := make(chan struct{})
				if background {
					require.NotNil(t, c.job)
				} else {
					go func() {
						defer close(finished)
						assert.NoError(t, rt.compaction.compactWithReason(t.Context(), sess, "", compactionReasonManual, sink))
					}()
				}
				<-entered
				assert.Nil(t, rt.compaction.startBackground(t.Context(), sess, root), "background requests also respect the guard")
				if reason == compactionReasonManual {
					require.ErrorIs(t, rt.compaction.compactWithReason(t.Context(), sess, "custom instructions", reason, sink), ErrCompactionInProgress)
					entry := rt.registerLiveSession(sess)
					require.ErrorIs(t, rt.CompactLiveSession(t.Context(), sess.ID, "", sink), ErrCompactionInProgress)
					rt.finishLiveSession(t.Context(), entry)
				} else {
					_, span := noop.NewTracerProvider().Tracer("test").Start(t.Context(), "overflow")
					defer span.End()
					count := 0
					var got []Event
					outcome := rt.handleStreamError(t.Context(), sess, root, modelerrors.NewContextOverflowError(errors.New("too long")), 100_000, &count, span, EventSinkFunc(func(e Event) { got = append(got, e) }))
					assert.Equal(t, streamErrorFatal, outcome)
					assert.Contains(t, got, ErrorForSession(sess.ID, ErrCompactionInProgress.Error()))
				}
				close(release)
				if background {
					c.collect(t.Context(), true)
				} else {
					<-finished
				}
				assert.Nil(t, c.job)
				assert.Equal(t, "native summary", sess.LastSummary())
				assert.Equal(t, 1, prov.callCount(), "must not send a second compaction")
				prov.onCall = nil
				assert.NoError(t, rt.compaction.compactWithReason(t.Context(), sess, "", reason, sink), "guard is released after completion")
			})
		}
	}
}

func TestCompactionControllerCloseCancelsAndJoins(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	job := &backgroundCompaction{cancel: cancel, done: done}
	go func() { <-ctx.Done(); close(done) }()
	c := &compactionController{job: job, events: EventSinkFunc(func(Event) {})}
	c.Close(t.Context())
	assert.Nil(t, c.job)
	select {
	case <-done:
	default:
		t.Fatal("worker must finish before Close returns")
	}
	c.Close(t.Context())
}

func TestCompactionControllerSkipsDisabledAndPendingTools(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"disabled setting", "disabled agent", "disabled runtime", "pending tools"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			prov := &mockCompactor{id: "anthropic/claude-test", opts: map[string]any{nativeCompactionOpt: true}, result: nativeResult()}
			root := agent.New("root", "help", agent.WithModel(prov), agent.WithSessionCompaction(mode != "disabled agent"))
			rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root)), WithSessionCompaction(mode != "disabled runtime"), WithModelStore(mockModelStoreWithLimit{limit: 100_000}))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, rt.Close()) })
			sess := nativeTestSession()
			sess.SetUsage(75_000, 0)
			if mode == "pending tools" {
				sess.AddMessage(session.NewAgentMessage("root", &chat.Message{Role: chat.MessageRoleAssistant, ToolCalls: []tools.ToolCall{{ID: "pending", Function: tools.FunctionCall{Name: "test"}}}}))
			}
			c := newCompactionController(&rt.compaction, sess, EventSinkFunc(func(Event) {}), &userconfig.Settings{BackgroundCompaction: mode != "disabled setting"})
			defer c.Close(t.Context())
			c.BeforeTurn(t.Context(), root, 100_000)
			assert.Nil(t, c.job)
			assert.Zero(t, prov.callCount())
		})
	}
}

func TestCompactionControllerBeforeTurnCountsPendingUserPrompt(t *testing.T) {
	t.Parallel()
	prov := &mockCompactor{
		id:     "anthropic/claude-test",
		opts:   map[string]any{nativeCompactionOpt: true},
		result: nativeResult(),
	}
	root := agent.New("root", "help", agent.WithModel(prov))
	rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root)), WithModelStore(mockModelStoreWithLimit{limit: 100_000}))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, rt.Close()) })

	// ~25k estimated tokens pushes 75k recorded usage past the 90k blocking threshold.
	largePrompt := "pending-prompt-marker " + strings.Repeat("word ", 20_000)
	sess := session.New(session.WithID("before-turn-pending"), session.WithMessages([]session.Item{
		session.NewMessageItem(session.UserMessage("old question")),
		session.NewMessageItem(&session.Message{Message: chat.Message{Role: chat.MessageRoleAssistant, Content: "old answer"}}),
		session.NewMessageItem(session.UserMessage(largePrompt)),
	}))
	sess.SetUsage(75_000, 0)

	c := newCompactionController(&rt.compaction, sess, EventSinkFunc(func(Event) {}), nil)
	defer c.Close(t.Context())

	c.BeforeTurn(t.Context(), root, 100_000)

	assert.Equal(t, 1, prov.callCount())
	assert.Equal(t, "native summary", sess.LastSummary())

	for _, msg := range prov.messages {
		assert.NotContains(t, msg.Content, "pending-prompt-marker", "pending user prompt must not be summarized")
	}

	messages := prompt.Messages(sess, root)
	require.GreaterOrEqual(t, len(messages), 2)
	assert.Equal(t, largePrompt, messages[len(messages)-1].Content, "pending user prompt must be preserved verbatim")

	promptTokens := compaction.EstimateMessageTokens(&chat.Message{Role: chat.MessageRoleUser, Content: largePrompt})
	input, output := sess.Usage()
	assert.Zero(t, output)
	assert.Greater(t, input, promptTokens, "post-compaction usage must include both summary and preserved prompt tokens")
}

func TestCompactionControllerBeforeTurnSkipsHugeFirstPrompt(t *testing.T) {
	t.Parallel()
	for _, background := range []bool{false, true} {
		t.Run(fmt.Sprintf("background=%t", background), func(t *testing.T) {
			t.Parallel()
			prov := &mockCompactor{
				id:     "anthropic/claude-test",
				opts:   map[string]any{nativeCompactionOpt: true},
				result: nativeResult(),
			}
			root := agent.New("root", "help", agent.WithModel(prov))
			rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root)), WithModelStore(mockModelStoreWithLimit{limit: 100_000}))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, rt.Close()) })

			// ~100k estimated tokens exceeds the 90k blocking threshold on its own.
			hugePrompt := strings.Repeat("abcd ", 80_000)
			sess := session.New(session.WithID("huge-first-prompt"), session.WithMessages([]session.Item{
				session.NewMessageItem(session.UserMessage(hugePrompt)),
			}))

			var compactionEvents int
			sink := EventSinkFunc(func(e Event) {
				if _, ok := e.(*SessionCompactionEvent); ok {
					compactionEvents++
				}
			})
			c := newCompactionController(&rt.compaction, sess, sink, &userconfig.Settings{BackgroundCompaction: background})
			defer c.Close(t.Context())

			c.BeforeTurn(t.Context(), root, 100_000)

			assert.Zero(t, prov.callCount())
			assert.Nil(t, c.job)
			assert.Zero(t, compactionEvents)
			assert.Empty(t, sess.LastSummary())
		})
	}
}

func TestCompactionControllerBeforeTurnRechecksAfterBackgroundCompaction(t *testing.T) {
	t.Parallel()

	newFinishedJob := func(ctx context.Context, snapshot *session.Session, root *agent.Agent, res *compactor.Result) *backgroundCompaction {
		done := make(chan struct{})
		close(done)
		_, jobCancel := context.WithCancel(ctx)
		return &backgroundCompaction{
			done:     done,
			cancel:   jobCancel,
			snapshot: snapshot,
			agent:    root,
			result:   res,
		}
	}

	t.Run("sufficient headroom after background summary", func(t *testing.T) {
		t.Parallel()
		prov := &mockCompactor{
			id:     "anthropic/claude-test",
			opts:   map[string]any{nativeCompactionOpt: true},
			result: nativeResult(),
		}
		root := agent.New("root", "help", agent.WithModel(prov))
		rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root)), WithModelStore(mockModelStoreWithLimit{limit: 100_000}))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, rt.Close()) })

		sess := session.New(session.WithID("bg-headroom"), session.WithMessages([]session.Item{
			session.NewMessageItem(session.UserMessage("old question")),
			session.NewMessageItem(&session.Message{Message: chat.Message{Role: chat.MessageRoleAssistant, Content: "old answer"}}),
		}))
		sess.SetUsage(75_000, 0)
		snapshot := sess.Clone()

		largePrompt := strings.Repeat("word ", 20_000)
		sess.AddMessage(session.UserMessage(largePrompt))

		c := newCompactionController(&rt.compaction, sess, EventSinkFunc(func(Event) {}), &userconfig.Settings{BackgroundCompaction: true})
		defer c.Close(t.Context())
		c.job = newFinishedJob(t.Context(), snapshot, root, &compactor.Result{
			Summary:        "bg summary",
			FirstKeptEntry: 2,
			InputTokens:    500,
		})

		c.BeforeTurn(t.Context(), root, 100_000)

		assert.Nil(t, c.job)
		assert.Equal(t, "bg summary", sess.LastSummary())
		assert.Zero(t, prov.callCount(), "must not compact again when background summary leaves enough headroom")
		messages := prompt.Messages(sess, root)
		require.GreaterOrEqual(t, len(messages), 2)
		assert.Equal(t, largePrompt, messages[len(messages)-1].Content)
	})

	t.Run("huge prompt alone exceeds threshold after background summary", func(t *testing.T) {
		t.Parallel()
		prov := &mockCompactor{
			id:     "anthropic/claude-test",
			opts:   map[string]any{nativeCompactionOpt: true},
			result: nativeResult(),
		}
		root := agent.New("root", "help", agent.WithModel(prov))
		rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root)), WithModelStore(mockModelStoreWithLimit{limit: 100_000}))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, rt.Close()) })

		sess := session.New(session.WithID("bg-huge-prompt"), session.WithMessages([]session.Item{
			session.NewMessageItem(session.UserMessage("old question")),
			session.NewMessageItem(&session.Message{Message: chat.Message{Role: chat.MessageRoleAssistant, Content: "old answer"}}),
		}))
		sess.SetUsage(75_000, 0)
		snapshot := sess.Clone()

		// ~100k tokens exceeds the 90k threshold on its own, with no prior history left after the bg summary.
		hugePrompt := strings.Repeat("abcd ", 80_000)
		sess.AddMessage(session.UserMessage(hugePrompt))

		c := newCompactionController(&rt.compaction, sess, EventSinkFunc(func(Event) {}), &userconfig.Settings{BackgroundCompaction: true})
		defer c.Close(t.Context())
		c.job = newFinishedJob(t.Context(), snapshot, root, &compactor.Result{
			Summary:        "bg summary",
			FirstKeptEntry: 2,
			InputTokens:    500,
		})

		c.BeforeTurn(t.Context(), root, 100_000)

		assert.Nil(t, c.job)
		assert.Equal(t, "bg summary", sess.LastSummary())
		assert.Zero(t, prov.callCount(), "must not re-compact when only the incoming prompt remains")
		input, _ := sess.Usage()
		assert.Greater(t, input, int64(90_000))
	})

	t.Run("kept prior history plus incoming prompt still exceeds threshold", func(t *testing.T) {
		t.Parallel()
		prov := &mockCompactor{
			id:     "anthropic/claude-test",
			opts:   map[string]any{nativeCompactionOpt: true},
			result: nativeResult(),
		}
		root := agent.New("root", "help", agent.WithModel(prov))
		rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root)), WithModelStore(mockModelStoreWithLimit{limit: 100_000}))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, rt.Close()) })

		// ~75k estimated tokens kept in the background summary's tail.
		largePrior := "kept-prior-marker " + strings.Repeat("abcd ", 60_000)
		sess := session.New(session.WithID("bg-kept-tail"), session.WithMessages([]session.Item{
			session.NewMessageItem(session.UserMessage("turn 1")),
			session.NewMessageItem(&session.Message{Message: chat.Message{Role: chat.MessageRoleAssistant, Content: "answer 1"}}),
			session.NewMessageItem(session.UserMessage(largePrior)),
			session.NewMessageItem(&session.Message{Message: chat.Message{Role: chat.MessageRoleAssistant, Content: "answer 2"}}),
		}))
		sess.SetUsage(80_000, 0)
		snapshot := sess.Clone()

		// ~25k estimated tokens pushes summary (500) + keptPrior (~75k) + incoming (~25k) over 90k.
		largePrompt := "incoming-prompt-marker " + strings.Repeat("word ", 20_000)
		sess.AddMessage(session.UserMessage(largePrompt))

		c := newCompactionController(&rt.compaction, sess, EventSinkFunc(func(Event) {}), &userconfig.Settings{BackgroundCompaction: true})
		defer c.Close(t.Context())
		c.job = newFinishedJob(t.Context(), snapshot, root, &compactor.Result{
			Summary:        "bg summary",
			FirstKeptEntry: 2,
			InputTokens:    500,
		})

		c.BeforeTurn(t.Context(), root, 100_000)

		assert.Nil(t, c.job)
		assert.Equal(t, 1, prov.callCount(), "must compact remaining prior history when kept tail + incoming prompt still exceeds threshold")
		assert.Equal(t, "native summary", sess.LastSummary())

		var sawKeptPrior bool
		for _, msg := range prov.messages {
			if strings.Contains(msg.Content, "kept-prior-marker") {
				sawKeptPrior = true
			}
			assert.NotContains(t, msg.Content, "incoming-prompt-marker", "incoming prompt must not be summarized")
		}
		assert.True(t, sawKeptPrior, "remaining prior history must be included in the second compaction")

		messages := prompt.Messages(sess, root)
		require.GreaterOrEqual(t, len(messages), 2)
		assert.Equal(t, largePrompt, messages[len(messages)-1].Content, "incoming prompt must be preserved verbatim")
	})
}

func TestCompactionControllerBeforeTurnBackgroundExcludesPendingPrompt(t *testing.T) {
	t.Parallel()
	prov := &mockCompactor{
		id:     "anthropic/claude-test",
		opts:   map[string]any{nativeCompactionOpt: true},
		result: nativeResult(),
	}
	root := agent.New("root", "help", agent.WithModel(prov))
	rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root)), WithModelStore(mockModelStoreWithLimit{limit: 100_000}))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, rt.Close()) })

	// 50k recorded + ~25k pending crosses the 63k background threshold (70% of 90k)
	// without crossing the 90k blocking threshold.
	pendingPrompt := "bg-pending-prompt-marker " + strings.Repeat("word ", 20_000)
	sess := session.New(session.WithID("bg-excludes-pending"), session.WithMessages([]session.Item{
		session.NewMessageItem(session.UserMessage("old question")),
		session.NewMessageItem(&session.Message{Message: chat.Message{Role: chat.MessageRoleAssistant, Content: "old answer"}}),
		session.NewMessageItem(session.UserMessage(pendingPrompt)),
	}))
	sess.SetUsage(50_000, 0)

	c := newCompactionController(&rt.compaction, sess, EventSinkFunc(func(Event) {}), &userconfig.Settings{
		BackgroundCompaction:          true,
		BackgroundCompactionThreshold: 70,
	})
	defer c.Close(t.Context())

	c.BeforeTurn(t.Context(), root, 100_000)
	require.NotNil(t, c.job, "pending prompt tokens should trigger background compaction")

	select {
	case <-c.job.done:
	case <-t.Context().Done():
		t.Fatal("background compaction did not finish")
	}

	sess.AddMessage(&session.Message{Message: chat.Message{Role: chat.MessageRoleAssistant, Content: "reply to pending"}})
	c.BeforeTurn(t.Context(), root, 100_000)

	assert.Nil(t, c.job)
	assert.Equal(t, 1, prov.callCount())
	assert.Equal(t, "native summary", sess.LastSummary())

	for _, msg := range prov.messages {
		assert.NotContains(t, msg.Content, "bg-pending-prompt-marker", "background compaction must not summarize the pending prompt")
	}

	messages := prompt.Messages(sess, root)
	require.GreaterOrEqual(t, len(messages), 3)
	assert.Equal(t, pendingPrompt, messages[len(messages)-2].Content, "pending prompt must be preserved verbatim")
	assert.Equal(t, "reply to pending", messages[len(messages)-1].Content)
}

func TestCompactionControllerBeforeTurnStopsPendingScanAtUsageOnlyRecord(t *testing.T) {
	t.Parallel()
	prov := &mockCompactor{
		id:     "anthropic/claude-test",
		opts:   map[string]any{nativeCompactionOpt: true},
		result: nativeResult(),
	}
	root := agent.New("root", "help", agent.WithModel(prov))
	rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root)), WithModelStore(mockModelStoreWithLimit{limit: 100_000}))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, rt.Close()) })

	// 25k prompt was already sent and billed in the 75k usage-only assistant record.
	billedPrompt := "already-billed-prompt " + strings.Repeat("word ", 20_000)
	sess := session.New(session.WithID("usage-only-boundary"), session.WithMessages([]session.Item{
		session.NewMessageItem(session.UserMessage("old question")),
		session.NewMessageItem(&session.Message{Message: chat.Message{Role: chat.MessageRoleAssistant, Content: "old answer"}}),
		session.NewMessageItem(session.UserMessage(billedPrompt)),
		session.NewMessageItem(&session.Message{Message: chat.Message{
			Role:  chat.MessageRoleAssistant,
			Usage: &chat.Usage{InputTokens: 75_000, OutputTokens: 0},
		}}),
		session.NewMessageItem(session.UserMessage("short follow-up")),
	}))
	sess.SetUsage(75_000, 0)

	c := newCompactionController(&rt.compaction, sess, EventSinkFunc(func(Event) {}), nil)
	defer c.Close(t.Context())

	c.BeforeTurn(t.Context(), root, 100_000)
	assert.Zero(t, prov.callCount(), "already-billed prompt must not be double-counted past the 90k threshold")

	// Adding a large new prompt crosses 90k and must compact the already-billed prompt while preserving the new one.
	newLargePrompt := "new-pending-prompt " + strings.Repeat("word ", 16_000)
	sess.AddMessage(session.UserMessage(newLargePrompt))
	c.BeforeTurn(t.Context(), root, 100_000)

	assert.Equal(t, 1, prov.callCount())
	var sawBilled bool
	for _, msg := range prov.messages {
		if strings.Contains(msg.Content, "already-billed-prompt") {
			sawBilled = true
		}
		assert.NotContains(t, msg.Content, "new-pending-prompt")
	}
	assert.True(t, sawBilled, "already-billed prompt before usage-only record must be included in compaction")

	messages := prompt.Messages(sess, root)
	require.GreaterOrEqual(t, len(messages), 2)
	assert.Equal(t, newLargePrompt, messages[len(messages)-1].Content)
}

func TestCompactionControllerBeforeTurnSkipsUserOnlySessionWithRecordedUsage(t *testing.T) {
	t.Parallel()
	prov := &mockCompactor{
		id:     "anthropic/claude-test",
		opts:   map[string]any{nativeCompactionOpt: true},
		result: nativeResult(),
	}
	root := agent.New("root", "help", agent.WithModel(prov))
	rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root)), WithModelStore(mockModelStoreWithLimit{limit: 100_000}))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, rt.Close()) })

	sess := session.New(session.WithID("user-only-seeded"), session.WithMessages([]session.Item{
		session.NewMessageItem(session.UserMessage("only prompt")),
	}))
	sess.SetUsage(95_000, 0)

	c := newCompactionController(&rt.compaction, sess, EventSinkFunc(func(Event) {}), &userconfig.Settings{BackgroundCompaction: true})
	defer c.Close(t.Context())

	c.BeforeTurn(t.Context(), root, 100_000)

	assert.Zero(t, prov.callCount())
	assert.Nil(t, c.job)
	assert.Empty(t, sess.LastSummary())
}

func TestCompactionControllerBeforeTurnLLMReservesRoomForPendingPrompt(t *testing.T) {
	t.Parallel()
	summaryStream := newStreamBuilder().AddContent("compact summary").AddStopWithUsage(200, 50).Build()
	prov := &queueProvider{id: "test/model", streams: []chat.MessageStream{summaryStream}}
	root := agent.New("root", "help", agent.WithModel(prov))
	rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root)), WithModelStore(mockModelStoreWithLimit{limit: 100_000}))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, rt.Close()) })

	// Older turn (~55k tokens) + recent turn (~18.5k tokens, which fits the
	// default 20k keep budget) + pending prompt (~82k tokens). Keeping the
	// 18.5k recent turn alongside the 82k prompt would exceed the 100k window.
	olderTurn := "older-turn-marker " + strings.Repeat("a", 192_500)
	recentTurn := "recent-tail-marker " + strings.Repeat("a", 65_000)
	pendingPrompt := "pending-prompt-marker " + strings.Repeat("a", 287_000)

	sess := session.New(session.WithID("llm-reserve-pending"), session.WithMessages([]session.Item{
		session.NewMessageItem(session.UserMessage(olderTurn)),
		session.NewMessageItem(&session.Message{Message: chat.Message{Role: chat.MessageRoleAssistant, Content: "older answer"}}),
		session.NewMessageItem(session.UserMessage(recentTurn)),
		session.NewMessageItem(&session.Message{Message: chat.Message{Role: chat.MessageRoleAssistant, Content: "recent answer"}}),
		session.NewMessageItem(session.UserMessage(pendingPrompt)),
	}))
	sess.SetUsage(75_000, 0)

	c := newCompactionController(&rt.compaction, sess, EventSinkFunc(func(Event) {}), nil)
	defer c.Close(t.Context())

	c.BeforeTurn(t.Context(), root, 100_000)

	assert.Empty(t, prov.streams, "default LLM compaction must run")
	assert.Equal(t, "compact summary", sess.LastSummary())

	messages := prompt.Messages(sess, root)
	require.GreaterOrEqual(t, len(messages), 2)
	assert.Equal(t, pendingPrompt, messages[len(messages)-1].Content, "pending prompt must be preserved verbatim")
	for _, msg := range messages {
		assert.NotContains(t, msg.Content, "recent-tail-marker", "recent tail must be summarized to leave room for the pending prompt")
	}

	input, output := sess.Usage()
	assert.Zero(t, output)
	assert.Less(t, input, int64(100_000), "post-compaction prompt must fit within the 100k context window")
}

func TestCompactionControllerBeforeTurnBackgroundLLMReservesRoomForPendingPrompt(t *testing.T) {
	t.Parallel()
	summaryStream := newStreamBuilder().AddContent("bg llm summary").AddStopWithUsage(200, 50).Build()
	prov := &queueProvider{id: "test/model", streams: []chat.MessageStream{summaryStream}}
	root := agent.New("root", "help", agent.WithModel(prov))
	rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root)), WithModelStore(mockModelStoreWithLimit{limit: 100_000}))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, rt.Close()) })

	// 12k recorded + ~75k pending = ~87k: crosses the 63k background threshold
	// (70% of 90k) without crossing the 90k blocking threshold. Prior history
	// totals ~25k (10k older + 15k recent), so without reserving room the 15k
	// recent turn would be kept verbatim; with 75k reserved on a 100k window
	// (16k summary cap), only 9k remains, so the 15k recent turn is summarized.
	olderTurn := "bg-older-turn-marker " + strings.Repeat("a", 35_000)
	recentTurn := "bg-recent-tail-marker " + strings.Repeat("a", 52_500)
	pendingPrompt := "bg-pending-prompt-marker " + strings.Repeat("a", 262_500)

	sess := session.New(session.WithID("bg-llm-reserve-pending"), session.WithMessages([]session.Item{
		session.NewMessageItem(session.UserMessage(olderTurn)),
		session.NewMessageItem(&session.Message{Message: chat.Message{Role: chat.MessageRoleAssistant, Content: "earlier answer"}}),
		session.NewMessageItem(session.UserMessage(recentTurn)),
		session.NewMessageItem(&session.Message{Message: chat.Message{Role: chat.MessageRoleAssistant, Content: "recent answer"}}),
		session.NewMessageItem(session.UserMessage(pendingPrompt)),
	}))
	sess.SetUsage(12_000, 0)

	c := newCompactionController(&rt.compaction, sess, EventSinkFunc(func(Event) {}), &userconfig.Settings{
		BackgroundCompaction:          true,
		BackgroundCompactionThreshold: 70,
	})
	defer c.Close(t.Context())

	c.BeforeTurn(t.Context(), root, 100_000)
	require.NotNil(t, c.job, "background compaction should start")

	select {
	case <-c.job.done:
	case <-t.Context().Done():
		t.Fatal("background compaction did not finish")
	}

	sess.AddMessage(&session.Message{Message: chat.Message{Role: chat.MessageRoleAssistant, Content: "reply to pending"}})
	require.True(t, c.collect(t.Context(), false), "finished background compaction must apply")

	assert.Nil(t, c.job)
	assert.Equal(t, "bg llm summary", sess.LastSummary())

	messages := prompt.Messages(sess, root)
	require.GreaterOrEqual(t, len(messages), 3)
	assert.Equal(t, pendingPrompt, messages[len(messages)-2].Content, "pending prompt must be preserved verbatim")
	assert.Equal(t, "reply to pending", messages[len(messages)-1].Content)
	for _, msg := range messages {
		assert.NotContains(t, msg.Content, "bg-recent-tail-marker", "background LLM compaction must summarize the recent tail to reserve room for the pending prompt")
	}
}

func TestCompactionControllerBeforeTurnStopsPendingScanAtCompletedEmptyRetry(t *testing.T) {
	t.Parallel()
	prov := &mockCompactor{
		id:     "anthropic/claude-test",
		opts:   map[string]any{nativeCompactionOpt: true},
		result: nativeResult(),
	}
	root := agent.New("root", "help", agent.WithModel(prov))
	rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root)), WithModelStore(mockModelStoreWithLimit{limit: 100_000}))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, rt.Close()) })

	// 25k prompt was already sent and billed, ending in a completed empty retry
	// (dropped by ConversationItems, retained by ReplayItems).
	billedPrompt := "already-billed-empty-retry " + strings.Repeat("word ", 20_000)
	sess := session.New(session.WithID("empty-retry-boundary"), session.WithMessages([]session.Item{
		session.NewMessageItem(session.UserMessage("old question")),
		session.NewMessageItem(&session.Message{Message: chat.Message{Role: chat.MessageRoleAssistant, Content: "old answer"}}),
		session.NewMessageItem(session.UserMessage(billedPrompt)),
		session.NewMessageItem(&session.Message{Message: chat.Message{
			Role:      chat.MessageRoleAssistant,
			MessageID: "retry-root",
			Content:   "partial before EOF",
		}}),
		session.NewMessageItem(&session.Message{Message: chat.Message{
			Role:         chat.MessageRoleAssistant,
			MessageID:    "retry-2",
			RetryOf:      "retry-root",
			FinishReason: "stop",
			Usage:        &chat.Usage{InputTokens: 75_000, OutputTokens: 0},
		}}),
		session.NewMessageItem(session.UserMessage("short follow-up")),
	}))
	sess.SetUsage(75_000, 0)

	c := newCompactionController(&rt.compaction, sess, EventSinkFunc(func(Event) {}), nil)
	defer c.Close(t.Context())

	c.BeforeTurn(t.Context(), root, 100_000)
	assert.Zero(t, prov.callCount(), "already-billed prompt before completed empty retry must not be double-counted past 90k")

	// Adding a large new prompt crosses 90k; the billed prompt must be summarized
	// while the follow-up and new prompt remain preserved in ConversationItems coordinates.
	newLargePrompt := "new-pending-after-retry " + strings.Repeat("word ", 16_000)
	sess.AddMessage(session.UserMessage(newLargePrompt))
	c.BeforeTurn(t.Context(), root, 100_000)

	assert.Equal(t, 1, prov.callCount())
	var sawBilled bool
	for _, msg := range prov.messages {
		if strings.Contains(msg.Content, "already-billed-empty-retry") {
			sawBilled = true
		}
		assert.NotContains(t, msg.Content, "new-pending-after-retry")
	}
	assert.True(t, sawBilled, "already-billed prompt before completed empty retry must be included in compaction")

	messages := prompt.Messages(sess, root)
	require.GreaterOrEqual(t, len(messages), 3)
	assert.Equal(t, "short follow-up", messages[len(messages)-2].Content, "FirstKeptEntry must stay in ConversationItems coordinates")
	assert.Equal(t, newLargePrompt, messages[len(messages)-1].Content)
}

func TestCompactionControllerAfterMessagesBackgroundApplyNotDoubleCountedInBeforeTurn(t *testing.T) {
	t.Parallel()
	prov := &mockCompactor{
		id:     "anthropic/claude-test",
		opts:   map[string]any{nativeCompactionOpt: true},
		result: nativeResult(),
	}
	root := agent.New("root", "help", agent.WithModel(prov))
	rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root)), WithModelStore(mockModelStoreWithLimit{limit: 100_000}))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, rt.Close()) })

	// Kept prior turn (~15k) + follow-up (~40k) = ~55.5k after background summary
	// (below 90k), while double-counting the 40k follow-up would reach ~95.5k (>= 90k).
	keptPrior := "kept-prior " + strings.Repeat("a", 52_500)
	sess := session.New(session.WithID("after-messages-then-before-turn"), session.WithMessages([]session.Item{
		session.NewMessageItem(session.UserMessage("turn 1")),
		session.NewMessageItem(&session.Message{Message: chat.Message{Role: chat.MessageRoleAssistant, Content: "answer 1"}}),
		session.NewMessageItem(session.UserMessage(keptPrior)),
		session.NewMessageItem(&session.Message{Message: chat.Message{Role: chat.MessageRoleAssistant, Content: "answer 2"}}),
	}))
	sess.SetUsage(75_000, 0)
	snapshot := sess.Clone()

	before := sess.OwnMessageCount()
	followUp := "follow-up-prompt " + strings.Repeat("a", 140_000)
	sess.AddMessage(session.UserMessage(followUp))

	done := make(chan struct{})
	close(done)
	_, jobCancel := context.WithCancel(t.Context())
	c := newCompactionController(&rt.compaction, sess, EventSinkFunc(func(Event) {}), &userconfig.Settings{BackgroundCompaction: true})
	defer c.Close(t.Context())
	c.job = &backgroundCompaction{
		done:     done,
		cancel:   jobCancel,
		snapshot: snapshot,
		agent:    root,
		result: &compactor.Result{
			Summary:        "bg summary",
			FirstKeptEntry: 2,
			InputTokens:    500,
		},
	}

	c.AfterMessages(t.Context(), root, 100_000, before)
	assert.Nil(t, c.job)
	assert.Equal(t, "bg summary", sess.LastSummary())
	assert.Zero(t, prov.callCount())

	c.BeforeTurn(t.Context(), root, 100_000)
	assert.Zero(t, prov.callCount(), "follow-up already folded into Usage by AfterMessages must not be double-counted in BeforeTurn")
}

func TestCompactionControllerBeforeTurnLLMEstimatorConsistentWithEmptyRetryScale(t *testing.T) {
	t.Parallel()
	for _, background := range []bool{false, true} {
		t.Run(fmt.Sprintf("background=%t", background), func(t *testing.T) {
			t.Parallel()
			summaryStream := newStreamBuilder().AddContent("scaled summary").AddStopWithUsage(200, 50).Build()
			prov := &queueProvider{id: "test/model", streams: []chat.MessageStream{summaryStream}}
			root := agent.New("root", "help", agent.WithModel(prov))
			rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root)), WithModelStore(mockModelStoreWithLimit{limit: 100_000}))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, rt.Close()) })

			// Two usage anchors calibrate the estimator to ~2x heuristic scale, with
			// the second anchor on a completed empty retry (present in ReplayItems,
			// dropped from CompactionInput).
			// - Turn 1 heuristic: ~5k -> Usage.InputTokens = 10k (2x)
			// - Turn 2 (recent-tail-marker) heuristic: ~3.5k -> at 1x fits 4k keep
			//   budget, but at 2x costs ~7k (> 4k) and must be summarized.
			// - Empty retry carries Usage.InputTokens = 17k (2x of 5k + 3.5k).
			// - Pending prompt heuristic: ~40k -> at 2x reserves ~80k, leaving 4k
			//   keep budget on a 100k window (16k summary cap).
			olderTurn := "older-turn " + strings.Repeat("a", 17_500)
			recentTurn := "scaled-recent-tail-marker " + strings.Repeat("a", 12_250)
			pendingPrompt := "scaled-pending-prompt-marker " + strings.Repeat("a", 140_000)

			sess := session.New(session.WithID("llm-empty-retry-scale"), session.WithMessages([]session.Item{
				session.NewMessageItem(session.UserMessage(olderTurn)),
				session.NewMessageItem(&session.Message{Message: chat.Message{
					Role:    chat.MessageRoleAssistant,
					Content: "older answer",
					Usage:   &chat.Usage{InputTokens: 10_000, OutputTokens: 20},
				}}),
				session.NewMessageItem(session.UserMessage(recentTurn)),
				session.NewMessageItem(&session.Message{Message: chat.Message{
					Role:      chat.MessageRoleAssistant,
					MessageID: "scale-retry-root",
					Content:   "partial",
				}}),
				session.NewMessageItem(&session.Message{Message: chat.Message{
					Role:         chat.MessageRoleAssistant,
					MessageID:    "scale-retry-2",
					RetryOf:      "scale-retry-root",
					FinishReason: "stop",
					Usage:        &chat.Usage{InputTokens: 17_000, OutputTokens: 0},
				}}),
				session.NewMessageItem(session.UserMessage(pendingPrompt)),
			}))
			var settings *userconfig.Settings
			if background {
				// 5k recorded + 80k pending = 85k: crosses 70% of 90k (63k) without
				// crossing the 90k blocking threshold.
				sess.SetUsage(5_000, 0)
				settings = &userconfig.Settings{
					BackgroundCompaction:          true,
					BackgroundCompactionThreshold: 70,
				}
			} else {
				// 17k recorded + 80k pending = 97k >= 90k blocking threshold.
				sess.SetUsage(17_000, 0)
			}

			c := newCompactionController(&rt.compaction, sess, EventSinkFunc(func(Event) {}), settings)
			defer c.Close(t.Context())

			c.BeforeTurn(t.Context(), root, 100_000)
			if background {
				require.NotNil(t, c.job, "background compaction should start")
				select {
				case <-c.job.done:
				case <-t.Context().Done():
					t.Fatal("background compaction did not finish")
				}
				require.True(t, c.collect(t.Context(), false))
			}

			assert.Equal(t, "scaled summary", sess.LastSummary())
			messages := prompt.Messages(sess, root)
			require.GreaterOrEqual(t, len(messages), 2)
			assert.Equal(t, pendingPrompt, messages[len(messages)-1].Content, "pending prompt must be preserved verbatim")
			for _, msg := range messages {
				assert.NotContains(t, msg.Content, "scaled-recent-tail-marker", "recent tail must be sized with the same 2x estimator as the pending reserve")
			}
		})
	}
}

func TestPrepareModelTurnSteerCountsAndPreservesFullPendingTurn(t *testing.T) {
	t.Parallel()
	prov := &mockCompactor{
		id:     "anthropic/claude-test",
		opts:   map[string]any{nativeCompactionOpt: true},
		result: nativeResult(),
	}
	root := agent.New("root", "help", agent.WithModel(prov))
	rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root)), WithModelStore(mockModelStoreWithLimit{limit: 100_000}))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, rt.Close()) })

	// 50k recorded + ~39k already-pending = 89k (< 90k); draining an additional
	// ~15k steered message brings the full pending turn to ~54k (total 104k >= 90k).
	alreadyPending := "already-pending-marker " + strings.Repeat("a", 136_500)
	steeredPrompt := "steered-prompt-marker " + strings.Repeat("a", 52_500)

	sess := session.New(session.WithID("steer-full-pending"), session.WithMessages([]session.Item{
		session.NewMessageItem(session.UserMessage("old question")),
		session.NewMessageItem(&session.Message{Message: chat.Message{Role: chat.MessageRoleAssistant, Content: "old answer"}}),
		session.NewMessageItem(session.UserMessage(alreadyPending)),
	}))
	sess.SetUsage(50_000, 0)

	// Queue steering message before prepareModelTurn runs.
	require.NoError(t, rt.Steer(t.Context(), QueuedMessage{Content: steeredPrompt}))

	sink := EventSinkFunc(func(Event) {})
	ls := &loopState{
		compaction: newCompactionController(&rt.compaction, sess, sink, nil),
	}
	defer ls.compaction.Close(t.Context())
	sr := &streamRun{
		r:     rt,
		sess:  sess,
		agent: root,
		ls:    ls,
		rec:   rt.newRunRecord(sess, nil),
		sink:  sink,
	}

	require.True(t, sr.prepareModelTurn(t.Context(), true, 100_000))

	assert.Equal(t, 1, prov.callCount(), "draining steering must count the full pending turn past 90k")
	assert.Equal(t, "native summary", sess.LastSummary())
	for _, msg := range prov.messages {
		assert.NotContains(t, msg.Content, "already-pending-marker", "existing pending prompt must not be summarized")
		assert.NotContains(t, msg.Content, "steered-prompt-marker", "steered prompt must not be summarized")
	}

	messages := prompt.Messages(sess, root)
	require.GreaterOrEqual(t, len(messages), 3)
	assert.Equal(t, alreadyPending, messages[len(messages)-2].Content, "existing pending prompt must be preserved verbatim")
	assert.Equal(t, steeredPrompt, messages[len(messages)-1].Content, "steered prompt must be preserved verbatim")
}

func TestPrepareModelTurnSteerDoesNotDoubleCompactAfterBlockingLLM(t *testing.T) {
	t.Parallel()
	// Provide two summary streams so a spurious second compaction would succeed
	// and consume the second stream instead of failing silently.
	prov := &queueProvider{
		id: "test/model",
		streams: []chat.MessageStream{
			newStreamBuilder().AddContent("first summary").AddStopWithUsage(200, 50).Build(),
			newStreamBuilder().AddContent("second summary").AddStopWithUsage(200, 50).Build(),
		},
	}
	root := agent.New("root", "help", agent.WithModel(prov))
	rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root)), WithModelStore(mockModelStoreWithLimit{limit: 100_000}))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, rt.Close()) })

	// 75k recorded + ~46k pending = ~121k (>= 90k), with a ~5k recent turn that
	// fits in the kept-tail budget alongside the 46k prompt. With a tiny steer
	// queued, prepareModelTurn must compact once, not twice.
	olderTurn := "older-turn " + strings.Repeat("a", 105_000)
	recentTurn := "recent-5k-turn " + strings.Repeat("a", 17_500)
	alreadyPending := "pending-46k-marker " + strings.Repeat("a", 161_000)

	sess := session.New(session.WithID("steer-no-double-compact"), session.WithMessages([]session.Item{
		session.NewMessageItem(session.UserMessage(olderTurn)),
		session.NewMessageItem(&session.Message{Message: chat.Message{Role: chat.MessageRoleAssistant, Content: "older answer"}}),
		session.NewMessageItem(session.UserMessage(recentTurn)),
		session.NewMessageItem(&session.Message{Message: chat.Message{Role: chat.MessageRoleAssistant, Content: "recent answer"}}),
		session.NewMessageItem(session.UserMessage(alreadyPending)),
	}))
	sess.SetUsage(75_000, 0)

	require.NoError(t, rt.Steer(t.Context(), QueuedMessage{Content: "tiny steer"}))

	sink := EventSinkFunc(func(Event) {})
	ls := &loopState{
		compaction: newCompactionController(&rt.compaction, sess, sink, nil),
	}
	defer ls.compaction.Close(t.Context())
	sr := &streamRun{
		r:     rt,
		sess:  sess,
		agent: root,
		ls:    ls,
		rec:   rt.newRunRecord(sess, nil),
		sink:  sink,
	}

	require.True(t, sr.prepareModelTurn(t.Context(), true, 100_000))

	assert.Equal(t, "first summary", sess.LastSummary(), "prepareModelTurn must compact once, not twice")
	assert.Len(t, prov.streams, 1, "second summary stream must remain unused")

	messages := prompt.Messages(sess, root)
	require.GreaterOrEqual(t, len(messages), 3)
	assert.Equal(t, alreadyPending, messages[len(messages)-2].Content)
	assert.Equal(t, "tiny steer", messages[len(messages)-1].Content)
}

func TestCompactionControllerBeforeTurnHookSummarySizesKeptTailForPromptSummary(t *testing.T) {
	t.Parallel()

	// ~20k-token hook summary exceeds the LLM's 16k cap. Alongside a ~75k
	// pending prompt on a 100k window, only ~5k remains for kept history, so
	// an ~8k recent turn (which would fit under the 16k cap assumption) must
	// be dropped so summary + pending prompt fit within 100k.
	hookSummary := "hook-summary-marker " + strings.Repeat("a", 70_000)
	olderTurn := "hook-older-turn " + strings.Repeat("a", 87_500)
	recentTurn := "hook-recent-8k-marker " + strings.Repeat("a", 28_000)
	pendingPrompt := "hook-pending-75k-marker " + strings.Repeat("a", 262_500)

	root := agent.New("root", "help",
		agent.WithModel(&mockProvider{id: "test/model"}),
		agent.WithHooks(&latest.HooksConfig{
			BeforeCompaction: []latest.HookDefinition{{Type: "builtin", Command: "large-hook-summary"}},
		}),
	)
	rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root)), WithModelStore(mockModelStoreWithLimit{limit: 100_000}))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, rt.Close()) })
	require.NoError(t, rt.hooks.registry.RegisterBuiltin("large-hook-summary", func(context.Context, *hooks.Input, []string) (*hooks.Output, error) {
		return &hooks.Output{HookSpecificOutput: &hooks.HookSpecificOutput{Summary: hookSummary}}, nil
	}))

	sess := session.New(session.WithID("hook-summary-budget"), session.WithMessages([]session.Item{
		session.NewMessageItem(session.UserMessage(olderTurn)),
		session.NewMessageItem(&session.Message{Message: chat.Message{Role: chat.MessageRoleAssistant, Content: "older answer"}}),
		session.NewMessageItem(session.UserMessage(recentTurn)),
		session.NewMessageItem(&session.Message{Message: chat.Message{Role: chat.MessageRoleAssistant, Content: "recent answer"}}),
		session.NewMessageItem(session.UserMessage(pendingPrompt)),
	}))
	sess.SetUsage(33_000, 0)

	c := newCompactionController(&rt.compaction, sess, EventSinkFunc(func(Event) {}), nil)
	defer c.Close(t.Context())

	c.BeforeTurn(t.Context(), root, 100_000)

	assert.Equal(t, hookSummary, sess.LastSummary())

	messages := prompt.Messages(sess, root)
	require.GreaterOrEqual(t, len(messages), 2)
	assert.Equal(t, pendingPrompt, messages[len(messages)-1].Content, "pending prompt must be preserved verbatim")
	for _, msg := range messages {
		assert.NotContains(t, msg.Content, "hook-recent-8k-marker", "8k recent tail must be dropped when 20k hook summary + 75k pending prompt only leave ~5k")
	}

	input, output := sess.Usage()
	assert.Zero(t, output)
	assert.Less(t, input, int64(100_000), "post-compaction prompt must fit within the 100k context window")
}
