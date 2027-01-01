package workblock

import (
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/docker/docker-agent/pkg/tui/animation"
	"github.com/docker/docker-agent/pkg/tui/styles"
)

const foldPreviewLines = 3

// foldTransition owns the short-lived excerpt animation when a departing
// response folds into a collapsed Work block.
type foldTransition struct {
	motion animation.Transition
	lines  []string
	rows   int
	from   int
	source int
}

func newFoldTransition(ar *animation.Runtime) foldTransition {
	return foldTransition{motion: ar.Transition()}
}

func (f *foldTransition) Start(sourceIndex int, lines []string, width int) tea.Cmd {
	if len(lines) == 0 {
		return nil
	}
	f.source = sourceIndex
	f.lines = make([]string, len(lines))
	maxWidth := min(max(1, width-4), 120)
	for i, line := range lines {
		f.lines[i] = ansi.Truncate(ansi.Strip(line), maxWidth, "…")
	}
	f.from = len(f.lines)
	f.rows = f.from
	return f.motion.Start(animation.ShortDuration, animation.EaseOutCubic)
}

func (f *foldTransition) Stop() {
	f.motion.Cancel()
	f.lines = nil
	f.rows = 0
	f.from = 0
}

// Tick advances the fold motion and reports whether rendered output changed.
func (f *foldTransition) Tick(tick animation.TickMsg) bool {
	if !f.motion.Running() {
		return false
	}
	before := f.rows
	f.motion.Tick()
	f.rows = int(float64(f.from)*(1-f.motion.Value()) + 0.5)
	changed := f.rows != before
	if changed {
		tick.MarkDirty()
	}
	if !f.motion.Running() {
		f.rows = 0
		f.lines = nil
		return true
	}
	return changed
}

func (f *foldTransition) Running() bool           { return f.motion.Running() }
func (f *foldTransition) ActiveRows() int         { return f.rows }
func (f *foldTransition) Duration() time.Duration { return f.motion.Duration() }

func (f *foldTransition) Render() []string {
	if f.rows <= 0 || len(f.lines) == 0 {
		return nil
	}
	visible := f.lines[:min(f.rows, len(f.lines))]
	out := make([]string, len(visible))
	for i, line := range visible {
		out[i] = styles.MutedStyle.Render(line)
	}
	return out
}

func boundedExcerpt(excerpt string, width int) []string {
	// Cap before stripping/truncating so one huge streamed line stays cheap to summarize.
	const maxExcerptBytes = 4096
	if len(excerpt) > maxExcerptBytes {
		excerpt = excerpt[:maxExcerptBytes]
		excerpt = strings.ToValidUTF8(excerpt, "�")
	}
	lines := strings.SplitN(strings.TrimSpace(excerpt), "\n", foldPreviewLines+1)
	if len(lines) > foldPreviewLines {
		lines = lines[:foldPreviewLines]
	}
	for i, line := range lines {
		line = ansi.Strip(line)
		lines[i] = ansi.Truncate(line, min(width, 120), "…")
	}
	return lines
}
