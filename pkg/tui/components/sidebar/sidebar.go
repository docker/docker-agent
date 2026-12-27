package sidebar

import (
	"cmp"
	"context"
	"errors"
	"os"
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/docker/docker-agent/pkg/gitbranch"
	pathx "github.com/docker/docker-agent/pkg/path"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tools"
	"github.com/docker/docker-agent/pkg/tui/animation"
	"github.com/docker/docker-agent/pkg/tui/components/scrollview"
	"github.com/docker/docker-agent/pkg/tui/components/spinner"
	"github.com/docker/docker-agent/pkg/tui/components/tool/todotool"
	"github.com/docker/docker-agent/pkg/tui/core/input"
	"github.com/docker/docker-agent/pkg/tui/core/layout"
	"github.com/docker/docker-agent/pkg/tui/messages"
	"github.com/docker/docker-agent/pkg/tui/service"
	"github.com/docker/docker-agent/pkg/tui/styles"
)

type Mode int

const (
	ModeVertical Mode = iota
	ModeCollapsed
)

// SectionVisibility controls which optional sidebar sections are rendered.
// The zero value shows the original sections; plans are opt-in.
type SectionVisibility struct {
	ShowPlans       bool
	HideSessionPath bool
	HideUsage       bool
	HideAgents      bool
	HideTools       bool
	HideTodos       bool
}

// Model represents a sidebar component
type Model interface {
	layout.Model
	layout.Sizeable
	layout.Positionable

	SetTokenUsage(event *runtime.TokenUsageEvent)
	ActiveContextUsage() (used, limit int64, known bool)
	SetTodos(result *tools.ToolCallResult) error
	SetMode(mode Mode)
	// SetMirroredPadding swaps the horizontal edge padding so the sidebar hugs
	// the terminal edge when rendered on the left of the chat.
	SetMirroredPadding(mirrored bool)
	SetAgentInfo(agentName, model, description string, contextLimit int64, compactionModel string, primaryContextLimit int64) tea.Cmd
	SetTeamInfo(availableAgents []runtime.AgentDetails)
	// SetAgentSwitching records the start (switching=true) or end of a
	// transfer_task hop between fromAgent and toAgent. Stops carry the
	// inverse pair of their start (start A→B is closed by stop B→A) and are
	// only accepted when that exact hop is live. A start presents the
	// outbound transfer box for a bounded window (≥ ~1.5s, until the
	// destination's first useful activity, ≤ ~3s); an accepted stop replaces
	// it with a transient child→parent Return box shown for up to ~1.5s —
	// it may disappear earlier when the enclosing turn/stream ends, since
	// the outermost StreamStopped intentionally clears any leftover
	// presentation. Callers must dispatch the result's Cmd and schedule its
	// Timers (see AgentSwitchResult).
	SetAgentSwitching(switching bool, fromAgent, toAgent string) AgentSwitchResult
	// SetAgentActivity records the first useful activity (reasoning, content
	// or a tool call) attributed to agentName, acknowledging the outbound
	// transfer box of the innermost hop targeting that agent.
	SetAgentActivity(agentName string) tea.Cmd
	SetToolsetInfo(availableTools int, loading bool)
	SetSkillsInfo(availableSkills int)
	SetSessionStarred(starred bool)
	SetQueuedMessages(messages ...string)
	// SetSectionVisibility controls which optional sidebar sections are rendered.
	SetSectionVisibility(v SectionVisibility)
	// SetSectionGap sets the number of blank lines between sidebar sections.
	SetSectionGap(lines int)
	// SetAgentInfoMode selects how the vertical Agents section renders each
	// agent: the compact two-line roster (default) or detailed mini-cards.
	SetAgentInfoMode(mode AgentInfoMode)
	// SetActiveAgentsOnly filters the Agents roster (vertical panel and
	// collapsed band) to agents active in the current session instead of the
	// whole configured team.
	SetActiveAgentsOnly(enabled bool)
	GetSize() (width, height int)
	LoadFromSession(sess *session.Session)
	// ResetStreamTracking clears the active-stream stack so a new top-level run
	// starts from a clean slate, even if a previous run's stream events were
	// left unbalanced (e.g. cancelled without a StreamCancelledMsg).
	ResetStreamTracking()
	// HandleClick checks if click is on the star or title and returns true if handled
	HandleClick(x, y int) bool
	// HandleClickType returns the type of click (see ClickResult).
	// For ClickAgent, the second return value is the agent name.
	HandleClickType(x, y int) (ClickResult, string)
	// IsCollapsed returns whether the sidebar is collapsed
	IsCollapsed() bool
	// ToggleCollapsed toggles the collapsed state
	ToggleCollapsed()
	// SetCollapsed sets the collapsed state directly
	SetCollapsed(collapsed bool)
	// CollapsedHeight returns the number of lines needed for collapsed mode
	CollapsedHeight(contentWidth int) int
	// GetPreferredWidth returns the user's preferred width (for resize persistence)
	GetPreferredWidth() int
	// SetPreferredWidth sets the user's preferred width
	SetPreferredWidth(width int)
	// ClampWidth ensures width is within valid bounds for the given window width
	ClampWidth(width, windowInnerWidth int) int
	// HandleTitleClick handles a click on the title area and returns true if
	// edit mode should start (on double-click)
	HandleTitleClick() bool
	// BeginTitleEdit starts inline editing of the session title
	BeginTitleEdit()
	// IsEditingTitle returns true if the title is being edited
	IsEditingTitle() bool
	// CommitTitleEdit commits the current title edit and returns the new title
	CommitTitleEdit() string
	// PendingTitleEditID returns the monotonic ID of the latest pending inline title edit (0 if none)
	PendingTitleEditID() uint64
	// RollbackTitleEdit reverts an optimistic inline title edit if persistence fails
	RollbackTitleEdit(editID uint64)
	// CancelTitleEdit cancels the current title edit
	CancelTitleEdit()
	// UpdateTitleInput passes a key message to the title input
	UpdateTitleInput(msg tea.Msg) tea.Cmd
	// SetTitleRegenerating sets the title regeneration state and returns a command to start/stop spinner
	SetTitleRegenerating(regenerating bool) tea.Cmd
	ScrollbarOpacity() float64
	// IsScrollbarDragging returns true when the scrollbar thumb is being dragged.
	IsScrollbarDragging() bool
	// VisualGeneration increments whenever an update changes rendered sidebar state.
	VisualGeneration() uint64
	// WorkingDirectory returns the working directory path displayed in the sidebar.
	WorkingDirectory() string
	EditPlan(name, tabID string) tea.Cmd
}

type gitBranchChangedMsg string

// Seams for the process state the sidebar reads at construction. Unit tests
// run inside the repository checkout, so without them the checkout's branch
// name (60 characters in a merge queue) leaks into every rendered layout.
var (
	getwd         = os.Getwd
	currentBranch = gitbranch.Current
	watchBranch   = gitbranch.Watch
)

var errBranchWatcherDisabled = errors.New("sidebar: git branch watcher disabled for testing")

// SetWorkingDirectoryForTesting makes every sidebar created afterwards report
// dir and branch instead of the process's working directory and its git
// branch, with no branch watcher, and returns a function restoring the
// defaults. Call it from TestMain: it is not safe alongside running tests.
func SetWorkingDirectoryForTesting(dir, branch string) (restore func()) {
	prevGetwd, prevCurrent, prevWatch := getwd, currentBranch, watchBranch
	getwd = func() (string, error) { return dir, nil }
	currentBranch = func(string) string { return branch }
	watchBranch = func(context.Context, string) (*gitbranch.Watcher, error) {
		return nil, errBranchWatcherDisabled
	}
	return func() { getwd, currentBranch, watchBranch = prevGetwd, prevCurrent, prevWatch }
}

func waitForGitBranch(watcher *gitbranch.Watcher) tea.Cmd {
	if watcher == nil {
		return nil
	}
	return func() tea.Msg {
		branch, ok := <-watcher.Changes()
		if !ok {
			return nil
		}
		return gitBranchChangedMsg(branch)
	}
}

type streamIdentity struct {
	sessionID, agent string
}

// streamState owns the active-stream stack, working agent, root session ID,
// and ESC cancellation flag.
type streamState struct {
	workingAgent  string
	stack         []streamIdentity // top is the active (deepest) session
	rootSessionID string           // main (top-level) session, shown when idle
	cancelled     bool             // true after ESC cancel until next StreamStartedEvent
}

// activeSessionID returns the deepest currently-running stream's session, or
// the root session when idle.
func (s *streamState) activeSessionID() string {
	if n := len(s.stack); n > 0 {
		return s.stack[n-1].sessionID
	}
	return s.rootSessionID
}

// activeAgent returns the currently working agent, or the agent of the deepest
// active stream.
func (s *streamState) activeAgent() string {
	if s.workingAgent != "" {
		return s.workingAgent
	}
	if n := len(s.stack); n > 0 {
		return s.stack[n-1].agent
	}
	return ""
}

// start pushes a new stream onto the stack and returns whether this is the
// outermost (root) stream start.
func (s *streamState) start(sessionID, agentName string) (isRoot bool) {
	s.cancelled = false
	s.workingAgent = agentName
	isRoot = len(s.stack) == 0
	if isRoot {
		s.rootSessionID = cmp.Or(sessionID, s.rootSessionID)
	}
	s.stack = append(s.stack, streamIdentity{cmp.Or(sessionID, s.activeSessionID()), agentName})
	return isRoot
}

// stop pops the innermost stream and returns true when the stack is now empty.
func (s *streamState) stop() (becameIdle bool) {
	s.workingAgent = ""
	if n := len(s.stack); n > 0 {
		s.stack = s.stack[:n-1]
	}
	return len(s.stack) == 0
}

func (s *streamState) recover() {
	s.workingAgent = ""
	s.stack = nil
}

func (s *streamState) cancel() {
	s.cancelled = true
	s.workingAgent = ""
	s.stack = nil
}

func (s *streamState) loadFromSession(sessionID string) {
	s.rootSessionID = sessionID
	s.stack = nil
}

// model implements Model by coordinating focused internal controllers.
type model struct {
	ar                *animation.Runtime
	ctx               func() context.Context
	sessionState      *service.SessionState
	width             int
	height            int
	xPos              int
	yPos              int
	layoutCfg         LayoutConfig
	mode              Mode
	collapsed         bool
	preferredWidth    int
	sectionVisibility SectionVisibility
	sectionGap        int
	scrollview        *scrollview.Model
	workingDirectory  string
	gitBranchName     string
	gitBranchWatcher  *gitbranch.Watcher
	sessionStarred    bool
	sessionHasContent bool
	queuedMessages    []string
	spinner           spinner.Spinner
	spinnerActive     bool
	todoComp          *todotool.SidebarComponent
	availableTools    int
	availableSkills   int
	toolsLoading      bool

	stream   streamState
	title    titleEditor
	usage    usageTracker
	agents   agentRoster
	transfer transferState
	plans    planState
	rag      ragTracker
	cache    renderCache
}

// New creates a new sidebar bound to the given session state.
func New(ar *animation.Runtime, ctx context.Context, sessionState *service.SessionState) Model {
	rawDir, _ := getwd()
	wd, branch := formatWorkingDirectory(rawDir)
	branchWatcher, _ := watchBranch(ctx, rawDir)

	m := &model{
		ctx:          func() context.Context { return context.WithoutCancel(ctx) },
		ar:           ar,
		sessionState: sessionState,
		width:        20,
		height:       24,
		layoutCfg:    DefaultLayoutConfig(),
		todoComp:     todotool.NewSidebarComponent(),
		spinner:      spinner.NewThemed(ar, spinner.ModeSpinnerOnly, func() lipgloss.Style { return styles.SpinnerDotsHighlightStyle }),
		scrollview: scrollview.New(
			scrollview.WithWheelStep(1),
			scrollview.WithKeyMap(nil), // Sidebar has no keyboard scroll — only mouse
		),
		workingDirectory: wd,
		gitBranchName:    branch,
		gitBranchWatcher: branchWatcher,
		preferredWidth:   DefaultWidth,
		sectionGap:       defaultSectionGap,
		usage:            newUsageTracker(),
		agents:           newAgentRoster(sessionState),
		transfer:         newTransferState(ar),
		rag:              newRAGTracker(),
		cache:            newRenderCache(),
	}
	m.title = newTitleEditor(m.invalidateAnimation)
	m.scrollview.SetAnimationRuntime(ar)

	return m
}

func (m *model) Init() tea.Cmd {
	return waitForGitBranch(m.gitBranchWatcher)
}

func (m *model) needsSpinner() bool {
	return m.stream.workingAgent != "" || m.toolsLoading || m.title.regenerating || m.usage.compacting
}

func (m *model) startSpinner() tea.Cmd {
	if m.spinnerActive {
		return nil
	}
	m.spinnerActive = true
	return m.spinner.Init()
}

func (m *model) stopSpinner() {
	if !m.spinnerActive || m.needsSpinner() {
		return
	}
	m.spinnerActive = false
	m.spinner.Stop()
}

func (m *model) invalidateCache() {
	m.cache.invalidate()
}

func (m *model) invalidateAnimation() {
	m.cache.invalidateAnimation()
}

func (m *model) SetTokenUsage(event *runtime.TokenUsageEvent) {
	usage, ok := m.usage.record(event)
	if !ok {
		return
	}
	m.sessionState.SetAgentUsage(event.SessionID, event.AgentName, usage)
	m.sessionHasContent = true
	m.cache.invalidate()
}

func (m *model) ActiveContextUsage() (used, limit int64, known bool) {
	return m.usage.activeContextUsage(m.stream.activeSessionID())
}

func (m *model) SetTodos(result *tools.ToolCallResult) error {
	m.cache.invalidate()
	return m.todoComp.SetTodos(result)
}

func (m *model) SetAgentInfo(agentName, modelID, description string, contextLimit int64, compactionModel string, primaryContextLimit int64) tea.Cmd {
	if contextLimit > 0 && agentName != "" {
		m.updateContextLimit(agentName, contextLimit)
	}
	if m.agents.matchesInfo(agentName, modelID, description) &&
		m.usage.matchesCappedLimit(compactionModel, primaryContextLimit) {
		return nil
	}
	m.agents.applyAgentInfo(agentName, modelID, description)
	m.usage.setCappedLimit(compactionModel, primaryContextLimit)
	m.cache.invalidate()
	return nil
}

func (m *model) updateContextLimit(agent string, limit int64) {
	if activeAgent := m.stream.activeAgent(); activeAgent != "" && agent != activeAgent {
		// Metadata may precede the delegated stream or return to its parent.
		return
	}
	if m.usage.updateContextLimit(m.stream.activeSessionID(), limit) {
		m.cache.invalidate()
	}
	if m.sessionState != nil {
		if agentUsage, ok := m.sessionState.AgentUsage(agent); ok && agentUsage.ContextLimit != limit {
			agentUsage.ContextLimit = limit
			m.sessionState.SetAgentUsage("", agent, agentUsage)
			m.cache.invalidate()
		}
	}
}

func (m *model) SetTeamInfo(availableAgents []runtime.AgentDetails) {
	m.agents.setTeamInfo(availableAgents)
	m.cache.invalidate()
}

func (m *model) SetAgentSwitching(switching bool, fromAgent, toAgent string) AgentSwitchResult {
	if m.stream.cancelled {
		return AgentSwitchResult{}
	}
	res, dirty := m.transfer.setSwitching(switching, fromAgent, toAgent)
	if dirty {
		m.cache.invalidate()
	}
	return res
}

func (m *model) SetAgentActivity(agentName string) tea.Cmd {
	cmd, dirty := m.transfer.setActivity(agentName)
	if dirty {
		m.cache.invalidate()
	}
	return cmd
}

func (m *model) SetToolsetInfo(availableTools int, loading bool) {
	m.availableTools = availableTools
	m.toolsLoading = loading
	m.cache.invalidate()
}

func (m *model) SetSkillsInfo(availableSkills int) {
	m.availableSkills = availableSkills
	m.cache.invalidate()
}

func (m *model) SetSessionStarred(starred bool) {
	m.sessionStarred = starred
	m.cache.invalidate()
}

func (m *model) SetQueuedMessages(queuedMessages ...string) {
	m.queuedMessages = queuedMessages
	m.cache.invalidate()
}

func (m *model) SetSectionVisibility(v SectionVisibility) {
	if m.sectionVisibility == v {
		return
	}
	m.sectionVisibility = v
	m.cache.invalidate()
}

func (m *model) SetSectionGap(lines int) {
	if lines < 0 {
		lines = 0
	}
	if m.sectionGap == lines {
		return
	}
	m.sectionGap = lines
	m.cache.invalidate()
}

func (m *model) SetAgentInfoMode(mode AgentInfoMode) {
	if !m.agents.setInfoMode(mode) {
		return
	}
	m.cache.invalidate()
}

func (m *model) SetActiveAgentsOnly(enabled bool) {
	if !m.agents.setActiveOnly(enabled) {
		return
	}
	m.cache.invalidate()
}

func (m *model) SetTitleRegenerating(regenerating bool) tea.Cmd {
	m.title.regenerating = regenerating
	m.cache.invalidate()
	if regenerating {
		return m.startSpinner()
	}
	m.stopSpinner()
	return nil
}

func (m *model) ScrollbarOpacity() float64 { return m.scrollview.ScrollbarOpacity() }

func (m *model) SetScrollbarPointer(x, y int) tea.Cmd {
	if m.mode == ModeVertical {
		return m.scrollview.SetScrollbarPointer(x, y)
	}
	return nil
}

func (m *model) ClearScrollbarPointer() {
	m.scrollview.ClearScrollbarPointer()
}

func (m *model) IsScrollbarDragging() bool {
	return m.scrollview.IsDragging()
}

func (m *model) WorkingDirectory() string {
	return m.workingDirectory
}

func (m *model) EditPlan(name, tabID string) tea.Cmd {
	return m.plans.edit(name, tabID)
}

func (m *model) setPlans(data messages.PlanSidebarDataMsg) {
	m.plans.setData(data)
	m.cache.invalidate()
}

func (m *model) titleLineCount() int {
	return m.title.lineCount(m.contentWidth(false), lipgloss.Width(m.starIndicator()))
}

// LoadFromSession loads sidebar state from a restored session.
func (m *model) LoadFromSession(sess *session.Session) {
	if sess == nil {
		return
	}

	if m.stream.rootSessionID != sess.ID {
		m.agents.clearBackground()
	}

	m.sessionState.SeedRestoredCosts(sess)
	m.usage.loadFromSession(sess)
	m.stream.loadFromSession(sess.ID)
	m.transfer.clear()
	m.title.loadFromSession(sess)
	m.sessionStarred = sess.Starred

	if sess.WorkingDir != "" {
		m.workingDirectory = pathx.ShortenHome(sess.WorkingDir)
		if m.gitBranchWatcher != nil {
			m.gitBranchName = m.gitBranchWatcher.SetDir(sess.WorkingDir)
		} else {
			m.gitBranchName = currentBranch(sess.WorkingDir)
		}
	}

	m.sessionHasContent = len(sess.Messages) > 0 || sess.InputTokens > 0 || sess.OutputTokens > 0
	m.todoComp.LoadFromSession(sess)
	m.cache.invalidate()
}

// ResetStreamTracking clears the active-stream stack and any in-flight
// transfer presentation so a new top-level run starts from a clean slate.
func (m *model) ResetStreamTracking() {
	if len(m.stream.stack) == 0 && !m.transfer.inFlight() {
		return
	}
	m.stream.stack = nil
	m.transfer.clear()
	m.cache.invalidate()
}

// Update handles messages and updates the component state.
func (m *model) Update(msg tea.Msg) (layout.Model, tea.Cmd) {
	if tick, ok := msg.(animation.TickMsg); ok {
		m.scrollview.UpdateScrollbarAnimation(tick)
	}
	switch msg := msg.(type) {
	case messages.PlanSidebarDataMsg:
		m.setPlans(msg)
		return m, nil
	case gitBranchChangedMsg:
		m.gitBranchName = string(msg)
		m.cache.invalidate()
		return m, waitForGitBranch(m.gitBranchWatcher)
	case tea.WindowSizeMsg:
		cmd := m.SetSize(msg.Width, msg.Height)
		return m, cmd
	case tea.MouseClickMsg, tea.MouseMotionMsg, tea.MouseReleaseMsg, messages.WheelCoalescedMsg:
		if m.mode == ModeVertical {
			beforeOffset := m.scrollview.ScrollOffset()
			beforeDragging := m.scrollview.IsDragging()
			_, cmd := m.scrollview.Update(msg)
			if m.scrollview.ScrollOffset() != beforeOffset || m.scrollview.IsDragging() != beforeDragging {
				m.cache.bumpGeneration()
			}
			return m, cmd
		}
		return m, nil
	case *runtime.BackgroundAgentStatusEvent:
		if m.agents.setBackgroundStatus(msg.SessionID, msg.AgentName, msg.Running) {
			m.cache.invalidate()
		}
		return m, nil
	case *runtime.TokenUsageEvent:
		m.SetTokenUsage(msg)
		return m, nil
	case *runtime.BudgetUsageEvent:
		m.usage.setBudget(msg)
		return m, nil
	case *runtime.SessionCompactionEvent:
		if !m.usage.setCompacting(msg.SessionID, m.stream.activeSessionID(), msg.Status == "started") {
			return m, nil
		}
		m.cache.invalidate()
		if m.usage.compacting {
			cmd := m.startSpinner()
			return m, cmd
		}
		m.stopSpinner()
		return m, nil
	case *runtime.RAGIndexingStartedEvent:
		if m.stream.cancelled {
			return m, nil
		}
		cmd := m.rag.start(msg.RAGName, msg.StrategyName, m.spinner.Reset())
		m.cache.invalidate()
		return m, cmd
	case *runtime.RAGIndexingProgressEvent:
		if m.rag.progress(msg.RAGName, msg.StrategyName, msg.Current, msg.Total) {
			m.cache.invalidate()
		}
		return m, nil
	case *runtime.RAGIndexingCompletedEvent:
		if m.rag.complete(msg.RAGName, msg.StrategyName) {
			m.cache.invalidate()
		}
		return m, nil
	case *runtime.ToolCallEvent:
		if msg.AgentName != "" {
			m.stream.workingAgent = msg.AgentName
			m.cache.invalidate()
		}
		activityCmd := m.SetAgentActivity(msg.AgentName)
		cmd := m.startSpinner()
		return m, tea.Batch(cmd, activityCmd)
	case *runtime.ToolCallResponseEvent:
		if msg.AgentName != "" {
			m.stream.workingAgent = msg.AgentName
			m.cache.invalidate()
		}
		cmd := m.startSpinner()
		return m, cmd
	case *runtime.SessionTitleEvent:
		changed, stopSpinner := m.title.handleTitleEvent(msg)
		if stopSpinner {
			m.stopSpinner()
		}
		if changed {
			m.cache.invalidate()
		}
		return m, nil
	case *runtime.StreamStartedEvent:
		isRootStart := m.stream.start(msg.SessionID, msg.AgentName)
		if isRootStart && !m.title.generated {
			m.title.regenerating = true
		}
		m.cache.invalidate()
		cmd := m.startSpinner()
		return m, cmd
	case *runtime.SessionRecoveredEvent:
		m.stream.recover()
		m.transfer.clear()
		m.usage.clearCompacting()
		m.cache.invalidate()
		m.stopSpinner()
		return m, nil
	case *runtime.StreamStoppedEvent:
		if m.stream.stop() {
			m.transfer.clear()
		}
		m.cache.invalidate()
		m.stopSpinner()
		return m, nil
	case *runtime.AgentInfoEvent:
		if msg.SessionID != "" && msg.SessionID == m.stream.activeSessionID() && m.stream.workingAgent != "" && msg.AgentName != m.stream.workingAgent {
			m.stream.workingAgent = msg.AgentName
			m.cache.invalidate()
		}
		cmd := m.SetAgentInfo(msg.AgentName, msg.Model, msg.Description, msg.ContextLimit, msg.CompactionModel, msg.PrimaryContextLimit)
		return m, cmd
	case *runtime.TeamInfoEvent:
		m.SetTeamInfo(msg.AvailableAgents)
		return m, nil
	case *runtime.AgentSwitchingEvent:
		res := m.SetAgentSwitching(msg.Switching, msg.FromAgent, msg.ToAgent)
		cmds := []tea.Cmd{res.Cmd}
		for _, timer := range res.Timers {
			cmds = append(cmds, timer.Cmd())
		}
		return m, tea.Batch(cmds...)
	case transferTimerMsg:
		cmd, dirty := m.transfer.handleTimer(msg)
		if dirty {
			m.cache.invalidate()
		}
		return m, cmd
	case *runtime.ToolsetInfoEvent:
		if m.stream.cancelled && msg.Loading {
			return m, nil
		}
		m.SetToolsetInfo(msg.AvailableTools, msg.Loading)
		if msg.Loading {
			cmd := m.startSpinner()
			return m, cmd
		}
		m.stopSpinner()
		return m, nil
	case messages.StreamCancelledMsg:
		m.stream.cancel()
		m.transfer.clear()
		m.toolsLoading = false
		m.title.regenerating = false
		m.usage.clearCompacting()
		if m.spinnerActive {
			m.spinnerActive = false
			m.spinner.Stop()
		}
		m.rag.stopAll()
		m.cache.invalidate()
		return m, nil
	case messages.SessionToggleChangedMsg:
		m.cache.invalidate()
		return m, nil
	case messages.ThemeChangedMsg:
		m.todoComp.InvalidateCache()
		m.cache.invalidate()
		return m, nil
	default:
		tick, isTick := msg.(animation.TickMsg)
		if !isTick {
			return m, nil
		}
		needsInvalidate := m.transfer.updateTick(tick)
		if m.toolsLoading || m.stream.workingAgent != "" || m.title.regenerating {
			if m.spinner.UpdateTick(tick) {
				needsInvalidate = true
			}
		}
		if m.rag.updateTick(tick) {
			needsInvalidate = true
		}
		if needsInvalidate {
			m.cache.invalidateAnimation()
		}
		return m, nil
	}
}

func (m *model) VisualGeneration() uint64 { return m.cache.generation }

// View renders the component.
func (m *model) View() string {
	var content string
	if m.mode == ModeVertical {
		content = m.verticalView()
	} else {
		content = m.collapsedView()
	}

	if m.layoutCfg.PaddingLeft > 0 || m.layoutCfg.PaddingRight > 0 {
		leftPad := strings.Repeat(" ", m.layoutCfg.PaddingLeft)
		rightPad := strings.Repeat(" ", m.layoutCfg.PaddingRight)
		lines := strings.Split(content, "\n")
		for i, line := range lines {
			lines[i] = leftPad + line + rightPad
		}
		content = strings.Join(lines, "\n")
	}

	return content
}

func (m *model) SetSize(width, height int) tea.Cmd {
	if m.width == width && m.height == height {
		return nil
	}
	m.width = width
	m.height = height
	m.updateScrollviewPosition()
	m.updateTitleInputWidth()
	m.cache.invalidate()
	return nil
}

func (m *model) updateTitleInputWidth() {
	m.title.updateInputWidth(m.contentWidth(false), lipgloss.Width(m.starIndicator()), m.mode == ModeCollapsed)
}

func (m *model) SetPosition(x, y int) tea.Cmd {
	m.xPos = x
	m.yPos = y
	m.updateScrollviewPosition()
	return nil
}

func (m *model) updateScrollviewPosition() {
	m.scrollview.SetPosition(m.xPos+m.layoutCfg.PaddingLeft, m.yPos)
}

func (m *model) GetSize() (width, height int) {
	return m.width, m.height
}

func (m *model) SetMode(mode Mode) {
	if mode != ModeVertical {
		m.ClearScrollbarPointer()
	}
	m.mode = mode
	m.cache.invalidate()
}

func (m *model) SetMirroredPadding(mirrored bool) {
	cfg := DefaultLayoutConfig()
	if mirrored {
		cfg.PaddingLeft, cfg.PaddingRight = cfg.PaddingRight, cfg.PaddingLeft
	}
	if m.layoutCfg == cfg {
		return
	}
	m.layoutCfg = cfg
	m.updateScrollviewPosition()
	m.updateTitleInputWidth()
	m.cache.invalidate()
}

func (m *model) metrics(scrollbarVisible bool) Metrics {
	return m.layoutCfg.Compute(m.width, scrollbarVisible)
}

func (m *model) contentWidth(scrollbarVisible bool) int {
	return m.metrics(scrollbarVisible).ContentWidth
}

func (m *model) IsCollapsed() bool {
	return m.collapsed
}

func (m *model) ToggleCollapsed() {
	m.collapsed = !m.collapsed
	if !m.collapsed && m.preferredWidth < MinWidth {
		m.preferredWidth = DefaultWidth
	}
}

func (m *model) SetCollapsed(collapsed bool) {
	m.collapsed = collapsed
	if !collapsed && m.preferredWidth < MinWidth {
		m.preferredWidth = DefaultWidth
	}
}

func (m *model) GetPreferredWidth() int {
	return m.preferredWidth
}

func (m *model) SetPreferredWidth(width int) {
	m.preferredWidth = width
}

func (m *model) ClampWidth(width, windowInnerWidth int) int {
	maxWidth := min(int(float64(windowInnerWidth)*MaxWidthPercent), windowInnerWidth-20)
	return max(MinWidth, min(width, maxWidth))
}

func (m *model) HandleTitleClick() bool {
	return m.title.handleClick()
}

func (m *model) BeginTitleEdit() {
	m.title.beginEdit(m.contentWidth(false), lipgloss.Width(m.starIndicator()), m.mode == ModeCollapsed)
	m.cache.invalidate()
}

func (m *model) CursorInput() input.Cursor {
	return m.title.cursorInput()
}

func (m *model) IsEditingTitle() bool {
	return m.title.editing
}

func (m *model) CommitTitleEdit() string {
	title := m.title.commitEdit()
	m.cache.invalidate()
	return title
}

func (m *model) PendingTitleEditID() uint64 {
	return m.title.pendingEditID()
}

func (m *model) RollbackTitleEdit(editID uint64) {
	if m.title.rollbackEdit(editID) {
		m.cache.invalidate()
	}
}

func (m *model) CancelTitleEdit() {
	m.title.cancelEdit()
	m.cache.invalidate()
}

func (m *model) UpdateTitleInput(msg tea.Msg) tea.Cmd {
	cmd := m.title.updateInput(msg)
	m.cache.invalidate()
	return cmd
}
