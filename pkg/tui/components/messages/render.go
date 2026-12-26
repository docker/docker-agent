package messages

import (
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/docker/docker-agent/pkg/lrucache"
	transfertask "github.com/docker/docker-agent/pkg/tools/builtin/transfertask/types"
	"github.com/docker/docker-agent/pkg/tui/components/message"
	"github.com/docker/docker-agent/pkg/tui/components/reasoningblock"
	"github.com/docker/docker-agent/pkg/tui/core/layout"
	"github.com/docker/docker-agent/pkg/tui/styles"
	"github.com/docker/docker-agent/pkg/tui/types"
)

// renderedItemsCacheSize is the initial bound on the number of message
// renderings cached in memory. The cache is grown to cover every item in the
// session before each full rebuild (see ensureAllItemsRendered): a cache
// smaller than the item count would miss on every entry of the sequential
// rebuild scan, re-parsing all markdown from scratch on each invalidation.
// Entry lines are shared with renderCache.lines, which already retains the
// whole rendered session, so growing the cache adds no meaningful memory.
const renderedItemsCacheSize = 500

// renderedItem represents a cached rendered message with position information.
type renderedItem struct {
	lines    []string // Pre-split rendered lines (shared with the joined renderCache.lines slice)
	segments *message.AssistantSegments
	height   int // Height in lines
}

func (item renderedItem) firstLine() string {
	if item.segments != nil {
		return item.segments.Header[0]
	}
	return item.lines[0]
}

func (item renderedItem) allLines() []string {
	if item.segments == nil {
		return item.lines
	}
	return slices.Concat(item.segments.Header, item.segments.Stable, item.segments.Tail)
}

type activeTranscriptSegments struct {
	index  int
	start  int
	header []string
	stable []string
	tail   []string
}

func (s *activeTranscriptSegments) height() int {
	if s == nil {
		return 0
	}
	return len(s.header) + len(s.stable) + len(s.tail)
}

func (s *activeTranscriptSegments) line(local int) string {
	if local < len(s.header) {
		return s.header[local]
	}
	local -= len(s.header)
	if local < len(s.stable) {
		return s.stable[local]
	}
	return s.tail[local-len(s.stable)]
}

// paletteGenerations identifies the colours cached renders embed. Captured is
// false until the first render records a baseline; that baseline needs no
// invalidation because nothing is cached under another palette yet.
type paletteGenerations struct {
	theme, agent uint64
	captured     bool
}

func (p *paletteGenerations) sync(theme, agent uint64) (themeChanged, changed bool) {
	if !p.captured {
		*p = paletteGenerations{theme: theme, agent: agent, captured: true}
		return false, false
	}
	themeChanged = theme != p.theme
	changed = themeChanged || agent != p.agent
	if changed {
		*p = paletteGenerations{theme: theme, agent: agent, captured: true}
	}
	return themeChanged, changed
}

// deferredTailState buffers streaming text chunks for an offscreen assistant
// message so markdown parsing and transcript splicing wait until the tail is
// scrolled into view or finalized. Embedded in model so reflection-based
// cross-package regression tests that read model.deferredTail keep working.
type deferredTailState struct {
	deferredTailIndex int
	deferredTail      []string
}

func newDeferredTailState() deferredTailState {
	return deferredTailState{deferredTailIndex: -1}
}

func (d *deferredTailState) hasDeferredTail() bool {
	return len(d.deferredTail) > 0
}

func (d *deferredTailState) deferredTailOwner() int {
	if !d.hasDeferredTail() {
		return -1
	}
	return d.deferredTailIndex
}

func (d *deferredTailState) bufferDeferredTail(index int, chunk string) {
	d.deferredTailIndex = index
	d.deferredTail = append(d.deferredTail, chunk)
}

func (d *deferredTailState) needsDeferredTailMaterialize(end int, lineOffsets []int) bool {
	if !d.hasDeferredTail() {
		return false
	}
	return d.deferredTailIndex < 0 || d.deferredTailIndex >= len(lineOffsets) || end > lineOffsets[d.deferredTailIndex]
}

func (d *deferredTailState) drainDeferredTail(existing string) (index int, merged string, ok bool) {
	if !d.hasDeferredTail() || d.deferredTailIndex < 0 {
		return -1, existing, false
	}
	var b strings.Builder
	b.Grow(len(existing) + deferredBytes(d.deferredTail))
	b.WriteString(existing)
	for _, chunk := range d.deferredTail {
		b.WriteString(chunk)
	}
	index = d.deferredTailIndex
	d.resetDeferredTail()
	return index, b.String(), true
}

func (d *deferredTailState) resetDeferredTail() {
	d.deferredTailIndex = -1
	d.deferredTail = nil
}

func deferredBytes(chunks []string) int {
	n := 0
	for _, chunk := range chunks {
		n += len(chunk)
	}
	return n
}

// renderCache owns the flattened transcript lines, per-item LRU cache,
// segmented active tail, line offsets, and palette generations.
type renderCache struct {
	lines          []string
	activeSegments *activeTranscriptSegments
	items          *lrucache.LRU[int, renderedItem]
	lineOffsets    []int
	totalHeight    int
	dirty          bool
	palette        paletteGenerations
}

func newRenderCache() renderCache {
	return renderCache{
		items: lrucache.New[int, renderedItem](renderedItemsCacheSize),
		dirty: true,
	}
}

func (c *renderCache) hasContent() bool {
	return len(c.lines) > 0 || c.activeSegments != nil
}

func (c *renderCache) markDirty() {
	c.dirty = true
}

func (c *renderCache) clearItems() {
	c.items.Clear()
}

func (c *renderCache) invalidateItem(index int) {
	c.items.Delete(index)
	c.dirty = true
}

func (c *renderCache) invalidateLines() {
	c.lines = nil
	c.lineOffsets = nil
	c.totalHeight = 0
	c.dirty = true
}

func (c *renderCache) invalidateAll() {
	c.items.Clear()
	c.invalidateLines()
}

func (c *renderCache) reset() {
	c.activeSegments = nil
	c.invalidateAll()
}

func (c *renderCache) line(global int, edit *inlineEditState) string {
	if global < 0 {
		return ""
	}
	if s := c.activeSegments; s != nil && global >= s.start && global < s.start+s.height() {
		return s.line(global - s.start)
	}
	if edit != nil && edit.msgIndex >= 0 && edit.msgIndex < len(c.lineOffsets) {
		if blinkLine, ok := edit.blinkLine(c.lineOffsets[edit.msgIndex], global); ok {
			return blinkLine
		}
	}
	if global < len(c.lines) {
		return c.lines[global]
	}
	return ""
}

func (c *renderCache) replaceTailSegmented(start int, active *activeTranscriptSegments) bool {
	if start < 0 || start > len(c.lines) {
		c.dirty = true
		return false
	}
	c.lines = c.lines[:start]
	c.activeSegments = active
	c.totalHeight = start + active.height()
	return true
}

func (c *renderCache) flattenActiveSegments(index int) (end int, flattened bool) {
	if c.activeSegments == nil || c.activeSegments.index != index {
		return 0, false
	}
	prefix := make([]string, 0, len(c.lines)+c.activeSegments.height())
	prefix = append(prefix, c.lines...)
	prefix = append(prefix, c.activeSegments.header...)
	prefix = append(prefix, c.activeSegments.stable...)
	prefix = append(prefix, c.activeSegments.tail...)
	c.lines = prefix
	c.activeSegments = nil
	return len(c.lines), true
}

func (c *renderCache) spliceLines(start, end int, itemLines []string, isTail bool) {
	// Replace the final item in place. It is normally the transcript suffix, so
	// reslicing avoids copying the entire historical prefix on every streamed
	// chunk; append only copies if the tail outgrows retained capacity.
	if isTail && end == len(c.lines) {
		c.lines = append(c.lines[:start], itemLines...)
		return
	}
	c.lines = slices.Concat(c.lines[:start], itemLines, c.lines[end:])
}

func (c *renderCache) shiftActiveSegments(after, delta int) {
	if c.activeSegments != nil && c.activeSegments.start > after {
		c.activeSegments.start += delta
	}
}

func (m *model) View() string {
	if len(m.messages) == 0 {
		return ""
	}

	m.updateScrollState()
	// Release the slack subscription once it's no longer needed. Starting it
	// is only done from Update via handleAnimationTick, where the returned
	// tea.Cmd can be propagated to actually schedule the next tick.
	m.viewport.slack.stopIfEmpty()

	if m.render.totalHeight == 0 {
		return ""
	}

	// Use virtual total height; a segmented active suffix is intentionally not
	// flattened into render.lines.
	totalLines := m.render.totalHeight + m.viewport.slack.lines
	if totalLines == 0 {
		return ""
	}

	startLine := m.viewport.scrollOffset
	anchor, block, rows := m.stickyWorkAtOffset(startLine)
	inset := rows.inset
	endLine := min(startLine+m.height-inset, totalLines)

	if startLine >= endLine {
		return ""
	}

	// Copy only the visible window to avoid mutating cached lines.
	// This is O(viewportHeight) instead of O(totalHeight).
	visibleLines := make([]string, endLine-startLine+inset)
	body := visibleLines[inset:]
	for i := startLine; i < endLine; i++ {
		body[i-startLine] = m.renderedLine(i)
	}

	if m.selection.active {
		body = m.applySelectionHighlight(body, startLine)
	}

	body = m.applyURLUnderline(body, startLine)
	copy(visibleLines[inset:], m.applyCopiedFlash(body, startLine))

	// Sync scroll state and delegate rendering to scrollview which guarantees
	// fixed-width padding, pinned scrollbar, and exact height. Selection and
	// URL-hover restyling preserve display width, so the scrollview can reuse
	// memoized line widths instead of re-measuring every visible line.
	m.syncTranscriptScrollbar()
	m.viewport.scrollview.SetPinnedTop(m.stickyUserMessageRow(startLine))
	if inset > 0 {
		visibleLines[0] = block.HeaderView()
		end := inset
		if rows.spacer {
			end--
		}
		for row := 1; row < end; row++ {
			visibleLines[row] = m.renderedLine(m.render.lineOffsets[anchor] + row)
		}
	}
	// Segmented active lines are not in scrollview's flattened content buffer,
	// so use its pre-sliced path. Selection/URL restyling already requires the
	// same viewport-local width work.
	if m.render.activeSegments != nil && !m.selection.active && !m.urls.active() && !m.copyFeedback.active() {
		contentWidth := m.contentWidth()
		for i, line := range visibleLines {
			switch width := ansi.StringWidth(line); {
			case width > contentWidth:
				visibleLines[i] = ansi.Truncate(line, contentWidth, "")
			case width < contentWidth:
				visibleLines[i] = line + strings.Repeat(" ", contentWidth-width)
			}
		}
		return m.viewport.scrollview.ViewWithPaddedLines(visibleLines)
	}
	return m.viewport.scrollview.ViewWithRestyledLines(visibleLines)
}

func (m *model) renderedLine(global int) string {
	return m.render.line(global, &m.inlineEdit)
}

func (m *model) materializeDeferredTail() tea.Cmd {
	owner := m.deferredTailOwner()
	if owner < 0 || owner >= len(m.messages) {
		return nil
	}
	index, merged, ok := m.drainDeferredTail(m.messages[owner].Content)
	if !ok {
		return nil
	}
	msg := m.messages[index]
	msg.Content = merged
	cmd := m.views[index].(message.Model).SetMessage(msg)
	m.refreshRenderedItem(index)
	m.invalidateView()
	return cmd
}

// materializeDeferredTailForRange reconciles stale geometry only when a
// requested viewport/overscan range can reach the deferred final item. The
// cached line offset is the start of that item and remains valid while chunks
// are deferred; if geometry has not been built yet, materialize conservatively.
//
//nolint:unparam // Range shape is kept explicit for viewport callers.
func (m *model) materializeDeferredTailForRange(start, end int) tea.Cmd {
	if !m.needsDeferredTailMaterialize(end, m.render.lineOffsets) {
		return nil
	}
	return m.materializeDeferredTail()
}

func (m *model) materializeDeferredTailForInteraction() tea.Cmd {
	if !m.hasDeferredTail() {
		return nil
	}
	cmd := m.materializeDeferredTail()
	m.updateScrollState()
	m.syncTranscriptScrollbar()
	return cmd
}

// FinalizeStream establishes the exact externally visible content boundary
// even when the user remains scrolled above the active response.
func (m *model) FinalizeStream() tea.Cmd {
	cmd := m.materializeDeferredTailForInteraction()
	// Display transforms receive is_streaming: replies that never got their
	// canonical message (cancellation, recovery) complete with the stream.
	m.completeReplies(func(*types.Message) bool { return true })
	return cmd
}

// refreshItems re-renders changed items. The live reply alone is spliced in
// cheaply; other changes, such as restored history or several completed
// segments, share one rebuild instead of copying the transcript per item.
func (m *model) refreshItems(changed []int) {
	if len(changed) == 1 && changed[0] == len(m.views)-1 {
		m.refreshRenderedItem(changed[0])
		m.invalidateView()
		return
	}
	for _, i := range changed {
		m.invalidateItem(i)
	}
}

func (m *model) shouldCacheMessage(index int) bool {
	if index < 0 || index >= len(m.messages) {
		return false
	}

	msg := m.messages[index]
	switch msg.Type {
	case types.MessageTypeToolCall:
		return msg.ToolStatus == types.ToolStatusCompleted ||
			msg.ToolStatus == types.ToolStatusError ||
			msg.ToolStatus == types.ToolStatusConfirmation
	case types.MessageTypeToolResult:
		return true
	case types.MessageTypeAssistant:
		return strings.Trim(msg.Content, "\r\n\t ") != "" || len(msg.AssistantMedia) > 0
	case types.MessageTypeAssistantReasoningBlock:
		// Cacheable once spinners/fades have settled. Content mutations go
		// through invalidateItem, which drops any stale entry.
		if index < len(m.views) {
			if block, ok := m.views[index].(*reasoningblock.Model); ok {
				return !block.NeedsTick()
			}
		}
		return false
	case types.MessageTypeUser:
		return true
	default:
		return false
	}
}

func (m *model) renderItem(index int, view layout.Model) renderedItem {
	// If this message is being inline edited, render the textarea instead.
	if m.inlineEdit.isEditing(index) {
		rendered := m.inlineEdit.render(m.contentWidth())
		var lines []string
		if rendered != "" {
			lines = strings.Split(strings.TrimSuffix(rendered, "\n"), "\n")
		}
		return renderedItem{lines: lines, height: len(lines)}
	}

	isSelected := m.focus.isSelected(index)
	isHovered := m.focus.isHovered(index)

	switch v := view.(type) {
	case message.Model:
		v.SetSelected(isSelected)
		v.SetHovered(isHovered)
	case *reasoningblock.Model:
		v.SetSelected(isSelected)
	}

	shouldCache := !isSelected && !isHovered && m.shouldCacheMessage(index)
	if shouldCache {
		if cached, exists := m.render.items.Get(index); exists {
			return cached
		}
	}

	if v, ok := view.(message.Model); ok {
		if segments, ok := v.RenderedSegments(m.contentWidth()); ok {
			item := renderedItem{segments: &segments, height: len(segments.Header) + len(segments.Stable) + len(segments.Tail)}
			if shouldCache {
				m.render.items.Put(index, item)
			}
			return item
		}
	}
	rendered := view.View()
	var lines []string
	if rendered != "" {
		lines = strings.Split(strings.TrimSuffix(rendered, "\n"), "\n")
	}

	item := renderedItem{lines: lines, height: len(lines)}

	if shouldCache {
		m.render.items.Put(index, item)
	}

	return item
}

func (m *model) needsSeparator(index int) bool {
	next := m.nextOrdinarySource(index)
	if next >= len(m.messages) {
		return false
	}
	currentIsToolCall := m.messages[index].Type == types.MessageTypeToolCall
	nextIsToolCall := m.messages[next].Type == types.MessageTypeToolCall

	// Always add a separator before transfer_task, even between consecutive tool calls.
	if nextIsToolCall && m.messages[next].ToolCall.Function.Name == transfertask.ToolNameTransferTask {
		return true
	}

	return !currentIsToolCall || !nextIsToolCall
}

// refreshPaletteGenerations drops every cached render when the theme or the agent
// colours change, so a palette switch that bypasses ThemeChangedMsg stays correct.
func (m *model) refreshPaletteGenerations() {
	themeChanged, changed := m.render.palette.sync(styles.ThemeGeneration(), styles.AgentColorGeneration())
	if !changed {
		return
	}
	if themeChanged {
		m.toolRenderers.InvalidateCaches()
	}
	m.invalidateAllItems()
}

func (m *model) ensureAllItemsRendered() {
	m.refreshPaletteGenerations()
	if !m.render.dirty && m.render.hasContent() {
		if !m.inlineEdit.blinkDirty || m.refreshInlineEditBlink() {
			return
		}
	}
	m.inlineEdit.clearBlink()

	// A cache smaller than the item count would evict every entry during the
	// sequential scan below, making each rebuild a full re-render.
	m.render.items.EnsureCapacity(len(m.views))
	var anchor compactWorkAnchor
	if m.work.enabled {
		anchor = m.captureCompactWorkAnchor()
	}
	m.syncCompactWork()
	selectedWork, workSelected := m.compactWorkAnchor(m.focus.selectedIndex)
	m.work.ranges = m.work.ranges[:0]

	if len(m.views) == 0 {
		m.render.lines = nil
		m.render.totalHeight = 0
		m.render.lineOffsets = nil
		m.render.dirty = false
		return
	}

	// Cached heights avoid repeatedly growing the flattened history buffer.
	lineCapacity := len(m.views)
	m.render.items.Range(func(index int, item renderedItem) bool {
		if item.segments == nil || index != len(m.views)-1 {
			lineCapacity += item.height
		}
		return true
	})
	allLines := make([]string, 0, lineCapacity)
	m.render.activeSegments = nil
	offsets := make([]int, len(m.views))
	virtualHeight := 0

	if m.work.enabled {
		m.work.ends = slices.Grow(m.work.ends[:0], len(m.views))[:len(m.views)]
		clear(m.work.ends)
		m.work.offsets = m.work.offsets[:0]
		if len(m.work.order) > 0 {
			m.work.offsets = slices.Grow(m.work.offsets, len(m.views))[:len(m.views)]
		}
	}
	for position := range m.views {
		i := m.displaySource(position)
		if len(m.work.offsets) > 0 {
			m.work.offsets[position] = virtualHeight
		}
		offsets[i] = virtualHeight
		if m.work.transient != nil && i == m.work.transientSource {
			allLines = append(allLines, m.work.transient.HeaderView())
			virtualHeight++
			offsets[i] = virtualHeight
			if len(m.work.offsets) > 0 {
				m.work.offsets[position] = virtualHeight
			}
		}
		if m.hiddenWorkSource(i) {
			continue
		}
		var item renderedItem
		anchor, grouped := m.compactWorkAnchor(i)
		if grouped {
			if anchor != i {
				// Grouped rows render inside their Work block at the anchor.
				continue
			}
			block := m.work.blocks[i]
			block.SetSelected(m.focus.focused && workSelected && selectedWork == i)
			lines := block.TranscriptLines()
			item = renderedItem{lines: lines, height: len(lines)}
			m.work.ranges = append(m.work.ranges, compactWorkRange{anchor: i, start: virtualHeight, height: item.height, block: block})
		} else {
			item = m.renderItem(i, m.views[i])
		}
		if item.height == 0 {
			continue
		}
		if work := m.workBeforeReply(position); work >= 0 && !m.isWorkPreviewMargin(i, 0, item.firstLine()) && !blankTranscriptLine(allLines[len(allLines)-1]) {
			allLines = append(allLines, "")
			virtualHeight++
			offsets[i] = virtualHeight
			if len(m.work.offsets) > 0 {
				m.work.offsets[position] = virtualHeight
			}
		}
		if item.segments != nil && position == len(m.views)-1 {
			m.render.activeSegments = &activeTranscriptSegments{index: i, start: virtualHeight, header: item.segments.Header, stable: item.segments.Stable, tail: item.segments.Tail}
			virtualHeight += item.height
		} else {
			if item.segments != nil {
				allLines = append(allLines, item.segments.Header...)
				allLines = append(allLines, item.segments.Stable...)
				allLines = append(allLines, item.segments.Tail...)
			} else {
				allLines = append(allLines, item.lines...)
			}
			virtualHeight += item.height
		}

		if m.work.enabled {
			m.work.ends[i] = virtualHeight
		}
		if m.displayNeedsSeparator(position) {
			allLines = append(allLines, "")
			virtualHeight++
		}
	}

	m.render.lines = allLines
	m.render.lineOffsets = offsets
	m.render.totalHeight = virtualHeight
	m.urls.clearCache()
	m.render.dirty = false
	m.restoreCompactWorkAnchor(anchor)
}

// A caret phase changes styling, not text or geometry. Keep the flattened
// transcript immutable so the scrollview retains its memoized line widths.
func (m *model) refreshInlineEditBlink() bool {
	index := m.inlineEdit.msgIndex
	if index < 0 || index >= len(m.render.lineOffsets) {
		return false
	}
	start, end := m.render.lineOffsets[index], len(m.render.lines)
	if m.work.enabled {
		end = m.work.ends[index]
	} else if index+1 < len(m.render.lineOffsets) {
		// An edited user message is nonempty and always has a separator
		// when followed by another message.
		end = m.render.lineOffsets[index+1] - 1
	}
	item := m.renderItem(index, m.views[index])
	if item.height != end-start {
		return false
	}
	m.inlineEdit.blinkLines = item.lines
	m.inlineEdit.blinkDirty = false
	return true
}

func (m *model) refreshRenderedItem(index int) bool {
	if m.work.enabled && index >= 0 && index < len(m.work.sig) && index < len(m.messages) && index < len(m.views) && m.work.sig[index] != compactWorkSigOf(m.messages[index], m.views[index]) {
		m.invalidateItem(index)
		return false
	}
	wasAtBottom := m.isAtBottom()
	if _, grouped := m.compactWorkAnchor(index); grouped || (m.work.transient != nil && index == m.work.transientSource) || m.render.dirty || !m.render.hasContent() || len(m.render.lineOffsets) != len(m.views) || index < 0 || index >= len(m.views) {
		m.invalidateItem(index)
		return false
	}
	start := m.render.lineOffsets[index]
	end := m.render.totalHeight
	position := m.displayPosition(index)
	if m.work.enabled {
		end = m.work.ends[index]
	} else {
		if next := m.nextOrdinarySource(index); next < len(m.render.lineOffsets) {
			end = m.render.lineOffsets[next]
		}
		if m.needsSeparator(index) && end > start && m.renderedLine(end-1) == "" {
			end--
		}
	}
	m.render.items.Delete(index)
	item := m.renderItem(index, m.views[index])
	if m.inlineEdit.isEditing(index) {
		m.inlineEdit.clearBlink()
	}
	if work := m.workBeforeReply(position); work >= 0 {
		workEnd := m.work.ends[work]
		hadGap := workEnd < start
		needsGap := item.height > 0 && !m.isWorkPreviewMargin(index, 0, item.firstLine()) && !blankTranscriptLine(m.renderedLine(workEnd-1))
		if hadGap != needsGap {
			m.render.markDirty()
			return false
		}
	}
	if item.segments != nil && position == len(m.views)-1 {
		// The final assistant has exactly one line owner. It may previously have
		// been flattened (selection/full Render) or virtual (stream segmentation),
		// so discard every flattened line at and after its canonical offset before
		// installing the segmented representation.
		active := &activeTranscriptSegments{index: index, start: start, header: item.segments.Header, stable: item.segments.Stable, tail: item.segments.Tail}
		if !m.render.replaceTailSegmented(start, active) {
			return false
		}
		if m.work.enabled {
			m.work.ends[index] = m.render.totalHeight
		}
		m.clampScrollAfterRefresh(wasAtBottom)
		m.syncTranscriptScrollbar()
		m.urls.reset()
		return true
	}
	if start < 0 || end < start || end > len(m.render.lines) {
		m.render.markDirty()
		return false
	}
	// A fallback/full rendering replaces any segmented suffix.
	if flattenedEnd, ok := m.render.flattenActiveSegments(index); ok {
		end = flattenedEnd
	}
	// Every non-virtual item is flattened through the same line source used by a
	// full rebuild. RenderedSegments is available for historical assistants too;
	// splicing item.lines directly would therefore replace that message with zero
	// lines on hover and leave offsets/totalHeight pointing into blank space.
	itemLines := item.allLines()
	m.render.spliceLines(start, end, itemLines, index == len(m.views)-1)
	delta := item.height - (end - start)
	if m.work.enabled {
		m.work.ends[index] += delta
	}
	for p := position + 1; p < len(m.render.lineOffsets); p++ {
		i := m.displaySource(p)
		m.render.lineOffsets[i] += delta
		if m.work.enabled && m.work.ends[i] != 0 {
			m.work.ends[i] += delta
		}
		if len(m.work.offsets) != 0 {
			m.work.offsets[p] += delta
		}
	}
	for i := range m.work.ranges {
		if m.work.ranges[i].start > start {
			m.work.ranges[i].start += delta
		}
	}
	m.render.shiftActiveSegments(start, delta)
	m.render.totalHeight += delta
	m.clampScrollAfterRefresh(wasAtBottom)
	m.syncTranscriptScrollbar()
	m.urls.reset()
	return true
}

func (m *model) clampScrollAfterRefresh(wasAtBottom bool) {
	maxOffset := max(0, m.totalScrollableHeight()-m.height)
	if wasAtBottom && !m.viewport.userHasScrolled {
		m.viewport.scrollOffset = maxOffset
	} else {
		m.viewport.scrollOffset = min(m.viewport.scrollOffset, maxOffset)
	}
}

func (m *model) refreshHoverItems(indices ...int) {
	for _, index := range indices {
		if index >= 0 {
			m.refreshRenderedItem(index)
		}
	}
}

func (m *model) invalidateItem(index int) {
	// Delete unconditionally: cacheability is state-dependent (e.g. a settled
	// reasoning block becomes animated again), so gating the delete on
	// shouldCacheMessage could leave a stale entry behind.
	m.render.invalidateItem(index)
	m.invalidateCompactWorkSource(index)
	m.invalidateView()
}

func (m *model) invalidateAllItems() {
	m.render.clearItems()
	for _, block := range m.work.identities {
		block.Invalidate()
	}
	m.invalidateLines()
}

func (m *model) invalidateLines() {
	m.render.invalidateLines()
	m.urls.clearCache()
	m.invalidateView()
}
