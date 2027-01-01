// Package workblock renders a compact, expandable group of source-owned TUI views.
package workblock

import (
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/docker/docker-agent/pkg/tui/animation"
	"github.com/docker/docker-agent/pkg/tui/components/spinner"
	"github.com/docker/docker-agent/pkg/tui/core/layout"
	"github.com/docker/docker-agent/pkg/tui/styles"
)

// nestedReasoning is a reasoning child. Its tail previews the collapsed Work
// block. While hosted here it renders its full text with no header or disclosure.
type nestedReasoning interface {
	PreviewLines() ([]string, bool)
	ReasoningActive() bool
	AdoptWorkOwner(owner any)
	ReleaseWorkOwner(owner any)
}

// workHeaderStyle is owned by Work: the compact header label is accent-colored and
// emphasized. It is built per call so it follows the active theme.
func workHeaderStyle() lipgloss.Style {
	return styles.BaseStyle.Foreground(styles.Accent).Bold(true).Italic(true)
}

// SourceContentWidth reserves an inset on both sides of expanded Work rows.
func SourceContentWidth(width int) int {
	return max(0, width-2*BodyMargin(width))
}

func BodyMargin(width int) int {
	switch {
	case width >= 10:
		return 2
	case width >= 4:
		return 1
	default:
		return 0
	}
}

// Item references a source-owned child view; its width follows this composite.
type Item struct {
	SourceIndex int
	View        layout.Model
}

// Status describes compact header data without inferring completion semantics.
type Status struct {
	Active    bool
	Waiting   string
	ToolCount int
	Elapsed   time.Duration
}

// Row is a block-local line range occupied by one source child; End is exclusive.
type Row struct {
	SourceIndex int
	Start       int
	End         int
}

type cachedItem struct {
	item         Item
	sourceWidth  int
	text         string
	rendered     bool
	bodyStart    int
	bodyHeight   int
	contentStart int
}

// Model is a thin display composite; source views remain owned and updated by the caller.
type Model struct {
	ar         *animation.Runtime
	spinner    spinner.Spinner
	disclosure disclosure
	fold       foldTransition
	preview    collapsedPreview
	items      []cachedItem
	status     Status
	width      int
	height     int
	expanded   bool
	selected   bool

	// pendingCmd holds lease starts made outside Update until TakeAnimationCmd or Update returns them.
	pendingCmd tea.Cmd

	// captured is set while a child holds its body pointer capture; capturedSource names it.
	captured       bool
	capturedSource int

	bodyValid        bool
	body             string
	bodyRows         int
	rows             []Row
	viewValid        bool
	view             string
	transcriptLines  []string
	visualGeneration uint64
}

// New creates an initially collapsed Work block.
func New(ar *animation.Runtime) *Model {
	if ar == nil {
		panic("workblock: nil animation runtime")
	}
	return &Model{
		ar:         ar,
		spinner:    spinner.New(ar, spinner.ModeSpinnerOnly, styles.SpinnerDotsAccentStyle),
		disclosure: newDisclosure(ar),
		fold:       newFoldTransition(ar),
		preview:    newCollapsedPreview(ar),
		width:      80,
	}
}

// SetItems refreshes source references. Replaced pointers invalidate cached output.
func (m *Model) SetItems(items []Item) {
	previous := make(map[int]cachedItem, len(m.items))
	for _, item := range m.items {
		previous[item.item.SourceIndex] = item
	}
	next := make([]cachedItem, len(items))
	for i, item := range items {
		if cached, ok := previous[item.SourceIndex]; ok && sameView(item.View, cached.item.View) {
			cached.item = item
			next[i] = cached
		} else {
			if child, ok := item.View.(interface{ SetHovered(hovered bool) }); ok {
				child.SetHovered(false)
			}
			if child, ok := item.View.(interface{ SetSelected(selected bool) }); ok {
				child.SetSelected(false)
			}
			next[i].item = item
			next[i].sourceWidth = -1
		}
		if child, ok := item.View.(nestedReasoning); ok {
			child.AdoptWorkOwner(m)
		}
		m.sizeSource(&next[i])
	}
	// A child that left this block stops being hosted here. One that moved into
	// another block was adopted there and keeps that host.
	current := make(map[nestedReasoning]bool, len(items))
	for _, item := range items {
		if child, ok := item.View.(nestedReasoning); ok {
			current[child] = true
		}
	}
	for _, old := range m.items {
		if child, ok := old.item.View.(nestedReasoning); ok && !current[child] {
			child.ReleaseWorkOwner(m)
		}
	}
	m.items = next
	m.invalidateBody()
}

func sameView(a, b layout.Model) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	av, bv := reflect.ValueOf(a), reflect.ValueOf(b)
	if av.Type() != bv.Type() {
		return false
	}
	if av.Type().Comparable() {
		return av.Interface() == bv.Interface()
	}
	if av.Kind() == reflect.Pointer {
		return av.Pointer() == bv.Pointer()
	}
	return false
}

func (m *Model) sizeSource(item *cachedItem) {
	width := SourceContentWidth(m.width)
	// The transcript resizes every view, Work children included, outside this
	// composite; re-apply the body width so a re-render never uses that width.
	if child, ok := item.item.View.(interface {
		SetSize(width, height int) tea.Cmd
	}); ok {
		child.SetSize(width, 0)
	}
	if item.sourceWidth == width {
		return
	}
	item.sourceWidth = width
	item.rendered = false
	item.text = ""
	item.bodyStart, item.bodyHeight = 0, 0
}

// Invalidate drops cached child output and row geometry after a source mutation.
func (m *Model) Invalidate() {
	for i := range m.items {
		m.items[i].rendered = false
		m.items[i].text = ""
		m.items[i].bodyStart, m.items[i].bodyHeight = 0, 0
		m.sizeSource(&m.items[i])
	}
	m.invalidateBody()
}

// InvalidateSource marks one child as changed without discarding other cached child renders.
func (m *Model) InvalidateSource(sourceIndex int) {
	for i := range m.items {
		if m.items[i].item.SourceIndex == sourceIndex {
			m.items[i].rendered = false
			m.items[i].text = ""
			m.items[i].bodyStart, m.items[i].bodyHeight = 0, 0
			break
		}
	}
	m.invalidateBody()
}

func (m *Model) invalidateBody() {
	m.refreshPreview()
	m.bodyValid = false
	m.body = ""
	m.bodyRows = 0
	m.rows = nil
	m.invalidateView()
}

func (m *Model) invalidateView() {
	m.viewValid = false
	m.view = ""
	m.transcriptLines = nil
	m.visualGeneration++
}

// VisualGeneration changes only when this composite's rendered output changes.
func (m *Model) VisualGeneration() uint64 { return m.visualGeneration }

func (m *Model) clearBody() {
	m.Invalidate()
}

// SetStatus updates compact header data and registers/unregisters its spinner as needed.
// A spinner start is returned by TakeAnimationCmd.
func (m *Model) SetStatus(status Status) {
	if status == m.status {
		return
	}
	wasActive := m.spinning()
	m.status = status
	m.refreshPreview()
	m.invalidateView()
	if m.spinning() && !wasActive && !m.preview.Suspended() {
		m.pendingCmd = tea.Batch(m.pendingCmd, m.spinner.Init())
	}
	if !m.spinning() && wasActive {
		m.spinner.Stop()
	}
}

func (m *Model) spinning() bool { return m.status.Active && m.status.Waiting == "" }

func (m *Model) Status() Status { return m.status }

// SetSelected highlights this header when selected in the transcript.
func (m *Model) SetSelected(selected bool) {
	if selected != m.selected {
		m.selected = selected
		m.invalidateView()
	}
}

func (m *Model) Expanded() bool   { return m.expanded }
func (m *Model) IsExpanded() bool { return m.expanded }

// SetExpandedImmediately settles an explicit navigation reveal without an
// intermediate height, so callers can safely compute child hit geometry.
func (m *Model) SetExpandedImmediately(expanded bool) {
	if m.expanded == expanded && !m.disclosure.NeedsTick() {
		return
	}
	if m.expanded != expanded {
		// The settle below cancels this reveal, so its lease start is not needed.
		_ = m.disclosure.Toggle()
	}
	m.expanded = expanded
	m.fold.Stop()
	m.disclosure.Settle()
	m.Invalidate()
	m.preview.Snap()
	m.invalidateView()
}

// SetExpanded uses the shared disclosure's canonical 140ms reveal.
func (m *Model) SetExpanded(expanded bool) {
	if m.expanded == expanded {
		return
	}
	m.expanded = expanded
	m.fold.Stop()
	m.pendingCmd = tea.Batch(m.pendingCmd, m.disclosure.Toggle())
	m.preview.Snap()
	m.invalidateView()
}

func (m *Model) Toggle() { m.SetExpanded(!m.expanded) }

// FoldCandidate shows a short-lived, inert excerpt from a departing response.
// It deliberately has no source hit mapping: excerpts are not the full source view.
func (m *Model) FoldCandidate(sourceIndex int, excerpt string) {
	m.FoldCandidateLines(sourceIndex, boundedExcerpt(excerpt, max(1, m.width-4)))
}

// FoldCandidateLines temporarily preserves the visible portion of a departing
// answer while its full source row moves into Work. Lines are inert: hit testing
// continues to resolve only actual source child rows.
func (m *Model) FoldCandidateLines(sourceIndex int, lines []string) {
	if m.expanded || len(lines) == 0 {
		return
	}
	m.pendingCmd = tea.Batch(m.pendingCmd, m.fold.Start(sourceIndex, lines, m.width))
	m.invalidateView()
}

func (m *Model) Init() tea.Cmd {
	if m.spinning() && !m.preview.Suspended() {
		return m.spinner.Init()
	}
	return nil
}

// NeedsTick reports animation work owned by the composite.
func (m *Model) NeedsTick() bool {
	return (!m.preview.Suspended() && m.spinning()) || m.disclosure.NeedsTick() || m.fold.Running() || m.preview.NeedsTick()
}

// ResumeAnimation reacquires the composite's status spinner after a pause.
func (m *Model) ResumeAnimation() tea.Cmd {
	m.preview.Resume()
	m.invalidateView()
	if m.spinning() {
		return m.spinner.Init()
	}
	return nil
}

// TakeAnimationCmd returns and clears lease starts made outside Update,
// including those of child views that were toggled through this composite.
func (m *Model) TakeAnimationCmd() tea.Cmd {
	cmd := m.pendingCmd
	m.pendingCmd = nil
	for _, item := range m.items {
		if view, ok := item.item.View.(interface{ TakeAnimationCmd() tea.Cmd }); ok {
			cmd = tea.Batch(cmd, view.TakeAnimationCmd())
		}
	}
	return cmd
}

func (m *Model) Update(msg tea.Msg) (layout.Model, tea.Cmd) {
	model, cmd := m.update(msg)
	return model, tea.Batch(cmd, m.TakeAnimationCmd())
}

func (m *Model) update(msg tea.Msg) (layout.Model, tea.Cmd) {
	if tick, ok := msg.(animation.TickMsg); ok {
		if m.preview.Tick(tick) {
			m.invalidateView()
		}
		if m.fold.Tick(tick) {
			m.invalidateView()
		}
		if m.disclosure.NeedsTick() {
			m.disclosure.Tick(tick)
			m.invalidateView()
			if !m.disclosure.NeedsTick() && !m.expanded {
				m.clearBody()
			}
		}
	}
	if m.spinning() && !m.preview.Suspended() {
		_, cmd := m.spinner.Update(msg)
		if _, ok := msg.(animation.TickMsg); ok {
			m.invalidateView()
		}
		return m, cmd
	}
	return m, nil
}

func (m *Model) SetSize(width, height int) tea.Cmd {
	if width != m.width {
		m.width = width
		for i := range m.items {
			m.items[i].sourceWidth = -1
		}
		m.disclosure.Settle()
		m.fold.Stop()
		m.Invalidate()
		m.preview.Snap()
		m.invalidateView()
	}
	m.height = height
	return nil
}

func (m *Model) GetSize() (int, int) { return m.width, m.height }

func (m *Model) ensureBody() {
	if m.bodyValid || (!m.expanded && !m.disclosure.Visible()) {
		return
	}
	var parts []string
	line := 0
	for i := range m.items {
		m.sizeSource(&m.items[i])
		if !m.items[i].rendered {
			if child := m.items[i].item.View; child != nil {
				m.items[i].text = child.View()
			}
			m.items[i].rendered = true
		}
		text := m.items[i].text
		if text == "" {
			m.items[i].bodyHeight = 0
			continue
		}
		if line == 0 {
			// Breathing room between the Work header and its first child.
			parts = append(parts, "")
			line++
		}
		if line > 1 && !blankLine(parts[len(parts)-1]) && !firstLineBlank(text) {
			parts = append(parts, "")
			line++
		}
		m.items[i].bodyStart = line
		m.items[i].contentStart = line
		m.items[i].bodyHeight = lipgloss.Height(text)
		parts = append(parts, m.insetBody(text)...)
		line += m.items[i].bodyHeight
	}
	m.body = strings.Join(parts, "\n")
	m.bodyRows = len(strings.Split(m.body, "\n"))
	m.bodyValid = true
}

func blankLine(line string) bool { return strings.TrimSpace(ansi.Strip(line)) == "" }

func firstLineBlank(text string) bool {
	line, _, _ := strings.Cut(text, "\n")
	return blankLine(line)
}

func (m *Model) insetBody(text string) []string {
	left, right := m.bodyMargins()
	innerWidth := max(0, m.width-left-right)
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		// Child renderers can exceed the width they were given; clip so the Work box keeps its edges.
		if ansi.StringWidth(line) > innerWidth {
			line = ansi.Truncate(line, innerWidth, "")
		}
		padding := max(0, innerWidth-ansi.StringWidth(line))
		lines[i] = strings.Repeat(" ", left) + line + strings.Repeat(" ", padding+right)
	}
	return lines
}

func (m *Model) bodyMargins() (left, right int) {
	margin := BodyMargin(m.width)
	return margin, margin
}

func (m *Model) View() string {
	if m.viewValid {
		return m.view
	}
	parts := []string{m.header()}
	m.rows = nil
	m.ensureBody()
	if m.disclosure.Visible() && m.body != "" {
		revealed := m.disclosure.Reveal(m.body)
		visibleRows := lipgloss.Height(revealed)
		if revealed != "" {
			parts = append(parts, revealed)
		}
		for i := range m.items {
			item := m.items[i]
			if item.text == "" || item.bodyHeight <= 0 {
				continue
			}
			start, end := item.bodyStart, item.contentStart+item.bodyHeight
			if start >= visibleRows {
				continue
			}
			end = min(end, visibleRows)
			if end > start {
				contentStart := max(start, item.contentStart)
				if end > contentStart {
					m.rows = append(m.rows, Row{SourceIndex: item.item.SourceIndex, Start: 1 + contentStart, End: 1 + end})
				}
			}
		}
	}
	if !m.expanded && !m.disclosure.Visible() {
		if lines := m.preview.Render(SourceContentWidth(m.width)); len(lines) > 0 {
			parts = append(parts, strings.Join(m.insetBody(strings.Join(lines, "\n")), "\n"))
		}
	}
	parts = append(parts, m.fold.Render()...)
	m.view = strings.Join(parts, "\n") //rubocop:disable Lint/TUIViewPurity // memoized output, invalidated with Work rows
	m.viewValid = true                 //rubocop:disable Lint/TUIViewPurity // paired with the render cache above
	return m.view
}

// TranscriptLines returns the rendered rows for transcript layout. Callers must not modify them.
func (m *Model) TranscriptLines() []string {
	if m.transcriptLines == nil {
		m.transcriptLines = strings.Split(strings.TrimSuffix(m.View(), "\n"), "\n")
	}
	return m.transcriptLines
}

func (m *Model) refreshPreview() {
	var lines []string
	truncated := false
	active := false
	for i := range m.items {
		if child, ok := m.items[i].item.View.(nestedReasoning); ok {
			childLines, childTruncated := child.PreviewLines()
			active = active || (child.ReasoningActive() && len(childLines) > 0)
			lines = append(lines, childLines...)
			truncated = truncated || childTruncated
		}
	}
	cmd := m.preview.Refresh(lines, truncated, active && m.status.Active, !m.expanded && !m.disclosure.Visible())
	m.pendingCmd = tea.Batch(m.pendingCmd, cmd)
}

func (m *Model) Height() int { return lipgloss.Height(m.View()) }

func (m *Model) Rows() []Row {
	m.View()
	return slices.Clone(m.rows)
}

func (m *Model) Items() []Item {
	items := make([]Item, len(m.items))
	for i, item := range m.items {
		items[i] = item.item
	}
	return items
}

// SourceAt maps only visible, expanded child rows; fold excerpts are inert.
func (m *Model) SourceAt(line int) (sourceIndex, localLine int, ok bool) {
	m.View()
	for _, row := range m.rows {
		if line >= row.Start && line < row.End {
			return row.SourceIndex, line - row.Start, true
		}
	}
	return 0, 0, false
}

// SourceColumnAt maps a composite display column to the source child's column.
func (m *Model) SourceColumnAt(line, col int) (int, bool) {
	left, right := m.bodyMargins()
	if _, _, ok := m.SourceAt(line); !ok || col < left || col >= m.width-right {
		return 0, false
	}
	return col - left, true
}

// bodyMouseView is the child surface that owns its body scrollbar pointer input.
type bodyMouseView interface {
	MouseAt(line, col int, msg tea.MouseMsg) (bool, tea.Cmd)
	IsBodyDragging() bool
}

// MouseAt forwards a body press, drag or release to a child in the child's own
// coordinates. A press goes to the child under the pointer. While that child keeps
// its body drag, every pointer event goes to it, even outside this composite.
func (m *Model) MouseAt(line, col int, msg tea.MouseMsg) (bool, tea.Cmd) {
	if m.captured {
		return m.forwardCaptured(line, col, msg)
	}
	source, local, ok := m.SourceAt(line)
	if !ok {
		return false, nil
	}
	childCol, inside := m.SourceColumnAt(line, col)
	if !inside {
		return false, nil
	}
	child, ok := m.sourceView(source).(bodyMouseView)
	if !ok {
		return false, nil
	}
	handled, cmd := child.MouseAt(local, childCol, msg)
	if !handled {
		return false, cmd
	}
	m.InvalidateSource(source)
	if child.IsBodyDragging() {
		m.captured, m.capturedSource = true, source
	}
	return true, cmd
}

// forwardCaptured routes a captured drag to its child; the child is addressed by
// its body row (header row first, then the child's own first row).
func (m *Model) forwardCaptured(line, col int, msg tea.MouseMsg) (bool, tea.Cmd) {
	child, ok := m.sourceView(m.capturedSource).(bodyMouseView)
	if !ok || !child.IsBodyDragging() {
		m.captured = false
		return false, nil
	}
	left, _ := m.bodyMargins()
	item := m.itemFor(m.capturedSource)
	_, cmd := child.MouseAt(line-1-item.contentStart, col-left, msg)
	m.InvalidateSource(m.capturedSource)
	if !child.IsBodyDragging() {
		m.captured = false
	}
	// A captured drag belongs to the child even when the child reports no change.
	return true, cmd
}

// IsBodyDragging reports whether a child holds this composite's body drag.
func (m *Model) IsBodyDragging() bool {
	if !m.captured {
		return false
	}
	child, ok := m.sourceView(m.capturedSource).(bodyMouseView)
	return ok && child.IsBodyDragging()
}

func (m *Model) itemFor(source int) cachedItem {
	for _, item := range m.items {
		if item.item.SourceIndex == source {
			return item
		}
	}
	return cachedItem{}
}

func (m *Model) WheelAt(line, col, delta int) bool {
	source, local, ok := m.SourceAt(line)
	if !ok {
		return false
	}
	child, ok := m.sourceView(source).(interface {
		WheelAt(line, col, delta int) bool
	})
	childCol, inside := m.SourceColumnAt(line, col)
	return ok && inside && child.WheelAt(local, childCol, delta)
}

func (m *Model) SetHoveredAt(line int, hovered bool) bool {
	if !hovered {
		changed := false
		for i := range m.items {
			if child, ok := m.items[i].item.View.(interface {
				SetHoveredAt(line int, hovered bool) bool
			}); ok {
				changed = child.SetHoveredAt(-1, false) || changed
			}
		}
		return changed
	}
	source, local, ok := m.SourceAt(line)
	if !ok {
		return false
	}
	child, ok := m.sourceView(source).(interface {
		SetHoveredAt(line int, hovered bool) bool
	})
	return ok && child.SetHoveredAt(local, true)
}

// SetHoveredPositionAt routes gutter-precise hover to the owning child. Columns
// outside the child's inset clear its pointer instead of hovering it.
func (m *Model) SetHoveredPositionAt(line, col int, hovered bool) bool {
	if !hovered {
		return m.SetHoveredAt(line, false)
	}
	source, local, ok := m.SourceAt(line)
	if !ok {
		return m.SetHoveredAt(-1, false)
	}
	childCol, inside := m.SourceColumnAt(line, col)
	if !inside {
		childCol = -1
	}
	changed := false
	for i := range m.items {
		if m.items[i].item.SourceIndex == source {
			continue
		}
		if child, ok := m.items[i].item.View.(interface {
			SetHoveredAt(line int, hovered bool) bool
		}); ok {
			changed = child.SetHoveredAt(-1, false) || changed
		}
	}
	child, ok := m.sourceView(source).(interface {
		SetHoveredAt(line int, hovered bool) bool
	})
	if !ok {
		return changed
	}
	if positional, ok := child.(interface {
		SetHoveredPositionAt(line, col int, hovered bool) bool
	}); ok {
		return positional.SetHoveredPositionAt(local, childCol, true) || changed
	}
	return child.SetHoveredAt(local, true) || changed
}

func (m *Model) sourceView(source int) layout.Model {
	for i := range m.items {
		if m.items[i].item.SourceIndex == source {
			return m.items[i].item.View
		}
	}
	return nil
}

func (m *Model) IsToggleLine(line int) bool { return line == 0 }
func (m *Model) IsToggleAt(line, col int) bool {
	if line == 0 {
		return col >= 0 && col < m.width
	}
	source, local, ok := m.SourceAt(line)
	if !ok {
		return false
	}
	child, ok := m.sourceView(source).(interface{ IsToggleAt(line, col int) bool })
	childCol, inside := m.SourceColumnAt(line, col)
	return ok && inside && child.IsToggleAt(local, childCol)
}

func (m *Model) ToggleAt(line, col int) {
	if line == 0 && col >= 0 && col < m.width {
		m.Toggle()
		return
	}
	source, local, ok := m.SourceAt(line)
	if !ok {
		return
	}
	child := m.sourceView(source)
	childCol, inside := m.SourceColumnAt(line, col)
	if !inside {
		return
	}
	if toggleAt, ok := child.(interface{ ToggleAt(line, col int) }); ok {
		toggleAt.ToggleAt(local, childCol)
		return
	}
	if toggle, ok := child.(interface {
		IsToggleAt(line, col int) bool
		Toggle()
	}); ok && toggle.IsToggleAt(local, childCol) {
		toggle.Toggle()
	}
}

// Release detaches the nested reasoning children this block still references,
// so they render standalone again once the block is dropped.
func (m *Model) Release() {
	for _, item := range m.items {
		if child, ok := item.item.View.(nestedReasoning); ok {
			child.ReleaseWorkOwner(m)
		}
	}
}

func (m *Model) StopAnimation() {
	m.preview.Suspend()
	m.pendingCmd = nil
	m.spinner.Stop()
	m.disclosure.Settle()
	m.fold.Stop()
	m.invalidateView()
}

// PreviewLineCount counts visible preview content, not the blank rows reserved during streaming.
func (m *Model) PreviewLineCount() int {
	if m.expanded || m.disclosure.Visible() {
		return 0
	}
	return m.preview.LineCount()
}

// HeaderView renders the same header for the transcript and its sticky inset.
func (m *Model) HeaderView() string { return m.header() }

func (m *Model) header() string {
	label := "Work"
	if m.status.Active {
		label = "Working"
		if m.status.Waiting != "" {
			label = m.status.Waiting
		}
	}
	indicator := "[+]"
	if m.expanded {
		indicator = "[-]"
	}
	prefix := "  "
	if m.spinning() {
		prefix += styles.SpinnerDotsAccentStyle.Render(m.spinner.RawFrame()) + " "
	}
	style := workHeaderStyle()
	if m.selected {
		style = style.Foreground(styles.Success).Underline(true)
	}
	parts := []string{prefix + style.Render(label) + styles.MutedStyle.Bold(true).Render(" "+indicator)}
	if m.status.ToolCount > 0 {
		unit := "tools"
		if m.status.ToolCount == 1 {
			unit = "tool"
		}
		parts = append(parts, styles.MutedStyle.Render("("+strconv.Itoa(m.status.ToolCount)+" "+unit+")"))
	}
	if !m.status.Active && m.status.Elapsed >= time.Second {
		parts = append(parts, styles.MutedStyle.Render("· "+m.status.Elapsed.Round(time.Second).String()))
	}
	return ansi.Truncate(strings.Join(parts, " "), max(0, m.width), "")
}
