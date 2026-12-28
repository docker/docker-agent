package leantui

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/leantui/ui"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
)

func TestAgentInfoContextLimitShownBeforeUsage(t *testing.T) {
	t.Parallel()
	m := bareModel(24)

	m.handleEvent(t.Context(), runtime.AgentInfo("root", "test/model", "", "", 200_000))

	assert.Equal(t, int64(200_000), m.status.ContextLimit)
	assert.Contains(t, ui.RenderContext(m.status), "0% · 0/200.0k")
}

func TestTokenUsageEventAggregatesSessionCost(t *testing.T) {
	t.Parallel()
	m := bareModel(24)

	m.handleEvent(t.Context(), runtime.StreamStarted("root-session", "root"))
	m.handleEvent(t.Context(), runtime.NewTokenUsageEvent("root-session", "root", &runtime.Usage{
		InputTokens:   2_000,
		OutputTokens:  1_000,
		ContextLength: 3_000,
		ContextLimit:  10_000,
		Cost:          0.10,
	}))
	m.handleEvent(t.Context(), runtime.StreamStarted("child-session", "developer"))
	m.handleEvent(t.Context(), runtime.NewTokenUsageEvent("child-session", "developer", &runtime.Usage{
		InputTokens:   800,
		OutputTokens:  200,
		ContextLength: 1_000,
		ContextLimit:  20_000,
		Cost:          0.05,
	}))

	assert.Equal(t, int64(1_000), m.status.Tokens)
	assert.InDelta(t, 0.15, m.status.Cost, 0.0001)
	assert.True(t, m.status.CostKnown)
	assert.Contains(t, strings.Join(ui.RenderStatus(m.status, 80), "\n"), "$0.15")

	m.handleEvent(t.Context(), runtime.StreamStopped("child-session", "developer", "normal"))

	assert.Equal(t, int64(3_000), m.status.Tokens)
	assert.InDelta(t, 0.15, m.status.Cost, 0.0001)
}

func TestTokenUsageBeforeStreamUsesFirstSessionAsRoot(t *testing.T) {
	t.Parallel()
	m := bareModel(24)

	m.handleEvent(t.Context(), runtime.NewTokenUsageEvent("root-session", "root", &runtime.Usage{
		InputTokens:   2_000,
		OutputTokens:  1_000,
		ContextLength: 3_000,
		ContextLimit:  10_000,
		Cost:          0.10,
	}))
	m.handleEvent(t.Context(), runtime.NewTokenUsageEvent("child-session", "developer", &runtime.Usage{
		InputTokens:   800,
		OutputTokens:  200,
		ContextLength: 1_000,
		ContextLimit:  20_000,
		Cost:          0.05,
	}))

	assert.Equal(t, "root-session", m.usage.RootSessionID())
	assert.Equal(t, int64(3_000), m.status.Tokens)
	assert.InDelta(t, 0.15, m.status.Cost, 0.0001)
}

func TestEmptySessionUsageDoesNotOverrideSessionScopedUsage(t *testing.T) {
	t.Parallel()
	m := bareModel(24)

	m.handleEvent(t.Context(), runtime.NewTokenUsageEvent("root-session", "root", &runtime.Usage{
		InputTokens:   2_000,
		OutputTokens:  1_000,
		ContextLength: 3_000,
		ContextLimit:  10_000,
		Cost:          0.10,
	}))
	m.handleEvent(t.Context(), runtime.NewTokenUsageEvent("", "root", &runtime.Usage{
		InputTokens:   50,
		ContextLength: 50,
		Cost:          0.99,
	}))

	assert.Equal(t, int64(3_000), m.status.Tokens)
	assert.InDelta(t, 0.10, m.status.Cost, 0.0001)
}

// leantuiCostItem returns an assistant-message item carrying the given cost.
func leantuiCostItem(agentName string, cost float64) session.Item {
	return session.Item{Message: &session.Message{
		AgentName: agentName,
		Message:   chat.Message{Role: chat.MessageRoleAssistant, Content: "done", Cost: cost},
	}}
}

// TestRestoredSessionCostDoesNotDecreaseAfterCompaction is a regression test
// for the footer total dropping after a session restore: the startup usage
// event carries the restored total (own + embedded sub-session costs), and
// the next root event — compaction emits one right away — used to replace it
// with an own-cost-only snapshot, shrinking the total.
func TestRestoredSessionCostDoesNotDecreaseAfterCompaction(t *testing.T) {
	t.Parallel()
	m := bareModel(24)

	// Restored session: $0.10 direct + $0.05 embedded sub-session.
	sess := session.New()
	sess.InputTokens = 800
	sess.OutputTokens = 200
	sess.Messages = append(sess.Messages, leantuiCostItem("root", 0.10))
	sub := session.New(session.WithParentID(sess.ID))
	sub.Messages = append(sub.Messages, leantuiCostItem("developer", 0.05))
	sess.Messages = append(sess.Messages, session.Item{SubSession: sub})

	// Session restore: EmitStartupInfo emits the restored session's usage.
	m.handleEvent(t.Context(), runtime.NewTokenUsageEvent(sess.ID, "root", runtime.SessionUsage(sess, 10_000)))
	assert.InDelta(t, 0.15, m.status.Cost, 0.0001)

	// Compaction appends a $0.01 summary and immediately emits the session's
	// usage (see compactWithReason).
	sess.ApplyCompaction(100, 0, session.Item{Summary: "summary", Cost: 0.01})
	m.handleEvent(t.Context(), runtime.NewTokenUsageEvent(sess.ID, "root", runtime.SessionUsage(sess, 10_000)))
	assert.InDelta(t, 0.16, m.status.Cost, 0.0001,
		"the total must keep the embedded sub-session cost and gain the summary cost")
}

// TestLiveSubSessionCostNotDoubleCounted drives the live delegation flow
// through the runtime's own usage snapshots: the child reports its own cost
// while it runs, and once it completes and attaches to the root the root's
// next event must not fold the child in again.
func TestLiveSubSessionCostNotDoubleCounted(t *testing.T) {
	t.Parallel()
	m := bareModel(24)

	root := session.New()
	root.Messages = append(root.Messages, leantuiCostItem("root", 0.10))
	m.handleEvent(t.Context(), runtime.StreamStarted(root.ID, "root"))
	m.handleEvent(t.Context(), runtime.NewTokenUsageEvent(root.ID, "root", runtime.SessionUsage(root, 10_000)))

	child := session.New(session.WithParentID(root.ID))
	child.Messages = append(child.Messages, leantuiCostItem("developer", 0.05))
	m.handleEvent(t.Context(), runtime.StreamStarted(child.ID, "developer"))
	m.handleEvent(t.Context(), runtime.NewTokenUsageEvent(child.ID, "developer", runtime.SessionUsage(child, 10_000)))
	assert.InDelta(t, 0.15, m.status.Cost, 0.0001)

	// Child completes: its stream stops and it is attached to the root.
	m.handleEvent(t.Context(), runtime.StreamStopped(child.ID, "developer", "normal"))
	root.AddLiveSubSession(child)

	m.handleEvent(t.Context(), runtime.NewTokenUsageEvent(root.ID, "root", runtime.SessionUsage(root, 10_000)))
	assert.InDelta(t, 0.15, m.status.Cost, 0.0001, "root own + child own, not double-counted")
}

// TestSessionCompactionDrivesGaugeState verifies the status line adopts the
// usage event's compaction threshold and flips to "compacting…" for the
// started→completed window of a SessionCompactionEvent.
func TestSessionCompactionDrivesGaugeState(t *testing.T) {
	t.Parallel()
	m := bareModel(24)

	m.handleEvent(t.Context(), runtime.StreamStarted("root-session", "root"))
	m.handleEvent(t.Context(), runtime.NewTokenUsageEvent("root-session", "root", &runtime.Usage{
		InputTokens:         6_000,
		OutputTokens:        3_000,
		ContextLength:       9_000,
		ContextLimit:        10_000,
		CompactionThreshold: 0.95,
	}))
	assert.InDelta(t, 0.95, m.status.CompactionThreshold, 0.0001)
	assert.Contains(t, ui.RenderContext(m.status), "90%")

	m.handleEvent(t.Context(), runtime.SessionCompaction("root-session", "started", "root"))
	assert.True(t, m.status.Compacting)
	out := ui.RenderContext(m.status)
	assert.Contains(t, out, "compacting…")
	assert.NotContains(t, out, "90%")

	m.handleEvent(t.Context(), runtime.SessionCompactionCompleted("root-session", runtime.CompactionOutcomeApplied, "root"))
	assert.False(t, m.status.Compacting)
	out = ui.RenderContext(m.status)
	assert.NotContains(t, out, "compacting…")
	assert.Contains(t, out, "90%")
}

func TestTokenUsageFooterRetainsUnpriced(t *testing.T) {
	t.Parallel()
	m := bareModel(24)
	ctx := t.Context()
	record := func(id string, cost float64, unpriced bool) {
		m.handleEvent(ctx, runtime.NewTokenUsageEvent(id, "agent", &runtime.Usage{
			Cost: cost, Unpriced: unpriced,
		}))
	}
	check := func(cost float64, unpriced bool) {
		t.Helper()
		assert.InDelta(t, cost, m.status.Cost, 0.0001)
		assert.Equal(t, unpriced, strings.Contains(ui.RenderContext(m.status), "+ unpriced"))
	}

	// Before session usage exists, side work supplies the footer.
	record("", 0, true)
	check(0, true)

	m.handleEvent(ctx, runtime.StreamStarted("root", "root"))
	record("root", 0.10, true)
	check(0.10, true)

	// Starting a child before its first usage event must retain the root marker.
	m.handleEvent(ctx, runtime.StreamStarted("child", "developer"))
	check(0.10, true)
	record("child", 0.05, false)
	check(0.15, true)

	record("root", 0.10, false)
	check(0.15, false)
	record("child", 0.05, true)
	check(0.15, true)
	m.handleEvent(ctx, runtime.StreamStopped("child", "developer", "normal"))
	check(0.15, true)

	// Empty-session usage cannot override the recorded session totals.
	record("", 0, false)
	check(0.15, true)
	record("child", 0.05, false)
	check(0.15, false)
	record("root", 0.10, true)
	check(0.15, true)

	m.resetConversation()
	check(0, false)
	record("new", 0, false)
	check(0, false)
}

func TestSessionUsageFooterIncludesSideUsageKnownness(t *testing.T) {
	t.Parallel()
	zero := 0.0
	for _, kind := range []string{"auxiliary", "evaluation"} {
		for _, tc := range []struct {
			name     string
			cost     *float64
			unpriced bool
		}{
			{"unknown", nil, true},
			{"free", &zero, false},
		} {
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				m := bareModel(24)
				sess := session.New()
				sess.Messages = append(sess.Messages, leantuiCostItem("root", 0.25))
				switch kind {
				case "auxiliary":
					sess.AddAuxiliaryUsage(&session.AuxiliaryUsage{ID: "side", Cost: tc.cost})
				case "evaluation":
					sess.AddEvaluation(&session.Evaluation{ID: "eval", Cost: tc.cost})
				}
				m.handleEvent(t.Context(), runtime.NewTokenUsageEvent(sess.ID, "root", runtime.SessionUsage(sess, 10_000)))
				assert.InDelta(t, 0.25, m.status.Cost, 0.0001)
				assert.Equal(t, tc.unpriced, strings.Contains(ui.RenderContext(m.status), "+ unpriced"))
			})
		}
	}
}
