package workblock

import (
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/tui/animation"
	"github.com/docker/docker-agent/pkg/tui/styles"
)

func advancePreview(t *testing.T, ar *animation.Runtime, p *collapsedPreview, pending tea.Cmd, d time.Duration) {
	t.Helper()
	steps := int((d + animation.TickRate - 1) / animation.TickRate)
	for range steps {
		if ar.ActiveCount() == 0 {
			return
		}
		cmd := pending
		pending = nil
		if cmd == nil {
			cmd = ar.Continue()
		}
		require.NotNil(t, cmd)
		tick, ok := ar.Accept(cmd().(animation.TickMsg))
		require.True(t, ok)
		p.Tick(tick)
	}
}

func TestCollapsedPreviewInitialState(t *testing.T) {
	ar := animation.NewRuntimeWithScheduler(&fakeClock{now: time.Unix(1, 0)})
	t.Cleanup(ar.Stop)
	p := newCollapsedPreview(ar)

	require.Zero(t, p.LineCount())
	require.Nil(t, p.Render(40))
	require.False(t, p.NeedsTick())
	require.False(t, p.Suspended())
	require.Zero(t, ar.ActiveCount())
}

func TestCollapsedPreviewLiveArrivalTruncationAndClockPreservation(t *testing.T) {
	clock := &fakeClock{now: time.Unix(1, 0)}
	ar := animation.NewRuntimeWithScheduler(clock)
	t.Cleanup(ar.Stop)
	p := newCollapsedPreview(ar)

	src := []string{"first"}
	cmd := p.Refresh(src, false, true, true)
	src[0] = "mutated"

	require.True(t, p.NeedsTick())
	require.Equal(t, 1, p.LineCount())
	require.Equal(t, []string{"first"}, p.lines, "preview owns its copy of lines")
	firstAt := ar.Now()
	require.Equal(t, []time.Duration{firstAt}, p.revealAt)

	rendered := p.Render(40)
	require.Len(t, rendered, workPreviewLines, "live preview reserves the full row budget")
	require.Contains(t, ansi.Strip(rendered[0]), "first")
	require.Empty(t, rendered[1])
	require.Empty(t, rendered[2])

	advancePreview(t, ar, &p, cmd, 80*time.Millisecond)
	// Growing last line keeps its reveal clock; new lines get the current clock.
	cmd = p.Refresh([]string{"first grew", "second", "third", "fourth"}, false, true, true)
	require.True(t, p.truncated)
	require.Equal(t, []string{"second", "third", "fourth"}, p.lines)
	require.Equal(t, []time.Duration{ar.Now(), ar.Now(), ar.Now()}, p.revealAt)

	// Grow the last line and shift in one more line to verify shifted clock retention.
	secondAt := ar.Now()
	advancePreview(t, ar, &p, cmd, 80*time.Millisecond)
	cmd = p.Refresh([]string{"third", "fourth grew", "fifth"}, true, true, true)
	require.Equal(t, secondAt, p.revealAt[0], "shifted row retains its reveal clock")
	require.Equal(t, secondAt, p.revealAt[1], "growing row retains its reveal clock")
	require.Equal(t, ar.Now(), p.revealAt[2], "newly arrived row starts at current runtime clock")

	advancePreview(t, ar, &p, cmd, time.Second)
	require.False(t, p.NeedsTick())
	require.Zero(t, ar.ActiveCount())
}

func TestCollapsedPreviewRetirementLifecycle(t *testing.T) {
	t.Run("retires visible preview and clears on completion", func(t *testing.T) {
		clock := &fakeClock{now: time.Unix(1, 0)}
		ar := animation.NewRuntimeWithScheduler(clock)
		t.Cleanup(ar.Stop)
		p := newCollapsedPreview(ar)

		cmd := p.Refresh([]string{"one", "two"}, false, true, true)
		advancePreview(t, ar, &p, cmd, time.Second)
		require.False(t, p.NeedsTick())

		cmd = p.Refresh(nil, false, false, true)
		require.True(t, p.retire.Running())
		require.True(t, p.NeedsTick())
		require.Equal(t, 2, p.LineCount())
		require.Len(t, p.Render(40), workPreviewLines)

		deadline := ar.Now() + p.retire.Duration() - p.retire.Elapsed()
		advancePreview(t, ar, &p, cmd, 80*time.Millisecond)
		// Repeat empty refresh must not restart retirement.
		require.Nil(t, p.Refresh(nil, false, false, true))
		require.Equal(t, deadline, ar.Now()+p.retire.Duration()-p.retire.Elapsed())

		advancePreview(t, ar, &p, nil, time.Second)
		require.False(t, p.NeedsTick())
		require.Zero(t, p.LineCount())
		require.Nil(t, p.Render(40))
		require.Zero(t, ar.ActiveCount())
	})

	t.Run("new lines cancel retirement", func(t *testing.T) {
		clock := &fakeClock{now: time.Unix(1, 0)}
		ar := animation.NewRuntimeWithScheduler(clock)
		t.Cleanup(ar.Stop)
		p := newCollapsedPreview(ar)

		cmd := p.Refresh([]string{"one"}, false, true, true)
		advancePreview(t, ar, &p, cmd, time.Second)
		cmd = p.Refresh(nil, false, false, true)
		require.True(t, p.retire.Running())
		advancePreview(t, ar, &p, cmd, 80*time.Millisecond)

		cmd = p.Refresh([]string{"back"}, false, true, true)
		require.False(t, p.retire.Running())
		require.True(t, p.fade.Running())
		require.Equal(t, []string{"back"}, p.lines)
		advancePreview(t, ar, &p, cmd, time.Second)
		require.Zero(t, ar.ActiveCount())
	})

	t.Run("hidden empty refresh retires immediately", func(t *testing.T) {
		clock := &fakeClock{now: time.Unix(1, 0)}
		ar := animation.NewRuntimeWithScheduler(clock)
		t.Cleanup(ar.Stop)
		p := newCollapsedPreview(ar)

		p.Refresh([]string{"settled"}, false, false, false)
		require.Equal(t, 1, p.LineCount())
		require.Nil(t, p.Refresh(nil, false, false, false))
		require.False(t, p.retire.Running())
		require.Zero(t, p.LineCount())
		require.Nil(t, p.Render(40))
		require.Zero(t, ar.ActiveCount())
	})
}

func TestCollapsedPreviewSnapSuspendAndResume(t *testing.T) {
	clock := &fakeClock{now: time.Unix(1, 0)}
	ar := animation.NewRuntimeWithScheduler(clock)
	t.Cleanup(ar.Stop)
	p := newCollapsedPreview(ar)

	// Snap settles a running fade while keeping lines.
	p.Refresh([]string{"alpha"}, false, true, true)
	require.True(t, p.fade.Running())
	p.Snap()
	require.False(t, p.fade.Running())
	require.Equal(t, []time.Duration{previewSettled}, p.revealAt)
	require.Equal(t, 1, p.LineCount())

	// Suspend suppresses starting new transitions and snaps retirement.
	p.Refresh(nil, false, false, true)
	require.True(t, p.retire.Running())
	p.Suspend()
	require.True(t, p.Suspended())
	require.False(t, p.NeedsTick())
	require.Zero(t, p.LineCount())
	require.Nil(t, p.Render(40))

	require.Nil(t, p.Refresh([]string{"while hidden"}, false, true, true))
	require.False(t, p.NeedsTick())
	require.Zero(t, ar.ActiveCount())

	// Resume re-enables without starting stale animations.
	p.Resume()
	require.False(t, p.Suspended())
	require.False(t, p.NeedsTick())
	require.Zero(t, ar.ActiveCount())
	require.Equal(t, 1, p.LineCount())
}

func TestCollapsedPreviewRenderTruncationAndStyling(t *testing.T) {
	clock := &fakeClock{now: time.Unix(1, 0)}
	ar := animation.NewRuntimeWithScheduler(clock)
	t.Cleanup(ar.Stop)
	p := newCollapsedPreview(ar)

	p.Refresh([]string{strings.Repeat("a", 30), "second"}, true, false, true)
	lines := p.Render(10)
	require.Len(t, lines, 2)
	require.LessOrEqual(t, ansi.StringWidth(lines[0]), 10)

	styledPrefix := func(s lipgloss.Style) string {
		prefix, _, _ := strings.Cut(s.Render("X"), "X")
		return prefix
	}
	base := styles.MutedStyle.Italic(true)
	require.Contains(t, lines[0], styledPrefix(base.Faint(true)), "truncated first row uses faint style")
	require.NotContains(t, lines[1], styledPrefix(base.Faint(true)), "subsequent rows are not faint")
}
