package dialog

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/tui/animation"
	"github.com/docker/docker-agent/pkg/tui/components/notification"
)

type fakeWaitResult struct {
	outcome LoginOutcome
	err     error
}

type fakeLoginFlow struct {
	authURL      string
	browserErr   error
	browserCalls atomic.Int32
	closeCalls   atomic.Int32
	cancelCalls  atomic.Int32
	waitCh       chan fakeWaitResult

	mu        sync.Mutex
	committed *LoginOutcome
	failure   error
}

func newFakeLoginFlow(authURL string) *fakeLoginFlow {
	return &fakeLoginFlow{
		authURL: authURL,
		waitCh:  make(chan fakeWaitResult, 1),
	}
}

func (f *fakeLoginFlow) AuthURL() string { return f.authURL }

func (f *fakeLoginFlow) OpenBrowser(context.Context) error {
	f.browserCalls.Add(1)
	return f.browserErr
}

func (f *fakeLoginFlow) Wait(ctx context.Context) (LoginOutcome, error) {
	select {
	case res := <-f.waitCh:
		return res.outcome, res.err
	case <-ctx.Done():
		return LoginOutcome{}, ctx.Err()
	}
}

func (f *fakeLoginFlow) Cancel() (LoginOutcome, error) {
	f.cancelCalls.Add(1)
	f.closeCalls.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.committed != nil {
		return *f.committed, nil
	}
	if f.failure != nil {
		return LoginOutcome{}, f.failure
	}
	return LoginOutcome{}, context.Canceled
}

func (f *fakeLoginFlow) Close() error {
	f.closeCalls.Add(1)
	return nil
}

func chatgptTestProvider(status *LoginStatus, start func(context.Context) (LoginFlow, error)) LoginProvider {
	return LoginProvider{
		ID:           "chatgpt",
		Name:         "ChatGPT",
		CallbackNote: "Callback listens on http://localhost:1455/auth/callback on this host. Browser launch is optional, but in SSH or sandboxed sessions the browser completing sign-in must be able to reach localhost:1455 (for example via port forwarding).",
		EffectNote:   "Credentials are saved locally and take effect on the next ChatGPT model request.",
		Status: func() LoginStatus {
			if status == nil {
				return LoginStatus{}
			}
			return *status
		},
		Start: start,
	}
}

// runNonTickCmds executes cmd via collectMsgs and filters out spinner tick
// messages so tests can assert on meaningful dialog transitions.
func runNonTickCmds(cmd tea.Cmd) []tea.Msg {
	var out []tea.Msg
	for _, m := range collectMsgs(cmd) {
		if _, isTick := m.(loginTickMsg); isTick {
			continue
		}
		out = append(out, m)
	}
	return out
}

func normalizeDialogView(view string) string {
	return strings.Join(strings.Fields(strings.ReplaceAll(ansi.Strip(view), "│", " ")), " ")
}

func startDialogToAuthorizing(t *testing.T, d *loginDialog) tea.Cmd {
	t.Helper()
	initCmd := d.Init()
	require.NotNil(t, initCmd)
	msgs := runNonTickCmds(initCmd)
	require.Len(t, msgs, 1)
	_, waitCmd := d.Update(msgs[0])
	require.Equal(t, loginStepAuthorizing, d.step)
	return waitCmd
}

func TestLoginDialog_StartsImmediatelyAndSupportsBrowserCopyAndCompletion(t *testing.T) {
	t.Parallel()

	const authURL = "https://auth.openai.com/oauth/authorize?client_id=test&state=secretstate1234567890&code_challenge=challenge1234567890"
	flow := newFakeLoginFlow(authURL)
	flow.browserErr = errors.New("no display available")

	var copied string
	status := LoginStatus{
		SignedIn:          true,
		AccountLabel:      "alice@example.com (plus)",
		EnvOverrideActive: true,
	}
	d := NewLoginDialog(
		t.Context(),
		chatgptTestProvider(&status, func(context.Context) (LoginFlow, error) {
			return flow, nil
		}),
		WithLoginClipboardWriter(func(text string) error {
			copied = text
			return nil
		}),
	).(*loginDialog)
	d.SetSize(90, 40)

	waitCmd := startDialogToAuthorizing(t, d)
	require.NotNil(t, waitCmd)
	assert.Zero(t, flow.browserCalls.Load(), "browser must not auto-launch")

	// Authorizing view renders status, env override warning, callback note, and OSC 8 linked URL.
	rawView := d.View()
	assert.Contains(t, rawView, ansi.SetHyperlink(authURL, loginAuthURLHyperlinkID))
	assert.Contains(t, rawView, ansi.ResetHyperlink())
	viewNoNewlines := strings.ReplaceAll(ansi.Strip(rawView), "\n", "")
	assert.Contains(t, viewNoNewlines, "secretstate1234567890")
	assert.Contains(t, viewNoNewlines, "challenge1234567890")
	normalized := normalizeDialogView(rawView)
	assert.Contains(t, normalized, "alice@example.com (plus)")
	assert.Contains(t, normalized, "CHATGPT_OAUTH_TOKEN")
	assert.Contains(t, normalized, "localhost:1455")

	// Pressing 'o' attempts browser launch; failure keeps the flow active.
	_, openCmd := d.Update(tea.KeyPressMsg{Code: 'o', Text: "o"})
	require.NotNil(t, openCmd)
	_, _ = d.Update(openCmd())
	assert.Equal(t, int32(1), flow.browserCalls.Load())
	assert.Equal(t, loginStepAuthorizing, d.step)
	assert.Contains(t, normalizeDialogView(d.View()), "Could not launch browser")

	// When browser launcher succeeds, copy stays honest ("Browser launch requested").
	flow.browserErr = nil
	_, openCmd2 := d.Update(tea.KeyPressMsg{Code: 'o', Text: "o"})
	_, _ = d.Update(openCmd2())
	assert.Contains(t, normalizeDialogView(d.View()), "Browser launch requested")

	// Pressing 'c' copies the exact unwrapped URL without leaking it in notifications.
	_, copyCmd := d.Update(tea.KeyPressMsg{Code: 'c', Text: "c"})
	require.NotNil(t, copyCmd)
	copyMsgs := runNonTickCmds(copyCmd)
	assert.Equal(t, authURL, copied)
	for _, m := range copyMsgs {
		if notif, ok := m.(notification.ShowMsg); ok {
			assert.NotContains(t, notif.Text, authURL)
			assert.NotContains(t, notif.Text, "secretstate1234567890")
		}
		_, _ = d.Update(m)
	}
	assert.False(t, d.FixedPosition(), "successful copy stays in modal view")
	assert.Contains(t, ansi.Strip(d.View()), "Authorization URL copied to clipboard.")

	// Complete the flow and verify success state clears ephemeral URL.
	status = LoginStatus{SignedIn: true, AccountLabel: "bob@example.com (pro)"}
	flow.waitCh <- fakeWaitResult{outcome: LoginOutcome{AccountLabel: "bob@example.com (pro)"}}
	doneMsg := waitCmd()
	_, _ = d.Update(doneMsg)

	assert.Equal(t, loginStepSuccess, d.step)
	assert.Empty(t, d.authURL, "ephemeral authorization URL must be cleared after completion")
	plain := ansi.Strip(d.View())
	assert.Contains(t, plain, "Signed in as bob@example.com (pro)")
	assert.NotContains(t, plain, "secretstate1234567890")

	// Enter emits scoped CloseLoginDialogMsg.
	_, closeCmd := d.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	closeMsgs := collectMsgs(closeCmd)
	assert.Contains(t, closeMsgs, CloseLoginDialogMsg{Owner: d})
}

func TestLoginDialog_BoundedHeightAndScrollingAtSmallTerminals(t *testing.T) {
	t.Parallel()

	const realisticAuthURL = "https://auth.openai.com/oauth/authorize?response_type=code&client_id=app_EMoamEEZ73f0CkXaXp7hrann&redirect_uri=http%3A%2F%2Flocalhost%3A1455%2Fauth%2Fcallback&scope=openid+profile+email+offline_access&code_challenge=E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM&code_challenge_method=S256&id_token_add_organizations=true&codex_cli_simplified_flow=true&state=0123456789abcdef0123456789abcdef"

	for _, tc := range []struct {
		name   string
		width  int
		height int
	}{
		{name: "80x24", width: 80, height: 24},
		{name: "60x16", width: 60, height: 16},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			flow := newFakeLoginFlow(realisticAuthURL)
			status := LoginStatus{
				SignedIn:          true,
				AccountLabel:      "alice@example.com (plus)",
				EnvOverrideActive: true,
			}
			d := NewLoginDialog(
				t.Context(),
				chatgptTestProvider(&status, func(context.Context) (LoginFlow, error) {
					return flow, nil
				}),
			).(*loginDialog)
			d.SetSize(tc.width, tc.height)
			startDialogToAuthorizing(t, d)

			initial := d.View()
			assert.LessOrEqual(t, lipgloss.Height(initial), tc.height, "dialog must fit within terminal height")
			assert.LessOrEqual(t, lipgloss.Width(initial), tc.width, "dialog must fit within terminal width")

			plainInitial := ansi.Strip(initial)
			assert.Contains(t, plainInitial, "https://auth.openai.com/oauth/authorize", "start of URL must be visible immediately")
			assert.Contains(t, plainInitial, "Esc", "Esc cancel help must stay visible in fixed footer")
			assert.Contains(t, plainInitial, "cancel", "cancel help must stay visible in fixed footer")

			// Scrolling to the bottom reveals the callback-forwarding guidance while keeping Esc visible.
			_, _ = d.Update(tea.KeyPressMsg{Code: tea.KeyDown})
			assert.Positive(t, d.scrollview.ScrollOffset(), "down key must scroll the bounded body")
			_, _ = d.Update(tea.KeyPressMsg{Code: tea.KeyEnd})
			scrolled := d.View()
			assert.LessOrEqual(t, lipgloss.Height(scrolled), tc.height)
			plainScrolled := normalizeDialogView(scrolled)
			assert.Contains(t, plainScrolled, "localhost:1455")
			assert.Contains(t, plainScrolled, "port forwarding")
			assert.Contains(t, plainScrolled, "Esc cancel")

			d.Close()
		})
	}
}

func TestLoginDialog_PlainCopyViewByKeyAndCopyFailureAndFixedDrag(t *testing.T) {
	t.Parallel()

	const authURL = "https://auth.openai.com/oauth/authorize?response_type=code&client_id=test&state=plaincopystate1234567890&code_challenge=plaincopychallenge1234567890"
	flow := newFakeLoginFlow(authURL)

	d := NewLoginDialog(
		t.Context(),
		chatgptTestProvider(&LoginStatus{}, func(context.Context) (LoginFlow, error) {
			return flow, nil
		}),
		WithLoginClipboardWriter(func(string) error {
			return errors.New("no clipboard utility")
		}),
	).(*loginDialog)

	mgr := New()
	_, _ = mgr.Update(tea.WindowSizeMsg{Width: 60, Height: 16})
	_, openCmd := mgr.Update(OpenDialogMsg{Model: d})
	for _, m := range runNonTickCmds(openCmd) {
		_, _ = mgr.Update(m)
	}
	require.Equal(t, loginStepAuthorizing, d.step)
	require.False(t, d.FixedPosition())

	// Drag the normal modal so the manager accumulates a non-zero drag offset.
	initialLayer := mgr.GetLayers()[0]
	startX, startY := initialLayer.GetX()+2, initialLayer.GetY()+1
	_, _ = mgr.Update(tea.MouseClickMsg{Button: tea.MouseLeft, X: startX, Y: startY})
	_, _ = mgr.Update(tea.MouseMotionMsg{X: startX + 8, Y: startY + 2})
	_, _ = mgr.Update(tea.MouseReleaseMsg{Button: tea.MouseLeft, X: startX + 8, Y: startY + 2})
	draggedLayer := mgr.GetLayers()[0]
	require.Equal(t, initialLayer.GetX()+8, draggedLayer.GetX())
	require.Equal(t, initialLayer.GetY()+2, draggedLayer.GetY())

	// Pressing 'p' opens borderless plain copy view anchored at col 0 with drag offset disabled.
	_, _ = mgr.Update(tea.KeyPressMsg{Code: 'p', Text: "p"})
	require.True(t, d.FixedPosition())
	plainLayer := mgr.GetLayers()[0]
	assert.Equal(t, 0, plainLayer.GetX(), "plain copy view must ignore prior drag offset and anchor at column 0")
	plainY := plainLayer.GetY()
	assert.True(t, mgr.ContainsTop(0, plainY))

	// Attempting to drag the plain copy view must not move it.
	_, _ = mgr.Update(tea.MouseClickMsg{Button: tea.MouseLeft, X: 2, Y: plainY})
	_, _ = mgr.Update(tea.MouseMotionMsg{X: 12, Y: plainY + 3})
	_, _ = mgr.Update(tea.MouseReleaseMsg{Button: tea.MouseLeft, X: 12, Y: plainY + 3})
	afterDragAttempt := mgr.GetLayers()[0]
	assert.Equal(t, 0, afterDragAttempt.GetX())
	assert.Equal(t, plainY, afterDragAttempt.GetY())

	// Exact URL reconstructs cleanly from plain copy view rows with zero borders or padding.
	plainLines := strings.Split(ansi.Strip(d.View()), "\n")
	require.GreaterOrEqual(t, len(plainLines), 2)
	urlLines := plainLines[:len(plainLines)-1]
	var reconstructed strings.Builder
	for i, line := range urlLines {
		assert.NotContains(t, line, "│")
		assert.NotContains(t, line, "╭")
		assert.NotContains(t, line, "╰")
		if i == len(urlLines)-1 {
			reconstructed.WriteString(strings.TrimRight(line, " "))
		} else {
			assert.Len(t, line, 60)
			reconstructed.WriteString(line)
		}
	}
	assert.Equal(t, authURL, reconstructed.String())
	helpLine := plainLines[len(plainLines)-1]
	assert.Contains(t, helpLine, "p dialog")
	assert.Contains(t, helpLine, "Esc cancel")

	// Pressing 'p' returns to the normal modal view.
	_, _ = mgr.Update(tea.KeyPressMsg{Code: 'p', Text: "p"})
	assert.False(t, d.FixedPosition())
	assert.Equal(t, initialLayer.GetX()+8, mgr.GetLayers()[0].GetX())

	// Starting a title drag and entering plain mode (without a MouseReleaseMsg
	// reaching the manager because MouseModeNone disables reporting) must clear
	// drag capture so returning to the bordered modal does not drag on motion.
	beforeDragX := mgr.GetLayers()[0].GetX()
	beforeDragY := mgr.GetLayers()[0].GetY()
	_, _ = mgr.Update(tea.MouseClickMsg{Button: tea.MouseLeft, X: beforeDragX + 2, Y: beforeDragY + 1})
	_, _ = mgr.Update(tea.KeyPressMsg{Code: 'p', Text: "p"})
	require.True(t, d.FixedPosition())
	_, _ = mgr.Update(tea.KeyPressMsg{Code: 'p', Text: "p"})
	require.False(t, d.FixedPosition())
	_, _ = mgr.Update(tea.MouseMotionMsg{X: beforeDragX + 20, Y: beforeDragY + 6})
	assert.Equal(t, beforeDragX, mgr.GetLayers()[0].GetX(), "stale drag capture must not survive plain-mode round trip")
	assert.Equal(t, beforeDragY, mgr.GetLayers()[0].GetY(), "stale drag capture must not survive plain-mode round trip")

	// Same guard when async clipboard failure enters plain mode mid-drag.
	_, _ = mgr.Update(tea.MouseClickMsg{Button: tea.MouseLeft, X: beforeDragX + 2, Y: beforeDragY + 1})
	_, copyCmd := mgr.Update(tea.KeyPressMsg{Code: 'c', Text: "c"})
	for _, m := range runNonTickCmds(copyCmd) {
		_, _ = mgr.Update(m)
	}
	assert.True(t, d.FixedPosition(), "clipboard failure must open plain copy view automatically")
	assert.Equal(t, 0, mgr.GetLayers()[0].GetX())
	failPlainLines := strings.Split(ansi.Strip(d.View()), "\n")
	assert.Contains(t, failPlainLines[len(failPlainLines)-1], "Copy failed")
	assert.Contains(t, failPlainLines[len(failPlainLines)-1], "Esc cancel")
	assert.NotContains(t, ansi.Strip(d.View()), "Authorization URL copied to clipboard.")

	_, _ = mgr.Update(tea.KeyPressMsg{Code: 'p', Text: "p"})
	require.False(t, d.FixedPosition())
	_, _ = mgr.Update(tea.MouseMotionMsg{X: beforeDragX + 25, Y: beforeDragY + 7})
	assert.Equal(t, beforeDragX, mgr.GetLayers()[0].GetX(), "stale drag capture must not survive async plain-mode entry")
	assert.Equal(t, beforeDragY, mgr.GetLayers()[0].GetY(), "stale drag capture must not survive async plain-mode entry")

	d.Close()
}

func TestLoginDialog_PlainCopyBoundsShortTerminalAndClearsScrollbarLeaseOnCopyFailure(t *testing.T) {
	t.Parallel()

	// 444-character URL matching the production OpenAI OAuth authorize URL length.
	const prodAuthURL = "https://auth.openai.com/oauth/authorize?response_type=code&client_id=app_EMoamEEZ73f0CkXaXp7hrann&redirect_uri=http%3A%2F%2Flocalhost%3A1455%2Fauth%2Fcallback&scope=openid+profile+email+offline_access&code_challenge=E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM&code_challenge_method=S256&id_token_add_organizations=true&codex_cli_simplified_flow=true&originator=codex_cli_rs&extra_padding=0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789ab"
	require.GreaterOrEqual(t, len(prodAuthURL), 440)

	t.Run("40x10 bounds height and scrolls full URL with visible help", func(t *testing.T) {
		t.Parallel()

		flow := newFakeLoginFlow(prodAuthURL)
		d := NewLoginDialog(
			t.Context(),
			chatgptTestProvider(&LoginStatus{}, func(context.Context) (LoginFlow, error) {
				return flow, nil
			}),
		).(*loginDialog)
		d.SetSize(40, 10)
		startDialogToAuthorizing(t, d)

		_, _ = d.Update(tea.KeyPressMsg{Code: 'p', Text: "p"})
		require.True(t, d.FixedPosition())

		row, col := d.Position()
		assert.Equal(t, 0, row)
		assert.Equal(t, 0, col)

		topView := d.View()
		assert.LessOrEqual(t, lipgloss.Height(topView), 10)
		assert.LessOrEqual(t, lipgloss.Width(topView), 40)
		topLines := strings.Split(ansi.Strip(topView), "\n")
		require.Len(t, topLines, 10)
		assert.True(t, strings.HasPrefix(topLines[0], "https://auth.openai.com/oauth/authorize"))
		assert.Contains(t, topLines[9], "p dialog")
		assert.Contains(t, topLines[9], "Esc cancel")

		// Scroll to end to reach the tail of the URL while keeping the help row visible.
		_, _ = d.Update(tea.KeyPressMsg{Code: tea.KeyEnd})
		bottomView := d.View()
		assert.LessOrEqual(t, lipgloss.Height(bottomView), 10)
		bottomLines := strings.Split(ansi.Strip(bottomView), "\n")
		require.Len(t, bottomLines, 10)
		assert.Contains(t, strings.TrimRight(bottomLines[8], " "), prodAuthURL[len(prodAuthURL)-16:])
		assert.Contains(t, bottomLines[9], "p dialog")
		assert.Contains(t, bottomLines[9], "Esc cancel")

		assert.Contains(t, bottomLines[9], "s save")
		_, save := d.Update(tea.KeyPressMsg{Code: 's', Text: "s"})
		require.NotNil(t, save)
		saved := save().(loginURLSavedMsg)
		require.NoError(t, saved.err)
		contents, err := os.ReadFile(saved.path)
		require.NoError(t, err)
		assert.Equal(t, prodAuthURL, string(contents))
		_, _ = d.Update(saved)
		assert.Contains(t, normalizeDialogView(d.View()), filepath.Base(saved.path))
		d.Close()
		assert.Eventually(t, func() bool {
			_, err := os.Stat(saved.path)
			return errors.Is(err, os.ErrNotExist)
		}, time.Second, 10*time.Millisecond)
	})

	t.Run("async clipboard failure releases active scrollbar animation lease", func(t *testing.T) {
		t.Parallel()

		clock := animation.NewRuntime()
		mgr := NewWithAnimation(clock)
		_, _ = mgr.Update(tea.WindowSizeMsg{Width: 60, Height: 16})

		flow := newFakeLoginFlow(prodAuthURL)
		d := NewLoginDialog(
			t.Context(),
			chatgptTestProvider(&LoginStatus{SignedIn: true, AccountLabel: "alice@example.com", EnvOverrideActive: true}, func(context.Context) (LoginFlow, error) {
				return flow, nil
			}),
			WithLoginClipboardWriter(func(string) error {
				return errors.New("clipboard unavailable")
			}),
		).(*loginDialog)

		_, openCmd := mgr.Update(OpenDialogMsg{Model: d})
		for _, m := range runNonTickCmds(openCmd) {
			_, _ = mgr.Update(m)
		}
		require.Equal(t, loginStepAuthorizing, d.step)

		// Render once so scrollview measures overflow, then scroll to start the scrollbar animation lease.
		_ = mgr.GetLayers()
		_, _ = mgr.Update(tea.KeyPressMsg{Code: tea.KeyDown})
		require.True(t, clock.HasActive(), "scrolling overflowing login modal should activate scrollbar animation")

		// Trigger clipboard copy and deliver the async failure via Broadcastable update path.
		_, copyCmd := mgr.Update(tea.KeyPressMsg{Code: 'c', Text: "c"})
		for _, m := range runNonTickCmds(copyCmd) {
			_, _ = mgr.Update(m)
		}
		require.True(t, d.FixedPosition())
		assert.False(t, clock.HasActive(), "entering plain copy view on clipboard failure must stop scrollbar animation lease")

		d.Close()
	})
}

func TestLoginDialog_CancelClosesFlowAndPreservesCredentialsNotice(t *testing.T) {
	t.Parallel()

	flow := newFakeLoginFlow("https://auth.openai.com/oauth/authorize?state=cancelstate")
	status := LoginStatus{SignedIn: true, AccountLabel: "existing@example.com (plus)"}
	d := NewLoginDialog(
		t.Context(),
		chatgptTestProvider(&status, func(context.Context) (LoginFlow, error) {
			return flow, nil
		}),
	).(*loginDialog)
	d.SetSize(90, 40)

	waitCmd := startDialogToAuthorizing(t, d)

	// Press Esc while waiting for callback.
	_, cancelCmd := d.Update(tea.KeyPressMsg{Code: tea.KeyEsc})
	cancelMsgs := collectMsgs(cancelCmd)

	assert.Equal(t, int32(1), flow.closeCalls.Load(), "cancelling must close the callback flow")
	assert.Empty(t, d.authURL)

	// Wait goroutine unblocks with context.Canceled.
	doneMsg := waitCmd().(loginCompletedMsg)
	require.ErrorIs(t, doneMsg.err, context.Canceled)

	var foundClose, foundNotice bool
	for _, m := range cancelMsgs {
		if closeMsg, ok := m.(CloseLoginDialogMsg); ok && closeMsg.Owner == d {
			foundClose = true
		}
		if notif, ok := m.(notification.ShowMsg); ok {
			foundNotice = true
			assert.Contains(t, notif.Text, "cancelled")
			assert.Contains(t, notif.Text, "Existing credentials were not changed")
			assert.NotContains(t, notif.Text, "cancelstate")
		}
	}
	assert.True(t, foundClose)
	assert.True(t, foundNotice)
}

func TestLoginDialogCancelReportsSettledFailure(t *testing.T) {
	t.Parallel()
	flow := newFakeLoginFlow("https://example.test/authorize")
	flow.failure = errors.New("credential write failed")
	d := NewLoginDialog(t.Context(), chatgptTestProvider(&LoginStatus{}, func(context.Context) (LoginFlow, error) {
		return flow, nil
	})).(*loginDialog)
	type discarded struct{}
	d.onDiscard = func() tea.Msg { return discarded{} }
	startDialogToAuthorizing(t, d)

	_, cmd := d.Update(tea.KeyPressMsg{Code: tea.KeyEsc})
	msgs := collectMsgs(cmd)
	require.Len(t, msgs, 3)
	assert.IsType(t, CloseLoginDialogMsg{}, msgs[0])
	notice := msgs[1].(notification.ShowMsg)
	assert.Contains(t, notice.Text, "credential write failed")
	assert.NotContains(t, notice.Text, "cancelled")
	assert.Equal(t, discarded{}, msgs[2])
}

func TestLoginDialogCancelDoesNotWaitForCommit(t *testing.T) {
	t.Parallel()
	flow := newFakeLoginFlow("https://example.test/authorize")
	d := NewLoginDialog(t.Context(), chatgptTestProvider(&LoginStatus{}, func(context.Context) (LoginFlow, error) {
		return flow, nil
	})).(*loginDialog)
	startDialogToAuthorizing(t, d)

	flow.mu.Lock()
	ready := make(chan tea.Cmd, 1)
	go func() {
		_, cmd := d.Update(tea.KeyPressMsg{Code: tea.KeyEsc})
		ready <- cmd
	}()
	select {
	case cmd := <-ready:
		flow.committed = &LoginOutcome{AccountLabel: "committed"}
		flow.mu.Unlock()
		msgs := collectMsgs(cmd)
		require.IsType(t, CloseLoginDialogMsg{}, msgs[0])
		require.Contains(t, msgs[1].(notification.ShowMsg).Text, "committed")
	case <-time.After(2 * time.Second):
		flow.mu.Unlock()
		t.Fatal("Esc blocked the UI while credentials were being saved")
	}
}

func TestLoginDialog_CancelAfterCommitReportsSuccessInsteadOfPreserved(t *testing.T) {
	t.Parallel()

	flow := newFakeLoginFlow("https://auth.openai.com/oauth/authorize?state=racedcommit")
	status := LoginStatus{SignedIn: true, AccountLabel: "old@example.com (plus)"}
	type resumedPrompt struct{}
	d := NewLoginDialog(
		t.Context(),
		chatgptTestProvider(&status, func(context.Context) (LoginFlow, error) {
			return flow, nil
		}),
		WithLoginSuccessCommand(func() tea.Msg { return resumedPrompt{} }),
	).(*loginDialog)
	d.SetSize(90, 40)

	startDialogToAuthorizing(t, d)

	// Simulate credentials committing on disk before loginCompletedMsg reaches Update.
	flow.mu.Lock()
	flow.committed = &LoginOutcome{AccountLabel: "new@example.com (pro)"}
	flow.mu.Unlock()

	_, escCmd := d.Update(tea.KeyPressMsg{Code: tea.KeyEsc})
	escMsgs := collectMsgs(escCmd)
	assert.Contains(t, escMsgs, resumedPrompt{})

	var gotNotif *notification.ShowMsg
	for _, m := range escMsgs {
		if notif, ok := m.(notification.ShowMsg); ok {
			gotNotif = &notif
		}
	}
	require.NotNil(t, gotNotif)
	assert.Equal(t, notification.TypeSuccess, gotNotif.Type)
	assert.Contains(t, gotNotif.Text, "new@example.com (pro)")
	assert.Contains(t, gotNotif.Text, "stored credentials were updated")
	assert.NotContains(t, gotNotif.Text, "Existing credentials were not changed")
}

func TestLoginDialog_CancelDuringStartupClosesListenerWithoutMessageDelivery(t *testing.T) {
	t.Parallel()

	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := ln.Addr().String()

	startEntered := make(chan struct{})
	releaseStart := make(chan struct{})
	flow := &listenerLoginFlow{
		fakeLoginFlow: newFakeLoginFlow("https://auth.openai.com/oauth/authorize?state=startupcancel"),
		listener:      ln,
	}

	d := NewLoginDialog(
		t.Context(),
		chatgptTestProvider(&LoginStatus{}, func(context.Context) (LoginFlow, error) {
			close(startEntered)
			<-releaseStart
			return flow, nil
		}),
	).(*loginDialog)

	mgr := New()
	_, _ = mgr.Update(tea.WindowSizeMsg{Width: 100, Height: 40})
	_, openCmd := mgr.Update(OpenDialogMsg{Model: d})

	startDone := make(chan []tea.Msg, 1)
	go func() {
		startDone <- runNonTickCmds(openCmd)
	}()

	<-startEntered

	// User presses Esc and the dialog is removed from the stack BEFORE
	// loginStartedMsg is ever delivered.
	_, escCmd := mgr.Update(tea.KeyPressMsg{Code: tea.KeyEsc})
	for _, m := range collectMsgs(escCmd) {
		_, _ = mgr.Update(m)
	}
	assert.False(t, mgr.Open(), "dialog should be removed from manager")

	close(releaseStart)
	<-startDone

	assert.Equal(t, int32(1), flow.closeCalls.Load(), "cancelled startup must close the bound flow even if loginStartedMsg is dropped")

	rebound, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", addr)
	require.NoError(t, err, "callback port must be released and rebindable after cancelled startup")
	require.NoError(t, rebound.Close())
}

type listenerLoginFlow struct {
	*fakeLoginFlow

	listener net.Listener
}

func (f *listenerLoginFlow) Close() error {
	_ = f.listener.Close()
	return f.fakeLoginFlow.Close()
}

func (f *listenerLoginFlow) Cancel() (LoginOutcome, error) {
	_ = f.listener.Close()
	return f.fakeLoginFlow.Cancel()
}

func TestLoginDialog_ScopedCloseDoesNotPopNewlyStackedDialog(t *testing.T) {
	t.Parallel()

	flow := newFakeLoginFlow("https://auth.openai.com/oauth/authorize?state=stacked")
	d := NewLoginDialog(
		t.Context(),
		chatgptTestProvider(&LoginStatus{}, func(context.Context) (LoginFlow, error) {
			return flow, nil
		}),
	).(*loginDialog)

	mgr := New()
	_, _ = mgr.Update(tea.WindowSizeMsg{Width: 100, Height: 40})
	_, openCmd := mgr.Update(OpenDialogMsg{Model: d})
	for _, m := range runNonTickCmds(openCmd) {
		_, _ = mgr.Update(m)
	}

	_, escCmd := mgr.Update(tea.KeyPressMsg{Code: tea.KeyEsc})
	escMsgs := collectMsgs(escCmd)

	topPrompt := NewExitConfirmationDialog()
	_, _ = mgr.Update(OpenDialogMsg{Model: topPrompt})
	require.Equal(t, topPrompt, mgr.TopDialog())

	for _, m := range escMsgs {
		_, _ = mgr.Update(m)
	}
	assert.True(t, mgr.Open())
	assert.Equal(t, topPrompt, mgr.TopDialog())
	assert.False(t, mgr.HasDialog(IsLoginDialog))
}

func TestLoginDialog_SuccessViewQualifiesEnvOverride(t *testing.T) {
	t.Parallel()

	flow := newFakeLoginFlow("https://auth.openai.com/oauth/authorize?state=overrideenv")
	status := LoginStatus{
		SignedIn:          true,
		AccountLabel:      "old@example.com",
		EnvOverrideActive: true,
	}
	d := NewLoginDialog(
		t.Context(),
		chatgptTestProvider(&status, func(context.Context) (LoginFlow, error) {
			return flow, nil
		}),
	).(*loginDialog)
	d.SetSize(90, 40)

	waitCmd := startDialogToAuthorizing(t, d)
	flow.waitCh <- fakeWaitResult{outcome: LoginOutcome{AccountLabel: "new@example.com"}}
	_, _ = d.Update(waitCmd())

	normalized := normalizeDialogView(d.View())
	assert.Contains(t, normalized, "An explicit token (CHATGPT_OAUTH_TOKEN or token_key)")
}

func TestLoginDialog_ErrorClosesCleanlyAndOwnerFilterIsolatesMessages(t *testing.T) {
	t.Parallel()

	activeFlow := newFakeLoginFlow("https://auth.openai.com/oauth/authorize?state=active")
	status := LoginStatus{SignedIn: true, AccountLabel: "existing@example.com"}

	d := NewLoginDialog(
		t.Context(),
		chatgptTestProvider(&status, func(context.Context) (LoginFlow, error) {
			return activeFlow, nil
		}),
	).(*loginDialog)
	d.SetSize(90, 40)
	startDialogToAuthorizing(t, d)

	other := NewLoginDialog(t.Context(), chatgptTestProvider(&status, nil)).(*loginDialog)
	foreignFlow := newFakeLoginFlow("https://auth.openai.com/oauth/authorize?state=foreign")

	// Messages owned by a different dialog instance are ignored.
	_, _ = d.Update(loginStartedMsg{owner: other, flow: foreignFlow})
	assert.Zero(t, foreignFlow.closeCalls.Load(), "dialog must not close another owner's flow")
	assert.Equal(t, activeFlow.authURL, d.authURL)

	_, _ = d.Update(loginCompletedMsg{owner: other, outcome: LoginOutcome{AccountLabel: "wrong"}})
	assert.Equal(t, loginStepAuthorizing, d.step)

	_, _ = d.Update(loginBrowserOpenedMsg{owner: other, err: errors.New("other error")})
	assert.Empty(t, d.browserNotice)

	_, _ = d.Update(loginClipboardCopiedMsg{owner: other, err: errors.New("other clip")})
	assert.False(t, d.FixedPosition())
	assert.Empty(t, d.copiedNotice)

	// Duplicate/late loginStartedMsg for the same owner after authorizing closes the extra flow.
	duplicateFlow := newFakeLoginFlow("https://auth.openai.com/oauth/authorize?state=dup")
	_, _ = d.Update(loginStartedMsg{owner: d, flow: duplicateFlow})
	require.Eventually(t, func() bool { return duplicateFlow.closeCalls.Load() == 1 }, time.Second, time.Millisecond)
	assert.Equal(t, activeFlow.authURL, d.authURL)

	d.Close()

	// Separate dialog hitting start error displays error and closes on Esc/Enter (no retry key).
	errDialog := NewLoginDialog(
		t.Context(),
		chatgptTestProvider(&status, func(context.Context) (LoginFlow, error) {
			return nil, errors.New("port 1455 already in use")
		}),
	).(*loginDialog)
	errDialog.SetSize(90, 40)
	for _, m := range runNonTickCmds(errDialog.Init()) {
		_, _ = errDialog.Update(m)
	}
	assert.Equal(t, loginStepError, errDialog.step)
	plain := ansi.Strip(errDialog.View())
	assert.Contains(t, plain, "port 1455 already in use")
	assert.Contains(t, plain, "Your existing stored credentials were not modified")
	assert.NotContains(t, plain, "retry")

	_, closeCmd := errDialog.Update(tea.KeyPressMsg{Code: tea.KeyEsc})
	assert.Contains(t, collectMsgs(closeCmd), CloseLoginDialogMsg{Owner: errDialog})
}

func TestLoginDialog_SpinnerAdvancesFromElapsedTime(t *testing.T) {
	t.Parallel()

	now := time.Unix(100, 0)
	d := NewLoginDialog(
		t.Context(),
		chatgptTestProvider(&LoginStatus{}, func(context.Context) (LoginFlow, error) {
			return newFakeLoginFlow("https://auth.openai.com/oauth/authorize?state=spin"), nil
		}),
	).(*loginDialog)
	d.now = func() time.Time { return now }

	_ = d.Init()
	assert.Equal(t, 0, d.frame)

	now = now.Add(3 * loginSpinnerFrameDuration)
	_, cmd := d.Update(loginTickMsg{owner: d})
	assert.NotNil(t, cmd)
	assert.Equal(t, 3, d.frame, "spinner phase must derive from elapsed time rather than tick count")
	d.Close()
}

func TestLoginDialog_ManagerCloseAllCancelsFlowAndBroadcastDeliversUnderOverlay(t *testing.T) {
	t.Parallel()

	flow := newFakeLoginFlow("https://auth.openai.com/oauth/authorize?state=overlay")
	d := NewLoginDialog(
		t.Context(),
		chatgptTestProvider(&LoginStatus{}, func(context.Context) (LoginFlow, error) {
			return flow, nil
		}),
	).(*loginDialog)

	mgr := New()
	_, _ = mgr.Update(tea.WindowSizeMsg{Width: 100, Height: 40})
	_, openCmd := mgr.Update(OpenDialogMsg{Model: d})
	for _, m := range runNonTickCmds(openCmd) {
		_, _ = mgr.Update(m)
	}
	assert.Equal(t, loginStepAuthorizing, d.step)

	// Stack an exit confirmation dialog on top; broadcastable completion must still reach loginDialog.
	_, _ = mgr.Update(OpenDialogMsg{Model: NewExitConfirmationDialog()})
	_, _ = mgr.Update(loginCompletedMsg{
		owner:   d,
		outcome: LoginOutcome{AccountLabel: "covered@example.com"},
	})
	assert.Equal(t, loginStepSuccess, d.step)

	// Start another flow and verify CloseAllDialogsMsg invokes Close() via discardDialog.
	flow2 := newFakeLoginFlow("https://auth.openai.com/oauth/authorize?state=closeall")
	d2 := NewLoginDialog(
		t.Context(),
		chatgptTestProvider(&LoginStatus{}, func(context.Context) (LoginFlow, error) {
			return flow2, nil
		}),
	).(*loginDialog)
	_, openCmd2 := mgr.Update(OpenDialogMsg{Model: d2})
	for _, m := range runNonTickCmds(openCmd2) {
		_, _ = mgr.Update(m)
	}
	assert.Equal(t, loginStepAuthorizing, d2.step)

	_, _ = mgr.Update(CloseAllDialogsMsg{})
	require.Eventually(t, func() bool { return flow2.closeCalls.Load() == 1 }, time.Second, time.Millisecond)
	assert.Empty(t, d2.authURL)
}

func TestLoginDialog_WarnsSharedScopeBeforeAuthorization(t *testing.T) {
	t.Parallel()

	const realisticAuthURL = "https://auth.openai.com/oauth/authorize?response_type=code&client_id=app_EMoamEEZ73f0CkXaXp7hrann&redirect_uri=http%3A%2F%2Flocalhost%3A1455%2Fauth%2Fcallback&scope=openid+profile+email+offline_access&code_challenge=E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM&code_challenge_method=S256&id_token_add_organizations=true&codex_cli_simplified_flow=true&state=0123456789abcdef0123456789abcdef"

	cases := []struct {
		name          string
		status        LoginStatus
		initialWants  []string
		scrolledWants []string
	}{
		{
			name:          "signed in with account label",
			status:        LoginStatus{SignedIn: true, AccountLabel: "alice@example.com (pro)"},
			initialWants:  []string{"replaces shared login for all tabs & processes", "Esc cancels", "https://auth.openai.com/oauth/authorize", "Esc cancel"},
			scrolledWants: []string{"alice@example.com (pro)"},
		},
		{
			name:         "signed in without label",
			status:       LoginStatus{SignedIn: true},
			initialWants: []string{"replaces shared login for all tabs & processes", "Esc cancels", "https://auth.openai.com/oauth/authorize", "Esc cancel"},
		},
		{
			name:         "corrupt credentials",
			status:       LoginStatus{Corrupt: true},
			initialWants: []string{"replaces unreadable shared login for all tabs & processes", "Esc cancels", "https://auth.openai.com/oauth/authorize", "Esc cancel"},
		},
		{
			name:         "unreadable credentials",
			status:       LoginStatus{Unreadable: true},
			initialWants: []string{"replaces unreadable shared login for all tabs & processes", "Esc cancels", "https://auth.openai.com/oauth/authorize", "Esc cancel"},
		},
		{
			name:         "fresh sign in",
			status:       LoginStatus{},
			initialWants: []string{"Shared login applies to all tabs & processes", "https://auth.openai.com/oauth/authorize", "Esc cancel"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			status := tc.status
			d := NewLoginDialog(
				t.Context(),
				chatgptTestProvider(&status, func(context.Context) (LoginFlow, error) {
					return newFakeLoginFlow(realisticAuthURL), nil
				}),
			).(*loginDialog)
			// Verify on a compact 60x16 terminal with a production-length URL so the
			// shared-scope warning is visible before the user can press o/c/p.
			d.SetSize(60, 16)
			for _, msg := range runNonTickCmds(d.Init()) {
				_, _ = d.Update(msg)
			}
			require.Equal(t, loginStepAuthorizing, d.step)

			initial := d.View()
			assert.LessOrEqual(t, lipgloss.Height(initial), 16)
			assert.LessOrEqual(t, lipgloss.Width(initial), 60)
			plainInitial := normalizeDialogView(initial)
			for _, want := range tc.initialWants {
				assert.Contains(t, plainInitial, want)
			}

			if len(tc.scrolledWants) > 0 {
				var allFrames strings.Builder
				allFrames.WriteString(plainInitial)
				for range 30 {
					_, _ = d.Update(tea.KeyPressMsg{Code: tea.KeyDown})
					allFrames.WriteByte(' ')
					allFrames.WriteString(normalizeDialogView(d.View()))
				}
				for _, want := range tc.scrolledWants {
					assert.Contains(t, allFrames.String(), want)
				}
			}
			d.Close()
		})
	}
}

func TestLoginDialog_SanitizesControlSequencesInErrorBody(t *testing.T) {
	t.Parallel()

	d := NewLoginDialog(
		t.Context(),
		chatgptTestProvider(&LoginStatus{}, func(context.Context) (LoginFlow, error) {
			return newFakeLoginFlow("https://auth.openai.com/oauth/authorize?state=ctrl"), nil
		}),
	).(*loginDialog)
	d.SetSize(100, 30)
	for _, msg := range runNonTickCmds(d.Init()) {
		_, _ = d.Update(msg)
	}
	require.Equal(t, loginStepAuthorizing, d.step)

	_, _ = d.Update(loginCompletedMsg{
		owner: d,
		err:   errors.New("bad\x1b]52;c;ZXZpbA==\x07\x1b[31mred\x1b[0m\u009b2J\r\nline"),
	})
	require.Equal(t, loginStepError, d.step)

	raw := d.View()
	assert.NotContains(t, raw, "\x1b]52;")
	assert.NotContains(t, raw, "\x07")
	assert.NotContains(t, raw, "\u009b")
	assert.NotContains(t, raw, "\r")
	plain := ansi.Strip(raw)
	assert.Contains(t, plain, "bad")
	assert.Contains(t, plain, "red")
	assert.Contains(t, plain, "line")
	d.Close()
}

func TestLoginDialog_CancelPreventsQueuedBrowserLaunchAndReportsPendingCopy(t *testing.T) {
	t.Parallel()
	flow := newFakeLoginFlow("https://auth.openai.com/oauth/authorize?state=safe")
	d := NewLoginDialog(
		t.Context(),
		chatgptTestProvider(&LoginStatus{}, func(context.Context) (LoginFlow, error) { return flow, nil }),
	).(*loginDialog)
	d.SetSize(75, 20)
	startDialogToAuthorizing(t, d)
	_, _ = d.Update(tea.KeyPressMsg{Code: 'p', Text: "p"})
	_, copyCmd := d.Update(tea.KeyPressMsg{Code: 'c', Text: "c"})
	require.NotNil(t, copyCmd)
	plain := normalizeDialogView(d.View())
	assert.Contains(t, plain, "Copying")
	assert.NotContains(t, plain, "Copied")

	_, browser := d.Update(tea.KeyPressMsg{Code: 'o', Text: "o"})
	require.NotNil(t, browser)
	_, _ = d.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	result := browser().(loginBrowserOpenedMsg)
	require.ErrorIs(t, result.err, context.Canceled)
	assert.Zero(t, flow.browserCalls.Load())
}
