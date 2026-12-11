package tui

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/app"
	"github.com/docker/docker-agent/pkg/config/types"
	"github.com/docker/docker-agent/pkg/effort"
	"github.com/docker/docker-agent/pkg/harness"
	"github.com/docker/docker-agent/pkg/paths"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/runtime/inspection"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tools"
	"github.com/docker/docker-agent/pkg/tools/lifecycle"
	"github.com/docker/docker-agent/pkg/tui/commands"
	commanddefaults "github.com/docker/docker-agent/pkg/tui/commands/defaults"
	"github.com/docker/docker-agent/pkg/tui/components/completion"
	"github.com/docker/docker-agent/pkg/tui/messages"
)

type harnessThinkingTestRuntime struct {
	stubRuntime

	mu                    sync.Mutex
	currentAgent          string
	transferActive        bool
	manualSeq             uint64
	currentManualSeq      uint64
	transferBase          string
	transferBaseSeq       uint64
	transferBaseDeferred  bool
	setAgentErr           error
	beforeSetCurrentAgent func()
	onSetCurrentAgent     func()
	agentCommands         types.Commands
	toolsetStatuses       []tools.ToolsetStatus
	levels                []effort.Level
	levelsByAgent         map[string][]effort.Level
	currentEffort         effort.Level
	currentEffortByAgent  map[string]effort.Level
	started               chan struct{}
	release               chan struct{}
	warmed                atomic.Bool
	coldNonBlock          bool
	setCalls              atomic.Int32
	lastSetLevel          atomic.Value
	lastSetAgent          atomic.Value
	lastCycleAgent        atomic.Value
	lastLevelsAgent       atomic.Value
}

func (*harnessThinkingTestRuntime) SupportsModelSwitching() bool { return true }

func (r *harnessThinkingTestRuntime) CurrentAgentName(context.Context) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.currentAgent != "" {
		return r.currentAgent
	}
	return "root"
}

func (r *harnessThinkingTestRuntime) SetCurrentAgent(ctx context.Context, name string) error {
	_, _, err := r.SetCurrentAgentForSession(ctx, nil, name)
	return err
}

func (r *harnessThinkingTestRuntime) SetCurrentAgentForSession(_ context.Context, sess *session.Session, name string) (routeAgent string, routeGen uint64, err error) {
	r.mu.Lock()
	before := r.beforeSetCurrentAgent
	r.mu.Unlock()
	if before != nil {
		before()
	}

	r.mu.Lock()
	if r.setAgentErr != nil {
		err = r.setAgentErr
		r.mu.Unlock()
		return "", 0, err
	}
	r.manualSeq++
	seq := r.manualSeq
	if r.transferActive {
		r.transferBase = name
		r.transferBaseSeq = seq
		r.transferBaseDeferred = true
	} else {
		r.currentAgent = name
		r.currentManualSeq = seq
	}
	if sess != nil {
		routeAgent, routeGen = sess.RouteAgentState()
	}
	cb := r.onSetCurrentAgent
	r.mu.Unlock()
	if cb != nil {
		cb()
	}
	return routeAgent, routeGen, nil
}

func (r *harnessThinkingTestRuntime) TransferAgentState() (active bool, deferredManual, current string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	current = r.currentAgent
	if current == "" {
		current = "root"
	}
	if !r.transferActive {
		return false, "", current
	}
	if r.transferBaseDeferred {
		return true, r.transferBase, current
	}
	return true, "", current
}

func (r *harnessThinkingTestRuntime) manualSequence() uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.manualSeq
}

func (r *harnessThinkingTestRuntime) pushTransferAfter(target string, announcedManualSeq uint64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.transferActive {
		base := r.currentAgent
		if base == "" {
			base = "root"
		}
		r.transferBase = base
		r.transferBaseSeq = r.currentManualSeq
		r.transferBaseDeferred = r.currentManualSeq > announcedManualSeq
	} else if r.transferBaseSeq > announcedManualSeq {
		r.transferBaseDeferred = true
	}
	r.currentManualSeq = 0
	r.transferActive = true
	r.currentAgent = target
}

func (r *harnessThinkingTestRuntime) popTransfer(fallback string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	base := r.transferBase
	baseSeq := r.transferBaseSeq
	if base == "" {
		base = fallback
		baseSeq = 0
	}
	r.transferActive = false
	r.transferBase = ""
	r.transferBaseSeq = 0
	r.transferBaseDeferred = false
	r.currentManualSeq = baseSeq
	r.currentAgent = base
}

func (r *harnessThinkingTestRuntime) setTransferState(active bool, current, base string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !active || !r.transferActive {
		r.transferBaseDeferred = false
		r.transferBaseSeq = 0
	}
	r.transferActive = active
	r.currentAgent = current
	r.transferBase = base
	r.currentManualSeq = 0
}

func (r *harnessThinkingTestRuntime) setCurrentAgentDirect(name string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.currentAgent = name
	r.currentManualSeq = 0
}

func (r *harnessThinkingTestRuntime) deferredTransferBase() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.transferBase
}

// opaqueTransferThinkingRuntime wraps harnessThinkingTestRuntime without
// exposing TransferAgentState so tests can exercise the pure-TUI fallback path.
type opaqueTransferThinkingRuntime struct {
	stubRuntime

	inner *harnessThinkingTestRuntime
}

func (r *opaqueTransferThinkingRuntime) SupportsModelSwitching() bool {
	return r.inner.SupportsModelSwitching()
}

func (r *opaqueTransferThinkingRuntime) CurrentAgentName(ctx context.Context) string {
	return r.inner.CurrentAgentName(ctx)
}

func (r *opaqueTransferThinkingRuntime) SetCurrentAgent(ctx context.Context, name string) error {
	return r.inner.SetCurrentAgent(ctx, name)
}

func (r *opaqueTransferThinkingRuntime) CurrentAgentInfo(ctx context.Context) runtime.CurrentAgentInfo {
	return r.inner.CurrentAgentInfo(ctx)
}

func (r *opaqueTransferThinkingRuntime) CurrentAgentToolsetStatuses() []tools.ToolsetStatus {
	return r.inner.CurrentAgentToolsetStatuses()
}

func (r *opaqueTransferThinkingRuntime) CurrentAgentThinkingLevels(ctx context.Context) []effort.Level {
	return r.inner.CurrentAgentThinkingLevels(ctx)
}

func (r *opaqueTransferThinkingRuntime) AgentThinkingLevels(ctx context.Context, agentName string) []effort.Level {
	return r.inner.AgentThinkingLevels(ctx, agentName)
}

func (r *opaqueTransferThinkingRuntime) CycleAgentThinkingLevel(ctx context.Context, agentName string) (effort.Level, error) {
	return r.inner.CycleAgentThinkingLevel(ctx, agentName)
}

func (r *opaqueTransferThinkingRuntime) SetAgentThinkingLevel(ctx context.Context, agentName string, level effort.Level) (effort.Level, error) {
	return r.inner.SetAgentThinkingLevel(ctx, agentName, level)
}

func (r *harnessThinkingTestRuntime) CurrentAgentInfo(ctx context.Context) runtime.CurrentAgentInfo {
	return runtime.CurrentAgentInfo{
		Name:     r.CurrentAgentName(ctx),
		Commands: r.agentCommands,
	}
}

func (r *harnessThinkingTestRuntime) CurrentAgentToolsetStatuses() []tools.ToolsetStatus {
	return r.toolsetStatuses
}

func (r *harnessThinkingTestRuntime) wait(ctx context.Context) {
	if r.started != nil {
		select {
		case <-r.started:
		default:
			close(r.started)
		}
	}
	if r.release != nil {
		select {
		case <-r.release:
		case <-ctx.Done():
		}
	}
}

func (r *harnessThinkingTestRuntime) levelsForAgent(agentName string) []effort.Level {
	if r.levelsByAgent != nil {
		if lvls, ok := r.levelsByAgent[agentName]; ok {
			return lvls
		}
	}
	return r.levels
}

func (r *harnessThinkingTestRuntime) CurrentAgentThinkingLevels(ctx context.Context) []effort.Level {
	return r.AgentThinkingLevels(ctx, r.CurrentAgentName(ctx))
}

func (r *harnessThinkingTestRuntime) currentEffortForAgent(agentName string) effort.Level {
	if r.currentEffortByAgent != nil {
		if cur, ok := r.currentEffortByAgent[agentName]; ok {
			return cur
		}
	}
	return r.currentEffort
}

func (r *harnessThinkingTestRuntime) AgentThinkingLevels(ctx context.Context, agentName string) []effort.Level {
	if r.coldNonBlock && harness.NonBlockingDiscovery(ctx) && !r.warmed.Load() {
		harness.MarkDiscoveryPending(ctx)
		return nil
	}
	r.wait(ctx)
	r.warmed.Store(true)
	r.lastLevelsAgent.Store(agentName)
	return r.levelsForAgent(agentName)
}

func (r *harnessThinkingTestRuntime) AgentThinkingState(ctx context.Context, agentName string) ([]effort.Level, effort.Level) {
	return r.AgentThinkingLevels(ctx, agentName), r.currentEffortForAgent(agentName)
}

func (r *harnessThinkingTestRuntime) CycleAgentThinkingLevel(ctx context.Context, agentName string) (effort.Level, error) {
	r.wait(ctx)
	r.lastCycleAgent.Store(agentName)
	lvls := r.levelsForAgent(agentName)
	if len(lvls) == 0 {
		return "", runtime.ErrUnsupported
	}
	return lvls[0], nil
}

func (r *harnessThinkingTestRuntime) SetAgentThinkingLevel(ctx context.Context, agentName string, level effort.Level) (effort.Level, error) {
	r.wait(ctx)
	r.setCalls.Add(1)
	r.lastSetAgent.Store(agentName)
	r.lastSetLevel.Store(level)
	return level, nil
}

func TestOpenEffortPickerDoesNotOpenEmptyDialogForHarness(t *testing.T) {
	t.Parallel()

	m := newTabLifecycleModel(t)
	m.application = app.New(t.Context(), &harnessThinkingTestRuntime{currentAgent: "coder"}, session.New())
	m.activeTab.sessionState.SetAvailableAgents([]runtime.AgentDetails{{
		Name:     "coder",
		Model:    "antigravity/gemini-4-hydrogen-high",
		Thinking: "high",
		ExecutionCapabilities: &inspection.ExecutionCapabilities{
			Mode: inspection.ExecutionModeHarness,
		},
	}})
	m.activeTab.sessionState.SetCurrentAgentName("coder")

	_, cmd := m.openEffortPicker()
	require.NotNil(t, cmd)
	_, _ = m.Update(cmd())
	assert.False(t, m.dialogMgr.Open(), "must not open an empty effort picker when runtime reports no supported levels")
	assert.True(t, m.notification.Open(), "expected an informational notification instead of an empty dialog")
}

func TestOpenEffortPickerRecoversFromStaleBlankHarnessLabel(t *testing.T) {
	t.Parallel()

	rt := &harnessThinkingTestRuntime{
		currentAgent:  "coder",
		levels:        []effort.Level{effort.Low, effort.Medium, effort.High},
		currentEffort: effort.High,
	}
	m := newTabLifecycleModel(t)
	m.application = app.New(t.Context(), rt, session.New())
	m.activeTab.sessionState.SetAvailableAgents([]runtime.AgentDetails{{
		Name:     "coder",
		Model:    "antigravity/gemini-4-hydrogen-high",
		Thinking: "", // stale blank label after an earlier cold/failed discovery
		ExecutionCapabilities: &inspection.ExecutionCapabilities{
			Mode: inspection.ExecutionModeHarness,
		},
	}})
	m.activeTab.sessionState.SetCurrentAgentName("coder")

	_, cmd := m.openEffortPicker()
	require.NotNil(t, cmd)
	_, _ = m.Update(cmd())
	require.True(t, m.dialogMgr.Open(), "bare /effort must recover and open the picker once harness discovery succeeds")

	// Pressing Enter immediately must confirm the newly resolved current effort
	// ("high") rather than unintentionally changing to the first option ("low").
	_, selectCmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	require.NotNil(t, selectCmd)
	for _, msg := range collectMsgs(selectCmd) {
		_, next := m.Update(msg)
		if next != nil {
			_, _ = m.Update(next())
		}
	}
	assert.Equal(t, effort.High, rt.lastSetLevel.Load(), "picker must initialize selection from resolved current effort")
}

func TestDisplayOnlyTeamInfoRefreshUpdatesThinkingWithoutClearingCurrentAgent(t *testing.T) {
	t.Parallel()

	m := newTabLifecycleModel(t)
	m.activeTab.sessionState.SetAvailableAgents([]runtime.AgentDetails{{
		Name:     "coder",
		Model:    "antigravity/gemini-4-hydrogen-high",
		Thinking: "",
		ExecutionCapabilities: &inspection.ExecutionCapabilities{
			Mode: inspection.ExecutionModeHarness,
		},
	}})
	m.activeTab.sessionState.SetCurrentAgentName("coder")

	_, _ = m.Update(runtime.TeamInfo([]runtime.AgentDetails{{
		Name:     "coder",
		Model:    "antigravity/gemini-4-hydrogen-high",
		Thinking: "high",
		ExecutionCapabilities: &inspection.ExecutionCapabilities{
			Mode: inspection.ExecutionModeHarness,
		},
	}}, ""))

	assert.Equal(t, "coder", m.activeTab.sessionState.CurrentAgentName(),
		"display-only TeamInfo refresh with empty CurrentAgent must preserve active agent name")
	assert.Equal(t, "high", m.activeTab.sessionState.GetCurrentAgent().Thinking,
		"display-only TeamInfo refresh must populate the resolved thinking label")
}

// levelsOnlyHarnessRuntime wraps harnessThinkingTestRuntime and intentionally
// omits AgentThinkingState to exercise the sidebar-label fallback path.
type levelsOnlyHarnessRuntime struct {
	stubRuntime

	inner *harnessThinkingTestRuntime
}

func (levelsOnlyHarnessRuntime) SupportsModelSwitching() bool { return true }

func (r levelsOnlyHarnessRuntime) CurrentAgentName(ctx context.Context) string {
	return r.inner.CurrentAgentName(ctx)
}

func (r levelsOnlyHarnessRuntime) AgentThinkingLevels(ctx context.Context, agentName string) []effort.Level {
	return r.inner.AgentThinkingLevels(ctx, agentName)
}

func (r levelsOnlyHarnessRuntime) CurrentAgentThinkingLevels(ctx context.Context) []effort.Level {
	return r.inner.CurrentAgentThinkingLevels(ctx)
}

func (r levelsOnlyHarnessRuntime) SetAgentThinkingLevel(ctx context.Context, agentName string, level effort.Level) (effort.Level, error) {
	return r.inner.SetAgentThinkingLevel(ctx, agentName, level)
}

func TestOpenEffortPickerResolvedCurrentLevelVsSidebarFallback(t *testing.T) {
	t.Parallel()

	t.Run("resolved adaptive effort overrides stale sidebar label", func(t *testing.T) {
		t.Parallel()

		rt := &harnessThinkingTestRuntime{
			currentAgent:  "coder",
			levels:        []effort.Level{effort.Low, effort.Medium, effort.High},
			currentEffort: "", // adaptive / unset
		}
		m := newTabLifecycleModel(t)
		m.application = app.New(t.Context(), rt, session.New())
		m.activeTab.sessionState.SetAvailableAgents([]runtime.AgentDetails{{
			Name:     "coder",
			Model:    "claude-code",
			Thinking: "high", // stale sidebar label
			ExecutionCapabilities: &inspection.ExecutionCapabilities{
				Mode: inspection.ExecutionModeHarness,
			},
		}})
		m.activeTab.sessionState.SetCurrentAgentName("coder")

		_, cmd := m.openEffortPicker()
		require.NotNil(t, cmd)
		_, _ = m.Update(cmd())
		require.True(t, m.dialogMgr.Open())

		_, selectCmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
		require.NotNil(t, selectCmd)
		for _, msg := range collectMsgs(selectCmd) {
			_, next := m.Update(msg)
			if next != nil {
				_, _ = m.Update(next())
			}
		}
		assert.Equal(t, effort.Low, rt.lastSetLevel.Load(),
			"resolved adaptive state must not fall back to stale sidebar thinking label")
	})

	t.Run("fallback runtime without AgentThinkingState initializes picker from sidebar label", func(t *testing.T) {
		t.Parallel()

		inner := &harnessThinkingTestRuntime{
			currentAgent: "coder",
			levels:       []effort.Level{effort.Low, effort.Medium, effort.High},
		}
		rt := levelsOnlyHarnessRuntime{inner: inner}
		m := newTabLifecycleModel(t)
		m.application = app.New(t.Context(), rt, session.New())
		m.activeTab.sessionState.SetAvailableAgents([]runtime.AgentDetails{{
			Name:     "coder",
			Model:    "antigravity/gemini-4-hydrogen-high",
			Thinking: "high",
			ExecutionCapabilities: &inspection.ExecutionCapabilities{
				Mode: inspection.ExecutionModeHarness,
			},
		}})
		m.activeTab.sessionState.SetCurrentAgentName("coder")

		_, cmd := m.openEffortPicker()
		require.NotNil(t, cmd)
		_, _ = m.Update(cmd())
		require.True(t, m.dialogMgr.Open())

		_, selectCmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
		require.NotNil(t, selectCmd)
		for _, msg := range collectMsgs(selectCmd) {
			_, next := m.Update(msg)
			if next != nil {
				_, _ = m.Update(next())
			}
		}
		assert.Equal(t, effort.High, inner.lastSetLevel.Load())
	})
}

func TestHarnessEffortActionsDoNotBlockTUIUpdateLoop(t *testing.T) {
	t.Parallel()

	rt := &harnessThinkingTestRuntime{
		currentAgent: "coder",
		levels:       []effort.Level{effort.Low, effort.Medium, effort.High},
		started:      make(chan struct{}),
		release:      make(chan struct{}),
	}
	m := newTabLifecycleModel(t)
	m.application = app.New(t.Context(), rt, session.New())
	m.activeTab.sessionState.SetAvailableAgents([]runtime.AgentDetails{{
		Name:     "coder",
		Model:    "antigravity/gemini-4-hydrogen-high",
		Thinking: "high",
		ExecutionCapabilities: &inspection.ExecutionCapabilities{
			Mode: inspection.ExecutionModeHarness,
		},
	}})
	m.activeTab.sessionState.SetCurrentAgentName("coder")

	// Trigger bare /effort: Update must return immediately while discovery runs in the tea.Cmd.
	_, cmd := m.Update(messages.SetThinkingLevelMsg{})
	require.NotNil(t, cmd)

	resultCh := make(chan tea.Msg, 1)
	go func() { resultCh <- cmd() }()
	<-rt.started

	// Process an unrelated message on the update loop while discovery is still blocked.
	_, _ = m.Update(tea.WindowSizeMsg{Width: 120, Height: 40})

	close(rt.release)
	_, _ = m.Update(<-resultCh)
	assert.True(t, m.dialogMgr.Open())
}

func TestOpenEffortPickerDiscardsStaleResultAfterTabSwitch(t *testing.T) {
	t.Parallel()

	rt := &harnessThinkingTestRuntime{
		currentAgent: "coder",
		levels:       []effort.Level{effort.Low, effort.Medium, effort.High},
		started:      make(chan struct{}),
		release:      make(chan struct{}),
	}
	m := newTabLifecycleModel(t)
	m.application = app.New(t.Context(), rt, session.New())
	m.activeTab.sessionState.SetAvailableAgents([]runtime.AgentDetails{{
		Name:     "coder",
		Model:    "antigravity/gemini-4-hydrogen-high",
		Thinking: "high",
		ExecutionCapabilities: &inspection.ExecutionCapabilities{
			Mode: inspection.ExecutionModeHarness,
		},
	}})
	m.activeTab.sessionState.SetCurrentAgentName("coder")

	_, cmd := m.Update(messages.SetThinkingLevelMsg{})
	require.NotNil(t, cmd)

	resultCh := make(chan tea.Msg, 1)
	go func() { resultCh <- cmd() }()
	<-rt.started

	// Switch to a newly spawned second tab while discovery is still pending.
	_, _ = m.handleSpawnSession("/second")

	close(rt.release)
	_, followCmd := m.Update(<-resultCh)
	assert.Nil(t, followCmd, "stale picker load result from tab 1 must be discarded after switching to tab 2")
	assert.Nil(t, m.dialogMgr.TopDialog(), "picker from tab 1 must not open in tab 2")
}

func TestEffortPickerSelectionDiscardsAfterTabSwitch(t *testing.T) {
	t.Parallel()

	tab1RT := &harnessThinkingTestRuntime{
		currentAgent: "coder",
		levels:       []effort.Level{effort.Low, effort.Medium, effort.High},
	}
	tab2RT := &harnessThinkingTestRuntime{
		currentAgent: "coder",
		levels:       []effort.Level{effort.Low, effort.High},
	}

	m := newTabLifecycleModel(t)
	tab1App := app.New(t.Context(), tab1RT, session.New())
	tab1ID := m.supervisor.ActiveID()
	m.supervisor.ReplaceRunnerApp(t.Context(), tab1ID, tab1App, "/tab1", nil)
	m.initSessionComponents(tab1ID, tab1App, tab1App.Session())
	m.activeTab.sessionState.SetAvailableAgents([]runtime.AgentDetails{{
		Name:     "coder",
		Model:    "antigravity/gemini-4-hydrogen-high",
		Thinking: "high",
		ExecutionCapabilities: &inspection.ExecutionCapabilities{
			Mode: inspection.ExecutionModeHarness,
		},
	}})
	m.activeTab.sessionState.SetCurrentAgentName("coder")

	// Open the effort picker on tab 1.
	_, loadCmd := m.Update(messages.SetThinkingLevelMsg{})
	require.NotNil(t, loadCmd)
	_, _ = m.Update(loadCmd())
	require.True(t, m.dialogMgr.Open(), "effort picker should open synchronously on tab 1")

	// User presses Enter on tab 1; extract the sequenced SetThinkingLevelMsg.
	_, selectCmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	require.NotNil(t, selectCmd)
	var setMsg messages.SetThinkingLevelMsg
	var foundSet bool
	for _, msg := range collectMsgs(selectCmd) {
		if sm, ok := msg.(messages.SetThinkingLevelMsg); ok {
			setMsg = sm
			foundSet = true
		}
	}
	require.True(t, foundSet, "picker Enter must emit SetThinkingLevelMsg")
	require.NotNil(t, setMsg.Target, "picker selection must carry originating tab target")

	// Switch to tab 2 before the queued SetThinkingLevelMsg is processed.
	tab2Sess := session.New(session.WithWorkingDir("/tab2"))
	tab2App := app.New(t.Context(), tab2RT, tab2Sess)
	tab2ID := m.supervisor.AddSession(t.Context(), tab2App, tab2Sess, "/tab2", nil)
	_, _ = m.handleSwitchTab(tab2ID)
	require.Same(t, tab2App, m.application)

	// Delivering tab 1's picker selection on tab 2 must be ignored.
	_, applyCmd := m.Update(setMsg)
	assert.Nil(t, applyCmd, "stale picker selection must not schedule SetAgentThinkingLevel on tab 2")
	assert.Zero(t, tab2RT.setCalls.Load(), "tab 2 runtime must never receive tab 1's picker selection")
	assert.Zero(t, tab1RT.setCalls.Load(), "discarded selection must not mutate tab 1 either")

	// Switching back to tab 1 and selecting from a freshly opened picker still applies to tab 1.
	_, _ = m.handleSwitchTab(tab1ID)
	_, loadCmd2 := m.Update(messages.SetThinkingLevelMsg{})
	require.NotNil(t, loadCmd2)
	_, _ = m.Update(loadCmd2())
	require.True(t, m.dialogMgr.Open())
	_, selectCmd2 := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	require.NotNil(t, selectCmd2)
	for _, msg := range collectMsgs(selectCmd2) {
		_, next := m.Update(msg)
		if next != nil {
			_, _ = m.Update(next())
		}
	}
	assert.Equal(t, int32(1), tab1RT.setCalls.Load(), "selection on the originating tab must apply to tab 1")
	assert.Zero(t, tab2RT.setCalls.Load())
}

func firstCompletionOpenMsg(msgs []tea.Msg) (completion.OpenMsg, bool) {
	for _, msg := range msgs {
		if open, ok := msg.(completion.OpenMsg); ok {
			return open, true
		}
	}
	return completion.OpenMsg{}, false
}

func openCompletionLabels(m *appModel) []string {
	if !m.completions.Open() {
		return nil
	}
	var labels []string
	for line := range strings.SplitSeq(ansi.Strip(m.completions.View()), "\n") {
		trimmed := strings.TrimSpace(strings.Trim(line, "│╭╮╰╯─ "))
		if trimmed != "" {
			labels = append(labels, trimmed)
		}
	}
	return labels
}

func assertNoUnscopedCompletionMsgs(t *testing.T, cmd tea.Cmd) {
	t.Helper()
	for _, msg := range collectMsgs(cmd) {
		switch msg.(type) {
		case completion.OpenMsg, completion.QueryMsg:
			assert.Failf(t, "unexpected unscoped completion message", "received %T", msg)
		}
	}
}

func TestTabEffortCompletionOpensPopupAfterAsyncDiscovery(t *testing.T) {
	t.Parallel()

	newCompletionModel := func(t *testing.T, rt *harnessThinkingTestRuntime) *appModel {
		t.Helper()
		if rt.currentAgent == "" {
			rt.currentAgent = "coder"
		}
		m := newTabLifecycleModel(t)
		m.application = app.New(t.Context(), rt, session.New())
		m.buildCommandCategories = func(ctx context.Context, _ tea.Model) []commands.Category {
			return commanddefaults.BuildCommandCategories(ctx, m.application)
		}
		// Re-initialize the tab components so editor argument completions bind to rt.
		m.initSessionComponents(m.supervisor.ActiveID(), m.application, m.application.Session())
		m.activeTab.sessionState.SetAvailableAgents([]runtime.AgentDetails{{
			Name:     "coder",
			Model:    "antigravity/gemini-4-hydrogen-high",
			Thinking: "high",
			ExecutionCapabilities: &inspection.ExecutionCapabilities{
				Mode: inspection.ExecutionModeHarness,
			},
		}})
		m.activeTab.sessionState.SetCurrentAgentName("coder")
		m.focusedPanel = PanelEditor
		m.activeTab.editor.SetValue("/effort ")
		return m
	}

	t.Run("delivers candidates when originating editor and input stay current", func(t *testing.T) {
		t.Parallel()

		rt := &harnessThinkingTestRuntime{
			levels:       []effort.Level{effort.Low, effort.Medium, effort.High},
			started:      make(chan struct{}),
			release:      make(chan struct{}),
			coldNonBlock: true,
		}
		m := newCompletionModel(t, rt)

		_, cmd := m.switchFocus()
		assert.Equal(t, PanelEditor, m.focusedPanel, "Tab on /effort with cold catalog must keep focus in editor")
		require.NotNil(t, cmd)

		resultCh := make(chan tea.Msg, 1)
		go func() { resultCh <- cmd() }()
		<-rt.started

		// Update loop remains responsive while catalog lookup runs.
		_, _ = m.Update(tea.WindowSizeMsg{Width: 120, Height: 40})

		close(rt.release)
		_, popupCmd := m.Update(<-resultCh)
		assertNoUnscopedCompletionMsgs(t, popupCmd)
		require.True(t, m.completions.Open(), "completing async discovery must open the effort completion popup synchronously")
		assert.Equal(t, []string{"low", "medium", "high"}, openCompletionLabels(m))
	})

	t.Run("filters candidates synchronously when input already carries an argument prefix", func(t *testing.T) {
		t.Parallel()

		rt := &harnessThinkingTestRuntime{
			levels:       []effort.Level{effort.Low, effort.Medium, effort.High},
			started:      make(chan struct{}),
			release:      make(chan struct{}),
			coldNonBlock: true,
		}
		m := newCompletionModel(t, rt)
		m.activeTab.editor.SetValue("/effort hi")

		_, cmd := m.switchFocus()
		require.NotNil(t, cmd)

		resultCh := make(chan tea.Msg, 1)
		go func() { resultCh <- cmd() }()
		<-rt.started

		close(rt.release)
		_, popupCmd := m.Update(<-resultCh)
		assertNoUnscopedCompletionMsgs(t, popupCmd)
		require.True(t, m.completions.Open())
		assert.Equal(t, []string{"high"}, openCompletionLabels(m))
	})

	t.Run("discards completion when input changed while discovery was pending", func(t *testing.T) {
		t.Parallel()

		rt := &harnessThinkingTestRuntime{
			levels:       []effort.Level{effort.Low, effort.Medium, effort.High},
			started:      make(chan struct{}),
			release:      make(chan struct{}),
			coldNonBlock: true,
		}
		m := newCompletionModel(t, rt)

		_, cmd := m.switchFocus()
		require.NotNil(t, cmd)

		resultCh := make(chan tea.Msg, 1)
		go func() { resultCh <- cmd() }()
		<-rt.started

		m.activeTab.editor.SetValue("different prompt")
		close(rt.release)
		_, popupCmd := m.Update(<-resultCh)
		assertNoUnscopedCompletionMsgs(t, popupCmd)
		assert.False(t, m.completions.Open(), "stale completion must not open after editor text changed")
		assert.Equal(t, PanelEditor, m.focusedPanel, "stale completion must not steal focus after text changed")
	})

	t.Run("second Tab after cache warms opens synchronously without unscoped completion messages", func(t *testing.T) {
		t.Parallel()

		rt := &harnessThinkingTestRuntime{
			levels:       []effort.Level{effort.Low, effort.Medium, effort.High},
			started:      make(chan struct{}),
			release:      make(chan struct{}),
			coldNonBlock: true,
		}
		m := newCompletionModel(t, rt)

		// First Tab triggers cold async discovery.
		_, cmd := m.switchFocus()
		require.NotNil(t, cmd)

		resultCh := make(chan tea.Msg, 1)
		go func() { resultCh <- cmd() }()
		<-rt.started

		// Catalog warms before the first Tab's load result is processed.
		close(rt.release)
		firstResult := <-resultCh

		// Second Tab hits the warm cache and must open synchronously without
		// queuing unscoped OpenMsg/QueryMsg messages.
		_, secondCmd := m.switchFocus()
		assertNoUnscopedCompletionMsgs(t, secondCmd)
		require.True(t, m.completions.Open(), "warm second Tab must open completion popup synchronously")
		assert.Equal(t, []string{"low", "medium", "high"}, openCompletionLabels(m))

		// Delivering the first Tab's load result afterward is a clean no-op.
		_, lateCmd := m.Update(firstResult)
		assertNoUnscopedCompletionMsgs(t, lateCmd)
		assert.True(t, m.completions.Open())
	})

	t.Run("discards completion when tab switches while discovery is pending", func(t *testing.T) {
		t.Parallel()

		rt := &harnessThinkingTestRuntime{
			levels:       []effort.Level{effort.Low, effort.Medium, effort.High},
			started:      make(chan struct{}),
			release:      make(chan struct{}),
			coldNonBlock: true,
		}
		m := newCompletionModel(t, rt)

		_, cmd := m.switchFocus()
		require.NotNil(t, cmd)

		resultCh := make(chan tea.Msg, 1)
		go func() { resultCh <- cmd() }()
		<-rt.started

		_, _ = m.handleSpawnSession("/second")
		close(rt.release)
		_, popupCmd := m.Update(<-resultCh)
		assertNoUnscopedCompletionMsgs(t, popupCmd)
		assert.False(t, m.completions.Open(), "stale completion from tab 1 must not open after switching to tab 2")
	})

	t.Run("Tab falls through immediately when harness definitively has no effort tiers", func(t *testing.T) {
		t.Parallel()

		// Non-discovery harness (e.g. codex) or warm negative cache: coldNonBlock is false and levels is empty.
		rt := &harnessThinkingTestRuntime{}
		m := newCompletionModel(t, rt)

		_, _ = m.switchFocus()
		assert.Equal(t, PanelContent, m.focusedPanel,
			"Tab must fall through to normal focus switching when harness definitively has no effort tiers")
	})

	t.Run("Tab falls through after cold discovery confirms no effort tiers", func(t *testing.T) {
		t.Parallel()

		rt := &harnessThinkingTestRuntime{
			levels:       nil,
			started:      make(chan struct{}),
			release:      make(chan struct{}),
			coldNonBlock: true,
		}
		m := newCompletionModel(t, rt)

		_, cmd := m.switchFocus()
		assert.Equal(t, PanelEditor, m.focusedPanel, "focus stays on editor while cold discovery is in flight")
		require.NotNil(t, cmd)

		resultCh := make(chan tea.Msg, 1)
		go func() { resultCh <- cmd() }()
		<-rt.started
		close(rt.release)

		_, _ = m.Update(<-resultCh)
		assert.Equal(t, PanelContent, m.focusedPanel,
			"Tab must fall through to focus switching once cold discovery confirms no effort tiers")
	})
}

func TestMultiTabEffortCompletionUsesActiveTabNotInitialApp(t *testing.T) {
	paths.SetDataDir(t.TempDir())
	t.Cleanup(func() { paths.SetDataDir("") })

	// Tab 1 (initialApp) supports only [low]; Tab 2 is a cold harness supporting [low, medium, high].
	tab1RT := &harnessThinkingTestRuntime{
		currentAgent: "coder",
		levels:       []effort.Level{effort.Low},
	}
	tab2RT := &harnessThinkingTestRuntime{
		currentAgent: "coder",
		levels:       []effort.Level{effort.Low, effort.Medium, effort.High},
		started:      make(chan struct{}),
		release:      make(chan struct{}),
		coldNonBlock: true,
	}

	tab1App := app.New(t.Context(), tab1RT, session.New(session.WithWorkingDir("/tab1")))
	spawner := func(ctx context.Context, workingDir string) (*app.App, *session.Session, func(), error) {
		sess := session.New(session.WithWorkingDir(workingDir))
		return app.New(ctx, tab2RT, sess), sess, func() {}, nil
	}

	model := New(t.Context(), spawner, tab1App, "/tab1", func() {}, WithExplicitSession())
	m, ok := model.(*appModel)
	require.True(t, ok)
	t.Cleanup(func() {
		m.cleanupAll()
		m.cleanupManagedResources()
	})

	// Spawn tab 2 and switch to it.
	_, _ = m.handleSpawnSession("/tab2")
	m.activeTab.sessionState.SetAvailableAgents([]runtime.AgentDetails{{
		Name:     "coder",
		Model:    "antigravity/gemini-4-hydrogen-high",
		Thinking: "high",
		ExecutionCapabilities: &inspection.ExecutionCapabilities{
			Mode: inspection.ExecutionModeHarness,
		},
	}})
	m.activeTab.sessionState.SetCurrentAgentName("coder")
	m.focusedPanel = PanelEditor
	m.activeTab.editor.SetValue("/effort ")

	// Pressing Tab on tab 2 must query tab 2's cold harness (not initialApp's [low]).
	_, cmd := m.switchFocus()
	assert.Equal(t, PanelEditor, m.focusedPanel)
	require.NotNil(t, cmd)

	resultCh := make(chan tea.Msg, 1)
	go func() { resultCh <- cmd() }()
	<-tab2RT.started
	close(tab2RT.release)

	_, popupCmd := m.Update(<-resultCh)
	assertNoUnscopedCompletionMsgs(t, popupCmd)
	require.True(t, m.completions.Open(), "tab 2 async completion must open the popup")
	assert.Equal(t, []string{"low", "medium", "high"}, openCompletionLabels(m),
		"tab 2 must complete with tab 2's effort levels, not initialApp's")
}

func TestAsyncEffortMutationTargetsOriginatingAgentAfterAgentSwitch(t *testing.T) {
	t.Parallel()

	newTwoAgentModel := func(t *testing.T, rt *harnessThinkingTestRuntime) *appModel {
		t.Helper()
		m := newTabLifecycleModel(t)
		m.application = app.New(t.Context(), rt, session.New())
		m.activeTab.sessionState.SetAvailableAgents([]runtime.AgentDetails{
			{
				Name:     "coder",
				Model:    "antigravity/gemini-4-hydrogen-high",
				Thinking: "high",
				ExecutionCapabilities: &inspection.ExecutionCapabilities{
					Mode: inspection.ExecutionModeHarness,
				},
			},
			{
				Name:     "reviewer",
				Model:    "antigravity/gemini-4-hydrogen-low",
				Thinking: "low",
				ExecutionCapabilities: &inspection.ExecutionCapabilities{
					Mode: inspection.ExecutionModeHarness,
				},
			},
		})
		m.activeTab.sessionState.SetCurrentAgentName("coder")
		return m
	}

	t.Run("SetThinkingLevel mutates originating agent even after switching agents before execution", func(t *testing.T) {
		t.Parallel()

		rt := &harnessThinkingTestRuntime{
			currentAgent: "coder",
			levels:       []effort.Level{effort.Low, effort.Medium, effort.High},
		}
		m := newTwoAgentModel(t, rt)

		// Schedule /effort high while coder is active, without running the tea.Cmd yet.
		_, cmd := m.Update(messages.SetThinkingLevelMsg{Level: "high"})
		require.NotNil(t, cmd)

		// Switch active agent to reviewer before the async command runs.
		_, _ = m.handleSwitchAgent("reviewer")
		require.Equal(t, "reviewer", rt.CurrentAgentName(t.Context()))
		require.Equal(t, "reviewer", m.activeTab.sessionState.CurrentAgentName())

		// Executing the queued command must target coder, never reviewer.
		resMsg := cmd()
		assert.Equal(t, "coder", rt.lastSetAgent.Load(), "async /effort must mutate originating agent, not newly switched agent")
		assert.Equal(t, effort.High, rt.lastSetLevel.Load())

		// Delivering the result after switching away suppresses the stale notification.
		_, _ = m.Update(resMsg)
		assert.False(t, m.notification.Open(), "notification for coder must not show after switching to reviewer")
	})

	t.Run("CycleThinkingLevel mutates originating agent even after switching agents before execution", func(t *testing.T) {
		t.Parallel()

		rt := &harnessThinkingTestRuntime{
			currentAgent: "coder",
			levels:       []effort.Level{effort.Low, effort.Medium, effort.High},
		}
		m := newTwoAgentModel(t, rt)

		// Schedule Shift+Tab while coder is active, without running the tea.Cmd yet.
		_, cmd := m.handleCycleThinkingLevel()
		require.NotNil(t, cmd)

		// Switch active agent to reviewer before the async command runs.
		_, _ = m.handleSwitchAgent("reviewer")
		require.Equal(t, "reviewer", rt.CurrentAgentName(t.Context()))

		// Executing the queued command must cycle coder, never reviewer.
		_ = cmd()
		assert.Equal(t, "coder", rt.lastCycleAgent.Load(), "async cycle must mutate originating agent, not newly switched agent")
	})

	t.Run("OpenEffortPicker queries originating agent levels even if current agent changes", func(t *testing.T) {
		t.Parallel()

		rt := &harnessThinkingTestRuntime{
			currentAgent: "coder",
			levelsByAgent: map[string][]effort.Level{
				"coder":    {effort.Low, effort.High},
				"reviewer": {effort.Low, effort.Medium, effort.High},
			},
		}
		m := newTwoAgentModel(t, rt)

		_, cmd := m.openEffortPicker()
		require.NotNil(t, cmd)

		// Switch active agent before the async discovery runs.
		_, _ = m.handleSwitchAgent("reviewer")
		resMsg := cmd()
		assert.Equal(t, "coder", rt.lastLevelsAgent.Load(), "async picker discovery must query originating agent")

		// Staying on reviewer discards coder's picker result.
		_, _ = m.Update(resMsg)
		assert.False(t, m.dialogMgr.Open())
	})
}

func TestEffortActionsAfterAgentSwitchAndTrailingOutgoingStreamEvent(t *testing.T) {
	t.Parallel()

	newStreamingTwoAgentModel := func(t *testing.T, rt *harnessThinkingTestRuntime, agents []runtime.AgentDetails) (*appModel, string) {
		t.Helper()
		m := newTabLifecycleModel(t)
		sess := session.New()
		m.application = app.New(t.Context(), rt, sess)
		m.buildCommandCategories = func(ctx context.Context, _ tea.Model) []commands.Category {
			return commanddefaults.BuildCommandCategories(ctx, m.application)
		}
		m.initSessionComponents(m.supervisor.ActiveID(), m.application, sess)
		m.activeTab.sessionState.SetAvailableAgents(agents)
		m.activeTab.sessionState.SetCurrentAgentName("coder")
		return m, sess.ID
	}

	bothHarnessAgents := []runtime.AgentDetails{
		{
			Name:     "coder",
			Model:    "antigravity/gemini-4-hydrogen-high",
			Thinking: "high",
			ExecutionCapabilities: &inspection.ExecutionCapabilities{
				Mode: inspection.ExecutionModeHarness,
			},
		},
		{
			Name:     "reviewer",
			Model:    "antigravity/gemini-4-hydrogen-low",
			Thinking: "low",
			ExecutionCapabilities: &inspection.ExecutionCapabilities{
				Mode: inspection.ExecutionModeHarness,
			},
		},
	}

	t.Run("/effort level targets switched agent despite trailing outgoing AgentChoice events", func(t *testing.T) {
		t.Parallel()

		rt := &harnessThinkingTestRuntime{
			currentAgent: "coder",
			levels:       []effort.Level{effort.Low, effort.Medium, effort.High},
		}
		m, sessID := newStreamingTwoAgentModel(t, rt, bothHarnessAgents)

		// Switch agents while coder's stream still has an in-flight chunk.
		_, _ = m.handleSwitchAgent("reviewer")
		require.Equal(t, "reviewer", rt.CurrentAgentName(t.Context()))

		// Trailing outgoing AgentChoice overwrites sessionState.CurrentAgentName back to coder.
		_, _ = m.Update(runtime.AgentChoice("coder", sessID, "trailing chunk"))
		require.Equal(t, "coder", m.activeTab.sessionState.CurrentAgentName())
		require.Equal(t, "reviewer", rt.CurrentAgentName(t.Context()))

		// /effort high must still capture and mutate reviewer, never coder.
		_, cmd := m.Update(messages.SetThinkingLevelMsg{Level: "high"})
		require.NotNil(t, cmd)
		resMsg := cmd()
		assert.Equal(t, "reviewer", rt.lastSetAgent.Load(), "/effort must mutate authoritative runtime agent, not outgoing stream agent")
		assert.Equal(t, effort.High, rt.lastSetLevel.Load())

		// Another trailing outgoing chunk while the command was in flight must not suppress the notice.
		_, _ = m.Update(runtime.AgentChoice("coder", sessID, "late chunk"))
		_, _ = m.Update(resMsg)
		assert.True(t, m.notification.Open(), "notice for authoritative agent must still show after trailing outgoing event")
	})

	t.Run("Shift+Tab cycles switched agent despite trailing outgoing AgentChoice events", func(t *testing.T) {
		t.Parallel()

		rt := &harnessThinkingTestRuntime{
			currentAgent: "coder",
			levelsByAgent: map[string][]effort.Level{
				"coder":    {effort.Low, effort.High},
				"reviewer": {effort.Low, effort.Medium, effort.High},
			},
		}
		m, sessID := newStreamingTwoAgentModel(t, rt, bothHarnessAgents)

		_, _ = m.handleSwitchAgent("reviewer")
		_, _ = m.Update(runtime.AgentChoice("coder", sessID, "trailing chunk"))
		require.Equal(t, "coder", m.activeTab.sessionState.CurrentAgentName())
		require.Equal(t, "reviewer", rt.CurrentAgentName(t.Context()))

		_, cmd := m.handleCycleThinkingLevel()
		require.NotNil(t, cmd)
		_ = cmd()
		assert.Equal(t, "reviewer", rt.lastCycleAgent.Load(), "Shift+Tab must cycle authoritative runtime agent, not outgoing stream agent")
	})

	t.Run("Shift+Tab unsupported notice still displays after trailing outgoing AgentChoice", func(t *testing.T) {
		t.Parallel()

		rt := &harnessThinkingTestRuntime{
			currentAgent: "coder",
			levelsByAgent: map[string][]effort.Level{
				"coder":    {effort.Low, effort.High},
				"reviewer": nil, // reviewer does not support thinking levels
			},
		}
		m, sessID := newStreamingTwoAgentModel(t, rt, bothHarnessAgents)

		_, _ = m.handleSwitchAgent("reviewer")
		_, _ = m.Update(runtime.AgentChoice("coder", sessID, "trailing chunk"))
		require.Equal(t, "coder", m.activeTab.sessionState.CurrentAgentName())

		_, cmd := m.handleCycleThinkingLevel()
		require.NotNil(t, cmd)
		resMsg := cmd()
		assert.Equal(t, "reviewer", rt.lastCycleAgent.Load())

		_, _ = m.Update(runtime.AgentChoice("coder", sessID, "late chunk"))
		_, _ = m.Update(resMsg)
		assert.True(t, m.notification.Open(), "unsupported notice for reviewer must not be dropped by trailing coder chunk")
	})

	t.Run("bare /effort picker and selection target switched harness agent over outgoing native agent", func(t *testing.T) {
		t.Parallel()

		rt := &harnessThinkingTestRuntime{
			currentAgent: "coder",
			levelsByAgent: map[string][]effort.Level{
				"reviewer": {effort.Low, effort.Medium, effort.High},
			},
		}
		mixedAgents := []runtime.AgentDetails{
			{
				Name:     "coder",
				Provider: "openai",
				Model:    "gpt-5",
				Thinking: "high",
			},
			{
				Name:     "reviewer",
				Model:    "antigravity/gemini-4-hydrogen-low",
				Thinking: "low",
				ExecutionCapabilities: &inspection.ExecutionCapabilities{
					Mode: inspection.ExecutionModeHarness,
				},
			},
		}
		m, sessID := newStreamingTwoAgentModel(t, rt, mixedAgents)

		_, _ = m.handleSwitchAgent("reviewer")
		_, _ = m.Update(runtime.AgentChoice("coder", sessID, "trailing chunk"))
		require.Equal(t, "coder", m.activeTab.sessionState.CurrentAgentName())

		// Bare /effort must inspect reviewer (harness) instead of coder (native).
		_, loadCmd := m.Update(messages.SetThinkingLevelMsg{})
		require.NotNil(t, loadCmd)
		loadRes := loadCmd()
		assert.Equal(t, "reviewer", rt.lastLevelsAgent.Load())

		_, _ = m.Update(runtime.AgentChoice("coder", sessID, "late chunk"))
		_, _ = m.Update(loadRes)
		require.True(t, m.dialogMgr.Open(), "effort picker must open for reviewer despite trailing coder events")

		// Selecting an item from the picker while trailing coder events arrive must mutate reviewer.
		_, _ = m.Update(runtime.AgentChoice("coder", sessID, "another late chunk"))
		_, selectCmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
		require.NotNil(t, selectCmd)
		for _, msg := range collectMsgs(selectCmd) {
			_, next := m.Update(msg)
			if next != nil {
				_, _ = m.Update(next())
			}
		}
		assert.Equal(t, int32(1), rt.setCalls.Load())
		assert.Equal(t, "reviewer", rt.lastSetAgent.Load(), "picker selection must mutate reviewer, not coder")
	})

	t.Run("/effort Tab completion targets switched cold harness agent despite trailing outgoing AgentChoice", func(t *testing.T) {
		t.Parallel()

		rt := &harnessThinkingTestRuntime{
			currentAgent: "coder",
			levelsByAgent: map[string][]effort.Level{
				"reviewer": {effort.Low, effort.Medium, effort.High},
			},
			started:      make(chan struct{}),
			release:      make(chan struct{}),
			coldNonBlock: true,
		}
		mixedAgents := []runtime.AgentDetails{
			{
				Name:     "coder",
				Provider: "openai",
				Model:    "gpt-5",
				Thinking: "high",
			},
			{
				Name:     "reviewer",
				Model:    "antigravity/gemini-4-hydrogen-low",
				Thinking: "low",
				ExecutionCapabilities: &inspection.ExecutionCapabilities{
					Mode: inspection.ExecutionModeHarness,
				},
			},
		}
		m, sessID := newStreamingTwoAgentModel(t, rt, mixedAgents)

		_, _ = m.handleSwitchAgent("reviewer")
		_, _ = m.Update(runtime.AgentChoice("coder", sessID, "trailing chunk"))
		require.Equal(t, "coder", m.activeTab.sessionState.CurrentAgentName())

		m.focusedPanel = PanelEditor
		m.activeTab.editor.SetValue("/effort ")
		_, cmd := m.switchFocus()
		assert.Equal(t, PanelEditor, m.focusedPanel, "Tab must start cold harness discovery for reviewer")
		require.NotNil(t, cmd)

		resultCh := make(chan tea.Msg, 1)
		go func() { resultCh <- cmd() }()
		<-rt.started
		close(rt.release)

		_, _ = m.Update(runtime.AgentChoice("coder", sessID, "late chunk"))
		_, popupCmd := m.Update(<-resultCh)
		assertNoUnscopedCompletionMsgs(t, popupCmd)
		require.True(t, m.completions.Open(), "effort completion popup must open for reviewer despite trailing coder events")
		assert.Equal(t, "reviewer", rt.lastLevelsAgent.Load())
		assert.Equal(t, []string{"low", "medium", "high"}, openCompletionLabels(m))
	})
}

func TestEffortActionsAfterManualSelectionDuringForegroundTransfer(t *testing.T) {
	t.Parallel()

	newTransferModel := func(t *testing.T, rt *harnessThinkingTestRuntime, agents []runtime.AgentDetails) (*appModel, *session.Session) {
		t.Helper()
		m := newTabLifecycleModel(t)
		sess := session.New()
		m.application = app.New(t.Context(), rt, sess)
		m.buildCommandCategories = func(ctx context.Context, _ tea.Model) []commands.Category {
			return commanddefaults.BuildCommandCategories(ctx, m.application)
		}
		m.initSessionComponents(m.supervisor.ActiveID(), m.application, sess)
		m.activeTab.sessionState.SetAvailableAgents(agents)
		m.activeTab.sessionState.SetCurrentAgentName("coder")
		return m, sess
	}

	threeAgents := []runtime.AgentDetails{
		{
			Name:     "coder",
			Provider: "openai",
			Model:    "gpt-5",
			Thinking: "high",
		},
		{
			Name:     "worker",
			Model:    "antigravity/gemini-4-hydrogen-low",
			Thinking: "low",
			ExecutionCapabilities: &inspection.ExecutionCapabilities{
				Mode: inspection.ExecutionModeHarness,
			},
		},
		{
			Name:     "reviewer",
			Model:    "antigravity/gemini-4-hydrogen-medium",
			Thinking: "medium",
			ExecutionCapabilities: &inspection.ExecutionCapabilities{
				Mode: inspection.ExecutionModeHarness,
			},
		},
		{
			Name:     "analyst",
			Model:    "antigravity/gemini-4-hydrogen-high",
			Thinking: "high",
			ExecutionCapabilities: &inspection.ExecutionCapabilities{
				Mode: inspection.ExecutionModeHarness,
			},
		},
	}

	t.Run("preserves accepted manual selection through active transfer and trailing events", func(t *testing.T) {
		t.Parallel()

		rt := &harnessThinkingTestRuntime{
			currentAgent: "coder",
			levelsByAgent: map[string][]effort.Level{
				"worker":   {effort.Low},
				"reviewer": {effort.Low, effort.Medium, effort.High},
			},
			started:      make(chan struct{}),
			release:      make(chan struct{}),
			coldNonBlock: true,
		}
		m, _ := newTransferModel(t, rt, threeAgents)

		// Foreground transfer coder -> worker in production order:
		// AgentSwitching(true) arrives before pushTransfer and AgentInfo.
		_, _ = m.Update(runtime.AgentSwitching(true, "coder", "worker"))
		rt.setTransferState(true, "worker", "coder")
		_, _ = m.Update(runtime.AgentInfo("worker", "antigravity/gemini-4-hydrogen-low", "", ""))
		require.Equal(t, "worker", m.currentThinkingAgentName())

		// User manually selects reviewer while transfer is still active.
		// Runtime defers the switch to transferBase while CurrentAgentName stays worker.
		_, _ = m.handleSwitchAgent("reviewer")
		require.Equal(t, "worker", rt.CurrentAgentName(t.Context()))
		require.Equal(t, "reviewer", rt.deferredTransferBase())
		require.Equal(t, "reviewer", m.currentThinkingAgentName())

		// Trailing child stream events and AgentInfo/TeamInfo refreshes overwrite sessionState back to worker.
		_, _ = m.Update(runtime.AgentChoice("worker", "child-sess", "working..."))
		_, _ = m.Update(runtime.AgentInfo("worker", "antigravity/gemini-4-hydrogen-low", "", ""))
		_, _ = m.Update(runtime.TeamInfo(threeAgents, "worker"))
		require.Equal(t, "worker", m.activeTab.sessionState.CurrentAgentName())
		require.Equal(t, "reviewer", m.currentThinkingAgentName())

		// /effort Tab completion must trigger cold discovery for reviewer, not worker.
		m.focusedPanel = PanelEditor
		m.activeTab.editor.SetValue("/effort ")
		_, tabCmd := m.switchFocus()
		assert.Equal(t, PanelEditor, m.focusedPanel)
		require.NotNil(t, tabCmd)

		resultCh := make(chan tea.Msg, 1)
		go func() { resultCh <- tabCmd() }()
		<-rt.started
		close(rt.release)

		_, _ = m.Update(runtime.AgentChoice("worker", "child-sess", "more output"))
		_, popupCmd := m.Update(<-resultCh)
		assertNoUnscopedCompletionMsgs(t, popupCmd)
		require.True(t, m.completions.Open(), "effort completion must open for manually selected reviewer during transfer")
		assert.Equal(t, "reviewer", rt.lastLevelsAgent.Load())
		assert.Equal(t, []string{"low", "medium", "high"}, openCompletionLabels(m))

		// /effort high must mutate reviewer and still display its notice after trailing worker output.
		_, setCmd := m.Update(messages.SetThinkingLevelMsg{Level: "high"})
		require.NotNil(t, setCmd)
		setRes := setCmd()
		assert.Equal(t, "reviewer", rt.lastSetAgent.Load())
		assert.Equal(t, effort.High, rt.lastSetLevel.Load())
		_, _ = m.Update(runtime.AgentChoice("worker", "child-sess", "trailing"))
		_, _ = m.Update(setRes)
		assert.True(t, m.notification.Open())

		// Shift+Tab must cycle reviewer, not worker.
		_, cycleCmd := m.handleCycleThinkingLevel()
		require.NotNil(t, cycleCmd)
		_ = cycleCmd()
		assert.Equal(t, "reviewer", rt.lastCycleAgent.Load())

		// Bare /effort picker must open for reviewer and apply selection to reviewer.
		_, pickerCmd := m.Update(messages.SetThinkingLevelMsg{})
		require.NotNil(t, pickerCmd)
		pickerRes := pickerCmd()
		assert.Equal(t, "reviewer", rt.lastLevelsAgent.Load())
		_, _ = m.Update(pickerRes)
		require.True(t, m.dialogMgr.Open())
		_, selectCmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
		require.NotNil(t, selectCmd)
		for _, msg := range collectMsgs(selectCmd) {
			_, next := m.Update(msg)
			if next != nil {
				_, _ = m.Update(next())
			}
		}
		assert.Equal(t, "reviewer", rt.lastSetAgent.Load())

		// User can also manually switch back to worker even after trailing worker events clobbered sessionState.
		_, _ = m.Update(runtime.AgentChoice("worker", "child-sess", "still working"))
		require.Equal(t, "worker", m.activeTab.sessionState.CurrentAgentName())
		_, _ = m.handleSwitchAgent("worker")
		assert.Equal(t, "worker", rt.deferredTransferBase())
		assert.Equal(t, "worker", m.currentThinkingAgentName())
	})

	t.Run("rejected manual switch during foreground transfer does not override active transfer agent", func(t *testing.T) {
		t.Parallel()

		rt := &harnessThinkingTestRuntime{
			currentAgent: "worker",
			setAgentErr:  errors.New("agent not found"),
		}
		rt.setTransferState(true, "worker", "coder")
		m, _ := newTransferModel(t, rt, threeAgents)
		_, _ = m.Update(runtime.AgentSwitching(true, "coder", "worker"))
		m.activeTab.sessionState.SetCurrentAgentName("worker")

		_, _ = m.handleSwitchAgent("nonexistent")
		assert.Equal(t, "worker", m.currentThinkingAgentName())
	})

	t.Run("new root stream on manually selected agent clears override for subsequent transfers", func(t *testing.T) {
		t.Parallel()

		rt := &harnessThinkingTestRuntime{
			currentAgent: "coder",
			levelsByAgent: map[string][]effort.Level{
				"worker":   {effort.Low, effort.High},
				"reviewer": {effort.Low, effort.Medium, effort.High},
			},
		}
		m, sess := newTransferModel(t, rt, threeAgents)

		_, _ = m.Update(runtime.AgentSwitching(true, "coder", "worker"))
		rt.setTransferState(true, "worker", "coder")
		_, _ = m.Update(runtime.AgentInfo("worker", "antigravity/gemini-4-hydrogen-low", "", ""))
		_, _ = m.handleSwitchAgent("reviewer")
		require.Equal(t, "reviewer", m.currentThinkingAgentName())

		// Transfer unwinds to reviewer and the previous root stream stops.
		rt.setTransferState(false, "reviewer", "")
		_, _ = m.Update(runtime.AgentSwitching(false, "worker", "coder"))
		_, _ = m.Update(runtime.AgentInfo("reviewer", "antigravity/gemini-4-hydrogen-medium", "", ""))
		_, _ = m.Update(runtime.StreamStopped(sess.ID, "reviewer", "normal"))
		require.Equal(t, "reviewer", m.currentThinkingAgentName())

		// Next user turn starts on reviewer; a new transfer to worker in
		// production order stays on reviewer until pushTransfer + AgentInfo(worker).
		_, _ = m.Update(&runtime.StreamStartedEvent{
			SessionID:    sess.ID,
			AgentContext: runtime.AgentContext{AgentName: "reviewer"},
		})
		_, _ = m.Update(runtime.AgentSwitching(true, "reviewer", "worker"))
		assert.Equal(t, "reviewer", m.currentThinkingAgentName())
		rt.setTransferState(true, "worker", "reviewer")
		_, _ = m.Update(runtime.AgentInfo("worker", "antigravity/gemini-4-hydrogen-low", "", ""))
		assert.Equal(t, "worker", m.currentThinkingAgentName())
	})

	t.Run("deferred manual switch unwinds cleanly into same-stream takeover and ordinary handoff", func(t *testing.T) {
		t.Parallel()

		rt := &harnessThinkingTestRuntime{
			currentAgent: "coder",
			levelsByAgent: map[string][]effort.Level{
				"worker":   {effort.Low},
				"reviewer": {effort.Low, effort.Medium},
				"analyst":  {effort.Low, effort.Medium, effort.High},
			},
			started:      make(chan struct{}),
			release:      make(chan struct{}),
			coldNonBlock: true,
		}
		m, _ := newTransferModel(t, rt, threeAgents)

		// Production entry order: AgentSwitching(true), hooks, pushTransfer, AgentInfo.
		_, _ = m.Update(runtime.AgentSwitching(true, "coder", "worker"))
		rt.setTransferState(true, "worker", "coder")
		_, _ = m.Update(runtime.AgentInfo("worker", "antigravity/gemini-4-hydrogen-low", "", ""))

		// User manually switches to reviewer while worker transfer is active.
		_, _ = m.handleSwitchAgent("reviewer")
		require.Equal(t, "reviewer", m.currentThinkingAgentName())

		// Transfer unwinds in the SAME root stream (no StreamStopped / StreamStarted):
		// popTransfer restores reviewer, then emits AgentSwitching(false) and AgentInfo(reviewer).
		rt.setTransferState(false, "reviewer", "")
		_, _ = m.Update(runtime.AgentSwitching(false, "worker", "coder"))
		_, _ = m.Update(runtime.AgentInfo("reviewer", "antigravity/gemini-4-hydrogen-medium", "", ""))
		require.Equal(t, "reviewer", m.currentThinkingAgentName())

		// Same-stream takeover runs reviewer, which performs an ordinary handoff tool
		// call to analyst (updates shared current agent and emits AgentInfo, without
		// StreamStartedEvent, AgentRouteEvent, or AgentSwitchingEvent).
		rt.setCurrentAgentDirect("analyst")
		_, _ = m.Update(runtime.AgentInfo("analyst", "antigravity/gemini-4-hydrogen-high", "", ""))
		assert.Equal(t, "analyst", m.currentThinkingAgentName(),
			"stale deferred manualAgent must not shadow ordinary handoff after same-stream takeover")

		// /effort Tab completion must query analyst, not stale reviewer.
		m.focusedPanel = PanelEditor
		m.activeTab.editor.SetValue("/effort ")
		_, tabCmd := m.switchFocus()
		assert.Equal(t, PanelEditor, m.focusedPanel)
		require.NotNil(t, tabCmd)
		resultCh := make(chan tea.Msg, 1)
		go func() { resultCh <- tabCmd() }()
		<-rt.started
		close(rt.release)
		_, popupCmd := m.Update(<-resultCh)
		assertNoUnscopedCompletionMsgs(t, popupCmd)
		require.True(t, m.completions.Open())
		assert.Equal(t, "analyst", rt.lastLevelsAgent.Load())
		assert.Equal(t, []string{"low", "medium", "high"}, openCompletionLabels(m))

		// /effort high, Shift+Tab, and bare /effort picker must all target analyst.
		_, setCmd := m.Update(messages.SetThinkingLevelMsg{Level: "high"})
		require.NotNil(t, setCmd)
		_ = setCmd()
		assert.Equal(t, "analyst", rt.lastSetAgent.Load())

		_, cycleCmd := m.handleCycleThinkingLevel()
		require.NotNil(t, cycleCmd)
		_ = cycleCmd()
		assert.Equal(t, "analyst", rt.lastCycleAgent.Load())

		_, pickerCmd := m.Update(messages.SetThinkingLevelMsg{})
		require.NotNil(t, pickerCmd)
		pickerRes := pickerCmd()
		assert.Equal(t, "analyst", rt.lastLevelsAgent.Load())
		_, _ = m.Update(pickerRes)
		require.True(t, m.dialogMgr.Open())
	})

	t.Run("nested foreground transfers preserve deferred manual switch until outer unwind then allow ordinary handoff", func(t *testing.T) {
		t.Parallel()

		rt := &harnessThinkingTestRuntime{
			currentAgent: "coder",
			levelsByAgent: map[string][]effort.Level{
				"reviewer": {effort.Low, effort.Medium},
				"analyst":  {effort.Low, effort.High},
			},
		}
		m, _ := newTransferModel(t, rt, threeAgents)

		// Outer transfer coder -> worker, then nested transfer worker -> analyst.
		_, _ = m.Update(runtime.AgentSwitching(true, "coder", "worker"))
		rt.setTransferState(true, "worker", "coder")
		_, _ = m.Update(runtime.AgentInfo("worker", "antigravity/gemini-4-hydrogen-low", "", ""))

		_, _ = m.Update(runtime.AgentSwitching(true, "worker", "analyst"))
		rt.setTransferState(true, "analyst", "coder")
		_, _ = m.Update(runtime.AgentInfo("analyst", "antigravity/gemini-4-hydrogen-high", "", ""))

		// Manual switch to reviewer while nested transfers are active.
		_, _ = m.handleSwitchAgent("reviewer")
		require.Equal(t, "reviewer", m.currentThinkingAgentName())

		// Inner transfer unwinds to worker while outer transfer is still active:
		// deferred manual selection reviewer must remain active.
		rt.setTransferState(true, "worker", "reviewer")
		_, _ = m.Update(runtime.AgentSwitching(false, "analyst", "worker"))
		_, _ = m.Update(runtime.AgentInfo("worker", "antigravity/gemini-4-hydrogen-low", "", ""))
		assert.Equal(t, "reviewer", m.currentThinkingAgentName())

		// Outer transfer unwinds to reviewer; same-stream ordinary handoff to analyst must win.
		rt.setTransferState(false, "reviewer", "")
		_, _ = m.Update(runtime.AgentSwitching(false, "worker", "coder"))
		_, _ = m.Update(runtime.AgentInfo("reviewer", "antigravity/gemini-4-hydrogen-medium", "", ""))
		assert.Equal(t, "reviewer", m.currentThinkingAgentName())

		rt.setCurrentAgentDirect("analyst")
		_, _ = m.Update(runtime.AgentInfo("analyst", "antigravity/gemini-4-hydrogen-high", "", ""))
		assert.Equal(t, "analyst", m.currentThinkingAgentName())
	})

	t.Run("non-transfer manual switch allows same-stream takeover and ordinary handoff", func(t *testing.T) {
		t.Parallel()

		rt := &harnessThinkingTestRuntime{
			currentAgent: "coder",
			levelsByAgent: map[string][]effort.Level{
				"reviewer": {effort.Low, effort.Medium},
				"analyst":  {effort.Low, effort.High},
			},
		}
		m, sess := newTransferModel(t, rt, threeAgents)

		_, _ = m.handleSwitchAgent("reviewer")
		_, _ = m.Update(runtime.AgentChoice("coder", sess.ID, "trailing chunk"))
		require.Equal(t, "reviewer", m.currentThinkingAgentName())

		// Same-stream takeover by reviewer then ordinary handoff to analyst.
		rt.setCurrentAgentDirect("analyst")
		_, _ = m.Update(runtime.AgentInfo("analyst", "antigravity/gemini-4-hydrogen-high", "", ""))
		assert.Equal(t, "analyst", m.currentThinkingAgentName())

		_, setCmd := m.Update(messages.SetThinkingLevelMsg{Level: "high"})
		require.NotNil(t, setCmd)
		_ = setCmd()
		assert.Equal(t, "analyst", rt.lastSetAgent.Load())
	})

	t.Run("queued AgentSwitching(false) from earlier transfer does not erase manual selection deferred into newer live transfer", func(t *testing.T) {
		t.Parallel()

		rt := &harnessThinkingTestRuntime{
			currentAgent: "coder",
			levelsByAgent: map[string][]effort.Level{
				"worker":   {effort.Low},
				"analyst":  {effort.Low, effort.Medium},
				"reviewer": {effort.Low, effort.Medium, effort.High},
			},
			started:      make(chan struct{}),
			release:      make(chan struct{}),
			coldNonBlock: true,
		}
		m, _ := newTransferModel(t, rt, threeAgents)

		// Transfer 1 (coder -> worker) is active and already observed by the TUI.
		_, _ = m.Update(runtime.AgentSwitching(true, "coder", "worker"))
		rt.setTransferState(true, "worker", "coder")
		_, _ = m.Update(runtime.AgentInfo("worker", "antigravity/gemini-4-hydrogen-low", "", ""))
		require.Equal(t, "worker", m.currentThinkingAgentName())

		// Production race: on the runtime goroutine, Transfer 1 unwinds (queueing
		// AgentSwitching(false, worker, coder) + AgentInfo(coder)) and Transfer 2
		// (coder -> analyst) enters pushTransfer (queueing AgentSwitching(true,
		// coder, analyst) + AgentInfo(analyst)) BEFORE the TUI drains those events.
		rt.setTransferState(false, "coder", "")
		rt.setTransferState(true, "analyst", "coder")

		// User manually switches to reviewer while Transfer 2 is live on the runtime.
		_, _ = m.handleSwitchAgent("reviewer")
		require.Equal(t, "analyst", rt.CurrentAgentName(t.Context()))
		require.Equal(t, "reviewer", rt.deferredTransferBase())
		require.Equal(t, "reviewer", m.currentThinkingAgentName())

		// TUI drains Transfer 1's queued AgentSwitching(false) and AgentInfo(coder).
		// Neither event may erase the manual selection deferred into Transfer 2.
		_, _ = m.Update(runtime.AgentSwitching(false, "worker", "coder"))
		assert.Equal(t, "reviewer", m.currentThinkingAgentName(),
			"queued AgentSwitching(false) from Transfer 1 must not erase manual selection deferred into live Transfer 2")
		_, _ = m.Update(runtime.AgentInfo("coder", "openai/gpt-5", "", ""))
		assert.Equal(t, "reviewer", m.currentThinkingAgentName())

		// /effort Tab completion right after the queued AgentSwitching(false) must target reviewer.
		m.focusedPanel = PanelEditor
		m.activeTab.editor.SetValue("/effort ")
		_, tabCmd := m.switchFocus()
		assert.Equal(t, PanelEditor, m.focusedPanel)
		require.NotNil(t, tabCmd)
		resultCh := make(chan tea.Msg, 1)
		go func() { resultCh <- tabCmd() }()
		<-rt.started
		close(rt.release)
		_, popupCmd := m.Update(<-resultCh)
		assertNoUnscopedCompletionMsgs(t, popupCmd)
		require.True(t, m.completions.Open())
		assert.Equal(t, "reviewer", rt.lastLevelsAgent.Load())
		assert.Equal(t, []string{"low", "medium", "high"}, openCompletionLabels(m))

		// TUI drains Transfer 2's queued entry events; reviewer stays active throughout.
		_, _ = m.Update(runtime.AgentSwitching(true, "coder", "analyst"))
		assert.Equal(t, "reviewer", m.currentThinkingAgentName())
		_, _ = m.Update(runtime.AgentInfo("analyst", "antigravity/gemini-4-hydrogen-high", "", ""))
		assert.Equal(t, "reviewer", m.currentThinkingAgentName())

		_, setCmd := m.Update(messages.SetThinkingLevelMsg{Level: "high"})
		require.NotNil(t, setCmd)
		_ = setCmd()
		assert.Equal(t, "reviewer", rt.lastSetAgent.Load())

		_, cycleCmd := m.handleCycleThinkingLevel()
		require.NotNil(t, cycleCmd)
		_ = cycleCmd()
		assert.Equal(t, "reviewer", rt.lastCycleAgent.Load())

		// Transfer 2 unwinds to reviewer; a subsequent same-stream handoff to worker wins.
		rt.setTransferState(false, "reviewer", "")
		_, _ = m.Update(runtime.AgentSwitching(false, "analyst", "coder"))
		_, _ = m.Update(runtime.AgentInfo("reviewer", "antigravity/gemini-4-hydrogen-medium", "", ""))
		assert.Equal(t, "reviewer", m.currentThinkingAgentName())

		rt.setCurrentAgentDirect("worker")
		_, _ = m.Update(runtime.AgentInfo("worker", "antigravity/gemini-4-hydrogen-low", "", ""))
		assert.Equal(t, "worker", m.currentThinkingAgentName())
	})

	t.Run("queued AgentSwitching(false) preserves deferred manual switch into same-child newer live transfer", func(t *testing.T) {
		t.Parallel()

		rt := &harnessThinkingTestRuntime{
			currentAgent: "coder",
			levelsByAgent: map[string][]effort.Level{
				"worker":   {effort.Low},
				"reviewer": {effort.Low, effort.Medium, effort.High},
			},
		}
		m, _ := newTransferModel(t, rt, threeAgents)

		// Transfer 1 (coder -> worker) active in TUI.
		_, _ = m.Update(runtime.AgentSwitching(true, "coder", "worker"))
		rt.setTransferState(true, "worker", "coder")
		_, _ = m.Update(runtime.AgentInfo("worker", "antigravity/gemini-4-hydrogen-low", "", ""))

		// Transfer 1 unwinds and Transfer 2 (also coder -> worker) starts before TUI drains.
		rt.setTransferState(false, "coder", "")
		rt.setTransferState(true, "worker", "coder")

		_, _ = m.handleSwitchAgent("reviewer")
		require.Equal(t, "reviewer", m.currentThinkingAgentName())

		// Queued events from Transfer 1's unwind and Transfer 2's entry arrive.
		_, _ = m.Update(runtime.AgentSwitching(false, "worker", "coder"))
		assert.Equal(t, "reviewer", m.currentThinkingAgentName())
		_, _ = m.Update(runtime.AgentInfo("coder", "openai/gpt-5", "", ""))
		assert.Equal(t, "reviewer", m.currentThinkingAgentName())
		_, _ = m.Update(runtime.AgentSwitching(true, "coder", "worker"))
		assert.Equal(t, "reviewer", m.currentThinkingAgentName())
		_, _ = m.Update(runtime.AgentInfo("worker", "antigravity/gemini-4-hydrogen-low", "", ""))
		assert.Equal(t, "reviewer", m.currentThinkingAgentName())

		_, setCmd := m.Update(messages.SetThinkingLevelMsg{Level: "high"})
		require.NotNil(t, setCmd)
		_ = setCmd()
		assert.Equal(t, "reviewer", rt.lastSetAgent.Load())
	})

	t.Run("opaque fallback preserves manual selection deferred into newer live transfer across queued AgentSwitching(false)", func(t *testing.T) {
		t.Parallel()

		inner := &harnessThinkingTestRuntime{
			currentAgent: "coder",
			levelsByAgent: map[string][]effort.Level{
				"worker":   {effort.Low},
				"analyst":  {effort.Low, effort.Medium},
				"reviewer": {effort.Low, effort.Medium, effort.High},
			},
		}
		rt := &opaqueTransferThinkingRuntime{inner: inner}
		m := newTabLifecycleModel(t)
		sess := session.New()
		m.application = app.New(t.Context(), rt, sess)
		m.initSessionComponents(m.supervisor.ActiveID(), m.application, sess)
		m.activeTab.sessionState.SetAvailableAgents(threeAgents)
		m.activeTab.sessionState.SetCurrentAgentName("coder")

		// Transfer 1 (coder -> worker) active in TUI.
		_, _ = m.Update(runtime.AgentSwitching(true, "coder", "worker"))
		inner.setTransferState(true, "worker", "coder")
		_, _ = m.Update(runtime.AgentInfo("worker", "antigravity/gemini-4-hydrogen-low", "", ""))

		// Transfer 1 unwinds and Transfer 2 (coder -> analyst) starts on runtime before TUI drains.
		inner.setTransferState(false, "coder", "")
		inner.setTransferState(true, "analyst", "coder")

		// User selects reviewer while Transfer 2 is live.
		_, _ = m.handleSwitchAgent("reviewer")
		require.Equal(t, "reviewer", m.currentThinkingAgentName())

		// Transfer 1's queued AgentSwitching(false) arrives before Transfer 2's entry events.
		_, _ = m.Update(runtime.AgentSwitching(false, "worker", "coder"))
		assert.Equal(t, "reviewer", m.currentThinkingAgentName())
		_, _ = m.Update(runtime.AgentInfo("coder", "openai/gpt-5", "", ""))
		assert.Equal(t, "reviewer", m.currentThinkingAgentName())
		_, _ = m.Update(runtime.AgentSwitching(true, "coder", "analyst"))
		assert.Equal(t, "reviewer", m.currentThinkingAgentName())
		_, _ = m.Update(runtime.AgentInfo("analyst", "antigravity/gemini-4-hydrogen-high", "", ""))
		assert.Equal(t, "reviewer", m.currentThinkingAgentName())

		// Transfer 2 unwinds cleanly; subsequent ordinary handoff wins.
		inner.setTransferState(false, "reviewer", "")
		_, _ = m.Update(runtime.AgentSwitching(false, "analyst", "coder"))
		_, _ = m.Update(runtime.AgentInfo("reviewer", "antigravity/gemini-4-hydrogen-medium", "", ""))
		assert.Equal(t, "reviewer", m.currentThinkingAgentName())

		inner.setCurrentAgentDirect("worker")
		_, _ = m.Update(runtime.AgentInfo("worker", "antigravity/gemini-4-hydrogen-low", "", ""))
		assert.Equal(t, "worker", m.currentThinkingAgentName())
	})

	t.Run("manual selection during announced transfer entry hook before pushTransfer survives activation", func(t *testing.T) {
		t.Parallel()

		rt := &harnessThinkingTestRuntime{
			currentAgent: "coder",
			levelsByAgent: map[string][]effort.Level{
				"worker":   {effort.Low},
				"analyst":  {effort.Low, effort.Medium},
				"reviewer": {effort.Low, effort.Medium, effort.High},
			},
			started:      make(chan struct{}),
			release:      make(chan struct{}),
			coldNonBlock: true,
		}
		m, _ := newTransferModel(t, rt, threeAgents)

		// Production swapCurrentAgent entry order:
		// 1. Sample manualSequence() and emit AgentSwitching(true).
		// 2. Run on_agent_switch entry hooks (pushTransfer has NOT run yet).
		announcedSeq := rt.manualSequence()
		_, _ = m.Update(runtime.AgentSwitching(true, "coder", "worker"))

		// User manually switches to reviewer during the entry hook before pushTransfer.
		_, _ = m.handleSwitchAgent("reviewer")
		require.Equal(t, "reviewer", m.currentThinkingAgentName())

		// 3. Entry hook finishes: pushTransferAfter activates worker and emits AgentInfo(worker).
		rt.pushTransferAfter("worker", announcedSeq)
		_, _ = m.Update(runtime.AgentInfo("worker", "antigravity/gemini-4-hydrogen-low", "", ""))
		assert.Equal(t, "reviewer", m.currentThinkingAgentName(),
			"manual switch accepted during entry hook must stay authoritative after pushTransfer")

		// /effort Tab completion, /effort high, Shift+Tab, and bare /effort picker must all target reviewer.
		m.focusedPanel = PanelEditor
		m.activeTab.editor.SetValue("/effort ")
		_, tabCmd := m.switchFocus()
		assert.Equal(t, PanelEditor, m.focusedPanel)
		require.NotNil(t, tabCmd)
		resultCh := make(chan tea.Msg, 1)
		go func() { resultCh <- tabCmd() }()
		<-rt.started
		close(rt.release)
		_, popupCmd := m.Update(<-resultCh)
		assertNoUnscopedCompletionMsgs(t, popupCmd)
		require.True(t, m.completions.Open())
		assert.Equal(t, "reviewer", rt.lastLevelsAgent.Load())
		assert.Equal(t, []string{"low", "medium", "high"}, openCompletionLabels(m))

		_, setCmd := m.Update(messages.SetThinkingLevelMsg{Level: "high"})
		require.NotNil(t, setCmd)
		_ = setCmd()
		assert.Equal(t, "reviewer", rt.lastSetAgent.Load())

		_, cycleCmd := m.handleCycleThinkingLevel()
		require.NotNil(t, cycleCmd)
		_ = cycleCmd()
		assert.Equal(t, "reviewer", rt.lastCycleAgent.Load())

		_, pickerCmd := m.Update(messages.SetThinkingLevelMsg{})
		require.NotNil(t, pickerCmd)
		pickerRes := pickerCmd()
		assert.Equal(t, "reviewer", rt.lastLevelsAgent.Load())
		_, _ = m.Update(pickerRes)
		require.True(t, m.dialogMgr.Open())
		_, selectCmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
		require.NotNil(t, selectCmd)
		for _, msg := range collectMsgs(selectCmd) {
			_, next := m.Update(msg)
			if next != nil {
				_, _ = m.Update(next())
			}
		}
		assert.Equal(t, "reviewer", rt.lastSetAgent.Load())

		// Transfer unwinds to reviewer; a subsequent transfer announced afterwards
		// must target its child (analyst) without carrying over reviewer.
		rt.popTransfer("coder")
		_, _ = m.Update(runtime.AgentSwitching(false, "worker", "coder"))
		_, _ = m.Update(runtime.AgentInfo("reviewer", "antigravity/gemini-4-hydrogen-medium", "", ""))
		assert.Equal(t, "reviewer", m.currentThinkingAgentName())

		announcedSeq2 := rt.manualSequence()
		_, _ = m.Update(runtime.AgentSwitching(true, "reviewer", "analyst"))
		rt.pushTransferAfter("analyst", announcedSeq2)
		_, _ = m.Update(runtime.AgentInfo("analyst", "antigravity/gemini-4-hydrogen-high", "", ""))
		assert.Equal(t, "analyst", m.currentThinkingAgentName())
	})
}

func TestEffortActionsDuringSessionLocalHookRouting(t *testing.T) {
	t.Parallel()

	newRoutedModel := func(t *testing.T, rt *harnessThinkingTestRuntime, agents []runtime.AgentDetails) (*appModel, *session.Session) {
		t.Helper()
		m := newTabLifecycleModel(t)
		sess := session.New()
		m.application = app.New(t.Context(), rt, sess)
		m.buildCommandCategories = func(ctx context.Context, _ tea.Model) []commands.Category {
			return commanddefaults.BuildCommandCategories(ctx, m.application)
		}
		m.initSessionComponents(m.supervisor.ActiveID(), m.application, sess)
		m.activeTab.sessionState.SetAvailableAgents(agents)
		m.activeTab.sessionState.SetCurrentAgentName("root")
		return m, sess
	}

	routedAgents := []runtime.AgentDetails{
		{
			Name:     "root",
			Provider: "openai",
			Model:    "gpt-5",
			Thinking: "high",
		},
		{
			Name:     "specialist",
			Model:    "antigravity/gemini-4-hydrogen-medium",
			Thinking: "medium",
			ExecutionCapabilities: &inspection.ExecutionCapabilities{
				Mode: inspection.ExecutionModeHarness,
			},
		},
		{
			Name:     "worker",
			Model:    "antigravity/gemini-4-hydrogen-low",
			Thinking: "low",
			ExecutionCapabilities: &inspection.ExecutionCapabilities{
				Mode: inspection.ExecutionModeHarness,
			},
		},
		{
			Name:     "reviewer",
			Model:    "antigravity/gemini-4-hydrogen-high",
			Thinking: "high",
			ExecutionCapabilities: &inspection.ExecutionCapabilities{
				Mode: inspection.ExecutionModeHarness,
			},
		},
		{
			Name:     "analyst",
			Model:    "antigravity/gemini-4-hydrogen-low",
			Thinking: "low",
			ExecutionCapabilities: &inspection.ExecutionCapabilities{
				Mode: inspection.ExecutionModeHarness,
			},
		},
	}

	t.Run("effort actions target session-local routed agent while shared runtime stays on entry agent", func(t *testing.T) {
		t.Parallel()

		rt := &harnessThinkingTestRuntime{
			currentAgent: "root",
			levelsByAgent: map[string][]effort.Level{
				"root":       {effort.Low},
				"specialist": {effort.Low, effort.Medium, effort.High},
			},
			started:      make(chan struct{}),
			release:      make(chan struct{}),
			coldNonBlock: true,
		}
		m, sess := newRoutedModel(t, rt, routedAgents)

		// Hook routing updates sess.RouteAgent without changing runtime.CurrentAgentName.
		sess.SetRouted()
		sess.SetRouteAgent("specialist")
		_, _ = m.Update(runtime.AgentInfo("specialist", "antigravity/gemini-4-hydrogen-medium", "", ""))
		// AgentRouteEvent carries FromAgent ("root") as AgentContext, overwriting sessionState back to root.
		_, _ = m.Update(&runtime.AgentRouteEvent{
			Type:         "agent_route",
			SessionID:    sess.ID,
			FromAgent:    "root",
			ToAgent:      "specialist",
			AgentContext: runtime.AgentContext{AgentName: "root"},
		})
		require.Equal(t, "root", rt.CurrentAgentName(t.Context()))
		require.Equal(t, "root", m.activeTab.sessionState.CurrentAgentName())
		require.Equal(t, "specialist", m.currentThinkingAgentName())

		// /effort Tab completion must resolve cold harness specialist, not entry agent root.
		m.focusedPanel = PanelEditor
		m.activeTab.editor.SetValue("/effort ")
		_, tabCmd := m.switchFocus()
		assert.Equal(t, PanelEditor, m.focusedPanel)
		require.NotNil(t, tabCmd)

		resultCh := make(chan tea.Msg, 1)
		go func() { resultCh <- tabCmd() }()
		<-rt.started
		close(rt.release)

		_, popupCmd := m.Update(<-resultCh)
		assertNoUnscopedCompletionMsgs(t, popupCmd)
		require.True(t, m.completions.Open(), "effort completion must open for routed specialist")
		assert.Equal(t, "specialist", rt.lastLevelsAgent.Load())
		assert.Equal(t, []string{"low", "medium", "high"}, openCompletionLabels(m))

		// /effort high must mutate specialist and still display notice even if refreshAgentInfo emits root.
		_, setCmd := m.Update(messages.SetThinkingLevelMsg{Level: "high"})
		require.NotNil(t, setCmd)
		setRes := setCmd()
		assert.Equal(t, "specialist", rt.lastSetAgent.Load())
		assert.Equal(t, effort.High, rt.lastSetLevel.Load())
		_, _ = m.Update(runtime.AgentInfo("root", "openai/gpt-5", "", ""))
		_, _ = m.Update(runtime.TeamInfo(routedAgents, "root"))
		_, _ = m.Update(setRes)
		assert.True(t, m.notification.Open())

		// Shift+Tab must cycle specialist.
		_, cycleCmd := m.handleCycleThinkingLevel()
		require.NotNil(t, cycleCmd)
		_ = cycleCmd()
		assert.Equal(t, "specialist", rt.lastCycleAgent.Load())

		// Bare /effort picker must inspect specialist (harness), not root (native).
		_, pickerCmd := m.Update(messages.SetThinkingLevelMsg{})
		require.NotNil(t, pickerCmd)
		pickerRes := pickerCmd()
		assert.Equal(t, "specialist", rt.lastLevelsAgent.Load())
		_, _ = m.Update(pickerRes)
		require.True(t, m.dialogMgr.Open())
		_, selectCmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
		require.NotNil(t, selectCmd)
		for _, msg := range collectMsgs(selectCmd) {
			_, next := m.Update(msg)
			if next != nil {
				_, _ = m.Update(next())
			}
		}
		assert.Equal(t, "specialist", rt.lastSetAgent.Load())
	})

	t.Run("foreground transfer out of a hook-routed agent preserves specialist before pushTransfer and targets child after", func(t *testing.T) {
		t.Parallel()

		rt := &harnessThinkingTestRuntime{
			currentAgent: "root",
			levelsByAgent: map[string][]effort.Level{
				"root":       {effort.Low},
				"specialist": {effort.Low, effort.Medium},
				"worker":     {effort.Low, effort.High},
			},
		}
		m, sess := newRoutedModel(t, rt, routedAgents)
		sess.SetRouted()
		sess.SetRouteAgent("specialist")
		require.Equal(t, "specialist", m.currentThinkingAgentName())

		// Production swapCurrentAgent order: AgentSwitching(true) is emitted BEFORE
		// on_agent_switch hooks and BEFORE pushTransfer mutates the shared router.
		// While pushTransfer has not yet run, rt.CurrentAgentName is still "root"
		// and effort actions must remain on the hook-routed specialist.
		_, _ = m.Update(runtime.AgentSwitching(true, "specialist", "worker"))
		require.Equal(t, "root", rt.CurrentAgentName(t.Context()))
		assert.Equal(t, "specialist", m.currentThinkingAgentName(),
			"AgentSwitching(true) before pushTransfer must not skip hook-routed specialist back to entry agent root")

		_, preSetCmd := m.Update(messages.SetThinkingLevelMsg{Level: "medium"})
		require.NotNil(t, preSetCmd)
		_ = preSetCmd()
		assert.Equal(t, "specialist", rt.lastSetAgent.Load())

		_, preCycleCmd := m.handleCycleThinkingLevel()
		require.NotNil(t, preCycleCmd)
		_ = preCycleCmd()
		assert.Equal(t, "specialist", rt.lastCycleAgent.Load())

		// Once pushTransfer runs and AgentInfo(worker) is emitted, worker owns foreground execution.
		rt.setTransferState(true, "worker", "root")
		_, _ = m.Update(runtime.AgentInfo("worker", "antigravity/gemini-4-hydrogen-low", "", ""))
		assert.Equal(t, "worker", m.currentThinkingAgentName())

		_, setCmd := m.Update(messages.SetThinkingLevelMsg{Level: "high"})
		require.NotNil(t, setCmd)
		_ = setCmd()
		assert.Equal(t, "worker", rt.lastSetAgent.Load())

		// Transfer returns to routed parent specialist: popTransfer runs before
		// AgentSwitching(false) and AgentInfo(specialist).
		rt.setTransferState(false, "root", "")
		_, _ = m.Update(runtime.AgentSwitching(false, "worker", "specialist"))
		_, _ = m.Update(runtime.AgentInfo("specialist", "antigravity/gemini-4-hydrogen-medium", "", ""))
		assert.Equal(t, "specialist", m.currentThinkingAgentName())
	})

	t.Run("hook-routed transfer back to entry agent stays on specialist before pushTransfer even if EmitAgentInfo fires", func(t *testing.T) {
		t.Parallel()

		rt := &harnessThinkingTestRuntime{
			currentAgent: "root",
			levelsByAgent: map[string][]effort.Level{
				"root":       {effort.Low},
				"specialist": {effort.Low, effort.Medium, effort.High},
			},
		}
		m, sess := newRoutedModel(t, rt, routedAgents)
		sess.SetRouted()
		sess.SetRouteAgent("specialist")

		// AgentSwitching(true, specialist -> root) arrives before pushTransfer.
		// A concurrent EmitAgentInfo refreshes the shared entry agent ("root") while
		// on_agent_switch hooks are still running; specialist must still win until pushTransfer.
		_, _ = m.Update(runtime.AgentSwitching(true, "specialist", "root"))
		_, _ = m.Update(runtime.AgentInfo("root", "openai/gpt-5", "", ""))
		assert.Equal(t, "specialist", m.currentThinkingAgentName())

		rt.setTransferState(true, "root", "root")
		_, _ = m.Update(runtime.AgentInfo("root", "openai/gpt-5", "", ""))
		assert.Equal(t, "root", m.currentThinkingAgentName())

		rt.setTransferState(false, "root", "")
		_, _ = m.Update(runtime.AgentSwitching(false, "root", "specialist"))
		_, _ = m.Update(runtime.AgentInfo("specialist", "antigravity/gemini-4-hydrogen-medium", "", ""))
		assert.Equal(t, "specialist", m.currentThinkingAgentName())
	})

	t.Run("event-confirmed fallback preserves hook-routed specialist before pushTransfer without TransferAgentState", func(t *testing.T) {
		t.Parallel()

		inner := &harnessThinkingTestRuntime{
			currentAgent: "root",
			levelsByAgent: map[string][]effort.Level{
				"root":       {effort.Low},
				"specialist": {effort.Low, effort.Medium},
				"worker":     {effort.Low, effort.High},
			},
		}
		rt := &opaqueTransferThinkingRuntime{inner: inner}
		m := newTabLifecycleModel(t)
		sess := session.New()
		m.application = app.New(t.Context(), rt, sess)
		m.initSessionComponents(m.supervisor.ActiveID(), m.application, sess)
		m.activeTab.sessionState.SetAvailableAgents(routedAgents)
		m.activeTab.sessionState.SetCurrentAgentName("root")

		sess.SetRouted()
		sess.SetRouteAgent("specialist")

		// AgentSwitching(true) before pushTransfer/AgentInfo(worker) must not skip specialist.
		_, _ = m.Update(runtime.AgentSwitching(true, "specialist", "worker"))
		assert.Equal(t, "specialist", m.currentThinkingAgentName())

		// pushTransfer + AgentInfo(worker) activates the transfer hop.
		inner.setTransferState(true, "worker", "root")
		_, _ = m.Update(runtime.AgentInfo("worker", "antigravity/gemini-4-hydrogen-low", "", ""))
		assert.Equal(t, "worker", m.currentThinkingAgentName())

		// popTransfer + AgentSwitching(false) restores specialist.
		inner.setTransferState(false, "root", "")
		_, _ = m.Update(runtime.AgentSwitching(false, "worker", "specialist"))
		_, _ = m.Update(runtime.AgentInfo("specialist", "antigravity/gemini-4-hydrogen-medium", "", ""))
		assert.Equal(t, "specialist", m.currentThinkingAgentName())
	})

	t.Run("deferred manual switch during transfer out of hook-routed agent survives transfer return until next turn", func(t *testing.T) {
		t.Parallel()

		rt := &harnessThinkingTestRuntime{
			currentAgent: "root",
			levelsByAgent: map[string][]effort.Level{
				"specialist": {effort.Low},
				"worker":     {effort.Low, effort.High},
				"reviewer":   {effort.Low, effort.Medium, effort.High},
				"analyst":    {effort.Low, effort.High},
			},
		}
		m, sess := newRoutedModel(t, rt, routedAgents)
		sess.SetRouted()
		sess.SetRouteAgent("specialist")

		_, _ = m.Update(runtime.AgentSwitching(true, "specialist", "worker"))
		rt.setTransferState(true, "worker", "root")
		_, _ = m.Update(runtime.AgentInfo("worker", "antigravity/gemini-4-hydrogen-low", "", ""))

		// User manually selects reviewer during specialist -> worker transfer.
		_, _ = m.handleSwitchAgent("reviewer")
		require.Equal(t, "reviewer", m.currentThinkingAgentName())

		// Worker returns to routed parent specialist: popTransfer moves reviewer into
		// shared current agent while sess.RouteAgent remains specialist.
		rt.setTransferState(false, "reviewer", "")
		_, _ = m.Update(runtime.AgentSwitching(false, "worker", "specialist"))
		_, _ = m.Update(runtime.AgentInfo("specialist", "antigravity/gemini-4-hydrogen-medium", "", ""))
		assert.Equal(t, "reviewer", m.currentThinkingAgentName())

		// Next turn starts on reviewer and routes reviewer -> analyst.
		sess.SetRouteAgent("analyst")
		_, _ = m.Update(&runtime.AgentRouteEvent{
			Type:         "agent_route",
			SessionID:    sess.ID,
			FromAgent:    "reviewer",
			ToAgent:      "analyst",
			AgentContext: runtime.AgentContext{AgentName: "reviewer"},
		})
		assert.Equal(t, "analyst", m.currentThinkingAgentName())
	})

	t.Run("manual selection overrides prior hook route until next routed turn leaves selected agent", func(t *testing.T) {
		t.Parallel()

		rt := &harnessThinkingTestRuntime{
			currentAgent: "root",
			levelsByAgent: map[string][]effort.Level{
				"specialist": {effort.Low},
				"reviewer":   {effort.Low, effort.Medium, effort.High},
				"analyst":    {effort.Low, effort.High},
			},
		}
		m, sess := newRoutedModel(t, rt, routedAgents)
		sess.SetRouted()
		sess.SetRouteAgent("specialist")
		m.activeTab.sessionState.SetCurrentAgentName("specialist")

		// User manually switches to reviewer while sess.RouteAgent is still specialist.
		_, _ = m.handleSwitchAgent("reviewer")
		_, _ = m.Update(runtime.AgentChoice("specialist", sess.ID, "trailing chunk"))
		require.Equal(t, "specialist", sess.RouteAgent())
		require.Equal(t, "reviewer", m.currentThinkingAgentName())

		_, setCmd := m.Update(messages.SetThinkingLevelMsg{Level: "medium"})
		require.NotNil(t, setCmd)
		_ = setCmd()
		assert.Equal(t, "reviewer", rt.lastSetAgent.Load())

		// On the next turn, hook routing transitions reviewer -> analyst.
		sess.SetRouteAgent("analyst")
		_, _ = m.Update(&runtime.AgentRouteEvent{
			Type:         "agent_route",
			SessionID:    sess.ID,
			FromAgent:    "reviewer",
			ToAgent:      "analyst",
			AgentContext: runtime.AgentContext{AgentName: "reviewer"},
		})
		assert.Equal(t, "analyst", m.currentThinkingAgentName())
	})

	t.Run("routed ordinary handoff after manual selection is not masked by stale routeOverrideAgent", func(t *testing.T) {
		t.Parallel()

		rt := &harnessThinkingTestRuntime{
			currentAgent: "root",
			levelsByAgent: map[string][]effort.Level{
				"specialist": {effort.Low},
				"reviewer":   {effort.Low, effort.Medium},
				"analyst":    {effort.Low, effort.Medium, effort.High},
			},
			started:      make(chan struct{}),
			release:      make(chan struct{}),
			coldNonBlock: true,
		}
		m, sess := newRoutedModel(t, rt, routedAgents)
		sess.SetRouted()
		sess.SetRouteAgent("specialist")
		m.activeTab.sessionState.SetCurrentAgentName("specialist")

		// User manually switches to reviewer while sess.RouteAgent is specialist.
		_, _ = m.handleSwitchAgent("reviewer")
		_, _ = m.Update(runtime.AgentChoice("specialist", sess.ID, "trailing chunk"))
		require.Equal(t, "reviewer", m.currentThinkingAgentName())

		// Routed ordinary handoff (switchSessionAgent): updates sess.RouteAgent and
		// emits only AgentInfo (no AgentRouteEvent, StreamStartedEvent, or AgentSwitchingEvent).
		sess.SetRouteAgent("analyst")
		_, _ = m.Update(runtime.AgentInfo("analyst", "antigravity/gemini-4-hydrogen-low", "", ""))
		assert.Equal(t, "analyst", m.currentThinkingAgentName(),
			"routed ordinary handoff must supersede stale routeOverrideAgent")

		// /effort Tab completion, /effort high, Shift+Tab, and bare /effort picker must all target analyst.
		m.focusedPanel = PanelEditor
		m.activeTab.editor.SetValue("/effort ")
		_, tabCmd := m.switchFocus()
		assert.Equal(t, PanelEditor, m.focusedPanel)
		require.NotNil(t, tabCmd)
		resultCh := make(chan tea.Msg, 1)
		go func() { resultCh <- tabCmd() }()
		<-rt.started
		close(rt.release)
		_, popupCmd := m.Update(<-resultCh)
		assertNoUnscopedCompletionMsgs(t, popupCmd)
		require.True(t, m.completions.Open())
		assert.Equal(t, "analyst", rt.lastLevelsAgent.Load())
		assert.Equal(t, []string{"low", "medium", "high"}, openCompletionLabels(m))

		_, setCmd := m.Update(messages.SetThinkingLevelMsg{Level: "high"})
		require.NotNil(t, setCmd)
		_ = setCmd()
		assert.Equal(t, "analyst", rt.lastSetAgent.Load())

		_, cycleCmd := m.handleCycleThinkingLevel()
		require.NotNil(t, cycleCmd)
		_ = cycleCmd()
		assert.Equal(t, "analyst", rt.lastCycleAgent.Load())

		_, pickerCmd := m.Update(messages.SetThinkingLevelMsg{})
		require.NotNil(t, pickerCmd)
		pickerRes := pickerCmd()
		assert.Equal(t, "analyst", rt.lastLevelsAgent.Load())
		_, _ = m.Update(pickerRes)
		require.True(t, m.dialogMgr.Open())

		// Even a subsequent handoff back to specialist (same name as the previously
		// overridden route) must target specialist rather than stale reviewer.
		sess.SetRouteAgent("specialist")
		_, _ = m.Update(runtime.AgentInfo("specialist", "antigravity/gemini-4-hydrogen-medium", "", ""))
		assert.Equal(t, "specialist", m.currentThinkingAgentName())
	})

	t.Run("routed ordinary handoff after deferred manual switch unwinds from transfer is not masked", func(t *testing.T) {
		t.Parallel()

		rt := &harnessThinkingTestRuntime{
			currentAgent: "root",
			levelsByAgent: map[string][]effort.Level{
				"specialist": {effort.Low},
				"worker":     {effort.Low, effort.High},
				"reviewer":   {effort.Low, effort.Medium},
				"analyst":    {effort.Low, effort.Medium, effort.High},
			},
		}
		m, sess := newRoutedModel(t, rt, routedAgents)
		sess.SetRouted()
		sess.SetRouteAgent("specialist")

		// Transfer 1 (specialist -> worker), then Transfer 1 unwinds and Transfer 2
		// (specialist -> analyst) enters pushTransfer before TUI drains Transfer 1's return.
		_, _ = m.Update(runtime.AgentSwitching(true, "specialist", "worker"))
		rt.setTransferState(true, "worker", "root")
		_, _ = m.Update(runtime.AgentInfo("worker", "antigravity/gemini-4-hydrogen-low", "", ""))

		rt.setTransferState(false, "root", "")
		rt.setTransferState(true, "analyst", "root")

		// User manually switches to reviewer while Transfer 2 is live.
		_, _ = m.handleSwitchAgent("reviewer")
		require.Equal(t, "reviewer", m.currentThinkingAgentName())

		// Queued Transfer 1 unwind and Transfer 2 entry events must not erase reviewer.
		_, _ = m.Update(runtime.AgentSwitching(false, "worker", "specialist"))
		assert.Equal(t, "reviewer", m.currentThinkingAgentName())
		_, _ = m.Update(runtime.AgentInfo("specialist", "antigravity/gemini-4-hydrogen-medium", "", ""))
		assert.Equal(t, "reviewer", m.currentThinkingAgentName())
		_, _ = m.Update(runtime.AgentSwitching(true, "specialist", "analyst"))
		assert.Equal(t, "reviewer", m.currentThinkingAgentName())
		_, _ = m.Update(runtime.AgentInfo("analyst", "antigravity/gemini-4-hydrogen-low", "", ""))
		assert.Equal(t, "reviewer", m.currentThinkingAgentName())

		// Transfer 2 unwinds back to routed parent specialist; manual override stays active.
		rt.setTransferState(false, "reviewer", "")
		_, _ = m.Update(runtime.AgentSwitching(false, "analyst", "specialist"))
		_, _ = m.Update(runtime.AgentInfo("specialist", "antigravity/gemini-4-hydrogen-medium", "", ""))
		assert.Equal(t, "reviewer", m.currentThinkingAgentName())

		// Same-stream ordinary handoff out of specialist sets sess.RouteAgent("analyst")
		// and emits only AgentInfo("analyst"); it must win immediately.
		sess.SetRouteAgent("analyst")
		_, _ = m.Update(runtime.AgentInfo("analyst", "antigravity/gemini-4-hydrogen-low", "", ""))
		assert.Equal(t, "analyst", m.currentThinkingAgentName())

		_, setCmd := m.Update(messages.SetThinkingLevelMsg{Level: "high"})
		require.NotNil(t, setCmd)
		_ = setCmd()
		assert.Equal(t, "analyst", rt.lastSetAgent.Load())
	})

	t.Run("next routed turn staying on manually selected agent then handing off to prior route name wins", func(t *testing.T) {
		t.Parallel()

		rt := &harnessThinkingTestRuntime{
			currentAgent: "root",
			levelsByAgent: map[string][]effort.Level{
				"specialist": {effort.Low, effort.High},
				"reviewer":   {effort.Low, effort.Medium},
			},
		}
		m, sess := newRoutedModel(t, rt, routedAgents)
		sess.SetRouted()
		sess.SetRouteAgent("specialist")

		_, _ = m.handleSwitchAgent("reviewer")
		require.Equal(t, "reviewer", m.currentThinkingAgentName())

		// Queued events from an earlier turn must not prematurely erase the override.
		_, _ = m.Update(&runtime.StreamStartedEvent{
			SessionID:    sess.ID,
			AgentContext: runtime.AgentContext{AgentName: "reviewer"},
		})
		_, _ = m.Update(&runtime.AgentRouteEvent{
			Type:         "agent_route",
			SessionID:    sess.ID,
			FromAgent:    "reviewer",
			ToAgent:      "specialist",
			AgentContext: runtime.AgentContext{AgentName: "reviewer"},
		})
		assert.Equal(t, "reviewer", m.currentThinkingAgentName())

		// Production next turn: beginRouting clears RouteAgent("") and stays on reviewer.
		sess.SetRouteAgent("")
		_, _ = m.Update(&runtime.StreamStartedEvent{
			SessionID:    sess.ID,
			AgentContext: runtime.AgentContext{AgentName: "reviewer"},
		})
		assert.Equal(t, "reviewer", m.currentThinkingAgentName())

		// Reviewer performs an ordinary handoff back to specialist.
		sess.SetRouteAgent("specialist")
		_, _ = m.Update(runtime.AgentInfo("specialist", "antigravity/gemini-4-hydrogen-medium", "", ""))
		assert.Equal(t, "specialist", m.currentThinkingAgentName())
	})

	t.Run("ordinary routed handoff before manual acceptance preserves manual target across queued AgentInfo", func(t *testing.T) {
		t.Parallel()

		for _, tc := range []struct {
			name         string
			initialRoute string
		}{
			{name: "from active route", initialRoute: "specialist"},
			{name: "from empty route", initialRoute: ""},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()

				rt := &harnessThinkingTestRuntime{
					currentAgent: "root",
					levelsByAgent: map[string][]effort.Level{
						"specialist": {effort.Low},
						"reviewer":   {effort.Low, effort.Medium},
						"analyst":    {effort.Low, effort.Medium, effort.High},
						"worker":     {effort.Low, effort.High},
					},
					started:      make(chan struct{}),
					release:      make(chan struct{}),
					coldNonBlock: true,
				}
				m, sess := newRoutedModel(t, rt, routedAgents)
				sess.SetRouted()
				if tc.initialRoute != "" {
					sess.SetRouteAgent(tc.initialRoute)
					m.activeTab.sessionState.SetCurrentAgentName(tc.initialRoute)
				} else {
					m.activeTab.sessionState.SetCurrentAgentName("root")
				}

				// Simulate an ordinary routed handoff running right BEFORE manual
				// router acceptance (and its queued AgentInfo arriving later).
				rt.beforeSetCurrentAgent = func() {
					sess.SetRouteAgent("analyst")
				}

				_, _ = m.handleSwitchAgent("reviewer")

				// Manual target reviewer must win both before and after the queued
				// AgentInfo("analyst") from the pre-acceptance handoff arrives.
				assert.Equal(t, "reviewer", m.currentThinkingAgentName(),
					"ordinary routed handoff before manual router acceptance must preserve manual target")

				_, _ = m.Update(runtime.AgentInfo("analyst", "antigravity/gemini-4-hydrogen-low", "", ""))
				assert.Equal(t, "reviewer", m.currentThinkingAgentName(),
					"queued AgentInfo from pre-acceptance routed handoff must not override manual target")

				// All effort actions must target reviewer.
				m.focusedPanel = PanelEditor
				m.activeTab.editor.SetValue("/effort ")
				_, tabCmd := m.switchFocus()
				assert.Equal(t, PanelEditor, m.focusedPanel)
				require.NotNil(t, tabCmd)
				resultCh := make(chan tea.Msg, 1)
				go func() { resultCh <- tabCmd() }()
				<-rt.started
				close(rt.release)
				_, popupCmd := m.Update(<-resultCh)
				assertNoUnscopedCompletionMsgs(t, popupCmd)
				require.True(t, m.completions.Open())
				assert.Equal(t, "reviewer", rt.lastLevelsAgent.Load())
				assert.Equal(t, []string{"low", "medium"}, openCompletionLabels(m))

				_, setCmd := m.Update(messages.SetThinkingLevelMsg{Level: "medium"})
				require.NotNil(t, setCmd)
				_ = setCmd()
				assert.Equal(t, "reviewer", rt.lastSetAgent.Load())

				_, cycleCmd := m.handleCycleThinkingLevel()
				require.NotNil(t, cycleCmd)
				_ = cycleCmd()
				assert.Equal(t, "reviewer", rt.lastCycleAgent.Load())

				_, pickerCmd := m.Update(messages.SetThinkingLevelMsg{})
				require.NotNil(t, pickerCmd)
				pickerRes := pickerCmd()
				assert.Equal(t, "reviewer", rt.lastLevelsAgent.Load())
				_, _ = m.Update(pickerRes)
				require.True(t, m.dialogMgr.Open())

				// A subsequent ordinary routed handoff AFTER acceptance must supersede reviewer.
				sess.SetRouteAgent("worker")
				_, _ = m.Update(runtime.AgentInfo("worker", "antigravity/gemini-4-hydrogen-low", "", ""))
				assert.Equal(t, "worker", m.currentThinkingAgentName())
			})
		}
	})

	t.Run("route handoff between SwitchAgent acceptance and route-gen sampling is not masked", func(t *testing.T) {
		t.Parallel()

		for _, tc := range []struct {
			name         string
			initialRoute string
			opaque       bool
		}{
			{name: "from active route with TransferAgentState", initialRoute: "specialist"},
			{name: "from empty route with TransferAgentState", initialRoute: ""},
			{name: "from active route on opaque fallback runtime", initialRoute: "specialist", opaque: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()

				inner := &harnessThinkingTestRuntime{
					currentAgent: "root",
					levelsByAgent: map[string][]effort.Level{
						"specialist": {effort.Low},
						"reviewer":   {effort.Low, effort.Medium},
						"analyst":    {effort.Low, effort.Medium, effort.High},
					},
					started:      make(chan struct{}),
					release:      make(chan struct{}),
					coldNonBlock: true,
				}
				var rt runtime.Runtime = inner
				if tc.opaque {
					rt = &opaqueTransferThinkingRuntime{inner: inner}
				}
				m := newTabLifecycleModel(t)
				sess := session.New()
				m.application = app.New(t.Context(), rt, sess)
				m.buildCommandCategories = func(ctx context.Context, _ tea.Model) []commands.Category {
					return commanddefaults.BuildCommandCategories(ctx, m.application)
				}
				m.initSessionComponents(m.supervisor.ActiveID(), m.application, sess)
				m.activeTab.sessionState.SetAvailableAgents(routedAgents)
				m.activeTab.sessionState.SetCurrentAgentName("root")

				sess.SetRouted()
				if tc.initialRoute != "" {
					sess.SetRouteAgent(tc.initialRoute)
					m.activeTab.sessionState.SetCurrentAgentName(tc.initialRoute)
				}

				// Simulate a concurrent switchSessionAgent handoff running right after
				// SwitchAgent("reviewer") is accepted and before recordManualAgentSwitch
				// inspects RouteAgentState.
				inner.onSetCurrentAgent = func() {
					sess.SetRouteAgent("analyst")
				}

				_, _ = m.handleSwitchAgent("reviewer")

				// Even before the queued AgentInfo("analyst") arrives, the handoff to
				// analyst must win instead of being masked by routeOverrideAgent.
				assert.Equal(t, "analyst", m.currentThinkingAgentName(),
					"route handoff occurring between SwitchAgent acceptance and route-gen sampling must not be masked")

				_, _ = m.Update(runtime.AgentInfo("analyst", "antigravity/gemini-4-hydrogen-low", "", ""))
				assert.Equal(t, "analyst", m.currentThinkingAgentName())

				// All effort actions must target analyst.
				m.focusedPanel = PanelEditor
				m.activeTab.editor.SetValue("/effort ")
				_, tabCmd := m.switchFocus()
				assert.Equal(t, PanelEditor, m.focusedPanel)
				require.NotNil(t, tabCmd)
				resultCh := make(chan tea.Msg, 1)
				go func() { resultCh <- tabCmd() }()
				<-inner.started
				close(inner.release)
				_, popupCmd := m.Update(<-resultCh)
				assertNoUnscopedCompletionMsgs(t, popupCmd)
				require.True(t, m.completions.Open())
				assert.Equal(t, "analyst", inner.lastLevelsAgent.Load())
				assert.Equal(t, []string{"low", "medium", "high"}, openCompletionLabels(m))

				_, setCmd := m.Update(messages.SetThinkingLevelMsg{Level: "high"})
				require.NotNil(t, setCmd)
				_ = setCmd()
				assert.Equal(t, "analyst", inner.lastSetAgent.Load())

				_, cycleCmd := m.handleCycleThinkingLevel()
				require.NotNil(t, cycleCmd)
				_ = cycleCmd()
				assert.Equal(t, "analyst", inner.lastCycleAgent.Load())

				_, pickerCmd := m.Update(messages.SetThinkingLevelMsg{})
				require.NotNil(t, pickerCmd)
				pickerRes := pickerCmd()
				assert.Equal(t, "analyst", inner.lastLevelsAgent.Load())
				_, _ = m.Update(pickerRes)
				require.True(t, m.dialogMgr.Open())
			})
		}
	})

	t.Run("manual selection during routed transfer entry hook before pushTransfer survives activation even if AgentSwitching(true) is still queued", func(t *testing.T) {
		t.Parallel()

		rt := &harnessThinkingTestRuntime{
			currentAgent: "root",
			levelsByAgent: map[string][]effort.Level{
				"specialist": {effort.Low},
				"worker":     {effort.Low, effort.High},
				"reviewer":   {effort.Low, effort.Medium, effort.High},
				"analyst":    {effort.Low, effort.High},
			},
		}
		m, sess := newRoutedModel(t, rt, routedAgents)
		sess.SetRouted()
		sess.SetRouteAgent("specialist")
		m.activeTab.sessionState.SetCurrentAgentName("specialist")

		// swapCurrentAgent samples manualSequence(), queues AgentSwitching(true), and
		// blocks in on_agent_switch entry hooks before pushTransfer. Even before the
		// TUI drains AgentSwitching(true), user manually selects reviewer.
		announcedSeq := rt.manualSequence()
		_, _ = m.handleSwitchAgent("reviewer")
		require.Equal(t, "reviewer", m.currentThinkingAgentName())

		// Entry hook finishes -> pushTransferAfter activates worker and queues AgentInfo(worker).
		rt.pushTransferAfter("worker", announcedSeq)
		assert.Equal(t, "reviewer", m.currentThinkingAgentName())

		// TUI drains queued entry events; reviewer remains authoritative throughout.
		_, _ = m.Update(runtime.AgentSwitching(true, "specialist", "worker"))
		assert.Equal(t, "reviewer", m.currentThinkingAgentName())
		_, _ = m.Update(runtime.AgentInfo("worker", "antigravity/gemini-4-hydrogen-low", "", ""))
		assert.Equal(t, "reviewer", m.currentThinkingAgentName())

		_, setCmd := m.Update(messages.SetThinkingLevelMsg{Level: "high"})
		require.NotNil(t, setCmd)
		_ = setCmd()
		assert.Equal(t, "reviewer", rt.lastSetAgent.Load())

		// Transfer unwinds back to routed parent specialist; reviewer still overrides stale specialist.
		rt.popTransfer("root")
		_, _ = m.Update(runtime.AgentSwitching(false, "worker", "specialist"))
		_, _ = m.Update(runtime.AgentInfo("specialist", "antigravity/gemini-4-hydrogen-medium", "", ""))
		assert.Equal(t, "reviewer", m.currentThinkingAgentName())

		// Subsequent routed handoff to analyst supersedes the override.
		sess.SetRouteAgent("analyst")
		_, _ = m.Update(runtime.AgentInfo("analyst", "antigravity/gemini-4-hydrogen-low", "", ""))
		assert.Equal(t, "analyst", m.currentThinkingAgentName())
	})

	t.Run("opaque fallback preserves manual selection during announced routed transfer entry hook before pushTransfer", func(t *testing.T) {
		t.Parallel()

		inner := &harnessThinkingTestRuntime{
			currentAgent: "root",
			levelsByAgent: map[string][]effort.Level{
				"specialist": {effort.Low},
				"worker":     {effort.Low, effort.High},
				"reviewer":   {effort.Low, effort.Medium, effort.High},
				"analyst":    {effort.Low, effort.High},
			},
		}
		rt := &opaqueTransferThinkingRuntime{inner: inner}
		m := newTabLifecycleModel(t)
		sess := session.New()
		m.application = app.New(t.Context(), rt, sess)
		m.initSessionComponents(m.supervisor.ActiveID(), m.application, sess)
		m.activeTab.sessionState.SetAvailableAgents(routedAgents)
		m.activeTab.sessionState.SetCurrentAgentName("specialist")

		sess.SetRouted()
		sess.SetRouteAgent("specialist")

		// AgentSwitching(true) arrives while entry hook is running before pushTransfer.
		announcedSeq := inner.manualSequence()
		_, _ = m.Update(runtime.AgentSwitching(true, "specialist", "worker"))
		_, _ = m.handleSwitchAgent("reviewer")
		require.Equal(t, "reviewer", m.currentThinkingAgentName())

		inner.pushTransferAfter("worker", announcedSeq)
		_, _ = m.Update(runtime.AgentInfo("worker", "antigravity/gemini-4-hydrogen-low", "", ""))
		assert.Equal(t, "reviewer", m.currentThinkingAgentName())

		inner.popTransfer("root")
		_, _ = m.Update(runtime.AgentSwitching(false, "worker", "specialist"))
		_, _ = m.Update(runtime.AgentInfo("specialist", "antigravity/gemini-4-hydrogen-medium", "", ""))
		assert.Equal(t, "reviewer", m.currentThinkingAgentName())

		sess.SetRouteAgent("analyst")
		_, _ = m.Update(runtime.AgentInfo("analyst", "antigravity/gemini-4-hydrogen-low", "", ""))
		assert.Equal(t, "analyst", m.currentThinkingAgentName())
	})
}

func TestMultiTabNonEffortCommandCategoriesBindToTabApp(t *testing.T) {
	paths.SetDataDir(t.TempDir())
	t.Cleanup(func() { paths.SetDataDir("") })

	tab1RT := &harnessThinkingTestRuntime{
		currentAgent: "coder",
		agentCommands: types.Commands{
			"tab1cmd": {Instruction: "run tab1 command"},
		},
		toolsetStatuses: []tools.ToolsetStatus{
			{Name: "tab1-mcp", Kind: "MCP", State: lifecycle.StateReady, Restartable: true},
		},
		levels: []effort.Level{effort.Low},
	}
	tab2RT := &harnessThinkingTestRuntime{
		currentAgent: "coder",
		agentCommands: types.Commands{
			"tab2cmd": {Instruction: "run tab2 command"},
		},
		toolsetStatuses: []tools.ToolsetStatus{
			{Name: "tab2-mcp", Kind: "MCP", State: lifecycle.StateReady, Restartable: true},
		},
		levels: []effort.Level{effort.Low, effort.Medium, effort.High},
	}

	tab1App := app.New(t.Context(), tab1RT, session.New(session.WithWorkingDir("/tab1")))
	spawner := func(ctx context.Context, workingDir string) (*app.App, *session.Session, func(), error) {
		sess := session.New(session.WithWorkingDir(workingDir))
		return app.New(ctx, tab2RT, sess), sess, func() {}, nil
	}

	model := New(t.Context(), spawner, tab1App, "/tab1", func() {}, WithExplicitSession())
	m, ok := model.(*appModel)
	require.True(t, ok)
	t.Cleanup(func() {
		m.cleanupAll()
		m.cleanupManagedResources()
	})
	tab1ID := m.supervisor.ActiveID()

	// Spawn tab 2 and verify non-/effort command categories bind to tab 2's app,
	// not the outgoing tab 1 app.
	_, _ = m.handleSpawnSession("/tab2")
	m.focusedPanel = PanelEditor

	// 1. /toolset-restart argument completion on tab 2 must reflect tab 2's toolsets.
	m.activeTab.editor.SetValue("/toolset-restart ")
	_, cmd := m.switchFocus()
	assertNoUnscopedCompletionMsgs(t, cmd)
	require.True(t, m.completions.Open(), "expected /toolset-restart completion popup on tab 2")
	assert.Equal(t, []string{"tab2-mcp  MCP · ready"}, openCompletionLabels(m), "tab 2 /toolset-restart must bind to tab 2's app")

	// 2. Slash-command completion on tab 2 must expose tab2cmd, not tab1cmd.
	tab2Cats := m.commandCategories()
	var tab2AgentCmds []string
	for _, cat := range tab2Cats {
		if cat.Name == "Agent Commands" {
			for _, item := range cat.Commands {
				tab2AgentCmds = append(tab2AgentCmds, item.SlashCommand)
			}
		}
	}
	assert.Equal(t, []string{"/tab2cmd"}, tab2AgentCmds)

	// 2. Verify tab 2's editor command completion actually registered /tab2cmd and not /tab1cmd.
	m.activeTab.editor.SetValue("")
	m.activeTab.editor.Focus()
	_, tab2CmdPop := m.activeTab.editor.Update(tea.KeyPressMsg{Code: '/', Text: "/"})
	tab2PopMsg, tab2PopOpened := firstCompletionOpenMsg(collectMsgs(tab2CmdPop))
	require.True(t, tab2PopOpened, "typing / on tab 2 editor must open slash-command completion")
	tab2CmdValues := make([]string, 0, len(tab2PopMsg.Items))
	for _, item := range tab2PopMsg.Items {
		tab2CmdValues = append(tab2CmdValues, item.Value)
	}
	assert.Contains(t, tab2CmdValues, "/tab2cmd", "tab 2 editor must offer tab 2's agent commands")
	assert.NotContains(t, tab2CmdValues, "/tab1cmd", "tab 2 editor must not inherit outgoing tab 1's agent commands")

	// 3. Tab 2's chat page command parser must also bind to tab 2's app (not tab 1's).
	_, tab2ParseCmd := m.activeTab.chatPage.Update(messages.SendMsg{Content: "/tab2cmd"})
	var parsedTab2Cmd bool
	for _, msg := range collectMsgs(tab2ParseCmd) {
		if ac, ok := msg.(messages.AgentCommandMsg); ok && ac.Command == "/tab2cmd" {
			parsedTab2Cmd = true
		}
	}
	assert.True(t, parsedTab2Cmd, "tab 2 chatPage parser must recognize tab 2's agent command")

	_, tab1OnTab2Cmd := m.activeTab.chatPage.Update(messages.SendMsg{Content: "/tab1cmd"})
	for _, msg := range collectMsgs(tab1OnTab2Cmd) {
		if ac, ok := msg.(messages.AgentCommandMsg); ok {
			assert.Failf(t, "unexpected AgentCommandMsg", "tab 2 chatPage parser must not inherit tab 1's command %q", ac.Command)
		}
	}

	// 4. Switching back to tab 1 still uses tab 1's own toolsets.
	_, _ = m.handleSwitchTab(tab1ID)
	m.focusedPanel = PanelEditor
	m.activeTab.editor.SetValue("/toolset-restart ")
	_, tab1Cmd := m.switchFocus()
	assertNoUnscopedCompletionMsgs(t, tab1Cmd)
	require.True(t, m.completions.Open())
	assert.Equal(t, []string{"tab1-mcp  MCP · ready"}, openCompletionLabels(m), "tab 1 /toolset-restart must remain bound to tab 1's app")
}

func TestRestoreInstanceTabsBindsCommandCategoriesToEachTabApp(t *testing.T) {
	paths.SetDataDir(t.TempDir())
	t.Cleanup(func() { paths.SetDataDir("") })

	tab1RT := &harnessThinkingTestRuntime{
		toolsetStatuses: []tools.ToolsetStatus{
			{Name: "initial-mcp", Kind: "MCP", State: lifecycle.StateReady, Restartable: true},
		},
	}
	tab2RT := &harnessThinkingTestRuntime{
		toolsetStatuses: []tools.ToolsetStatus{
			{Name: "restored-mcp", Kind: "MCP", State: lifecycle.StateReady, Restartable: true},
		},
	}

	tab1Sess := session.New(session.WithWorkingDir("/tab1"))
	tab1App := app.New(t.Context(), tab1RT, tab1Sess)
	tab2Sess := session.New(session.WithWorkingDir("/tab2"))
	tab2App := app.New(t.Context(), tab2RT, tab2Sess)

	model := New(
		t.Context(),
		nil,
		tab1App,
		"/tab1",
		func() {},
		WithInstanceTabs([]InstanceTab{{
			App:        tab2App,
			Session:    tab2Sess,
			WorkingDir: "/tab2",
			Cleanup:    func() {},
		}}, tab1Sess.ID),
	)
	m, ok := model.(*appModel)
	require.True(t, ok)
	t.Cleanup(func() {
		m.cleanupAll()
		m.cleanupManagedResources()
	})

	// Switch to the restored background tab whose editor was constructed during
	// restoreInstanceTabs while m.application still pointed to tab1App.
	_, _ = m.handleSwitchTab(tab2Sess.ID)
	m.focusedPanel = PanelEditor
	m.activeTab.editor.SetValue("/toolset-restart ")
	_, cmd := m.switchFocus()
	assertNoUnscopedCompletionMsgs(t, cmd)
	require.True(t, m.completions.Open())
	assert.Equal(t, []string{"restored-mcp  MCP · ready"}, openCompletionLabels(m), "restored tab must bind command categories to its own app, not initialApp")
}
