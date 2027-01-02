package dialog

import (
	"fmt"
	"math"
	"strings"

	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/docker/docker-agent/pkg/tui/components/scrollview"
	"github.com/docker/docker-agent/pkg/tui/components/toolcommon"
	"github.com/docker/docker-agent/pkg/tui/core"
	"github.com/docker/docker-agent/pkg/tui/core/layout"
	"github.com/docker/docker-agent/pkg/tui/messages"
	"github.com/docker/docker-agent/pkg/tui/styles"
	"github.com/docker/docker-agent/pkg/userconfig"
)

const (
	settingsWidthPercent  = 95
	settingsMinWidth      = 60
	settingsMaxWidth      = 128
	settingsMaxHeight     = 35
	settingsControlsWidth = 72
	settingsPreviewGap    = 3
	previewMaxWidth       = 44
	previewMinWidth       = 24
)

const (
	tabAppearance = iota
	tabBehavior
	tabNotifications
	tabCount
)

var settingsTabLabels = [tabCount]string{"Appearance", "Behavior", "Notifications"}

var visibleRepliesOptions = []messages.VisibleReplies{
	messages.VisibleRepliesLatest, messages.VisibleRepliesThree, messages.VisibleRepliesFive, messages.VisibleRepliesAll,
}

var visibleRepliesLabels = map[messages.VisibleReplies]string{
	messages.VisibleRepliesLatest: "Latest only",
	messages.VisibleRepliesThree:  "Last 3",
	messages.VisibleRepliesFive:   "Last 5",
	messages.VisibleRepliesAll:    "All",
}

const (
	rowTheme = iota
	rowFadeScrollEdges
	rowPosition
	rowSpacing
	rowInfoMode
	rowSessionPath
	rowUsage
	rowAgents
	rowActiveAgents
	rowTools
	rowPlans
	rowTodos
	rowSplitDiff
	rowExpandThinking
	rowHideToolResults
	rowRenderImages
	rowShowBanner
	rowHideSingleTab
	rowTopMargin
	rowStickyUserMessage
	rowShowLinkURLs
	appearanceRowCount
)

const (
	rowSendMode = iota
	rowYOLO
	rowRestoreTabs
	rowSnapshot
	rowKeepAwake
	rowCacheStablePrompts
	rowBackgroundCompaction
	rowBackgroundCompactionThreshold
	rowLean
	rowCompactWorkLog
	rowVisibleReplies
	rowTabTitleLength
	rowInterruptConfirmation
	behaviorRowCount
)

const (
	rowSound = iota
	rowSoundThreshold
	rowWarnOnCacheMiss
	notificationsRowCount
)

var sidebarPositions = []messages.SidebarPosition{
	messages.SidebarRight, messages.SidebarLeft, messages.SidebarTop, messages.SidebarBottom,
}

var positionLabels = map[messages.SidebarPosition]string{
	messages.SidebarRight: "Right", messages.SidebarLeft: "Left",
	messages.SidebarTop: "Top", messages.SidebarBottom: "Bottom",
}

var sectionSpacings = []messages.SectionSpacing{
	messages.SpacingCompact, messages.SpacingNormal, messages.SpacingRelaxed,
}

var spacingLabels = map[messages.SectionSpacing]string{
	messages.SpacingCompact: "Compact", messages.SpacingNormal: "Normal", messages.SpacingRelaxed: "Relaxed",
}

var sidebarInfoModes = []messages.SidebarInfoMode{
	messages.InfoModeCompact, messages.InfoModeDetailed,
}

var infoModeLabels = map[messages.SidebarInfoMode]string{
	messages.InfoModeCompact: "Compact", messages.InfoModeDetailed: "Detailed",
}

var sendModes = []messages.SendMode{messages.SendModeSteer, messages.SendModeQueue}

type sendModeOption struct {
	mode  messages.SendMode
	label string
	desc  string
}

var sendModeOptions = []sendModeOption{
	{messages.SendModeSteer, "Steer", "send to the working agent mid-turn"},
	{messages.SendModeQueue, "Queue", "hold until the current turn ends"},
}

var interruptConfirmationModes = []messages.InterruptMode{
	messages.InterruptModeAlways, messages.InterruptModeDoubleTap, messages.InterruptModeNone,
}

var interruptConfirmationLabels = map[messages.InterruptMode]string{
	messages.InterruptModeAlways:    "Always (confirm dialog)",
	messages.InterruptModeDoubleTap: "Double-tap (press Esc twice)",
	messages.InterruptModeNone:      "None (immediate)",
}

type settingsDialog struct {
	BaseDialog

	original           messages.Preferences
	current            messages.Preferences
	showVisuals        bool
	tab                int
	selected           [tabCount]int
	confirmYOLO        bool
	preserveBodyScroll bool
	body               *scrollview.Model
	tabSpans           [tabCount][2]int
	// rowSpans and bodyOrigin/bodySize are the last rendered body geometry:
	// row line spans in body coordinates, and the body's top-left and size
	// relative to the dialog's top-left. Pointer hit tests read them.
	rowSpans   map[int][2]int
	bodyOrigin [2]int
	bodySize   [2]int
}

func NewSettingsDialog(preferences messages.Preferences, showVisuals bool) Dialog {
	preferences.Layout.SidebarPosition = messages.ParseSidebarPosition(string(preferences.Layout.SidebarPosition))
	preferences.Layout.SectionSpacing = messages.ParseSectionSpacing(string(preferences.Layout.SectionSpacing))
	preferences.Layout.SidebarInfoMode = messages.ParseSidebarInfoMode(string(preferences.Layout.SidebarInfoMode))
	preferences.SendMode = messages.ParseSendMode(string(preferences.SendMode))
	if preferences.TabTitleMaxLength <= 0 {
		preferences.TabTitleMaxLength = 20
	}
	if preferences.BackgroundCompactionThreshold <= 0 || preferences.BackgroundCompactionThreshold > 99 {
		preferences.BackgroundCompactionThreshold = userconfig.DefaultBackgroundCompactionThreshold
	}
	if preferences.SoundThreshold <= 0 {
		preferences.SoundThreshold = 10
	}
	if preferences.InterruptConfirmation == "" {
		preferences.InterruptConfirmation = messages.InterruptModeAlways
	}
	return &settingsDialog{
		original: preferences, current: preferences, showVisuals: showVisuals,
		body: scrollview.New(scrollview.WithKeyMap(nil), scrollview.WithReserveScrollbarSpace(true)),
	}
}

func (d *settingsDialog) Init() tea.Cmd { return nil }

func (d *settingsDialog) Update(msg tea.Msg) (layout.Model, tea.Cmd) {
	if handled, cmd := d.body.Update(msg); handled {
		d.preserveBodyScroll = true
		return d, cmd
	}
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		d.preserveBodyScroll = false
		cmd := d.SetSize(msg.Width, msg.Height)
		return d, cmd
	case tea.MouseClickMsg:
		if msg.Button == tea.MouseLeft {
			row, col := d.Position()
			if msg.Y == row+d.TitleZoneHeight() {
				for tab, span := range d.tabSpans {
					if msg.X >= col+3+span[0] && msg.X < col+3+span[1] {
						d.preserveBodyScroll = false
						d.tab = tab
						d.confirmYOLO = false
						break
					}
				}
			}
			if target, ok := d.bodyRowAt(msg.X-col, msg.Y-row); ok {
				cmd := d.clickRow(target)
				return d, cmd
			}
		}
	case tea.KeyPressMsg:
		if cmd := HandleQuit(msg); cmd != nil {
			return d, cmd
		}
		oldTab, oldSelected, manualScroll := d.tab, d.selected[d.tab], d.preserveBodyScroll
		d.preserveBodyScroll = false
		before := d.body.ScrollOffset()
		cmd := d.handleKey(msg)
		// Keys return the viewport to the selected row, including value keys
		// after a manual scroll. Reconcile now so that snap reveals the
		// scrollbar like other keyboard scrolling.
		if manualScroll || d.tab != oldTab || d.selected[d.tab] != oldSelected {
			d.View()
			if d.body.ScrollOffset() != before {
				cmd = tea.Batch(cmd, d.body.RevealScrollbar())
			}
		}
		return d, cmd
	}
	return d, nil
}

// bodyRowAt maps a dialog-relative pointer position to the row rendered there,
// using the body's on-screen origin and its current scroll offset.
func (d *settingsDialog) bodyRowAt(x, y int) (int, bool) {
	left, top := d.bodyOrigin[0], d.bodyOrigin[1]
	if x < left || x >= left+d.bodySize[0] || y < top || y >= top+d.bodySize[1] {
		return 0, false
	}
	line := d.body.ScrollOffset() + y - top
	for row, span := range d.rowSpans {
		if line >= span[0] && line < span[1] {
			return row, true
		}
	}
	return 0, false
}

// clickRow handles a left click on a body row. Only the compact work log and
// visible replies rows are clickable; other rows keep their keyboard-only controls. The click selects
// the row and runs the same change as Left/Right/Space, so the live preview
// and the Enter/Esc save and restore paths are shared.
func (d *settingsDialog) clickRow(row int) tea.Cmd {
	clickable := d.tab == tabBehavior && (row == rowCompactWorkLog || row == rowVisibleReplies)
	if !clickable || !d.selectable(d.tab, row) {
		return nil
	}
	d.confirmYOLO = false
	d.selected[d.tab] = row
	return d.changeValue(1)
}

func (d *settingsDialog) rowCount() int {
	switch d.tab {
	case tabBehavior:
		return behaviorRowCount
	case tabNotifications:
		return notificationsRowCount
	default:
		return appearanceRowCount
	}
}

func (d *settingsDialog) selectable(tab, row int) bool {
	if tab == tabAppearance && !d.showVisuals && row >= rowPosition && row <= rowTodos {
		return false
	}
	if tab == tabAppearance && row == rowActiveAgents && d.current.Layout.HideAgents {
		return false
	}
	if tab == tabNotifications && row == rowSoundThreshold && !d.current.Sound {
		return false
	}
	return true
}

func (d *settingsDialog) moveSelection(delta int) {
	for next := d.selected[d.tab] + delta; next >= 0 && next < d.rowCount(); next += delta {
		if d.selectable(d.tab, next) {
			d.selected[d.tab] = next
			return
		}
	}
}

var settingsKeys = struct {
	Close, NextTab, PreviousTab, Up, Down, Home, End, Left, Right, Enter key.Binding
}{
	key.NewBinding(key.WithKeys("esc", "q")),
	key.NewBinding(key.WithKeys("tab")),
	key.NewBinding(key.WithKeys("shift+tab")),
	key.NewBinding(key.WithKeys("up", "k", "ctrl+k")),
	key.NewBinding(key.WithKeys("down", "j", "ctrl+j")),
	key.NewBinding(key.WithKeys("home", "g")),
	key.NewBinding(key.WithKeys("end", "G")),
	key.NewBinding(key.WithKeys("left", "h")),
	key.NewBinding(key.WithKeys("right", "l", "space")),
	key.NewBinding(key.WithKeys("enter")),
}

func (d *settingsDialog) handleKey(msg tea.KeyPressMsg) tea.Cmd {
	switch {
	case key.Matches(msg, settingsKeys.Close):
		return d.cancel()
	case key.Matches(msg, settingsKeys.NextTab):
		d.confirmYOLO = false
		d.tab = (d.tab + 1) % tabCount
	case key.Matches(msg, settingsKeys.PreviousTab):
		d.confirmYOLO = false
		d.tab = (d.tab + tabCount - 1) % tabCount
	case key.Matches(msg, settingsKeys.Up):
		d.confirmYOLO = false
		d.moveSelection(-1)
	case key.Matches(msg, settingsKeys.Down):
		d.confirmYOLO = false
		d.moveSelection(1)
	case key.Matches(msg, settingsKeys.Home):
		d.selected[d.tab] = 0
	case key.Matches(msg, settingsKeys.End):
		d.selected[d.tab] = d.rowCount() - 1
		if !d.selectable(d.tab, d.selected[d.tab]) {
			d.moveSelection(-1)
		}
	case key.Matches(msg, settingsKeys.Left):
		return d.changeValue(-1)
	case key.Matches(msg, settingsKeys.Right):
		return d.changeValue(1)
	case key.Matches(msg, settingsKeys.Enter):
		if d.tab == tabAppearance && d.selected[d.tab] == rowTheme {
			return core.CmdHandler(messages.OpenThemePickerMsg{})
		}
		if d.tab == tabBehavior && d.selected[d.tab] == rowYOLO && !d.current.YOLO {
			return d.changeValue(1)
		}
		return d.apply()
	}
	return nil
}

func (d *settingsDialog) changeValue(delta int) tea.Cmd {
	switch d.tab {
	case tabAppearance:
		switch d.selected[d.tab] {
		case rowTheme:
			if delta > 0 {
				return core.CmdHandler(messages.OpenThemePickerMsg{})
			}
		case rowFadeScrollEdges:
			d.current.FadeScrollEdges = !d.current.FadeScrollEdges
		case rowPosition:
			d.current.Layout.SidebarPosition = cycleValue(sidebarPositions, d.current.Layout.SidebarPosition, delta)
		case rowSpacing:
			d.current.Layout.SectionSpacing = cycleValue(sectionSpacings, d.current.Layout.SectionSpacing, delta)
		case rowInfoMode:
			d.current.Layout.SidebarInfoMode = cycleValue(sidebarInfoModes, d.current.Layout.SidebarInfoMode, delta)
		case rowSessionPath:
			d.current.Layout.HideSessionPath = !d.current.Layout.HideSessionPath
		case rowUsage:
			d.current.Layout.HideUsage = !d.current.Layout.HideUsage
		case rowAgents:
			d.current.Layout.HideAgents = !d.current.Layout.HideAgents
		case rowActiveAgents:
			if !d.current.Layout.HideAgents {
				d.current.Layout.ActiveAgentsOnly = !d.current.Layout.ActiveAgentsOnly
			}
		case rowTools:
			d.current.Layout.HideTools = !d.current.Layout.HideTools
		case rowPlans:
			d.current.Layout.ShowPlans = !d.current.Layout.ShowPlans
		case rowTodos:
			d.current.Layout.HideTodos = !d.current.Layout.HideTodos
		case rowSplitDiff:
			d.current.SplitDiffView = !d.current.SplitDiffView
		case rowExpandThinking:
			d.current.ExpandThinking = !d.current.ExpandThinking
		case rowHideToolResults:
			d.current.HideToolResults = !d.current.HideToolResults
		case rowStickyUserMessage:
			d.current.StickyUserMessage = !d.current.StickyUserMessage
		case rowShowLinkURLs:
			d.current.ShowLinkURLs = !d.current.ShowLinkURLs
		case rowRenderImages:
			d.current.RenderImages = !d.current.RenderImages
		case rowShowBanner:
			d.current.ShowBanner = !d.current.ShowBanner
		case rowHideSingleTab:
			d.current.HideSingleTab = !d.current.HideSingleTab
		case rowTopMargin:
			d.current.TopMargin = !d.current.TopMargin
		}
		if d.selected[d.tab] >= rowPosition && d.selected[d.tab] <= rowTodos {
			return core.CmdHandler(messages.PreviewLayoutMsg{Layout: d.current.Layout})
		}
	case tabBehavior:
		switch d.selected[d.tab] {
		case rowSendMode:
			d.current.SendMode = cycleValue(sendModes, d.current.SendMode, delta)
		case rowYOLO:
			switch {
			case d.current.YOLO:
				d.current.YOLO = false
				d.confirmYOLO = false
			case d.confirmYOLO:
				d.current.YOLO = true
				d.confirmYOLO = false
			default:
				d.confirmYOLO = true
			}
		case rowRestoreTabs:
			d.current.RestoreTabs = !d.current.RestoreTabs
		case rowKeepAwake:
			d.current.KeepAwake = !d.current.KeepAwake
		case rowSnapshot:
			d.current.Snapshot = !d.current.Snapshot
		case rowBackgroundCompaction:
			d.current.BackgroundCompaction = !d.current.BackgroundCompaction
		case rowBackgroundCompactionThreshold:
			d.current.BackgroundCompactionThreshold = stepValue(d.current.BackgroundCompactionThreshold, delta, 1, 1, 99)
		case rowCacheStablePrompts:
			d.current.CacheStablePrompts = !d.current.CacheStablePrompts
		case rowLean:
			d.current.Lean = !d.current.Lean
		case rowCompactWorkLog:
			d.current.CompactWorkLog = !d.current.CompactWorkLog
		case rowVisibleReplies:
			d.current.VisibleReplies = cycleValue(visibleRepliesOptions, messages.ParseVisibleReplies(string(d.current.VisibleReplies)), delta)
			return core.CmdHandler(messages.PreviewVisibleRepliesMsg{Policy: d.current.VisibleReplies})
		case rowTabTitleLength:
			d.current.TabTitleMaxLength = stepValue(d.current.TabTitleMaxLength, delta, 1, 5, 100)
		case rowInterruptConfirmation:
			d.current.InterruptConfirmation = cycleValue(interruptConfirmationModes, d.current.InterruptConfirmation, delta)
		}
	case tabNotifications:
		switch d.selected[d.tab] {
		case rowSound:
			d.current.Sound = !d.current.Sound
			if !d.current.Sound && d.selected[d.tab] == rowSoundThreshold {
				d.selected[d.tab] = rowSound
			}
		case rowSoundThreshold:
			if d.current.Sound {
				d.current.SoundThreshold = stepValue(d.current.SoundThreshold, delta, 1, 1, 300)
			}
		case rowWarnOnCacheMiss:
			d.current.WarnOnCacheMiss = !d.current.WarnOnCacheMiss
		}
	}
	return nil
}

func cycleValue[T comparable](values []T, current T, delta int) T {
	idx := 0
	for i, v := range values {
		if v == current {
			idx = i
			break
		}
	}
	idx = (idx + delta + len(values)) % len(values)
	return values[idx]
}

func stepValue(current, delta, step, minimum, maximum int) int {
	return max(minimum, min(maximum, current+delta*step))
}

func (d *settingsDialog) apply() tea.Cmd {
	if d.current == d.original {
		return closeDialogCmd()
	}
	return tea.Sequence(closeDialogCmd(), core.CmdHandler(messages.ApplySettingsMsg{Preferences: d.current}))
}

func (d *settingsDialog) cancel() tea.Cmd {
	if d.current.Layout == d.original.Layout && d.current.VisibleReplies == d.original.VisibleReplies {
		return closeDialogCmd()
	}
	return tea.Sequence(closeDialogCmd(), core.CmdHandler(messages.CancelLayoutPreviewMsg{
		Original:               d.original.Layout,
		OriginalVisibleReplies: d.original.VisibleReplies,
	}))
}

func (d *settingsDialog) Position() (row, col int) { return d.CenterDialog(d.View()) }

// TitleZoneHeight keeps the category tabs outside the draggable header.
func (d *settingsDialog) TitleZoneHeight() int { return 3 }

func (d *settingsDialog) View() string {
	width := min(d.ComputeDialogWidth(settingsWidthPercent, settingsMinWidth, settingsMaxWidth), max(8, d.Width()))
	frame := styles.DialogStyle.Padding(0, 2).Width(width)
	inner := max(1, width-frame.GetHorizontalFrameSize())
	height := min(d.Height(), settingsMaxHeight)
	if d.Height() >= 28 {
		height = min(d.Height()-2, settingsMaxHeight)
	}
	header := NewContent(inner).AddTitle("Settings").AddSpace().AddContent(d.renderTabBar(inner)).AddSpace().Build()
	footer := d.renderFooter(inner, max(2, height-frame.GetVerticalFrameSize()-lipgloss.Height(header)-3))
	bodyHeight := max(1, height-frame.GetVerticalFrameSize()-lipgloss.Height(header)-lipgloss.Height(footer))
	controlsWidth := min(inner, settingsControlsWidth)
	d.body.SetSize(controlsWidth, bodyHeight)
	body := d.renderBody(d.body.ContentWidth())
	d.body.SetContent(body.lines, len(body.lines))
	d.body.SetScrollOffset(d.body.ScrollOffset())
	if !d.preserveBodyScroll {
		if d.selected[d.tab] == 0 && body.selectedEnd < d.body.VisibleHeight() {
			d.body.EnsureRangeVisible(0, body.selectedEnd)
		} else {
			d.body.EnsureRangeVisible(body.selectedStart, body.selectedEnd)
		}
	}

	d.rowSpans = body.rowSpans                     //rubocop:disable Lint/TUIViewPurity // click-zone cache for mouse hit-testing, written during render
	d.bodySize = [2]int{controlsWidth, bodyHeight} //rubocop:disable Lint/TUIViewPurity // paired with the click-zone cache above

	var preview string
	if d.showVisuals && d.tab == tabAppearance && inner >= settingsControlsWidth+settingsPreviewGap+previewMaxWidth {
		if candidate := d.renderPreview(); lipgloss.Height(candidate) <= bodyHeight {
			preview = candidate
		}
	}
	var bodyInset int
	render := func() string {
		bodyView := lipgloss.NewStyle().Height(bodyHeight).Render(d.body.View())
		if preview != "" {
			bodyView = lipgloss.JoinHorizontal(lipgloss.Top, bodyView, strings.Repeat(" ", settingsPreviewGap), preview)
		}
		bodyInset = centeredOffset(inner, lipgloss.Width(bodyView))
		bodyView = lipgloss.PlaceHorizontal(inner, lipgloss.Center, bodyView)
		return frame.Render(lipgloss.JoinVertical(lipgloss.Left, header, bodyView, footer))
	}
	view := render()
	row, col := d.CenterDialog(view)
	d.bodyOrigin = [2]int{ //rubocop:disable Lint/TUIViewPurity // click-zone cache for mouse hit-testing, written during render
		frame.GetBorderLeftSize() + frame.GetPaddingLeft() + bodyInset,
		frame.GetBorderTopSize() + frame.GetPaddingTop() + lipgloss.Height(header),
	}
	if d.body.SetPositionAndReconcileScrollbar(col+d.bodyOrigin[0], row+d.bodyOrigin[1]) {
		view = render()
	}
	return view
}

func (d *settingsDialog) renderTabBar(width int) string {
	labels, separator := settingsTabLabels, "  ·  "
	if lipgloss.Width(strings.Join(labels[:], separator))+2*tabCount > width {
		labels, separator = [tabCount]string{"App", "Beh", "Notif"}, " · "
	} else {
		for i := range labels {
			labels[i] = " " + labels[i] + " "
		}
	}
	barWidth := lipgloss.Width(strings.Join(labels[:], separator))
	x := max(0, (width-barWidth)/2)
	tabs := make([]string, 0, tabCount)
	for i, label := range labels {
		style := styles.MutedStyle
		if i == d.tab {
			style = styles.PaletteSelectedActionStyle
		}
		d.tabSpans[i] = [2]int{x, min(width, x+lipgloss.Width(label))}
		x += lipgloss.Width(label) + lipgloss.Width(separator)
		tabs = append(tabs, style.Render(label))
	}
	return lipgloss.PlaceHorizontal(width, lipgloss.Center, ansi.Truncate(strings.Join(tabs, separator), width, "…"))
}

type settingsContent struct {
	width                      int
	lines                      []string
	groupBreaks                []int
	selectedStart, selectedEnd int
	rowSpans                   map[int][2]int
}

func (c *settingsContent) addRow(row, selected int, value string) {
	start := len(c.lines)
	if row == selected {
		value = styles.PaletteSelectedActionStyle.Width(c.width).Render(ansi.Strip(value))
	}
	c.lines = append(c.lines, strings.Split(value, "\n")...)
	if c.rowSpans == nil {
		c.rowSpans = make(map[int][2]int)
	}
	c.rowSpans[row] = [2]int{start, len(c.lines)}
	if row == selected {
		c.selectedStart, c.selectedEnd = start, len(c.lines)-1
	}
}

func (c *settingsContent) addGroup(label string, width int) {
	if len(c.lines) > 0 {
		c.groupBreaks = append(c.groupBreaks, len(c.lines))
		c.lines = append(c.lines, "")
	}
	c.lines = append(c.lines, ansi.Truncate(RenderGroupSeparator(label, width), width, "…"))
}

// expandGroupSpacing widens every group break from one blank line to two when
// the relaxed layout fits in the viewport, avoiding a second lipgloss render.
func (c *settingsContent) expandGroupSpacing() {
	if len(c.groupBreaks) == 0 {
		return
	}
	expanded := make([]string, 0, len(c.lines)+len(c.groupBreaks))
	breakIdx := 0
	for i, line := range c.lines {
		if breakIdx < len(c.groupBreaks) && i == c.groupBreaks[breakIdx] {
			expanded = append(expanded, "")
			breakIdx++
		}
		expanded = append(expanded, line)
	}
	c.lines = expanded

	shift := func(idx int) int {
		n := 0
		for _, b := range c.groupBreaks {
			if b >= idx {
				break
			}
			n++
		}
		return idx + n
	}
	for row, span := range c.rowSpans {
		offset := shift(span[0]) - span[0]
		c.rowSpans[row] = [2]int{span[0] + offset, span[1] + offset}
	}
	c.selectedStart = shift(c.selectedStart)
	c.selectedEnd = shift(c.selectedEnd)
}

func (d *settingsDialog) renderBody(width int) settingsContent {
	content := settingsContent{width: width}
	switch d.tab {
	case tabBehavior:
		d.renderBehaviorTab(&content, width)
	case tabNotifications:
		d.renderNotificationsTab(&content, width)
	default:
		d.renderAppearanceTab(&content, width)
	}
	if len(content.groupBreaks) > 0 && len(content.lines)+len(content.groupBreaks) <= d.body.VisibleHeight() {
		content.expandGroupSpacing()
	}
	return content
}

func (d *settingsDialog) renderAppearanceTab(content *settingsContent, width int) {
	add := func(row int, value string) { content.addRow(row, d.selected[d.tab], value) }
	toggle := func(row int, label string, enabled bool) { add(row, d.renderToggleRow(row, label, enabled, width)) }
	theme := styles.GetPersistedThemeRef()
	if theme == "" {
		theme = styles.DefaultThemeRef
	}
	add(rowTheme, d.renderSelectorRow(rowTheme, "Theme", theme, width))
	toggle(rowFadeScrollEdges, "Fade scroll edges", d.current.FadeScrollEdges)
	if d.showVisuals {
		content.addGroup("Sidebar layout", width)
		add(rowPosition, d.renderSelectorRow(rowPosition, "Sidebar position", positionLabels[d.current.Layout.SidebarPosition], width))
		add(rowSpacing, d.renderSelectorRow(rowSpacing, "Section spacing", spacingLabels[d.current.Layout.SectionSpacing], width))
		add(rowInfoMode, d.renderSelectorRow(rowInfoMode, "Sidebar info mode", infoModeLabels[d.current.Layout.SidebarInfoMode], width))
		content.addGroup("Sidebar sections", width)
		toggle(rowSessionPath, "Session path", !d.current.Layout.HideSessionPath)
		toggle(rowUsage, "Token usage", !d.current.Layout.HideUsage)
		toggle(rowAgents, "Agents", !d.current.Layout.HideAgents)
		add(rowActiveAgents, d.renderNestedToggleRow(rowActiveAgents, "Active agents only", d.current.Layout.ActiveAgentsOnly, d.current.Layout.HideAgents, width))
		toggle(rowTools, "Tools", !d.current.Layout.HideTools)
		toggle(rowPlans, "Plans", d.current.Layout.ShowPlans)
		toggle(rowTodos, "Todos", !d.current.Layout.HideTodos)
	}
	content.addGroup("Chat display", width)
	toggle(rowSplitDiff, "Split diff view", d.current.SplitDiffView)
	toggle(rowExpandThinking, "Expand thinking by default", d.current.ExpandThinking)
	toggle(rowHideToolResults, "Hide tool results by default", d.current.HideToolResults)
	toggle(rowRenderImages, "Render images", d.current.RenderImages)
	toggle(rowShowBanner, "Show startup banner", d.current.ShowBanner)
	toggle(rowHideSingleTab, "Hide tabs when only one session is open", d.current.HideSingleTab)
	toggle(rowTopMargin, "Show top margin", d.current.TopMargin)
	toggle(rowStickyUserMessage, "Pin user message", d.current.StickyUserMessage)
	toggle(rowShowLinkURLs, "Show link URLs", d.current.ShowLinkURLs)
}

func (d *settingsDialog) renderPreview() string {
	content := NewContent(previewMaxWidth).
		AddContent(styles.HighlightWhiteStyle.Render("Layout preview")).AddSpace().
		AddContent(renderLayoutPreview(d.current.Layout, previewMaxWidth)).AddSpace().
		AddContent(styles.MutedStyle.Render("Layout changes preview immediately."))
	return content.Build()
}

func (d *settingsDialog) renderBehaviorTab(content *settingsContent, width int) {
	add := func(row int, value string) { content.addRow(row, d.selected[d.tab], value) }
	toggle := func(row int, label string, enabled bool) { add(row, d.renderToggleRow(row, label, enabled, width)) }
	content.addGroup("While agent is working", width)
	options := make([]string, 0, len(sendModeOptions))
	optionStart, optionEnd := 0, 0
	for _, opt := range sendModeOptions {
		option := d.renderSendModeOption(opt, width)
		if d.current.SendMode == opt.mode {
			optionStart = lipgloss.Height(strings.Join(options, "\n"))
			if len(options) == 0 {
				optionStart = 0
			}
			optionEnd = optionStart + lipgloss.Height(option) - 1
		}
		options = append(options, option)
	}
	add(rowSendMode, strings.Join(options, "\n"))
	if d.selected[d.tab] == rowSendMode {
		start := content.selectedStart
		content.selectedStart, content.selectedEnd = start+optionStart, start+optionEnd
	}
	content.addGroup("Tool approval", width)
	toggle(rowYOLO, "Auto-approve tools by default", d.current.YOLO)
	content.addGroup("Session defaults", width)
	toggle(rowRestoreTabs, "Restore tabs on launch", d.current.RestoreTabs)
	toggle(rowSnapshot, "Automatic snapshots", d.current.Snapshot)
	toggle(rowKeepAwake, "Keep machine awake (next agent run)", d.current.KeepAwake)
	toggle(rowCacheStablePrompts, "Cache-stable dynamic prompts", d.current.CacheStablePrompts)
	toggle(rowBackgroundCompaction, "Background compaction", d.current.BackgroundCompaction)
	add(rowBackgroundCompactionThreshold, d.renderStepperRow(rowBackgroundCompactionThreshold, "Background compaction threshold", d.current.BackgroundCompactionThreshold, "%", width, false))
	toggle(rowLean, "Lean UI by default", d.current.Lean)
	toggle(rowCompactWorkLog, "Compact work log", d.current.CompactWorkLog)
	add(rowVisibleReplies, d.renderSelectorRow(rowVisibleReplies, "Visible replies", visibleRepliesLabels[messages.ParseVisibleReplies(string(d.current.VisibleReplies))], width))
	add(rowTabTitleLength, d.renderStepperRow(rowTabTitleLength, "Tab title max length", d.current.TabTitleMaxLength, "chars", width, false))
	content.addGroup("Interrupts", width)
	add(rowInterruptConfirmation, d.renderSelectorRow(rowInterruptConfirmation, "Interrupt confirmation", interruptConfirmationLabels[d.current.InterruptConfirmation], width))
}

func (d *settingsDialog) renderNotificationsTab(content *settingsContent, width int) {
	add := func(row int, value string) { content.addRow(row, d.selected[d.tab], value) }
	content.addGroup("Completion sound", width)
	add(rowSound, d.renderToggleRow(rowSound, "Sound on task completion", d.current.Sound, width))
	add(rowSoundThreshold, d.renderStepperRow(rowSoundThreshold, "Sound threshold", d.current.SoundThreshold, "seconds", width, !d.current.Sound))
	content.addGroup("Cache warnings", width)
	add(rowWarnOnCacheMiss, d.renderToggleRow(rowWarnOnCacheMiss, "Warn when a turn misses the cache", d.current.WarnOnCacheMiss, width))
}

func (d *settingsDialog) renderFooter(width, maxHeight int) string {
	enter := "apply"
	detail := ""
	if d.tab == tabAppearance {
		switch d.selected[d.tab] {
		case rowTheme:
			enter, detail = "open", ""
		case rowPosition, rowSpacing, rowInfoMode, rowSessionPath, rowUsage, rowAgents, rowActiveAgents, rowTools, rowPlans, rowTodos:
			detail = "Layout previews live. Esc restores the previous layout."
		}
	}
	if d.tab == tabBehavior {
		switch d.selected[d.tab] {
		case rowYOLO:
			detail = "Auto-approve lets tools run without confirmation."
			if !d.current.YOLO {
				enter = "confirm"
			}
		case rowRestoreTabs, rowLean:
			detail = "Takes effect on the next launch."
		}
	}
	if d.confirmYOLO {
		detail = "Tools run without confirmation. Press again to enable."
	}
	style := styles.MutedStyle
	if d.confirmYOLO {
		style = styles.WarningStyle
	}
	bindings := []string{"↑↓", "move", "←→/space", "change", "tab", "category", "enter", enter, "esc", "cancel"}
	if HelpKeysWidth(bindings...) > width {
		bindings = bindings[4:]
	}
	actions := renderSettingsHelp(width, bindings...)
	parts := []string{"", actions}
	if detail != "" {
		detail = style.Render(ansi.Wrap(detail, width, ""))
		parts = []string{"", detail, actions}
	}
	if lipgloss.Height(strings.Join(parts, "\n")) > maxHeight && !d.confirmYOLO {
		parts = []string{"", actions}
	}
	if lipgloss.Height(strings.Join(parts, "\n")) > maxHeight {
		actions = renderSettingsHelp(width, "enter", enter, "esc", "cancel")
		parts = []string{detail, actions}
	}
	if d.confirmYOLO && lipgloss.Height(strings.Join(parts, "\n")) > maxHeight {
		detail = style.Render(ansi.Wrap("No confirmation. Press again to enable.", width, ""))
		parts = []string{detail, renderSettingsHelp(width, "esc", "cancel")}
	}
	return strings.Join(parts, "\n")
}

func renderSettingsHelp(width int, bindings ...string) string {
	var lines, row []string
	for i := 0; i < len(bindings); i += 2 {
		next := append(row, bindings[i:i+2]...)
		if len(row) > 0 && HelpKeysWidth(next...) > width {
			lines = append(lines, RenderHelpKeys(width, row...))
			row = bindings[i : i+2]
		} else {
			row = next
		}
	}
	return strings.Join(append(lines, RenderHelpKeys(width, row...)), "\n")
}

func (d *settingsDialog) renderSendModeOption(opt sendModeOption, width int) string {
	glyph, prefix := "○", "  "
	labelStyle, glyphStyle := styles.BaseStyle, styles.SecondaryStyle
	if d.current.SendMode == opt.mode {
		glyph = "●"
		glyphStyle = glyphStyle.Foreground(styles.Success)
		if d.selected[d.tab] == rowSendMode {
			prefix, labelStyle = styles.HighlightWhiteStyle.Render("› "), styles.PaletteSelectedActionStyle
		}
	}
	label := prefix + glyphStyle.Render(glyph) + " " + labelStyle.Render(opt.label)
	if width >= 52 {
		return label + styles.MutedStyle.Render("  "+opt.desc)
	}
	return label + "\n    " + styles.MutedStyle.Render(strings.ReplaceAll(ansi.Wrap(opt.desc, max(1, width-4), ""), "\n", "\n    "))
}

func (d *settingsDialog) renderSelectorRow(row int, label, valueLabel string, width int) string {
	labelStyle, valueStyle, prefix := styles.BaseStyle, styles.SecondaryStyle, "  "
	if d.selected[d.tab] == row {
		labelStyle, valueStyle, prefix = styles.PaletteSelectedActionStyle, styles.HighlightWhiteStyle, styles.HighlightWhiteStyle.Render("› ")
	}
	left := prefix + labelStyle.Render(label)
	value := valueStyle.Render("‹ " + valueLabel + " ›")
	if lipgloss.Width(left)+lipgloss.Width(value)+1 <= width {
		return left + strings.Repeat(" ", width-lipgloss.Width(left)-lipgloss.Width(value)) + value
	}
	return ansi.Wrap(left, width, "") + "\n  " + strings.ReplaceAll(ansi.Wrap(value, max(1, width-2), ""), "\n", "\n  ")
}

func (d *settingsDialog) renderStepperRow(row int, label string, value int, unit string, width int, disabled bool) string {
	result := d.renderSelectorRow(row, label, fmt.Sprintf("%d %s", value, unit), width)
	if disabled {
		return styles.MutedStyle.Render(ansi.Strip(result))
	}
	return result
}

func (d *settingsDialog) renderToggleRow(row int, label string, enabled bool, width int) string {
	check := "[ ]"
	if enabled {
		check = "[x]"
	}
	labelStyle, checkStyle, prefix := styles.BaseStyle, styles.SecondaryStyle, "  "
	if d.selected[d.tab] == row {
		labelStyle, checkStyle, prefix = styles.PaletteSelectedActionStyle, styles.HighlightWhiteStyle, styles.HighlightWhiteStyle.Render("› ")
	}
	if enabled {
		checkStyle = checkStyle.Foreground(styles.Success)
	}
	label = strings.ReplaceAll(ansi.Wrap(labelStyle.Render(label), max(1, width-6), ""), "\n", "\n      ")
	return prefix + checkStyle.Render(check) + " " + label
}

func (d *settingsDialog) renderNestedToggleRow(row int, label string, enabled, disabled bool, width int) string {
	result := "  " + strings.ReplaceAll(d.renderToggleRow(row, label, enabled, width-2), "\n", "\n  ")
	if disabled {
		return styles.MutedStyle.Render(ansi.Strip(result))
	}
	return result
}

// visibleSectionLabels returns the sidebar section labels that are visible
// under the given settings. The session block is always shown; its label
// reads "session/path" while the session path is visible and "session" once
// it is hidden.
func visibleSectionLabels(s messages.LayoutSettings) []string {
	sessionLabel := "session/path"
	if s.HideSessionPath {
		sessionLabel = "session"
	}
	labels := []string{sessionLabel}
	if !s.HideUsage {
		labels = append(labels, "usage")
	}
	if !s.HideAgents {
		labels = append(labels, "agents")
	}
	if !s.HideTools {
		labels = append(labels, "tools")
	}
	if !s.HideTodos {
		labels = append(labels, "todos")
	}
	if s.ShowPlans {
		labels = append(labels, "plans")
	}
	return labels
}

// renderLayoutPreview draws a small schematic of the resulting layout: the
// chat box, the input box, and the sidebar (side column or horizontal band)
// listing only the visible sections. maxWidth caps the schematic width.
func renderLayoutPreview(s messages.LayoutSettings, maxWidth int) string {
	width := max(previewMinWidth, min(previewMaxWidth, maxWidth))
	switch messages.ParseSidebarPosition(string(s.SidebarPosition)) {
	case messages.SidebarLeft:
		return renderSidePreview(s, width, true)
	case messages.SidebarTop:
		return renderBandPreview(s, width, false)
	case messages.SidebarBottom:
		return renderBandPreview(s, width, true)
	default:
		return renderSidePreview(s, width, false)
	}
}

// borderStyle renders preview borders.
var previewBorder = func(text string) string { return styles.FadingStyle.Render(text) }

// previewLabelCell renders a label padded to width inside a preview box cell.
func previewLabelCell(label string, width int, style lipgloss.Style) string {
	label = toolcommon.TruncateText(label, max(0, width-1))
	cell := " " + style.Render(label)
	return cell + strings.Repeat(" ", max(0, width-lipgloss.Width(cell)))
}

// previewCenteredCell renders a label centered within width.
func previewCenteredCell(label string, width int, style lipgloss.Style) string {
	return lipgloss.PlaceHorizontal(width, lipgloss.Center, style.Render(label))
}

// renderSidePreview draws the vertical layout with the sidebar on the left or right.
func renderSidePreview(s messages.LayoutSettings, width int, onLeft bool) string {
	inner := width - 2
	sideW := max(9, inner/3)
	chatW := inner - sideW - 1
	labels := visibleSectionLabels(s)
	contentRows := max(5, len(labels))
	sectionStyle := styles.TabAccentStyle

	var lines []string
	hbarChat := strings.Repeat("─", chatW)
	hbarSide := strings.Repeat("─", sideW)
	hbarFull := strings.Repeat("─", inner)

	if onLeft {
		lines = append(lines, previewBorder("╭"+hbarSide+"┬"+hbarChat+"╮"))
	} else {
		lines = append(lines, previewBorder("╭"+hbarChat+"┬"+hbarSide+"╮"))
	}

	for i := range contentRows {
		var side, chat string
		if i < len(labels) {
			side = previewLabelCell(labels[i], sideW, sectionStyle)
		} else {
			side = strings.Repeat(" ", sideW)
		}
		if i == contentRows/2 {
			chat = previewCenteredCell("chat", chatW, styles.SecondaryStyle)
		} else {
			chat = strings.Repeat(" ", chatW)
		}

		v := previewBorder("│")
		if onLeft {
			lines = append(lines, v+side+v+chat+v)
		} else {
			lines = append(lines, v+chat+v+side+v)
		}
	}

	if onLeft {
		lines = append(lines, previewBorder("├"+hbarSide+"┴"+hbarChat+"┤"))
	} else {
		lines = append(lines, previewBorder("├"+hbarChat+"┴"+hbarSide+"┤"))
	}
	lines = append(lines,
		previewBorder("│")+previewLabelCell("input", inner, styles.SecondaryStyle)+previewBorder("│"),
		previewBorder("╰"+hbarFull+"╯"),
	)

	return strings.Join(lines, "\n")
}

// renderBandPreview draws the layout with the sidebar as a horizontal band
// above (bottom=false) or below (bottom=true) the chat.
func renderBandPreview(s messages.LayoutSettings, width int, bottom bool) string {
	inner := width - 2
	const chatRows = 3

	band := previewLabelCell(strings.Join(visibleSectionLabels(s), " · "), inner, styles.TabAccentStyle)
	hbarFull := strings.Repeat("─", inner)
	v := previewBorder("│")

	chatLines := make([]string, 0, chatRows)
	for i := range chatRows {
		if i == chatRows/2 {
			chatLines = append(chatLines, v+previewCenteredCell("chat", inner, styles.SecondaryStyle)+v)
		} else {
			chatLines = append(chatLines, v+strings.Repeat(" ", inner)+v)
		}
	}

	lines := []string{previewBorder("╭" + hbarFull + "╮")}
	if bottom {
		lines = append(lines, chatLines...)
		lines = append(lines, previewBorder("├"+hbarFull+"┤"), v+band+v)
	} else {
		lines = append(lines, v+band+v, previewBorder("├"+hbarFull+"┤"))
		lines = append(lines, chatLines...)
	}
	lines = append(lines,
		previewBorder("├"+hbarFull+"┤"),
		v+previewLabelCell("input", inner, styles.SecondaryStyle)+v,
		previewBorder("╰"+hbarFull+"╯"),
	)

	return strings.Join(lines, "\n")
}

// centeredOffset is the left offset lipgloss.PlaceHorizontal uses to centre a
// block of width w in width outer.
func centeredOffset(outer, w int) int {
	gap := outer - w
	if gap <= 0 {
		return 0
	}
	return gap - int(math.Round(float64(gap)*0.5))
}
