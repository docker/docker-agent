package sidebar

import (
	"fmt"
	"strings"
	"time"

	"charm.land/lipgloss/v2"

	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tui/components/tab"
	"github.com/docker/docker-agent/pkg/tui/components/toolcommon"
	"github.com/docker/docker-agent/pkg/tui/styles"
)

type sessionUsage struct {
	runtime.Usage

	restored bool
}

// usageStats holds aggregated usage statistics across all sessions, computed
// once so both vertical and collapsed renderers share the same values.
type usageStats struct {
	tokens       int64
	contextPct   string
	contextLevel styles.ContextGaugeLevel
	totalCost    float64
	unpriced     bool
	sessionCount int
}

// usageTracker owns per-session token usage snapshots, run-budget snapshots,
// compaction/capped-limit state, and Token Usage click-zone geometry.
type usageTracker struct {
	sessions map[string]*sessionUsage // sessionID -> latest usage snapshot
	// budget is the newest run-budget snapshot, or nil on an unbudgeted run.
	// One value rather than a per-session map because one budget covers the
	// whole run, sub-sessions included.
	budget     *runtime.BudgetUsageEvent
	compacting bool // true while a session compaction runs (started → completed)
	// compactionModel is the dedicated compaction model imposing the current
	// agent's context-limit cap, set only when it actually caps. primaryLimit
	// is the primary model's own window in that case and stays unrendered.
	compactionModel string
	primaryLimit    int64

	// Token Usage click zone: the content-line index of the reading line and
	// the half-open range covering any budget lines below it. readingLine is -1
	// when the section is hidden.
	readingLine int
	sectionEnd  int
	// contextSegWidth is the lipgloss.Width of the reading line's context
	// segment (glyph + token count + context %/compacting + ⚠ capped marker),
	// used to split clicks between the context and cost dialogs.
	contextSegWidth int
}

func newUsageTracker() usageTracker {
	return usageTracker{
		sessions:    make(map[string]*sessionUsage),
		readingLine: -1,
		sectionEnd:  -1,
	}
}

// record stores/replaces the cumulative usage snapshot for event.SessionID,
// preserving context readings across accounting-only updates.
func (u *usageTracker) record(event *runtime.TokenUsageEvent) (runtime.Usage, bool) {
	if event == nil || event.Usage == nil || event.SessionID == "" || event.AgentName == "" {
		return runtime.Usage{}, false
	}

	usage := *event.Usage
	snapshot := &sessionUsage{Usage: usage}
	if usage.ContextLength == 0 && usage.ContextLimit == 0 {
		// Accounting-only updates must not replace a conversation's reading.
		if prev := u.sessions[event.SessionID]; prev != nil {
			snapshot.ContextLength = prev.ContextLength
			snapshot.ContextLimit = prev.ContextLimit
			snapshot.CompactionThreshold = prev.CompactionThreshold
			snapshot.restored = prev.restored
			snapshot.Unpriced = snapshot.Unpriced || prev.Unpriced
		}
	}
	u.sessions[event.SessionID] = snapshot
	return snapshot.Usage, true
}

// loadFromSession replaces tracked usage with the restored session's totals.
func (u *usageTracker) loadFromSession(sess *session.Session) {
	clear(u.sessions)

	totalCost := sess.TotalCost()
	unpriced := sess.HasUnpricedUsage()
	if sess.InputTokens > 0 || sess.OutputTokens > 0 || totalCost > 0 || unpriced {
		u.sessions[sess.ID] = &sessionUsage{
			restored: true,
			Usage: runtime.Usage{
				InputTokens:   sess.InputTokens,
				OutputTokens:  sess.OutputTokens,
				ContextLength: sess.InputTokens + sess.OutputTokens,
				Cost:          totalCost,
				Unpriced:      unpriced,
			},
		}
	}
}

func (u *usageTracker) setBudget(b *runtime.BudgetUsageEvent) {
	u.budget = b
}

// setCompacting updates compaction status if the event belongs to the active
// session (or has no session ID / no active session is known). Returns false
// when the event targets a different session and should be ignored.
func (u *usageTracker) setCompacting(eventSessionID, activeID string, started bool) bool {
	if activeID != "" && eventSessionID != "" && eventSessionID != activeID {
		return false
	}
	u.compacting = started
	return true
}

func (u *usageTracker) clearCompacting() {
	u.compacting = false
}

func (u *usageTracker) matchesCappedLimit(compactionModel string, primaryLimit int64) bool {
	return u.compactionModel == compactionModel && u.primaryLimit == primaryLimit
}

func (u *usageTracker) setCappedLimit(compactionModel string, primaryLimit int64) {
	u.compactionModel = compactionModel
	u.primaryLimit = primaryLimit
}

// updateContextLimit updates the active session's context limit when known and
// changed, returning true if the snapshot was modified.
func (u *usageTracker) updateContextLimit(activeID string, limit int64) bool {
	if usage := u.sessions[activeID]; usage != nil && (!usage.restored || usage.ContextLength > 0) && usage.ContextLimit != limit {
		usage.ContextLimit = limit
		usage.restored = false
		return true
	}
	return false
}

// activeUsage returns the usage snapshot for activeID, or the sole snapshot
// before a session ID is identified.
func (u *usageTracker) activeUsage(activeID string) (*sessionUsage, bool) {
	if activeID != "" {
		usage, ok := u.sessions[activeID]
		return usage, ok
	}
	if len(u.sessions) == 1 {
		for _, usage := range u.sessions {
			return usage, true
		}
	}
	return nil, false
}

// activeTokens returns the total token count for the active session.
func (u *usageTracker) activeTokens(activeID string) (int64, bool) {
	if usage, ok := u.activeUsage(activeID); ok {
		return usage.InputTokens + usage.OutputTokens, true
	}
	return 0, false
}

// activeContextUsage returns the context reading for the visible conversation.
// Restored totals alone are not a reading until the window size is known.
func (u *usageTracker) activeContextUsage(activeID string) (used, limit int64, known bool) {
	if usage, ok := u.activeUsage(activeID); ok && !usage.restored {
		return usage.ContextLength, usage.ContextLimit, usage.ContextLength > 0 || usage.ContextLimit > 0
	}
	return 0, 0, false
}

func (u *usageTracker) contextPercent(activeID string) string {
	used, limit, _ := u.activeContextUsage(activeID)
	return styles.ContextPercent(used, limit)
}

func (u *usageTracker) computeStats(activeID string) usageStats {
	var s usageStats
	for _, usage := range u.sessions {
		s.totalCost += usage.Cost
		s.unpriced = s.unpriced || usage.Unpriced
		s.sessionCount++
	}
	s.tokens, _ = u.activeTokens(activeID)
	s.contextPct = u.contextPercent(activeID)
	if usage, ok := u.activeUsage(activeID); ok {
		s.contextLevel = usageGaugeLevel(&usage.Usage)
	}
	return s
}

func (u *usageTracker) renderSection(activeID string, contentWidth int) string {
	body := u.renderLine(activeID)
	if b := u.renderBudget(contentWidth); b != "" {
		body += "\n" + b
	}
	return tab.Render("Token Usage", body, contentWidth)
}

// renderLine renders the usage line shared by the vertical Token Usage tab and
// the collapsed band, and records contextSegWidth so click handling can split
// clicks between the context and cost dialogs.
func (u *usageTracker) renderLine(activeID string) string {
	s := u.computeStats(activeID)

	line := styles.MutedStyle.Render(styles.TokenGlyph+" ") + toolcommon.FormatTokenCount(s.tokens)
	switch {
	case u.compacting:
		line += " " + styles.WarningStyle.Render("(compacting…)")
	case s.contextPct != "":
		line += " " + contextGaugeStyle(s.contextLevel, styles.NoStyle).Render("("+s.contextPct+")")
	}

	if u.compactionModel != "" {
		line += " " + styles.WarningStyle.Render("⚠ capped")
	}
	u.contextSegWidth = lipgloss.Width(line)

	line += " " + styles.TabAccentStyle.Render(toolcommon.FormatCostUSD(s.totalCost))
	if s.unpriced {
		line += " " + styles.WarningStyle.Render("+ unpriced")
	}
	if s.sessionCount > 1 {
		line += " " + styles.MutedStyle.Render(fmt.Sprintf("(%d sub-sessions)", s.sessionCount-1))
	}

	return line
}

func (u *usageTracker) renderSummary(activeID string) string {
	return u.renderLine(activeID)
}

// renderBudget renders each active budget by name against its configured
// ceilings. Returns "" on an unbudgeted run.
func (u *usageTracker) renderBudget(contentWidth int) string {
	b := u.budget
	if b == nil || len(b.Budgets) == 0 {
		return ""
	}

	nameWidth := 0
	for _, s := range b.Budgets {
		nameWidth = max(nameWidth, lipgloss.Width(s.Name))
	}
	if limit := contentWidth / 3; limit > 0 && nameWidth > limit {
		nameWidth = limit
	}

	var lines []string
	for _, s := range b.Budgets {
		if line := oneBudgetLine(s, nameWidth); line != "" {
			lines = append(lines, line)
		}
	}
	return strings.Join(lines, "\n")
}

func (u *usageTracker) resetClickZone() {
	u.readingLine = -1
	u.sectionEnd = -1
}

func (u *usageTracker) setClickZone(readingLine, sectionEnd int) {
	u.readingLine = readingLine
	u.sectionEnd = sectionEnd
}

// clickSegment splits a click at flat offset into the usage reading line
// between the context segment and the cost segment.
func (u *usageTracker) clickSegment(offset int) ClickResult {
	if offset < u.contextSegWidth {
		return ClickUsageContext
	}
	return ClickUsage
}

// hitTest checks if a vertical-mode content coordinate lands on the Token Usage
// reading line or any budget line below it.
func (u *usageTracker) hitTest(contentY, adjustedX int) (ClickResult, bool) {
	if contentY == u.readingLine {
		return u.clickSegment(adjustedX), true
	}
	if u.readingLine >= 0 && contentY > u.readingLine && contentY < u.sectionEnd {
		return ClickUsage, true
	}
	return ClickNone, false
}

// usageContextPercent formats a usage snapshot's context fill as "N%", or ""
// when its context limit is unknown.
func usageContextPercent(usage *runtime.Usage) string {
	return styles.ContextPercent(usage.ContextLength, usage.ContextLimit)
}

// usageGaugeLevel classifies a usage snapshot's context fill against the
// compaction threshold it carries (0 falls back to the package default).
func usageGaugeLevel(usage *runtime.Usage) styles.ContextGaugeLevel {
	if usage == nil || usage.ContextLimit <= 0 {
		return styles.ContextGaugeNormal
	}
	fill := float64(usage.ContextLength) / float64(usage.ContextLimit)
	return styles.ContextGaugeLevelFor(fill, usage.CompactionThreshold)
}

// contextGaugeStyle picks the style for a context gauge reading: the section's
// normal style until usage approaches the compaction threshold, then the shared
// warning/critical colors.
func contextGaugeStyle(level styles.ContextGaugeLevel, normal lipgloss.Style) lipgloss.Style {
	switch level {
	case styles.ContextGaugeCritical:
		return styles.ErrorStyle
	case styles.ContextGaugeWarning:
		return styles.WarningStyle
	default:
		return normal
	}
}

// oneBudgetLine renders a single named budget's totals against its ceilings.
// Returns "" when the budget declares no ceilings at all.
func oneBudgetLine(s runtime.BudgetStatus, nameWidth int) string {
	var parts []string
	if s.MaxCost > 0 {
		parts = append(parts, budgetPartStyle(s.Cost, s.MaxCost).Render(
			toolcommon.FormatCostPrecise(s.Cost)+"/"+toolcommon.FormatCostPrecise(s.MaxCost),
		))
	}
	if s.MaxTokens > 0 {
		parts = append(parts, budgetPartStyle(float64(s.Tokens), float64(s.MaxTokens)).Render(
			toolcommon.FormatTokenCount(s.Tokens)+"/"+toolcommon.FormatTokenCount(s.MaxTokens),
		))
	}
	if s.MaxTimeSeconds > 0 {
		parts = append(parts, budgetPartStyle(s.ElapsedSeconds, s.MaxTimeSeconds).Render(
			formatBudgetDuration(s.ElapsedSeconds)+"/"+formatBudgetDuration(s.MaxTimeSeconds),
		))
	}
	if len(parts) == 0 {
		return ""
	}

	name := toolcommon.TruncateText(s.Name, nameWidth)
	line := styles.MutedStyle.Render(padRight(name, nameWidth)) + " " +
		strings.Join(parts, metricSeparator())
	if s.Unpriced {
		line += " " + styles.WarningStyle.Render("(unpriced spend)")
	}
	return line
}

func budgetPartStyle(used, limit float64) lipgloss.Style {
	if limit <= 0 {
		return styles.TabAccentStyle
	}
	level := styles.ContextGaugeLevelFor(used/limit, 1)
	return contextGaugeStyle(level, styles.TabAccentStyle)
}

// formatBudgetDuration renders a whole-second reading compactly, dropping
// zero components so a round ceiling reads "10m" and "1h".
func formatBudgetDuration(seconds float64) string {
	d := time.Duration(seconds) * time.Second
	if d <= 0 {
		return "0s"
	}
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		if s := int(d.Seconds()) % 60; s != 0 {
			return fmt.Sprintf("%dm%ds", int(d.Minutes()), s)
		}
		return fmt.Sprintf("%dm", int(d.Minutes()))
	default:
		if mn := int(d.Minutes()) % 60; mn != 0 {
			return fmt.Sprintf("%dh%dm", int(d.Hours()), mn)
		}
		return fmt.Sprintf("%dh", int(d.Hours()))
	}
}
