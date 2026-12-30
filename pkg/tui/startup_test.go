package tui

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/app"
	"github.com/docker/docker-agent/pkg/config/types"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tools"
	"github.com/docker/docker-agent/pkg/tui/commands"
	"github.com/docker/docker-agent/pkg/tui/components/notification"
	"github.com/docker/docker-agent/pkg/tui/messages"
)

func TestStartupPromptsDrainOneTurnAtATime(t *testing.T) {
	t.Parallel()

	for _, afterLogin := range []bool{false, true} {
		name := "command line"
		if afterLogin {
			name = "after login"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			prompts := []string{"one", "two", "three", "four", "five", "six", "seven", "eight"}
			rt := &asyncQueueRuntime{runs: make(chan string, len(prompts))}
			sess := session.New()
			a := app.New(t.Context(), rt, sess, app.WithFirstMessage(prompts[0]), app.WithQueuedMessages(prompts[1:]))
			m := New(t.Context(), nil, a, t.TempDir(), func() {}).(*appModel)
			_, _ = m.Update(tea.WindowSizeMsg{Width: 120, Height: 40})
			if afterLogin {
				_, _ = m.Update(messages.StartupPromptsMsg{SessionID: sess.ID, Prompts: prompts})
			} else {
				for _, msg := range collectMsgs(a.SendFirstMessage()) {
					_, _ = m.Update(msg)
				}
			}
			for i, prompt := range prompts {
				select {
				case <-rt.runs:
				case <-time.After(5 * time.Second):
					t.Fatalf("prompt %q did not run", prompt)
				}
				require.Equal(t, []string{prompt}, sess.GetLastUserMessages(1))
				assert.Equal(t, len(prompts)-i-1, m.activeTab.chatPage.QueueLength())
				_, _ = m.Update(&runtime.StreamStartedEvent{SessionID: sess.ID})
				_, done := m.Update(&runtime.StreamStoppedEvent{SessionID: sess.ID})
				for _, msg := range collectMsgs(done) {
					if next, ok := msg.(messages.StartupPromptsMsg); ok {
						_, _ = m.Update(next)
					}
				}
			}
			assert.Len(t, sess.OwnMessages(), len(prompts))
			assert.False(t, m.activeTab.chatPage.IsWorking())
		})
	}
}

func TestStartupPromptsKeepTheirPlaceInTheEditorQueue(t *testing.T) {
	t.Parallel()

	rt := &asyncQueueRuntime{runs: make(chan string, 4)}
	sess := session.New()
	m := New(t.Context(), nil, app.New(t.Context(), rt, sess), t.TempDir(), func() {}).(*appModel)
	_, _ = m.Update(tea.WindowSizeMsg{Width: 120, Height: 40})
	_, _ = m.Update(&runtime.StreamStartedEvent{SessionID: sess.ID})
	_, _ = m.Update(messages.SendMsg{Content: "one", Queue: true})
	_, _ = m.Update(messages.StartupPromptsMsg{SessionID: sess.ID, Prompts: []string{"two", "three"}})
	_, _ = m.Update(messages.SendMsg{Content: "four", Queue: true})
	require.Equal(t, 4, m.activeTab.chatPage.QueueLength())

	for _, want := range []string{"one", "two", "three", "four"} {
		_, done := m.Update(&runtime.StreamStoppedEvent{SessionID: sess.ID})
		for _, msg := range collectMsgs(done) {
			if next, ok := msg.(messages.StartupPromptsMsg); ok {
				_, _ = m.Update(next)
			}
		}
		select {
		case <-rt.runs:
			require.Equal(t, []string{want}, sess.GetLastUserMessages(1))
		case <-time.After(5 * time.Second):
			t.Fatalf("queued message %q did not run", want)
		}
		_, _ = m.Update(&runtime.StreamStartedEvent{SessionID: sess.ID})
	}
	assert.Zero(t, m.activeTab.chatPage.QueueLength())
}

func TestStartupLoginPrecedesLaterEditorInput(t *testing.T) {
	t.Parallel()

	rt := &asyncQueueRuntime{runs: make(chan string, 1)}
	sess := session.New()
	m := New(t.Context(), nil, app.New(t.Context(), rt, sess), t.TempDir(), func() {}).(*appModel)
	_, _ = m.Update(tea.WindowSizeMsg{Width: 120, Height: 40})
	_, _ = m.Update(&runtime.StreamStartedEvent{SessionID: sess.ID})
	login := messages.StartupPromptsMsg{SessionID: sess.ID, Prompts: []string{"/login"}}
	_, _ = m.Update(login)
	_, _ = m.Update(messages.SendMsg{Content: "after login", Queue: true})
	_, done := m.Update(&runtime.StreamStoppedEvent{SessionID: sess.ID})
	require.Contains(t, collectMsgs(done), login)
	_, auth := m.Update(login)
	require.NotNil(t, auth)
	_, open := m.Update(auth())
	require.NotNil(t, open)
	assert.IsType(t, startupDialogMsg{}, open())
	require.Equal(t, 1, m.activeTab.chatPage.QueueLength())
	require.Empty(t, rt.runs)

	// Success returns the continuation even when /login was the last argument.
	_, _ = m.Update(messages.StartupPromptsMsg{SessionID: sess.ID})
	select {
	case <-rt.runs:
		assert.Equal(t, []string{"after login"}, sess.GetLastUserMessages(1))
	case <-time.After(5 * time.Second):
		t.Fatal("editor input did not resume")
	}
}

func TestFirstStartupPromptStaysWithOwner(t *testing.T) {
	t.Parallel()
	for _, withFile := range []bool{false, true} {
		m := newTabLifecycleModel(t)
		id := m.supervisor.ActiveID()
		sess := session.New()
		rt := &asyncQueueRuntime{runs: make(chan string, 2)}
		opts := []app.Opt{app.WithFirstMessage("first"), app.WithQueuedMessages([]string{"second"})}
		if withFile {
			path := filepath.Join(t.TempDir(), "test.txt")
			require.NoError(t, os.WriteFile(path, []byte("only for the original tab"), 0o600))
			opts = append(opts, app.WithFirstMessageAttachment(path))
		}
		a := app.New(t.Context(), rt, sess, opts...)
		m.supervisor.ReplaceRunnerApp(t.Context(), id, a, "/initial", nil)
		m.bindTabSession(id, sess.ID)
		m.initSessionComponents(id, a, sess)
		owner := m.activeTab
		first := a.SendFirstMessage()
		_, _ = m.handleSpawnSession("/other")
		require.NotSame(t, owner, m.activeTab)
		for _, msg := range collectMsgs(first) {
			_, _ = m.Update(msg)
		}
		require.False(t, m.activeTab.chatPage.IsWorking())
		require.Empty(t, m.application.Session().OwnMessages())
		select {
		case got := <-rt.runs:
			require.Equal(t, sess.ID, got)
		case <-time.After(5 * time.Second):
			t.Fatal("first prompt did not run in its original tab")
		}
		got := sess.OwnMessages()
		require.Len(t, got, 1)
		if withFile {
			require.Len(t, got[0].Message.MultiContent, 2)
			require.Contains(t, got[0].Message.MultiContent[1].Text, "only for the original tab")
		} else {
			require.Equal(t, "first", got[0].Message.Content)
		}
		require.Equal(t, 1, owner.chatPage.QueueLength())
	}
}

type startupAgentRuntime struct{ asyncQueueRuntime }

func (*startupAgentRuntime) CurrentAgentInfo(context.Context) runtime.CurrentAgentInfo {
	return runtime.CurrentAgentInfo{Commands: types.Commands{
		"clear":  {Instruction: "agent instruction"},
		"broken": {Agent: "missing", Instruction: "never sent"},
	}}
}

func (*startupAgentRuntime) SetCurrentAgent(context.Context, string) error {
	return errors.New("agent unavailable")
}

func TestStartupAgentCommands(t *testing.T) {
	t.Parallel()
	for _, command := range []string{"/clear", "/broken"} {
		t.Run(command, func(t *testing.T) {
			t.Parallel()
			rt := &startupAgentRuntime{asyncQueueRuntime{runs: make(chan string, 2)}}
			sess := session.New()
			a := app.New(t.Context(), rt, sess, app.WithFirstMessage(command), app.WithQueuedMessages([]string{"next"}))
			m := New(t.Context(), nil, a, t.TempDir(), func() {}).(*appModel)
			var notices []string
			for _, msg := range collectMsgs(m.init()) {
				_, cmd := m.Update(msg)
				for _, result := range collectMsgs(cmd) {
					if notice, ok := result.(notification.ShowMsg); ok {
						notices = append(notices, notice.Text)
					}
				}
			}
			require.Same(t, sess, a.Session())
			if command == "/broken" {
				require.Len(t, notices, 1)
				require.Contains(t, notices[0], "agent unavailable")
				require.Contains(t, notices[0], "Skipped 1 queued startup")
				require.Zero(t, m.activeTab.chatPage.QueueLength())
				require.Empty(t, rt.runs)
				return
			}
			select {
			case <-rt.runs:
				require.Equal(t, []string{"agent instruction"}, sess.GetLastUserMessages(1))
			case <-time.After(5 * time.Second):
				t.Fatal("agent command was not dispatched")
			}
		})
	}
}

func TestStartupClearContinuesInNewSession(t *testing.T) {
	t.Parallel()
	rt := &asyncQueueRuntime{runs: make(chan string, 1)}
	sess := session.New()
	a := app.New(t.Context(), rt, sess, app.WithFirstMessage("/clear"), app.WithQueuedMessages([]string{"task"}))
	m := New(t.Context(), nil, a, t.TempDir(), func() {}).(*appModel)
	for _, msg := range collectMsgs(m.init()) {
		_, cmd := m.Update(msg)
		for _, next := range collectMsgs(cmd) {
			if command, ok := next.(startupCommandMsg); ok {
				_, _ = m.Update(command)
			}
		}
	}
	require.NotEqual(t, sess.ID, a.Session().ID)
	require.Empty(t, sess.OwnMessages())
	require.True(t, m.activeTab.chatPage.IsWorking())
	select {
	case got := <-rt.runs:
		require.Equal(t, a.Session().ID, got)
	case <-time.After(5 * time.Second):
		t.Fatal("remaining prompt did not run")
	}
	require.Equal(t, []string{"task"}, a.Session().GetLastUserMessages(1))
}

func TestStartupPromptsStayWithBackgroundTab(t *testing.T) {
	t.Parallel()

	m := newTabLifecycleModel(t)
	id := m.supervisor.ActiveID()
	sess := session.New()
	rt := &asyncQueueRuntime{runs: make(chan string, 1)}
	a := app.New(t.Context(), rt, sess)
	m.supervisor.ReplaceRunnerApp(t.Context(), id, a, "/initial", nil)
	m.bindTabSession(id, sess.ID)
	m.initSessionComponents(id, a, sess)
	owner := m.activeTab
	_, _ = m.Update(&runtime.StreamStartedEvent{SessionID: sess.ID})
	pending := messages.StartupPromptsMsg{SessionID: sess.ID, Prompts: []string{"second task", "/login", "last task"}}
	_, _ = m.Update(pending)
	_, _ = m.handleSpawnSession("/other")
	other := m.activeTab
	require.NotSame(t, owner, other)

	stop := messages.RoutedMsg{SessionID: id, Inner: &runtime.StreamStoppedEvent{SessionID: sess.ID}}
	_, done := m.Update(stop)
	require.Contains(t, collectMsgs(done), pending)
	_, _ = m.Update(pending)
	select {
	case got := <-rt.runs:
		require.Equal(t, sess.ID, got)
	case <-time.After(5 * time.Second):
		t.Fatal("background prompt did not run")
	}
	assert.Equal(t, []string{"second task"}, sess.GetLastUserMessages(1))
	assert.Equal(t, 2, owner.chatPage.QueueLength())
	assert.Zero(t, other.chatPage.QueueLength())
	assert.False(t, other.chatPage.IsWorking())

	_, done = m.Update(stop)
	pending.Prompts = pending.Prompts[1:]
	require.Contains(t, collectMsgs(done), pending)
	_, _ = m.Update(pending)
	assert.Equal(t, pending, owner.pendingStartup)
	assert.Nil(t, other.pendingStartup)
	_, _ = m.handleSwitchTab(id)
	assert.Nil(t, owner.pendingStartup)
	assert.Same(t, owner, m.activeTab)
	_, _ = m.Update(messages.SendMsg{Content: "after tab switch"})
	assert.Equal(t, 3, owner.chatPage.QueueLength())
	assert.False(t, owner.chatPage.IsWorking())
	assert.Empty(t, rt.runs)
}

func TestStartupLoginChecksOwnerAtDispatchAndOpen(t *testing.T) {
	t.Parallel()

	for _, beforeOpen := range []bool{false, true} {
		m := newTabLifecycleModel(t)
		loginModel, _, _ := newLoginTestModel(t, nil)
		m.buildCommandCategories = loginModel.buildCommandCategories
		id := m.supervisor.ActiveID()
		owner := m.activeTab
		cmd := m.resolveStartupCommand("/login", "", []string{"held task"})
		require.NotNil(t, cmd)
		if beforeOpen {
			_, cmd = m.Update(cmd())
		}
		_, _ = m.handleSpawnSession("/other")
		delayed := cmd()
		_, result := m.Update(delayed)
		assert.Nil(t, result)
		assert.Equal(t, delayed, owner.pendingStartup)
		assert.False(t, m.dialogMgr.Open())
		_, _ = m.handleSwitchTab(id)
		_, _ = m.handleClearSession()
		_, result = m.Update(delayed)
		require.NotNil(t, result)
		assert.Contains(t, result().(notification.ShowMsg).Text, "Skipped 1 queued startup")
		assert.False(t, m.dialogMgr.Open())
	}
}

func TestStartupPromptsClearWithQueue(t *testing.T) {
	t.Parallel()
	m, sess, _ := newLoginTestModel(t, nil)
	_, _ = m.Update(&runtime.StreamStartedEvent{SessionID: sess.ID})
	_, _ = m.Update(messages.StartupPromptsMsg{SessionID: sess.ID, Prompts: []string{"/login", "task"}})
	require.Equal(t, 2, m.activeTab.chatPage.QueueLength())
	_, _ = m.Update(messages.ClearQueueMsg{})
	assert.Zero(t, m.activeTab.chatPage.QueueLength())
	_, done := m.Update(&runtime.StreamStoppedEvent{SessionID: sess.ID})
	for _, msg := range collectMsgs(done) {
		_, resumed := msg.(messages.StartupPromptsMsg)
		assert.False(t, resumed)
	}
}

func checkStartupAuthResumesEditor(t *testing.T, command string) {
	t.Helper()
	for _, tc := range []struct {
		name, arg      string
		disabled, lean bool
		tail           []string
	}{
		{name: "cancel final argument"},
		{name: "cancel before another argument", tail: []string{"skip this"}},
		{name: "unsupported provider", arg: " unknown", tail: []string{"skip this"}},
		{name: "disabled", disabled: true, tail: []string{"skip this"}},
		{name: "lean", lean: true, tail: []string{"skip this"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rt := &asyncQueueRuntime{runs: make(chan string, 2)}
			sess := session.New()
			var opts []Option
			if tc.disabled {
				opts = append(opts, WithDisabledCommands([]string{command}))
			}
			if tc.lean {
				opts = append(opts, WithLeanMode())
			}
			m := New(t.Context(), nil, app.New(t.Context(), rt, sess), t.TempDir(), func() {}, opts...).(*appModel)
			_, _ = m.Update(tea.WindowSizeMsg{Width: 120, Height: 40})
			_, _ = m.Update(&runtime.StreamStartedEvent{SessionID: sess.ID})
			auth := messages.StartupPromptsMsg{SessionID: sess.ID, Prompts: append([]string{command + tc.arg}, tc.tail...)}
			_, _ = m.Update(auth)
			_, _ = m.Update(messages.SendMsg{Content: "from editor", Queue: true})
			_, done := m.Update(&runtime.StreamStoppedEvent{SessionID: sess.ID})
			require.Contains(t, collectMsgs(done), auth)
			_, start := m.Update(auth)
			result := collectMsgs(start)
			if !tc.disabled && !tc.lean {
				require.Len(t, result, 1)
				_, open := m.Update(result[0])
				result = collectMsgs(open)
				if tc.arg == "" {
					require.Len(t, result, 1)
					_, _ = m.Update(result[0])
					require.True(t, m.dialogMgr.Open())
					require.Empty(t, rt.runs)
					_, closeCmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
					result = collectMsgs(closeCmd)
				}
			}
			for _, msg := range result {
				if finish, ok := msg.(messages.StartupPromptsMsg); ok {
					require.Empty(t, finish.Prompts)
				}
				_, _ = m.Update(msg)
			}
			require.Zero(t, m.activeTab.chatPage.QueueLength())
			select {
			case <-rt.runs:
				require.Equal(t, []string{"from editor"}, sess.GetLastUserMessages(2))
			case <-time.After(5 * time.Second):
				t.Fatal("editor input did not resume")
			}
		})
	}
}

func TestStartupLoginResumesEditorOnDiscard(t *testing.T) {
	t.Parallel()
	checkStartupAuthResumesEditor(t, "/login")
}

type startupPromptRuntime struct {
	asyncQueueRuntime
}

func (*startupPromptRuntime) CurrentMCPPrompts(context.Context) map[string]tools.PromptInfo {
	return nil
}

func (*startupPromptRuntime) ExecuteMCPPrompt(context.Context, string, map[string]string) (string, error) {
	return "from MCP", nil
}

var _ runtime.MCPPromptRunner = (*startupPromptRuntime)(nil)

func checkStartupOverride(t *testing.T, name string) {
	t.Helper()
	for _, kind := range []string{"single", "batch", "sequence"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			rt := &startupPromptRuntime{asyncQueueRuntime{runs: make(chan string, 2)}}
			sess := session.New()
			override := commands.Item{
				SlashCommand: name,
				Immediate:    true,
				Execute: func(arg string) tea.Cmd {
					prompt := func() tea.Msg { return messages.MCPPromptMsg{PromptName: arg} }
					restore := func() tea.Msg { return messages.RestorePendingMessagesMsg{Content: arg} }
					switch kind {
					case "batch":
						return tea.Batch(restore, prompt)
					case "sequence":
						return tea.Sequence(restore, prompt)
					default:
						return prompt
					}
				},
			}
			m := New(t.Context(), nil, app.New(t.Context(), rt, sess), t.TempDir(), func() {},
				WithCommandBuilder(func(context.Context, tea.Model) []commands.Category {
					return []commands.Category{{Commands: []commands.Item{override}}}
				})).(*appModel)
			_, _ = m.Update(tea.WindowSizeMsg{Width: 120, Height: 40})
			prompts := []string{"later"}
			start := m.resolveStartupCommand(name+" custom", "", prompts)
			require.NotNil(t, start)
			_, dispatch := m.Update(start())
			result := collectMsgs(dispatch)
			if kind != "single" {
				require.NotEmpty(t, result)
				require.Equal(t, messages.StartupPromptsMsg{SessionID: sess.ID, Prompts: prompts}, result[len(result)-1])
			}
			for _, msg := range result {
				_, _ = m.Update(msg)
			}
			if kind != "single" {
				require.Equal(t, "custom", m.activeTab.editor.Value())
			}
			select {
			case <-rt.runs:
			case <-time.After(5 * time.Second):
				t.Fatal("override prompt did not run")
			}
			require.Equal(t, []string{"from MCP"}, sess.GetLastUserMessages(2))
			require.Equal(t, 1, m.activeTab.chatPage.QueueLength())
		})
	}
}

func TestStartupLoginAfterTabRestore(t *testing.T) {
	t.Parallel()
	for _, otherTab := range []bool{false, true} {
		store := session.NewInMemorySessionStore()
		t.Cleanup(func() { require.NoError(t, store.Close()) })
		dir := t.TempDir()
		saved := session.New(session.WithWorkingDir(dir))
		require.NoError(t, store.AddSession(t.Context(), saved))
		rt := storeRuntime{store: store}
		a := app.New(t.Context(), rt, session.New(), app.WithFirstMessage("/login chatgpt"), app.WithQueuedMessages([]string{"task"}))
		m := New(t.Context(), nil, a, dir, func() {}).(*appModel)
		id := m.supervisor.ActiveID()
		if otherTab {
			other := app.New(t.Context(), rt, session.New())
			id = m.supervisor.AddSession(t.Context(), other, other.Session(), dir, nil)
			m.pendingActiveTab = id
		}
		m.ensureTab(id).pendingRestore = new(saved.ID)
		msgs := collectMsgs(m.init())
		require.Equal(t, saved.ID, m.application.Session().ID)
		require.Contains(t, msgs, startupCommandMsg{sessionID: saved.ID, command: messages.OpenLoginDialogMsg{Provider: "chatgpt"}, prompts: []string{"task"}})
	}
}

func TestStartupLoginOverrideOrder(t *testing.T) {
	t.Parallel()
	checkStartupOverride(t, "/login")
}

func TestStartupCustomCommandOrder(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		action tea.Msg
		tail   []string
		want   string
	}{
		{"send before editor", messages.SendMsg{Content: "custom"}, nil, "custom"},
		{"MCP before next argument", messages.MCPPromptMsg{PromptName: "custom"}, []string{"later"}, "from MCP"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rt := &startupPromptRuntime{asyncQueueRuntime{runs: make(chan string, 3)}}
			sess := session.New()
			item := commands.Item{SlashCommand: "/custom", Immediate: true, Execute: func(string) tea.Cmd {
				return func() tea.Msg { return tc.action }
			}}
			m := New(t.Context(), nil, app.New(t.Context(), rt, sess), t.TempDir(), func() {},
				WithCommandBuilder(func(context.Context, tea.Model) []commands.Category {
					return []commands.Category{{Commands: []commands.Item{item}}}
				})).(*appModel)
			_, _ = m.Update(tea.WindowSizeMsg{Width: 120, Height: 40})
			_, _ = m.Update(&runtime.StreamStartedEvent{SessionID: sess.ID})
			start := messages.StartupPromptsMsg{SessionID: sess.ID, Prompts: append([]string{"/custom"}, tc.tail...)}
			_, _ = m.Update(start)
			_, _ = m.Update(messages.SendMsg{Content: "editor", Queue: true})
			_, done := m.Update(&runtime.StreamStoppedEvent{SessionID: sess.ID})
			require.Contains(t, collectMsgs(done), start)
			_, dispatch := m.Update(start)
			require.False(t, m.activeTab.chatPage.IsWorking())
			for _, msg := range collectMsgs(dispatch) {
				_, result := m.Update(msg)
				for _, next := range collectMsgs(result) {
					_, _ = m.Update(next)
				}
			}
			select {
			case <-rt.runs:
			case <-time.After(5 * time.Second):
				t.Fatal("custom command did not run")
			}
			require.Equal(t, []string{tc.want}, sess.GetLastUserMessages(2))
			require.Equal(t, 1+len(tc.tail), m.activeTab.chatPage.QueueLength())
		})
	}
}

func TestStartupQueueCanBeClearedDuringDispatch(t *testing.T) {
	t.Parallel()
	for _, input := range []string{"task", "/login"} {
		t.Run(input, func(t *testing.T) {
			t.Parallel()
			m, sess, _ := newLoginTestModel(t, nil)
			_, _ = m.Update(&runtime.StreamStartedEvent{SessionID: sess.ID})
			work := messages.StartupPromptsMsg{SessionID: sess.ID, Prompts: []string{input, "next"}}
			_, _ = m.Update(work)
			_, done := m.Update(&runtime.StreamStoppedEvent{SessionID: sess.ID})
			require.Contains(t, collectMsgs(done), work)
			require.Equal(t, 2, m.activeTab.chatPage.QueueLength())
			_, _ = m.Update(tea.KeyPressMsg{Code: 'x', Mod: tea.ModCtrl})
			require.Zero(t, m.activeTab.chatPage.QueueLength())
			_, delayed := m.Update(work)
			assert.Nil(t, delayed)
			assert.False(t, m.activeTab.chatPage.IsWorking())
			assert.Empty(t, sess.OwnMessages())
		})
	}
}

func TestStartupLoginReservesTurnBeforeDialogOpens(t *testing.T) {
	t.Parallel()
	for _, first := range []bool{false, true} {
		rt := &asyncQueueRuntime{runs: make(chan string, 2)}
		sess := session.New()
		tail := []string{"after login"}
		a := app.New(t.Context(), rt, sess, app.WithFirstMessage("/login"), app.WithQueuedMessages(tail))
		m := New(t.Context(), nil, a, t.TempDir(), func() {}).(*appModel)
		_, _ = m.Update(tea.WindowSizeMsg{Width: 120, Height: 40})
		var start tea.Cmd
		if first {
			start = m.resolveStartupCommand(a.StartupInput())
		} else {
			_, start = m.Update(messages.StartupPromptsMsg{SessionID: sess.ID, Prompts: []string{"/login", tail[0]}})
		}
		require.NotNil(t, start)
		_, _ = m.Update(messages.SendMsg{Content: "from editor"})
		require.False(t, m.activeTab.chatPage.IsWorking())
		require.Equal(t, 2, m.activeTab.chatPage.QueueLength())
		_, open := m.Update(start())
		require.NotNil(t, open)
		_, _ = m.Update(messages.ClearQueueMsg{})
		_, _ = m.Update(open())
		assert.False(t, m.dialogMgr.Open())
		assert.Empty(t, sess.OwnMessages())
	}
}

func TestStartupPromptsKeepTheirPlaceDuringDispatch(t *testing.T) {
	t.Parallel()
	rt := &asyncQueueRuntime{runs: make(chan string, 2)}
	sess := session.New()
	m := New(t.Context(), nil, app.New(t.Context(), rt, sess), t.TempDir(), func() {}).(*appModel)
	_, _ = m.Update(tea.WindowSizeMsg{Width: 120, Height: 40})
	_, _ = m.Update(&runtime.StreamStartedEvent{SessionID: sess.ID})
	next := messages.StartupPromptsMsg{SessionID: sess.ID, Prompts: []string{"startup"}}
	_, _ = m.Update(next)
	_, done := m.Update(&runtime.StreamStoppedEvent{SessionID: sess.ID})
	require.Contains(t, collectMsgs(done), next)

	// A keypress can arrive after the stream stops but before its command runs.
	_, _ = m.Update(messages.SendMsg{Content: "editor"})
	require.Equal(t, 2, m.activeTab.chatPage.QueueLength())
	_, _ = m.Update(next)
	for _, want := range []string{"startup", "editor"} {
		select {
		case <-rt.runs:
			require.Equal(t, []string{want}, sess.GetLastUserMessages(1))
		case <-time.After(5 * time.Second):
			t.Fatalf("%q did not run", want)
		}
		_, _ = m.Update(&runtime.StreamStartedEvent{SessionID: sess.ID})
		_, _ = m.Update(&runtime.StreamStoppedEvent{SessionID: sess.ID})
	}
	assert.Zero(t, m.activeTab.chatPage.QueueLength())
}
