package sidebar

import (
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	pathx "github.com/docker/docker-agent/pkg/path"
	"github.com/docker/docker-agent/pkg/tui/animation"
	"github.com/docker/docker-agent/pkg/tui/components/scrollbar"
	"github.com/docker/docker-agent/pkg/tui/components/spinner"
	"github.com/docker/docker-agent/pkg/tui/components/tab"
	"github.com/docker/docker-agent/pkg/tui/components/toolcommon"
	"github.com/docker/docker-agent/pkg/tui/styles"
)

// renderCache caches vertical rendered lines and tracks whether the next View
// needs a full two-pass layout probe or only an animation-frame re-render.
type renderCache struct {
	lines          []string
	width          int
	needsScrollbar bool
	dirty          bool
	layoutDirty    bool
	generation     uint64
}

func newRenderCache() renderCache {
	return renderCache{
		dirty:       true, // Initial render needed
		layoutDirty: true, // First render must probe scrollbar visibility
	}
}

// invalidate marks the cache dirty for changes that may alter rendered content
// and line layout (todos, sizing, agents, theme, etc.).
func (c *renderCache) invalidate() {
	c.dirty = true
	c.layoutDirty = true
	c.generation++
}

// invalidateAnimation marks the cache dirty for fixed-width animation frame
// changes so the next View can skip the scrollbar-probe pass.
func (c *renderCache) invalidateAnimation() {
	c.dirty = true
	c.generation++
}

func (c *renderCache) bumpGeneration() {
	c.generation++
}

func (c *renderCache) isValid(width int) bool {
	return !c.dirty && len(c.lines) > 0 && c.width == width
}

func (c *renderCache) canReuseLayout(width int) bool {
	return !c.layoutDirty && len(c.lines) > 0 && c.width == width
}

func (c *renderCache) store(lines []string, width int, needsScrollbar bool) {
	c.lines = lines
	c.width = width
	c.needsScrollbar = needsScrollbar
	c.dirty = false
	c.layoutDirty = false
}

// ragIndexingState tracks per-strategy indexing progress.
type ragIndexingState struct {
	current int
	total   int
	spinner spinner.Spinner
}

// ragStrategyInfo holds a parsed RAG strategy entry.
type ragStrategyInfo struct {
	strategyName string
	state        *ragIndexingState
}

// ragTracker owns per-strategy RAG indexing spinners and indicator rendering.
type ragTracker struct {
	states map[string]*ragIndexingState // "ragName/strategyName" -> indexing state
}

func newRAGTracker() ragTracker {
	return ragTracker{
		states: make(map[string]*ragIndexingState),
	}
}

func (r *ragTracker) start(ragName, strategyName string, sp spinner.Spinner) tea.Cmd {
	key := ragName + "/" + strategyName
	slog.Debug("Sidebar received RAG indexing started event", "rag", ragName, "strategy", strategyName, "key", key)
	state := &ragIndexingState{spinner: sp}
	r.states[key] = state
	return state.spinner.Init()
}

func (r *ragTracker) progress(ragName, strategyName string, current, total int) bool {
	key := ragName + "/" + strategyName
	slog.Debug("Sidebar received RAG indexing progress event", "rag", ragName, "strategy", strategyName, "current", current, "total", total)
	if state, exists := r.states[key]; exists {
		state.current = current
		state.total = total
		return true
	}
	return false
}

func (r *ragTracker) complete(ragName, strategyName string) bool {
	key := ragName + "/" + strategyName
	slog.Debug("Sidebar received RAG indexing completed event", "rag", ragName, "strategy", strategyName)
	if state, exists := r.states[key]; exists {
		state.spinner.Stop()
		delete(r.states, key)
		return true
	}
	return false
}

func (r *ragTracker) stopAll() {
	for k, state := range r.states {
		state.spinner.Stop()
		delete(r.states, k)
	}
}

func (r *ragTracker) updateTick(tick animation.TickMsg) bool {
	changed := false
	for _, state := range r.states {
		if state.spinner.UpdateTick(tick) {
			changed = true
		}
	}
	return changed
}

// grouped returns RAG indexing states grouped and sorted by RAG name and strategy.
func (r *ragTracker) grouped() (ragNames []string, ragGroups map[string][]ragStrategyInfo) {
	ragGroups = make(map[string][]ragStrategyInfo)
	for key, state := range r.states {
		parts := strings.Split(key, "/")
		if len(parts) == 2 {
			ragName := parts[0]
			ragGroups[ragName] = append(ragGroups[ragName], ragStrategyInfo{parts[1], state})
		}
	}

	ragNames = slices.Sorted(maps.Keys(ragGroups))
	for _, name := range ragNames {
		slices.SortFunc(ragGroups[name], func(a, b ragStrategyInfo) int {
			return strings.Compare(a.strategyName, b.strategyName)
		})
	}
	return ragNames, ragGroups
}

func (r *ragTracker) workingIndicator() string {
	var indicators []string

	ragNames, ragGroups := r.grouped()
	for _, ragName := range ragNames {
		strategies := ragGroups[ragName]
		displayRagName := strings.ReplaceAll(ragName, "_", " ")

		header := "Indexing " + styles.BoldStyle.Render(displayRagName)
		indicators = append(indicators, styles.ActiveStyle.Render(header))

		for _, strategy := range strategies {
			displayStratName := strings.ReplaceAll(strategy.strategyName, "-", " ")
			progress := formatRAGProgress(strategy.state)
			line := fmt.Sprintf("  %s %s%s", strategy.state.spinner.View(), styles.BoldStyle.Render(displayStratName), progress)
			indicators = append(indicators, line)
		}
	}

	if len(indicators) == 0 {
		return ""
	}
	return strings.Join(indicators, "\n")
}

// workingIndicatorCollapsed returns a single-line version of the working
// indicator for collapsed mode.
func (r *ragTracker) workingIndicatorCollapsed(spinnerView string) string {
	var labels []string

	ragNames, ragGroups := r.grouped()
	for _, ragName := range ragNames {
		strategies := ragGroups[ragName]
		displayRagName := strings.ReplaceAll(ragName, "_", " ")

		labels = append(labels, "Indexing "+styles.BoldStyle.Render(displayRagName))

		for _, strategy := range strategies {
			displayStratName := strings.ReplaceAll(strategy.strategyName, "-", " ")
			progress := formatRAGProgress(strategy.state)
			labels = append(labels, fmt.Sprintf("  • %s%s", styles.BoldStyle.Render(displayStratName), progress))
		}
	}

	if len(labels) == 0 {
		return ""
	}
	return styles.ActiveStyle.Render(spinnerView + " " + strings.Join(labels, " | "))
}

func formatRAGProgress(state *ragIndexingState) string {
	if state.total > 0 {
		return fmt.Sprintf(" [%d/%d]", state.current, state.total)
	}
	return ""
}

// formatWorkingDirectory formats a raw directory path for display, replacing
// the home prefix with ~/. Returns the display path and current git branch.
func formatWorkingDirectory(rawDir string) (display, branch string) {
	if rawDir == "" {
		return "", ""
	}
	return pathx.ShortenHome(rawDir), currentBranch(rawDir)
}

func (m *model) workingDirWithBranch() string {
	if m.workingDirectory == "" {
		return ""
	}
	result := m.workingDirectory
	if m.gitBranchName != "" {
		result += styles.MutedStyle.Render(" (" + m.gitBranchName + ")")
	}
	return result
}

func (m *model) workingDirLine() string {
	if m.workingDirectory == "" || m.sectionVisibility.HideSessionPath {
		return ""
	}
	return styles.TabAccentStyle.Render("█") + styles.TabPrimaryStyle.Render(" "+m.workingDirWithBranch())
}

func (m *model) starIndicator() string {
	if !m.sessionHasContent {
		return ""
	}
	return styles.StarIndicator(m.sessionStarred)
}

// computeCollapsedViewModel builds the view model for collapsed mode.
func (m *model) computeCollapsedViewModel(contentWidth int) CollapsedViewModel {
	vm := CollapsedViewModel{
		TitleWithStar:    m.title.renderLine(m.starIndicator(), m.spinner.View()),
		WorkingIndicator: m.rag.workingIndicatorCollapsed(m.spinner.View()),
		WorkingDir:       m.workingDirLine(),
		InfoLine:         lipgloss.Wrap(m.collapsedInfoLine(contentWidth), contentWidth, ""),
		PlansSummary:     toolcommon.TruncateText(m.plans.summary(m.sectionVisibility.ShowPlans), contentWidth),
		ContentWidth:     contentWidth,
	}
	if !m.sectionVisibility.HideUsage {
		vm.UsageSummary = m.usage.renderSummary(m.stream.activeSessionID())
	}

	titleWidth := lipgloss.Width(vm.TitleWithStar)
	wiWidth := lipgloss.Width(vm.WorkingIndicator)
	wdWidth := lipgloss.Width(vm.WorkingDir)
	usageWidth := lipgloss.Width(vm.UsageSummary)

	vm.TitleAndIndicatorOnOneLine = m.title.editing ||
		(vm.WorkingIndicator == "" && titleWidth <= contentWidth) ||
		(vm.WorkingIndicator != "" && titleWidth+minGap+wiWidth <= contentWidth)
	vm.WdAndUsageOnOneLine = wdWidth+minGap+usageWidth <= contentWidth

	return vm
}

// CollapsedHeight returns the number of lines needed for collapsed mode.
func (m *model) CollapsedHeight(outerWidth int) int {
	contentWidth := max(outerWidth-m.layoutCfg.PaddingLeft-m.layoutCfg.PaddingRight, 1)
	return m.computeCollapsedViewModel(contentWidth).LineCount()
}

// collapsedInfoLine returns a one-line summary of the agents, tools, and todos
// sections for the collapsed band, honoring section visibility.
func (m *model) collapsedInfoLine(contentWidth int) string {
	var parts []string
	appendPart := func(part string) {
		if part != "" {
			parts = append(parts, part)
		}
	}

	if !m.sectionVisibility.HideAgents {
		appendPart(m.agents.backgroundSummary())
		appendPart(m.agents.summaryCollapsed(m.stream.workingAgent, &m.transfer))
		appendPart(m.transfer.summaryCollapsed(contentWidth))
	}
	if !m.sectionVisibility.HideTools {
		appendPart(m.toolsSummaryCollapsed())
	}
	if !m.sectionVisibility.HideTodos {
		appendPart(m.todosSummaryCollapsed())
	}

	return strings.Join(parts, styles.MutedStyle.Render(" · "))
}

func (m *model) toolsSummaryCollapsed() string {
	if m.toolsLoading {
		return m.spinner.View() + styles.TabPrimaryStyle.Render(" loading tools…")
	}

	var parts []string
	if m.availableTools > 0 {
		label := "tools"
		if m.availableTools == 1 {
			label = "tool"
		}
		parts = append(parts, fmt.Sprintf("%d %s", m.availableTools, label))
	}
	if m.availableSkills > 0 {
		label := "skills"
		if m.availableSkills == 1 {
			label = "skill"
		}
		parts = append(parts, fmt.Sprintf("%d %s", m.availableSkills, label))
	}
	if len(parts) == 0 {
		return ""
	}
	return styles.TabAccentStyle.Render("█") + styles.TabPrimaryStyle.Render(" "+strings.Join(parts, ", "))
}

func (m *model) todosSummaryCollapsed() string {
	completed, total := m.todoComp.Counts()
	if total == 0 {
		return ""
	}

	var icon string
	switch completed {
	case total:
		icon = styles.CompletedStyle.Render("✓")
	case 0:
		icon = styles.ToBeDoneStyle.Render("◯")
	default:
		icon = styles.InProgressStyle.Render("◔")
	}
	return icon + styles.TabPrimaryStyle.Render(fmt.Sprintf(" %d/%d todos", completed, total))
}

func (m *model) collapsedView() string {
	return RenderCollapsedView(m.computeCollapsedViewModel(m.contentWidth(false)))
}

func (m *model) verticalView() string {
	contentWidthNoScroll := m.contentWidth(false)

	if m.cache.isValid(contentWidthNoScroll) {
		return m.renderFromCache()
	}

	// Animation-only fast path: reuse the cached scrollbar decision and render once.
	if m.cache.canReuseLayout(contentWidthNoScroll) {
		width := contentWidthNoScroll
		if m.cache.needsScrollbar {
			width = m.contentWidth(true)
		}
		m.cache.lines = m.renderSections(width)
		m.cache.dirty = false
		return m.renderFromCache()
	}

	// Two-pass rendering: probe without scrollbar, re-render narrower if overflowing.
	lines := m.renderSections(contentWidthNoScroll)
	needsScrollbar := len(lines) > m.height
	if needsScrollbar {
		lines = m.renderSections(m.contentWidth(true))
	}

	m.cache.store(lines, contentWidthNoScroll, needsScrollbar)
	return m.renderFromCache()
}

func (m *model) renderFromCache() string {
	regionWidth := m.contentWidth(m.cache.needsScrollbar)
	if m.cache.needsScrollbar {
		regionWidth += m.layoutCfg.ScrollbarGap + scrollbar.Width
	}

	m.scrollview.SetSize(regionWidth, m.height)
	m.scrollview.SetContent(m.cache.lines, len(m.cache.lines))
	return m.scrollview.View()
}

// renderSections renders all sidebar sections and returns them as lines.
func (m *model) renderSections(contentWidth int) []string {
	var lines []string
	const tabHeaderLines = 2 // tab title + TabStyle top padding

	appendSection := func(section string) int {
		if section == "" {
			return len(lines)
		}
		if len(lines) > 0 {
			for range m.sectionGap {
				lines = append(lines, "")
			}
		}
		start := len(lines)
		lines = append(lines, strings.Split(section, "\n")...)
		return start
	}

	appendSection(m.sessionInfo(contentWidth))

	m.usage.resetClickZone()
	if !m.sectionVisibility.HideUsage {
		sectionStart := appendSection(m.usage.renderSection(m.stream.activeSessionID(), contentWidth))
		m.usage.setClickZone(sectionStart+tabHeaderLines, len(lines))
	}

	appendSection(m.queueSection(contentWidth))

	agentSectionStart := len(lines)
	if m.sectionVisibility.HideAgents {
		m.agents.clearLineOwners()
	} else {
		agentSectionStart = appendSection(m.agents.renderSection(contentWidth, m.stream.workingAgent, m.spinner.RawFrame(), &m.transfer))
	}
	m.agents.buildClickZones(agentSectionStart)

	if !m.sectionVisibility.HideTools {
		appendSection(m.toolsetInfo(contentWidth))
	}

	if !m.sectionVisibility.HideTodos {
		m.todoComp.SetSize(contentWidth)
		appendSection(m.todoComp.Render())
	}

	m.plans.clearClickZones()
	if m.sectionVisibility.ShowPlans {
		section, zones := m.plans.renderSection(contentWidth)
		start := appendSection(section)
		m.plans.setClickZones(start, zones)
	}

	return lines
}

func (m *model) sessionInfo(contentWidth int) string {
	lines := []string{m.title.renderLine(m.starIndicator(), m.spinner.View())}
	if wd := m.workingDirLine(); wd != "" {
		lines = append(lines, "", wd)
	}
	return tab.Render("Session", strings.Join(lines, "\n"), contentWidth)
}

func (m *model) queueSection(contentWidth int) string {
	if len(m.queuedMessages) == 0 {
		return ""
	}

	maxMsgWidth := contentWidth - treePrefixWidth
	var lines []string

	for i, msg := range m.queuedMessages {
		prefix := styles.MutedStyle.Render("├ ")
		if i == len(m.queuedMessages)-1 {
			prefix = styles.MutedStyle.Render("└ ")
		}
		lines = append(lines, prefix+toolcommon.TruncateText(msg, maxMsgWidth))
	}
	lines = append(lines, styles.MutedStyle.Render("  Ctrl+X to clear"))

	return tab.Render(fmt.Sprintf("Queue (%d)", len(m.queuedMessages)), strings.Join(lines, "\n"), contentWidth)
}

func (m *model) toolsetInfo(contentWidth int) string {
	var lines []string

	if toolsStatus := m.renderToolsStatus(); toolsStatus != "" {
		lines = append(lines, toolsStatus)
	}
	if m.availableSkills > 0 {
		lines = append(lines, m.renderSkillsStatus())
	}

	toggles := []struct {
		enabled  bool
		label    string
		shortcut string
	}{
		{m.sessionState.YoloMode(), "YOLO mode enabled", "^y"},
		{m.sessionState.HideToolResults(), "Tool output hidden", "^o"},
		{m.sessionState.SplitDiffView(), "Split Diff View", "/split-diff"},
	}
	for _, toggle := range toggles {
		if toggle.enabled {
			lines = append(lines, m.renderToggleIndicator(toggle.label, toggle.shortcut, contentWidth))
		}
	}

	if working := m.rag.workingIndicator(); working != "" {
		lines = append(lines, working)
	}

	return tab.Render("Tools", lipgloss.JoinVertical(lipgloss.Top, lines...), contentWidth)
}

func (m *model) renderToolsStatus() string {
	if m.toolsLoading {
		if m.availableTools > 0 {
			return m.spinner.View() + styles.TabPrimaryStyle.Render(fmt.Sprintf(" %d tools available…", m.availableTools))
		}
		return m.spinner.View() + styles.TabPrimaryStyle.Render(" Loading tools…")
	}
	if m.availableTools > 0 {
		return styles.TabAccentStyle.Render("█") + styles.TabPrimaryStyle.Render(fmt.Sprintf(" %d tools available", m.availableTools))
	}
	return ""
}

func (m *model) renderSkillsStatus() string {
	label := "skills available"
	if m.availableSkills == 1 {
		label = "skill available"
	}
	return styles.TabAccentStyle.Render("█") + styles.TabPrimaryStyle.Render(fmt.Sprintf(" %d %s", m.availableSkills, label))
}

func (m *model) renderToggleIndicator(label, shortcut string, contentWidth int) string {
	indicator := styles.TabAccentStyle.Render("✓") + styles.TabPrimaryStyle.Render(" "+label)
	shortcutStyled := lipgloss.PlaceHorizontal(contentWidth-lipgloss.Width(indicator), lipgloss.Right, styles.MutedStyle.Render(shortcut))
	return indicator + shortcutStyled
}
