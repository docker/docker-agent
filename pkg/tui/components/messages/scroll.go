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

// scrollToBottomMsg requests the message list scroll to the bottom. It is
// returned by commands (e.g. after appending a message) instead of mutating
// scroll state directly from the command goroutine: bubbletea runs command
// closures on their own goroutines, so writing scrollOffset / userHasScrolled
// / slack there races with View() / updateScrollState() on the event
// loop. Handling it as a message keeps all scroll-state mutation on the
// single Update/View goroutine.
type scrollToBottomMsg struct{}

const (
	defaultScrollAmount = 1
	wheelScrollAmount   = 2
)

// bottomSlackState owns the transient blank lines appended below the
// transcript after content shrinks, along with their decay timer and animation
// subscription.
type bottomSlackState struct {
	lines     int
	remainder time.Duration
	sub       animation.Subscription
}

func newBottomSlackState(ar *animation.Runtime) bottomSlackState {
	return bottomSlackState{
		sub: ar.Subscribe(),
	}
}

// maxBottomSlack returns the maximum blank lines added after content shrinks.
// Small enough that the viewport never feels empty, large enough to absorb a
// typical tool fade-out (~2 lines) without a visible jump.
func maxBottomSlack(viewportHeight int) int {
	return max(1, min(5, viewportHeight/3))
}

func (s *bottomSlackState) reset() {
	s.lines = 0
	s.remainder = 0
}

func (s *bottomSlackState) adjust(delta, viewportHeight int) {
	if delta == 0 {
		return
	}
	if s.lines == 0 {
		s.remainder = 0
	}
	s.lines = max(0, min(s.lines+delta, maxBottomSlack(viewportHeight)))
}

func (s *bottomSlackState) reconcileContentDelta(delta, viewportHeight int, userHasScrolled bool) {
	if userHasScrolled {
		s.reset()
		return
	}
	switch {
	case delta < 0:
		if s.lines == 0 {
			s.remainder = 0
		}
		// Cap so the viewport is never mostly empty after a large
		// shrinkage (e.g., several tool calls fading out at once).
		s.lines = min(s.lines-delta, maxBottomSlack(viewportHeight))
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

func (s *bottomSlackState) syncAnimation() tea.Cmd {
	if s.lines > 0 {
		return s.sub.Start()
	}
	s.remainder = 0
	s.sub.Stop()
	return nil
}

func (s *bottomSlackState) stopIfEmpty() {
	if s.lines == 0 {
		s.sub.Stop()
	}
}

func (s *bottomSlackState) stop() {
	s.sub.Stop()
}

// updateScrollState recomputes rendered content, bottom slack and scroll
// offset together, so interaction-driven rebuilds cannot consume pending
// content growth before follow-tail has been applied.
func (m *model) updateScrollState() {
	prevTotalHeight := m.totalHeight
	prevScrollableHeight := m.totalScrollableHeight()
	wasAtBottom := m.scrollOffset >= max(0, prevScrollableHeight-m.height)
	m.ensureAllItemsRendered()

	m.slack.reconcileContentDelta(m.totalHeight-prevTotalHeight, m.height, m.userHasScrolled)

	scrollableHeight := m.totalScrollableHeight()
	maxScrollOffset := max(0, scrollableHeight-m.height)

	// Auto-scroll when content grows beyond any slack.
	if !m.userHasScrolled && (scrollableHeight > prevScrollableHeight || m.work.enabled && wasAtBottom) {
		m.scrollOffset = maxScrollOffset
	} else {
		m.scrollOffset = max(0, min(m.scrollOffset, maxScrollOffset))
	}
}

func (m *model) maxBottomSlack() int {
	return maxBottomSlack(m.height)
}

// handleAnimationTick decays slack that existed over the elapsed interval.
// Slack created by this tick's content shrinkage starts aging on the next tick.
func (m *model) handleAnimationTick(tick animation.TickMsg) tea.Cmd {
	if !m.userHasScrolled && m.slack.decay(tick) {
		m.scrollOffset = min(m.scrollOffset, max(0, m.totalScrollableHeight()-m.height))
	}
	m.updateScrollState()
	return m.slack.syncAnimation()
}

func (m *model) ScrollToBottom() tea.Cmd {
	return func() tea.Msg {
		return scrollToBottomMsg{}
	}
}

func (m *model) AdjustBottomSlack(delta int) {
	m.slack.adjust(delta, m.height)
}

func (m *model) totalScrollableHeight() int {
	total := m.totalHeight + m.slack.lines
	return total + m.stickyWorkBottomReserve(total)
}

func (m *model) scrollUp() {
	if m.scrollOffset > 0 {
		m.userHasScrolled = true
		m.slack.reset()
		m.setScrollOffset(max(0, m.scrollOffset-defaultScrollAmount))
	}
}

func (m *model) scrollDown() tea.Cmd {
	cmd := m.materializeDeferredTailForRange(m.scrollOffset, m.scrollOffset+m.bodyHeight()+defaultScrollAmount)
	m.setScrollOffset(m.scrollOffset + defaultScrollAmount)
	if m.isAtBottom() {
		m.userHasScrolled = false
	}
	return cmd
}

func (m *model) scrollPageUp() {
	if m.work.enabled {
		m.updateScrollState()
	}
	bodyHeight := m.bodyHeight()
	m.userHasScrolled = true
	m.slack.reset()
	m.setScrollOffset(max(0, m.scrollOffset-bodyHeight))
}

func (m *model) scrollPageDown() tea.Cmd {
	if m.work.enabled {
		m.updateScrollState()
	}
	bodyHeight := m.bodyHeight()
	cmd := m.materializeDeferredTailForRange(m.scrollOffset, m.scrollOffset+bodyHeight*2)
	m.setScrollOffset(m.scrollOffset + bodyHeight)
	if m.isAtBottom() {
		m.userHasScrolled = false
	}
	return cmd
}

func (m *model) scrollToTop() {
	m.userHasScrolled = true
	m.slack.reset()
	m.setScrollOffset(0)
}

func (m *model) scrollToBottom() tea.Cmd {
	hadDeferredTail := m.deferredTail.pending()
	cmd := m.materializeDeferredTail()
	m.userHasScrolled = false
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

func (m *model) scrollByWheel(delta int) tea.Cmd {
	if delta == 0 {
		return nil
	}
	var cmd tea.Cmd
	if delta > 0 {
		requestedEnd := m.scrollOffset + m.bodyHeight() + delta*wheelScrollAmount*defaultScrollAmount
		cmd = m.materializeDeferredTailForRange(m.scrollOffset, requestedEnd)
	}

	prevOffset := m.scrollOffset
	m.setScrollOffset(m.scrollOffset + (delta * wheelScrollAmount * defaultScrollAmount))
	if m.scrollOffset == prevOffset {
		return cmd
	}

	if delta < 0 {
		m.userHasScrolled = true
		m.slack.reset()
	} else if m.isAtBottom() {
		m.userHasScrolled = false
	}
	return cmd
}

func (m *model) setScrollOffset(offset int) {
	before := m.scrollOffset
	maxOffset := max(0, m.totalScrollableHeight()-m.height)
	m.scrollOffset = max(0, min(offset, maxOffset))
	m.syncTranscriptScrollbar()
	if before != m.scrollOffset {
		m.invalidateView()
	}
}

func (m *model) isAtBottom() bool {
	if len(m.messages) == 0 {
		return true
	}
	maxScrollOffset := max(0, m.totalScrollableHeight()-m.height)
	return m.scrollOffset >= maxScrollOffset
}

func (m *model) revealAfterScroll(before int, cmd tea.Cmd) tea.Cmd {
	if before == m.scrollOffset {
		return cmd
	}
	m.syncTranscriptScrollbar()
	return tea.Batch(cmd, m.scrollview.RevealScrollbar())
}

func (m *model) FadeOutScrollbar() tea.Cmd { return m.scrollview.FadeOutScrollbar() }

func (m *model) ScrollbarOpacity() float64 { return m.scrollview.ScrollbarOpacity() }

func (m *model) SetScrollbarPointer(x, y int) tea.Cmd {
	return m.scrollview.SetScrollbarPointer(x, y)
}

func (m *model) ScrollbarView() *scrollview.Model { return m.scrollview }

func (m *model) ClearScrollbarPointer() {
	m.scrollview.ClearScrollbarPointer()
}

func (m *model) isMouseOnScrollbar(x, y int) bool {
	if m.totalScrollableHeight() <= m.height {
		return false
	}
	return x == m.scrollview.ScrollbarX() && y >= m.yPos && y < m.yPos+m.height
}

func (m *model) IsScrollbarDragging() bool {
	return m.scrollview.IsDragging()
}

func (m *model) IsMouseOnScrollbar(x, y int) bool {
	return m.isMouseOnScrollbar(x, y)
}

func (m *model) handleScrollviewUpdate(msg tea.Msg) (layout.Model, tea.Cmd) {
	// Drag calculations depend on total height and may jump directly into the
	// stale final item, so reconcile before delegating any active drag update.
	var materializeCmd tea.Cmd
	if m.scrollview.IsDragging() {
		materializeCmd = m.materializeDeferredTailForInteraction()
	}
	// Streaming can advance geometry without View, even with no deferred tail.
	m.updateScrollState()
	m.syncTranscriptScrollbar()
	_, cmd := m.scrollview.UpdateMouse(msg)
	m.scrollOffset = m.scrollview.ScrollOffset()
	if m.isAtBottom() {
		m.userHasScrolled = false
	} else {
		m.userHasScrolled = true
		m.slack.reset()
	}
	return m, tea.Batch(materializeCmd, cmd)
}

// Focus gives focus to the component.
func (m *model) Focus() tea.Cmd {
	m.focused = true
	if m.work.enabled {
		m.updateScrollState()
	}
	// Start selection on the last assistant message for better UX
	m.selectedMessageIndex = m.findLastAssistantMessage()
	if m.selectedMessageIndex < 0 {
		// Fall back to last selectable if no assistant messages
		m.selectedMessageIndex = m.findLastSelectableMessage()
	}
	// Only invalidate the newly selected message
	if m.selectedMessageIndex >= 0 {
		m.invalidateItem(m.selectedMessageIndex)
	}
	m.renderDirty = true
	return nil
}

// Blur removes focus from the component
func (m *model) Blur() tea.Cmd {
	oldIndex := m.selectedMessageIndex
	m.focused = false
	m.selectedMessageIndex = -1
	// Only invalidate the previously selected message
	if oldIndex >= 0 {
		m.invalidateItem(oldIndex)
	}
	m.renderDirty = true
	return nil
}

// FocusAt gives focus and selects the message at the given screen coordinates.
func (m *model) FocusAt(x, y int) tea.Cmd {
	m.focused = true

	oldIndex := m.selectedMessageIndex

	line, _ := m.mouseToLineCol(x, y)
	msgIdx, _, materializeCmd := m.globalLineToMessageLine(line)
	if msgIdx >= 0 && m.isSelectableMessage(msgIdx) {
		m.selectedMessageIndex = msgIdx
	} else {
		m.selectedMessageIndex = m.findLastAssistantMessage()
		if m.selectedMessageIndex < 0 {
			m.selectedMessageIndex = m.findLastSelectableMessage()
		}
	}

	// Only invalidate the old and new selected messages
	if oldIndex >= 0 {
		m.invalidateItem(oldIndex)
	}
	if m.selectedMessageIndex >= 0 && m.selectedMessageIndex != oldIndex {
		m.invalidateItem(m.selectedMessageIndex)
	}
	m.renderDirty = true

	if m.messageTypeChanged(oldIndex, m.selectedMessageIndex) {
		return tea.Batch(materializeCmd, core.CmdHandler(messages.InvalidateStatusBarMsg{}))
	}
	return materializeCmd
}

// Bindings returns key bindings for the component
func (m *model) Bindings() []key.Binding {
	// Return editing bindings when inline editing is active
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

	// Only show edit binding when a user message with session position is selected
	if m.selectedMessageIndex >= 0 && m.selectedMessageIndex < len(m.messages) {
		msg := m.messages[m.selectedMessageIndex]
		if msg.Type == types.MessageTypeUser && msg.SessionPosition != nil {
			bindings = append(bindings, key.NewBinding(key.WithKeys("e"), key.WithHelp("e", "edit message")))
		}
	}

	return bindings
}

// Help returns the help information
func (m *model) Help() help.KeyMap {
	return core.NewSimpleHelp(m.Bindings())
}

// Message selection methods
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
		// User messages are selectable only if they have a session position (editable)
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
	if prevIndex := m.findPreviousSelectableMessage(m.selectedMessageIndex); prevIndex >= 0 {
		oldIndex := m.selectedMessageIndex
		m.selectedMessageIndex = prevIndex
		if oldIndex >= 0 {
			m.invalidateItem(oldIndex)
		}
		m.invalidateItem(prevIndex)
		m.renderDirty = true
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
	if nextIndex := m.findNextSelectableMessage(m.selectedMessageIndex); nextIndex >= 0 {
		oldIndex := m.selectedMessageIndex
		m.selectedMessageIndex = nextIndex
		if oldIndex >= 0 {
			m.invalidateItem(oldIndex)
		}
		m.invalidateItem(nextIndex)
		m.renderDirty = true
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
	if m.selectedMessageIndex < 0 || m.selectedMessageIndex >= len(m.messages) {
		return
	}

	// Ensure all items are rendered so lineOffsets and totalHeight are accurate
	m.updateScrollState()

	if m.selectedMessageIndex >= len(m.lineOffsets) {
		return
	}

	startLine := m.lineOffsets[m.selectedMessageIndex]

	var selectedHeight int
	if owner, grouped := m.compactWorkAnchor(m.selectedMessageIndex); grouped {
		startLine, selectedHeight = m.lineOffsets[owner], 1 // Focus the Work header.
	} else if m.selectedMessageIndex < len(m.views) {
		item := m.renderItem(m.selectedMessageIndex, m.views[m.selectedMessageIndex])
		selectedHeight = item.height
	}
	endLine := startLine + selectedHeight

	// Scroll to show the top of the selected message.
	// When messages are taller than the viewport, always anchor to the start
	// so the user sees the beginning of the message first.
	if startLine < m.scrollOffset || endLine > m.scrollOffset+m.bodyHeight() {
		m.setScrollOffset(startLine)
	}
}
