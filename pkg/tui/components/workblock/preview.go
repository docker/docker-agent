package workblock

import (
	"image/color"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/docker/docker-agent/pkg/tui/animation"
	"github.com/docker/docker-agent/pkg/tui/styles"
)

const (
	// workPreviewLines is how many of the most recent reasoning lines a collapsed
	// Work block shows, matching the compact thinking preview.
	workPreviewLines = 3
	// previewSettled marks a preview row that is fully shown.
	previewSettled time.Duration = -1
)

// collapsedPreview owns the collapsed reasoning preview state machine: bounded
// tail tracking, per-row reveal fading, retirement, suspension, and rendering.
type collapsedPreview struct {
	ar        *animation.Runtime
	fade      animation.Transition
	retire    animation.Transition
	active    bool
	retired   bool
	suspended bool
	lines     []string
	revealAt  []time.Duration // runtime time each row began revealing; previewSettled once shown
	truncated bool
	rows      int
}

func newCollapsedPreview(ar *animation.Runtime) collapsedPreview {
	return collapsedPreview{
		ar:      ar,
		fade:    ar.Transition(),
		retire:  ar.Transition(),
		retired: true,
	}
}

// Refresh updates the preview from authoritative source mutations, never on View
// or ticks. Running reveal/retirement transitions keep their deadlines across
// projection rebuilds. Displayable history keeps its compact tail; only live
// reasoning reserves the full preview row budget.
func (p *collapsedPreview) Refresh(lines []string, truncated, active, visible bool) tea.Cmd {
	if len(lines) > workPreviewLines {
		truncated = true
		lines = lines[len(lines)-workPreviewLines:]
	}
	if len(lines) > 0 {
		lines = slices.Clone(lines)
	} else {
		lines = nil
	}
	revealAt := make([]time.Duration, len(lines))
	for i := range revealAt {
		revealAt[i] = previewSettled
	}
	// Match the old tail against the new head. A growing last line is the
	// same row, not a fresh arrival; shifted rows retain their reveal clock.
	matched := 0
	for n := min(len(p.lines), len(lines)); n > 0; n-- {
		start := len(p.lines) - n
		ok := true
		for i := range n {
			old := p.lines[start+i]
			if lines[i] != old && (start+i != len(p.lines)-1 || !strings.HasPrefix(lines[i], old)) {
				ok = false
				break
			}
		}
		if ok {
			matched = n
			for i := range n {
				if p.fade.Running() {
					revealAt[i] = p.revealAt[start+i]
				}
			}
			break
		}
	}
	var cmd tea.Cmd
	wasActive := p.active
	p.active = active && len(lines) > 0
	if len(lines) > 0 {
		p.retire.Cancel()
		p.retired = false
		p.rows = len(lines)
		if p.active {
			p.rows = workPreviewLines
		}
	} else if (wasActive || len(p.lines) > 0) && !p.retired {
		p.fade.Cancel()
		if visible && !p.suspended && p.rows > 0 {
			if !p.retire.Running() {
				cmd = tea.Batch(cmd, p.retire.Start(animation.ShortDuration, animation.EaseOutCubic))
			}
		} else {
			p.retired = true
			p.rows = 0
		}
	}
	live := p.active && visible && !p.suspended
	if live && matched < len(lines) {
		// Each distinct arrival gets its own full reveal; rows already in flight
		// keep their start. The shared lease runs until the newest row's deadline.
		now := p.ar.Now()
		for i := matched; i < len(lines); i++ {
			revealAt[i] = now
		}
		cmd = tea.Batch(cmd, p.fade.Start(animation.ShortDuration, animation.EaseOutCubic))
	} else if !live || len(lines) == 0 {
		p.fade.Cancel()
	}
	// Source resets and removals must not replace retiring paint.
	// Keep only the bounded old tail through its existing retirement deadline.
	if !p.active && p.retire.Running() {
		return cmd
	}
	p.lines, p.revealAt, p.truncated = lines, revealAt, truncated
	return cmd
}

// Tick advances running fade/retirement transitions and reports whether any ticked.
func (p *collapsedPreview) Tick(tick animation.TickMsg) bool {
	changed := false
	if p.retire.Running() {
		p.retire.Tick()
		if !p.retire.Running() {
			p.retired = true
			p.rows = 0
			p.lines = nil
			p.revealAt = nil
		}
		tick.MarkDirty()
		changed = true
	}
	if p.fade.Running() {
		p.fade.Tick()
		tick.MarkDirty()
		changed = true
	}
	return changed
}

// Snap settles in-flight fade and retirement transitions without waiting for ticks.
func (p *collapsedPreview) Snap() {
	p.fade.Cancel()
	if p.retire.Running() {
		p.retire.Cancel()
		p.retired = true
		p.rows = 0
		p.lines = nil
		p.revealAt = nil
	}
	for i := range p.revealAt {
		p.revealAt[i] = previewSettled
	}
}

func (p *collapsedPreview) Suspend() {
	p.suspended = true
	p.Snap()
}

func (p *collapsedPreview) Resume() {
	p.suspended = false
	p.Snap()
}

func (p *collapsedPreview) Suspended() bool { return p.suspended }

func (p *collapsedPreview) NeedsTick() bool {
	return p.fade.Running() || p.retire.Running()
}

// LineCount counts visible preview content, not the blank rows reserved during streaming.
func (p *collapsedPreview) LineCount() int {
	if p.retired {
		return 0
	}
	return len(p.lines)
}

// Render returns the styled, truncated preview lines ready for body inset, or nil when empty.
func (p *collapsedPreview) Render(contentWidth int) []string {
	if p.retired || (len(p.lines) == 0 && p.rows == 0) {
		return nil
	}
	rows := len(p.lines)
	if p.active || p.retire.Running() {
		// Keep live geometry stable while chunks arrive or a preview retires.
		rows = max(rows, p.rows)
	}
	lines := make([]string, rows)
	for i, line := range p.lines {
		style := styles.MutedStyle.Italic(true)
		if i == 0 && p.truncated {
			style = style.Faint(true)
		}
		if p.retire.Running() {
			style = fadePreview(style, 1-p.retire.Value())
		} else if opacity := p.opacity(i); opacity < 1 {
			style = fadePreview(style, opacity)
		}
		lines[i] = style.Render(ansi.Truncate(line, contentWidth, ""))
	}
	return lines
}

// opacity is a row's eased reveal on the runtime clock, read like
// Transition.Value: it never mutates state.
func (p *collapsedPreview) opacity(i int) float64 {
	at := p.revealAt[i]
	if at == previewSettled || !p.fade.Running() {
		return 1
	}
	progress := float64(p.ar.Now()-at) / float64(animation.ShortDuration)
	return animation.EaseOutCubic(min(max(progress, 0), 1))
}

func fadePreview(style lipgloss.Style, opacity float64) lipgloss.Style {
	r, g, b, _ := style.GetForeground().RGBA()
	br, bg, bb, _ := styles.Background.RGBA()
	blend := func(from, to uint32) uint8 {
		return uint8((float64(from)*(1-opacity) + float64(to)*opacity) / 257)
	}
	return style.Foreground(color.RGBA{R: blend(br, r), G: blend(bg, g), B: blend(bb, b), A: 255})
}
