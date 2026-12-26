package messages

import (
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/docker/docker-agent/pkg/markdowntransform"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tools"
	"github.com/docker/docker-agent/pkg/tui/animation"
	"github.com/docker/docker-agent/pkg/tui/components/message"
	"github.com/docker/docker-agent/pkg/tui/components/reasoningblock"
	"github.com/docker/docker-agent/pkg/tui/components/tool"
	"github.com/docker/docker-agent/pkg/tui/components/workblock"
	"github.com/docker/docker-agent/pkg/tui/core/layout"
	"github.com/docker/docker-agent/pkg/tui/messages"
	"github.com/docker/docker-agent/pkg/tui/service"
	"github.com/docker/docker-agent/pkg/tui/types"
)

// ToggleHideToolResultsMsg triggers hiding/showing tool results.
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

// scrollToBottomMsg requests the message list scroll to the bottom. It is
// returned by commands (e.g. after appending a message) instead of mutating
// scroll state directly from the command goroutine: bubbletea runs command
// closures on their own goroutines, so writing scroll state there races with
// View() / updateScrollState() on the event loop. Handling it as a message
// keeps all scroll-state mutation on the single Update/View goroutine.
type scrollToBottomMsg struct{}

type toggleableView interface {
	IsToggleLine(lineIdx int) bool
	Toggle()
}

// Model represents a chat message list component.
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

// model coordinates the transcript, render cache, viewport, and interactive
// sub-controllers to implement Model.
type model struct {
	deferredTailState

	markdown      *markdowntransform.Display
	toolRenderers *tool.Registry
	ar            *animation.Runtime
	sessionState  SessionState

	messages     []*types.Message
	views        []layout.Model
	groupStart   int // Earliest message eligible for same-stream appends.
	ordinaryOnly map[*types.Message]bool

	width      int // Full width including scrollbar space
	height     int
	xPos, yPos int

	viewport     viewportState
	render       renderCache
	focus        focusState
	selection    selectionState
	inlineEdit   inlineEditState
	work         compactWork
	copyFeedback copyFeedbackState
	urls         urlHoverState

	visualGeneration uint64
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

// New creates a new message list component.
func New(ar *animation.Runtime, sessionState SessionState, opts ...Option) Model {
	return newModel(ar, 120, 24, sessionState, opts...)
}

// NewScrollableView creates a simple scrollable view for displaying messages in dialogs.
// This is a lightweight version that doesn't require app or session state management.
func NewScrollableView(ar *animation.Runtime, width, height int, sessionState SessionState, opts ...Option) Model {
	return newModel(ar, width, height, sessionState, opts...)
}

func newModel(ar *animation.Runtime, width, height int, sessionState SessionState, opts ...Option) *model {
	if ar == nil {
		panic("messages: nil animation runtime")
	}
	m := &model{
		toolRenderers:     tool.NewRegistry(),
		ar:                ar,
		sessionState:      sessionState,
		width:             width,
		height:            height,
		viewport:          newViewportState(ar, width, height),
		render:            newRenderCache(),
		deferredTailState: newDeferredTailState(),
		focus:             newFocusState(),
		inlineEdit:        newInlineEditState(),
		urls:              newURLHoverState(),
	}
	for _, opt := range opts {
		opt(m)
	}
	return m
}

// Init initializes the component.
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

// Update handles messages and updates the component state.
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
		before := m.viewport.scrollOffset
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
		if !m.viewport.userHasScrolled {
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
		m.viewport.scrollview.UpdateScrollbarAnimation(msg)
		// Child owners mark the shared tick dirty only at visible frame
		// boundaries. Invalidate after fanout below.

	case tea.PasteMsg:
		if m.inlineEdit.insertPaste(msg.Content) {
			m.invalidateItem(m.inlineEdit.msgIndex)
			m.render.markDirty()
		}
		return m, nil

	case tea.KeyPressMsg:
		before := m.viewport.scrollOffset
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
			m.render.markDirty()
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
			m.render.markDirty()
		}
	}

	return m, tea.Batch(cmds...)
}

// SetSize sets the dimensions of the component.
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

	m.viewport.scrollview.SetSize(width, height)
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
		m.render.clearItems()
	}
	m.invalidateLines()
	if anchor.source != nil {
		m.updateScrollState()
		m.restoreCompactWorkAnchor(anchor)
	}
	m.invalidateView()
	return nil
}

func (m *model) SetPosition(x, y int) tea.Cmd {
	if m.xPos == x && m.yPos == y {
		return nil
	}
	m.xPos = x
	m.yPos = y
	m.viewport.scrollview.SetPosition(x, y)
	m.invalidateView()
	return nil
}

// GetSize returns the current dimensions.
func (m *model) GetSize() (width, height int) {
	return m.width, m.height
}

// contentWidth returns the width available for content.
// Always reserves space for scrollbar (gap + bar) to prevent layout shifts.
func (m *model) contentWidth() int {
	return m.viewport.scrollview.ContentWidth()
}

// invalidateView must be called after any state change that can affect View output.
func (m *model) invalidateView() { m.visualGeneration++ }

func (m *model) VisualGeneration() uint64 { return m.visualGeneration }

// hasAnimatedContent returns true if the message list contains content that
// requires tick-driven updates (spinners, fades, etc.). Used to decide whether
// to invalidate the render cache on animation ticks.
func (m *model) hasAnimatedContent() bool {
	for i, msg := range m.messages {
		switch msg.Type {
		case types.MessageTypeSpinner, types.MessageTypeLoading:
			return true
		case types.MessageTypeToolCall:
			if msg.ToolStatus == types.ToolStatusPending ||
				msg.ToolStatus == types.ToolStatusRunning {
				return true
			}
		case types.MessageTypeAssistantReasoningBlock:
			if i < len(m.views) {
				if block, ok := m.views[i].(*reasoningblock.Model); ok && block.NeedsTick() {
					return true
				}
			}
		}
	}
	return false
}

func (m *model) StopAnimations() {
	m.ClearScrollbarPointer()
	m.viewport.slack.stop()
	m.work.activity.Stop()
	for _, block := range m.work.identities {
		block.StopAnimation()
	}
	for _, v := range m.views {
		animation.StopView(v)
	}
}
