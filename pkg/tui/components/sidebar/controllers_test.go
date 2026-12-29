package sidebar

import (
	"errors"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/plans"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tui/animation"
	"github.com/docker/docker-agent/pkg/tui/components/spinner"
	"github.com/docker/docker-agent/pkg/tui/messages"
	"github.com/docker/docker-agent/pkg/tui/service"
	"github.com/docker/docker-agent/pkg/tui/styles"
)

func TestTransferState_LifecycleAndTimers(t *testing.T) {
	t.Parallel()

	ar := animation.NewRuntime()
	ts := newTransferState(ar)
	t.Cleanup(ts.clear)

	assert.False(t, ts.inFlight())
	_, ok := ts.visible()
	assert.False(t, ok)

	// Stop on empty stack is a no-op.
	res, dirty := ts.setSwitching(false, "coder", "root")
	assert.False(t, dirty)
	assert.False(t, res.Accepted)

	// Start A -> B.
	res, dirty = ts.setSwitching(true, "root", "coder")
	require.True(t, dirty)
	require.True(t, res.Accepted)
	require.Len(t, res.Timers, 2)
	assert.True(t, ts.inFlight())
	assert.True(t, ts.hasParticipant("root"))
	assert.True(t, ts.hasParticipant("coder"))
	assert.False(t, ts.hasParticipant("reviewer"))
	assert.True(t, ts.anim.IsActive())

	hopGen := ts.transfers[0].gen

	// Activity before min window does not hide the box yet.
	_, dirty = ts.setActivity("coder")
	assert.False(t, dirty)
	assert.True(t, ts.transfers[0].activity)
	assert.False(t, ts.transfers[0].acked)

	// Min timer fires after activity: box hides, logical hop remains.
	_, dirty = ts.handleTimer(transferTimerMsg{gen: hopGen, kind: transferTimerMin})
	assert.True(t, dirty)
	assert.True(t, ts.transfers[0].acked)
	assert.True(t, ts.inFlight())
	_, ok = ts.visible()
	assert.False(t, ok)
	assert.False(t, ts.anim.IsActive())

	// Stale named stop is ignored.
	res, dirty = ts.setSwitching(false, "other", "root")
	assert.False(t, dirty)
	assert.False(t, res.Accepted)
	require.Len(t, ts.transfers, 1)

	// Valid inverse stop closes hop and shows Return.
	res, dirty = ts.setSwitching(false, "coder", "root")
	require.True(t, dirty)
	require.True(t, res.Accepted)
	assert.Empty(t, ts.transfers)
	require.NotNil(t, ts.ret)
	assert.True(t, ts.anim.IsActive())
	pres, ok := ts.visible()
	require.True(t, ok)
	assert.Equal(t, transferReturnBoxTitle, pres.title)
	assert.Equal(t, "coder", pres.from)
	assert.Equal(t, "root", pres.to)

	// Stale return timer generation is ignored.
	_, dirty = ts.handleTimer(transferTimerMsg{gen: hopGen, kind: transferTimerReturn})
	assert.False(t, dirty)
	require.NotNil(t, ts.ret)

	// Matching return timer clears Return and stops animation.
	_, dirty = ts.handleTimer(transferTimerMsg{gen: ts.ret.gen, kind: transferTimerReturn})
	assert.True(t, dirty)
	assert.Nil(t, ts.ret)
	assert.False(t, ts.inFlight())
	assert.False(t, ts.anim.IsActive())
}

func TestTransferState_NestedOutOfOrderAndTick(t *testing.T) {
	t.Parallel()

	ar := animation.NewRuntimeWithScheduler(&immediateScheduler{now: time.Unix(1, 0)})
	ts := newTransferState(ar)
	t.Cleanup(ts.clear)

	_, _ = ts.setSwitching(true, "A", "B")
	_, _ = ts.setSwitching(true, "B", "C")
	require.Len(t, ts.transfers, 2)

	// Close outer hop A->B out of order (stop B->A).
	res, dirty := ts.setSwitching(false, "B", "A")
	require.True(t, dirty)
	require.True(t, res.Accepted)
	require.Len(t, ts.transfers, 1)
	assert.Equal(t, "B", ts.transfers[0].from)
	assert.Equal(t, "C", ts.transfers[0].to)

	// Advance runtime ticks across a phase boundary and verify updateTick fires.
	advanced := false
	for range 4 {
		cmd := ar.EnsureRunning()
		require.NotNil(t, cmd)
		tick, ok := ar.Accept(cmd().(animation.TickMsg))
		require.True(t, ok)
		if ts.updateTick(tick) {
			advanced = true
			break
		}
	}
	assert.True(t, advanced)

	// Nameless legacy stop pops innermost without presenting Return.
	ts.ret = nil
	res, dirty = ts.setSwitching(false, "", "")
	assert.True(t, dirty)
	assert.False(t, res.Accepted)
	assert.Empty(t, ts.transfers)
	assert.Nil(t, ts.ret)
}

func TestUsageTracker_RecordMergeAndHitTest(t *testing.T) {
	t.Parallel()

	u := newUsageTracker()

	// Invalid events are rejected.
	_, ok := u.record(nil)
	assert.False(t, ok)
	_, ok = u.record(&runtime.TokenUsageEvent{SessionID: "s1"})
	assert.False(t, ok)

	// Live usage recorded.
	_, ok = u.record(&runtime.TokenUsageEvent{
		SessionID: "s1",
		AgentName: "root",
		Usage: &runtime.Usage{
			InputTokens:   1000,
			OutputTokens:  500,
			ContextLength: 1500,
			ContextLimit:  10000,
			Cost:          0.05,
			Unpriced:      true,
		},
	})
	require.True(t, ok)

	// Accounting-only update preserves context reading and prior Unpriced flag.
	merged, ok := u.record(&runtime.TokenUsageEvent{
		SessionID: "s1",
		AgentName: "root",
		Usage: &runtime.Usage{
			InputTokens:  1200,
			OutputTokens: 600,
			Cost:         0.08,
		},
	})
	require.True(t, ok)
	assert.Equal(t, int64(1500), merged.ContextLength)
	assert.Equal(t, int64(10000), merged.ContextLimit)
	assert.True(t, merged.Unpriced)

	used, limit, known := u.activeContextUsage("s1")
	assert.True(t, known)
	assert.Equal(t, int64(1500), used)
	assert.Equal(t, int64(10000), limit)
	assert.Equal(t, "15%", u.contextPercent("s1"))

	// Sole-session fallback when activeID is empty.
	tokens, found := u.activeTokens("")
	assert.True(t, found)
	assert.Equal(t, int64(1800), tokens)

	// Compaction ignores events for a different session.
	assert.False(t, u.setCompacting("other", "s1", true))
	assert.False(t, u.compacting)
	assert.True(t, u.setCompacting("s1", "s1", true))
	assert.True(t, u.compacting)
	u.clearCompacting()
	assert.False(t, u.compacting)

	// Capped limit change detection.
	assert.False(t, u.matchesCappedLimit("small/model", 128000))
	u.setCappedLimit("small/model", 128000)
	assert.True(t, u.matchesCappedLimit("small/model", 128000))
	assert.False(t, u.matchesCappedLimit("", 0))
	u.setCappedLimit("", 0)
	assert.True(t, u.matchesCappedLimit("", 0))

	// Render line sets contextSegWidth; hitTest splits reading line and budget lines.
	_ = u.renderLine("s1")
	require.Positive(t, u.contextSegWidth)
	u.setClickZone(10, 12)

	res, hit := u.hitTest(10, u.contextSegWidth-1)
	assert.True(t, hit)
	assert.Equal(t, ClickUsageContext, res)

	res, hit = u.hitTest(10, u.contextSegWidth)
	assert.True(t, hit)
	assert.Equal(t, ClickUsage, res)

	res, hit = u.hitTest(11, 0)
	assert.True(t, hit)
	assert.Equal(t, ClickUsage, res)

	_, hit = u.hitTest(12, 0)
	assert.False(t, hit)
}

func TestUsageTracker_RestoredSessionContextLimit(t *testing.T) {
	t.Parallel()

	u := newUsageTracker()
	sess := &session.Session{
		ID:           "s-restored",
		InputTokens:  400,
		OutputTokens: 100,
	}
	u.loadFromSession(sess)

	// Restored totals alone are not a live context reading.
	_, _, known := u.activeContextUsage("s-restored")
	assert.False(t, known)

	// Updating context limit promotes the restored reading to live.
	assert.True(t, u.updateContextLimit("s-restored", 2000))
	used, limit, known := u.activeContextUsage("s-restored")
	assert.True(t, known)
	assert.Equal(t, int64(500), used)
	assert.Equal(t, int64(2000), limit)
	assert.Equal(t, "25%", u.contextPercent("s-restored"))
}

func TestTitleEditor_EditCommitRollbackAndEvents(t *testing.T) {
	t.Parallel()

	te := newTitleEditor(nil)
	assert.Equal(t, "New session", te.title)
	assert.False(t, te.canStartEdit())
	assert.Nil(t, te.cursorInput())

	// Double-click detection and triple-click reset.
	assert.False(t, te.handleClick())
	assert.True(t, te.handleClick())
	assert.False(t, te.handleClick())

	// Initial AI title event marks generated and stops regenerating spinner.
	te.regenerating = true
	changed, stopSpinner := te.handleTitleEvent(&runtime.SessionTitleEvent{
		Title:   "Auto Title",
		Version: 1,
		Source:  session.TitleSourceAuto,
	})
	assert.True(t, changed)
	assert.True(t, stopSpinner)
	assert.Equal(t, "Auto Title", te.title)
	assert.True(t, te.generated)
	assert.True(t, te.canStartEdit())

	// Inline edit, commit, and rollback.
	te.beginEdit(40, 2, false)
	assert.True(t, te.editing)
	assert.NotNil(t, te.cursorInput())
	te.input.SetValue("  Manual Title  ")
	committed := te.commitEdit()
	assert.Equal(t, "Manual Title", committed)
	assert.False(t, te.editing)
	editID := te.pendingEditID()
	require.NotZero(t, editID)

	// Stale/lower-precedence auto event while edit is pending advances rollback target.
	te.regenerating = true
	changed, stopSpinner = te.handleTitleEvent(&runtime.SessionTitleEvent{
		Title:   "Newer Auto",
		Version: 2,
		Source:  session.TitleSourceAuto,
	})
	assert.True(t, changed)
	assert.True(t, stopSpinner)
	assert.Equal(t, "Manual Title", te.title, "display stays pinned to optimistic edit")

	// Wrong editID does not roll back.
	assert.False(t, te.rollbackEdit(editID+1))
	assert.Equal(t, "Manual Title", te.title)

	// Matching editID restores the advanced confirmed title.
	assert.True(t, te.rollbackEdit(editID))
	assert.Equal(t, "Newer Auto", te.title)
	assert.Zero(t, te.pendingEditID())

	// Render line covers idle, regenerating, and editing states.
	assert.Contains(t, ansi.Strip(te.renderLine("★ ", "⠋")), "Newer Auto")
	te.regenerating = true
	assert.Contains(t, ansi.Strip(te.renderLine("★ ", "⠋")), "Generating title")
	te.regenerating = false
	te.beginEdit(40, 2, false)
	assert.Contains(t, ansi.Strip(te.renderLine("★ ", "⠋")), "Newer Auto")
	te.cancelEdit()
	assert.False(t, te.editing)
}

func TestAgentRoster_InfoFilteringAndClickZones(t *testing.T) {
	t.Parallel()

	ss := &service.SessionState{}
	ss.SetCurrentAgentName("root")
	ar := newAgentRoster(ss)
	ar.setTeamInfo([]runtime.AgentDetails{
		{Name: "root", Provider: "openai", Model: "gpt-4o"},
		{Name: "coder", Provider: "anthropic", Model: "claude"},
		{Name: "reviewer", Provider: "google", Model: "gemini"},
	})

	// applyAgentInfo parses provider/model with embedded slashes and matchesInfo reflects stored values.
	assert.False(t, ar.matchesInfo("root", "dmr/ai/llama3.2", "desc"))
	ar.applyAgentInfo("root", "dmr/ai/llama3.2", "desc")
	assert.Equal(t, "dmr", ar.available[0].Provider)
	assert.Equal(t, "ai/llama3.2", ar.available[0].Model)
	assert.True(t, ar.matchesInfo("root", "dmr/ai/llama3.2", "desc"))

	// No-slash modelID updates Model only.
	ar.applyAgentInfo("root", "local-model", "desc")
	assert.Equal(t, "dmr", ar.available[0].Provider)
	assert.Equal(t, "local-model", ar.available[0].Model)

	// Active-only filter includes current, working, background, and transfer participants.
	assert.True(t, ar.setActiveOnly(true))
	assert.False(t, ar.setActiveOnly(true))

	roster := ar.roster("", nil)
	require.Len(t, roster, 1)
	assert.Equal(t, "root", roster[0].agent.Name)

	assert.True(t, ar.setBackgroundStatus("bg-1", "reviewer", true))
	roster = ar.roster("coder", nil)
	require.Len(t, roster, 3)
	assert.Equal(t, 2, roster[2].index, "original team index preserved under filter")

	ar.clearBackground()
	roster = ar.roster("", nil)
	require.Len(t, roster, 1)

	// Click zones map owned lines and skip blank separators.
	ar.lineOwners = []string{"root", "root", "", "coder"}
	ar.buildClickZones(10)
	name, ok := ar.hitTest(12)
	assert.True(t, ok)
	assert.Equal(t, "root", name)
	_, ok = ar.hitTest(14)
	assert.False(t, ok)
	name, ok = ar.hitTest(15)
	assert.True(t, ok)
	assert.Equal(t, "coder", name)
}

func TestStreamState_NestedStackTransitions(t *testing.T) {
	t.Parallel()

	var st streamState
	assert.Empty(t, st.activeSessionID())
	assert.Empty(t, st.activeAgent())

	assert.True(t, st.start("root-sess", "root"))
	assert.Equal(t, "root-sess", st.activeSessionID())
	assert.Equal(t, "root", st.activeAgent())

	assert.False(t, st.start("child-sess", "coder"))
	assert.Equal(t, "child-sess", st.activeSessionID())
	assert.Equal(t, "coder", st.activeAgent())

	assert.False(t, st.stop())
	assert.Equal(t, "root-sess", st.activeSessionID())
	assert.Equal(t, "root", st.activeAgent(), "falls back to top of stack when workingAgent cleared")

	assert.True(t, st.stop())
	assert.Equal(t, "root-sess", st.activeSessionID(), "idle falls back to rootSessionID")
	assert.Empty(t, st.activeAgent())

	st.cancel()
	assert.True(t, st.cancelled)
	assert.True(t, st.start("root-sess-2", "root"))
	assert.False(t, st.cancelled)

	st.recover()
	assert.Empty(t, st.stack)
	assert.Empty(t, st.workingAgent)

	st.loadFromSession("loaded-sess")
	assert.Equal(t, "loaded-sess", st.activeSessionID())
}

func TestRenderCache_InvalidationPaths(t *testing.T) {
	t.Parallel()

	c := newRenderCache()
	assert.False(t, c.isValid(40))
	assert.False(t, c.canReuseLayout(40))

	c.store([]string{"line1", "line2"}, 40, false)
	assert.True(t, c.isValid(40))
	assert.False(t, c.isValid(50))

	genBefore := c.generation
	c.invalidateAnimation()
	assert.Equal(t, genBefore+1, c.generation)
	assert.False(t, c.isValid(40))
	assert.True(t, c.canReuseLayout(40), "animation invalidation keeps layout clean")

	c.invalidate()
	assert.Equal(t, genBefore+2, c.generation)
	assert.False(t, c.canReuseLayout(40), "full invalidation marks layout dirty")

	c.bumpGeneration()
	assert.Equal(t, genBefore+3, c.generation)
}

func TestRAGTracker_GroupingProgressAndCleanup(t *testing.T) {
	t.Parallel()

	ar := animation.NewRuntime()
	sp := spinner.New(ar, spinner.ModeSpinnerOnly, styles.SpinnerDotsHighlightStyle)
	rt := newRAGTracker()
	t.Cleanup(rt.stopAll)

	_ = rt.start("docs_rag", "bm25", sp.Reset())
	_ = rt.start("code_rag", "semantic-v2", sp.Reset())
	_ = rt.start("code_rag", "ast-chunks", sp.Reset())

	assert.True(t, rt.progress("code_rag", "ast-chunks", 3, 10))
	assert.False(t, rt.progress("missing", "bm25", 1, 2))

	names, groups := rt.grouped()
	assert.Equal(t, []string{"code_rag", "docs_rag"}, names)
	require.Len(t, groups["code_rag"], 2)
	assert.Equal(t, "ast-chunks", groups["code_rag"][0].strategyName)
	assert.Equal(t, "semantic-v2", groups["code_rag"][1].strategyName)

	ind := ansi.Strip(rt.workingIndicator())
	assert.Contains(t, ind, "Indexing code rag")
	assert.Contains(t, ind, "ast chunks [3/10]")

	collapsed := ansi.Strip(rt.workingIndicatorCollapsed("⠋"))
	assert.Contains(t, collapsed, "Indexing code rag")
	assert.Contains(t, collapsed, "ast chunks [3/10]")

	assert.True(t, rt.complete("docs_rag", "bm25"))
	assert.False(t, rt.complete("docs_rag", "bm25"))

	rt.stopAll()
	assert.Empty(t, rt.workingIndicator())
	assert.Empty(t, rt.workingIndicatorCollapsed("⠋"))
}

func TestPlanState_SortingClickZonesAndSummary(t *testing.T) {
	t.Parallel()

	var ps planState
	assert.Empty(t, ps.summary(false))
	assert.Contains(t, ansi.Strip(ps.summary(true)), "Plans (0)")

	ps.setData(messages.PlanSidebarDataMsg{Loading: true})
	assert.Contains(t, ansi.Strip(ps.summary(true)), "Loading plans")

	ps.setData(messages.PlanSidebarDataMsg{Err: errors.New("boom")})
	assert.Contains(t, ansi.Strip(ps.summary(true)), "Plans unavailable")

	now := time.Now()
	ps.setData(messages.PlanSidebarDataMsg{
		Result: plans.ListResult{
			Plans: []plans.Plan{
				{Name: "older", UpdatedAt: now.Add(-time.Hour)},
				{Name: "newer", UpdatedAt: now},
			},
			Warnings: []string{"warn"},
		},
	})
	require.Len(t, ps.recent, 2)
	assert.Equal(t, "newer", ps.recent[0].Name)
	assert.Contains(t, ansi.Strip(ps.summary(true)), "(warnings)")

	_, zones := ps.renderSection(40)
	ps.setClickZones(5, zones)
	// Line 0 of the body is the warnings banner (non-clickable), so "newer" is at index 1.
	_, ok := ps.hitTest(7)
	assert.False(t, ok)
	zone, ok := ps.hitTest(8) // sectionStart(5) + tabHeaderLines(2) + 1
	assert.True(t, ok)
	assert.Equal(t, ClickPlan, zone.kind)
	assert.Equal(t, "newer", zone.name)

	ps.clearClickZones()
	_, ok = ps.hitTest(8)
	assert.False(t, ok)
}
