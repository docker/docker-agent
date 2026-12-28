package sidebar

import "charm.land/lipgloss/v2"

// ClickResult indicates what was clicked in the sidebar.
type ClickResult int

const (
	ClickNone ClickResult = iota
	ClickPlan
	ClickPlanBrowser
	ClickPlanRefresh
	ClickStar
	ClickTitle        // Click on the title area (use double-click to edit)
	ClickWorkingDir   // Click on the working directory line
	ClickAgent        // Click on an agent name in the sidebar
	ClickUsageContext // Click on the token/context part of the usage reading (glyph, tokens, context %/compacting, ⚠ capped)
	ClickUsage        // Click on the cost part of the usage reading, or a budget line
)

// HandleClick checks if a click hit any interactive sidebar element.
// x and y are coordinates relative to the sidebar's top-left corner.
func (m *model) HandleClick(x, y int) bool {
	result, _ := m.HandleClickType(x, y)
	return result != ClickNone
}

// HandleClickType returns what was clicked (see ClickResult).
// For ClickAgent or ClickPlan, the second return value is the canonical name.
func (m *model) HandleClickType(x, y int) (ClickResult, string) {
	adjustedX := x - m.layoutCfg.PaddingLeft
	if adjustedX < 0 {
		return ClickNone, ""
	}

	if m.mode == ModeCollapsed {
		return m.handleCollapsedClick(adjustedX, y)
	}
	return m.handleVerticalClick(adjustedX, y)
}

func (m *model) handleCollapsedClick(adjustedX, y int) (ClickResult, string) {
	titleLines := m.titleLineCount()

	if y >= 0 && y < titleLines {
		if y == 0 && m.sessionHasContent && adjustedX <= starClickWidth {
			return ClickStar, ""
		}
		if m.title.canStartEdit() {
			return ClickTitle, ""
		}
	}

	vm := m.computeCollapsedViewModel(m.contentWidth(false))
	if vm.PlansSummary != "" && adjustedX < vm.ContentWidth {
		start := vm.LineCount() - 1 - linesNeeded(lipgloss.Width(vm.PlansSummary), vm.ContentWidth)
		if y >= start && y < vm.LineCount()-1 {
			return ClickPlanBrowser, ""
		}
	}

	wdStartY := vm.titleSectionLines()
	wdLines := linesNeeded(lipgloss.Width(vm.WorkingDir), vm.ContentWidth)

	if vm.UsageSummary != "" {
		usageWidth := lipgloss.Width(vm.UsageSummary)
		if vm.WorkingDir != "" && vm.WdAndUsageOnOneLine {
			if y == wdStartY && adjustedX >= vm.ContentWidth-usageWidth {
				return m.usage.clickSegment(adjustedX - (vm.ContentWidth - usageWidth)), ""
			}
		} else {
			usageStartY := wdStartY
			if vm.WorkingDir != "" {
				usageStartY += wdLines
			}
			if y >= usageStartY && y < usageStartY+linesNeeded(usageWidth, vm.ContentWidth) {
				offset := (y-usageStartY)*vm.ContentWidth + adjustedX
				return m.usage.clickSegment(offset), ""
			}
		}
	}

	if m.workingDirectory != "" && !m.sectionVisibility.HideSessionPath && y >= wdStartY && y < wdStartY+wdLines {
		return ClickWorkingDir, ""
	}

	return ClickNone, ""
}

func (m *model) handleVerticalClick(adjustedX, y int) (ClickResult, string) {
	contentY := y + m.scrollview.ScrollOffset()
	titleLines := m.titleLineCount()

	// The scrollbar and its gap are not content: clicks there belong to scrollview.
	if m.cache.needsScrollbar && adjustedX >= m.contentWidth(true) {
		return ClickNone, ""
	}

	if contentY >= verticalStarY && contentY < verticalStarY+titleLines {
		if contentY == verticalStarY && m.sessionHasContent && adjustedX <= starClickWidth {
			return ClickStar, ""
		}
		if m.title.canStartEdit() {
			return ClickTitle, ""
		}
	}

	if m.workingDirectory != "" && !m.sectionVisibility.HideSessionPath && contentY == verticalStarY+titleLines+1 {
		return ClickWorkingDir, ""
	}

	if result, ok := m.usage.hitTest(contentY, adjustedX); ok {
		return result, ""
	}
	if agentName, ok := m.agents.hitTest(contentY); ok {
		return ClickAgent, agentName
	}
	if m.sectionVisibility.ShowPlans {
		if zone, ok := m.plans.hitTest(contentY); ok {
			return zone.kind, zone.name
		}
	}

	return ClickNone, ""
}
