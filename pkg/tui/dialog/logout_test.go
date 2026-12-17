package dialog

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	messagecomponents "github.com/docker/docker-agent/pkg/tui/components/messages"
	"github.com/docker/docker-agent/pkg/tui/components/notification"
	"github.com/docker/docker-agent/pkg/tui/dialog/internal/testutil"
)

func chatgptLogoutTestProvider(status *LoginStatus, logout func(context.Context, any) (bool, error)) LoginProvider {
	p := chatgptTestProvider(status, nil)
	p.Logout = logout
	return p
}

func runNonTickLogoutCmds(cmd tea.Cmd) []tea.Msg {
	var out []tea.Msg
	for _, m := range collectMsgs(cmd) {
		if _, isTick := m.(logoutTickMsg); isTick {
			continue
		}
		out = append(out, m)
	}
	return out
}

func initLogoutDialog(d *logoutDialog) {
	for _, msg := range runNonTickLogoutCmds(d.Init()) {
		_, _ = d.Update(msg)
	}
}

func TestLogoutDialog_ConfirmViewShowsAllRequiredWarningsAndNeverAutoRemoves(t *testing.T) {
	t.Parallel()

	var calls atomic.Int32
	status := LoginStatus{
		SignedIn:                true,
		HasStoredFile:           true,
		AccountLabel:            "alice@example.com (plus)",
		ActiveModelUsesProvider: true,
	}
	d := NewLogoutDialog(t.Context(), chatgptLogoutTestProvider(&status, func(context.Context, any) (bool, error) {
		calls.Add(1)
		return true, nil
	})).(*logoutDialog)
	d.SetSize(100, 40)

	// Init loads status asynchronously and must never remove credentials automatically.
	initLogoutDialog(d)
	assert.Equal(t, logoutStepConfirm, d.step)
	assert.False(t, d.statusLoading)
	assert.Zero(t, calls.Load())

	// Pressing Enter on the confirm step must NOT confirm destructive removal.
	_, cmd := d.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	assert.Nil(t, cmd)
	assert.Equal(t, logoutStepConfirm, d.step)
	assert.Zero(t, calls.Load())

	view := normalizeDialogView(d.View())
	assert.Contains(t, view, "Sign Out — ChatGPT")
	assert.Contains(t, view, "Signed in as alice@example.com (plus)")
	assert.Contains(t, view, "all tabs and Docker Agent sessions")
	assert.Contains(t, view, "Local only")
	assert.Contains(t, view, "server tokens stay active")
	assert.Contains(t, view, "CHATGPT_OAUTH_TOKEN")
	assert.Contains(t, view, "token_key")
	assert.Contains(t, view, "Current ChatGPT model")
	assert.Contains(t, view, "requests relying on stored credentials may fail")
	assert.Contains(t, view, "Remove local ChatGPT credentials?")

	// Pressing n cancels cleanly without calling Logout.
	_, cmd = d.Update(tea.KeyPressMsg{Code: 'n', Text: "n"})
	msgs := runNonTickLogoutCmds(cmd)
	require.Len(t, msgs, 1)
	closeMsg, ok := msgs[0].(CloseLogoutDialogMsg)
	require.True(t, ok)
	assert.Equal(t, Dialog(d), closeMsg.Owner)
	assert.Zero(t, calls.Load())
}

func TestLogoutDialog_ConfirmAndSuccessWithEnvOverrideAndActiveModel(t *testing.T) {
	t.Parallel()

	status := LoginStatus{
		SignedIn:                true,
		HasStoredFile:           true,
		EnvOverrideActive:       true,
		ActiveModelUsesProvider: true,
	}
	d := NewLogoutDialog(t.Context(), chatgptLogoutTestProvider(&status, func(context.Context, any) (bool, error) {
		status.SignedIn = false
		status.HasStoredFile = false
		return true, nil
	})).(*logoutDialog)
	d.SetSize(100, 40)
	initLogoutDialog(d)

	view := normalizeDialogView(d.View())
	assert.Contains(t, strings.ToLower(view), "explicit token (chatgpt_oauth_token or token_key)")
	assert.Contains(t, view, "remains configured")
	assert.Contains(t, view, "requests relying on stored credentials may fail")

	_, confirmCmd := d.Update(tea.KeyPressMsg{Code: 'y', Text: "y"})
	for _, msg := range runNonTickLogoutCmds(confirmCmd) {
		_, postCmd := d.Update(msg)
		for _, postMsg := range runNonTickLogoutCmds(postCmd) {
			_, _ = d.Update(postMsg)
		}
	}
	successView := normalizeDialogView(d.View())
	assert.Contains(t, successView, "explicit token (CHATGPT_OAUTH_TOKEN or token_key)")
	assert.Contains(t, successView, "requests relying on stored credentials may fail")
}

func TestLogoutDialog_AsyncStatusLoadDoesNotBlockConstructor(t *testing.T) {
	t.Parallel()

	started := make(chan struct{})
	release := make(chan struct{})
	var statusCalls atomic.Int32
	var logoutCalls atomic.Int32

	p := LoginProvider{
		ID:   "chatgpt",
		Name: "ChatGPT",
		Status: func() LoginStatus {
			statusCalls.Add(1)
			close(started)
			<-release
			return LoginStatus{SignedIn: true, HasStoredFile: true}
		},
		Logout: func(context.Context, any) (bool, error) {
			logoutCalls.Add(1)
			return true, nil
		},
	}

	// Constructor must not invoke Status synchronously on the UI goroutine.
	d := NewLogoutDialog(t.Context(), p).(*logoutDialog)
	d.SetSize(100, 40)
	assert.Zero(t, statusCalls.Load())
	assert.True(t, d.statusLoading)
	assert.Contains(t, normalizeDialogView(d.View()), "Checking local ChatGPT credentials")

	// Pressing y while status is loading must not trigger Logout.
	_, yCmd := d.Update(tea.KeyPressMsg{Code: 'y', Text: "y"})
	assert.Nil(t, yCmd)
	assert.Zero(t, logoutCalls.Load())

	initCmd := d.Init()
	require.NotNil(t, initCmd)
	done := make(chan []tea.Msg, 1)
	go func() {
		done <- runNonTickLogoutCmds(initCmd)
	}()

	<-started

	// Pressing Esc while status is loading closes cleanly without blocking.
	_, escCmd := d.Update(tea.KeyPressMsg{Code: tea.KeyEsc})
	msgs := runNonTickLogoutCmds(escCmd)
	require.Len(t, msgs, 1)
	_, ok := msgs[0].(CloseLogoutDialogMsg)
	assert.True(t, ok)

	close(release)
	<-done
}

func TestLogoutDialog_BoundedHeightAndScrollingAcrossTerminalSizes(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name           string
		width          int
		height         int
		expectScroll   bool
		expectTooSmall bool
	}{
		{name: "standard 80x24 fits without scrolling", width: 80, height: 24, expectScroll: false},
		{name: "compact 70x16 scrolls while keeping prompt visible", width: 70, height: 16, expectScroll: true},
		{name: "compact 60x16 scrolls while keeping prompt visible", width: 60, height: 16, expectScroll: true},
		{name: "too short 70x8 refuses blind confirmation", width: 70, height: 8, expectTooSmall: true},
		{name: "70x7 uses a one-line fallback", width: 70, height: 7, expectTooSmall: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var calls atomic.Int32
			status := LoginStatus{
				SignedIn:                true,
				HasStoredFile:           true,
				AccountLabel:            "alice@example.com (plus)",
				ActiveModelUsesProvider: true,
			}
			d := NewLogoutDialog(t.Context(), chatgptLogoutTestProvider(&status, func(context.Context, any) (bool, error) {
				calls.Add(1)
				return true, nil
			})).(*logoutDialog)
			_, _ = d.Update(tea.WindowSizeMsg{Width: tc.width, Height: tc.height})
			initLogoutDialog(d)

			rendered := d.View()
			assert.LessOrEqual(t, lipgloss.Height(rendered), tc.height, "dialog must stay within terminal height")
			norm := normalizeDialogView(rendered)

			if tc.expectTooSmall {
				assert.Contains(t, norm, "Terminal too small")
				_, cmd := d.Update(tea.KeyPressMsg{Code: 'y', Text: "y"})
				assert.Nil(t, cmd)
				assert.Zero(t, calls.Load())
				return
			}

			assert.Contains(t, norm, "Stop older Docker Agent processes")
			assert.Contains(t, norm, "Remove local ChatGPT credentials?")
			assert.Contains(t, norm, "remove")
			assert.Contains(t, norm, "cancel")
			assert.Equal(t, tc.expectScroll, d.scrollview.NeedsScrollbar())

			if tc.expectScroll {
				assert.Contains(t, norm, "scroll")
				before := d.scrollview.ScrollOffset()
				_, _ = d.Update(tea.KeyPressMsg{Code: tea.KeyDown})
				assert.Greater(t, d.scrollview.ScrollOffset(), before)
			}

			_, confirmCmd := d.Update(tea.KeyPressMsg{Code: 'y', Text: "y"})
			require.NotNil(t, confirmCmd)
			for _, msg := range runNonTickLogoutCmds(confirmCmd) {
				_, _ = d.Update(msg)
			}
			assert.Equal(t, int32(1), calls.Load())
			assert.Equal(t, logoutStepSuccess, d.step)
		})
	}
}

func TestLogoutDialog_CompactControls(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name       string
		step       logoutStep
		loading    bool
		cancelling bool
		want       string
	}{
		{"checking", logoutStepConfirm, true, false, "cancel"},
		{"signed out", logoutStepConfirm, false, false, "close"},
		{"removing", logoutStepRemoving, false, false, "cancel"},
		{"cancelling", logoutStepRemoving, false, true, "force close"},
		{"success", logoutStepSuccess, false, false, "close"},
		{"failed", logoutStepError, false, false, "retry"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d := NewLogoutDialog(t.Context(), LoginProvider{Name: "ChatGPT"}).(*logoutDialog)
			d.step, d.statusLoading, d.cancelling = tc.step, tc.loading, tc.cancelling
			for _, size := range [][2]int{{70, 6}, {18, 30}, {12, 1}} {
				d.SetSize(size[0], size[1])
				rendered := d.View()
				row, col := d.Position()
				assert.LessOrEqual(t, row+lipgloss.Height(rendered), size[1])
				assert.LessOrEqual(t, col+lipgloss.Width(rendered), size[0])
				view := normalizeDialogView(rendered)
				assert.Contains(t, view, "Esc")
				if size[0] == 70 {
					assert.Contains(t, view, tc.want)
				}
			}
		})
	}
}

func TestLogoutDialog_CopiesUnreadablePathWithoutDisplayWrapping(t *testing.T) {
	var copied string
	t.Cleanup(messagecomponents.SetClipboardWriterForTest(func(s string) error {
		copied = s
		return nil
	}))
	path := "/tmp/my config/" + strings.Repeat("資料", 18) + "/chatgpt-auth.json"
	status := LoginStatus{Unreadable: true, CredentialsPath: path}
	d := NewLogoutDialog(t.Context(), chatgptLogoutTestProvider(&status, nil)).(*logoutDialog)
	t.Cleanup(d.Close)
	d.SetSize(60, 30)
	initLogoutDialog(d)

	view := ansi.Strip(d.View())
	assert.Contains(t, view, "copy path")
	assert.Contains(t, view, "/tmp/my config/")
	assert.Equal(t, strings.Count(path, "資"), strings.Count(view, "資"))
	assert.Equal(t, strings.Count(path, "料"), strings.Count(view, "料"))
	_, cmd := d.Update(tea.KeyPressMsg{Code: 'c', Text: "c"})
	require.NotNil(t, cmd)
	assert.Contains(t, testutil.CollectMsgs(cmd), tea.SetClipboard(path)())
	assert.Equal(t, path, copied)
	assert.False(t, d.closed)
}

func TestLogoutDialog_UnreadableEntryShortCircuitsToManualHint(t *testing.T) {
	t.Parallel()

	var calls atomic.Int32
	status := LoginStatus{
		HasStoredFile:   true,
		Unreadable:      true,
		CredentialsPath: "/tmp/cagent/chatgpt-auth.json",
	}
	d := NewLogoutDialog(t.Context(), chatgptLogoutTestProvider(&status, func(context.Context, any) (bool, error) {
		calls.Add(1)
		return true, nil
	})).(*logoutDialog)
	d.SetSize(100, 40)
	initLogoutDialog(d)

	view := normalizeDialogView(d.View())
	assert.Contains(t, view, "unreadable, a directory, or a symlink")
	assert.Contains(t, view, "will not remove an entry whose contents cannot be read and verified")
	assert.Contains(t, view, "/tmp/cagent/chatgpt-auth.json")
	assert.NotContains(t, view, "Remove local ChatGPT credentials?")

	// Pressing y must be ignored; never prompts or attempts removal.
	_, yCmd := d.Update(tea.KeyPressMsg{Code: 'y', Text: "y"})
	assert.Nil(t, yCmd)
	assert.Zero(t, calls.Load())

	// Pressing Enter closes the informational view.
	_, enterCmd := d.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	msgs := runNonTickLogoutCmds(enterCmd)
	require.Len(t, msgs, 1)
	_, ok := msgs[0].(CloseLogoutDialogMsg)
	assert.True(t, ok)
}

func TestLogoutDialog_NoStoredCredentialsCannotTriggerRemoval(t *testing.T) {
	t.Parallel()

	var calls atomic.Int32
	status := LoginStatus{
		SignedIn:          false,
		HasStoredFile:     false,
		EnvOverrideActive: true,
	}
	d := NewLogoutDialog(t.Context(), chatgptLogoutTestProvider(&status, func(context.Context, any) (bool, error) {
		calls.Add(1)
		return false, nil
	})).(*logoutDialog)
	d.SetSize(100, 40)
	initLogoutDialog(d)

	view := normalizeDialogView(d.View())
	assert.Contains(t, view, "Not signed in")
	assert.Contains(t, view, "There are no stored local credentials to remove")
	assert.Contains(t, strings.ToLower(view), "explicit token (chatgpt_oauth_token or token_key)")
	assert.NotContains(t, view, "Remove local ChatGPT credentials?")

	_, cmd := d.Update(tea.KeyPressMsg{Code: 'y', Text: "y"})
	assert.Nil(t, cmd)
	assert.Zero(t, calls.Load())

	_, cmd = d.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	msgs := runNonTickLogoutCmds(cmd)
	require.Len(t, msgs, 1)
	_, ok := msgs[0].(CloseLogoutDialogMsg)
	assert.True(t, ok)
}

func TestLogoutDialog_CorruptAndIncompleteFilesAllowRemoval(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name     string
		status   LoginStatus
		contains string
	}{
		{
			name:     "corrupt credentials file",
			status:   LoginStatus{Corrupt: true, HasStoredFile: true},
			contains: "Remove corrupt local ChatGPT credentials file?",
		},
		{
			name:     "incomplete file with empty access token",
			status:   LoginStatus{HasStoredFile: true},
			contains: "Incomplete local credentials file found",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			status := tc.status
			removed := false
			d := NewLogoutDialog(t.Context(), chatgptLogoutTestProvider(&status, func(context.Context, any) (bool, error) {
				removed = true
				status.Corrupt = false
				status.HasStoredFile = false
				return true, nil
			})).(*logoutDialog)
			d.SetSize(100, 40)
			initLogoutDialog(d)

			assert.Contains(t, normalizeDialogView(d.View()), tc.contains)

			_, cmd := d.Update(tea.KeyPressMsg{Code: 'y', Text: "y"})
			require.NotNil(t, cmd)
			for _, msg := range runNonTickLogoutCmds(cmd) {
				_, postCmd := d.Update(msg)
				for _, postMsg := range runNonTickLogoutCmds(postCmd) {
					_, _ = d.Update(postMsg)
				}
			}
			assert.True(t, removed)
			assert.Equal(t, logoutStepSuccess, d.step)
			assert.Contains(t, normalizeDialogView(d.View()), "Signed out of ChatGPT locally")
		})
	}
}

func TestLogoutDialog_AsyncNonBlockingAndCancellationWhileBlocked(t *testing.T) {
	t.Parallel()

	started := make(chan struct{})
	status := LoginStatus{SignedIn: true, HasStoredFile: true, AccountLabel: "alice@example.com"}
	d := NewLogoutDialog(t.Context(), chatgptLogoutTestProvider(&status, func(ctx context.Context, _ any) (bool, error) {
		close(started)
		<-ctx.Done()
		return false, ctx.Err()
	})).(*logoutDialog)
	d.SetSize(100, 40)
	initLogoutDialog(d)

	_, cmd := d.Update(tea.KeyPressMsg{Code: 'y', Text: "y"})
	require.NotNil(t, cmd)
	assert.Equal(t, logoutStepRemoving, d.step)
	assert.Contains(t, normalizeDialogView(d.View()), "Removing local ChatGPT credentials")

	done := make(chan []tea.Msg, 1)
	go func() {
		done <- runNonTickLogoutCmds(cmd)
	}()

	<-started

	// First Esc cancels the context and transitions to cancelling state.
	_, cancelCmd := d.Update(tea.KeyPressMsg{Code: tea.KeyEsc})
	assert.Nil(t, cancelCmd)
	assert.True(t, d.cancelling)
	assert.Contains(t, normalizeDialogView(d.View()), "Cancelling sign-out")

	select {
	case msgs := <-done:
		require.Len(t, msgs, 1)
		_, finalCmd := d.Update(msgs[0])
		finalMsgs := collectMsgs(finalCmd)
		var sawClose bool
		var notif string
		for _, m := range finalMsgs {
			if _, ok := m.(CloseLogoutDialogMsg); ok {
				sawClose = true
			}
			if n, ok := m.(notification.ShowMsg); ok {
				notif = n.Text
			}
		}
		assert.True(t, sawClose)
		assert.Contains(t, notif, "sign-out cancelled")
		assert.Contains(t, notif, "not removed")
	case <-time.After(2 * time.Second):
		t.Fatal("logout command did not cancel promptly")
	}
}

func TestLogoutDialog_CancelRacingWithAlreadyCompletedRemovalReportsHonestly(t *testing.T) {
	t.Parallel()

	status := LoginStatus{SignedIn: true, HasStoredFile: true}
	d := NewLogoutDialog(t.Context(), chatgptLogoutTestProvider(&status, func(context.Context, any) (bool, error) {
		return true, nil
	})).(*logoutDialog)
	d.SetSize(100, 40)
	initLogoutDialog(d)

	_, cmd := d.Update(tea.KeyPressMsg{Code: 'y', Text: "y"})
	require.NotNil(t, cmd)
	seq := d.logoutSeq

	// User hits Esc right as removal already succeeded.
	_, _ = d.Update(tea.KeyPressMsg{Code: tea.KeyEsc})
	assert.True(t, d.cancelling)

	_, finalCmd := d.Update(logoutCompletedMsg{
		owner:   d,
		seq:     seq,
		removed: true,
		err:     nil,
	})
	finalMsgs := collectMsgs(finalCmd)
	var notif string
	for _, m := range finalMsgs {
		if n, ok := m.(notification.ShowMsg); ok {
			notif = n.Text
		}
	}
	assert.Contains(t, notif, "completed before cancellation")
	assert.Contains(t, notif, "local credentials were removed")
}

func TestLogoutDialog_RechecksBeforeResumingStartup(t *testing.T) {
	t.Parallel()

	for _, step := range []logoutStep{logoutStepConfirm, logoutStepSuccess} {
		for _, keyCode := range []rune{tea.KeyEnter, tea.KeyEsc} {
			t.Run(fmt.Sprintf("step=%d/key=%d", step, keyCode), func(t *testing.T) {
				t.Parallel()
				status := LoginStatus{}
				d := NewLogoutDialog(t.Context(), chatgptLogoutTestProvider(&status, func(context.Context, any) (bool, error) {
					t.Fatal("a replacement login needs fresh confirmation")
					return false, nil
				}), WithLogoutSuccessCommand(func() tea.Msg { return "sent" })).(*logoutDialog)
				d.SetSize(100, 40)
				d.step = step
				initLogoutDialog(d)

				status = LoginStatus{SignedIn: true, AccountLabel: "replacement", Fingerprint: "new"}
				_, check := d.Update(tea.KeyPressMsg{Code: keyCode})
				require.True(t, d.statusLoading)
				msgs := runNonTickLogoutCmds(check)
				require.Len(t, msgs, 1)
				_, next := d.Update(msgs[0])
				assert.Nil(t, next)
				assert.False(t, d.closed)
				assert.Equal(t, logoutStepConfirm, d.step)
				assert.Equal(t, "new", d.status.Fingerprint)
				assert.Contains(t, normalizeDialogView(d.View()), "replacement")
			})
		}
	}
}

func TestLogoutDialog_WaitsForStatusBeforeAcceptingEnter(t *testing.T) {
	t.Parallel()

	status := LoginStatus{}
	d := NewLogoutDialog(t.Context(), chatgptLogoutTestProvider(&status, nil),
		WithLogoutSuccessCommand(func() tea.Msg { return "sent" })).(*logoutDialog)
	SetAuthDiscardCommand(d, func() tea.Msg { return "skipped" })
	d.SetSize(100, 40)
	d.step = logoutStepSuccess
	load := d.Init()
	assert.NotContains(t, normalizeDialogView(d.View()), "Enter")
	_, premature := d.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	assert.Nil(t, premature)
	require.False(t, d.closed)
	for _, msg := range runNonTickLogoutCmds(load) {
		_, _ = d.Update(msg)
	}
	_, verify := d.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	require.True(t, d.statusLoading)
	_, cancel := d.Update(tea.KeyPressMsg{Code: tea.KeyEsc})
	assert.Contains(t, collectMsgs(cancel), "skipped")
	for _, msg := range runNonTickLogoutCmds(verify) {
		_, late := d.Update(msg)
		assert.Nil(t, late)
	}
}

func TestLogoutDialog_CancellationDiscardsPendingStartupPrompts(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		removed bool
		err     error
		force   bool
	}{
		{name: "cancelled", err: context.Canceled},
		{name: "already removed", removed: true},
		{name: "already absent"},
		{name: "failed", err: errors.New("unlink failed")},
		{name: "force close", force: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			status := LoginStatus{SignedIn: true, HasStoredFile: true}
			d := NewLogoutDialog(t.Context(), chatgptLogoutTestProvider(&status, func(context.Context, any) (bool, error) {
				return tc.removed, tc.err
			}), WithLogoutSuccessCommand(func() tea.Msg { return "sent" })).(*logoutDialog)
			SetAuthDiscardCommand(d, func() tea.Msg { return "skipped" })
			d.SetSize(100, 40)
			initLogoutDialog(d)
			_, start := d.Update(tea.KeyPressMsg{Code: 'y', Text: "y"})
			_, _ = d.Update(tea.KeyPressMsg{Code: tea.KeyEsc})
			var cmd tea.Cmd
			if tc.force {
				_, cmd = d.Update(tea.KeyPressMsg{Code: tea.KeyEsc})
			} else {
				msgs := runNonTickLogoutCmds(start)
				require.Len(t, msgs, 1)
				_, cmd = d.Update(msgs[0])
			}
			msgs := collectMsgs(cmd)
			assert.Contains(t, msgs, "skipped")
			assert.NotContains(t, msgs, "sent")
		})
	}
}

func TestLogoutDialog_SecondEscForceClosesHungRemoval(t *testing.T) {
	t.Parallel()

	status := LoginStatus{SignedIn: true, HasStoredFile: true}
	d := NewLogoutDialog(t.Context(), chatgptLogoutTestProvider(&status, func(context.Context, any) (bool, error) {
		return true, nil
	})).(*logoutDialog)
	d.SetSize(100, 40)
	initLogoutDialog(d)

	_, _ = d.Update(tea.KeyPressMsg{Code: 'y', Text: "y"})
	_, _ = d.Update(tea.KeyPressMsg{Code: tea.KeyEsc})
	assert.True(t, d.cancelling)

	_, forceCmd := d.Update(tea.KeyPressMsg{Code: tea.KeyEsc})
	msgs := collectMsgs(forceCmd)
	var sawClose bool
	var notif string
	for _, m := range msgs {
		if _, ok := m.(CloseLogoutDialogMsg); ok {
			sawClose = true
		}
		if n, ok := m.(notification.ShowMsg); ok {
			notif = n.Text
		}
	}
	assert.True(t, sawClose)
	assert.Contains(t, notif, "may still finish if already in progress")
}

func TestLogoutDialog_StaleConfirmationReloadsAndRequiresFreshConfirm(t *testing.T) {
	t.Parallel()

	status := LoginStatus{
		SignedIn:      true,
		HasStoredFile: true,
		AccountLabel:  "alice@example.com (plus)",
		Fingerprint:   "fp-alice",
	}
	var gotFingerprints []any
	d := NewLogoutDialog(t.Context(), chatgptLogoutTestProvider(&status, func(_ context.Context, expected any) (bool, error) {
		gotFingerprints = append(gotFingerprints, expected)
		if expected == "fp-alice" {
			status.AccountLabel = "bob@example.com (pro)"
			status.Fingerprint = "fp-bob"
			return false, ErrLogoutCredentialsChanged
		}
		status.SignedIn = false
		status.HasStoredFile = false
		return true, nil
	})).(*logoutDialog)
	d.SetSize(100, 40)
	initLogoutDialog(d)

	_, cmd := d.Update(tea.KeyPressMsg{Code: 'y', Text: "y"})
	for _, msg := range runNonTickLogoutCmds(cmd) {
		_, reloadCmd := d.Update(msg)
		for _, reloadMsg := range runNonTickLogoutCmds(reloadCmd) {
			_, _ = d.Update(reloadMsg)
		}
	}

	assert.Equal(t, logoutStepConfirm, d.step)
	view := normalizeDialogView(d.View())
	assert.Contains(t, view, "Stored credentials changed before sign-out")
	assert.Contains(t, view, "bob@example.com (pro)")

	_, confirmCmd := d.Update(tea.KeyPressMsg{Code: 'y', Text: "y"})
	for _, msg := range runNonTickLogoutCmds(confirmCmd) {
		_, postCmd := d.Update(msg)
		for _, postMsg := range runNonTickLogoutCmds(postCmd) {
			_, _ = d.Update(postMsg)
		}
	}
	assert.Equal(t, []any{"fp-alice", "fp-bob"}, gotFingerprints)
	assert.Equal(t, logoutStepSuccess, d.step)
}

func TestLogoutDialog_CrossProcessRacesReportedHonestly(t *testing.T) {
	t.Parallel()

	t.Run("unreadable replacement after interactive sign-out", func(t *testing.T) {
		t.Parallel()
		status := LoginStatus{SignedIn: true, HasStoredFile: true}
		d := NewLogoutDialog(t.Context(), chatgptLogoutTestProvider(&status, func(context.Context, any) (bool, error) {
			status = LoginStatus{HasStoredFile: true, Unreadable: true, CredentialsPath: "/tmp/chatgpt-auth.json"}
			return true, nil
		})).(*logoutDialog)
		d.SetSize(100, 40)
		initLogoutDialog(d)

		_, remove := d.Update(tea.KeyPressMsg{Code: 'y', Text: "y"})
		for _, msg := range runNonTickLogoutCmds(remove) {
			_, reload := d.Update(msg)
			assert.NotContains(t, normalizeDialogView(d.View()), "Signed out")
			for _, loaded := range runNonTickLogoutCmds(reload) {
				_, _ = d.Update(loaded)
			}
		}
		view := normalizeDialogView(d.View())
		assert.Contains(t, view, "Inspect and remove it manually")
		assert.Contains(t, view, status.CredentialsPath)
		assert.NotContains(t, view, "Signed out")
		_, retry := d.Update(tea.KeyPressMsg{Code: 'y', Text: "y"})
		assert.Nil(t, retry)
	})

	t.Run("credentials already removed by another process", func(t *testing.T) {
		t.Parallel()
		status := LoginStatus{SignedIn: true, HasStoredFile: true}
		d := NewLogoutDialog(t.Context(), chatgptLogoutTestProvider(&status, func(context.Context, any) (bool, error) {
			status.SignedIn = false
			status.HasStoredFile = false
			return false, nil
		})).(*logoutDialog)
		d.SetSize(100, 40)
		initLogoutDialog(d)

		_, cmd := d.Update(tea.KeyPressMsg{Code: 'y', Text: "y"})
		for _, msg := range runNonTickLogoutCmds(cmd) {
			_, postCmd := d.Update(msg)
			for _, postMsg := range runNonTickLogoutCmds(postCmd) {
				_, _ = d.Update(postMsg)
			}
		}
		assert.Equal(t, logoutStepSuccess, d.step)
		view := normalizeDialogView(d.View())
		assert.Contains(t, view, "No stored ChatGPT credentials were found")
		assert.Contains(t, view, "already absent")
	})

	for _, removed := range []bool{false, true} {
		t.Run(fmt.Sprintf("new credentials after removed=%t", removed), func(t *testing.T) {
			t.Parallel()
			status := LoginStatus{SignedIn: true, HasStoredFile: true}
			d := NewLogoutDialog(t.Context(), chatgptLogoutTestProvider(&status, func(context.Context, any) (bool, error) {
				return removed, nil
			})).(*logoutDialog)
			d.SetSize(100, 40)
			initLogoutDialog(d)

			_, cmd := d.Update(tea.KeyPressMsg{Code: 'y', Text: "y"})
			for _, msg := range runNonTickLogoutCmds(cmd) {
				_, postCmd := d.Update(msg)
				for _, postMsg := range runNonTickLogoutCmds(postCmd) {
					_, _ = d.Update(postMsg)
				}
			}
			assert.Equal(t, logoutStepSuccess, d.step)
			view := normalizeDialogView(d.View())
			assert.Contains(t, view, "New local credentials are active")
			assert.NotContains(t, view, "Signed out")
		})
	}
}

func TestLogoutDialog_ReadOnlyAndPermissionErrorsWithRetry(t *testing.T) {
	t.Parallel()

	t.Run("read-only filesystem gives guidance and supports retry", func(t *testing.T) {
		t.Parallel()
		status := LoginStatus{SignedIn: true, HasStoredFile: true}
		attempts := 0
		d := NewLogoutDialog(t.Context(), chatgptLogoutTestProvider(&status, func(context.Context, any) (bool, error) {
			attempts++
			if attempts == 1 {
				return false, &fs.PathError{Op: "remove", Path: "/config/chatgpt-auth.json", Err: syscall.EROFS}
			}
			status.SignedIn = false
			status.HasStoredFile = false
			return true, nil
		})).(*logoutDialog)
		d.SetSize(100, 40)
		initLogoutDialog(d)

		_, cmd := d.Update(tea.KeyPressMsg{Code: 'y', Text: "y"})
		for _, msg := range runNonTickLogoutCmds(cmd) {
			_, _ = d.Update(msg)
		}
		assert.Equal(t, logoutStepError, d.step)
		view := normalizeDialogView(d.View())
		assert.Contains(t, view, "Sign-out failed")
		assert.Contains(t, view, "mounted read-only")
		assert.Contains(t, view, "Stored credentials may still be present on disk")

		_, retryCmd := d.Update(tea.KeyPressMsg{Code: 'r', Text: "r"})
		for _, msg := range runNonTickLogoutCmds(retryCmd) {
			_, postCmd := d.Update(msg)
			for _, postMsg := range runNonTickLogoutCmds(postCmd) {
				_, _ = d.Update(postMsg)
			}
		}
		assert.Equal(t, logoutStepSuccess, d.step)
		assert.Equal(t, 2, attempts)
	})

	t.Run("permission denied gives permission guidance", func(t *testing.T) {
		t.Parallel()
		status := LoginStatus{SignedIn: true, HasStoredFile: true}
		d := NewLogoutDialog(t.Context(), chatgptLogoutTestProvider(&status, func(context.Context, any) (bool, error) {
			return false, errors.Join(fs.ErrPermission, errors.New("cannot unlink"))
		})).(*logoutDialog)
		d.SetSize(100, 40)
		initLogoutDialog(d)

		_, cmd := d.Update(tea.KeyPressMsg{Code: 'y', Text: "y"})
		for _, msg := range runNonTickLogoutCmds(cmd) {
			_, _ = d.Update(msg)
		}
		assert.Equal(t, logoutStepError, d.step)
		view := normalizeDialogView(d.View())
		assert.Contains(t, view, "Permission denied")
		assert.Contains(t, view, "Stored credentials may still be present on disk")
	})
}

func TestLogoutDialog_InstanceScopedCloseDoesNotPopStackedDialog(t *testing.T) {
	t.Parallel()

	mgr := New()
	_, _ = mgr.Update(tea.WindowSizeMsg{Width: 100, Height: 40})

	status := LoginStatus{SignedIn: true, HasStoredFile: true}
	logoutDlg := NewLogoutDialog(t.Context(), chatgptLogoutTestProvider(&status, func(context.Context, any) (bool, error) {
		return true, nil
	}))
	_, _ = mgr.Update(OpenDialogMsg{Model: logoutDlg})

	topDlg := NewExitConfirmationDialog()
	_, _ = mgr.Update(OpenDialogMsg{Model: topDlg})
	require.True(t, mgr.HasDialog(IsLogoutDialog))
	require.True(t, mgr.TopIsExitConfirmation())

	_, _ = mgr.Update(CloseLogoutDialogMsg{Owner: logoutDlg})
	assert.False(t, mgr.HasDialog(IsLogoutDialog))
	assert.True(t, mgr.TopIsExitConfirmation())
}

func TestLogoutDialog_PinnedWhileConfirmingCannotBeDraggedOffScreen(t *testing.T) {
	t.Parallel()

	mgr := New()
	_, _ = mgr.Update(tea.WindowSizeMsg{Width: 100, Height: 40})

	status := LoginStatus{
		SignedIn:                true,
		HasStoredFile:           true,
		AccountLabel:            "alice@example.com (plus)",
		ActiveModelUsesProvider: true,
	}
	d := NewLogoutDialog(t.Context(), chatgptLogoutTestProvider(&status, func(context.Context, any) (bool, error) {
		return true, nil
	})).(*logoutDialog)

	// Open and drag while still loading, then deliver loaded status.
	_, openCmd := mgr.Update(OpenDialogMsg{Model: d})
	startRow, startCol := d.Position()
	_, _ = mgr.Update(tea.MouseClickMsg{Button: tea.MouseLeft, X: startCol + 5, Y: startRow + 1})
	_, _ = mgr.Update(tea.MouseMotionMsg{X: startCol + 5, Y: startRow + 25})
	_, _ = mgr.Update(tea.MouseReleaseMsg{Button: tea.MouseLeft, X: startCol + 5, Y: startRow + 25})

	for _, msg := range runNonTickLogoutCmds(openCmd) {
		_, _ = mgr.Update(msg)
	}
	require.True(t, d.FixedPosition())

	// Even after attempting another downward drag on the title bar, the layer
	// must remain pinned at its centered on-screen position with the full footer visible.
	centeredRow, centeredCol := d.Position()
	_, _ = mgr.Update(tea.MouseClickMsg{Button: tea.MouseLeft, X: centeredCol + 5, Y: centeredRow + 1})
	_, _ = mgr.Update(tea.MouseMotionMsg{X: centeredCol + 5, Y: centeredRow + 25})
	_, _ = mgr.Update(tea.MouseReleaseMsg{Button: tea.MouseLeft, X: centeredCol + 5, Y: centeredRow + 25})

	layers := mgr.GetLayers()
	require.Len(t, layers, 1)
	assert.Equal(t, centeredCol, layers[0].GetX())
	assert.Equal(t, centeredRow, layers[0].GetY())
	assert.LessOrEqual(t, layers[0].GetY()+lipgloss.Height(d.View()), 40)
	assert.Contains(t, normalizeDialogView(d.View()), "Remove local ChatGPT credentials?")
}

func TestLogoutDialog_SanitizesControlSequencesInErrorAndPath(t *testing.T) {
	t.Parallel()

	t.Run("error body", func(t *testing.T) {
		t.Parallel()
		status := LoginStatus{SignedIn: true, HasStoredFile: true}
		d := NewLogoutDialog(t.Context(), chatgptLogoutTestProvider(&status, func(context.Context, any) (bool, error) {
			return false, errors.New("boom\x1b]52;c;ZXZpbA==\x07\x1b[31mred\x1b[0m\u009b2J\r\nline")
		})).(*logoutDialog)
		d.SetSize(100, 30)
		initLogoutDialog(d)

		_, cmd := d.Update(tea.KeyPressMsg{Code: 'y', Text: "y"})
		for _, msg := range runNonTickLogoutCmds(cmd) {
			_, _ = d.Update(msg)
		}
		require.Equal(t, logoutStepError, d.step)

		raw := d.View()
		assert.NotContains(t, raw, "\x1b]52;")
		assert.NotContains(t, raw, "\x07")
		assert.NotContains(t, raw, "\u009b")
		assert.NotContains(t, raw, "\r")
		plain := ansi.Strip(raw)
		assert.Contains(t, plain, "boom")
		assert.Contains(t, plain, "red")
		assert.Contains(t, plain, "line")
		d.Close()
	})

	t.Run("account label and cancelled error notification", func(t *testing.T) {
		t.Parallel()
		malicious := "before\x1b]52;c;ZXZpbA==\x07after\r\nend"
		d := &logoutDialog{status: LoginStatus{SignedIn: true, AccountLabel: malicious}}
		summary := d.renderStatusSummary(100)
		assert.Contains(t, ansi.Strip(summary), "beforeafter  end")
		assert.NotContains(t, summary, "\x1b]52;")
		assert.NotContains(t, summary, "\r")

		for _, msg := range runNonTickLogoutCmds(d.closeAfterCancellation(false, errors.New(malicious))) {
			if notice, ok := msg.(notification.ShowMsg); ok {
				assert.Contains(t, notice.Text, "beforeafter  end")
				assert.NotContains(t, notice.Text, "\x1b]52;")
				assert.NotContains(t, notice.Text, "\r")
				return
			}
		}
		t.Fatal("expected a sign-out error notification")
	})

	t.Run("unreadable credentials path escapes controls reversibly across wraps", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name  string
			path  string
			width int
		}{
			{
				name:  "tab in directory name",
				path:  "/tmp/dir\tname/chatgpt-auth.json",
				width: 100,
			},
			{
				name:  "terminal escape sequences",
				path:  "/tmp/dir\x1b]52;c;ZXZpbA==\x07\u009b2J/chatgpt-auth.json",
				width: 100,
			},
			{
				name:  "bidirectional override",
				path:  "/tmp/dir\u202ename/chatgpt-auth.json",
				width: 100,
			},
			{
				name:  "wrapped path with space at boundary and tab",
				path:  "/tmp/" + strings.Repeat("segment-", 5) + "with space/dir\tname/chatgpt-auth.json",
				width: 60,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				status := LoginStatus{
					HasStoredFile:   true,
					Unreadable:      true,
					CredentialsPath: tc.path,
				}
				d := NewLogoutDialog(t.Context(), chatgptLogoutTestProvider(&status, func(context.Context, any) (bool, error) {
					t.Fatal("logout must not be called for unreadable credentials")
					return false, nil
				})).(*logoutDialog)
				d.SetSize(tc.width, 30)
				initLogoutDialog(d)

				raw := d.View()
				assert.NotContains(t, raw, "\t")
				assert.NotContains(t, raw, "\x1b]52;")
				assert.NotContains(t, raw, "\x07")
				assert.NotContains(t, raw, "\u009b")
				assert.NotContains(t, raw, "\u202e")
				assert.NotContains(t, raw, "copy path")
				_, copyCmd := d.Update(tea.KeyPressMsg{Code: 'c', Text: "c"})
				assert.Nil(t, copyCmd)

				// Extract the displayed quoted literal directly from the wrapped
				// modal lines after the label and unquote it back to tc.path.
				var displayedPath strings.Builder
				inPath := false
				for line := range strings.SplitSeq(ansi.Strip(raw), "\n") {
					_, after, ok := strings.Cut(line, "│")
					if !ok {
						continue
					}
					inner, _, ok := strings.Cut(after, "│")
					if !ok {
						continue
					}
					trimmed := strings.TrimSpace(inner)
					if trimmed == "Escaped path (display only)" {
						inPath = true
						continue
					}
					if inPath {
						if trimmed == "" || strings.Contains(trimmed, "close") {
							break
						}
						displayedPath.WriteString(trimmed)
					}
				}
				extracted := displayedPath.String()
				require.NotEmpty(t, extracted, "rendered dialog must display the escaped path")
				unquoted, err := strconv.Unquote(extracted)
				require.NoError(t, err, "displayed literal %q must unquote cleanly", extracted)
				assert.Equal(t, tc.path, unquoted)
				d.Close()
			})
		}
	})
}

func TestLogoutDialog_RequiresHorizontalRoomAndRemainsPinned(t *testing.T) {
	t.Parallel()
	status := LoginStatus{SignedIn: true, HasStoredFile: true}
	d := NewLogoutDialog(t.Context(), chatgptLogoutTestProvider(&status, func(context.Context, any) (bool, error) {
		t.Fatal("confirmation must not remove credentials in a narrow terminal")
		return false, nil
	})).(*logoutDialog)
	d.SetSize(18, 30)
	assert.True(t, d.FixedPosition(), "status loading is pinned")
	initLogoutDialog(d)
	_, cmd := d.Update(tea.KeyPressMsg{Code: 'y', Text: "y"})
	assert.Nil(t, cmd)
	assert.Equal(t, logoutStepConfirm, d.step)
	assert.Contains(t, normalizeDialogView(d.View()), "Resize to confirm")
	for _, step := range []logoutStep{logoutStepRemoving, logoutStepSuccess, logoutStepError} {
		d.step = step
		assert.True(t, d.FixedPosition())
	}
}
