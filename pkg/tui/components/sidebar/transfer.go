package sidebar

import (
	"slices"
	"strings"
	"sync/atomic"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/docker/docker-agent/pkg/tui/animation"
	"github.com/docker/docker-agent/pkg/tui/components/toolcommon"
	"github.com/docker/docker-agent/pkg/tui/styles"
)

// Transfer-box vocabulary: the arrow head matches the handoff tool's
// "Sender ─► Agent" glyph so the roster and the transcript share one visual
// language. The rail is the fixed three-cell track the bright dot travels
// before the arrow head (●──►, ─●─►, ──●►).
const (
	transferBoxTitle       = "Transfer"
	transferReturnBoxTitle = "Return"
	transferTrack          = "─"
	transferDot            = "●"
	transferArrowHead      = "►"
	transferRailCells      = 3
)

// Transfer presentation windows.
const (
	// transferMinVisible is the floor under the outbound box: even when the
	// destination agent acts immediately, the box stays perceptible this long.
	transferMinVisible = 1500 * time.Millisecond
	// transferMaxVisible is the cutoff for silent or slow destinations: the
	// box clears at this point even without any child activity.
	transferMaxVisible = 3 * time.Second
	// transferReturnVisible is how long the child→parent Return box shows.
	transferReturnVisible = 1500 * time.Millisecond
)

// agentTransfer is one logical transfer_task hop. The sidebar keeps a stack
// of them for the lifetime of the delegations (so nested starts/stops and the
// return transition stay correct), while the compact box below the agent
// roster (see renderPanel) is only presented for a bounded window: at least
// transferMinVisible, until the destination agent shows its first useful
// activity, and never past the transferMaxVisible cutoff.
type agentTransfer struct {
	from, to string
	// gen tokens this hop's presentation timers: a timer message carrying a
	// generation that no longer matches any live hop is stale and ignored.
	gen int64
	// minElapsed is set when the minimum-visibility window has passed.
	minElapsed bool
	// activity is set on the destination agent's first useful event
	// (reasoning, content, or a tool call).
	activity bool
	// acked hides the hop's box: the child proved it took over (activity
	// after the minimum window) or the maximum window elapsed.
	acked bool
}

// agentReturnState is the transient child→parent "Return" presentation shown
// briefly (transferReturnVisible) when a transfer_task hop completes.
type agentReturnState struct {
	from, to string
	gen      int64
}

// transferPresentation is what the transfer panel currently displays: a
// from→to relation and the box title distinguishing an outbound Transfer
// from a Return. gen makes distinct presentations of the same relation
// comparable, so a phase reset can be detected reliably.
type transferPresentation struct {
	from, to string
	title    string
	gen      int64
}

// transferTimerKind selects which presentation window elapsed.
type transferTimerKind int

const (
	transferTimerMin transferTimerKind = iota
	transferTimerMax
	transferTimerReturn
)

// transferTimerMsg is the tokenized tea.Tick payload driving the transfer
// presentation windows. gen identifies the hop (or Return) the timer was
// armed for, so timers of dismissed or replaced presentations are ignored.
type transferTimerMsg struct {
	gen  int64
	kind transferTimerKind
}

// transferGenCounter issues process-unique generations for the presentation
// timers. Uniqueness across sidebar instances matters: a misrouted timer
// message must never accidentally identify another sidebar's hop.
var transferGenCounter atomic.Int64

// TransferTimer is a one-shot presentation-window timer the sidebar asks its
// owner to schedule: after Duration, Msg must be delivered back to this
// sidebar's Update. Descriptors are returned instead of pre-built tick
// commands so the owning page can address the expiry to itself (wrapping Msg
// in a routed envelope); a deadline armed on one tab is then neither lost
// nor applied to whichever tab happens to be active when it fires.
type TransferTimer struct {
	Duration time.Duration
	Msg      tea.Msg
}

// Cmd schedules the timer as a plain tick delivered to the active page —
// sufficient for single-page setups; multi-tab owners wrap Msg in their own
// routed envelope instead.
func (t TransferTimer) Cmd() tea.Cmd {
	return tea.Tick(t.Duration, func(time.Time) tea.Msg { return t.Msg })
}

// AgentSwitchResult is the outcome of SetAgentSwitching. Cmd carries the
// animation-subscription command and must be dispatched; Timers are the
// presentation-window timers armed by the boundary and must be scheduled by
// the owner (see TransferTimer). Accepted reports whether the boundary
// matched the sidebar's delegation state — a recorded start, or a stop that
// closed its exact inverse hop; only an accepted stop presents a Return, so
// callers gate their own return feedback on it.
type AgentSwitchResult struct {
	Cmd      tea.Cmd
	Timers   []TransferTimer
	Accepted bool
}

// transferTimer builds the tokenized descriptor of one presentation-window
// timer.
func transferTimer(d time.Duration, gen int64, kind transferTimerKind) TransferTimer {
	return TransferTimer{Duration: d, Msg: transferTimerMsg{gen: gen, kind: kind}}
}

// transferState owns the transfer_task hop stack, transient Return state,
// presentation-window timers, and rail animation subscription.
type transferState struct {
	ar        *animation.Runtime
	transfers []agentTransfer   // logical transfer_task hops (stack; top = innermost)
	ret       *agentReturnState // transient child→parent Return presentation, nil when none
	anim      animation.Subscription
	startedAt time.Duration
}

func newTransferState(ar *animation.Runtime) transferState {
	return transferState{
		ar:   ar,
		anim: ar.Subscribe(),
	}
}

// setSwitching tracks transfer_task hops. A start (switching=true) pushes the
// fromAgent→toAgent hop and presents its box. A stop is matched strictly:
// stops carry the inverse pair of their start (start A→B is closed by stop
// B→A), so only the exact inverse hop is removed — and a transient
// child→parent Return box presented — even when nested stops arrive out of
// order. A named stop matching no live hop is stale and is a complete no-op.
// A legacy nameless stop pops the innermost hop without presenting a Return.
func (s *transferState) setSwitching(switching bool, fromAgent, toAgent string) (AgentSwitchResult, bool) {
	prev, prevOK := s.visible()
	if switching {
		gen := transferGenCounter.Add(1)
		s.transfers = append(s.transfers, agentTransfer{from: fromAgent, to: toAgent, gen: gen})
		// A new outbound hop supersedes any transient Return.
		s.ret = nil
		return AgentSwitchResult{
			Cmd: s.resync(prev, prevOK),
			Timers: []TransferTimer{
				transferTimer(transferMinVisible, gen, transferTimerMin),
				transferTimer(transferMaxVisible, gen, transferTimerMax),
			},
			Accepted: true,
		}, true
	}
	n := len(s.transfers)
	if n == 0 {
		return AgentSwitchResult{}, false
	}
	if fromAgent == "" && toAgent == "" {
		// Legacy nameless stop: pop the innermost hop, present nothing.
		s.transfers = slices.Delete(s.transfers, n-1, n)
		return AgentSwitchResult{Cmd: s.resync(prev, prevOK)}, true
	}
	idx := -1
	for i := n - 1; i >= 0; i-- {
		if s.transfers[i].from == toAgent && s.transfers[i].to == fromAgent {
			idx = i
			break
		}
	}
	if idx < 0 {
		return AgentSwitchResult{}, false
	}
	s.transfers = slices.Delete(s.transfers, idx, idx+1)
	gen := transferGenCounter.Add(1)
	s.ret = &agentReturnState{from: fromAgent, to: toAgent, gen: gen}
	return AgentSwitchResult{
		Cmd:      s.resync(prev, prevOK),
		Timers:   []TransferTimer{transferTimer(transferReturnVisible, gen, transferTimerReturn)},
		Accepted: true,
	}, true
}

// setActivity records the first useful activity attributed to agentName and
// acknowledges the innermost hop targeting that agent once its minimum window
// has elapsed.
func (s *transferState) setActivity(agentName string) (tea.Cmd, bool) {
	if agentName == "" {
		return nil, false
	}
	for i := range slices.Backward(s.transfers) {
		hop := &s.transfers[i]
		if hop.to != agentName || hop.acked {
			continue
		}
		hop.activity = true
		if !hop.minElapsed {
			return nil, false
		}
		prev, prevOK := s.visible()
		hop.acked = true
		return s.resync(prev, prevOK), true
	}
	return nil, false
}

// handleTimer applies an elapsed presentation window. Messages whose
// generation matches no live hop or Return are stale and dropped.
func (s *transferState) handleTimer(msg transferTimerMsg) (tea.Cmd, bool) {
	if msg.kind == transferTimerReturn {
		if s.ret == nil || s.ret.gen != msg.gen {
			return nil, false
		}
		prev, prevOK := s.visible()
		s.ret = nil
		return s.resync(prev, prevOK), true
	}
	for i := range s.transfers {
		hop := &s.transfers[i]
		if hop.gen != msg.gen {
			continue
		}
		if msg.kind == transferTimerMin {
			hop.minElapsed = true
			if !hop.activity {
				return nil, false
			}
		}
		if hop.acked {
			return nil, false
		}
		prev, prevOK := s.visible()
		hop.acked = true
		return s.resync(prev, prevOK), true
	}
	return nil, false
}

// visible returns the relation the transfer panel should currently present:
// the transient Return takes precedence, then the innermost not-yet-acked hop.
func (s *transferState) visible() (transferPresentation, bool) {
	if r := s.ret; r != nil {
		return transferPresentation{from: r.from, to: r.to, title: transferReturnBoxTitle, gen: r.gen}, true
	}
	for _, hop := range slices.Backward(s.transfers) {
		if !hop.acked {
			return transferPresentation{from: hop.from, to: hop.to, title: transferBoxTitle, gen: hop.gen}, true
		}
	}
	return transferPresentation{}, false
}

// resync reconciles the rail phase and animation subscription after a
// transfer-state mutation.
func (s *transferState) resync(prev transferPresentation, prevOK bool) tea.Cmd {
	cur, ok := s.visible()
	if !ok {
		s.startedAt = 0
		s.anim.Stop()
		return nil
	}
	if !prevOK || cur != prev {
		s.startedAt = s.ar.Now()
	}
	return s.anim.Start()
}

// inFlight reports whether any transfer_task hop is still running or a Return
// is being presented; it drives the Agents header's ↔ marker.
func (s *transferState) inFlight() bool {
	return len(s.transfers) > 0 || s.ret != nil
}

// hasParticipant reports whether name is part of any live hop or Return.
func (s *transferState) hasParticipant(name string) bool {
	for _, hop := range s.transfers {
		if hop.from == name || hop.to == name {
			return true
		}
	}
	return s.ret != nil && (s.ret.from == name || s.ret.to == name)
}

// clear drops all transfer state and stops the animation subscription.
func (s *transferState) clear() {
	s.transfers = nil
	s.ret = nil
	s.anim.Stop()
	s.startedAt = 0
}

// updateTick advances the rail animation on a coordinator tick, returning true
// when the rendered phase changed.
func (s *transferState) updateTick(tick animation.TickMsg) bool {
	if !s.anim.IsActive() {
		return false
	}
	before, after := tick.ElapsedBounds()
	if s.phaseAt(before) != s.phaseAt(after) {
		tick.MarkDirty()
		return true
	}
	return false
}

// phase returns the rail cell currently occupied by the dot.
func (s *transferState) phase() int {
	if !s.anim.IsActive() {
		return 0
	}
	return s.phaseAt(s.ar.Now())
}

func (s *transferState) phaseAt(elapsed time.Duration) int {
	return animation.TimedStep(elapsed-s.startedAt, animation.TransferRailStepDuration) % transferRailCells
}

// railView renders the animated rail: three track cells with the bright dot at
// the current phase, then the arrow head. Constant width across frames so ticks
// can take the animation-only render path.
func (s *transferState) railView() string {
	phase := s.phase()
	var rail strings.Builder
	for i := range transferRailCells {
		if i == phase {
			rail.WriteString(styles.SpinnerDotsHighlightStyle.Render(transferDot))
		} else {
			rail.WriteString(styles.MutedStyle.Render(transferTrack))
		}
	}
	rail.WriteString(transferArrowHead)
	return rail.String()
}

// renderRelation renders the box's content ("Scout ─●─► Coder") padded to
// exactly width cells.
func (s *transferState) renderRelation(t transferPresentation, width int) string {
	return padRight(s.relationLine(t, width), width)
}

// relationLine renders the relation fitted to at most width cells, without
// trailing padding.
func (s *transferState) relationLine(t transferPresentation, width int) string {
	const railWidth = transferRailCells + 1 // track cells + arrow head
	if width < railWidth {
		return styles.MutedStyle.Render(strings.Repeat(transferTrack, max(0, width)))
	}

	nameAvail := width - railWidth - 2 // one space on each side of the rail
	if nameAvail < 2 {
		return s.railView()
	}

	fromWidth, toWidth := lipgloss.Width(t.from), lipgloss.Width(t.to)
	fromBudget, toBudget := fromWidth, toWidth
	if fromWidth+toWidth > nameAvail {
		half := nameAvail / 2
		switch {
		case fromWidth <= half:
			toBudget = nameAvail - fromWidth
		case toWidth <= nameAvail-half:
			fromBudget = nameAvail - toWidth
		default:
			fromBudget, toBudget = half, nameAvail-half
		}
	}

	return styles.AgentAccentStyleFor(t.from).Render(truncateAgentName(t.from, fromBudget)) +
		" " + s.railView() + " " +
		styles.AgentAccentStyleFor(t.to).Render(truncateAgentName(t.to, toBudget))
}

// renderPanel renders the visible transfer presentation as a compact
// three-line box spanning the full content width.
func (s *transferState) renderPanel(t transferPresentation, contentWidth int) []string {
	border := lipgloss.RoundedBorder()
	inner := contentWidth - 2 // room between the border columns
	if inner < transferRailCells+1 {
		return []string{s.renderRelation(t, contentWidth)}
	}

	top := border.TopLeft + strings.Repeat(border.Top, inner) + border.TopRight
	head := border.TopLeft + border.Top + " " + t.title + " "
	if headWidth := lipgloss.Width(head); headWidth+1 <= contentWidth {
		top = head + strings.Repeat(border.Top, contentWidth-headWidth-1) + border.TopRight
	}

	relWidth, margin := inner, ""
	if inner >= transferRailCells+1+2 {
		relWidth, margin = inner-2, " "
	}
	middle := styles.MutedStyle.Render(border.Left) + margin +
		s.renderRelation(t, relWidth) + margin +
		styles.MutedStyle.Render(border.Right)

	bottom := border.BottomLeft + strings.Repeat(border.Bottom, inner) + border.BottomRight

	return []string{
		styles.MutedStyle.Render(top),
		middle,
		styles.MutedStyle.Render(bottom),
	}
}

// summaryCollapsed renders the visible transfer presentation for the collapsed
// band, budgeted to contentWidth.
func (s *transferState) summaryCollapsed(contentWidth int) string {
	pres, ok := s.visible()
	if !ok {
		return ""
	}
	title := pres.title + " "
	avail := contentWidth - lipgloss.Width(title)
	if avail < transferRailCells+1 {
		return s.relationLine(pres, max(0, contentWidth))
	}
	return styles.MutedStyle.Render(title) + s.relationLine(pres, avail)
}

// truncateAgentName truncates an agent name to budget cells for the transfer
// relation. TruncateText can overflow the budget by one cell when it
// force-takes a wide (CJK) rune at tiny budgets; degrade to a bare ellipsis
// in that case so the relation never exceeds its width.
func truncateAgentName(name string, budget int) string {
	s := toolcommon.TruncateText(name, budget)
	if lipgloss.Width(s) > budget {
		return "…"
	}
	return s
}
