package environment

import (
	"context"
	"errors"
	"log/slog"

	"github.com/docker/docker-agent/pkg/chatgpt"
)

// chatGPTLoginSourceName labels the stored-login source in the default chain
// so diagnostics can report where the credential came from.
const chatGPTLoginSourceName = "chatgpt-login"

// errCredentialExpired marks a stored credential that is present but expired.
// The non-refreshing ChatGPT login provider returns it instead of a token.
var errCredentialExpired = errors.New("stored credential has expired")

// chatGPTLoginProvider exposes the stored ChatGPT account login as the
// virtual CHATGPT_OAUTH_TOKEN variable. Serving the credential through the
// standard source chain lets every env-var-driven consumer (credential
// detection, doctor, first_available, model preflight, the chatgpt model
// provider itself) treat the browser login exactly like an API key, while
// still allowing an explicit CHATGPT_OAUTH_TOKEN from an earlier source
// (e.g. the OS environment) to win.
type chatGPTLoginProvider struct {
	token func(context.Context) (string, error)
	// expired reports whether the stored login is past its real ExpiresAt,
	// not the early-refresh window that only the refreshing token path uses.
	// Only the non-refreshing provider knows: its token function then serves
	// nothing, so every credential check agrees the login is unusable while
	// Expired still lets diagnostics tell it apart from no login at all.
	expired func(context.Context) bool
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
// that must leave stored credentials untouched use it; an expired login is
// reported through Expired and supplies no token.
func NewStoredChatGPTLoginProvider() Provider {
	return chatGPTLoginProvider{
		token: func(context.Context) (string, error) {
			token, expired, err := chatgpt.StoredAccessTokenStatus()
			if err != nil {
				return "", err
			}
			if expired {
				return "", errCredentialExpired
			}
			return token, nil
		},
		expired: func(context.Context) bool {
			_, expired, err := chatgpt.StoredAccessTokenStatus()
			return err == nil && expired
		},
	}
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
		if !errors.Is(err, chatgpt.ErrNotLoggedIn) && !errors.Is(err, errCredentialExpired) {
			slog.DebugContext(ctx, "ChatGPT login could not supply an access token", "error", err)
		}
		return "", false
	}
	return token, true
}

// Expired reports whether the source holds a stored credential for name that
// is expired, and therefore no longer served by Get.
func (p chatGPTLoginProvider) Expired(ctx context.Context, name string) bool {
	return name == chatgpt.TokenEnvVar && p.expired != nil && p.expired(ctx)
}

// ExpiredCredential reports the source that holds an expired stored
// credential for name, when no source supplies a usable value for it.
// Diagnostics use it to tell "expired" apart from "not set".
func ExpiredCredential(ctx context.Context, sources []Source, name string) (source string, expired bool) {
	for _, candidate := range LookupNames(name) {
		for _, s := range sources {
			p, ok := s.Provider.(interface {
				Expired(ctx context.Context, name string) bool
			})
			if ok && p.Expired(ctx, candidate) {
				return s.Name, true
			}
		}
	}
	return "", false
}
