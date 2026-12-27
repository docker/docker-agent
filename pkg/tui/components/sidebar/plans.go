package sidebar

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/docker/docker-agent/pkg/plans"
	"github.com/docker/docker-agent/pkg/tui/components/notification"
	"github.com/docker/docker-agent/pkg/tui/components/tab"
	"github.com/docker/docker-agent/pkg/tui/components/toolcommon"
	"github.com/docker/docker-agent/pkg/tui/core"
	"github.com/docker/docker-agent/pkg/tui/messages"
	"github.com/docker/docker-agent/pkg/tui/styles"
)

const recentPlanLimit = 5

type planClickZone struct {
	kind ClickResult
	name string
}

// planState owns the sidebar's plans data, sorted recent slice, and click zones.
type planState struct {
	data       messages.PlanSidebarDataMsg
	recent     []plans.Plan
	clickZones map[int]planClickZone
}

func (p *planState) setData(data messages.PlanSidebarDataMsg) {
	p.data = data
	p.recent = slices.Clone(data.Result.Plans)
	slices.SortFunc(p.recent, func(a, b plans.Plan) int {
		if order := b.UpdatedAt.Compare(a.UpdatedAt); order != 0 {
			return order
		}
		return cmp.Compare(a.Name, b.Name)
	})
	p.recent = p.recent[:min(len(p.recent), recentPlanLimit)]
}

func (p *planState) edit(name, tabID string) tea.Cmd {
	for _, pl := range p.recent {
		if pl.Name == name && pl.Version != nil {
			return core.CmdHandler(messages.EditSidebarPlanMsg{
				TabID: tabID, Ref: plans.SharedRef(pl.Name), ExpectedVersion: *pl.Version,
			})
		}
	}
	return notification.WarningCmd("Plan is no longer available for editing. Refresh plans and retry.")
}

func (p *planState) renderSection(width int) (string, []planClickZone) {
	var lines []string
	var zones []planClickZone
	add := func(text string, zone planClickZone) {
		text = strings.Join(strings.Fields(text), " ")
		lines = append(lines, toolcommon.TruncateText(text, max(1, width)))
		zones = append(zones, zone)
	}
	switch {
	case p.data.Err != nil:
		label := "Plans unavailable; refresh to retry"
		if len(p.recent) > 0 {
			label = "Plans unavailable; showing stale data"
		}
		add(styles.MutedStyle.Render(label), planClickZone{})
	case p.data.Loading:
		add(styles.MutedStyle.Render("Loading plans"), planClickZone{})
	case len(p.recent) == 0:
		add(styles.MutedStyle.Render("No plans"), planClickZone{})
	}
	if len(p.data.Result.Warnings) > 0 {
		add(styles.MutedStyle.Render(fmt.Sprintf("%d plan(s) could not be read", len(p.data.Result.Warnings))), planClickZone{})
	}
	for _, pl := range p.recent {
		zone := planClickZone{kind: ClickPlan, name: pl.Name}
		add(styles.BaseStyle.Render(pl.Name), zone)
		if pl.Title != "" {
			add(styles.MutedStyle.Render(pl.Title), zone)
		}
		if pl.Status != "" {
			add(styles.MutedStyle.Render(pl.Status), zone)
		}
	}
	add(styles.MutedStyle.Render(fmt.Sprintf("All plans (%d)", len(p.data.Result.Plans))), planClickZone{kind: ClickPlanBrowser})
	add(styles.MutedStyle.Render("Refresh plans"), planClickZone{kind: ClickPlanRefresh})
	return tab.Render("Plans", strings.Join(lines, "\n"), width), zones
}

func (p *planState) setClickZones(sectionStart int, zones []planClickZone) {
	const tabHeaderLines = 2 // tab title + TabStyle top padding
	p.clickZones = make(map[int]planClickZone)
	for i, zone := range zones {
		if zone.kind != ClickNone {
			p.clickZones[sectionStart+tabHeaderLines+i] = zone
		}
	}
}

func (p *planState) clearClickZones() {
	p.clickZones = nil
}

func (p *planState) hitTest(contentY int) (planClickZone, bool) {
	zone, ok := p.clickZones[contentY]
	return zone, ok
}

func (p *planState) summary(showPlans bool) string {
	if !showPlans {
		return ""
	}
	label := fmt.Sprintf("Plans (%d) - open /plans", len(p.data.Result.Plans))
	switch {
	case p.data.Err != nil:
		label = "Plans unavailable - open /plans"
	case p.data.Loading:
		label = "Loading plans - open /plans"
	case len(p.data.Result.Warnings) > 0:
		label += " (warnings)"
	}
	return styles.MutedStyle.Render(label)
}
