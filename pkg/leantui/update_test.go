package leantui

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/app"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/effort"
	"github.com/docker/docker-agent/pkg/harness"
	"github.com/docker/docker-agent/pkg/leantui/ui"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/runtime/modelcatalog"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tools"
	mcptools "github.com/docker/docker-agent/pkg/tools/mcp"
	msgtypes "github.com/docker/docker-agent/pkg/tui/messages"
	"github.com/docker/docker-agent/pkg/tui/service"
	tuitypes "github.com/docker/docker-agent/pkg/tui/types"
	"github.com/docker/docker-agent/pkg/userconfig"
)

type cycleThinkingRuntime struct {
	supports       bool
	level          effort.Level
	err            error
	cycleCalls     int
	setCalls       int
	setLevel       effort.Level
	sawNonBlocking bool
	runCalls       int
	followUps      []runtime.QueuedMessage
	steered        []runtime.QueuedMessage
	steerErr       error
	models         []modelcatalog.ModelChoice
	modelRef       string
	modelErr       error
	store          session.Store
}

func (r *cycleThinkingRuntime) CurrentAgentInfo(context.Context) runtime.CurrentAgentInfo {
	return runtime.CurrentAgentInfo{}
}
func (r *cycleThinkingRuntime) CurrentAgentName(context.Context) string       { return "coder" }
func (r *cycleThinkingRuntime) SetCurrentAgent(context.Context, string) error { return nil }
func (r *cycleThinkingRuntime) CurrentAgentTools(context.Context) ([]tools.Tool, error) {
	return nil, nil
}
func (r *cycleThinkingRuntime) CurrentAgentToolsetStatuses() []tools.ToolsetStatus { return nil }
func (r *cycleThinkingRuntime) RestartToolset(context.Context, string) error       { return nil }
func (r *cycleThinkingRuntime) EmitStartupInfo(context.Context, *session.Session, runtime.EventSink) {
}

func (r *cycleThinkingRuntime) EmitAgentInfo(_ context.Context, sink runtime.EventSink) {
	sink.Emit(runtime.TeamInfo([]runtime.AgentDetails{{Name: "coder", Thinking: r.level.String()}}, "coder"))
}
func (r *cycleThinkingRuntime) ResetStartupInfo() {}
func (r *cycleThinkingRuntime) RunStream(context.Context, *session.Session) <-chan runtime.Event {
	r.runCalls++
	ch := make(chan runtime.Event)
	close(ch)
	return ch
}

func (r *cycleThinkingRuntime) Run(context.Context, *session.Session) ([]session.Message, error) {
	return nil, nil
}
func (r *cycleThinkingRuntime) Resume(context.Context, runtime.ResumeRequest) {}
func (r *cycleThinkingRuntime) ResumeElicitation(context.Context, tools.ElicitationAction, map[string]any, ...string) error {
	return nil
}
func (r *cycleThinkingRuntime) SessionStore() session.Store { return r.store }
func (r *cycleThinkingRuntime) Summarize(context.Context, *session.Session, string, runtime.EventSink) {
}

func (r *cycleThinkingRuntime) CurrentMCPPrompts(context.Context) map[string]mcptools.PromptInfo {
	return nil
}

func (r *cycleThinkingRuntime) ExecuteMCPPrompt(context.Context, string, map[string]string) (string, error) {
	return "", nil
}

func (r *cycleThinkingRuntime) UpdateSessionTitle(_ context.Context, sess *session.Session, title string) error {
	sess.Title = title
	return nil
}

func (r *cycleThinkingRuntime) Close() error { return nil }
func (r *cycleThinkingRuntime) Stop()        {}
func (r *cycleThinkingRuntime) Steer(_ context.Context, msg runtime.QueuedMessage) error {
	if r.steerErr != nil {
		return r.steerErr
	}
	r.steered = append(r.steered, msg)
	return nil
}

func (r *cycleThinkingRuntime) FollowUp(_ context.Context, msg runtime.QueuedMessage) error {
	r.followUps = append(r.followUps, msg)
	return nil
}

func (r *cycleThinkingRuntime) CancelSteer(_ context.Context, id string) bool {
	for i, msg := range r.steered {
		if msg.ID == id {
			r.steered = append(r.steered[:i], r.steered[i+1:]...)
			return true
		}
	}
	return false
}

func (r *cycleThinkingRuntime) CancelFollowUp(_ context.Context, id string) bool {
	for i, msg := range r.followUps {
		if msg.ID == id {
			r.followUps = append(r.followUps[:i], r.followUps[i+1:]...)
			return true
		}
	}
	return false
}
func (r *cycleThinkingRuntime) QueueStatus() runtime.QueueStatus { return runtime.QueueStatus{} }

func (r *cycleThinkingRuntime) TogglePause(context.Context) (bool, error) {
	return false, nil
}

func (r *cycleThinkingRuntime) SetAgentModel(_ context.Context, _, modelRef string) error {
	r.modelRef = modelRef
	return r.modelErr
}

func (r *cycleThinkingRuntime) CycleAgentThinkingLevel(ctx context.Context, _ string) (effort.Level, error) {
	r.sawNonBlocking = harness.NonBlockingDiscovery(ctx)
	r.cycleCalls++
	if r.err != nil {
		return "", r.err
	}
	return r.level, nil
}

func (r *cycleThinkingRuntime) SetAgentThinkingLevel(ctx context.Context, _ string, level effort.Level) (effort.Level, error) {
	r.sawNonBlocking = harness.NonBlockingDiscovery(ctx)
	r.setCalls++
	if r.err != nil {
		return "", r.err
	}
	r.setLevel = level
	return level, nil
}

func (r *cycleThinkingRuntime) AvailableModels(context.Context) []modelcatalog.ModelChoice {
	return r.models
}
func (r *cycleThinkingRuntime) SupportsModelSwitching() bool          { return r.supports }
func (r *cycleThinkingRuntime) OnBackgroundEvent(func(runtime.Event)) {}

var _ runtime.Runtime = (*cycleThinkingRuntime)(nil)

func TestFirstMessageBangCommandRunsLocally(t *testing.T) {
	rt := &cycleThinkingRuntime{}
	m := bareModel(80)
	m.app = app.New(t.Context(), rt, session.New())

	m.sendFirstMessage(t.Context(), "!echo bang", "")

	requireBangCommandOutput(t, m.app, "echo bang", "bang")
	assert.Zero(t, rt.runCalls)
}

func TestStartupLoginDiscardsQueuedTasks(t *testing.T) {
	t.Parallel()
	rt := &cycleThinkingRuntime{}
	m := bareModel(100)
	m.app = app.New(t.Context(), rt, session.New())
	first := " /login chatgpt "
	m.dispatchStartupMessages(t.Context(), &first, "unused-attachment.txt", []string{"first task", "second task"})

	assert.Empty(t, m.queue)
	assert.Empty(t, m.pendingUsers)
	assert.False(t, m.finishBusy(t.Context()))
	assert.Zero(t, rt.runCalls)
	transcript := strings.Join(m.screen.Transcript.Lines(100, 0, false, m.sessionState, nil), "\n")
	assert.Contains(t, transcript, "/login is not available in lean mode")
	assert.Contains(t, transcript, "Skipped 2 queued startup")
}

func TestFirstLoginPromptIsHandledLocally(t *testing.T) {
	t.Parallel()
	rt := &cycleThinkingRuntime{}
	m := bareModel(100)
	m.app = app.New(t.Context(), rt, session.New())

	m.sendFirstMessage(t.Context(), "/login chatgpt", "unused-attachment.txt")

	assert.Zero(t, rt.runCalls)
	assert.False(t, m.busy)
	transcript := strings.Join(m.screen.Transcript.Lines(100, 0, false, m.sessionState, nil), "\n")
	assert.Contains(t, transcript, "/login is not available in lean mode")
}

func TestRosterOnlyTeamInfoPreservesActiveAgent(t *testing.T) {
	t.Parallel()
	m := bareModel(24)
	m.app = app.New(t.Context(), &cycleThinkingRuntime{}, session.New())
	m.sessionState = service.NewSessionState(session.New())

	m.handleEvent(t.Context(), runtime.TeamInfo([]runtime.AgentDetails{
		{Name: "root", Model: "gpt-5"},
		{Name: "specialist", Model: "gemini-4-hydrogen-high"},
	}, "specialist"))
	assert.Equal(t, "specialist", m.status.Agent)
	assert.Equal(t, "specialist", m.sessionState.CurrentAgentName())
	assert.Empty(t, m.status.Thinking)

	m.handleEvent(t.Context(), runtime.TeamInfo([]runtime.AgentDetails{
		{Name: "root", Model: "gpt-5"},
		{Name: "specialist", Model: "gemini-4-hydrogen-high", Thinking: "high"},
	}, ""))
	assert.Equal(t, "specialist", m.status.Agent)
	assert.Equal(t, "specialist", m.sessionState.CurrentAgentName())
	assert.Equal(t, "high", m.status.Thinking)
}

func TestEffortActionsUseNonBlockingAndHandlePending(t *testing.T) {
	t.Parallel()
	rt := &cycleThinkingRuntime{supports: true, err: harness.ErrDiscoveryPending}
	m := bareModel(24)
	m.app = app.New(t.Context(), rt, session.New())

	m.handleCycleThinkingLevel(t.Context())
	assert.True(t, rt.sawNonBlocking)
	assert.Equal(t, 1, rt.cycleCalls)

	rt.sawNonBlocking = false
	m.handleSetThinkingLevel(t.Context(), "high")
	assert.True(t, rt.sawNonBlocking)
	assert.Equal(t, 1, rt.setCalls)
}

func TestSubmitBangCommandRunsImmediatelyWhileBusy(t *testing.T) {
	rt := &cycleThinkingRuntime{}
	m := bareModel(80)
	m.app = app.New(t.Context(), rt, session.New())
	m.busy = true

	m.submitEditor(t.Context(), "!echo bang")

	requireBangCommandOutput(t, m.app, "echo bang", "bang")
	assert.Zero(t, rt.runCalls)
	assert.Empty(t, rt.steered)
	assert.Empty(t, m.queue)
	assert.True(t, m.busy)
}

func requireBangCommandOutput(t *testing.T, a *app.App, command, output string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	var result *runtime.ShellOutputEvent
	a.SubscribeWith(ctx, func(msg tea.Msg) {
		if event, ok := msg.(*runtime.ShellOutputEvent); ok && event.Done {
			result = event
			cancel()
		}
	})

	require.NotNil(t, result, "timed out waiting for shell command %q", command)
	assert.NotEmpty(t, result.CommandID)
	assert.Equal(t, command, result.Command)
	require.Empty(t, result.Error, "shell output: %s", result.Output)
	assert.Equal(t, output, strings.TrimSpace(result.Output))
}

func TestBangCommandAppearsImmediatelyAndTracksOutput(t *testing.T) {
	t.Parallel()
	m := bareModel(80)
	commandID := "bang-1"
	command := "printf first; sleep 1; printf second"

	m.handleEvent(t.Context(), runtime.ShellCommandStarted(commandID, command))
	running := m.screen.Transcript.Tool(commandID)
	require.NotNil(t, running)
	require.NotNil(t, running.Message())
	assert.Equal(t, tuitypes.ToolStatusRunning, running.Message().ToolStatus)
	assert.Contains(t, running.Message().ToolCall.Function.Arguments, command)

	m.handleEvent(t.Context(), runtime.ShellCommandOutput(commandID, "first"))
	assert.Equal(t, "first", running.Message().Content)

	m.handleEvent(t.Context(), runtime.ShellCommandFinished(commandID, command, "firstsecond", nil))
	assert.Nil(t, m.screen.Transcript.Tool(commandID))
	require.Equal(t, 1, m.screen.Transcript.BlockCount())
	assert.Contains(t, strings.Join(m.screen.Transcript.BlockLines(0, 80), "\n"), "firstsecond")
}

func TestReadOnlySessionRejectsStartupMessages(t *testing.T) {
	t.Parallel()

	for _, first := range []string{"!echo hi", "first task", ""} {
		rt := &cycleThinkingRuntime{}
		m := bareModel(80)
		sess := session.New()
		m.app = app.New(t.Context(), rt, sess, app.WithReadOnly())
		m.dispatchStartupMessages(t.Context(), &first, "attachment.txt", []string{"second task", "third task"})
		require.False(t, m.busy)
		assert.Empty(t, m.queue)
		assert.Empty(t, m.pendingUsers)
		assert.Empty(t, sess.OwnMessages())
		transcript := strings.Join(m.screen.Transcript.Lines(80, 0, false, m.sessionState, nil), "\n")
		assert.Contains(t, transcript, "This session is read-only.")
	}
}

func TestSubmitBangCommandHonorsReadOnlySession(t *testing.T) {
	outputPath := filepath.Join(t.TempDir(), "bang-output")
	rt := &cycleThinkingRuntime{}
	m := bareModel(80)
	m.app = app.New(t.Context(), rt, session.New(), app.WithReadOnly())

	m.submitEditor(t.Context(), `!printf bang > "`+outputPath+`"`)

	_, err := os.Stat(outputPath)
	require.ErrorIs(t, err, os.ErrNotExist)
	assert.Zero(t, rt.runCalls)
	transcript := strings.Join(m.screen.Transcript.Lines(80, 0, false, m.sessionState, nil), "\n")
	assert.Contains(t, transcript, "This session is read-only.")
}

func TestSessionsCommandListsCurrentDirectoryAndResumesSelection(t *testing.T) {
	t.Parallel()
	store := session.NewInMemorySessionStore()
	workingDir := t.TempDir()
	current := session.New(session.WithWorkingDir(workingDir))
	resumable := session.New(session.WithWorkingDir(workingDir))
	resumable.Title = "Previous work"
	resumable.CreatedAt = time.Date(2026, time.September, 2, 14, 30, 0, 0, time.Local)
	resumable.AddMessage(session.UserMessage("continue this task"))
	resumable.AddMessage(session.NewAgentMessage("coder", &chat.Message{Role: chat.MessageRoleAssistant, Content: "previous answer"}))
	other := session.New(session.WithWorkingDir(t.TempDir()))
	other.Title = "Other directory"
	require.NoError(t, store.AddSession(t.Context(), resumable))
	require.NoError(t, store.AddSession(t.Context(), other))

	rt := &cycleThinkingRuntime{store: store}
	m := bareModel(80)
	m.app = app.New(t.Context(), rt, current)
	m.sessionState = service.NewSessionState(current)

	assert.True(t, m.handleSlash(t.Context(), "/sessions", busySubmitSteer))
	assert.Equal(t, "/sessions ", m.screen.Editor.Text())
	assert.True(t, m.screen.Autocomplete.Active)
	cmd, ok := m.screen.Autocomplete.Current()
	require.True(t, ok)
	assert.Equal(t, "Previous work", cmd.Name)
	assert.Equal(t, "/sessions "+resumable.ID, m.screen.Autocomplete.Completion(cmd))

	assert.True(t, m.handleSlash(t.Context(), m.screen.Autocomplete.Completion(cmd), busySubmitSteer))
	assert.Equal(t, resumable.ID, m.app.Session().ID)
	transcript := strings.Join(m.screen.Transcript.Lines(80, 0, false, m.sessionState, nil), "\n")
	assert.Contains(t, transcript, "continue this task")
	assert.Contains(t, transcript, "previous answer")
	assert.NotContains(t, transcript, "Other directory")
}

func TestLoadInitialSessionTranscriptMarksRestoredUserMessages(t *testing.T) {
	t.Parallel()

	sess := session.New()
	sess.AddMessage(session.UserMessage("restored question"))
	sess.AddMessage(session.NewAgentMessage("coder", &chat.Message{
		Role:    chat.MessageRoleAssistant,
		Content: "restored answer",
	}))

	m := bareModel(80)
	m.app = app.New(t.Context(), &cycleThinkingRuntime{}, sess)
	m.sessionState = service.NewSessionState(sess)
	m.loadInitialSessionTranscript()

	transcript := strings.Join(m.screen.Transcript.Lines(80, 0, false, m.sessionState, nil), "\n")
	assert.Contains(t, transcript, "\x1b]133;A;redraw=0\x07")
	assert.Contains(t, transcript, "restored question")
	assert.Contains(t, transcript, "restored answer")
}

func TestLoadSessionTranscriptRestoresToolCalls(t *testing.T) {
	t.Parallel()
	sess := session.New()
	sess.AddMessage(session.UserMessage("inspect the repository"))
	sess.AddMessage(session.NewAgentMessage("coder", &chat.Message{
		Role:             chat.MessageRoleAssistant,
		ReasoningContent: "I should inspect the files.",
		Content:          "I found the issue.",
		ToolCalls: []tools.ToolCall{{
			ID: "call-1",
			Function: tools.FunctionCall{
				Name:      "inspect_files",
				Arguments: `{"path":"pkg/leantui"}`,
			},
		}},
		ToolDefinitions: []tools.Tool{{Name: "inspect_files"}},
	}))
	sess.AddMessage(session.NewAgentMessage("coder", &chat.Message{
		Role:       chat.MessageRoleTool,
		ToolCallID: "call-1",
		Content:    "update.go\nview.go",
	}))

	m := bareModel(80)
	m.sessionState = service.NewSessionState(sess)
	m.loadSessionTranscript(sess)

	transcript := strings.Join(m.screen.Transcript.Lines(80, 0, false, m.sessionState, nil), "\n")
	assert.Contains(t, transcript, "inspect the repository")
	assert.Contains(t, transcript, "I should inspect the files.")
	assert.Contains(t, transcript, "I found the issue.")
	assert.Contains(t, transcript, "inspect_files")
	assert.Contains(t, transcript, "pkg/leantui")
	assert.Contains(t, transcript, "update.go")
	assert.Zero(t, m.screen.Transcript.ToolCount())
}

func TestLoadSessionTranscriptRespectsMessageLimit(t *testing.T) {
	setupLeanSettingsTest(t)

	sess := session.New()
	for i := 1; i <= 5; i++ {
		sess.AddMessage(session.UserMessage(fmt.Sprintf("msg-%d", i)))
	}

	// Configured limit of 2 loads only the last 2 messages with an omission notice.
	require.NoError(t, (&userconfig.Config{
		Settings: &userconfig.Settings{LeanSessionMessages: new(2)},
	}).Save())

	m := bareModel(80)
	m.sessionState = service.NewSessionState(sess)
	m.loadSessionTranscript(sess)

	transcript := strings.Join(m.screen.Transcript.Lines(80, 0, false, m.sessionState, nil), "\n")
	assert.Contains(t, transcript, "Showing last 2 of 5 messages (3 earlier omitted).")
	assert.NotContains(t, transcript, "msg-1")
	assert.NotContains(t, transcript, "msg-2")
	assert.NotContains(t, transcript, "msg-3")
	assert.Contains(t, transcript, "msg-4")
	assert.Contains(t, transcript, "msg-5")

	// Setting 0 loads all messages without an omission notice.
	require.NoError(t, (&userconfig.Config{
		Settings: &userconfig.Settings{LeanSessionMessages: new(0)},
	}).Save())

	mAll := bareModel(80)
	mAll.sessionState = service.NewSessionState(sess)
	mAll.loadSessionTranscript(sess)

	transcriptAll := strings.Join(mAll.screen.Transcript.Lines(80, 0, false, mAll.sessionState, nil), "\n")
	assert.NotContains(t, transcriptAll, "earlier omitted")
	for i := 1; i <= 5; i++ {
		assert.Contains(t, transcriptAll, fmt.Sprintf("msg-%d", i))
	}
}

func TestSessionsCommandReportsNoSessionsInCurrentDirectory(t *testing.T) {
	t.Parallel()
	store := session.NewInMemorySessionStore()
	other := session.New(session.WithWorkingDir(t.TempDir()))
	require.NoError(t, store.AddSession(t.Context(), other))

	current := session.New(session.WithWorkingDir(t.TempDir()))
	m := bareModel(80)
	m.app = app.New(t.Context(), &cycleThinkingRuntime{store: store}, current)

	assert.True(t, m.handleSlash(t.Context(), "/sessions", busySubmitSteer))
	transcript := strings.Join(m.screen.Transcript.Lines(80, 0, false, m.sessionState, nil), "\n")
	assert.Contains(t, transcript, "No previous sessions found in this directory")
	assert.False(t, m.screen.Autocomplete.Active)
}

func TestSessionsCommandDoesNotSwitchWhileBusy(t *testing.T) {
	t.Parallel()
	store := session.NewInMemorySessionStore()
	current := session.New(session.WithWorkingDir(t.TempDir()))
	m := bareModel(80)
	m.app = app.New(t.Context(), &cycleThinkingRuntime{store: store}, current)
	m.busy = true

	assert.True(t, m.handleSlash(t.Context(), "/sessions", busySubmitSteer))
	assert.Equal(t, current.ID, m.app.Session().ID)
	transcript := strings.Join(m.screen.Transcript.Lines(80, 0, true, m.sessionState, nil), "\n")
	assert.Contains(t, transcript, "Wait for the current response to finish")
}

func TestShiftTabCyclesThinkingLevel(t *testing.T) {
	t.Parallel()
	rt := &cycleThinkingRuntime{supports: true, level: effort.High}
	m := bareModel(24)
	m.app = app.New(t.Context(), rt, session.New())

	m.handleKey(t.Context(), ui.Key{Typ: ui.KeyShiftTab})

	assert.Equal(t, 1, rt.cycleCalls)
	assert.Equal(t, "high", m.status.Thinking)
	assert.Zero(t, m.screen.Transcript.BlockCount())
}

func TestShiftTabReportsUnsupportedThinkingLevel(t *testing.T) {
	t.Parallel()
	rt := &cycleThinkingRuntime{supports: true, err: runtime.ErrUnsupported}
	m := bareModel(24)
	m.app = app.New(t.Context(), rt, session.New())

	m.handleKey(t.Context(), ui.Key{Typ: ui.KeyShiftTab})

	assert.Equal(t, 1, rt.cycleCalls)
	assert.Empty(t, m.status.Thinking)
	assert.Equal(t, 1, m.screen.Transcript.BlockCount())
}

func TestEffortCommandSetsThinkingLevel(t *testing.T) {
	t.Parallel()
	rt := &cycleThinkingRuntime{supports: true}
	m := bareModel(24)
	m.app = app.New(t.Context(), rt, session.New())

	m.handleSetThinkingLevel(t.Context(), "high")

	assert.Equal(t, 1, rt.setCalls)
	assert.Equal(t, effort.High, rt.setLevel)
	assert.Equal(t, "high", m.status.Thinking)
}

func TestEffortCommandRejectsUnknownLevel(t *testing.T) {
	t.Parallel()
	rt := &cycleThinkingRuntime{supports: true}
	m := bareModel(24)
	m.app = app.New(t.Context(), rt, session.New())

	m.handleSetThinkingLevel(t.Context(), "turbo")

	assert.Zero(t, rt.setCalls)
	assert.Empty(t, m.status.Thinking)
	assert.Equal(t, 1, m.screen.Transcript.BlockCount())
}

func TestModelCommandSwitchesModel(t *testing.T) {
	t.Parallel()
	rt := &cycleThinkingRuntime{supports: true}
	m := bareModel(24)
	m.app = app.New(t.Context(), rt, session.New())

	assert.True(t, m.handleSlash(t.Context(), "/model openai/gpt-5", busySubmitSteer))

	assert.Equal(t, "openai/gpt-5", rt.modelRef)
	assert.Equal(t, 1, m.screen.Transcript.BlockCount())
}

func TestModelCommandOpensModelAutocomplete(t *testing.T) {
	t.Parallel()
	rt := &cycleThinkingRuntime{
		supports: true,
		models: []modelcatalog.ModelChoice{
			{Name: "GPT 5", Ref: "openai/gpt-5", Provider: "openai", Model: "gpt-5", IsCurrent: true, IsDefault: true},
			{Name: "Sonnet", Ref: "anthropic/claude-sonnet-4-6", Provider: "anthropic", Model: "claude-sonnet-4-6"},
		},
	}
	m := bareModel(24)
	m.app = app.New(t.Context(), rt, session.New())

	assert.True(t, m.handleSlash(t.Context(), "/model", busySubmitSteer))

	assert.Equal(t, "/model ", m.screen.Editor.Text())
	assert.True(t, m.screen.Autocomplete.Active)
	cmd, ok := m.screen.Autocomplete.Current()
	if assert.True(t, ok) {
		assert.Equal(t, "openai/gpt-5", cmd.Name)
		assert.Equal(t, "/model default", m.screen.Autocomplete.Completion(cmd))
	}

	assert.True(t, m.screen.Autocomplete.Sync("/model gpt 5"))
	cmd, ok = m.screen.Autocomplete.Current()
	if assert.True(t, ok) {
		assert.Equal(t, "openai/gpt-5", cmd.Name)
		assert.Equal(t, "/model default", m.screen.Autocomplete.Completion(cmd))
	}
}

func TestEscapeInterruptsActiveRun(t *testing.T) {
	t.Parallel()
	m := bareModel(24)
	runCtx, cancel := context.WithCancel(t.Context())
	m.busy = true
	m.runCancel = cancel
	m.queue = []ui.PendingUserMessage{{Content: "queued"}}
	m.pendingUsers = []ui.PendingUserMessage{{Content: "pending"}}
	m.ignoredUsers = []string{"ignored"}
	m.screen.Confirm = &ui.ConfirmModel{}
	m.screen.Autocomplete.SetCommands([]ui.Command{{Name: "help"}})
	m.screen.Autocomplete.Sync("/h")

	m.handleKey(t.Context(), ui.Key{Typ: ui.KeyEsc})

	require.ErrorIs(t, runCtx.Err(), context.Canceled)
	assert.Empty(t, m.queue)
	assert.Empty(t, m.pendingUsers)
	assert.Empty(t, m.ignoredUsers)
	assert.Nil(t, m.screen.Confirm)
	assert.NotContains(t, strings.Join(m.screen.Transcript.Lines(80, 0, true, m.sessionState, nil), "\n"), "Cancelled")

	m.screen.Transcript.AppendAssistant("partial response")
	m.handleEvent(t.Context(), runtime.StreamStopped("session", "coder", "canceled"))

	transcript := strings.Join(m.screen.Transcript.Lines(80, 0, false, m.sessionState, nil), "\n")
	responseAt := strings.Index(transcript, "partial response")
	cancelledAt := strings.Index(transcript, "Cancelled")
	assert.NotEqual(t, -1, responseAt)
	assert.NotEqual(t, -1, cancelledAt)
	assert.Less(t, responseAt, cancelledAt)
}

func TestEscapeFinalizesToolWithoutResponse(t *testing.T) {
	t.Parallel()
	m := bareModel(24)
	m.busy = true
	m.runCancel = func() {}
	toolCall := tools.ToolCall{
		ID: "call-1",
		Function: tools.FunctionCall{
			Name:      "edit_file",
			Arguments: `{}`,
		},
	}
	m.handleEvent(t.Context(), runtime.ToolCall(toolCall, tools.Tool{Name: "edit_file"}, "coder"))
	m.screen.Transcript.AppendAssistant("partial response")

	m.handleKey(t.Context(), ui.Key{Typ: ui.KeyEsc})
	m.handleEvent(t.Context(), runtime.StreamStopped("session", "coder", "canceled"))

	assert.Zero(t, m.screen.Transcript.ToolCount())
	assert.Zero(t, m.screen.Transcript.ToolByIDCount())
	transcript := strings.Join(m.screen.Transcript.Lines(80, 0, false, m.sessionState, nil), "\n")
	responseAt := strings.Index(transcript, "partial response")
	toolAt := strings.Index(transcript, "edit_file")
	cancelledAt := strings.Index(transcript, "Cancelled")
	assert.NotEqual(t, -1, responseAt)
	assert.NotEqual(t, -1, toolAt)
	assert.NotEqual(t, -1, cancelledAt)
	assert.Less(t, responseAt, toolAt)
	assert.Less(t, toolAt, cancelledAt)
}

func TestCtrlCCancelMarkerFollowsBufferedResponse(t *testing.T) {
	t.Parallel()
	m := bareModel(24)
	m.busy = true
	m.runCancel = func() {}

	m.handleKey(t.Context(), ui.Key{Typ: ui.KeyCtrlC})
	m.screen.Transcript.AppendAssistant("partial response")
	m.handleEvent(t.Context(), runtime.StreamStopped("session", "coder", "canceled"))

	transcript := strings.Join(m.screen.Transcript.Lines(80, 0, false, m.sessionState, nil), "\n")
	responseAt := strings.Index(transcript, "partial response")
	cancelledAt := strings.Index(transcript, "Cancelled")
	assert.NotEqual(t, -1, responseAt)
	assert.NotEqual(t, -1, cancelledAt)
	assert.Less(t, responseAt, cancelledAt)
}

func TestEscapeWhileIdleDismissesAutocomplete(t *testing.T) {
	t.Parallel()
	m := bareModel(24)
	m.screen.Autocomplete.SetCommands([]ui.Command{{Name: "help"}})
	require.True(t, m.screen.Autocomplete.Sync("/h"))

	m.handleKey(t.Context(), ui.Key{Typ: ui.KeyEsc})

	assert.False(t, m.screen.Autocomplete.Active)
	assert.False(t, m.quitting)
}

func TestEscapeInterruptsToolsAfterMidStreamCompaction(t *testing.T) {
	t.Parallel()
	sess := session.New()
	m := bareModel(80)
	m.app = app.New(t.Context(), &cycleThinkingRuntime{}, sess)
	m.sessionState = service.NewSessionState(sess)

	runCtx, cancel := context.WithCancel(t.Context())
	m.busy = true
	m.runCancel = cancel
	m.queue = []ui.PendingUserMessage{{Content: "queued follow-up"}}

	m.handleEvent(t.Context(), runtime.StreamStarted(sess.ID, "coder"))
	m.handleEvent(t.Context(), runtime.SessionCompaction(sess.ID, "started", "coder"))
	assert.True(t, m.status.Compacting)

	m.handleEvent(t.Context(), runtime.SessionCompactionCompleted(sess.ID, runtime.CompactionOutcomeApplied, "coder"))
	assert.False(t, m.status.Compacting)
	assert.True(t, m.busy)
	assert.NotNil(t, m.runCancel)
	assert.Len(t, m.queue, 1)

	toolCall := tools.ToolCall{
		ID:       "call-1",
		Function: tools.FunctionCall{Name: "shell", Arguments: `{"cmd":"sleep 60"}`},
	}
	m.handleEvent(t.Context(), runtime.ToolCall(toolCall, tools.Tool{Name: "shell"}, "coder"))
	require.Equal(t, 1, m.screen.Transcript.ToolCount())

	m.handleKey(t.Context(), ui.Key{Typ: ui.KeyEsc})
	require.ErrorIs(t, runCtx.Err(), context.Canceled)
	assert.Empty(t, m.queue)

	m.handleEvent(t.Context(), runtime.StreamStopped(sess.ID, "coder", "canceled"))
	assert.False(t, m.busy)
	assert.Nil(t, m.runCancel)
	assert.Zero(t, m.screen.Transcript.ToolCount())
	transcript := strings.Join(m.screen.Transcript.Lines(80, 0, false, m.sessionState, nil), "\n")
	assert.Contains(t, transcript, "Cancelled")
}

func TestSubSessionCompactionKeepsRootRunCancel(t *testing.T) {
	t.Parallel()
	sess := session.New()
	m := bareModel(80)
	m.app = app.New(t.Context(), &cycleThinkingRuntime{}, sess)
	m.sessionState = service.NewSessionState(sess)

	runCtx, cancel := context.WithCancel(t.Context())
	m.busy = true
	m.runCancel = cancel
	m.queue = []ui.PendingUserMessage{{Content: "queued follow-up"}}

	m.handleEvent(t.Context(), runtime.SessionCompaction("sub-session-1", "started", "worker"))
	assert.False(t, m.status.Compacting)

	m.handleEvent(t.Context(), runtime.SessionCompactionCompleted("sub-session-1", runtime.CompactionOutcomeApplied, "worker"))
	assert.False(t, m.status.Compacting)
	assert.True(t, m.busy)
	assert.NotNil(t, m.runCancel)
	assert.Len(t, m.queue, 1)

	m.handleKey(t.Context(), ui.Key{Typ: ui.KeyEsc})
	require.ErrorIs(t, runCtx.Err(), context.Canceled)
}

func TestStandaloneCompactionCompletesRun(t *testing.T) {
	t.Parallel()
	sess := session.New()
	m := bareModel(80)
	m.app = app.New(t.Context(), &cycleThinkingRuntime{}, sess)
	m.sessionState = service.NewSessionState(sess)

	_, cancel := context.WithCancel(t.Context())
	defer cancel()
	m.busy = true
	m.runCancel = cancel

	m.handleEvent(t.Context(), runtime.SessionCompaction(sess.ID, "started", "coder"))
	assert.True(t, m.status.Compacting)

	m.handleEvent(t.Context(), runtime.SessionCompactionCompleted(sess.ID, runtime.CompactionOutcomeApplied, "coder"))
	assert.False(t, m.status.Compacting)
	assert.False(t, m.busy)
	assert.Nil(t, m.runCancel)
}

func TestCompactRejectedWhileRunActive(t *testing.T) {
	t.Parallel()
	sess := session.New()
	m := bareModel(80)
	m.app = app.New(t.Context(), &cycleThinkingRuntime{}, sess)
	m.sessionState = service.NewSessionState(sess)

	runCtx, cancel := m.beginRun(t.Context())
	defer cancel()
	m.handleEvent(t.Context(), runtime.StreamStarted(sess.ID, "coder"))

	assert.True(t, m.handleSlash(t.Context(), "/compact", busySubmitSteer))
	require.NoError(t, runCtx.Err())
	assert.True(t, m.busy)
	assert.Equal(t, 1, m.streamDepth)

	transcript := strings.Join(m.screen.Transcript.Lines(80, 0, true, m.sessionState, nil), "\n")
	assert.Contains(t, transcript, "Wait for the current response to finish before compacting")

	m.handleEvent(t.Context(), runtime.StreamStopped(sess.ID, "coder", "normal"))
	assert.False(t, m.busy)
	assert.Nil(t, m.runCancel)
	assert.Zero(t, m.streamDepth)
}

func TestShiftEnterInsertsNewline(t *testing.T) {
	t.Parallel()
	m := bareModel(24)
	m.screen.Editor.SetText("first line")

	m.handleKey(t.Context(), ui.Key{Typ: ui.KeyShiftEnter})

	assert.Equal(t, "first line\n", m.screen.Editor.Text())
}

func TestAltEnterWhileBusyQueuesRuntimeFollowUp(t *testing.T) {
	t.Parallel()
	rt := &cycleThinkingRuntime{}
	m := bareModel(24)
	m.app = app.New(t.Context(), rt, session.New())
	m.busy = true
	m.screen.Editor.SetText("do this next")

	m.handleKey(t.Context(), ui.Key{Typ: ui.KeyAltEnter})

	if assert.Len(t, rt.followUps, 1) {
		assert.Equal(t, "do this next", rt.followUps[0].Content)
	}
	assert.Empty(t, rt.steered)
	assert.Empty(t, m.queue)
	assert.Len(t, m.pendingUsers, 1)
	joined := strings.Join(m.screen.Transcript.Lines(80, 0, true, m.sessionState, m.pendingUsers), "\n")
	assert.Contains(t, joined, "Follow-up: do this next")
	assert.True(t, m.screen.Editor.IsEmpty())
}

func TestInjectedRecallKeepsProvenance(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		sess := session.New()
		m := bareModel(24)
		m.app = app.New(t.Context(), &cycleThinkingRuntime{}, sess)
		m.sessionState = service.NewSessionState(sess)
		m.busy = true

		released := false
		m.handleEvent(t.Context(), msgtypes.SendMsg{
			Content:       "job finished",
			Recall:        true,
			ReleaseRecall: func() { released = true },
		})
		assert.False(t, released, "recall slot must stay held while queued in lean TUI")
		require.Len(t, m.queue, 1)
		assert.True(t, m.queue[0].Recall)

		require.True(t, m.finishBusy(t.Context()))
		assert.True(t, released, "recall slot must be released once dequeued in finishBusy")
		synctest.Wait()
		msgs := sess.GetAllMessages()
		require.Len(t, msgs, 1)
		assert.True(t, msgs[0].Message.Recall)
	})
}

func TestQueuedRecallReleasedOnInterruptAndReset(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name  string
		clear func(*model)
	}{
		{name: "interrupt", clear: func(m *model) { m.handleInterrupt() }},
		{name: "resetConversation", clear: func(m *model) { m.resetConversation() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			sess := session.New()
			m := bareModel(24)
			m.app = app.New(t.Context(), &cycleThinkingRuntime{}, sess)
			m.sessionState = service.NewSessionState(sess)
			m.busy = true

			released := false
			m.handleEvent(t.Context(), msgtypes.SendMsg{
				Content:       "job finished",
				Recall:        true,
				ReleaseRecall: func() { released = true },
			})
			require.False(t, released)
			require.Len(t, m.queue, 1)

			tc.clear(m)
			assert.True(t, released, "clearing the queue must release held recall slots")
			assert.Empty(t, m.queue)
		})
	}
}

func TestBusyRecallKeepsProvenanceInRuntimeQueues(t *testing.T) {
	t.Parallel()
	rt := &cycleThinkingRuntime{}
	m := bareModel(24)
	m.app = app.New(t.Context(), rt, session.New())
	m.busy = true

	m.handleEvent(t.Context(), msgtypes.SendMsg{Content: "job finished", Recall: true, BypassQueue: true})
	m.dispatchUserMessage(runtime.WithRecall(t.Context(), true), "job queued", "job queued", busySubmitFollowUp)

	require.Len(t, rt.steered, 1)
	assert.True(t, rt.steered[0].Recall)
	require.Len(t, rt.followUps, 1)
	assert.True(t, rt.followUps[0].Recall)
}

func TestOptionUpCancelsPendingSteerAndRestoresEditor(t *testing.T) {
	t.Parallel()
	rt := &cycleThinkingRuntime{}
	m := bareModel(24)
	m.app = app.New(t.Context(), rt, session.New())
	m.busy = true
	m.screen.Editor.SetText("turn left")
	m.handleEnter(t.Context())

	m.handleKey(t.Context(), ui.Key{Typ: ui.KeyAltUp})

	assert.Empty(t, rt.steered)
	assert.Empty(t, m.pendingUsers)
	assert.Equal(t, "turn left", m.screen.Editor.Text())
	assert.True(t, m.busy)
}

func TestOptionUpCancelsPendingFollowUpAndRestoresEditor(t *testing.T) {
	t.Parallel()
	rt := &cycleThinkingRuntime{}
	m := bareModel(24)
	m.app = app.New(t.Context(), rt, session.New())
	m.busy = true
	m.screen.Editor.SetText("do this next")
	m.handleKey(t.Context(), ui.Key{Typ: ui.KeyAltEnter})

	m.handleKey(t.Context(), ui.Key{Typ: ui.KeyAltUp})

	assert.Empty(t, rt.followUps)
	assert.Empty(t, m.pendingUsers)
	assert.Equal(t, "do this next", m.screen.Editor.Text())
	assert.True(t, m.busy)
}

func TestOptionUpCancelsAllPendingMessagesAndConcatenatesThem(t *testing.T) {
	t.Parallel()
	rt := &cycleThinkingRuntime{}
	m := bareModel(24)
	m.app = app.New(t.Context(), rt, session.New())
	m.busy = true

	m.screen.Editor.SetText("first steer")
	m.handleEnter(t.Context())
	m.screen.Editor.SetText("then follow up")
	m.handleKey(t.Context(), ui.Key{Typ: ui.KeyAltEnter})
	m.screen.Editor.SetText("second steer")
	m.handleEnter(t.Context())

	m.handleKey(t.Context(), ui.Key{Typ: ui.KeyAltUp})

	assert.Empty(t, rt.steered)
	assert.Empty(t, rt.followUps)
	assert.Empty(t, m.pendingUsers)
	assert.Equal(t, "first steer\nthen follow up\nsecond steer", m.screen.Editor.Text())
	assert.True(t, m.busy)
}

func TestOptionUpRestoresLocallyQueuedMessages(t *testing.T) {
	t.Parallel()
	m := bareModel(24)
	m.app = app.New(t.Context(), &cycleThinkingRuntime{}, session.New())
	m.busy = true
	m.sendMode = msgtypes.SendModeQueue
	m.screen.Editor.SetText("next task")
	m.handleEnter(t.Context())
	m.handleEvent(t.Context(), msgtypes.SendMsg{Content: "job finished", Recall: true})
	require.Len(t, m.queue, 2)

	m.handleKey(t.Context(), ui.Key{Typ: ui.KeyAltUp})

	assert.Equal(t, "next task", m.screen.Editor.Text())
	require.Len(t, m.queue, 1, "a message sent by a tool stays queued")
	assert.Equal(t, "job finished", m.queue[0].Content)
	assert.Equal(t, m.queue, m.pendingUsers)
}

func TestOptionUpRestoresQueuedMessageWithTheTextOfASentOne(t *testing.T) {
	t.Parallel()
	rt := &cycleThinkingRuntime{}
	m := bareModel(24)
	m.app = app.New(t.Context(), rt, session.New())
	m.busy = true
	m.sendMode = msgtypes.SendModeQueue
	m.screen.Editor.SetText("same")
	m.handleEnter(t.Context())
	m.screen.Editor.SetText("same")
	m.handleKey(t.Context(), ui.Key{Typ: ui.KeyAltEnter})
	m.screen.Editor.SetText("other")
	m.handleEnter(t.Context())
	// The runtime sends its own message, not the one with the same text that waits here.
	rt.followUps = nil
	m.handleEvent(t.Context(), runtime.UserMessage("same", "session", nil, 1))

	m.handleKey(t.Context(), ui.Key{Typ: ui.KeyAltUp})

	assert.Equal(t, "same\nother", m.screen.Editor.Text())
	assert.Empty(t, m.queue, "a restored message must not be sent too")
	assert.Empty(t, m.pendingUsers)
}

func TestOptionUpRestoresOnlyMessagesStillCancelable(t *testing.T) {
	t.Parallel()
	rt := &cycleThinkingRuntime{}
	m := bareModel(24)
	m.app = app.New(t.Context(), rt, session.New())
	m.busy = true
	m.pendingUsers = []ui.PendingUserMessage{
		{ID: "consumed", Display: "already sent", Kind: ui.PendingUserSteer},
		{ID: "pending", Display: "still pending", Kind: ui.PendingUserFollowUp},
	}
	rt.followUps = []runtime.QueuedMessage{{ID: "pending", Content: "still pending"}}

	m.handleKey(t.Context(), ui.Key{Typ: ui.KeyAltUp})

	assert.Empty(t, rt.followUps)
	assert.Equal(t, "still pending", m.screen.Editor.Text())
	assert.Equal(t, []ui.PendingUserMessage{{ID: "consumed", Display: "already sent", Kind: ui.PendingUserSteer}}, m.pendingUsers)
}

func TestEditorSubmitWhileBusySteersAndRendersAtStreamEnd(t *testing.T) {
	t.Parallel()
	rt := &cycleThinkingRuntime{}
	m := bareModel(24)
	m.app = app.New(t.Context(), rt, session.New())
	m.busy = true
	m.screen.Transcript.AppendAssistant("assistant is still streaming")
	m.screen.Editor.SetText("turn left")

	m.handleEnter(t.Context())

	if assert.Len(t, rt.steered, 1) {
		assert.Equal(t, "turn left", rt.steered[0].Content)
	}
	assert.Empty(t, m.queue)
	assert.Len(t, m.pendingUsers, 1)

	joined := strings.Join(m.screen.Transcript.Lines(80, 0, true, m.sessionState, m.pendingUsers), "\n")
	assert.Contains(t, joined, "Steering: turn left")
	assistantAt := strings.Index(joined, "assistant is still streaming")
	steerAt := strings.Index(joined, "turn left")
	assert.NotEqual(t, -1, assistantAt)
	assert.NotEqual(t, -1, steerAt)
	assert.Less(t, assistantAt, steerAt)
}

func TestSteeredUserEventConfirmsPendingAfterAssistant(t *testing.T) {
	t.Parallel()
	m := bareModel(24)
	m.busy = true
	m.screen.Transcript.AppendAssistant("assistant response")
	m.addPendingUser("steer", "/change", "resolved steering prompt", ui.PendingUserSteer)

	m.handleEvent(t.Context(), runtime.UserMessage("resolved steering prompt\n", "session", nil, 1))

	assert.Empty(t, m.pendingUsers)
	assert.Equal(t, 2, m.screen.Transcript.BlockCount())
	joined := strings.Join(m.screen.Transcript.Lines(80, 0, true, m.sessionState, nil), "\n")
	assistantAt := strings.Index(joined, "assistant response")
	steerAt := strings.Index(joined, "/change")
	assert.NotEqual(t, -1, assistantAt)
	assert.NotEqual(t, -1, steerAt)
	assert.Less(t, assistantAt, steerAt)
}

func TestCopyCommandCopiesLastAssistantResponse(t *testing.T) {
	sess := session.New()
	sess.AddMessage(session.UserMessage("question"))
	sess.AddMessage(session.NewAgentMessage("coder", &chat.Message{
		Role:    chat.MessageRoleAssistant,
		Content: "the last response",
	}))
	m := bareModel(80)
	m.app = app.New(t.Context(), &cycleThinkingRuntime{}, sess)

	originalWriteClipboard := writeClipboard
	t.Cleanup(func() { writeClipboard = originalWriteClipboard })
	var copied string
	writeClipboard = func(text string) error {
		copied = text
		return nil
	}

	assert.True(t, m.handleSlash(t.Context(), "/copy", busySubmitSteer))
	assert.Equal(t, "the last response", copied)
	transcript := strings.Join(m.screen.Transcript.Lines(80, 0, false, m.sessionState, nil), "\n")
	assert.Contains(t, transcript, "Last response copied to clipboard.")
}

func TestCopyCommandReportsMissingAssistantResponse(t *testing.T) {
	m := bareModel(80)
	m.app = app.New(t.Context(), &cycleThinkingRuntime{}, session.New())

	originalWriteClipboard := writeClipboard
	t.Cleanup(func() { writeClipboard = originalWriteClipboard })
	called := false
	writeClipboard = func(string) error {
		called = true
		return nil
	}

	assert.True(t, m.handleSlash(t.Context(), "/copy", busySubmitSteer))
	assert.False(t, called)
	transcript := strings.Join(m.screen.Transcript.Lines(80, 0, false, m.sessionState, nil), "\n")
	assert.Contains(t, transcript, "No assistant response to copy.")
}

func TestSlashModelFallback(t *testing.T) {
	t.Parallel()
	for name, key := range map[string]ui.KeyType{"enter": ui.KeyEnter, "tab": ui.KeyTab} {
		t.Run(name, func(t *testing.T) {
			rt := &cycleThinkingRuntime{
				supports: true,
				models: []modelcatalog.ModelChoice{
					{Name: "Sonnet", Ref: "anthropic/claude-sonnet-4-6", Provider: "anthropic", Model: "claude-sonnet-4-6"},
				},
			}
			m := bareModel(24)
			m.app = app.New(t.Context(), rt, session.New())
			m.refreshCommands(t.Context())

			m.handleKey(t.Context(), ui.Key{Typ: ui.KeyRune, Runes: []rune("/sonnet")})
			require.True(t, m.screen.Autocomplete.Active)
			m.handleKey(t.Context(), ui.Key{Typ: key})
			if key == ui.KeyTab {
				assert.Equal(t, "/model anthropic/claude-sonnet-4-6 ", m.screen.Editor.Text())
				m.handleKey(t.Context(), ui.Key{Typ: ui.KeyEnter})
			}
			assert.Equal(t, "anthropic/claude-sonnet-4-6", rt.modelRef)
		})
	}
}

func TestSlashModelFallbackDisabled(t *testing.T) {
	t.Parallel()
	rt := &cycleThinkingRuntime{supports: true, models: []modelcatalog.ModelChoice{{Ref: "openai/gpt-5", Model: "gpt-5"}}}
	m := bareModel(24)
	m.app = app.New(t.Context(), rt, session.New())
	m.disabledCommands = map[string]bool{"model": true}
	m.refreshCommands(t.Context())

	assert.False(t, m.screen.Autocomplete.Sync("/gpt"))
}

func TestLoginCommandShowsUnavailableNoticeWithoutSendingToAgent(t *testing.T) {
	t.Parallel()

	for _, input := range []string{"/login", "/login chatgpt"} {
		t.Run(input, func(t *testing.T) {
			t.Parallel()

			rt := &cycleThinkingRuntime{}
			m := bareModel(100)
			m.app = app.New(t.Context(), rt, session.New())

			m.submit(t.Context(), input, submitOptions{fromEditor: true, busyMode: busySubmitSteer})

			assert.Zero(t, rt.runCalls, "lean TUI must handle /login locally instead of forwarding to the agent")
			transcript := strings.Join(m.screen.Transcript.Lines(100, 0, false, m.sessionState, nil), "\n")
			assert.Contains(t, transcript, "/login is not available in lean mode")
			assert.Contains(t, transcript, "docker agent setup")
		})
	}
}

type recordingRunRuntime struct {
	*cycleThinkingRuntime

	ran chan string
}

func (r *recordingRunRuntime) RunStream(_ context.Context, sess *session.Session) <-chan runtime.Event {
	msgs := sess.GetAllMessages()
	last := ""
	if len(msgs) > 0 {
		last = msgs[len(msgs)-1].Message.Content
	}
	r.ran <- last
	ch := make(chan runtime.Event)
	close(ch)
	return ch
}

func TestLogoutCommandShowsUnavailableNoticeWithoutSendingToAgent(t *testing.T) {
	t.Parallel()

	cases := []struct {
		input      string
		wantNotice string
	}{
		{input: "/login", wantNotice: "/login is not available in lean mode"},
		{input: "/login chatgpt", wantNotice: "/login is not available in lean mode"},
		{input: "/logout", wantNotice: "/logout is not available in lean mode"},
		{input: "/logout chatgpt", wantNotice: "/logout is not available in lean mode"},
	}

	for _, tc := range cases {
		t.Run("editor/"+tc.input, func(t *testing.T) {
			t.Parallel()

			rt := &cycleThinkingRuntime{}
			m := bareModel(100)
			m.app = app.New(t.Context(), rt, session.New())

			m.submit(t.Context(), tc.input, submitOptions{fromEditor: true, busyMode: busySubmitSteer})

			assert.Zero(t, rt.runCalls, "lean TUI must handle auth command locally instead of forwarding to the agent")
			assert.False(t, m.busy)
			transcript := strings.Join(m.screen.Transcript.Lines(100, 0, false, m.sessionState, nil), "\n")
			assert.Contains(t, transcript, tc.wantNotice)
			assert.Contains(t, transcript, "--lean")
		})

		t.Run("startup-first/"+tc.input, func(t *testing.T) {
			t.Parallel()

			rt := &cycleThinkingRuntime{}
			m := bareModel(100)
			m.app = app.New(t.Context(), rt, session.New())
			first := tc.input

			m.dispatchStartupMessages(t.Context(), &first, "", []string{"must not run"})

			assert.Zero(t, rt.runCalls, "lean startup first message must handle auth command locally")
			assert.False(t, m.busy)
			assert.Empty(t, m.queue)
			assert.Contains(t, strings.Join(m.screen.Transcript.Lines(100, 0, false, m.sessionState, nil), "\n"), "Skipped 1 queued startup")
			transcript := strings.Join(m.screen.Transcript.Lines(100, 0, false, m.sessionState, nil), "\n")
			assert.Contains(t, transcript, tc.wantNotice)
		})

		t.Run("startup-queued/"+tc.input, func(t *testing.T) {
			t.Parallel()

			rt := &recordingRunRuntime{
				cycleThinkingRuntime: &cycleThinkingRuntime{},
				ran:                  make(chan string, 4),
			}
			m := bareModel(100)
			m.app = app.New(t.Context(), rt, session.New())
			first := "hello"

			m.dispatchStartupMessages(t.Context(), &first, "", []string{tc.input, "follow-up"})

			require.True(t, m.busy, "initial normal prompt should start a run")
			require.Equal(t, "hello", <-rt.ran, "initial normal prompt should reach the agent")
			require.Empty(t, m.queue)
			transcript := strings.Join(m.screen.Transcript.Lines(100, 0, false, m.sessionState, nil), "\n")
			assert.Contains(t, transcript, tc.wantNotice)
			assert.Contains(t, transcript, "Skipped 1 queued startup")
			assert.False(t, m.finishBusy(t.Context()))
			assert.Empty(t, rt.ran)
		})

		t.Run("queue-drain/"+tc.input, func(t *testing.T) {
			t.Parallel()

			rt := &cycleThinkingRuntime{}
			m := bareModel(100)
			m.app = app.New(t.Context(), rt, session.New())
			m.busy = true
			m.enqueueFollowUp(t.Context(), tc.input, tc.input)

			assert.False(t, m.finishBusy(t.Context()))
			assert.Zero(t, rt.runCalls, "queue drain must reject literal auth command locally instead of starting an agent run")
			assert.False(t, m.busy)
			transcript := strings.Join(m.screen.Transcript.Lines(100, 0, false, m.sessionState, nil), "\n")
			assert.Contains(t, transcript, tc.wantNotice)
		})
	}

	t.Run("queue-mode-expanded-command-reaches-agent", func(t *testing.T) {
		t.Parallel()

		for _, expanded := range []string{"/logout check auth flow", "/login verify oauth setup"} {
			rt := &recordingRunRuntime{
				cycleThinkingRuntime: &cycleThinkingRuntime{},
				ran:                  make(chan string, 2),
			}
			m := bareModel(100)
			m.app = app.New(t.Context(), rt, session.New())
			m.busy = true

			m.dispatchUserMessage(t.Context(), "/review", expanded, busySubmitQueue)
			require.Len(t, m.queue, 1)

			assert.True(t, m.finishBusy(t.Context()), "expanded custom command must still reach the agent")
			require.Equal(t, expanded, <-rt.ran)
			transcript := strings.Join(m.screen.Transcript.Lines(100, 0, false, m.sessionState, nil), "\n")
			assert.NotContains(t, transcript, "is not available in lean mode")
		}
	})
}
