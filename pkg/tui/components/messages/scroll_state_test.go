package messages

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/tui/animation"
)

func TestBottomSlackState(t *testing.T) {
	t.Parallel()

	sched := &slackScheduler{now: time.Unix(100, 0)}
	ar := animation.NewRuntimeWithScheduler(sched)
	s := newBottomSlackState(ar)

	// Shrinkage adds slack up to maxSlack; growth absorbs it.
	s.applyHeightDelta(-10, 4)
	assert.Equal(t, 4, s.lines)

	s.applyHeightDelta(2, 4)
	assert.Equal(t, 2, s.lines)

	s.applyHeightDelta(5, 4)
	assert.Equal(t, 0, s.lines)

	// Adjust clamps to [0, maxSlack].
	s.adjust(10, 3)
	assert.Equal(t, 3, s.lines)
	s.adjust(-5, 3)
	assert.Equal(t, 0, s.lines)

	// Decay reduces slack on an elapsed tick and marks the tick dirty.
	s.adjust(3, 5)
	cmd := s.syncAnimation()
	require.NotNil(t, cmd)
	assert.True(t, ar.HasActive())

	sched.extra = animation.TranscriptSlackRowDuration
	tick, ok := ar.Accept(cmd().(animation.TickMsg))
	require.True(t, ok)
	assert.True(t, s.decay(tick))
	assert.True(t, tick.Dirty())
	assert.Less(t, s.lines, 3)

	s.clear()
	assert.Nil(t, s.syncAnimation())
	assert.False(t, ar.HasActive())
}

func TestViewportAndFocusState(t *testing.T) {
	t.Parallel()

	ar := animation.NewRuntime()
	v := newViewportState(ar, 80, 10)

	// Follow-tail auto-scrolls when content grows.
	v.followOrClamp(10, 25, 10, false)
	assert.Equal(t, 15, v.scrollOffset)
	assert.True(t, v.isAtBottom(25, 10, false))

	// User scroll disables slack accumulation and prevents auto-follow.
	v.userHasScrolled = true
	v.slack.lines = 3
	v.applyContentHeightDelta(-2, 10)
	assert.Equal(t, 0, v.slack.lines)

	assert.True(t, v.setOffset(5, 15))
	assert.False(t, v.setOffset(5, 15))
	v.followOrClamp(25, 40, 10, true)
	assert.Equal(t, 5, v.scrollOffset)

	f := newFocusState()
	assert.False(t, f.isSelected(0))
	assert.False(t, f.isHovered(0))
	assert.False(t, f.isActionRowVisible(0))

	f.focused = true
	f.selectedIndex = 2
	assert.True(t, f.isSelected(2))
	assert.True(t, f.isActionRowVisible(2))

	old, changed := f.setHovered(3)
	assert.True(t, changed)
	assert.Equal(t, -1, old)
	assert.True(t, f.isHovered(3))
	assert.True(t, f.isActionRowVisible(3))

	_, changed = f.setHovered(3)
	assert.False(t, changed)

	assert.Equal(t, 2, f.blur())
	assert.False(t, f.focused)
	assert.Equal(t, -1, f.selectedIndex)
}

func TestCopyFeedbackAndURLHoverState(t *testing.T) {
	t.Parallel()

	var cf copyFeedbackState
	assert.False(t, cf.active())
	_ = cf.trigger(1, 0, false)
	firstSeq := cf.seq
	assert.True(t, cf.active())

	// Newer trigger supersedes older expiry sequence.
	_ = cf.trigger(2, 1, true)
	cf.expire(firstSeq)
	assert.True(t, cf.active())
	cf.expire(cf.seq)
	assert.False(t, cf.active())

	u := newURLHoverState()
	line := "visit https://example.com now"
	assert.Equal(t, "https://example.com", u.urlAt(4, line, 10))
	assert.Empty(t, u.urlAt(4, line, 0))

	assert.True(t, u.updateHover(4, line, 10))
	assert.True(t, u.active())
	assert.False(t, u.updateHover(4, line, 12))

	assert.True(t, u.updateHover(4, line, 0))
	assert.False(t, u.active())
}
