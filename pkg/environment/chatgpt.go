package environment

import (
	"context"
	"errors"
	"log/slog"

	"github.com/docker/docker-agent/pkg/chatgpt"
)

// chatGPTLoginProvider exposes the stored ChatGPT account login as the
// virtual CHATGPT_OAUTH_TOKEN variable. Serving the credential through the
// standard source chain lets every env-var-driven consumer (credential
// detection, doctor, first_available, model preflight, the chatgpt model
// provider itself) treat the browser login exactly like an API key, while
// still allowing an explicit CHATGPT_OAUTH_TOKEN from an earlier source
// (e.g. the OS environment) to win.
// chatGPTLoginSourceName labels the stored-login source in the default chain
// so diagnostics can report where the credential came from.
const chatGPTLoginSourceName = "chatgpt-login"

type chatGPTLoginProvider struct {
	token func(context.Context) (string, error)
}

// NewChatGPTLoginProvider returns the provider serving CHATGPT_OAUTH_TOKEN
// from the stored ChatGPT account login. The access token is refreshed
// transparently when it is close to expiry.
func NewChatGPTLoginProvider() Provider {
	return chatGPTLoginProvider{token: chatgpt.AccessToken}
}

// NewStoredChatGPTLoginProvider returns the provider serving
// CHATGPT_OAUTH_TOKEN from the stored login exactly as saved: it never
// refreshes an expiring token nor rewrites the credentials file. Diagnostics
// that must leave stored credentials untouched use it.
func NewStoredChatGPTLoginProvider() Provider {
	return chatGPTLoginProvider{token: func(context.Context) (string, error) {
		return chatgpt.StoredAccessToken()
	}}
}

type (
	credentialPresenceKey struct{}
	skipChatGPTLoginKey   struct{}
)

// WithoutChatGPTLogin skips the virtual token while still resolving explicit
// credentials, including secret references.
func WithoutChatGPTLogin(ctx context.Context) context.Context {
	return context.WithValue(ctx, skipChatGPTLoginKey{}, true)
}

func credentialPresenceOnly(ctx context.Context) bool {
	return ctx.Value(credentialPresenceKey{}) != nil
}

// GetExplicitCredential reports whether a local source configures a value.
// It skips stored login and external credential resolution.
func GetExplicitCredential(ctx context.Context, env Provider, name string) bool {
	value, _ := env.Get(context.WithValue(ctx, credentialPresenceKey{}, true), name)
	return value != ""
}

func (p chatGPTLoginProvider) Get(ctx context.Context, name string) (string, bool) {
	if name != chatgpt.TokenEnvVar || credentialPresenceOnly(ctx) || ctx.Value(skipChatGPTLoginKey{}) != nil {
		return "", false
	}
	token, err := p.token(ctx)
	if err != nil {
		if !errors.Is(err, chatgpt.ErrNotLoggedIn) {
			slog.DebugContext(ctx, "ChatGPT login could not supply an access token", "error", err)
		}
		return "", false
	}
	return token, true
}
