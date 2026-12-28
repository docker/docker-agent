package messages

import (
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/lrucache"
	"github.com/docker/docker-agent/pkg/markdowntransform"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tools"
	handoff "github.com/docker/docker-agent/pkg/tools/builtin/handoff/types"
	"github.com/docker/docker-agent/pkg/tui/animation"
	"github.com/docker/docker-agent/pkg/tui/components/message"
	"github.com/docker/docker-agent/pkg/tui/components/reasoningblock"
	"github.com/docker/docker-agent/pkg/tui/components/scrollview"
	"github.com/docker/docker-agent/pkg/tui/components/tool"
	"github.com/docker/docker-agent/pkg/tui/components/workblock"
	"github.com/docker/docker-agent/pkg/tui/core/layout"
	tuiimage "github.com/docker/docker-agent/pkg/tui/image"
	"github.com/docker/docker-agent/pkg/tui/messages"
	"github.com/docker/docker-agent/pkg/tui/service"
	"github.com/docker/docker-agent/pkg/tui/types"
)

// ToggleHideToolResultsMsg triggers hiding/showing tool results
type ToggleHideToolResultsMsg struct{}

// SessionState is the session-state surface the message list depends on:
// read access for rendering, plus the two mutations the component performs.
// *service.SessionState satisfies it; embedders outside the full TUI can
// provide their own implementation.
type SessionState interface {
	service.SessionStateReader
	SetPreviousMessage(msg *types.Message)
	ToggleHideToolResults()
}

var (
	_ SessionState = (*service.SessionState)(nil)
	_ SessionState = (*service.EmbeddedSessionState)(nil)
)

type toggleableView interface {
	IsToggleLine(lineIdx int) bool
	Toggle()
}

// Model represents a chat message list component
type Model interface {
	// SetCompactWorkLog groups agent activity into compact Work blocks, or restores
	// the ungrouped transcript. Off by default.
	SetCompactWorkLog(enabled bool) tea.Cmd
	// SetWorkStatus reports whether the latest exchange is working and how long the
	// finished one took. Work headers show it only while Work is grouped.
	SetWorkStatus(active bool, elapsed time.Duration) tea.Cmd
	// SetVisibleReplies sets how many prose answers per exchange stay visible.
	SetVisibleReplies(policy messages.VisibleReplies) tea.Cmd
	layout.Model
	layout.Sizeable
	layout.Focusable

	// SetToolRenderers must be called before adding messages.
	SetToolRenderers(registry *tool.Registry)
	// SetMarkdownDisplay must be called before adding messages.
	SetMarkdownDisplay(display *markdowntransform.Display)
	// RefreshMarkdown applies completed display transforms. The returned
	// image loads must be routed back to this component.
	RefreshMarkdown() []tea.Cmd
	layout.Help
	layout.Positionable

	AddUserMessage(content string) tea.Cmd
	AddLoadingMessage(description string) tea.Cmd
	ReplaceLoadingWithUser(content string, sessionPos int) tea.Cmd
	AddErrorMessage(content string) tea.Cmd
	AddAssistantMessage(sender, label string) tea.Cmd
	AddCancelledMessage() tea.Cmd
	AddWelcomeMessage(content string) tea.Cmd
	AddOrUpdateToolCall(agentName string, toolCall tools.ToolCall, toolDef tools.Tool, status types.ToolStatus) tea.Cmd
	RemoveToolCalls(toolCallIDs []string)
	AppendToolOutput(msg *runtime.ToolCallOutputEvent) tea.Cmd
	AddToolResult(msg *runtime.ToolCallResponseEvent, status types.ToolStatus) tea.Cmd
	AppendToLastMessage(agentName, content string) tea.Cmd
	AppendAssistantContent(sessionID, messageID, agentName, content string) tea.Cmd
	AppendReasoningContent(sessionID, messageID, agentName, content string) tea.Cmd
	ResetReasoningContent(sessionID, messageID, agentName string) tea.Cmd
	ReconcileAssistantContent(sessionID, messageID, agentName, content string) tea.Cmd
	// CompleteSession ends streaming for the replies of a session whose last
	// stream stopped.
	CompleteSession(sessionID string) tea.Cmd
	CompleteStreamReplies(sessionID string, messageIDs map[string]struct{}) tea.Cmd
	AppendAssistantMediaContent(sessionID, messageID, agentName string, media []types.AssistantMedia) tea.Cmd
	AdoptAssistantMediaIdentity(sessionID, messageID, agentName string, media []types.AssistantMedia)
	// BreakMessageGroup prevents merging across streams without flushing deferred content.
	BreakMessageGroup()
	// AppendAssistantMedia attaches generated media to the agent's current
	// assistant message (or starts a media-only one), so it renders in the
	// same assistant turn as the streamed text.
	AppendAssistantMedia(agentName string, media []types.AssistantMedia) tea.Cmd
	// UpdateAssistantMedia replaces previously attached media items —
	// wherever they sit in the list — with the given resolved items, matched
	// by types.AssistantMedia.ID. Items with unknown or zero IDs are
	// ignored, so a stale asynchronous result is harmless.
	UpdateAssistantMedia(media []types.AssistantMedia) tea.Cmd
	AppendReasoning(agentName, content string) tea.Cmd
	AddShellOutputMessage(content string) tea.Cmd
	// AddAgentReturn appends the UI-only "child returned control to parent"
	// delegation transition. It is never persisted, so it does not reappear
	// when the session is reloaded.
	AddAgentReturn(fromAgent, toAgent string) tea.Cmd
	AddRoutingDecision(decision *session.RoutingDecision) tea.Cmd
	AddAgentDelegation(fromAgent, toAgent string)
	// LoadFromSession rebuilds the list from a persisted session.
	// generatedMedia carries the restored generated-media items to attach,
	// keyed by the owning message's index in sess.Messages; nil when the
	// caller cannot resolve generated media.
	LoadFromSession(sess *session.Session, generatedMedia map[int][]types.AssistantMedia) tea.Cmd

	// StopAnimations unregisters every view from the animation coordinator.
	// Call it when the list is discarded or its host view goes away, so
	// abandoned spinners do not keep the tick stream alive.
	StopAnimations()

	RemoveSpinner()
	ScrollToBottom() tea.Cmd
	// FinalizeStream materializes any offscreen active tail before stream
	// completion/cancellation makes message content externally observable.
	FinalizeStream() tea.Cmd
	AdjustBottomSlack(delta int)
	// VisualGeneration increments only when Update changes rendered output.
	VisualGeneration() uint64

	// MessageTypeCount returns how many messages currently in the list have
	// the given type. Read-only introspection for callers (e.g. tests) that
	// need to observe real list state rather than trust a call was made.
	MessageTypeCount(t types.MessageType) int
	// Empty reports whether the list holds no messages, without rendering.
	Empty() bool

	FadeOutScrollbar() tea.Cmd
	ScrollbarOpacity() float64
	// IsScrollbarDragging returns true when the scrollbar thumb is being dragged.
	IsScrollbarDragging() bool

	// IsSelecting returns true while a text-selection drag is in progress.
	IsSelecting() bool

	// IsMouseOnScrollbar returns true when the given screen coordinates are on the scrollbar.
	IsMouseOnScrollbar(x, y int) bool

	// Inline editing methods
	StartInlineEdit(msgIndex, sessionPosition int, content string) tea.Cmd
	CancelInlineEdit() tea.Cmd
	IsInlineEditing() bool

	// FocusAt gives focus and selects the message at the given screen coordinates.
	// Falls back to the default Focus behavior if no message is found at that position.
	FocusAt(x, y int) tea.Cmd
}

// blockIDCounter generates unique IDs for reasoning blocks.
var blockIDCounter atomic.Uint64

func nextBlockID() string {
	id := blockIDCounter.Add(1)
	return "block-" + strconv.FormatUint(id, 10)
}

// model implements Model
type model struct {
	markdown      *markdowntransform.Display
	toolRenderers *tool.Registry
	ar            *animation.Runtime
	messages      []*types.Message
	views         []layout.Model
	liveStart     int
	groupStart    int // Earliest message eligible for same-stream appends.
	width         int // Full width including scrollbar space
	height        int

	// Height tracking system fields
	scrollOffset   int // Current scroll position in lines
	slack          bottomSlackState
	renderedLines  []string                         // Cached flattened content excluding a segmented active suffix
	activeSegments *activeTranscriptSegments        // Segmented final assistant item while visibly streaming
	renderedItems  *lrucache.LRU[int, renderedItem] // LRU cache of rendered items (bounded to renderedItemsCacheSize)
	urlSpans       *urlSpanCache                    // Cached URL spans per rendered line
	lineOffsets    []int                            // Prefix-sum: lineOffsets[i] = starting global line of view i
	totalHeight    int                              // Total height of all content in lines
	renderDirty    bool                             // True when rendered content needs rebuild

	visualGeneration uint64

	selection selectionState

	sessionState SessionState
	scrollview   *scrollview.Model

	xPos, yPos int

	// User scroll state
	userHasScrolled bool // True when user manually scrolls away from bottom
	deferredTail    deferredTailState

	// Message selection state
	selectedMessageIndex int  // Index of selected message (-1 = no selection)
	focused              bool // Whether the messages component is focused

	// Inline editing state
	inlineEdit inlineEditState

	// Hover state for showing action labels (copy, edit) on messages
	hoveredMessageIndex int // Index of message under mouse (-1 = none)

	// work is the display-only compact Work projection; off by default.
	work         compactWork
	ordinaryOnly map[*types.Message]bool
	palette      paletteGenerations

	// Transient "copied" confirmation over the last clicked copy label
	copiedFlash    *copiedFlash
	copiedFlashSeq int

	// Hovered URL for underline-on-hover effect (nil = no URL hovered)
	hoveredURL *hoveredURL
}

type Option func(*model)

// SetMarkdownDisplay must be called before adding messages.
func (m *model) SetMarkdownDisplay(display *markdowntransform.Display) {
	m.markdown = display
}

// WithToolRenderers supplies the registry used for tools, including reasoning blocks.
func WithToolRenderers(registry *tool.Registry) Option {
	return func(m *model) { m.SetToolRenderers(registry) }
}

// SetToolRenderers must be called before adding messages.
func (m *model) SetToolRenderers(registry *tool.Registry) {
	if registry != nil {
		m.toolRenderers = registry
	}
}

// New creates a new message list component
func New(ar *animation.Runtime, sessionState SessionState, opts ...Option) Model {
	return newModel(ar, 120, 24, sessionState, opts...)
}

// NewScrollableView creates a simple scrollable view for displaying messages in dialogs
// This is a lightweight version that doesn't require app or session state management
func NewScrollableView(ar *animation.Runtime, width, height int, sessionState SessionState, opts ...Option) Model {
	return newModel(ar, width, height, sessionState, opts...)
}

func newModel(ar *animation.Runtime, width, height int, sessionState SessionState, opts ...Option) *model {
	sv := scrollview.New(
		scrollview.WithReserveScrollbarSpace(true),
	)
	sv.SetSize(width, height)
	if ar == nil {
		panic("messages: nil animation runtime")
	}
	sv.SetAnimationRuntime(ar)
	m := &model{
		toolRenderers:        tool.NewRegistry(),
		ar:                   ar,
		slack:                newBottomSlackState(ar),
		width:                width,
		height:               height,
		renderedItems:        lrucache.New[int, renderedItem](renderedItemsCacheSize),
		urlSpans:             newURLSpanCache(),
		sessionState:         sessionState,
		scrollview:           sv,
		deferredTail:         newDeferredTailState(),
		selectedMessageIndex: -1,
		inlineEdit:           newInlineEditState(),
		hoveredMessageIndex:  -1,
		renderDirty:          true,
	}
	for _, opt := range opts {
		opt(m)
	}
	return m
}

// Init initializes the component
func (m *model) Init() tea.Cmd {
	var cmds []tea.Cmd
	for _, view := range m.views {
		if cmd := view.Init(); cmd != nil {
			cmds = append(cmds, cmd)
		}
	}
	return tea.Batch(cmds...)
}

// RefreshMarkdown re-renders views whose transformed Markdown changed and
// returns one command per view loading the images it now references.
func (m *model) RefreshMarkdown() []tea.Cmd {
	var changed []int
	var loads []tea.Cmd
	for i, view := range m.views {
		mv, ok := view.(message.Model)
		if !ok {
			continue
		}
		refreshed, load := mv.RefreshMarkdown()
		if !refreshed {
			continue
		}
		changed = append(changed, i)
		if load != nil {
			loads = append(loads, load)
		}
	}
	m.refreshItems(changed)
	return loads
}

func (m *model) updateImageTarget(target message.Model, msg tea.Msg) (layout.Model, tea.Cmd) {
	for i, view := range m.views {
		if view != target {
			continue
		}
		updated, cmd := view.Update(msg)
		m.views[i] = updated
		m.invalidateItem(i)
		return m, cmd
	}
	return m, nil
}

// Update handles messages and updates the component state
func (m *model) Update(msg tea.Msg) (layout.Model, tea.Cmd) {
	var cmds []tea.Cmd
	animatedBeforeTick := false
	if _, ok := msg.(animation.TickMsg); ok {
		animatedBeforeTick = m.hasAnimatedContent()
	}

	if target, ok := message.ImageLoadTarget(msg); ok {
		return m.updateImageTarget(target, msg)
	}

	switch msg := msg.(type) {
	case *runtime.SessionRecoveredEvent:
		finalizeCmd := m.FinalizeStream()
		m.removeSpinner()
		m.removePendingToolCallMessages()
		m.stopReasoningBlockAnimations()
		return m, finalizeCmd
	case messages.StreamCancelledMsg:
		finalizeCmd := m.FinalizeStream()
		m.removeSpinner()
		m.removePendingToolCallMessages()
		m.stopReasoningBlockAnimations()
		return m, finalizeCmd

	case tea.WindowSizeMsg:
		cmds = append(cmds, m.SetSize(msg.Width, msg.Height))

	case tea.MouseClickMsg:
		return m.handleMouseClick(msg)

	case tea.MouseMotionMsg:
		return m.handleMouseMotion(msg)

	case tea.MouseReleaseMsg:
		return m.handleMouseRelease(msg)

	case messages.WheelCoalescedMsg:
		if m.work.enabled && msg.Delta != 0 && msg.X >= m.xPos && msg.X < m.xPos+m.contentWidth() && msg.Y >= m.yPos && msg.Y < m.yPos+m.height {
			line, col := m.mouseToLineCol(msg.X, msg.Y)
			if row, ok := m.compactWorkRowAt(line); ok && row.block.WheelAt(row.local, col, msg.Delta*wheelScrollAmount*defaultScrollAmount) {
				m.invalidateItem(row.source)
				return m, row.block.TakeAnimationCmd()
			}
		}
		before := m.scrollOffset
		cmd := m.scrollByWheel(msg.Delta)
		cmd = m.revealAfterScroll(before, cmd)
		return m, cmd

	case AutoScrollTickMsg:
		if m.selection.mouseButtonDown && m.selection.active {
			cmd := m.autoScroll()
			return m, cmd
		}
		return m, nil

	case DebouncedCopyMsg:
		cmd := m.handleDebouncedCopy(msg)
		return m, cmd

	case copiedFlashExpiredMsg:
		m.handleCopiedFlashExpired(msg)
		return m, nil

	case scrollToBottomMsg:
		if !m.userHasScrolled {
			cmd := m.scrollToBottom()
			return m, cmd
		}
		return m, nil

	case messages.ToggleDiffViewMsg:
		m.invalidateAllItems()
		return m, nil

	case ToggleHideToolResultsMsg:
		m.sessionState.ToggleHideToolResults()
		m.invalidateAllItems()
		return m, nil

	case messages.ImageRenderingChangedMsg:
		m.invalidateAllItems()

	case messages.ThemeChangedMsg:
		// Theme changed - invalidate all render caches
		m.invalidateAllItems()
		m.toolRenderers.InvalidateCaches()
		m.inlineEdit.applyTheme()
		for i, view := range m.views {
			updatedView, cmd := view.Update(msg)
			m.views[i] = updatedView
			if cmd != nil {
				cmds = append(cmds, cmd)
			}
		}
		return m, tea.Batch(cmds...)

	case animation.TickMsg:
		m.scrollview.UpdateScrollbarAnimation(msg)
		// Child owners mark the shared tick dirty only at visible frame
		// boundaries. Invalidate after fanout below.

	case tea.PasteMsg:
		// Insert paste content into the inline edit textarea
		if m.inlineEdit.insertPaste(msg.Content) {
			m.invalidateItem(m.inlineEdit.msgIndex)
			m.renderDirty = true
		}
		return m, nil

	case tea.KeyPressMsg:
		before := m.scrollOffset
		model, cmd := m.handleKeyPress(msg)
		return model, m.revealAfterScroll(before, cmd)
	}

	// Forward updates to all message views. Track grouped views that change on a
	// tick without returning a command, including the last frame of a fade.
	tick, isTick := msg.(animation.TickMsg)
	for i, view := range m.views {
		workAnimating := isTick && m.compactWorkSourceAnimating(i)
		updatedView, cmd := view.Update(msg)
		m.views[i] = updatedView
		if cmd != nil {
			cmds = append(cmds, cmd)
		}
		if cmd != nil || (workAnimating && tick.Dirty()) {
			m.invalidateCompactWorkSource(i)
			m.renderDirty = true
		}
	}

	if isTick && m.work.enabled {
		cmds = append(cmds, m.updateCompactWork(tick))
	}

	// On animation ticks, decay leftover bottom slack and keep the slack
	// subscription in sync so empty lines don't persist after thinking text
	// fades out. Must run after children update so reasoning blocks have
	// applied their fade state, and before tui.go's HasActive() check so the
	// subscription is registered when the next tick is scheduled.
	if isTick {
		cmds = append(cmds, m.handleAnimationTick(tick))
		// Tick dirtiness is program-wide. Do not rebuild the entire transcript
		// merely because the root/sidebar spinner advanced; only message-owned
		// animated content can change this component's lines.
		if tick.Dirty() && (animatedBeforeTick || m.hasAnimatedContent()) {
			m.renderDirty = true
		}
	}

	return m, tea.Batch(cmds...)
}

// SetSize sets the dimensions of the component
func (m *model) SetSize(width, height int) tea.Cmd {
	if m.width == width && m.height == height {
		return nil // Dimensions unchanged — skip expensive cache invalidation
	}
	var anchor compactWorkAnchor
	if m.work.enabled {
		anchor = m.captureCompactWorkAnchor()
	}
	widthChanged := m.width != width
	m.width = width
	m.height = height

	m.scrollview.SetSize(width, height)
	contentWidth := m.contentWidth()
	for i, view := range m.views {
		width := contentWidth
		if _, grouped := m.compactWorkAnchor(i); grouped {
			width = workblock.SourceContentWidth(width)
		}
		view.SetSize(width, 0)
	}

	// Height changes affect the viewport, not the cached message renderings.
	if widthChanged {
		m.renderedItems.Clear()
	}
	m.invalidateLines()
	if anchor.source != nil {
		m.updateScrollState()
		m.restoreCompactWorkAnchor(anchor)
	}
	m.visualGeneration++
	return nil
}

func (m *model) SetPosition(x, y int) tea.Cmd {
	if m.xPos == x && m.yPos == y {
		return nil
	}
	m.xPos = x
	m.yPos = y
	m.scrollview.SetPosition(x, y)
	m.visualGeneration++
	return nil
}

// GetSize returns the current dimensions
func (m *model) GetSize() (width, height int) {
	return m.width, m.height
}

func (m *model) VisualGeneration() uint64 { return m.visualGeneration }

// finalizePreviousMessageView releases per-message render state on the most
// recent message.Model view (if any) before a new top-level entry is
// appended. The renderCache and IncrementalRenderer are pure caches — dropping
// them prevents long sessions from accumulating O(N) retained render state
// for messages that are no longer streaming, while View() lazily rebuilds
// them if the message is ever re-rendered.
func (m *model) finalizePreviousMessageView() {
	if index := m.lastOrdinarySource(); index >= 0 {
		if mv, ok := m.views[index].(message.Model); ok {
			mv.Finalize()
		}
	}
}

// Message management methods
func (m *model) AddUserMessage(content string) tea.Cmd {
	return m.addMessage(types.User(content))
}

func (m *model) AddLoadingMessage(description string) tea.Cmd {
	return m.addMessage(types.Loading(description))
}

func (m *model) ReplaceLoadingWithUser(content string, sessionPos int) tea.Cmd {
	for i := range slices.Backward(m.messages) {
		if m.messages[i].Type != types.MessageTypeLoading {
			continue
		}
		if i < m.groupStart {
			m.groupStart--
		}
		m.messages = slices.Delete(m.messages, i, i+1)
		if i < len(m.views) {
			m.views = slices.Delete(m.views, i, i+1)
		}
		m.invalidateAllItems()
		break
	}
	msg := types.User(content)
	if sessionPos >= 0 {
		pos := sessionPos
		msg.SessionPosition = &pos
	}
	return m.addMessage(msg)
}

func (m *model) AddErrorMessage(content string) tea.Cmd {
	m.removeSpinner()
	return m.addMessage(types.Error(content))
}

func (m *model) AddShellOutputMessage(content string) tea.Cmd {
	return m.addMessage(types.ShellOutput(content))
}

func (m *model) AddAgentReturn(fromAgent, toAgent string) tea.Cmd {
	if fromAgent == "" || toAgent == "" {
		return nil
	}
	if m.work.enabled {
		m.finishReasoningPreview(fromAgent, "", "")
	}
	return m.addBeforePendingSpinner(types.AgentReturn(fromAgent, toAgent))
}

func (m *model) AddRoutingDecision(decision *session.RoutingDecision) tea.Cmd {
	if msg := handoffMessage(decision); msg != nil {
		cmd := m.addBeforePendingSpinner(msg)
		m.addWorkTransition(types.MessageTypeAgentHandoff, decision.FromAgent, decision.ToAgent)
		return cmd
	}
	return nil
}

func handoffMessage(d *session.RoutingDecision) *types.Message {
	if d == nil || d.FromAgent == "" || d.ToAgent == "" || d.FromAgent == d.ToAgent {
		return nil
	}
	args, _ := json.Marshal(handoff.Args{Agent: d.ToAgent})
	call := tools.ToolCall{
		ID:       "route:" + d.ID,
		Function: tools.FunctionCall{Name: handoff.ToolNameHandoff, Arguments: string(args)},
	}
	return types.ToolCallMessage(d.FromAgent, call, tools.Tool{Name: handoff.ToolNameHandoff}, types.ToolStatusCompleted)
}

// Keep any pending-response spinner at the tail, where RemoveSpinner expects it.
func (m *model) addBeforePendingSpinner(msg *types.Message) tea.Cmd {
	var trailingSpinner *types.Message
	if last := m.lastMessage(); last != nil && last.Type == types.MessageTypeSpinner {
		trailingSpinner = last
		m.removeSpinner()
	}
	cmds := []tea.Cmd{m.addMessage(msg)}
	if trailingSpinner != nil {
		cmds = append(cmds, m.addMessage(types.SpinnerLabeled(trailingSpinner.Sender, trailingSpinner.Content)))
	}
	return tea.Batch(cmds...)
}

func (m *model) AddAssistantMessage(sender, label string) tea.Cmd {
	m.removeSpinner()
	if label == "" {
		return m.addMessage(types.Spinner())
	}
	return m.addMessage(types.SpinnerLabeled(sender, label))
}

func (m *model) AddCancelledMessage() tea.Cmd {
	m.finalizePreviousMessageView()
	msg := types.Cancelled()
	m.messages = append(m.messages, msg)
	view := m.createMessageView(msg)
	m.views = append(m.views, view)
	m.renderDirty = true
	return view.Init()
}

func (m *model) AddWelcomeMessage(content string) tea.Cmd {
	if content == "" || len(m.views) > 0 {
		return nil
	}
	msg := types.Welcome(content)
	m.messages = append(m.messages, msg)
	view := m.createMessageView(msg)
	m.views = append(m.views, view)
	m.renderDirty = true
	return view.Init()
}

func (m *model) addMessage(msg *types.Message) tea.Cmd {
	if msg.Type == types.MessageTypeUser {
		m.finishReasoningPreview("", "", "")
	}
	m.clearSelection()
	shouldAutoScroll := !m.userHasScrolled

	m.finalizePreviousMessageView()
	m.messages = append(m.messages, msg)
	view := m.createMessageView(msg)
	m.sessionState.SetPreviousMessage(msg)
	m.views = append(m.views, view)
	m.renderDirty = true
	m.invalidateView()

	var cmds []tea.Cmd
	if initCmd := view.Init(); initCmd != nil {
		cmds = append(cmds, initCmd)
	}
	if shouldAutoScroll {
		cmds = append(cmds, func() tea.Msg {
			return scrollToBottomMsg{}
		})
	}

	return tea.Batch(cmds...)
}

func replayToolCalls(assistant *session.Message, following []session.Item) []*types.Message {
	calls := make([]*types.Message, 0, len(assistant.Message.ToolCalls))
	pending := make(map[string][]*types.Message)
	for index, call := range assistant.Message.ToolCalls {
		var def tools.Tool
		if index < len(assistant.Message.ToolDefinitions) {
			def = assistant.Message.ToolDefinitions[index]
		}
		if def.Name == "" && call.Function.Name == handoff.ToolNameHandoff {
			def.Name = call.Function.Name
		}
		msg := types.ToolCallMessage(assistant.AgentName, call, def, types.ToolStatusCompleted)
		calls = append(calls, msg)
		if call.ID != "" {
			pending[call.ID] = append(pending[call.ID], msg)
		}
	}

	for _, item := range following {
		if item.Message == nil || item.Message.Implicit {
			continue
		}
		result := &item.Message.Message
		switch result.Role {
		case chat.MessageRoleUser, chat.MessageRoleAssistant:
			return calls
		case chat.MessageRoleTool:
			queue := pending[result.ToolCallID]
			if len(queue) == 0 {
				continue
			}
			msg := queue[0]
			pending[result.ToolCallID] = queue[1:]
			msg.Content = strings.ReplaceAll(result.Content, "\t", "    ")
			msg.ToolResult = &tools.ToolCallResult{IsError: result.IsError, Meta: result.ToolResultMeta}
			if result.IsError {
				msg.SetToolStatus(types.ToolStatusError)
			}
		}
	}
	return calls
}

func (m *model) LoadFromSession(sess *session.Session, generatedMedia map[int][]types.AssistantMedia) tea.Cmd {
	m.groupStart = 0
	appendSessionMessage := func(msg *types.Message, view layout.Model) {
		m.messages = append(m.messages, msg)
		m.views = append(m.views, view)
		if !compactOnly(msg) {
			m.sessionState.SetPreviousMessage(msg)
		}
	}
	var replayBoundary *types.Message
	var ordinaryReasoning, compactReasoning *reasoningblock.Model

	// getOrCreateReasoningBlock returns an existing reasoning block for the agent if the
	// last message is one, otherwise creates a new one. This combines consecutive
	// reasoning/tool messages from the same agent into a single block.
	getOrCreateReasoningBlock := func(agentName string) *reasoningblock.Model {
		if lastIdx := m.lastOrdinarySource(); lastIdx >= 0 {
			lastMsg := m.messages[lastIdx]
			if lastMsg.Type == types.MessageTypeAssistantReasoningBlock && lastMsg.Sender == agentName {
				if block, ok := m.views[lastIdx].(*reasoningblock.Model); ok {
					if m.lastMessage() == replayBoundary {
						ordinaryReasoning, compactReasoning = m.splitReplayReasoning(lastIdx, block)
					}
					return block
				}
			}
		}

		// Create new reasoning block
		ordinaryReasoning, compactReasoning = nil, nil
		block := reasoningblock.New(m.ar, nextBlockID(), agentName, m.sessionState, reasoningblock.WithToolRenderers(m.toolRenderers))
		block.SetSize(m.contentWidth(), 0)

		blockMsg := &types.Message{
			Type:   types.MessageTypeAssistantReasoningBlock,
			Sender: agentName,
		}
		appendSessionMessage(blockMsg, block)
		return block
	}

	m.StopAnimations()
	m.releaseCompactWork()
	enabled, replies := m.work.enabled, m.work.replies
	m.work = compactWork{enabled: enabled, replies: replies}
	if enabled {
		m.work.durations = make(map[*types.Message]time.Duration)
		m.work.activity = m.ar.Subscribe()
	}
	m.messages = nil
	m.views = nil
	m.ordinaryOnly = nil
	m.activeSegments = nil
	m.invalidateAllItems()
	m.scrollOffset = 0
	m.slack.reset()
	m.selectedMessageIndex = -1
	m.hoveredMessageIndex = -1
	m.hoveredURL = nil

	var cmds []tea.Cmd

	for pos, item := range sess.Messages {
		if msg := handoffMessage(item.RoutingDecision); msg != nil {
			appendSessionMessage(msg, m.createToolCallView(msg))
			m.addWorkTransition(types.MessageTypeAgentHandoff, item.RoutingDecision.FromAgent, item.RoutingDecision.ToAgent)
			replayBoundary = m.lastMessage()
			continue
		}
		if item.IsError() {
			errMsg := types.Error(item.Error.Message)
			appendSessionMessage(errMsg, m.createMessageView(errMsg))
			continue
		}
		if !item.IsMessage() {
			continue
		}

		smsg := item.Message
		if smsg.Implicit {
			continue
		}

		switch smsg.Message.Role {
		case chat.MessageRoleUser:
			replayBoundary = nil
			msg := types.User(smsg.Message.Content)
			msgPos := pos
			msg.SessionPosition = &msgPos
			appendSessionMessage(msg, m.createMessageView(msg))
		case chat.MessageRoleAssistant:
			hasReasoning := smsg.Message.ReasoningContent != ""
			visibleContent := chat.VisibleAssistantContent(smsg.Message.Content)
			hasContent := visibleContent != ""
			hasToolCalls := len(smsg.Message.ToolCalls) > 0
			var reasoningBlock *reasoningblock.Model

			// Step 1: Handle reasoning content - only create/extend a reasoning block if there's actual reasoning
			if hasReasoning {
				reasoningBlock = getOrCreateReasoningBlock(smsg.AgentName)
				reasoningBlock.AppendReasoning(smsg.Message.ReasoningContent)
				// Update the message content for copying
				lastIdx := m.lastOrdinarySource()
				if m.messages[lastIdx].Content != "" {
					m.messages[lastIdx].Content += "\n\n"
				}
				m.messages[lastIdx].Content += smsg.Message.ReasoningContent
				if reasoningBlock == ordinaryReasoning {
					compactReasoning.AppendReasoning(smsg.Message.ReasoningContent)
					m.lastMessage().Content = compactReasoning.Reasoning()
				}
			}

			// Step 2: Handle assistant content — this breaks the reasoning
			// block chain. Restored generated media joins the same message
			// (or forms a media-only one), mirroring AppendAssistantMedia's
			// live behavior.
			restoredMedia := generatedMedia[pos]
			if hasContent || len(restoredMedia) > 0 {
				msg := types.Agent(types.MessageTypeAssistant, smsg.AgentName, visibleContent)
				msg.SessionID, msg.MessageID = sess.ID, smsg.Message.MessageID
				msg.AssistantMedia = restoredMedia
				appendSessionMessage(msg, m.createMessageView(msg))
			}

			// Step 3: Handle tool calls
			// Tool calls go into the reasoning block ONLY if there was reasoning content AND no regular content
			if hasToolCalls {
				attachToReasoning := reasoningBlock != nil && !hasContent
				calls := replayToolCalls(smsg, sess.Messages[pos+1:])
				for _, msg := range calls {
					if attachToReasoning {
						reasoningBlock.AppendToolCall(msg)
						if reasoningBlock == ordinaryReasoning {
							compactMsg := *msg
							compactReasoning.AppendToolCall(&compactMsg)
						}
					} else {
						appendSessionMessage(msg, m.createToolCallView(msg))
					}
				}
				for _, msg := range calls {
					if typ, target := workTransitionForTool(msg.ToolCall); msg.ToolResult != nil && !msg.ToolResult.IsError && target != "" && target != smsg.AgentName {
						m.addWorkTransition(typ, smsg.AgentName, target)
						replayBoundary = m.lastMessage()
					}
				}
			}
		case chat.MessageRoleTool:
			continue
		}
	}

	m.liveStart = len(m.messages)
	for _, view := range m.views {
		cmds = append(cmds, view.Init())
	}

	// Finalize all but the last message.Model view: historical assistant
	// messages will only ever be re-rendered on demand, so there is no need
	// to keep their renderCache or IncrementalRenderer state resident. The
	// most recent view is left untouched in case streaming continues into it.
	for i := range len(m.views) - 1 {
		if mv, ok := m.views[i].(message.Model); ok {
			mv.Finalize()
		}
	}

	cmds = append(cmds, m.ScrollToBottom())
	return tea.Batch(cmds...)
}

func (m *model) liveMessagesBackward(yield func(int, *types.Message) bool) {
	for index := len(m.messages) - 1; index >= m.liveStart; index-- {
		if !yield(index, m.messages[index]) {
			return
		}
	}
}

func (m *model) AddOrUpdateToolCall(agentName string, toolCall tools.ToolCall, toolDef tools.Tool, status types.ToolStatus) tea.Cmd {
	// First check if this tool call exists in any reasoning block
	for i, msg := range m.liveMessagesBackward {
		if msg.Type == types.MessageTypeAssistantReasoningBlock {
			if block, ok := m.views[i].(*reasoningblock.Model); ok {
				if block.HasToolCall(toolCall.ID) {
					block.UpdateToolCall(toolCall.ID, status, toolCall.Function.Arguments)
					m.invalidateItem(i)
					return nil
				}
			}
		}
	}

	// Then try to update existing standalone tool by ID
	for i, msg := range m.liveMessagesBackward {
		if msg.Type == types.MessageTypeToolCall && msg.ToolCall.ID == toolCall.ID {
			msg.SetToolStatus(status)
			if toolCall.Function.Arguments != "" {
				if status == types.ToolStatusPending {
					msg.ToolCall.Function.Arguments += toolCall.Function.Arguments
				} else {
					msg.ToolCall.Function.Arguments = toolCall.Function.Arguments
				}
			}
			m.invalidateItem(i)
			return nil
		}
	}

	m.removeSpinner()

	// If there's an active reasoning block, add the tool call to it
	if block, blockIdx := m.getActiveReasoningBlock(agentName); block != nil {
		msg := types.ToolCallMessage(agentName, toolCall, toolDef, status)
		cmd := block.AddToolCall(msg)
		m.invalidateItem(blockIdx)
		return cmd
	}

	// Otherwise create a standalone tool call message
	m.finalizePreviousMessageView()
	msg := types.ToolCallMessage(agentName, toolCall, toolDef, status)
	m.messages = append(m.messages, msg)
	view := m.createToolCallView(msg)
	m.views = append(m.views, view)
	m.renderDirty = true

	return view.Init()
}

func (m *model) AppendToolOutput(msg *runtime.ToolCallOutputEvent) tea.Cmd {
	if msg.Output == "" {
		return nil
	}

	for i, item := range m.liveMessagesBackward {
		if item.Type == types.MessageTypeAssistantReasoningBlock {
			if block, ok := m.views[i].(*reasoningblock.Model); ok && block.AppendToolOutput(msg.ToolCallID, msg.Output) {
				m.invalidateItem(i)
				return nil
			}
		}
	}

	for i, toolMessage := range m.liveMessagesBackward {
		if toolMessage.Type != types.MessageTypeToolCall || toolMessage.ToolCall.ID != msg.ToolCallID {
			continue
		}
		toolMessage.AppendToolOutput(msg.Output)
		if toolMessage.ToolStatus == types.ToolStatusPending {
			toolMessage.SetToolStatus(types.ToolStatusRunning)
		}
		m.invalidateItem(i)
		return nil
	}

	return nil
}

func (m *model) AddToolResult(msg *runtime.ToolCallResponseEvent, status types.ToolStatus) tea.Cmd {
	// First check reasoning blocks for the tool call
	for i, item := range m.liveMessagesBackward {
		if item.Type == types.MessageTypeAssistantReasoningBlock {
			if block, ok := m.views[i].(*reasoningblock.Model); ok {
				if call := block.ToolCall(msg.ToolCallID); call != nil {
					wasCompleted := call.ToolStatus == types.ToolStatusCompleted
					cmd := block.UpdateToolResult(msg.ToolCallID, msg.Response, status, msg.Result)
					m.invalidateItem(i)
					m.noteWorkToolResult(call, msg.Result, wasCompleted)
					return cmd
				}
			}
		}
	}

	// Then check standalone tool call messages
	for i, toolMessage := range m.liveMessagesBackward {
		if toolMessage.Type != types.MessageTypeToolCall || toolMessage.ToolCall.ID != msg.ToolCallID {
			continue
		}
		wasCompleted := toolMessage.ToolStatus == types.ToolStatusCompleted
		toolMessage.Content = strings.ReplaceAll(msg.Response, "\t", "    ")
		toolMessage.SetToolStatus(status)
		toolMessage.ToolResult = msg.Result.WithoutPayload()
		toolMessage.Images = tuiimage.FromToolResult(msg.Result)
		m.invalidateItem(i)

		// The replaced view may still hold a running-spinner subscription.
		animation.StopView(m.views[i])
		view := m.createToolCallView(toolMessage)
		m.views[i] = view
		m.noteWorkToolResult(toolMessage, msg.Result, wasCompleted)
		return view.Init()
	}
	return nil
}

func (m *model) BreakMessageGroup() {
	m.groupStart = len(m.messages)
	if last := m.lastMessage(); last != nil && last.Type == types.MessageTypeSpinner {
		m.groupStart--
	}
}

func (m *model) AppendToLastMessage(agentName, content string) tea.Cmd {
	if hasVisibleWorkProse(content) {
		m.finishReasoningPreview(agentName, "", "")
	}
	return m.appendToLastMessage(agentName, content)
}

func (m *model) appendToLastMessage(agentName, content string) tea.Cmd {
	m.removeSpinner()

	// The first assistant chunk replaces the pending-response spinner. After
	// removal the transcript can legitimately be empty; create the streaming
	// message rather than dropping the first and every later chunk.
	if len(m.messages) == 0 {
		return m.addStreamingReply(agentName, content)
	}

	lastIdx := len(m.messages) - 1
	lastMsg := m.messages[lastIdx]

	// Append to existing assistant message from same agent
	if lastIdx >= m.groupStart && lastMsg.Type == types.MessageTypeAssistant && lastMsg.Sender == agentName {
		if m.userHasScrolled {
			var materializeCmd tea.Cmd
			if m.deferredTail.needsFlushFor(lastIdx) {
				// Flush the previous owner before buffering a different message.
				materializeCmd = m.materializeDeferredTail()
			}
			m.deferredTail.append(lastIdx, content)
			return materializeCmd
		}
		materializeCmd := m.materializeDeferredTail()
		cmd := m.views[lastIdx].(message.Model).AppendContent(content)
		// While scrolled away from the tail, the viewport and its geometry are
		// unchanged. Retain the exact content but defer markdown rendering and
		// transcript splicing until the tail becomes visible again.
		if m.userHasScrolled {
			m.renderedItems.Delete(lastIdx)
			return tea.Batch(materializeCmd, cmd)
		}
		m.refreshRenderedItem(lastIdx)
		m.visualGeneration++
		return tea.Batch(materializeCmd, cmd)
	}

	return m.addStreamingReply(agentName, content)
}

// addStreamingReply starts a reply from its first chunk, which arrives without
// an AppendContent call to mark the view live.
func (m *model) addStreamingReply(agentName, content string) tea.Cmd {
	cmd := m.addMessage(types.Agent(types.MessageTypeAssistant, agentName, content))
	m.views[len(m.views)-1].(message.Model).SetStreaming(true)
	return cmd
}

// AppendAssistantMedia mirrors AppendToLastMessage for generated media: it
// replaces a pending spinner and joins the agent's current assistant
// message so the media renders inside the same turn as the streamed text,
// or starts a media-only assistant message when there is none.
func (m *model) AppendAssistantMedia(agentName string, media []types.AssistantMedia) tea.Cmd {
	if len(media) == 0 {
		return nil
	}
	m.removeSpinner()

	if len(m.messages) > 0 {
		lastIdx := len(m.messages) - 1
		lastMsg := m.messages[lastIdx]
		if lastIdx >= m.groupStart && lastMsg.Type == types.MessageTypeAssistant && lastMsg.Sender == agentName {
			lastMsg.AssistantMedia = append(lastMsg.AssistantMedia, media...)
			cmd := m.views[lastIdx].(message.Model).SetMessage(lastMsg)
			m.invalidateItem(lastIdx)
			return cmd
		}
	}

	msg := types.Agent(types.MessageTypeAssistant, agentName, "")
	msg.AssistantMedia = media
	return m.addMessage(msg)
}

// UpdateAssistantMedia replaces attached media items in place by ID. See
// Model.UpdateAssistantMedia.
func (m *model) UpdateAssistantMedia(media []types.AssistantMedia) tea.Cmd {
	byID := make(map[uint64]types.AssistantMedia, len(media))
	for _, item := range media {
		if item.ID != 0 {
			byID[item.ID] = item
		}
	}
	if len(byID) == 0 {
		return nil
	}

	var cmds []tea.Cmd
	for i, msg := range m.messages {
		changed := false
		for j, item := range msg.AssistantMedia {
			if resolved, ok := byID[item.ID]; ok {
				resolved.Key = item.Key
				msg.AssistantMedia[j] = resolved
				changed = true
			}
		}
		if !changed {
			continue
		}
		if view, ok := m.views[i].(message.Model); ok {
			if cmd := view.SetMessage(msg); cmd != nil {
				cmds = append(cmds, cmd)
			}
		}
		m.invalidateItem(i)
	}
	if len(cmds) == 0 {
		return nil
	}
	return tea.Batch(cmds...)
}

func (m *model) AppendReasoning(agentName, content string) tea.Cmd {
	m.removeSpinner()

	if block, index := m.getActiveReasoningBlock(agentName); block != nil {
		m.markLiveReasoning(block)
		block.AppendReasoning(content)
		m.messages[index].Content += content
		m.invalidateItem(index)
		return nil
	}

	// Create a new reasoning block
	return m.addReasoningBlock(agentName, content)
}

// lastMessage returns the most recently appended message, or nil when empty.
func (m *model) lastMessage() *types.Message {
	if len(m.messages) == 0 {
		return nil
	}
	return m.messages[len(m.messages)-1]
}

// addReasoningBlock creates a new reasoning block message.
//
// Reasoning blocks routinely interleave with an actively streaming assistant
// turn (the LLM emits a thought, then resumes content). Finalizing the
// previous view here would drop the renderCache and IncrementalRenderer of
// a message the user is still watching, and the very next chunk would have
// to rebuild them from scratch via the transient renderer path. The next
// non-reasoning entry (user message, tool call, error) will finalize via
// addMessage when the streaming turn actually ends.
func (m *model) addReasoningBlock(agentName, content string) tea.Cmd {
	m.clearSelection()
	shouldAutoScroll := !m.userHasScrolled

	msg := &types.Message{
		Type:    types.MessageTypeAssistantReasoningBlock,
		Sender:  agentName,
		Content: content,
	}

	block := reasoningblock.New(m.ar, nextBlockID(), agentName, m.sessionState, reasoningblock.WithToolRenderers(m.toolRenderers))
	block.SetReasoning(content)
	block.SetSize(m.contentWidth(), 0)

	m.messages = append(m.messages, msg)
	m.views = append(m.views, block)
	m.markLiveReasoning(block)
	m.sessionState.SetPreviousMessage(msg)
	m.renderDirty = true

	var cmds []tea.Cmd
	if initCmd := block.Init(); initCmd != nil {
		cmds = append(cmds, initCmd)
	}
	if shouldAutoScroll {
		cmds = append(cmds, func() tea.Msg {
			return scrollToBottomMsg{}
		})
	}

	return tea.Batch(cmds...)
}

// getActiveReasoningBlock returns the active reasoning block for the given agent,
// or nil if the last message is not a reasoning block for that agent.
func (m *model) getActiveReasoningBlock(agentName string) (*reasoningblock.Model, int) {
	if len(m.messages) == 0 {
		return nil, -1
	}

	lastIdx := len(m.messages) - 1
	lastMsg := m.messages[lastIdx]

	if lastIdx >= max(m.liveStart, m.groupStart) && lastMsg.Type == types.MessageTypeAssistantReasoningBlock && lastMsg.Sender == agentName {
		if block, ok := m.views[lastIdx].(*reasoningblock.Model); ok {
			return block, lastIdx
		}
	}

	return nil, -1
}

// contentWidth returns the width available for content.
// Always reserves space for scrollbar (gap + bar) to prevent layout shifts.
func (m *model) contentWidth() int {
	return m.scrollview.ContentWidth()
}

// Helper methods
func (m *model) createToolCallView(msg *types.Message) layout.Model {
	msg.CompactWorkTool = m.work.enabled
	view := m.toolRenderers.New(m.ar, msg, m.sessionState)
	view.SetSize(m.contentWidth(), 0)
	return view
}

func (m *model) createMessageView(msg *types.Message) layout.Model {
	if msg.Type == types.MessageTypeToolCall {
		return m.createToolCallView(msg)
	}
	view := message.New(m.ar, msg, message.WithMarkdownDisplay(m.markdown))
	view.SetSize(m.contentWidth(), 0)
	return view
}

func (m *model) RemoveSpinner() {
	m.removeSpinner()
}

func (m *model) Empty() bool { return len(m.messages) == 0 }

// MessageTypeCount returns how many messages currently in the list have the
// given type, by scanning the real message slice — never a call counter.
func (m *model) MessageTypeCount(t types.MessageType) int {
	count := 0
	for i, msg := range m.messages {
		if msg.Type == t && !m.hiddenWorkSource(i) {
			count++
		}
	}
	return count
}

func (m *model) removeSpinner() {
	if len(m.messages) == 0 {
		return
	}

	lastIdx := len(m.messages) - 1
	if m.messages[lastIdx].Type == types.MessageTypeSpinner {
		// Stop any animation subscriptions before removing the view
		if lastIdx < len(m.views) {
			animation.StopView(m.views[lastIdx])
			m.views = m.views[:lastIdx]
		}
		m.messages = m.messages[:lastIdx]
		// The spinner is always at the tail, so other indices are unchanged
		// and their cached entries remain valid. Only the joined renderedLines
		// references the now-removed spinner, so we drop it and force a rejoin
		// on the next render. The LRU itself never held a spinner entry
		// (shouldCacheMessage returns false for spinner-driven types).
		// Avoiding invalidateAllItems here is essential for long sessions:
		// it would otherwise wipe up to 500 cached renderings once per
		// assistant turn, forcing every previous message to be re-parsed
		// from markdown on the next render.
		m.renderedLines = nil
		m.lineOffsets = nil
		m.totalHeight = 0
		m.urlSpans.clear()
		m.renderDirty = true
		m.invalidateView()
	}
}

func (m *model) removePendingToolCallMessages() {
	m.removeToolCallMessages(func(msg *types.Message) bool {
		return msg.ToolStatus == types.ToolStatusPending || msg.ToolStatus == types.ToolStatusRunning
	})
}

// RemoveToolCalls drops tool calls that will never run, whether they render
// on their own or inside a reasoning block.
func (m *model) RemoveToolCalls(toolCallIDs []string) {
	for i, msg := range m.liveMessagesBackward {
		if msg.Type != types.MessageTypeAssistantReasoningBlock || i >= len(m.views) {
			continue
		}
		if block, ok := m.views[i].(*reasoningblock.Model); ok {
			for _, id := range toolCallIDs {
				if block.RemoveToolCall(id) {
					m.invalidateItem(i)
				}
			}
		}
	}
	m.removeToolCallMessages(func(msg *types.Message) bool {
		return slices.Contains(toolCallIDs, msg.ToolCall.ID)
	})
}

func (m *model) removeToolCallMessages(match func(*types.Message) bool) {
	toolCallMessages := make([]*types.Message, 0, len(m.messages))
	views := make([]layout.Model, 0, len(m.views))
	removedBeforeGroup := 0

	for i, msg := range m.messages {
		if i >= m.liveStart && msg.Type == types.MessageTypeToolCall && match(msg) {
			if i < m.groupStart {
				removedBeforeGroup++
			}
			// Stop any animation subscriptions before removing the view
			if i < len(m.views) {
				animation.StopView(m.views[i])
			}
			continue
		}

		toolCallMessages = append(toolCallMessages, msg)
		if i < len(m.views) {
			views = append(views, m.views[i])
		}
	}

	if len(toolCallMessages) != len(m.messages) {
		m.groupStart -= removedBeforeGroup
		m.messages = toolCallMessages
		m.views = views
		m.invalidateAllItems()
	}
}

// stopReasoningBlockAnimations stops spinner animations in reasoning blocks
// that have in-progress tool calls. Called on stream cancellation to prevent
// spinners from running indefinitely after ESC is pressed.
func (m *model) stopReasoningBlockAnimations() {
	m.finishReasoningPreview("", "", "")
	for i, msg := range m.messages {
		if msg.Type != types.MessageTypeAssistantReasoningBlock || i >= len(m.views) {
			continue
		}
		block, ok := m.views[i].(*reasoningblock.Model)
		if !ok {
			continue
		}
		block.StopAnimation()
		m.invalidateItem(i)
	}
}

// IsSelecting returns true while a text-selection drag is in progress. The
// app-level mouse routing uses it to keep delivering motion and release
// events to this component even when the cursor leaves the chat region.
func (m *model) IsSelecting() bool {
	return m.selection.mouseButtonDown && m.selection.active
}

// hasAnimatedContent returns true if the message list contains content that
// requires tick-driven updates (spinners, fades, etc.). Used to decide whether
// to invalidate the render cache on animation ticks.
func (m *model) hasAnimatedContent() bool {
	for i, msg := range m.messages {
		switch msg.Type {
		case types.MessageTypeSpinner, types.MessageTypeLoading:
			// Spinner/loading messages always need ticks
			return true
		case types.MessageTypeToolCall:
			// Tool calls with pending/running status have spinners
			if msg.ToolStatus == types.ToolStatusPending ||
				msg.ToolStatus == types.ToolStatusRunning {
				return true
			}
		case types.MessageTypeAssistantReasoningBlock:
			// Check if reasoning block needs tick updates
			if i < len(m.views) {
				if block, ok := m.views[i].(*reasoningblock.Model); ok {
					if block.NeedsTick() {
						return true
					}
				}
			}
		}
	}
	return false
}

func (m *model) StopAnimations() {
	m.ClearScrollbarPointer()
	m.slack.stop()
	m.work.activity.Stop()
	for _, block := range m.work.identities {
		block.StopAnimation()
	}
	for _, v := range m.views {
		animation.StopView(v)
	}
}
