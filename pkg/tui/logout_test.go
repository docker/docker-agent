package tui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/app"
	"github.com/docker/docker-agent/pkg/chatgpt"
	agentruntime "github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tui/commands"
	"github.com/docker/docker-agent/pkg/tui/components/notification"
	"github.com/docker/docker-agent/pkg/tui/dialog"
	"github.com/docker/docker-agent/pkg/tui/messages"
)

func drainLogoutNonTick(cmd tea.Cmd) []tea.Msg {
	var out []tea.Msg
	for _, m := range collectMsgs(cmd) {
		if strings.Contains(fmt.Sprintf("%T", m), "logoutTickMsg") {
			continue
		}
		out = append(out, m)
	}
	return out
}

func runLogoutAppStep(m *appModel, cmd tea.Cmd) {
	for _, msg := range drainLogoutNonTick(cmd) {
		_, next := m.Update(msg)
		for _, nm := range drainLogoutNonTick(next) {
			_, _ = m.Update(nm)
		}
	}
}

func TestLogoutCommand_RemoteRuntimeRejectedHonestly(t *testing.T) {
	t.Parallel()

	m, sess, _ := newLoginTestModel(t, remoteStubRuntime{})

	_, cmd := m.Update(messages.OpenLogoutDialogMsg{})
	require.NotNil(t, cmd)
	msgs := collectMsgs(cmd)

	assert.False(t, m.dialogMgr.Open(), "remote runtime must not open a local logout dialog")
	var gotNotif string
	for _, msg := range msgs {
		if n, ok := msg.(notification.ShowMsg); ok {
			gotNotif = n.Text
		}
	}
	assert.Contains(t, gotNotif, "remote runtime")
	assert.Empty(t, sess.Messages)
}

func TestLogoutCommand_CassetteModeAndLeanModeGuards(t *testing.T) {
	t.Parallel()

	t.Run("cassette mode refuses logout with notice", func(t *testing.T) {
		t.Parallel()
		m, sess, _ := newLoginTestModel(t, nil)
		WithCassetteMode()(m)

		_, cmd := m.Update(messages.OpenLogoutDialogMsg{Provider: "chatgpt"})
		require.NotNil(t, cmd)
		assert.False(t, m.dialogMgr.Open())
		var gotNotif string
		for _, msg := range collectMsgs(cmd) {
			if n, ok := msg.(notification.ShowMsg); ok {
				gotNotif = n.Text
			}
		}
		assert.Contains(t, gotNotif, "recording")
		assert.Empty(t, sess.Messages)
	})

	t.Run("lean mode silently drops OpenLogoutDialogMsg", func(t *testing.T) {
		t.Parallel()
		m, _, _ := newLoginTestModel(t, nil)
		m.leanMode = true

		_, cmd := m.Update(messages.OpenLogoutDialogMsg{Provider: "chatgpt"})
		assert.Nil(t, cmd)
		assert.False(t, m.dialogMgr.Open())
	})
}

func TestLogoutCommand_UnsupportedAndNonLogoutableProviderErrors(t *testing.T) {
	t.Parallel()

	t.Run("unsupported provider", func(t *testing.T) {
		t.Parallel()
		m, sess, _ := newLoginTestModel(t, nil)

		_, cmd := m.Update(messages.OpenLogoutDialogMsg{Provider: "openai"})
		require.NotNil(t, cmd)
		var gotNotif string
		for _, msg := range collectMsgs(cmd) {
			if n, ok := msg.(notification.ShowMsg); ok {
				gotNotif = n.Text
			}
		}
		assert.False(t, m.dialogMgr.Open())
		assert.Contains(t, gotNotif, "Unsupported logout provider")
		assert.Contains(t, gotNotif, "chatgpt")
		assert.Empty(t, sess.Messages)
	})

	t.Run("provider without logout support", func(t *testing.T) {
		t.Parallel()
		m, _, _ := newLoginTestModel(t, nil)
		m.loginProvidersFn = func() []dialog.LoginProvider {
			return []dialog.LoginProvider{{ID: "custom", Name: "Custom"}}
		}

		_, cmd := m.Update(messages.OpenLogoutDialogMsg{Provider: "custom"})
		require.NotNil(t, cmd)
		var gotNotif string
		for _, msg := range collectMsgs(cmd) {
			if n, ok := msg.(notification.ShowMsg); ok {
				gotNotif = n.Text
			}
		}
		assert.False(t, m.dialogMgr.Open())
		assert.Contains(t, gotNotif, "Sign-out is not supported for provider")
	})
}

func TestLogoutCommand_MutualGuardWithLoginAndDuplicateLogout(t *testing.T) {
	t.Parallel()

	t.Run("logout rejected while login dialog is active", func(t *testing.T) {
		t.Parallel()
		m, _, _ := newLoginTestModel(t, nil)
		flow := &fakeTUILoginFlow{
			authURL: "https://auth.openai.com/oauth/authorize?state=abc",
			waitCh: make(chan struct {
				outcome dialog.LoginOutcome
				err     error
			}, 1),
		}
		m.loginProvidersFn = func() []dialog.LoginProvider {
			return []dialog.LoginProvider{{
				ID:     "chatgpt",
				Name:   "ChatGPT",
				Status: func() dialog.LoginStatus { return dialog.LoginStatus{SignedIn: true, HasStoredFile: true} },
				Start:  func(context.Context) (dialog.LoginFlow, error) { return flow, nil },
				Logout: func(context.Context, any) (bool, error) { return true, nil },
			}}
		}

		_, openCmd := m.Update(messages.OpenLoginDialogMsg{})
		for _, msg := range drainNonTick(openCmd) {
			_, _ = m.Update(msg)
		}
		require.True(t, m.dialogMgr.HasDialog(dialog.IsLoginDialog))

		_, logoutCmd := m.Update(messages.OpenLogoutDialogMsg{Provider: "chatgpt"})
		require.NotNil(t, logoutCmd)
		var notif string
		for _, msg := range collectMsgs(logoutCmd) {
			if n, ok := msg.(notification.ShowMsg); ok {
				notif = n.Text
			}
		}
		assert.Contains(t, notif, "/login")
		assert.False(t, m.dialogMgr.HasDialog(dialog.IsLogoutDialog))
	})

	t.Run("login rejected while logout dialog is active and duplicate logout is a no-op", func(t *testing.T) {
		t.Parallel()
		m, _, _ := newLoginTestModel(t, nil)
		m.loginProvidersFn = func() []dialog.LoginProvider {
			return []dialog.LoginProvider{{
				ID:     "chatgpt",
				Name:   "ChatGPT",
				Status: func() dialog.LoginStatus { return dialog.LoginStatus{SignedIn: true, HasStoredFile: true} },
				Logout: func(context.Context, any) (bool, error) { return true, nil },
			}}
		}

		_, openCmd := m.Update(messages.OpenLogoutDialogMsg{Provider: "chatgpt"})
		runLogoutAppStep(m, openCmd)
		require.True(t, m.dialogMgr.HasDialog(dialog.IsLogoutDialog))

		// Duplicate /logout is a no-op.
		_, dupCmd := m.Update(messages.OpenLogoutDialogMsg{Provider: "chatgpt"})
		assert.Nil(t, dupCmd)

		// /login while /logout is open is rejected cleanly.
		_, loginCmd := m.Update(messages.OpenLoginDialogMsg{Provider: "chatgpt"})
		require.NotNil(t, loginCmd)
		var notif string
		for _, msg := range collectMsgs(loginCmd) {
			if n, ok := msg.(notification.ShowMsg); ok {
				notif = n.Text
			}
		}
		assert.Contains(t, notif, "/logout")
		assert.False(t, m.dialogMgr.HasDialog(dialog.IsLoginDialog))
	})

	t.Run("queued login and logout opens enforce mutual exclusion at insertion", func(t *testing.T) {
		t.Parallel()
		m, _, _ := newLoginTestModel(t, nil)
		flow := &fakeTUILoginFlow{
			authURL: "https://auth.openai.com/oauth/authorize?state=queued",
			waitCh: make(chan struct {
				outcome dialog.LoginOutcome
				err     error
			}, 1),
		}
		m.loginProvidersFn = func() []dialog.LoginProvider {
			return []dialog.LoginProvider{{
				ID:     "chatgpt",
				Name:   "ChatGPT",
				Status: func() dialog.LoginStatus { return dialog.LoginStatus{SignedIn: true, HasStoredFile: true} },
				Start:  func(context.Context) (dialog.LoginFlow, error) { return flow, nil },
				Logout: func(context.Context, any) (bool, error) { return true, nil },
			}}
		}

		// Queue both opens before either OpenDialogMsg is delivered.
		_, loginOpenCmd := m.Update(messages.OpenLoginDialogMsg{Provider: "chatgpt"})
		_, logoutOpenCmd := m.Update(startupCommandMsg{sessionID: m.application.Session().ID, command: messages.OpenLogoutDialogMsg{Provider: "chatgpt"}, prompts: []string{"task"}})
		require.NotNil(t, loginOpenCmd)
		require.NotNil(t, logoutOpenCmd)

		// Deliver login open first -> opens login dialog.
		for _, msg := range drainNonTick(loginOpenCmd) {
			_, _ = m.Update(msg)
		}
		require.True(t, m.dialogMgr.HasDialog(dialog.IsLoginDialog))

		// Deliver already-queued logout OpenDialogMsg -> must be rejected cleanly.
		var notif strings.Builder
		for _, msg := range drainLogoutNonTick(logoutOpenCmd) {
			_, cmd := m.Update(msg)
			for _, sub := range collectMsgs(cmd) {
				if n, ok := sub.(notification.ShowMsg); ok {
					notif.WriteString(n.Text)
				}
			}
		}
		assert.False(t, m.dialogMgr.HasDialog(dialog.IsLogoutDialog))
		assert.Contains(t, notif.String(), "/login")
		assert.Contains(t, notif.String(), "Skipped 1 queued startup")

		// Also verify reverse order (logout queued first, then login).
		m2, _, _ := newLoginTestModel(t, nil)
		m2.loginProvidersFn = m.loginProvidersFn
		_, logoutOpenCmd2 := m2.Update(messages.OpenLogoutDialogMsg{Provider: "chatgpt"})
		_, loginOpenCmd2 := m2.Update(startupCommandMsg{sessionID: m2.application.Session().ID, command: messages.OpenLoginDialogMsg{Provider: "chatgpt"}, prompts: []string{"one", "two"}})
		runLogoutAppStep(m2, logoutOpenCmd2)
		require.True(t, m2.dialogMgr.HasDialog(dialog.IsLogoutDialog))

		var notif2 strings.Builder
		for _, msg := range drainNonTick(loginOpenCmd2) {
			_, cmd := m2.Update(msg)
			for _, sub := range collectMsgs(cmd) {
				if n, ok := sub.(notification.ShowMsg); ok {
					notif2.WriteString(n.Text)
				}
			}
		}
		assert.False(t, m2.dialogMgr.HasDialog(dialog.IsLoginDialog))
		assert.Contains(t, notif2.String(), "/logout")
		assert.Contains(t, notif2.String(), "Skipped 2 queued startup")
	})
}

func TestLogoutCommand_RemovesRealCredentialsAndKeepsSecretsOutOfUIHistoryAndLogs(t *testing.T) {
	const (
		secretAccess  = "eyJhbGciOiJub25lIn0.SECRET_ACCESS_PAYLOAD_XYZ.sig"
		secretRefresh = "rt_super_secret_refresh_999"
	)

	path := filepath.Join(t.TempDir(), "chatgpt-auth.json")
	restorePath := chatgpt.SetCredentialsPathForTests(path)
	t.Cleanup(restorePath)
	t.Setenv(chatgpt.TokenEnvVar, "env-secret-token-777")

	rawCreds, err := json.Marshal(&chatgpt.Credentials{
		AccessToken:  secretAccess,
		RefreshToken: secretRefresh,
		IDToken:      makeFakeJWT(t, "user@example.com", "acc_1", "plus"),
		AccountID:    "acc_1",
		Email:        "user@example.com",
		Plan:         "plus",
		ExpiresAt:    time.Now().Add(time.Hour),
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, rawCreds, 0o600))

	logRec := &recordingLogHandler{}
	prevLogger := slog.Default()
	slog.SetDefault(slog.New(logRec))
	t.Cleanup(func() { slog.SetDefault(prevLogger) })

	m, sess, _ := newLoginTestModel(t, nil)
	m.application.TrackCurrentAgentModel("chatgpt/gpt-5.6")

	// Open /logout chatgpt (triggers async status load via Init).
	_, openCmd := m.Update(messages.OpenLogoutDialogMsg{Provider: "chatgpt"})
	runLogoutAppStep(m, openCmd)
	require.True(t, m.dialogMgr.HasDialog(dialog.IsLogoutDialog))

	confirmView := ansi.Strip(m.View().Content)
	assert.Contains(t, confirmView, "user@example.com (plus)")
	assert.Contains(t, confirmView, "CHATGPT_OAUTH_TOKEN")
	assert.Contains(t, confirmView, "Current ChatGPT model")
	assert.NotContains(t, confirmView, secretAccess)
	assert.NotContains(t, confirmView, secretRefresh)
	assert.NotContains(t, confirmView, "env-secret-token-777")

	// Credentials must still exist before explicit y confirmation.
	_, statErr := os.Stat(path)
	require.NoError(t, statErr)

	// Confirm with y.
	_, confirmCmd := m.Update(tea.KeyPressMsg{Code: 'y', Text: "y"})
	require.NotNil(t, confirmCmd)
	runLogoutAppStep(m, confirmCmd)

	// File is now removed.
	_, statErr = os.Stat(path)
	require.ErrorIs(t, statErr, os.ErrNotExist)
	assert.False(t, chatgpt.LoggedIn())

	successView := ansi.Strip(m.View().Content)
	assert.Contains(t, successView, "Signed out of ChatGPT locally")
	assert.Contains(t, successView, "CHATGPT_OAUTH_TOKEN")
	assert.NotContains(t, successView, secretAccess)
	assert.NotContains(t, successView, secretRefresh)
	assert.NotContains(t, successView, "env-secret-token-777")

	// Close with Enter.
	_, closeCmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	runLogoutAppStep(m, closeCmd)
	assert.False(t, m.dialogMgr.HasDialog(dialog.IsLogoutDialog))

	// Nothing leaked into session history or logs.
	assert.Empty(t, sess.Messages)
	assert.NotContains(t, logRec.text(), secretAccess)
	assert.NotContains(t, logRec.text(), secretRefresh)
	assert.NotContains(t, logRec.text(), "env-secret-token-777")
}

func TestLogoutCommand_StaleConfirmationProtectsReplacementAccountEndToEnd(t *testing.T) {
	path := filepath.Join(t.TempDir(), "chatgpt-auth.json")
	restorePath := chatgpt.SetCredentialsPathForTests(path)
	t.Cleanup(restorePath)

	writeCreds := func(accountID, email, token string) {
		raw, err := json.Marshal(&chatgpt.Credentials{
			AccessToken: token,
			AccountID:   accountID,
			Email:       email,
			Plan:        "plus",
			ExpiresAt:   time.Now().Add(time.Hour),
		})
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(path, raw, 0o600))
	}

	writeCreds("acc_A", "alice@example.com", "access-A")

	m, _, _ := newLoginTestModel(t, nil)
	_, openCmd := m.Update(messages.OpenLogoutDialogMsg{Provider: "chatgpt"})
	runLogoutAppStep(m, openCmd)
	require.True(t, m.dialogMgr.HasDialog(dialog.IsLogoutDialog))
	assert.Contains(t, ansi.Strip(m.View().Content), "alice@example.com (plus)")

	// Another process signs in as Account B before the user confirms.
	writeCreds("acc_B", "bob@example.com", "access-B")

	_, confirmCmd := m.Update(tea.KeyPressMsg{Code: 'y', Text: "y"})
	require.NotNil(t, confirmCmd)
	runLogoutAppStep(m, confirmCmd)

	// Account B must remain intact, and the dialog reloads with Account B.
	stored, err := chatgpt.Load()
	require.NoError(t, err)
	assert.Equal(t, "bob@example.com", stored.Email)
	assert.Contains(t, ansi.Strip(m.View().Content), "bob@example.com (plus)")
	assert.Contains(t, ansi.Strip(m.View().Content), "Stored credentials changed")
}

func TestLogoutCommand_UnreadableEntryShortCircuitsEndToEnd(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink test requires elevated privileges on Windows")
	}

	path := filepath.Join(t.TempDir(), "chatgpt-auth.json")
	restorePath := chatgpt.SetCredentialsPathForTests(path)
	t.Cleanup(restorePath)

	require.NoError(t, os.Symlink(filepath.Join(t.TempDir(), "missing"), path))

	m, _, _ := newLoginTestModel(t, nil)
	_, openCmd := m.Update(messages.OpenLogoutDialogMsg{Provider: "chatgpt"})
	runLogoutAppStep(m, openCmd)
	require.True(t, m.dialogMgr.HasDialog(dialog.IsLogoutDialog))

	view := ansi.Strip(m.View().Content)
	assert.Contains(t, view, "unreadable, a directory, or a symlink")
	assert.Contains(t, view, "Inspect and remove it manually:")
	// Join modal interior lines without wrapping breaks so long paths that wrap
	// across hyphens (e.g. ".../chatgpt-\nauth.json" on Linux /tmp) still match.
	var modalCompact strings.Builder
	for line := range strings.SplitSeq(view, "\n") {
		if _, after, ok := strings.Cut(line, "│"); ok {
			if inner, _, ok := strings.Cut(after, "│"); ok {
				modalCompact.WriteString(strings.TrimSpace(inner))
			}
		}
	}
	assert.Contains(t, modalCompact.String(), filepath.Base(path))

	// Pressing y must not remove the symlink.
	_, _ = m.Update(tea.KeyPressMsg{Code: 'y', Text: "y"})
	assert.True(t, chatgpt.HasCredentialsFile())
}

func TestLogoutCommand_HiddenPanePurgesCachedLogoutFrameAfterDismissal(t *testing.T) {
	t.Parallel()

	const accountEmail = "private.account@example.com"

	m, _, _ := newLoginTestModel(t, nil)
	m.loginProvidersFn = func() []dialog.LoginProvider {
		return []dialog.LoginProvider{{
			ID:   "chatgpt",
			Name: "ChatGPT",
			Status: func() dialog.LoginStatus {
				return dialog.LoginStatus{
					SignedIn:      true,
					HasStoredFile: true,
					AccountLabel:  accountEmail + " (plus)",
				}
			},
			Logout: func(context.Context, any) (bool, error) { return true, nil },
		}}
	}

	_, openCmd := m.Update(messages.OpenLogoutDialogMsg{Provider: "chatgpt"})
	runLogoutAppStep(m, openCmd)
	require.True(t, m.dialogMgr.HasDialog(dialog.IsLogoutDialog))

	assert.Contains(t, ansi.Strip(m.View().Content), accountEmail)
	assert.True(t, m.viewCacheSensitive)

	// Simulate hidden pane while dismissing /logout: cached frame must be purged.
	m.paneHidden = true
	_, escCmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEsc})
	runLogoutAppStep(m, escCmd)
	assert.False(t, m.dialogMgr.HasDialog(dialog.IsLogoutDialog))

	view := m.View()
	assert.NotContains(t, ansi.Strip(view.Content), accountEmail)
	assert.False(t, m.viewCacheSensitive)
}

func TestLogoutCommand_ShutdownCancelsInFlightLogout(t *testing.T) {
	t.Parallel()

	m, _, _ := newLoginTestModel(t, nil)
	started := make(chan struct{})
	canceled := make(chan struct{})
	m.loginProvidersFn = func() []dialog.LoginProvider {
		return []dialog.LoginProvider{{
			ID:     "chatgpt",
			Name:   "ChatGPT",
			Status: func() dialog.LoginStatus { return dialog.LoginStatus{SignedIn: true, HasStoredFile: true} },
			Logout: func(ctx context.Context, _ any) (bool, error) {
				close(started)
				<-ctx.Done()
				close(canceled)
				return false, ctx.Err()
			},
		}}
	}

	_, openCmd := m.Update(messages.OpenLogoutDialogMsg{Provider: "chatgpt"})
	runLogoutAppStep(m, openCmd)
	require.True(t, m.dialogMgr.HasDialog(dialog.IsLogoutDialog))

	_, confirmCmd := m.Update(tea.KeyPressMsg{Code: 'y', Text: "y"})
	require.NotNil(t, confirmCmd)
	go func() {
		_ = drainLogoutNonTick(confirmCmd)
	}()

	<-started

	// Managed shutdown must cancel the in-flight logout context immediately.
	m.cleanupAll()

	select {
	case <-canceled:
	case <-time.After(2 * time.Second):
		t.Fatal("shutdown did not cancel in-flight /logout")
	}
}

func TestStartupLogoutRejectsAttachments(t *testing.T) {
	t.Parallel()
	store := session.NewInMemorySessionStore()
	sess := session.New()
	a := app.New(t.Context(), storeRuntime{store: store}, sess,
		app.WithFirstMessage("/logout chatgpt"),
		app.WithQueuedMessages([]string{"describe the attachment"}),
		app.WithFirstMessageAttachment(filepath.Join(t.TempDir(), "missing.txt")),
	)
	m := New(t.Context(), nil, a, t.TempDir(), func() {}).(*appModel)
	msgs := collectMsgs(m.resolveStartupCommand(a.StartupInput()))
	require.Len(t, msgs, 1)
	require.IsType(t, notification.ShowMsg{}, msgs[0])
	assert.Contains(t, msgs[0].(notification.ShowMsg).Text, "--attach")
	assert.Contains(t, msgs[0].(notification.ShowMsg).Text, "Skipped 1 queued startup")
	assert.Zero(t, m.activeTab.chatPage.QueueLength())
	assert.Empty(t, sess.Messages)
}

func TestStartupLogoutOverrideResumesQueuedPrompts(t *testing.T) {
	t.Parallel()

	override := commands.Item{
		SlashCommand: "/logout",
		Immediate:    true,
		Execute: func(arg string) tea.Cmd {
			return func() tea.Msg { return messages.RestorePendingMessagesMsg{Content: arg} }
		},
	}
	m, sess, _ := newLoginTestModel(t, nil, WithCommandBuilder(func(context.Context, tea.Model) []commands.Category {
		return []commands.Category{{Commands: []commands.Item{override}}}
	}))
	prompts := []string{"next task", "last task"}
	start := m.resolveStartupCommand("/logout custom", "", prompts)
	require.NotNil(t, start)
	_, cmd := m.Update(start())
	result := collectMsgs(cmd)
	require.Len(t, result, 2)
	_, _ = m.Update(result[0])
	assert.Equal(t, "custom", m.activeTab.editor.Value())
	assert.Equal(t, messages.StartupPromptsMsg{SessionID: sess.ID, Prompts: prompts}, result[1])
}

func TestStartupLogoutWaitsForEarlierTurns(t *testing.T) {
	t.Parallel()
	m, sess, _ := newLoginTestModel(t, nil)
	_, _ = m.Update(&agentruntime.StreamStartedEvent{SessionID: sess.ID})
	_, _ = m.Update(&agentruntime.StreamStartedEvent{SessionID: "child"})
	pending := messages.StartupPromptsMsg{SessionID: sess.ID, Prompts: []string{"/logout"}}
	_, cmd := m.Update(pending)
	require.Nil(t, cmd)
	_, child := m.Update(&agentruntime.StreamStoppedEvent{SessionID: "child"})
	assert.NotContains(t, collectMsgs(child), pending)
	assert.Equal(t, 1, m.activeTab.chatPage.QueueLength())
	_, done := m.Update(&agentruntime.StreamStoppedEvent{SessionID: sess.ID})
	require.Contains(t, collectMsgs(done), pending)
	_, logout := m.Update(pending)
	require.Equal(t, []tea.Msg{startupCommandMsg{sessionID: sess.ID, command: messages.OpenLogoutDialogMsg{}, prompts: pending.Prompts[1:]}}, collectMsgs(logout))
	assert.Zero(t, m.activeTab.chatPage.QueueLength())
}

func finishStartupLogout(m *appModel, cmd tea.Cmd) []tea.Msg {
	var out []tea.Msg
	for _, msg := range drainLogoutNonTick(cmd) {
		switch msg.(type) {
		case dialog.CloseLogoutDialogMsg, messages.StartupPromptsMsg, notification.ShowMsg:
			out = append(out, msg)
		default:
			_, closed := m.Update(msg)
			out = append(out, drainLogoutNonTick(closed)...)
		}
	}
	return out
}

func TestStartupLogoutWaitsForQueuedLogin(t *testing.T) {
	t.Parallel()
	for _, cancel := range []bool{false, true} {
		t.Run(fmt.Sprintf("cancel=%t", cancel), func(t *testing.T) {
			t.Parallel()
			m, sess, _ := newLoginTestModel(t, nil)
			flow := &fakeTUILoginFlow{authURL: "https://auth.openai.com/oauth/authorize", waitCh: make(chan struct {
				outcome dialog.LoginOutcome
				err     error
			})}
			m.loginProvidersFn = func() []dialog.LoginProvider {
				return []dialog.LoginProvider{{
					ID: "chatgpt", Name: "ChatGPT",
					Status: func() dialog.LoginStatus { return dialog.LoginStatus{} },
					Logout: func(context.Context, any) (bool, error) { return false, nil },
					Start:  func(context.Context) (dialog.LoginFlow, error) { return flow, nil },
				}}
			}
			start := m.resolveStartupCommand("/logout", "", []string{"/login chatgpt", "task"})
			_, open := m.Update(start())
			runLogoutAppStep(m, open)
			_, closeLogout := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
			var next []tea.Msg
			for _, msg := range finishStartupLogout(m, closeLogout) {
				_, cmd := m.Update(msg)
				if _, ok := msg.(messages.StartupPromptsMsg); ok {
					next = append(next, collectMsgs(cmd)...)
				}
			}
			require.Equal(t, []tea.Msg{startupCommandMsg{
				sessionID: sess.ID,
				command:   messages.OpenLoginDialogMsg{Provider: "chatgpt"}, prompts: []string{"task"},
			}}, next)
			_, openLogin := m.Update(next[0])
			for _, msg := range drainNonTick(openLogin) {
				_, startLogin := m.Update(msg)
				for _, started := range drainNonTick(startLogin) {
					_, wait := m.Update(started)
					if !cancel {
						close(flow.waitCh)
						for _, finished := range drainNonTick(wait) {
							_, _ = m.Update(finished)
						}
					}
				}
			}
			require.Empty(t, sess.Messages)
			key := tea.KeyEnter
			if cancel {
				key = tea.KeyEsc
			}
			_, closeLogin := m.Update(tea.KeyPressMsg{Code: key})
			var prompts []string
			for _, msg := range drainNonTick(closeLogin) {
				if prompt, ok := msg.(messages.StartupPromptsMsg); ok {
					prompts = append(prompts, prompt.Prompts...)
				}
			}
			if cancel {
				assert.Empty(t, prompts)
			} else {
				assert.Equal(t, []string{"task"}, prompts)
			}
		})
	}
}

func TestStartupLogoutOnlyReleasesQueuedPromptsAfterSuccess(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name          string
		err           error
		pending       bool
		cancel        bool
		disabled      bool
		empty         bool
		unreadable    bool
		replaced      bool
		reloadPending bool
		escape        bool
	}{
		{name: "success"},
		{name: "pending", pending: true},
		{name: "cancelled", cancel: true},
		{name: "failed", err: errors.New("sign-out failed")},
		{name: "unavailable", disabled: true},
		{name: "already signed out", empty: true},
		{name: "already signed out, Esc", empty: true, escape: true},
		{name: "unreadable store, Esc", unreadable: true, escape: true},
		{name: "unreadable store", unreadable: true},
		{name: "replacement login", replaced: true},
		{name: "status still loading", reloadPending: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			store := session.NewInMemorySessionStore()
			sess := session.New()
			a := app.New(t.Context(), storeRuntime{store: store}, sess,
				app.WithFirstMessage("/logout chatgpt"), app.WithQueuedMessages([]string{"next task"}))
			m := New(t.Context(), nil, a, t.TempDir(), func() {}).(*appModel)
			if tc.disabled {
				WithDisabledCommands([]string{"/logout"})(m)
			}
			_, _ = m.Update(tea.WindowSizeMsg{Width: 120, Height: 40})
			status := dialog.LoginStatus{SignedIn: !tc.empty && !tc.unreadable, Unreadable: tc.unreadable}
			m.loginProvidersFn = func() []dialog.LoginProvider {
				return []dialog.LoginProvider{{
					ID: "chatgpt", Name: "ChatGPT",
					Status: func() dialog.LoginStatus { return status },
					Logout: func(context.Context, any) (bool, error) {
						if tc.err != nil {
							return false, tc.err
						}
						status.SignedIn = tc.replaced
						return true, nil
					},
				}}
			}

			initial := collectMsgs(m.resolveStartupCommand(a.StartupInput()))
			if tc.disabled {
				require.Len(t, initial, 2)
				assert.Equal(t, messages.StartupPromptsMsg{SessionID: sess.ID}, initial[1])
				assert.Contains(t, initial[0].(notification.ShowMsg).Text, "Skipped 1 queued startup")
				return
			}
			require.Len(t, initial, 1)
			require.IsType(t, startupCommandMsg{}, initial[0])
			_, openCmd := m.Update(initial[0])
			runLogoutAppStep(m, openCmd)
			assert.Empty(t, sess.Messages)

			if !tc.cancel && !tc.empty && !tc.unreadable {
				_, removeCmd := m.Update(tea.KeyPressMsg{Code: 'y', Text: "y"})
				require.NotNil(t, removeCmd)
				switch {
				case tc.pending:
					_, waitingCmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
					assert.Nil(t, waitingCmd)
					assert.Empty(t, sess.Messages)
					return
				case tc.reloadPending:
					for _, msg := range drainLogoutNonTick(removeCmd) {
						_, reload := m.Update(msg)
						_, premature := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
						require.Nil(t, premature)
						require.True(t, m.dialogMgr.HasDialog(dialog.IsLogoutDialog))
						runLogoutAppStep(m, reload)
					}
				default:
					runLogoutAppStep(m, removeCmd)
				}
			}
			key := tea.KeyEnter
			if tc.cancel || tc.err != nil || tc.escape || tc.replaced {
				key = tea.KeyEscape
			}
			_, closeCmd := m.Update(tea.KeyPressMsg{Code: key})
			var prompts []messages.StartupPromptsMsg
			var discarded bool
			for _, msg := range finishStartupLogout(m, closeCmd) {
				switch msg := msg.(type) {
				case messages.StartupPromptsMsg:
					prompts = append(prompts, msg)
				case notification.ShowMsg:
					discarded = strings.Contains(msg.Text, "Skipped 1 queued startup")
				}
			}
			if tc.cancel || tc.err != nil || tc.unreadable || tc.replaced {
				assert.Equal(t, []messages.StartupPromptsMsg{{SessionID: sess.ID}}, prompts)
				assert.True(t, discarded)
			} else {
				assert.Equal(t, []messages.StartupPromptsMsg{{SessionID: sess.ID, Prompts: []string{"next task"}}}, prompts)
				assert.False(t, discarded)
			}
		})
	}
}

func TestStartupLogoutResumesEditorOnDiscard(t *testing.T) {
	t.Parallel()
	checkStartupAuthResumesEditor(t, "/logout")
}

func TestStartupLogoutOverrideOrder(t *testing.T) {
	t.Parallel()
	checkStartupOverride(t, "/logout")
}
