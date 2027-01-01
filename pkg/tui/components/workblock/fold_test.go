package workblock

import (
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/tui/animation"
)

func advanceFold(t *testing.T, ar *animation.Runtime, f *foldTransition, pending tea.Cmd, d time.Duration) {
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
		f.Tick(tick)
	}
}

func TestBoundedExcerpt(t *testing.T) {
	t.Run("caps lines trims whitespace strips ANSI and truncates", func(t *testing.T) {
		excerpt := "\n  \x1b[31mfirst line with extra text\x1b[0m\nsecond line\nthird line\nfourth line\n"
		lines := boundedExcerpt(excerpt, 12)
		require.Len(t, lines, foldPreviewLines)
		require.Equal(t, "first line …", lines[0])
		require.Equal(t, "second line", lines[1])
		require.Equal(t, "third line", lines[2])
	})

	t.Run("caps width at 120 columns", func(t *testing.T) {
		lines := boundedExcerpt(strings.Repeat("x", 200), 300)
		require.Len(t, lines, 1)
		require.Equal(t, 120, ansi.StringWidth(lines[0]))
		require.True(t, strings.HasSuffix(lines[0], "…"))
	})

	t.Run("caps raw bytes at 4096 with valid UTF-8", func(t *testing.T) {
		// 3-byte rune repeated crosses the 4096-byte boundary mid-rune.
		excerpt := strings.Repeat("€", 2000)
		lines := boundedExcerpt(excerpt, 120)
		require.Len(t, lines, 1)
		require.True(t, utf8.ValidString(lines[0]))
	})
}

func TestFoldTransitionStartTickAndComplete(t *testing.T) {
	clock := &fakeClock{now: time.Unix(1, 0)}
	ar := animation.NewRuntimeWithScheduler(clock)
	t.Cleanup(ar.Stop)
	f := newFoldTransition(ar)

	require.Nil(t, f.Start(1, nil, 40))
	require.False(t, f.Running())
	require.Zero(t, f.ActiveRows())
	require.Nil(t, f.Render())

	cmd := f.Start(7, []string{"\x1b[32mone\x1b[0m", "two", "three"}, 40)
	require.NotNil(t, cmd)
	require.True(t, f.Running())
	require.Equal(t, 3, f.ActiveRows())
	require.Equal(t, animation.ShortDuration, f.Duration())

	rendered := f.Render()
	require.Len(t, rendered, 3)
	require.Equal(t, "one", ansi.Strip(rendered[0]))

	// Advance partway: rows shrink, rendered slice matches ActiveRows.
	advanceFold(t, ar, &f, cmd, animation.ShortDuration/2)
	require.Less(t, f.ActiveRows(), 3)
	if f.ActiveRows() > 0 {
		require.Len(t, f.Render(), f.ActiveRows())
	}

	// Complete the transition.
	advanceFold(t, ar, &f, nil, animation.ShortDuration)
	require.False(t, f.Running())
	require.Zero(t, f.ActiveRows())
	require.Nil(t, f.Render())
	require.Zero(t, ar.ActiveCount())
}

func TestFoldTransitionStopMidFlight(t *testing.T) {
	clock := &fakeClock{now: time.Unix(1, 0)}
	ar := animation.NewRuntimeWithScheduler(clock)
	t.Cleanup(ar.Stop)
	f := newFoldTransition(ar)

	cmd := f.Start(3, []string{"alpha", "beta"}, 40)
	require.NotNil(t, cmd)
	require.True(t, f.Running())
	require.Equal(t, 2, f.ActiveRows())

	f.Stop()
	require.False(t, f.Running())
	require.Zero(t, f.ActiveRows())
	require.Nil(t, f.Render())
	require.Zero(t, ar.ActiveCount())
}
