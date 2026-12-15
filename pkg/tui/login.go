package tui

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/docker/docker-agent/pkg/chatgpt"
	"github.com/docker/docker-agent/pkg/environment"
	"github.com/docker/docker-agent/pkg/model/provider/contracts"
	"github.com/docker/docker-agent/pkg/tui/components/notification"
	"github.com/docker/docker-agent/pkg/tui/core"
	"github.com/docker/docker-agent/pkg/tui/dialog"
	"github.com/docker/docker-agent/pkg/tui/messages"
)

// chatgptLoginFlow adapts *chatgpt.LoginSession to dialog.LoginFlow so the
// dialog package stays decoupled from concrete provider implementations.
type chatgptLoginFlow struct {
	session *chatgpt.LoginSession
}

func (f *chatgptLoginFlow) AuthURL() string {
	return f.session.AuthURL
}

func (f *chatgptLoginFlow) OpenBrowser(ctx context.Context) error {
	return f.session.OpenBrowser(ctx)
}

func (f *chatgptLoginFlow) Wait(ctx context.Context) (dialog.LoginOutcome, error) {
	return chatgptLoginOutcome(f.session.Wait(ctx))
}

func (f *chatgptLoginFlow) Cancel() (dialog.LoginOutcome, error) {
	return chatgptLoginOutcome(f.session.Cancel())
}

func chatgptLoginOutcome(result *chatgpt.LoginResult, err error) (dialog.LoginOutcome, error) {
	if err != nil {
		return dialog.LoginOutcome{}, err
	}
	return dialog.LoginOutcome{
		AccountLabel: formatChatGPTAccountLabel(result.Email, result.Plan),
	}, nil
}

func (f *chatgptLoginFlow) Close() error {
	return f.session.Close()
}

func formatChatGPTAccountLabel(email, plan string) string {
	email = strings.TrimSpace(email)
	plan = strings.TrimSpace(plan)
	switch {
	case email != "" && plan != "":
		return fmt.Sprintf("%s (%s)", email, plan)
	case email != "":
		return email
	case plan != "":
		return plan + " plan"
	default:
		return ""
	}
}

func chatgptProcessEnvOverrideActive() bool {
	for _, key := range environment.LookupNames(chatgpt.TokenEnvVar) {
		if os.Getenv(key) != "" {
			return true
		}
	}
	return false
}

func chatgptLoginStatus() dialog.LoginStatus {
	status := dialog.LoginStatus{
		EnvOverrideActive: chatgptProcessEnvOverrideActive(),
	}
	// LoadSnapshot reads the atomically persisted credentials file without
	// waiting on storeMu, so opening /login never blocks behind an in-flight
	// network token refresh.
	creds, err := chatgpt.LoadSnapshot()
	switch {
	case err == nil:
		status.SignedIn = true
		status.AccountLabel = formatChatGPTAccountLabel(creds.Email, creds.Plan)
	case !errors.Is(err, chatgpt.ErrNotLoggedIn):
		status.Corrupt = true
	}
	return status
}

// defaultLoginProviders returns the authentication providers currently
// supported by /login. Today only the existing legacy ChatGPT/Codex OAuth flow
// is implemented.
func defaultLoginProviders() []dialog.LoginProvider {
	return []dialog.LoginProvider{
		{
			ID:           chatgpt.ProviderName,
			Name:         "ChatGPT",
			CallbackNote: "Callback listens on http://localhost:1455/auth/callback on this host. Browser launch is optional, but in SSH sessions the browser completing sign-in must be able to reach localhost:1455 (for example via port forwarding).",
			EffectNote:   "Credentials are saved locally and take effect on the next request using the stored ChatGPT login (unless overridden by CHATGPT_OAUTH_TOKEN or a model's token_key).",
			Status:       chatgptLoginStatus,
			Start: func(ctx context.Context) (dialog.LoginFlow, error) {
				session, err := chatgpt.StartLogin(ctx)
				if err != nil {
					return nil, err
				}
				return &chatgptLoginFlow{session: session}, nil
			},
		},
	}
}

func (m *appModel) loginProviders() []dialog.LoginProvider {
	if m.loginProvidersFn != nil {
		return m.loginProvidersFn()
	}
	return m.withChatGPTTokenStatus(defaultLoginProviders())
}

func (m *appModel) withChatGPTTokenStatus(providers []dialog.LoginProvider) []dialog.LoginProvider {
	models := m.application.CurrentModelConfigs()
	ctx := m.loginContext()
	for i := range providers {
		if providers[i].ID != chatgpt.ProviderName {
			continue
		}
		status := providers[i].Status
		providers[i].Status = func() dialog.LoginStatus {
			s := status()
			lookupCtx, cancel := context.WithTimeout(ctx, time.Second)
			defer cancel()
			s.EnvOverrideActive = chatgptExplicitOverride(lookupCtx, models)
			return s
		}
	}
	return providers
}

func chatgptExplicitOverride(ctx context.Context, models []contracts.Config) bool {
	var env environment.Provider
	var chatgptModel bool
	for _, model := range models {
		env = cmp.Or(env, model.Env)
		if model.ModelConfig.Provider != chatgpt.ProviderName || model.ModelOptions.Gateway() != "" || model.Env == nil {
			continue
		}
		chatgptModel = true
		if environment.GetExplicitCredential(ctx, model.Env, cmp.Or(model.ModelConfig.TokenKey, chatgpt.TokenEnvVar)) {
			return true
		}
	}
	if chatgptModel {
		return false
	}
	if env == nil {
		env = environment.NewDefaultProvider()
	}
	return environment.GetExplicitCredential(ctx, env, chatgpt.TokenEnvVar)
}

func (m *appModel) loginContext() context.Context {
	if m.loginCtx != nil {
		return m.loginCtx
	}
	return m.ctx()
}

func (m *appModel) handleOpenLoginDialog(providerArg string, opts ...dialog.LoginDialogOption) (tea.Model, tea.Cmd) {
	if m.cassetteMode {
		return m, notification.InfoCmd("/login is disabled during session recording and cassette replay.")
	}
	if m.application.IsRemoteRuntime() {
		return m, notification.InfoCmd("/login only stores local credentials on this machine and cannot authenticate a remote runtime session.")
	}
	if m.dialogMgr.HasDialog(dialog.IsLoginDialog) {
		return m, nil
	}

	providers := m.loginProviders()
	if len(providers) == 0 {
		return m, notification.ErrorCmd("No interactive login providers are available.")
	}

	requested := strings.TrimSpace(providerArg)
	selected := providers[0]
	if requested != "" {
		found := false
		supported := make([]string, 0, len(providers))
		for _, p := range providers {
			supported = append(supported, p.ID)
			if strings.EqualFold(p.ID, requested) {
				selected = p
				found = true
			}
		}
		if !found {
			return m, notification.ErrorCmd(fmt.Sprintf(
				"Unsupported login provider %q (supported: %s)",
				requested,
				strings.Join(supported, ", "),
			))
		}
	}

	if environment.InSandbox() {
		selected.CallbackNote = "From the browser host, forward localhost:1455 to 127.0.0.1:1455 in the sandbox over SSH, then copy and open the authorization URL."
	}
	d := dialog.NewLoginDialog(m.loginContext(), selected, slices.Concat(m.loginDialogOpts, opts)...)
	return m, core.CmdHandler(dialog.OpenDialogMsg{Model: d})
}

func skippedStartupText(count int) string {
	return fmt.Sprintf("Skipped %d queued startup prompt(s).", count)
}

func skippedStartupPrompts(count int) tea.Cmd {
	if count == 0 {
		return nil
	}
	return notification.InfoCmd(skippedStartupText(count))
}

func startupDialogCommand(cmd tea.Cmd, sessionID string, count int) tea.Cmd {
	// Discard only the startup arguments. A later editor send can still be waiting.
	finish := core.CmdHandler(messages.StartupPromptsMsg{SessionID: sessionID})
	discard := tea.Sequence(skippedStartupPrompts(count), finish)
	if cmd == nil {
		return discard
	}
	return func() tea.Msg {
		msg := cmd()
		if open, ok := msg.(dialog.OpenDialogMsg); ok {
			dialog.SetLoginDiscardCommand(open.Model, discard)
			return startupDialogMsg{sessionID: sessionID, count: count, open: open}
		}
		if notice, ok := msg.(notification.ShowMsg); ok && count > 0 {
			notice.Text += " " + skippedStartupText(count)
			msg = notice
		}
		return tea.Sequence(core.CmdHandler(msg), finish)()
	}
}
