package tui

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"go/parser"
	"go/token"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/app"
	"github.com/docker/docker-agent/pkg/chatgpt"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/environment"
	"github.com/docker/docker-agent/pkg/model/provider/contracts"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tui/components/notification"
	"github.com/docker/docker-agent/pkg/tui/dialog"
	"github.com/docker/docker-agent/pkg/tui/messages"
	"github.com/docker/docker-agent/pkg/tui/recorder"
)

type remoteStubRuntime struct {
	stubRuntime
}

func (remoteStubRuntime) IsRemoteRuntime() bool { return true }

type recordingLogHandler struct {
	mu      sync.Mutex
	entries []string
}

func (h *recordingLogHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h *recordingLogHandler) Handle(_ context.Context, r slog.Record) error {
	var b strings.Builder
	b.WriteString(r.Message)
	r.Attrs(func(a slog.Attr) bool {
		b.WriteByte(' ')
		b.WriteString(a.Key)
		b.WriteByte('=')
		b.WriteString(a.Value.String())
		return true
	})
	h.mu.Lock()
	defer h.mu.Unlock()
	h.entries = append(h.entries, b.String())
	return nil
}

func (h *recordingLogHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *recordingLogHandler) WithGroup(string) slog.Handler      { return h }

func (h *recordingLogHandler) text() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return strings.Join(h.entries, "\n")
}

func newLoginTestModel(t *testing.T, rt interface{ IsRemoteRuntime() bool }, opts ...Option) (*appModel, *session.Session, session.Store) {
	t.Helper()
	store := session.NewInMemorySessionStore()
	sess := session.New()
	require.NoError(t, store.AddSession(t.Context(), sess))

	var a *app.App
	if rt != nil && rt.IsRemoteRuntime() {
		a = app.New(t.Context(), remoteStubRuntime{}, sess)
	} else {
		a = app.New(t.Context(), storeRuntime{store: store}, sess)
	}
	m := New(t.Context(), nil, a, t.TempDir(), func() {}, opts...).(*appModel)
	m.loginDialogOpts = []dialog.LoginDialogOption{
		dialog.WithLoginClipboardWriter(func(string) error { return nil }),
	}
	_, _ = m.Update(tea.WindowSizeMsg{Width: 120, Height: 40})
	return m, sess, store
}

type fakeTUILoginFlow struct {
	authURL    string
	browserErr error
	waitCh     chan struct {
		outcome dialog.LoginOutcome
		err     error
	}
	closed atomic.Int32
}

func (f *fakeTUILoginFlow) AuthURL() string { return f.authURL }
func (f *fakeTUILoginFlow) OpenBrowser(context.Context) error {
	return f.browserErr
}

func (f *fakeTUILoginFlow) Wait(ctx context.Context) (dialog.LoginOutcome, error) {
	select {
	case res := <-f.waitCh:
		return res.outcome, res.err
	case <-ctx.Done():
		return dialog.LoginOutcome{}, ctx.Err()
	}
}

func (f *fakeTUILoginFlow) Cancel() (dialog.LoginOutcome, error) {
	f.closed.Add(1)
	return dialog.LoginOutcome{}, context.Canceled
}

func (f *fakeTUILoginFlow) Close() error {
	f.closed.Add(1)
	return nil
}

func makeFakeJWT(t *testing.T, email, accountID, plan string) string {
	t.Helper()
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`))
	payload, err := json.Marshal(map[string]any{
		"email": email,
		"exp":   time.Now().Add(time.Hour).Unix(),
		"https://api.openai.com/auth": map[string]any{
			"chatgpt_account_id": accountID,
			"chatgpt_plan_type":  plan,
		},
	})
	require.NoError(t, err)
	return header + "." + base64.RawURLEncoding.EncodeToString(payload) + ".sig"
}

func openLoginToAuthorizing(t *testing.T, m *appModel, provider string) tea.Cmd {
	t.Helper()
	_, openCmd := m.Update(messages.OpenLoginDialogMsg{Provider: provider})
	var waitCmd tea.Cmd
	for _, msg := range drainNonTick(openCmd) {
		_, nextCmd := m.Update(msg)
		for _, sub := range drainNonTick(nextCmd) {
			_, cmd := m.Update(sub)
			if cmd != nil {
				waitCmd = cmd
			}
		}
	}
	return waitCmd
}

func TestLoginCommand_RemoteRuntimeRejectedHonestly(t *testing.T) {
	t.Parallel()

	m, sess, _ := newLoginTestModel(t, remoteStubRuntime{})

	_, cmd := m.Update(messages.OpenLoginDialogMsg{})
	require.NotNil(t, cmd)
	msgs := collectMsgs(cmd)

	assert.False(t, m.dialogMgr.Open(), "remote runtime must not open a local login dialog")
	var gotNotif string
	for _, msg := range msgs {
		if n, ok := msg.(notification.ShowMsg); ok {
			gotNotif = n.Text
		}
	}
	assert.Contains(t, gotNotif, "remote runtime")
	assert.Empty(t, sess.Messages, "login command must never append to session messages")
}

func TestLoginCommand_LeanModeSilentlyDropsOpenLoginDialog(t *testing.T) {
	t.Parallel()

	var started atomic.Int32
	m, sess, _ := newLoginTestModel(t, nil, WithLeanMode())
	m.loginProvidersFn = func() []dialog.LoginProvider {
		return []dialog.LoginProvider{{
			ID:     "chatgpt",
			Name:   "ChatGPT",
			Status: func() dialog.LoginStatus { return dialog.LoginStatus{} },
			Start: func(context.Context) (dialog.LoginFlow, error) {
				started.Add(1)
				return &fakeTUILoginFlow{authURL: "https://auth.openai.com/oauth/authorize?state=lean"}, nil
			},
		}}
	}

	for _, msg := range []messages.OpenLoginDialogMsg{{}, {Provider: "chatgpt"}} {
		_, cmd := m.Update(msg)
		assert.Nil(t, cmd, "lean mode must silently drop OpenLoginDialogMsg")
		assert.False(t, m.dialogMgr.Open(), "lean mode must never open a hidden login dialog")
	}
	assert.Zero(t, started.Load(), "lean mode must never start an OAuth listener")
	assert.Empty(t, sess.Messages)
}

func TestLoginCommand_CassetteModeBlocksDialogAndKeepsRecordingInSync(t *testing.T) {
	t.Parallel()

	var started atomic.Int32
	m, sess, _ := newLoginTestModel(t, nil, WithCassetteMode())
	m.loginProvidersFn = func() []dialog.LoginProvider {
		return []dialog.LoginProvider{{
			ID:     "chatgpt",
			Name:   "ChatGPT",
			Status: func() dialog.LoginStatus { return dialog.LoginStatus{} },
			Start: func(context.Context) (dialog.LoginFlow, error) {
				started.Add(1)
				return &fakeTUILoginFlow{authURL: "https://auth.openai.com/oauth/authorize?state=cassettesecret"}, nil
			},
		}}
	}

	// Direct message (used by slash command, tab completion, and command palette) shows notice and opens no dialog.
	_, cmd := m.Update(messages.OpenLoginDialogMsg{Provider: "chatgpt"})
	require.NotNil(t, cmd)
	var gotNotif string
	for _, msg := range collectMsgs(cmd) {
		if n, ok := msg.(notification.ShowMsg); ok {
			gotNotif = n.Text
		}
	}
	assert.Contains(t, gotNotif, "recording")
	assert.False(t, m.dialogMgr.Open())
	assert.Zero(t, started.Load())

	// Command palette /login item also stays blocked in cassette mode.
	var loginAction tea.Cmd
	for _, cat := range m.commandCategories() {
		for _, item := range cat.Commands {
			if item.SlashCommand == "/login" && item.Execute != nil {
				loginAction = item.Execute("")
			}
		}
	}
	require.NotNil(t, loginAction)
	for _, msg := range drainNonTick(loginAction) {
		_, paletteCmd := m.Update(msg)
		for _, sub := range drainNonTick(paletteCmd) {
			if n, ok := sub.(notification.ShowMsg); ok {
				assert.Contains(t, n.Text, "recording")
			}
		}
	}
	assert.False(t, m.dialogMgr.Open())
	assert.Zero(t, started.Load())

	// Recording /login -> Enter -> Esc -> message keeps every keystroke in sync with no dropped keys or OAuth URLs.
	rec := recorder.New(m)
	_, _ = rec.Update(tea.WindowSizeMsg{Width: 120, Height: 40})

	sendKey := func(k tea.KeyPressMsg) {
		_, c := rec.Update(k)
		for _, sub := range drainNonTick(c) {
			_, subCmd := rec.Update(sub)
			for _, nested := range drainNonTick(subCmd) {
				_, _ = rec.Update(nested)
			}
		}
	}
	for _, r := range "/login" {
		sendKey(tea.KeyPressMsg{Code: r, Text: string(r)})
	}
	sendKey(tea.KeyPressMsg{Code: tea.KeyEnter})
	assert.False(t, m.dialogMgr.Open())
	assert.Zero(t, started.Load())

	sendKey(tea.KeyPressMsg{Code: tea.KeyEscape})
	for _, r := range "hello" {
		sendKey(tea.KeyPressMsg{Code: r, Text: string(r)})
	}
	_, _ = rec.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.Equal(c, []string{"hello"}, sess.GetLastUserMessages(2))
	}, 2*time.Second, 10*time.Millisecond, "the follow-up should reach chat without submitting /login")

	generated := rec.GenerateTest(recorder.GenerateOptions{
		TestName:     "TestRecordedCassetteLogin",
		AgentFile:    "basic.yaml",
		CassettePath: "cassette.yaml",
	})
	_, err := parser.ParseFile(token.NewFileSet(), "generated_test.go", generated, parser.ParseComments)
	require.NoError(t, err)
	assert.Contains(t, generated, "tui.WithCassetteMode()")
	assert.Contains(t, generated, `Type("/login")`)
	assert.Contains(t, generated, "Press(tea.KeyEscape)")
	assert.Contains(t, generated, `Type("hello").`)
	assert.Contains(t, generated, "Enter()")
	assert.NotContains(t, generated, "cassettesecret")
	assert.NotContains(t, generated, "auth.openai.com")
}

func TestLoginCommand_UnsupportedProviderReturnsClearError(t *testing.T) {
	t.Parallel()

	m, sess, _ := newLoginTestModel(t, nil)

	_, cmd := m.Update(messages.OpenLoginDialogMsg{Provider: "google"})
	require.NotNil(t, cmd)
	msgs := collectMsgs(cmd)

	assert.False(t, m.dialogMgr.Open())
	var gotNotif string
	for _, msg := range msgs {
		if n, ok := msg.(notification.ShowMsg); ok {
			gotNotif = n.Text
		}
	}
	assert.Contains(t, gotNotif, "Unsupported login provider")
	assert.Contains(t, gotNotif, "chatgpt")
	assert.Empty(t, sess.Messages)
}

func TestLoginCommand_ComposedViewHasOSC8AndReconstructsExactURLInPlainView(t *testing.T) {
	t.Parallel()

	// Production-length (~444-char) OAuth authorize URL.
	const authURL = "https://auth.openai.com/oauth/authorize?response_type=code&client_id=app_EMoamEEZ73f0CkXaXp7hrann&redirect_uri=http%3A%2F%2Flocalhost%3A1455%2Fauth%2Fcallback&scope=openid+profile+email+offline_access&code_challenge=E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM&code_challenge_method=S256&id_token_add_organizations=true&codex_cli_simplified_flow=true&originator=codex_cli_rs&state=composedframeexactstate990123456789abcdef0123456789abcdef0123456789abcdef01234567"
	require.GreaterOrEqual(t, len(authURL), 440)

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

			m, _, _ := newLoginTestModel(t, nil)
			_, _ = m.Update(tea.WindowSizeMsg{Width: tc.width, Height: tc.height})

			flow := &fakeTUILoginFlow{
				authURL: authURL,
				waitCh: make(chan struct {
					outcome dialog.LoginOutcome
					err     error
				}, 1),
			}
			m.loginProvidersFn = func() []dialog.LoginProvider {
				return []dialog.LoginProvider{{
					ID:           "chatgpt",
					Name:         "ChatGPT",
					CallbackNote: "Callback listens on http://localhost:1455/auth/callback on this host.",
					Status:       func() dialog.LoginStatus { return dialog.LoginStatus{} },
					Start:        func(context.Context) (dialog.LoginFlow, error) { return flow, nil },
				}}
			}

			openLoginToAuthorizing(t, m, "chatgpt")
			require.True(t, m.dialogMgr.Open())

			// Standard composed view uses normal mouse reporting and carries OSC 8 hyperlinks.
			modalView := m.View()
			assert.Equal(t, tea.MouseModeAllMotion, modalView.MouseMode)
			assert.Contains(t, modalView.Content, "\x1b]8;id=login-auth-url;"+authURL, "composed modal frame must contain OSC 8 hyperlink")
			assert.Contains(t, modalView.Content, "\x1b]8;;", "composed modal frame must reset OSC 8 hyperlink")

			// Trigger a multi-line warning notification that would otherwise overlap the bottom rows at 60x16.
			_, _ = m.Update(notification.ShowMsg{
				Text: "Background warning line one\nBackground warning line two",
				Type: notification.TypeWarning,
			})

			// Enter borderless plain copy view via 'p'.
			_, _ = m.Update(tea.KeyPressMsg{Code: 'p', Text: "p"})
			plainView := m.View()
			assert.Equal(t, tea.MouseModeNone, plainView.MouseMode, "plain copy view must disable mouse reporting for native terminal drag-select")
			assert.Contains(t, plainView.Content, "\x1b]8;id=login-auth-url;"+authURL, "composed plain copy view must preserve OSC 8 hyperlink")

			// Reconstruct the exact URL directly from the composed full-screen frame despite the active notification.
			lines := strings.Split(ansi.Strip(plainView.Content), "\n")
			startIdx := -1
			for i, line := range lines {
				if strings.HasPrefix(line, "https://auth.openai.com/oauth/authorize") {
					startIdx = i
					break
				}
			}
			require.GreaterOrEqual(t, startIdx, 0, "URL must start at column 0 in composed plain copy view")

			var reconstructed strings.Builder
			var helpFound bool
			for i := startIdx; i < len(lines); i++ {
				line := lines[i]
				if strings.Contains(line, "p dialog") {
					helpFound = true
					assert.Contains(t, line, "Esc cancel")
					break
				}
				assert.NotContains(t, line, "│", "plain copy rows must have no borders")
				assert.NotContains(t, line, "╭", "plain copy rows must have no borders")
				assert.NotContains(t, line, "Background warning", "notifications must not overwrite plain copy URL rows")
				reconstructed.WriteString(strings.TrimRight(line, " "))
			}
			assert.True(t, helpFound, "plain copy help line must be unobstructed")
			assert.Equal(t, authURL, reconstructed.String(), "exact URL must reconstruct cleanly from composed frame")

			// Exiting plain copy view restores normal mouse reporting.
			_, _ = m.Update(tea.KeyPressMsg{Code: 'p', Text: "p"})
			assert.Equal(t, tea.MouseModeAllMotion, m.View().MouseMode)

			m.cleanupAll()
		})
	}
}

func TestLoginCommand_OpensDialogAndKeepsSecretsAndURLsOutOfHistoryAndLogs(t *testing.T) {
	const (
		secretAuthURL = "https://auth.openai.com/oauth/authorize?state=supersecretstate999&code_challenge=challenge999"
		fakeToken     = "eyJhbGciOiJub25lIn0.SECRET_TOKEN_PAYLOAD.sig"
	)

	logRec := &recordingLogHandler{}
	prevLogger := slog.Default()
	slog.SetDefault(slog.New(logRec))
	t.Cleanup(func() { slog.SetDefault(prevLogger) })

	m, sess, store := newLoginTestModel(t, nil)

	flow := &fakeTUILoginFlow{
		authURL:    secretAuthURL,
		browserErr: errors.New("xdg-open not found"),
		waitCh: make(chan struct {
			outcome dialog.LoginOutcome
			err     error
		}, 1),
	}
	var copied string
	m.loginDialogOpts = []dialog.LoginDialogOption{
		dialog.WithLoginClipboardWriter(func(s string) error {
			copied = s
			return nil
		}),
	}
	m.loginProvidersFn = func() []dialog.LoginProvider {
		return []dialog.LoginProvider{{
			ID:           "chatgpt",
			Name:         "ChatGPT",
			CallbackNote: "Callback listens on http://localhost:1455/auth/callback.",
			Status:       func() dialog.LoginStatus { return dialog.LoginStatus{} },
			Start: func(context.Context) (dialog.LoginFlow, error) {
				return flow, nil
			},
		}}
	}

	// Invoke /login with no argument -> starts the single provider directly.
	waitCmd := openLoginToAuthorizing(t, m, "")
	require.True(t, m.dialogMgr.Open())
	require.True(t, dialog.IsLoginDialog(m.dialogMgr.TopDialog()))
	require.NotNil(t, waitCmd)
	assert.Contains(t, ansi.Strip(m.dialogMgr.View()), "supersecretstate999")

	// Try opening browser (fails) and copying URL.
	_, oCmd := m.Update(tea.KeyPressMsg{Code: 'o', Text: "o"})
	for _, msg := range drainNonTick(oCmd) {
		_, _ = m.Update(msg)
	}
	_, cCmd := m.Update(tea.KeyPressMsg{Code: 'c', Text: "c"})
	for _, msg := range drainNonTick(cCmd) {
		_, _ = m.Update(msg)
	}
	assert.Equal(t, secretAuthURL, copied)

	// Complete login.
	flow.waitCh <- struct {
		outcome dialog.LoginOutcome
		err     error
	}{outcome: dialog.LoginOutcome{AccountLabel: "user@example.com (plus)"}}
	doneMsg := waitCmd()
	_, _ = m.Update(doneMsg)
	assert.Contains(t, ansi.Strip(m.dialogMgr.View()), "Signed in as user@example.com (plus)")

	// Close dialog.
	_, closeCmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	for _, msg := range drainNonTick(closeCmd) {
		_, _ = m.Update(msg)
	}
	assert.False(t, m.dialogMgr.Open())

	// Session messages and persisted session store remain completely clean.
	assert.Empty(t, sess.Messages, "login must not add messages to in-memory session")
	stored, err := store.GetSession(t.Context(), sess.ID)
	require.NoError(t, err)
	assert.Empty(t, stored.Messages, "login must not persist any messages to session store")

	// Logs must never contain the authorization URL, state, or tokens.
	logs := logRec.text()
	assert.NotContains(t, logs, secretAuthURL)
	assert.NotContains(t, logs, "supersecretstate999")
	assert.NotContains(t, logs, fakeToken)
}

func TestLoginCommand_HiddenPanePurgesCachedOAuthFrameAfterDismissal(t *testing.T) {
	t.Parallel()

	const secretAuthURL = "https://auth.openai.com/oauth/authorize?state=hiddencachesecret88&code_challenge=hiddenchallenge88"
	m, _, _ := newLoginTestModel(t, nil)
	flow := &fakeTUILoginFlow{
		authURL: secretAuthURL,
		waitCh: make(chan struct {
			outcome dialog.LoginOutcome
			err     error
		}, 1),
	}
	m.loginProvidersFn = func() []dialog.LoginProvider {
		return []dialog.LoginProvider{{
			ID:     "chatgpt",
			Name:   "ChatGPT",
			Status: func() dialog.LoginStatus { return dialog.LoginStatus{} },
			Start:  func(context.Context) (dialog.LoginFlow, error) { return flow, nil },
		}}
	}

	openLoginToAuthorizing(t, m, "chatgpt")
	rendered := ansi.Strip(m.View().Content)
	require.Contains(t, rendered, "hiddencachesecret88")
	require.True(t, m.view.sensitive)

	// Simulate tmux pane becoming hidden, then dismiss the login dialog while hidden.
	m.view.paneHidden = true
	_, escCmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEsc})
	for _, msg := range drainNonTick(escCmd) {
		_, _ = m.Update(msg)
	}
	require.False(t, m.dialogMgr.Open())

	logout := dialog.NewLogoutDialog(t.Context(), dialog.LoginProvider{ID: "chatgpt", Name: "ChatGPT"})
	_, _ = m.Update(dialog.OpenDialogMsg{Model: logout})
	require.True(t, m.dialogMgr.HasDialog(dialog.IsLogoutDialog))

	// A replacement auth dialog must not keep the dismissed login frame alive.
	viewAfterDismiss := ansi.Strip(m.View().Content)
	assert.NotContains(t, viewAfterDismiss, "hiddencachesecret88")
	assert.NotContains(t, viewAfterDismiss, "hiddenchallenge88")
	assert.NotContains(t, viewAfterDismiss, "auth.openai.com")

	m.cleanupAll()
}

type listenerTUILoginFlow struct {
	*fakeTUILoginFlow

	listener net.Listener
}

func (f *listenerTUILoginFlow) Cancel() (dialog.LoginOutcome, error) {
	_ = f.listener.Close()
	return f.fakeTUILoginFlow.Cancel()
}

func (f *listenerTUILoginFlow) Close() error {
	_ = f.listener.Close()
	return f.fakeTUILoginFlow.Close()
}

func TestLoginCommand_ParentContextShutdownCancelsStartingAndWaitingLogin(t *testing.T) {
	t.Parallel()

	t.Run("cancels during startup before loginStartedMsg is delivered", func(t *testing.T) {
		t.Parallel()

		parentCtx, cancelParent := context.WithCancel(t.Context())
		defer cancelParent()

		store := session.NewInMemorySessionStore()
		sess := session.New()
		require.NoError(t, store.AddSession(t.Context(), sess))
		a := app.New(parentCtx, storeRuntime{store: store}, sess)
		m := New(parentCtx, nil, a, t.TempDir(), func() {}).(*appModel)
		_, _ = m.Update(tea.WindowSizeMsg{Width: 120, Height: 40})

		ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
		require.NoError(t, err)
		addr := ln.Addr().String()

		startEntered := make(chan struct{})
		releaseStart := make(chan struct{})
		flow := &listenerTUILoginFlow{
			fakeTUILoginFlow: &fakeTUILoginFlow{
				authURL: "https://auth.openai.com/oauth/authorize?state=shutdownstart",
				waitCh: make(chan struct {
					outcome dialog.LoginOutcome
					err     error
				}, 1),
			},
			listener: ln,
		}
		m.loginProvidersFn = func() []dialog.LoginProvider {
			return []dialog.LoginProvider{{
				ID:     "chatgpt",
				Name:   "ChatGPT",
				Status: func() dialog.LoginStatus { return dialog.LoginStatus{} },
				Start: func(context.Context) (dialog.LoginFlow, error) {
					close(startEntered)
					<-releaseStart
					return flow, nil
				},
			}}
		}

		_, openCmd := m.Update(messages.OpenLoginDialogMsg{Provider: "chatgpt"})
		var initCmd tea.Cmd
		for _, msg := range drainNonTick(openCmd) {
			_, initCmd = m.Update(msg)
		}
		require.NotNil(t, initCmd)

		startDone := make(chan struct{})
		go func() {
			defer close(startDone)
			_ = drainNonTick(initCmd)
		}()

		<-startEntered
		cancelParent()
		close(releaseStart)
		<-startDone

		assert.GreaterOrEqual(t, flow.closed.Load(), int32(1))
		rebound, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", addr)
		require.NoError(t, err, "port must be released on parent-context shutdown during startup")
		require.NoError(t, rebound.Close())
	})

	t.Run("cancels while waiting for OAuth callback", func(t *testing.T) {
		t.Parallel()

		parentCtx, cancelParent := context.WithCancel(t.Context())
		defer cancelParent()

		store := session.NewInMemorySessionStore()
		sess := session.New()
		require.NoError(t, store.AddSession(t.Context(), sess))
		a := app.New(parentCtx, storeRuntime{store: store}, sess)
		m := New(parentCtx, nil, a, t.TempDir(), func() {}).(*appModel)
		_, _ = m.Update(tea.WindowSizeMsg{Width: 120, Height: 40})

		ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
		require.NoError(t, err)
		addr := ln.Addr().String()

		flow := &listenerTUILoginFlow{
			fakeTUILoginFlow: &fakeTUILoginFlow{
				authURL: "https://auth.openai.com/oauth/authorize?state=shutdownwait",
				waitCh: make(chan struct {
					outcome dialog.LoginOutcome
					err     error
				}, 1),
			},
			listener: ln,
		}
		m.loginProvidersFn = func() []dialog.LoginProvider {
			return []dialog.LoginProvider{{
				ID:     "chatgpt",
				Name:   "ChatGPT",
				Status: func() dialog.LoginStatus { return dialog.LoginStatus{} },
				Start:  func(context.Context) (dialog.LoginFlow, error) { return flow, nil },
			}}
		}

		waitCmd := openLoginToAuthorizing(t, m, "chatgpt")
		require.NotNil(t, waitCmd)

		waitDone := make(chan tea.Msg, 1)
		go func() {
			waitDone <- waitCmd()
		}()

		cancelParent()

		select {
		case <-waitDone:
		case <-time.After(5 * time.Second):
			t.Fatal("Wait did not unblock on parent-context shutdown")
		}

		require.Eventually(t, func() bool {
			return flow.closed.Load() >= 1
		}, 2*time.Second, 10*time.Millisecond)

		rebound, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", addr)
		require.NoError(t, err, "port must be released on parent-context shutdown while waiting")
		require.NoError(t, rebound.Close())
	})
}

func TestLoginCommand_CleanupAllCancelsActiveLoginFlow(t *testing.T) {
	t.Parallel()

	m, _, _ := newLoginTestModel(t, nil)
	flow := &fakeTUILoginFlow{
		authURL: "https://auth.openai.com/oauth/authorize?state=quitcleanup",
		waitCh: make(chan struct {
			outcome dialog.LoginOutcome
			err     error
		}, 1),
	}
	m.loginProvidersFn = func() []dialog.LoginProvider {
		return []dialog.LoginProvider{{
			ID:     "chatgpt",
			Name:   "ChatGPT",
			Status: func() dialog.LoginStatus { return dialog.LoginStatus{} },
			Start:  func(context.Context) (dialog.LoginFlow, error) { return flow, nil },
		}}
	}

	openLoginToAuthorizing(t, m, "chatgpt")
	require.True(t, m.dialogMgr.Open())

	m.cleanupAll()
	require.Eventually(t, func() bool { return flow.closed.Load() == 1 }, time.Second, time.Millisecond)
	assert.False(t, m.dialogMgr.Open())
}

func TestLoginCommand_EndToEndChatGPTStatusAndEnvOverride(t *testing.T) {
	path := filepath.Join(t.TempDir(), "chatgpt-auth.json")
	restore := chatgpt.SetCredentialsPathForTests(path)
	t.Cleanup(restore)

	t.Setenv(chatgpt.TokenEnvVar, "")
	t.Setenv("DOCKER_AGENT_ENV_"+chatgpt.TokenEnvVar, "")

	status := chatgptLoginStatus()
	assert.False(t, status.SignedIn)
	assert.False(t, status.Corrupt)
	assert.False(t, status.EnvOverrideActive)

	require.NoError(t, os.WriteFile(path, []byte("{bad json"), 0o600))
	status = chatgptLoginStatus()
	assert.False(t, status.SignedIn)
	assert.True(t, status.Corrupt)

	tok := makeFakeJWT(t, "dev@example.com", "acc_99", "pro")
	payload, err := json.Marshal(chatgpt.Credentials{
		AccessToken: tok,
		Email:       "dev@example.com",
		Plan:        "pro",
		AccountID:   "acc_99",
		ExpiresAt:   time.Now().Add(time.Hour),
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, payload, 0o600))

	t.Setenv(chatgpt.TokenEnvVar, "explicit-override-token")
	status = chatgptLoginStatus()
	assert.True(t, status.SignedIn)
	assert.Equal(t, "dev@example.com (pro)", status.AccountLabel)
	assert.True(t, status.EnvOverrideActive)
	assert.NotContains(t, status.AccountLabel, tok)
	assert.NotContains(t, status.AccountLabel, "explicit-override-token")

	t.Setenv(chatgpt.TokenEnvVar, "")
	t.Setenv("DOCKER_AGENT_ENV_"+chatgpt.TokenEnvVar, "prefixed-override-token")
	assert.True(t, chatgptLoginStatus().EnvOverrideActive)
}

func TestLoginCommand_DisabledCommandsHidesLogin(t *testing.T) {
	t.Parallel()

	m, _, _ := newLoginTestModel(t, nil)
	WithDisabledCommands([]string{"/login"})(m)

	for _, cat := range m.commandCategories() {
		for _, item := range cat.Commands {
			assert.NotEqual(t, "/login", item.SlashCommand)
		}
	}
}

func TestLoginCommand_DefaultProvidersExposeOnlyLegacyChatGPT(t *testing.T) {
	t.Parallel()

	providers := defaultLoginProviders()
	require.Len(t, providers, 1)
	assert.Equal(t, chatgpt.ProviderName, providers[0].ID)
	assert.Equal(t, "ChatGPT", providers[0].Name)
	assert.Contains(t, providers[0].CallbackNote, "localhost:1455")
	assert.Contains(t, providers[0].CallbackNote, "SSH")
	assert.NotNil(t, providers[0].Status)
	assert.NotNil(t, providers[0].Start)

	assert.Equal(t, "a@b.com (plus)", formatChatGPTAccountLabel("a@b.com", "plus"))
	assert.Equal(t, "a@b.com", formatChatGPTAccountLabel("a@b.com", ""))
	assert.Equal(t, "pro plan", formatChatGPTAccountLabel("", "pro"))
	assert.Empty(t, formatChatGPTAccountLabel("", ""))
}

// drainNonTick executes tea.Cmd via collectMsgs and filters out spinner ticks.
func drainNonTick(cmd tea.Cmd) []tea.Msg {
	var out []tea.Msg
	for _, m := range collectMsgs(cmd) {
		if strings.Contains(fmt.Sprintf("%T", m), "loginTickMsg") {
			continue
		}
		out = append(out, m)
	}
	return out
}

func TestLoginCommand_ProvidesManualCallbackInDockerSandbox(t *testing.T) {
	t.Setenv("SANDBOX_VM_ID", "test-sandbox")
	m, _, _ := newLoginTestModel(t, nil)
	const authURL = "https://auth.openai.com/oauth/authorize?state=sandbox"
	m.loginProvidersFn = func() []dialog.LoginProvider {
		return []dialog.LoginProvider{{
			ID: "chatgpt", Name: "ChatGPT",
			Start: func(context.Context) (dialog.LoginFlow, error) {
				return &fakeTUILoginFlow{authURL: authURL}, nil
			},
		}}
	}
	require.NotNil(t, openLoginToAuthorizing(t, m, "chatgpt"))
	view := ansi.Strip(m.View().Content)
	assert.Contains(t, view, authURL)
	assert.Contains(t, view, "127.0.0.1:1455 in the sandbox")
}

func TestChatGPTExplicitOverrideUsesModelCredentialChain(t *testing.T) {
	envFile := filepath.Join(t.TempDir(), "credentials.env")
	require.NoError(t, os.WriteFile(envFile, []byte(environment.EnvOverridePrefix+"CUSTOM_TOKEN=test"), 0o600))
	explicit, err := environment.NewEnvFilesProvider([]string{envFile})
	require.NoError(t, err)
	model := contracts.Config{
		ModelConfig: latest.ModelConfig{Provider: chatgpt.ProviderName, TokenKey: "CUSTOM_TOKEN"},
		Env:         environment.NewChain(explicit, environment.NewChatGPTLoginProvider()),
	}
	assert.True(t, chatgptExplicitOverride(t.Context(), []contracts.Config{model}))

	credentials := filepath.Join(t.TempDir(), "credentials.json")
	require.NoError(t, os.WriteFile(credentials, []byte(`{"access_token":"stored-only"}`), 0o600))
	t.Cleanup(chatgpt.SetCredentialsPathForTests(credentials))
	model.ModelConfig.TokenKey = ""
	assert.False(t, chatgptExplicitOverride(t.Context(), []contracts.Config{model}))
}

func TestStartupLoginRejectsAttachments(t *testing.T) {
	t.Parallel()
	store := session.NewInMemorySessionStore()
	sess := session.New()
	a := app.New(t.Context(), storeRuntime{store: store}, sess,
		app.WithFirstMessage("/login chatgpt"),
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

func TestStartupLoginOnlyReleasesQueuedPromptsAfterSuccess(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		err    error
		cancel bool
	}{
		{name: "success"},
		{name: "failed", err: errors.New("sign-in failed")},
		{name: "cancelled", cancel: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			store := session.NewInMemorySessionStore()
			sess := session.New()
			a := app.New(t.Context(), storeRuntime{store: store}, sess,
				app.WithFirstMessage("/login chatgpt"), app.WithQueuedMessages([]string{"first task", "second task"}))
			m := New(t.Context(), nil, a, t.TempDir(), func() {}).(*appModel)
			_, _ = m.Update(tea.WindowSizeMsg{Width: 120, Height: 40})
			flow := &fakeTUILoginFlow{authURL: "https://auth.openai.com/oauth/authorize", waitCh: make(chan struct {
				outcome dialog.LoginOutcome
				err     error
			})}
			m.loginProvidersFn = func() []dialog.LoginProvider {
				return []dialog.LoginProvider{{
					ID: "chatgpt", Name: "ChatGPT",
					Start: func(context.Context) (dialog.LoginFlow, error) { return flow, tc.err },
				}}
			}

			initial := collectMsgs(m.resolveStartupCommand(a.StartupInput()))
			require.Len(t, initial, 1)
			require.IsType(t, startupCommandMsg{}, initial[0])
			_, openCmd := m.Update(initial[0])
			for _, msg := range drainNonTick(openCmd) {
				_, startCmd := m.Update(msg)
				for _, started := range drainNonTick(startCmd) {
					_, waitCmd := m.Update(started)
					if !tc.cancel && tc.err == nil {
						close(flow.waitCh)
						for _, finished := range drainNonTick(waitCmd) {
							_, _ = m.Update(finished)
						}
					}
				}
			}
			assert.Empty(t, sess.Messages)
			key := tea.KeyEnter
			if tc.cancel {
				key = tea.KeyEscape
			}
			_, closeCmd := m.Update(tea.KeyPressMsg{Code: key})
			var prompts []messages.StartupPromptsMsg
			var discarded bool
			for _, msg := range drainNonTick(closeCmd) {
				if prompt, ok := msg.(messages.StartupPromptsMsg); ok {
					prompts = append(prompts, prompt)
				}
				if notice, ok := msg.(notification.ShowMsg); ok && strings.Contains(notice.Text, "Skipped 2 queued startup") {
					discarded = true
				}
			}
			assert.Equal(t, tc.cancel || tc.err != nil, discarded)
			if tc.cancel || tc.err != nil {
				assert.Equal(t, []messages.StartupPromptsMsg{{SessionID: sess.ID}}, prompts)
			} else {
				assert.Equal(t, []messages.StartupPromptsMsg{{SessionID: sess.ID, Prompts: []string{"first task", "second task"}}}, prompts)
			}
		})
	}
}

func TestQueuedLoginHoldsFollowingStartupPrompts(t *testing.T) {
	t.Parallel()
	m, sess, _ := newLoginTestModel(t, nil)
	a := app.New(t.Context(), stubRuntime{}, sess, app.WithFirstMessage("hello"),
		app.WithQueuedMessages([]string{"second task", "/login chatgpt", "after login"}))
	msgs := collectMsgs(a.SendFirstMessage())
	require.Len(t, msgs, 1)
	assert.Equal(t, messages.StartupPromptsMsg{SessionID: sess.ID, Prompts: []string{"hello", "second task", "/login chatgpt", "after login"}}, msgs[0])
	_, cmd := m.Update(messages.StartupPromptsMsg{SessionID: sess.ID, Prompts: []string{"/login chatgpt", "after login"}})
	assert.Equal(t, startupCommandMsg{sessionID: sess.ID, command: messages.OpenLoginDialogMsg{Provider: "chatgpt"}, prompts: []string{"after login"}}, cmd())
}

func TestStartupLoginReportsDiscardedPromptsWhenUnavailable(t *testing.T) {
	t.Parallel()
	prompts := []string{"first task", "second task"}

	disabled, _, _ := newLoginTestModel(t, nil, WithDisabledCommands([]string{"/login"}))
	disabledCmd := disabled.resolveStartupCommand("/login", "", prompts)
	require.NotNil(t, disabledCmd)
	assert.Contains(t, collectMsgs(disabledCmd)[0].(notification.ShowMsg).Text, "Skipped 2 queued startup")

	remote, _, _ := newLoginTestModel(t, remoteStubRuntime{})
	_, remoteCmd := remote.Update(startupCommandMsg{sessionID: remote.application.Session().ID, command: messages.OpenLoginDialogMsg{}, prompts: prompts})
	notice := collectMsgs(remoteCmd)[0].(notification.ShowMsg)
	assert.Contains(t, notice.Text, "remote runtime")
	assert.Contains(t, notice.Text, "Skipped 2 queued startup")
}
