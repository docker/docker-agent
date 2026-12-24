package anthropic

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/environment"
	"github.com/docker/docker-agent/pkg/model/provider/options"
)

func TestNewClient_RequiresAPIKeyWhenNoAuthConfigured(t *testing.T) {
	t.Parallel()
	cfg := &latest.ModelConfig{Provider: "anthropic", Model: "claude-x"}
	_, err := NewClient(t.Context(), cfg, environment.NewMapEnvProvider(nil))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "ANTHROPIC_API_KEY environment variable is required")
}

func TestNewClient_WIFAuth_BypassesAPIKey(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	tokenPath := filepath.Join(dir, "token")
	require.NoError(t, os.WriteFile(tokenPath, []byte("jwt"), 0o600))

	cfg := &latest.ModelConfig{
		Provider: "anthropic",
		Model:    "claude-x",
		Auth: &latest.AuthConfig{
			Type: latest.AuthTypeWorkloadIdentityFederation,
			Federation: &latest.FederationAuthConfig{
				FederationRuleID: "fdrl_abc",
				OrganizationID:   "org",
				IdentityToken: &latest.IdentityTokenSourceConfig{
					File: tokenPath,
				},
			},
		},
	}

	client, err := NewClient(t.Context(), cfg, environment.NewMapEnvProvider(nil))
	require.NoError(t, err, "WIF auth must not require ANTHROPIC_API_KEY")
	require.NotNil(t, client)
}

// federationServer exchanges any identity token for "short-lived" and records
// the headers of the last model request.
type federationServer struct {
	*httptest.Server

	exchanges int
	headers   http.Header
}

func newFederationServer(t *testing.T) *federationServer {
	t.Helper()
	s := &federationServer{}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/oauth/token", func(w http.ResponseWriter, _ *http.Request) {
		s.exchanges++
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"short-lived","token_type":"Bearer","expires_in":3600}`))
	})
	mux.HandleFunc("POST /v1/messages", func(w http.ResponseWriter, r *http.Request) {
		s.headers = r.Header.Clone()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(textReply("msg_1", "ok")))
	})
	s.Server = httptest.NewServer(mux)
	t.Cleanup(s.Close)
	return s
}

func askWithFederation(t *testing.T, baseURL string) {
	t.Helper()
	client, err := NewClient(t.Context(), &latest.ModelConfig{
		Provider: "anthropic",
		Model:    "claude-x",
		BaseURL:  baseURL,
		Auth: &latest.AuthConfig{
			Type: latest.AuthTypeWorkloadIdentityFederation,
			Federation: &latest.FederationAuthConfig{
				FederationRuleID: "fdrl_abc",
				OrganizationID:   "org",
				IdentityToken:    &latest.IdentityTokenSourceConfig{Env: "OIDC_TOKEN"},
			},
		},
	}, environment.NewMapEnvProvider(map[string]string{"OIDC_TOKEN": "jwt"}))
	require.NoError(t, err)
	chatTurn(t, client, []chat.Message{user("hello")}, nil)
}

func TestNewClient_WIFAuth_IgnoresEnvironmentCredentials(t *testing.T) {
	for _, tc := range []struct{ name, variable, value string }{
		{"API key", "ANTHROPIC_API_KEY", "long-lived"},
		{"auth token", "ANTHROPIC_AUTH_TOKEN", "long-lived"},
		{"profile", "ANTHROPIC_PROFILE", "missing"},
		{"API key header", "ANTHROPIC_CUSTOM_HEADERS", "X-Api-Key: long-lived"},
		{"authorization header", "ANTHROPIC_CUSTOM_HEADERS", "Authorization: Bearer long-lived"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newFederationServer(t)
			t.Setenv("ANTHROPIC_BASE_URL", srv.URL)
			t.Setenv(tc.variable, tc.value)

			askWithFederation(t, "")

			assert.Equal(t, 1, srv.exchanges, "the identity token must be exchanged")
			assert.Equal(t, "Bearer short-lived", srv.headers.Get("Authorization"))
			assert.Empty(t, srv.headers.Get("X-Api-Key"))
		})
	}
}

func TestNewClient_WIFAuth_KeepsOtherEnvironmentSettings(t *testing.T) {
	fromEnv, fromConfig := newFederationServer(t), newFederationServer(t)
	t.Setenv("ANTHROPIC_BASE_URL", fromEnv.URL)
	t.Setenv("ANTHROPIC_CUSTOM_HEADERS", "X-Team: platform\nX-Route: a:b")

	askWithFederation(t, "")
	assert.Equal(t, 1, fromEnv.exchanges)
	assert.Equal(t, "platform", fromEnv.headers.Get("X-Team"))
	assert.Equal(t, "a:b", fromEnv.headers.Get("X-Route"))

	askWithFederation(t, fromConfig.URL)
	assert.Equal(t, 1, fromEnv.exchanges, "base_url must win over ANTHROPIC_BASE_URL")
	assert.Equal(t, 1, fromConfig.exchanges)
	assert.Equal(t, "Bearer short-lived", fromConfig.headers.Get("Authorization"))
}

func TestNewClient_WIFAuth_RejectsBrokenConfig(t *testing.T) {
	t.Parallel()
	cfg := &latest.ModelConfig{
		Provider: "anthropic",
		Model:    "claude-x",
		Auth: &latest.AuthConfig{
			Type: latest.AuthTypeWorkloadIdentityFederation,
			Federation: &latest.FederationAuthConfig{
				FederationRuleID: "fdrl_abc",
				OrganizationID:   "org",
				IdentityToken:    &latest.IdentityTokenSourceConfig{}, // no source set
			},
		},
	}

	_, err := NewClient(t.Context(), cfg, environment.NewMapEnvProvider(nil))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "anthropic workload identity federation")
}

func TestNewClient_WIFAuth_RejectsUnknownType(t *testing.T) {
	t.Parallel()
	cfg := &latest.ModelConfig{
		Provider: "anthropic",
		Model:    "claude-x",
		Auth:     &latest.AuthConfig{Type: "oauth"},
	}
	_, err := NewClient(t.Context(), cfg, environment.NewMapEnvProvider(nil))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unsupported auth.type")
}

func TestNewClient_AuthAndGatewayMutuallyExclusive(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	tokenPath := filepath.Join(dir, "token")
	require.NoError(t, os.WriteFile(tokenPath, []byte("jwt"), 0o600))

	cfg := &latest.ModelConfig{
		Provider: "anthropic",
		Model:    "claude-x",
		Auth: &latest.AuthConfig{
			Type: latest.AuthTypeWorkloadIdentityFederation,
			Federation: &latest.FederationAuthConfig{
				FederationRuleID: "fdrl_abc",
				OrganizationID:   "org",
				IdentityToken: &latest.IdentityTokenSourceConfig{
					File: tokenPath,
				},
			},
		},
	}

	// With a Docker Desktop token present, gateway mode is normally accepted.
	env := environment.NewMapEnvProvider(map[string]string{
		environment.DockerDesktopTokenEnv: "ddtok",
	})
	_, err := NewClient(t.Context(), cfg, env, options.WithGateway("https://gateway.example.com"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "auth and Docker AI Gateway are mutually exclusive")
}
