package sidebar

import (
	"fmt"
	"strconv"
	"strings"

	"charm.land/lipgloss/v2"

	"github.com/docker/docker-agent/pkg/effort"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/tui/components/tab"
	"github.com/docker/docker-agent/pkg/tui/components/toolcommon"
	"github.com/docker/docker-agent/pkg/tui/service"
	"github.com/docker/docker-agent/pkg/tui/styles"
)

// AgentInfoMode selects how the vertical sidebar's Agents section renders
// each agent. The zero value is the compact roster.
type AgentInfoMode int

const (
	// AgentInfoCompact renders each agent as a two-line entry: name with
	// thinking badge and shortcut, then provider/model with the context
	// percentage. This is the default.
	AgentInfoCompact AgentInfoMode = iota
	// AgentInfoDetailed renders each agent as a mini-card with labeled
	// Effort / Context / Cost metric lines.
	AgentInfoDetailed
)

// agentRenderer renders one roster agent's content lines at a layout
// precomputed for the whole panel.
type agentRenderer func(agent runtime.AgentDetails, index int, current bool) []string

// rosterAgent is one Agents-roster entry: the agent's details plus its
// original team index, preserved under filtering so the ^N switch shortcut
// keeps addressing the same team position.
type rosterAgent struct {
	agent runtime.AgentDetails
	index int
}

// agentRoster owns the team roster state, agent display settings, background
// task tracking, per-agent rendering, and click-zone registration.
type agentRoster struct {
	sessionState     *service.SessionState
	currentAgent     string
	agentModel       string
	agentDescription string
	available        []runtime.AgentDetails
	background       map[string]string // child session ID -> agent name
	infoMode         AgentInfoMode
	activeOnly       bool
	// lineOwners records, per rendered agent-section body line, which agent
	// emitted it (empty for blank separators and transfer/background footers).
	lineOwners []string
	clickZones map[int]string // content line -> agent name
}

func newAgentRoster(sessionState *service.SessionState) agentRoster {
	return agentRoster{
		sessionState: sessionState,
	}
}

// matchesInfo reports whether the current agent metadata matches the given values.
func (r *agentRoster) matchesInfo(agentName, modelID, description string) bool {
	return r.currentAgent == agentName && r.agentModel == modelID && r.agentDescription == description
}

// applyAgentInfo updates the current agent metadata and syncs the provider/model
// in available for fallback models.
func (r *agentRoster) applyAgentInfo(agentName, modelID, description string) {
	r.currentAgent = agentName
	r.agentModel = modelID
	r.agentDescription = description

	// Parse "provider/model" using first slash so model names with slashes
	// (e.g., "dmr/ai/llama3.2") split into Provider="dmr", Model="ai/llama3.2".
	for i := range r.available {
		if r.available[i].Name == agentName && modelID != "" {
			if provider, modelName, found := strings.Cut(modelID, "/"); found {
				r.available[i].Provider = provider
				r.available[i].Model = modelName
			} else {
				r.available[i].Model = modelID
			}
			break
		}
	}
}

func (r *agentRoster) setTeamInfo(available []runtime.AgentDetails) {
	r.available = available
}

func (r *agentRoster) setInfoMode(mode AgentInfoMode) bool {
	if r.infoMode == mode {
		return false
	}
	r.infoMode = mode
	return true
}

func (r *agentRoster) setActiveOnly(enabled bool) bool {
	if r.activeOnly == enabled {
		return false
	}
	r.activeOnly = enabled
	return true
}

func (r *agentRoster) setBackgroundStatus(sessionID, agentName string, running bool) bool {
	if sessionID == "" {
		return false
	}
	if running {
		if r.background == nil {
			r.background = make(map[string]string)
		}
		r.background[sessionID] = agentName
	} else {
		delete(r.background, sessionID)
	}
	return true
}

func (r *agentRoster) clearBackground() {
	clear(r.background)
}

func (r *agentRoster) currentAgentName() string {
	if r.sessionState != nil {
		return r.sessionState.CurrentAgentName()
	}
	return r.currentAgent
}

// roster returns the agents the Agents section presents, each with its
// original team index.
func (r *agentRoster) roster(workingAgent string, transfer *transferState) []rosterAgent {
	out := make([]rosterAgent, 0, len(r.available))
	for i, agent := range r.available {
		if r.activeOnly && !r.isActiveInSession(agent.Name, workingAgent, transfer) {
			continue
		}
		out = append(out, rosterAgent{agent: agent, index: i})
	}
	return out
}

// isActiveInSession reports whether the named agent counts as active for the
// active-agents-only filter.
func (r *agentRoster) isActiveInSession(name, workingAgent string, transfer *transferState) bool {
	if name == r.currentAgentName() || name == workingAgent {
		return true
	}
	for _, agentName := range r.background {
		if agentName == name {
			return true
		}
	}
	if transfer != nil && transfer.hasParticipant(name) {
		return true
	}
	if r.sessionState != nil {
		if _, ok := r.sessionState.AgentUsage(name); ok {
			return true
		}
		if _, ok := r.sessionState.AgentCost(name); ok {
			return true
		}
	}
	return false
}

// contextPercent returns the latest known context usage percentage for
// agentName ("N%"), or "" when unavailable.
func (r *agentRoster) contextPercent(agentName string) string {
	if r.sessionState == nil {
		return ""
	}
	if usage, ok := r.sessionState.AgentUsage(agentName); ok {
		return usageContextPercent(&usage)
	}
	return ""
}

// contextGaugeLevel returns the warning level of agentName's context gauge.
func (r *agentRoster) contextGaugeLevel(agentName string) styles.ContextGaugeLevel {
	if r.sessionState == nil {
		return styles.ContextGaugeNormal
	}
	if usage, ok := r.sessionState.AgentUsage(agentName); ok {
		return usageGaugeLevel(&usage)
	}
	return styles.ContextGaugeNormal
}

func (r *agentRoster) contextSegment(agentName string, narrow bool) metricSegment {
	label := "Context"
	if narrow {
		label = "Ctx"
	}
	value := r.contextPercent(agentName)
	if value == "" {
		s := styles.MutedStyle.Render(label + " " + metricUnknown)
		return metricSegment{full: s, minimal: s}
	}
	style := contextGaugeStyle(r.contextGaugeLevel(agentName), styles.MutedStyle)
	s := styles.MutedStyle.Render(label+" ") + style.Render(value)
	return metricSegment{full: s, minimal: s}
}

func (r *agentRoster) costSegment(agentName string) metricSegment {
	value := metricUnknown
	if r.sessionState != nil {
		if cost, ok := r.sessionState.AgentCost(agentName); ok {
			value = toolcommon.FormatCostPrecise(cost)
		}
	}
	s := styles.MutedStyle.Render("Cost " + value)
	return metricSegment{full: s, minimal: s}
}

func (r *agentRoster) metricSegments(agent runtime.AgentDetails, narrow bool) []metricSegment {
	segments := make([]metricSegment, 0, 3)
	if s := effortSegment(agent.Thinking, narrow); s.full != "" {
		segments = append(segments, s)
	}
	return append(segments, r.contextSegment(agent.Name, narrow), r.costSegment(agent.Name))
}

func (r *agentRoster) metricLines(agent runtime.AgentDetails, width int, narrow bool) []string {
	return flowMetricLines(r.metricSegments(agent, narrow), width, narrow)
}

func (r *agentRoster) compactRenderer(roster []rosterAgent, contentWidth int, workingAgent, spinnerFrame string) agentRenderer {
	glyphOnly := contentWidth < rowGlyphOnlyMinWidth
	badgeWidth := badgeColumnWidth(roster, glyphOnly)
	nameWidth := max(1, contentWidth-agentMarkerWidth-minGap-badgeWidth-1-agentShortcutWidth)
	return func(agent runtime.AgentDetails, index int, current bool) []string {
		return r.renderLine(agent, index, contentWidth, nameWidth, badgeWidth, glyphOnly, current, workingAgent, spinnerFrame)
	}
}

func (r *agentRoster) detailedRenderer(roster []rosterAgent, contentWidth int, workingAgent, spinnerFrame string) agentRenderer {
	metricWidth := contentWidth - agentMarkerWidth
	narrow := false
	for _, entry := range roster {
		if lipgloss.Width(joinSegments(r.metricSegments(entry.agent, false))) > metricWidth {
			narrow = true
			break
		}
	}
	nameWidth := max(1, contentWidth-agentMarkerWidth-minGap-agentShortcutWidth)
	return func(agent runtime.AgentDetails, index int, current bool) []string {
		return r.renderCard(agent, index, contentWidth, nameWidth, narrow, current, workingAgent, spinnerFrame)
	}
}

// renderLine renders a single agent in the compact roster as two lines.
func (r *agentRoster) renderLine(agent runtime.AgentDetails, index, contentWidth, nameWidth, badgeWidth int, glyphOnly, current bool, workingAgent, spinnerFrame string) []string {
	agentStyle := styles.AgentAccentStyleFor(agent.Name)

	var marker string
	switch {
	case workingAgent == agent.Name:
		marker = agentStyle.Render(spinnerFrame)
	case current:
		marker = agentStyle.Render("▶")
	}
	left := padRight(marker, agentMarkerWidth) + agentStyle.Render(toolcommon.TruncateText(agent.Name, nameWidth))

	badge, compact := thinkingBadge(agent.Thinking)
	if glyphOnly {
		badge = compact
	}

	var shortcut string
	if index >= 0 && index < 9 {
		shortcut = styles.MutedStyle.Render(fmt.Sprintf("^%d", index+1))
	}

	right := padLeft(badge, badgeWidth) + " " + padLeft(shortcut, agentShortcutWidth)
	gap := max(1, contentWidth-lipgloss.Width(left)-lipgloss.Width(right))
	line1 := left + strings.Repeat(" ", gap) + right

	modelText := agent.Model
	if agent.Provider != "" {
		modelText = agent.Provider + "/" + agent.Model
	}
	ctxPercent := r.contextPercent(agent.Name)
	ctxStyle := contextGaugeStyle(r.contextGaugeLevel(agent.Name), styles.MutedStyle)
	modelWidth := contentWidth - agentMarkerWidth
	if ctxPercent != "" {
		modelWidth -= lipgloss.Width(ctxPercent) + 1
	}
	model := toolcommon.TruncateTextLeft(modelText, max(1, modelWidth))
	line2 := strings.Repeat(" ", agentMarkerWidth) + styles.MutedStyle.Render(model)
	if ctxPercent != "" {
		gap := max(1, contentWidth-lipgloss.Width(line2)-lipgloss.Width(ctxPercent))
		line2 += strings.Repeat(" ", gap) + ctxStyle.Render(ctxPercent)
	}

	return []string{line1, line2}
}

// renderCard renders a single agent in the detailed roster as a borderless mini-card.
func (r *agentRoster) renderCard(agent runtime.AgentDetails, index, contentWidth, nameWidth int, narrow, current bool, workingAgent, spinnerFrame string) []string {
	agentStyle := styles.AgentAccentStyleFor(agent.Name)

	var marker string
	switch {
	case workingAgent == agent.Name:
		marker = agentStyle.Render(spinnerFrame)
	case current:
		marker = agentStyle.Render("▶")
	}
	left := padRight(marker, agentMarkerWidth) + agentStyle.Render(toolcommon.TruncateText(agent.Name, nameWidth))

	var shortcut string
	if index >= 0 && index < 9 {
		shortcut = styles.MutedStyle.Render(fmt.Sprintf("^%d", index+1))
	}
	right := padLeft(shortcut, agentShortcutWidth)
	gap := max(1, contentWidth-lipgloss.Width(left)-lipgloss.Width(right))
	line1 := left + strings.Repeat(" ", gap) + right

	modelText := agent.Model
	if agent.Provider != "" {
		modelText = agent.Provider + "/" + agent.Model
	}
	model := toolcommon.TruncateTextLeft(modelText, max(1, contentWidth-agentMarkerWidth))
	line2 := strings.Repeat(" ", agentMarkerWidth) + styles.MutedStyle.Render(model)

	lines := []string{line1, line2}
	indent := strings.Repeat(" ", agentMarkerWidth)
	for _, metricLine := range r.metricLines(agent, contentWidth-agentMarkerWidth, narrow) {
		lines = append(lines, indent+metricLine)
	}
	return lines
}

// renderSection renders the vertical Agents panel and records lineOwners so
// click zones can be registered explicitly.
func (r *agentRoster) renderSection(contentWidth int, workingAgent, spinnerFrame string, transfer *transferState) string {
	currentAgent := r.currentAgentName()
	if currentAgent == "" {
		return ""
	}
	roster := r.roster(workingAgent, transfer)

	agentTitle := "Agent"
	if len(roster) > 1 {
		agentTitle = "Agents"
	}
	if transfer != nil && transfer.inFlight() {
		agentTitle += " ↔"
	}

	renderAgent := r.compactRenderer(roster, contentWidth, workingAgent, spinnerFrame)
	if r.infoMode == AgentInfoDetailed {
		renderAgent = r.detailedRenderer(roster, contentWidth, workingAgent, spinnerFrame)
	}

	var bodyLines, owners []string
	add := func(line, owner string) {
		bodyLines = append(bodyLines, line)
		owners = append(owners, owner)
	}
	for _, entry := range roster {
		if len(bodyLines) > 0 {
			add("", "")
		}
		current := entry.agent.Name == currentAgent
		for _, line := range renderAgent(entry.agent, entry.index, current) {
			add(line, entry.agent.Name)
		}
	}
	if transfer != nil {
		if pres, ok := transfer.visible(); ok {
			add("", "")
			for _, line := range transfer.renderPanel(pres, contentWidth) {
				add(line, "")
			}
		}
	}
	if summary := r.backgroundSummary(); summary != "" {
		add("", "")
		for line := range strings.SplitSeq(lipgloss.NewStyle().Width(contentWidth).Render(summary), "\n") {
			add(line, "")
		}
	}
	r.lineOwners = owners

	return tab.Render(agentTitle, strings.Join(bodyLines, "\n"), contentWidth)
}

// buildClickZones populates clickZones from the explicit per-line ownership
// recorded by renderSection.
func (r *agentRoster) buildClickZones(sectionStart int) {
	r.clickZones = make(map[int]string)

	const tabHeaderLines = 2 // tab title + TabStyle top padding
	for j, owner := range r.lineOwners {
		if owner == "" {
			continue
		}
		r.clickZones[sectionStart+tabHeaderLines+j] = owner
	}
}

func (r *agentRoster) clearLineOwners() {
	r.lineOwners = nil
}

func (r *agentRoster) hitTest(contentY int) (string, bool) {
	name, ok := r.clickZones[contentY]
	return name, ok
}

func (r *agentRoster) backgroundSummary() string {
	if len(r.background) == 0 {
		return ""
	}
	return styles.ActiveStyle.Render(fmt.Sprintf("Background: %d running", len(r.background)))
}

// summaryCollapsed renders the team roster for the collapsed band.
func (r *agentRoster) summaryCollapsed(workingAgent string, transfer *transferState) string {
	name := r.currentAgentName()
	if name == "" {
		return ""
	}

	var summary strings.Builder
	summary.WriteString(styles.AgentAccentStyleFor(name).Render("▶ " + name))
	if r.agentModel != "" {
		summary.WriteString(styles.MutedStyle.Render(" " + r.agentModel))
	}
	for _, entry := range r.roster(workingAgent, transfer) {
		if entry.agent.Name == name {
			continue
		}
		summary.WriteString(styles.MutedStyle.Render(" · ") + styles.AgentAccentStyleFor(entry.agent.Name).Render(entry.agent.Name))
	}
	return summary.String()
}

// thinkingKind classifies an agent's raw thinking wire label into the badge
// vocabulary used by the agent lines.
type thinkingKind int

const (
	thinkingNone     thinkingKind = iota // empty label: no badge
	thinkingOff                          // "off": disabled on a capable model
	thinkingAdaptive                     // "adaptive": adaptive budget
	thinkingTokens                       // decimal token count
	thinkingLevel                        // effort level word (e.g. "high")
)

func classifyThinking(label string) (thinkingKind, int64) {
	switch label {
	case "":
		return thinkingNone, 0
	case "off":
		return thinkingOff, 0
	case "adaptive":
		return thinkingAdaptive, 0
	}
	if isAllDigits(label) {
		n, _ := strconv.ParseInt(label, 10, 64)
		return thinkingTokens, n
	}
	return thinkingLevel, 0
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// thinkingBadge returns the styled right-aligned badge for an agent's thinking
// label and the compact single-cell form used near MinWidth.
func thinkingBadge(label string) (badge, compact string) {
	kind, tokens := classifyThinking(label)
	switch kind {
	case thinkingNone:
		return "", ""
	case thinkingOff:
		cell := lipgloss.NewStyle().Foreground(styles.TextMuted).Faint(true).Render(styles.GaugeEmpty)
		return toolcommon.EffortGaugeEmpty(), cell
	case thinkingAdaptive:
		auto := styles.ThinkingBadgeStyle.Render("auto")
		return auto, auto
	case thinkingTokens:
		return styles.ThinkingBadgeStyle.Render(styles.TokenGlyph + " " + toolcommon.FormatTokenCount(tokens)),
			styles.ThinkingBadgeStyle.Render(styles.TokenGlyph)
	default: // thinkingLevel
		level, ok := effort.Parse(label)
		if !ok {
			b := styles.ThinkingBadgeStyle.Render(label)
			return b, b
		}
		return toolcommon.EffortGauge(level), toolcommon.EffortFillStyle(level).Render(styles.GaugeFilled)
	}
}

func badgeColumnWidth(roster []rosterAgent, glyphOnly bool) int {
	w := 0
	for _, entry := range roster {
		full, compact := thinkingBadge(entry.agent.Thinking)
		b := full
		if glyphOnly {
			b = compact
		}
		w = max(w, lipgloss.Width(b))
	}
	return w
}

// effortSegment builds the labeled effort metric for an agent's thinking label.
func effortSegment(label string, narrow bool) metricSegment {
	kind, tokens := classifyThinking(label)
	var value, gauge string
	switch kind {
	case thinkingNone:
		return metricSegment{}
	case thinkingOff:
		value = styles.MutedStyle.Faint(true).Render("off")
		gauge = toolcommon.EffortGaugeEmpty()
	case thinkingAdaptive:
		value = styles.ThinkingBadgeStyle.Render("auto")
	case thinkingTokens:
		value = styles.ThinkingBadgeStyle.Render(styles.TokenGlyph + " " + toolcommon.FormatTokenCount(tokens))
	default: // thinkingLevel
		if level, ok := effort.Parse(label); ok {
			value = styles.MutedStyle.Render(label)
			gauge = toolcommon.EffortGauge(level)
		} else {
			value = styles.ThinkingBadgeStyle.Render(label)
		}
	}

	compact := styles.MutedStyle.Render("Eff ") + value
	if narrow {
		return metricSegment{full: compact, minimal: compact}
	}
	wide := value
	if gauge != "" {
		wide = gauge + " " + value
	}
	return metricSegment{full: styles.MutedStyle.Render("Effort ") + wide, minimal: compact}
}

// metricUnknown marks a metric whose value cannot be known yet.
const metricUnknown = "—"

func metricSeparator() string {
	return styles.MutedStyle.Render(" · ")
}

type metricSegment struct {
	full    string
	minimal string
}

func flowMetricLines(segments []metricSegment, width int, narrow bool) []string {
	if len(segments) == 0 {
		return nil
	}
	rest := segments
	var lines []string
	current := ""
	if !narrow {
		if all := joinSegments(segments); lipgloss.Width(all) <= width {
			return []string{all}
		}
		first := segments[0]
		rest = segments[1:]
		if lipgloss.Width(first.full) <= width || first.minimal == "" {
			lines = append(lines, first.full)
		} else {
			current = first.minimal
		}
	}

	for _, seg := range rest {
		switch {
		case current == "":
			current = seg.full
		case lipgloss.Width(current+metricSeparator()+seg.full) <= width:
			current += metricSeparator() + seg.full
		default:
			lines = append(lines, current)
			current = seg.full
		}
	}
	if current != "" {
		lines = append(lines, current)
	}
	return lines
}

func joinSegments(segments []metricSegment) string {
	parts := make([]string, len(segments))
	for i, seg := range segments {
		parts[i] = seg.full
	}
	return strings.Join(parts, metricSeparator())
}

// padRight pads a (possibly styled) string with trailing spaces to width.
func padRight(s string, width int) string {
	return s + strings.Repeat(" ", max(0, width-lipgloss.Width(s)))
}

// padLeft pads a (possibly styled) string with leading spaces to width.
func padLeft(s string, width int) string {
	return strings.Repeat(" ", max(0, width-lipgloss.Width(s))) + s
}
