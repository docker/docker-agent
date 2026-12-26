package messages

import (
	"slices"
	"time"

	"charm.land/bubbles/v2/help"
	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"

	"github.com/docker/docker-agent/pkg/tui/animation"
	"github.com/docker/docker-agent/pkg/tui/components/scrollview"
	"github.com/docker/docker-agent/pkg/tui/core"
	"github.com/docker/docker-agent/pkg/tui/core/layout"
	"github.com/docker/docker-agent/pkg/tui/messages"
	"github.com/docker/docker-agent/pkg/tui/types"
)

const (
	defaultScrollAmount = 1
	wheelScrollAmount   = 2
)

// bottomSlackState manages the temporary blank rows added after content shrinks
// (e.g., fading tool calls) and decays them smoothly over animation ticks.
type bottomSlackState struct {
	lines     int
	remainder time.Duration
	sub       animation.Subscription
}

func newBottomSlackState(ar *animation.Runtime) bottomSlackState {
	return bottomSlackState{sub: ar.Subscribe()}
}

func (s *bottomSlackState) clear() {
	s.lines = 0
	s.remainder = 0
}

func (s *bottomSlackState) stop() {
	s.sub.Stop()
}

func (s *bottomSlackState) stopIfEmpty() {
	if s.lines == 0 {
		s.sub.Stop()
	}
}

func (s *bottomSlackState) syncAnimation() tea.Cmd {
	if s.lines > 0 {
		return s.sub.Start()
	}
	s.remainder = 0
	s.sub.Stop()
	return nil
}

func (s *bottomSlackState) adjust(delta, maxSlack int) {
	if delta == 0 {
		return
	}
	if s.lines == 0 {
		s.remainder = 0
	}
	s.lines = max(0, min(s.lines+delta, maxSlack))
}

func (s *bottomSlackState) applyHeightDelta(delta, maxSlack int) {
	switch {
	case delta < 0:
		if s.lines == 0 {
			s.remainder = 0
		}
		// Cap so the viewport is never mostly empty after a large shrinkage
		// (e.g., several tool calls fading out at once).
		s.lines = min(s.lines-delta, maxSlack)
	case delta > 0 && s.lines > 0:
		s.lines = max(0, s.lines-delta)
	}
}

func (s *bottomSlackState) decay(tick animation.TickMsg) bool {
	if s.lines <= 0 {
		return false
	}
	before, after := tick.ElapsedBounds()
	elapsed := after - before + s.remainder
	s.remainder = elapsed % animation.TranscriptSlackRowDuration
	rows := animation.TimedStep(elapsed, animation.TranscriptSlackRowDuration)
	if rows <= 0 {
		return false
	}
	s.lines = max(0, s.lines-rows)
	tick.MarkDirty()
	return true
}

// viewportState owns the scroll position, follow-tail flag, bottom slack,
// and scrollbar model.
type viewportState struct {
	scrollview      *scrollview.Model
	scrollOffset    int
	userHasScrolled bool
	slack           bottomSlackState
}

func newViewportState(ar *animation.Runtime, width, height int) viewportState {
	sv := scrollview.New(
		scrollview.WithReserveScrollbarSpace(true),
	)
	sv.SetSize(width, height)
	sv.SetAnimationRuntime(ar)
	return viewportState{
		scrollview: sv,
		slack:      newBottomSlackState(ar),
	}
}

// maxBottomSlack returns the maximum blank lines added after content shrinks.
// Small enough that the viewport never feels empty, large enough to absorb a
// typical tool fade-out (~2 lines) without a visible jump.
func maxBottomSlack(viewportHeight int) int {
	return max(1, min(5, viewportHeight/3))
}

func (v *viewportState) applyContentHeightDelta(delta, viewportHeight int) {
	if v.userHasScrolled {
		v.slack.lines = 0
		return
	}
	v.slack.applyHeightDelta(delta, maxBottomSlack(viewportHeight))
}

func (v *viewportState) followOrClamp(prevScrollableHeight, scrollableHeight, viewportHeight int, forceFollowBottom bool) {
	maxScrollOffset := max(0, scrollableHeight-viewportHeight)
	if !v.userHasScrolled && (scrollableHeight > prevScrollableHeight || forceFollowBottom) {
		v.scrollOffset = maxScrollOffset
	} else {
		v.scrollOffset = max(0, min(v.scrollOffset, maxScrollOffset))
	}
}

func (v *viewportState) setOffset(offset, maxOffset int) bool {
	before := v.scrollOffset
	v.scrollOffset = max(0, min(offset, maxOffset))
	return before != v.scrollOffset
}

func (v *viewportState) isAtBottom(scrollableHeight, viewportHeight int, empty bool) bool {
	if empty {
		return true
	}
	return v.scrollOffset >= max(0, scrollableHeight-viewportHeight)
}

func (v *viewportState) resetScroll() {
	v.scrollOffset = 0
	v.slack.clear()
}

// focusState tracks keyboard focus, selected message index, and hovered message index.
type focusState struct {
	focused       bool
	selectedIndex int
	hoveredIndex  int
}

func newFocusState() focusState {
	return focusState{
		selectedIndex: -1,
		hoveredIndex:  -1,
	}
}

func (f *focusState) isSelected(index int) bool {
	return f.focused && f.selectedIndex == index
}

func (f *focusState) isHovered(index int) bool {
	return f.hoveredIndex == index
}

func (f *focusState) isActionRowVisible(index int) bool {
	return f.isHovered(index) || f.isSelected(index)
}

func (f *focusState) blur() int {
	oldIndex := f.selectedIndex
	f.focused = false
	f.selectedIndex = -1
	return oldIndex
}

func (f *focusState) setHovered(index int) (oldIndex int, changed bool) {
	if index == f.hoveredIndex {
		return f.hoveredIndex, false
	}
	oldIndex = f.hoveredIndex
	f.hoveredIndex = index
	return oldIndex, true
}

func (f *focusState) resetSelection() {
	f.selectedIndex = -1
	f.hoveredIndex = -1
}

// updateScrollState recomputes rendered content, bottom slack and scroll
// offset together, so interaction-driven rebuilds cannot consume pending
// content growth before follow-tail has been applied.
func (m *model) updateScrollState() {
	prevTotalHeight := m.render.totalHeight
	prevScrollableHeight := m.totalScrollableHeight()
	wasAtBottom := m.viewport.scrollOffset >= max(0, prevScrollableHeight-m.height)
	m.ensureAllItemsRendered()

	m.viewport.applyContentHeightDelta(m.render.totalHeight-prevTotalHeight, m.height)
	m.viewport.followOrClamp(prevScrollableHeight, m.totalScrollableHeight(), m.height, m.work.enabled && wasAtBottom)
}

// handleAnimationTick decays slack that existed over the elapsed interval.
// Slack created by this tick's content shrinkage starts aging on the next tick.
func (m *model) handleAnimationTick(tick animation.TickMsg) tea.Cmd {
	if !m.viewport.userHasScrolled && m.viewport.slack.decay(tick) {
		m.viewport.scrollOffset = min(m.viewport.scrollOffset, max(0, m.totalScrollableHeight()-m.height))
	}
	m.updateScrollState()
	return m.viewport.slack.syncAnimation()
}

func (m *model) AdjustBottomSlack(delta int) {
	m.viewport.slack.adjust(delta, maxBottomSlack(m.height))
}

func (m *model) totalScrollableHeight() int {
	total := m.render.totalHeight + m.viewport.slack.lines
	return total + m.stickyWorkBottomReserve(total)
}

func (m *model) scrollUp() {
	if m.viewport.scrollOffset > 0 {
		m.viewport.userHasScrolled = true
		m.viewport.slack.lines = 0
		m.setScrollOffset(max(0, m.viewport.scrollOffset-defaultScrollAmount))
	}
}

func (m *model) scrollDown() tea.Cmd {
	cmd := m.materializeDeferredTailForRange(m.viewport.scrollOffset, m.viewport.scrollOffset+m.bodyHeight()+defaultScrollAmount)
	m.setScrollOffset(m.viewport.scrollOffset + defaultScrollAmount)
	if m.isAtBottom() {
		m.viewport.userHasScrolled = false
	}
	return cmd
}

func (m *model) scrollPageUp() {
	if m.work.enabled {
		m.updateScrollState()
	}
	bodyHeight := m.bodyHeight()
	m.viewport.userHasScrolled = true
	m.viewport.slack.lines = 0
	m.setScrollOffset(max(0, m.viewport.scrollOffset-bodyHeight))
}

func (m *model) scrollPageDown() tea.Cmd {
	if m.work.enabled {
		m.updateScrollState()
	}
	bodyHeight := m.bodyHeight()
	cmd := m.materializeDeferredTailForRange(m.viewport.scrollOffset, m.viewport.scrollOffset+bodyHeight*2)
	m.setScrollOffset(m.viewport.scrollOffset + bodyHeight)
	if m.isAtBottom() {
		m.viewport.userHasScrolled = false
	}
	return cmd
}

func (m *model) scrollToTop() {
	m.viewport.userHasScrolled = true
	m.viewport.slack.lines = 0
	m.setScrollOffset(0)
}

func (m *model) scrollToBottom() tea.Cmd {
	hadDeferredTail := m.hasDeferredTail()
	cmd := m.materializeDeferredTail()
	m.viewport.userHasScrolled = false
	// A non-deferred final item may still be stale (for example after a hover
	// transition). Materialization already refreshed a deferred item, so never
	// render it a second time at this re-entry boundary.
	if !hadDeferredTail && len(m.views) > 0 {
		m.refreshRenderedItem(len(m.views) - 1)
	}
	// Background updates can invalidate geometry before this command runs.
	m.updateScrollState()
	m.setScrollOffset(m.totalScrollableHeight())
	return cmd
}

func (m *model) ScrollToBottom() tea.Cmd {
	return func() tea.Msg {
		return scrollToBottomMsg{}
	}
}

func (m *model) scrollByWheel(delta int) tea.Cmd {
	if delta == 0 {
		return nil
	}
	var cmd tea.Cmd
	if delta > 0 {
		requestedEnd := m.viewport.scrollOffset + m.bodyHeight() + delta*wheelScrollAmount*defaultScrollAmount
		cmd = m.materializeDeferredTailForRange(m.viewport.scrollOffset, requestedEnd)
	}

	prevOffset := m.viewport.scrollOffset
	m.setScrollOffset(m.viewport.scrollOffset + (delta * wheelScrollAmount * defaultScrollAmount))
	if m.viewport.scrollOffset == prevOffset {
		return cmd
	}

	if delta < 0 {
		m.viewport.userHasScrolled = true
		m.viewport.slack.lines = 0
	} else if m.isAtBottom() {
		m.viewport.userHasScrolled = false
	}
	return cmd
}

func (m *model) revealAfterScroll(before int, cmd tea.Cmd) tea.Cmd {
	if before == m.viewport.scrollOffset {
		return cmd
	}
	m.syncTranscriptScrollbar()
	return tea.Batch(cmd, m.viewport.scrollview.RevealScrollbar())
}

func (m *model) setScrollOffset(offset int) {
	maxOffset := max(0, m.totalScrollableHeight()-m.height)
	changed := m.viewport.setOffset(offset, maxOffset)
	m.syncTranscriptScrollbar()
	if changed {
		m.invalidateView()
	}
}

func (m *model) isAtBottom() bool {
	return m.viewport.isAtBottom(m.totalScrollableHeight(), m.height, len(m.messages) == 0)
}

func (m *model) FadeOutScrollbar() tea.Cmd { return m.viewport.scrollview.FadeOutScrollbar() }

func (m *model) ScrollbarOpacity() float64 { return m.viewport.scrollview.ScrollbarOpacity() }

func (m *model) SetScrollbarPointer(x, y int) tea.Cmd {
	return m.viewport.scrollview.SetScrollbarPointer(x, y)
}

func (m *model) ScrollbarView() *scrollview.Model { return m.viewport.scrollview }

func (m *model) ClearScrollbarPointer() {
	m.viewport.scrollview.ClearScrollbarPointer()
}

func (m *model) isMouseOnScrollbar(x, y int) bool {
	if m.totalScrollableHeight() <= m.height {
		return false
	}
	return x == m.viewport.scrollview.ScrollbarX() && y >= m.yPos && y < m.yPos+m.height
}

func (m *model) IsScrollbarDragging() bool {
	return m.viewport.scrollview.IsDragging()
}

// IsSelecting returns true while a text-selection drag is in progress. The
// app-level mouse routing uses it to keep delivering motion and release
// events to this component even when the cursor leaves the chat region.
func (m *model) IsSelecting() bool {
	return m.selection.mouseButtonDown && m.selection.active
}

func (m *model) IsMouseOnScrollbar(x, y int) bool {
	return m.isMouseOnScrollbar(x, y)
}

func (m *model) handleScrollviewUpdate(msg tea.Msg) (layout.Model, tea.Cmd) {
	// Drag calculations depend on total height and may jump directly into the
	// stale final item, so reconcile before delegating any active drag update.
	var materializeCmd tea.Cmd
	if m.viewport.scrollview.IsDragging() {
		materializeCmd = m.materializeDeferredTailForInteraction()
	}
	// Streaming can advance geometry without View, even with no deferred tail.
	m.updateScrollState()
	m.syncTranscriptScrollbar()
	_, cmd := m.viewport.scrollview.UpdateMouse(msg)
	m.viewport.scrollOffset = m.viewport.scrollview.ScrollOffset()
	if m.isAtBottom() {
		m.viewport.userHasScrolled = false
	} else {
		m.viewport.userHasScrolled = true
		m.viewport.slack.lines = 0
	}
	return m, tea.Batch(materializeCmd, cmd)
}

// Focus gives focus to the component.
func (m *model) Focus() tea.Cmd {
	m.focus.focused = true
	if m.work.enabled {
		m.updateScrollState()
	}
	// Start selection on the last assistant message for better UX.
	m.focus.selectedIndex = m.findLastAssistantMessage()
	if m.focus.selectedIndex < 0 {
		m.focus.selectedIndex = m.findLastSelectableMessage()
	}
	if m.focus.selectedIndex >= 0 {
		m.invalidateItem(m.focus.selectedIndex)
	}
	m.render.markDirty()
	return nil
}

// Blur removes focus from the component.
func (m *model) Blur() tea.Cmd {
	oldIndex := m.focus.blur()
	if oldIndex >= 0 {
		m.invalidateItem(oldIndex)
	}
	m.render.markDirty()
	return nil
}

// FocusAt gives focus and selects the message at the given screen coordinates.
func (m *model) FocusAt(x, y int) tea.Cmd {
	m.focus.focused = true
	oldIndex := m.focus.selectedIndex

	line, _ := m.mouseToLineCol(x, y)
	msgIdx, _, materializeCmd := m.globalLineToMessageLine(line)
	if msgIdx >= 0 && m.isSelectableMessage(msgIdx) {
		m.focus.selectedIndex = msgIdx
	} else {
		m.focus.selectedIndex = m.findLastAssistantMessage()
		if m.focus.selectedIndex < 0 {
			m.focus.selectedIndex = m.findLastSelectableMessage()
		}
	}

	if oldIndex >= 0 {
		m.invalidateItem(oldIndex)
	}
	if m.focus.selectedIndex >= 0 && m.focus.selectedIndex != oldIndex {
		m.invalidateItem(m.focus.selectedIndex)
	}
	m.render.markDirty()

	if m.messageTypeChanged(oldIndex, m.focus.selectedIndex) {
		return tea.Batch(materializeCmd, core.CmdHandler(messages.InvalidateStatusBarMsg{}))
	}
	return materializeCmd
}

func (m *model) isSelectableMessage(index int) bool {
	if index < 0 || index >= len(m.messages) || m.hiddenWorkSource(index) {
		return false
	}
	if owner, grouped := m.compactWorkAnchor(index); grouped {
		// Each Work disclosure is one focus stop, regardless of its children.
		return index == owner
	}
	msg := m.messages[index]
	switch msg.Type {
	case types.MessageTypeAssistant, types.MessageTypeAssistantReasoningBlock:
		return true
	case types.MessageTypeUser:
		// User messages are selectable only if they have a session position (editable).
		return msg.SessionPosition != nil
	default:
		return false
	}
}

func (m *model) findLastSelectableMessage() int {
	return m.findPreviousSelectableMessage(len(m.messages))
}

// Start focus on the last visible answer or Work disclosure.
func (m *model) findLastAssistantMessage() int {
	for position := range slices.Backward(m.messages) {
		i := m.displaySource(position)
		if m.isSelectableMessage(i) && m.messages[i].Type != types.MessageTypeUser {
			return i
		}
	}
	return -1
}

func (m *model) findPreviousSelectableMessage(fromIndex int) int {
	if fromIndex < 0 {
		return -1
	}
	position := len(m.messages)
	if fromIndex < position {
		position = m.displayPosition(fromIndex)
	}
	for p := position - 1; p >= 0; p-- {
		if i := m.displaySource(p); m.isSelectableMessage(i) {
			return i
		}
	}
	return -1
}

func (m *model) findNextSelectableMessage(fromIndex int) int {
	position := -1
	if fromIndex >= 0 && fromIndex < len(m.messages) {
		position = m.displayPosition(fromIndex)
	}
	for p := position + 1; p < len(m.messages); p++ {
		if i := m.displaySource(p); m.isSelectableMessage(i) {
			return i
		}
	}
	return -1
}

func (m *model) selectPreviousMessage() tea.Cmd {
	if len(m.messages) == 0 {
		return nil
	}
	if m.work.enabled {
		m.updateScrollState()
	}
	if prevIndex := m.findPreviousSelectableMessage(m.focus.selectedIndex); prevIndex >= 0 {
		oldIndex := m.focus.selectedIndex
		m.focus.selectedIndex = prevIndex
		if oldIndex >= 0 {
			m.invalidateItem(oldIndex)
		}
		m.invalidateItem(prevIndex)
		m.render.markDirty()
		m.scrollToSelectedMessage()
		if m.messageTypeChanged(oldIndex, prevIndex) {
			return core.CmdHandler(messages.InvalidateStatusBarMsg{})
		}
	}
	return nil
}

func (m *model) selectNextMessage() tea.Cmd {
	if len(m.messages) == 0 {
		return nil
	}
	if m.work.enabled {
		m.updateScrollState()
	}
	if nextIndex := m.findNextSelectableMessage(m.focus.selectedIndex); nextIndex >= 0 {
		oldIndex := m.focus.selectedIndex
		m.focus.selectedIndex = nextIndex
		if oldIndex >= 0 {
			m.invalidateItem(oldIndex)
		}
		m.invalidateItem(nextIndex)
		m.render.markDirty()
		m.scrollToSelectedMessage()
		if m.messageTypeChanged(oldIndex, nextIndex) {
			return core.CmdHandler(messages.InvalidateStatusBarMsg{})
		}
	}
	return nil
}

func (m *model) messageTypeChanged(oldIndex, newIndex int) bool {
	if oldIndex < 0 || newIndex < 0 {
		return true
	}
	if oldIndex >= len(m.messages) || newIndex >= len(m.messages) {
		return true
	}
	return m.messages[oldIndex].Type != m.messages[newIndex].Type
}

func (m *model) scrollToSelectedMessage() {
	if m.focus.selectedIndex < 0 || m.focus.selectedIndex >= len(m.messages) {
		return
	}

	m.updateScrollState()
	if m.focus.selectedIndex >= len(m.render.lineOffsets) {
		return
	}

	startLine := m.render.lineOffsets[m.focus.selectedIndex]

	var selectedHeight int
	if owner, grouped := m.compactWorkAnchor(m.focus.selectedIndex); grouped {
		startLine, selectedHeight = m.render.lineOffsets[owner], 1 // Focus the Work header.
	} else if m.focus.selectedIndex < len(m.views) {
		item := m.renderItem(m.focus.selectedIndex, m.views[m.focus.selectedIndex])
		selectedHeight = item.height
	}
	endLine := startLine + selectedHeight

	// Scroll to show the top of the selected message.
	// When messages are taller than the viewport, always anchor to the start
	// so the user sees the beginning of the message first.
	if startLine < m.viewport.scrollOffset || endLine > m.viewport.scrollOffset+m.bodyHeight() {
		m.setScrollOffset(startLine)
	}
}

// Bindings returns key bindings for the component.
func (m *model) Bindings() []key.Binding {
	if m.inlineEdit.active() {
		return m.InlineEditBindings()
	}

	bindings := []key.Binding{
		key.NewBinding(key.WithKeys("up"), key.WithHelp("↑", "select prev")),
		key.NewBinding(key.WithKeys("down"), key.WithHelp("↓", "select next")),
		key.NewBinding(key.WithKeys("c"), key.WithHelp("c", "copy message")),
	}

	if m.work.enabled {
		bindings = append(bindings, messageKeys.ToggleWork)
	}

	if m.focus.selectedIndex >= 0 && m.focus.selectedIndex < len(m.messages) {
		msg := m.messages[m.focus.selectedIndex]
		if msg.Type == types.MessageTypeUser && msg.SessionPosition != nil {
			bindings = append(bindings, key.NewBinding(key.WithKeys("e"), key.WithHelp("e", "edit message")))
		}
	}

	return bindings
}

// Help returns the help information.
func (m *model) Help() help.KeyMap {
	return core.NewSimpleHelp(m.Bindings())
}
