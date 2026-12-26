package messages

import (
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/tui/animation"
	"github.com/docker/docker-agent/pkg/tui/core/layout"
	"github.com/docker/docker-agent/pkg/tui/service"
	"github.com/docker/docker-agent/pkg/tui/types"
)

type slackScheduler struct {
	now   time.Time
	extra time.Duration
}

func (s *slackScheduler) Now() time.Time { return s.now }
func (s *slackScheduler) Tick(d time.Duration, makeMsg func(time.Time) tea.Msg) tea.Cmd {
	return func() tea.Msg {
		s.now = s.now.Add(d + s.extra)
		return makeMsg(s.now)
	}
}

func tickSlack(t *testing.T, m *model) {
	t.Helper()
	sub := m.ar.Subscribe()
	defer sub.Stop()
	cmd := sub.Start()
	if cmd == nil {
		cmd = m.ar.Continue()
	}
	require.NotNil(t, cmd)
	tick, ok := m.ar.Accept(cmd().(animation.TickMsg))
	require.True(t, ok)
	_, _ = m.Update(tick)
}

// shrinkingView is a layout.Model whose rendered height can be changed
// between renders, simulating content shrinkage (e.g. tools fading out
// of a reasoning block).
type shrinkingView struct {
	height int
}

func (s *shrinkingView) Init() tea.Cmd                          { return nil }
func (s *shrinkingView) Update(tea.Msg) (layout.Model, tea.Cmd) { return s, nil }
func (s *shrinkingView) View() string {
	if s.height <= 0 {
		return ""
	}
	return strings.Repeat("x\n", s.height-1) + "x"
}
func (s *shrinkingView) SetSize(_, _ int) tea.Cmd { return nil }

// addShrinkingView adds a shrinkingView with a placeholder message. It is
// intentionally not cached (MessageTypeAssistantReasoningBlock is not cached)
// so that height changes propagate through ensureAllItemsRendered.
func addShrinkingView(m *model, height int) *shrinkingView {
	view := &shrinkingView{height: height}
	msg := &types.Message{Type: types.MessageTypeAssistantReasoningBlock, Sender: "root"}
	m.messages = append(m.messages, msg)
	m.views = append(m.views, view)
	m.render.dirty = true
	return view
}

func TestBottomSlackCappedOnLargeShrinkage(t *testing.T) {
	t.Parallel()

	sessionState := &service.SessionState{}
	m := NewScrollableView(animation.NewRuntime(), 80, 24, sessionState).(*model)
	m.SetSize(80, 24)

	view := addShrinkingView(m, 30)

	// Initial render: content fits the auto-scroll path; no slack.
	m.View()
	require.Equal(t, 30, m.render.totalHeight)
	require.Equal(t, 0, m.viewport.slack.lines)

	// Simulate a large shrinkage (e.g. multiple tools fading out at once)
	// and re-render. Without the cap, slack would absorb all 25 lines and
	// leave the viewport mostly empty.
	view.height = 5
	m.invalidateAllItems()
	m.View()

	require.Equal(t, 5, m.render.totalHeight)
	maxSlack := maxBottomSlack(m.height)
	assert.LessOrEqual(t, m.viewport.slack.lines, maxSlack,
		"slack must be capped to keep the viewport from being mostly empty")
}

func TestBottomSlackDecaysOnAnimationTick(t *testing.T) {
	t.Parallel()

	sessionState := &service.SessionState{}
	m := NewScrollableView(animation.NewRuntimeWithScheduler(&slackScheduler{now: time.Unix(1, 0)}), 80, 24, sessionState).(*model)
	m.SetSize(80, 24)

	addShrinkingView(m, 10)
	m.View()

	// Pretend a previous shrinkage left some slack behind.
	m.viewport.slack.lines = 3

	tickSlack(t, m)
	assert.Equal(t, 2, m.viewport.slack.lines, "tick should decay slack by one line")

	tickSlack(t, m)
	assert.Equal(t, 1, m.viewport.slack.lines)

	tickSlack(t, m)
	assert.Equal(t, 0, m.viewport.slack.lines, "slack should reach zero after enough ticks")

	// Further ticks must not produce negative slack.
	tickSlack(t, m)
	assert.Equal(t, 0, m.viewport.slack.lines)
}

func TestBottomSlackDecayUsesElapsedTime(t *testing.T) {
	t.Parallel()
	row := animation.TranscriptSlackRowDuration
	for _, gaps := range [][]time.Duration{{row / 2, row + row/2 + 1}, {2 * row}} {
		clock := &slackScheduler{now: time.Unix(1, 0)}
		m := NewScrollableView(animation.NewRuntimeWithScheduler(clock), 80, 24, &service.SessionState{}).(*model)
		addShrinkingView(m, 10)
		m.View()
		m.AdjustBottomSlack(4)
		for _, gap := range gaps {
			clock.extra = gap - animation.TickRate
			tickSlack(t, m)
		}
		assert.Equal(t, 2, m.viewport.slack.lines)
		clock.extra = time.Hour
		tickSlack(t, m)
		assert.Zero(t, m.viewport.slack.lines)
		assert.False(t, m.viewport.slack.sub.IsActive())
	}
}

func TestBottomSlackAnimationSubscribesWhileDecaying(t *testing.T) {
	t.Parallel()

	sessionState := &service.SessionState{}
	m := NewScrollableView(animation.NewRuntimeWithScheduler(&slackScheduler{now: time.Unix(1, 0)}), 80, 24, sessionState).(*model)
	m.SetSize(80, 24)

	addShrinkingView(m, 10)
	m.View()

	require.False(t, m.viewport.slack.sub.IsActive(),
		"no slack means no animation subscription")

	// Slack > 0: a tick should subscribe so further ticks keep firing
	// even after fade animations finish. We can only assert on the local
	// subscription state — the global tick command from Subscription.Start
	// is non-nil only for the first global subscriber, which is racy when
	// tests touching the animation coordinator run in parallel.
	m.viewport.slack.lines = 2
	tickSlack(t, m)
	assert.True(t, m.viewport.slack.sub.IsActive(),
		"subscription should be active while slack > 0")

	// Once slack hits zero, the subscription must release the global tick.
	tickSlack(t, m)
	tickSlack(t, m)
	assert.Equal(t, 0, m.viewport.slack.lines)
	assert.False(t, m.viewport.slack.sub.IsActive(),
		"subscription should be released once slack reaches zero")
}

func TestBottomSlackDoesNotLeaveEmptyViewportAfterShrinkage(t *testing.T) {
	t.Parallel()

	sessionState := &service.SessionState{}
	m := NewScrollableView(animation.NewRuntime(), 80, 10, sessionState).(*model)
	m.SetSize(80, 10)

	// Start with content that fills the viewport while auto-scrolled.
	view := addShrinkingView(m, 30)
	m.View()
	require.Equal(t, 30, m.render.totalHeight)

	// Shrink the content drastically (simulates several tools fading out
	// at the same time).
	view.height = 2
	m.invalidateAllItems()
	out := m.View()

	// The visible viewport must still contain real content; not be filled
	// with empty slack lines.
	contentLines := 0
	for line := range strings.SplitSeq(out, "\n") {
		if strings.TrimSpace(line) != "" {
			contentLines++
		}
	}
	assert.Positive(t, contentLines,
		"viewport should not be entirely empty after content shrinks")
}

func TestMaxBottomSlackScalesWithViewportHeight(t *testing.T) {
	t.Parallel()

	sessionState := &service.SessionState{}

	cases := []struct {
		height int
		want   int
	}{
		{height: 3, want: 1},   // tiny viewport → at least 1
		{height: 12, want: 4},  // height/3
		{height: 24, want: 5},  // capped at 5
		{height: 100, want: 5}, // still capped at 5
	}
	for _, c := range cases {
		m := NewScrollableView(animation.NewRuntime(), 80, c.height, sessionState).(*model)
		m.SetSize(80, c.height)
		assert.Equal(t, c.want, maxBottomSlack(m.height),
			"maxBottomSlack(height=%d)", c.height)
	}
}

func TestBottomSlackIsZeroWhenUserHasScrolledAway(t *testing.T) {
	t.Parallel()

	sessionState := &service.SessionState{}
	m := NewScrollableView(animation.NewRuntime(), 80, 24, sessionState).(*model)
	m.SetSize(80, 24)

	view := addShrinkingView(m, 30)
	m.View()

	// User scrolls away from the bottom, then content shrinks. We don't
	// want slack to be added in that case, since the user already chose
	// their scroll position.
	m.viewport.userHasScrolled = true
	view.height = 5
	m.invalidateAllItems()
	m.View()

	assert.Equal(t, 0, m.viewport.slack.lines,
		"slack must remain zero when the user scrolled away from the bottom")
}

func TestBottomSlackDecayPausesWhenUserScrollsAway(t *testing.T) {
	t.Parallel()

	sessionState := &service.SessionState{}
	m := NewScrollableView(animation.NewRuntimeWithScheduler(&slackScheduler{now: time.Unix(1, 0)}), 80, 24, sessionState).(*model)
	m.SetSize(80, 24)

	addShrinkingView(m, 10)
	m.View()

	// Pretend a previous shrinkage left some slack while auto-following.
	m.viewport.slack.lines = 3

	// First tick decays one line as expected.
	tickSlack(t, m)
	require.Equal(t, 2, m.viewport.slack.lines)

	// User scrolls away mid-decay. updateScrollState resets slack to zero
	// for the userHasScrolled path; the next tick should leave it there
	// and not produce a negative value.
	m.viewport.userHasScrolled = true
	tickSlack(t, m)
	assert.Equal(t, 0, m.viewport.slack.lines,
		"slack must drop to zero (not be decayed below it) once the user scrolls away")
}

func TestAdjustBottomSlackRespectsCapAndFloor(t *testing.T) {
	t.Parallel()

	sessionState := &service.SessionState{}
	m := NewScrollableView(animation.NewRuntime(), 80, 24, sessionState).(*model)
	m.SetSize(80, 24)

	maxSlack := maxBottomSlack(m.height)

	// Adding more than the cap must clamp to the cap.
	m.AdjustBottomSlack(100)
	assert.Equal(t, maxSlack, m.viewport.slack.lines,
		"AdjustBottomSlack must clamp positive deltas to maxBottomSlack")

	// Subtracting below zero must clamp to zero.
	m.AdjustBottomSlack(-100)
	assert.Equal(t, 0, m.viewport.slack.lines,
		"AdjustBottomSlack must clamp negative deltas at zero")

	// Zero delta is a no-op.
	m.viewport.slack.lines = 2
	m.AdjustBottomSlack(0)
	assert.Equal(t, 2, m.viewport.slack.lines,
		"AdjustBottomSlack(0) must leave slack unchanged")
}
