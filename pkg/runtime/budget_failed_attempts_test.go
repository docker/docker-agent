package runtime

import (
	"io"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/model/provider/anthropic/anthropictest"
	"github.com/docker/docker-agent/pkg/modelsdev"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/team"
)

// A failed attempt is billed like any other, so its usage counts toward the
// budget, and an exhausted budget stops the retries.
func TestBudgetCountsSchemaFailures(t *testing.T) {
	t.Parallel()

	// Each reply uses 10 input and 7 output tokens: $17 at $1 per token.
	const million = 1_000_000
	failure := anthropictest.SchemaFailureReply("msg_failed", "partial", "record")
	ok := anthropictest.TextReply("msg_ok", "done", 10)

	for name, tc := range map[string]struct {
		budget       latest.BudgetConfig
		replies      []string
		wantRequests int
		wantLimit    string
	}{
		"within budget":            {latest.BudgetConfig{MaxTokens: 1000, MaxCost: 1000}, []string{failure, ok}, 2, ""},
		"every attempt fails":      {latest.BudgetConfig{MaxTokens: 1000, MaxCost: 1000}, []string{failure}, 3, ""},
		"max_tokens stops retries": {latest.BudgetConfig{MaxTokens: 30}, []string{failure}, 2, "max_tokens"},
		"max_cost stops retries":   {latest.BudgetConfig{MaxCost: 30}, []string{failure}, 2, "max_cost"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			server := anthropictest.NewServer(t, tc.replies...)
			rt := anthropicRuntime(t, server, "claude-sonnet-5-6", nil, session.NewInMemorySessionStore(),
				mockModelStoreWithCostAndLimit{limit: million, cost: modelsdev.Cost{Input: million, Output: million}})
			WithBudget(&tc.budget)(rt)

			var limit string
			var failed bool
			for _, ev := range drainRunStream(t, rt, session.New(session.WithUserMessage("go"))) {
				switch ev := ev.(type) {
				case *BudgetExceededEvent:
					limit = ev.Limit
				case *ErrorEvent:
					failed = true
				}
			}

			assert.Len(t, server.Requests(), tc.wantRequests)
			assert.Equal(t, tc.wantLimit, limit)
			assert.Equal(t, name == "every attempt fails", failed)
			spent := rt.currentBudget().snapshot()[0].Snapshot
			assert.Equal(t, int64(17*tc.wantRequests), spent.Tokens)
			assert.InDelta(t, float64(17*tc.wantRequests), spent.Cost, 1e-9)
		})
	}
}

// Attempts share the turn's working time: none is counted twice or lost.
func TestBudgetCountsFailedAttemptTimeOnce(t *testing.T) {
	t.Parallel()

	usage := func(b *streamBuilder) *streamBuilder {
		b.responses = append(b.responses, chat.MessageStreamResponse{Usage: &chat.Usage{InputTokens: 10, OutputTokens: 7}})
		return b
	}
	broken := func() chat.MessageStream {
		return &failingReplyStream{mockStream: usage(newStreamBuilder().AddContent("partial")).Build(), err: io.ErrUnexpectedEOF}
	}
	for name, tc := range map[string]struct {
		streams    []chat.MessageStream
		wantTokens int64
	}{
		"recovers": {[]chat.MessageStream{broken(), newStreamBuilder().AddContent("done").AddStopWithUsage(10, 7).Build()}, 34},
		"gives up": {[]chat.MessageStream{broken(), broken(), broken()}, 51},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				model := &queueProvider{id: "test/main", streams: tc.streams}
				rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(agent.New("root", "test", agent.WithModel(model)))),
					WithModelStore(mockModelStoreWithLimit{limit: 100_000}), WithSessionCompaction(false),
					WithBudget(&latest.BudgetConfig{MaxTokens: 1000, MaxTime: latest.Duration{Duration: time.Hour}}))
				require.NoError(t, err)
				defer func() { assert.NoError(t, rt.Close()) }()

				start := time.Now()
				drainRunStream(t, rt, session.New(session.WithUserMessage("go")))

				spent := rt.currentBudget().snapshot()[0].Snapshot
				assert.Equal(t, tc.wantTokens, spent.Tokens)
				assert.Positive(t, spent.Elapsed)
				assert.Equal(t, time.Since(start), spent.Elapsed)
			})
		})
	}
}
