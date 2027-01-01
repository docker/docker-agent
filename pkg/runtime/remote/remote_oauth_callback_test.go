package remote

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	agentruntime "github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/tools"
	"github.com/docker/docker-agent/pkg/tools/mcp/oauthflow"
)

func TestRemoteOAuthCallbackFlow(t *testing.T) {
	for _, failBrowser := range []bool{false, true} {
		t.Run(map[bool]string{false: "success", true: "browser failure"}[failBrowser], func(t *testing.T) {
			// OAuth dependency overrides are process-wide; do not parallelize.
			var registeredRedirect, exchangedRedirect string
			var exchanged bool
			mux := http.NewServeMux()
			server := httptest.NewServer(mux)
			defer server.Close()
			mux.HandleFunc("/register", func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"client_id":"registered"}`)
			})
			mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
				_ = r.ParseForm()
				exchangedRedirect = r.FormValue("redirect_uri")
				exchanged = true
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"access_token":"token","token_type":"Bearer"}`)
			})
			restoreClient := oauthflow.SetHTTPClientForTesting(server.Client())
			defer restoreClient()
			failure := errors.New("cannot open browser")
			restoreBrowser := oauthflow.SetBrowserOpenerForTesting(func(ctx context.Context, authURL string) error {
				if failBrowser {
					return failure
				}
				parsed, err := url.Parse(authURL)
				if err != nil {
					return err
				}
				registeredRedirect = parsed.Query().Get("redirect_uri")
				callback, err := url.Parse(registeredRedirect)
				if err != nil {
					return err
				}
				query := callback.Query()
				query.Set("code", "code")
				query.Set("state", parsed.Query().Get("state"))
				callback.RawQuery = query.Encode()
				request, err := http.NewRequestWithContext(ctx, http.MethodGet, callback.String(), http.NoBody)
				if err != nil {
					return err
				}
				response, err := server.Client().Do(request)
				if err != nil {
					return err
				}
				defer response.Body.Close()
				_, err = io.Copy(io.Discard, response.Body)
				return err
			})
			defer restoreBrowser()
			client := &elicitationRecordingClient{}
			rt, err := NewRuntime(client)
			require.NoError(t, err)
			err = rt.handleOAuthElicitation(t.Context(), "session", &agentruntime.ElicitationRequestEvent{
				ElicitationID: "oauth-request",
				Meta: map[string]any{
					"docker-agent/server_url": server.URL,
					"auth_server_metadata": map[string]any{
						"issuer":                 server.URL,
						"authorization_endpoint": server.URL + "/authorize",
						"registration_endpoint":  server.URL + "/register",
						"token_endpoint":         server.URL + "/token",
					},
				},
			})
			if failBrowser {
				require.ErrorIs(t, err, failure)
				assert.False(t, exchanged)
				assert.Equal(t, []tools.ElicitationAction{tools.ElicitationActionDecline}, client.actions)
			} else {
				require.NoError(t, err)
				assert.True(t, exchanged, "exchange must use the still-live parent context")
				assert.Equal(t, registeredRedirect, exchangedRedirect)
				assert.Equal(t, []tools.ElicitationAction{tools.ElicitationActionAccept}, client.actions)
			}
			assert.Equal(t, []string{"oauth-request"}, client.ids)
		})
	}
}

func TestRemoteOAuthCallbackIssuerValidation(t *testing.T) {
	// OAuth dependency overrides are process-wide; do not parallelize.
	cases := []struct {
		name           string
		authServer     func(serverURL string) (any, bool)
		metaIssuer     func(serverURL string) string
		issSupported   bool
		callbackIss    func(serverURL string) (string, bool)
		wantErrContain string
		wantExchanged  bool
		wantAction     tools.ElicitationAction
		wantBrowser    bool
	}{
		{
			name:          "matching iss succeeds when supported",
			authServer:    func(u string) (any, bool) { return u, true },
			metaIssuer:    func(u string) string { return u },
			issSupported:  true,
			callbackIss:   func(u string) (string, bool) { return u, true },
			wantExchanged: true,
			wantAction:    tools.ElicitationActionAccept,
			wantBrowser:   true,
		},
		{
			name:           "missing iss rejected when supported",
			authServer:     func(u string) (any, bool) { return u, true },
			metaIssuer:     func(u string) string { return u },
			issSupported:   true,
			callbackIss:    func(string) (string, bool) { return "", false },
			wantErrContain: "missing required iss",
			wantExchanged:  false,
			wantAction:     tools.ElicitationActionDecline,
			wantBrowser:    true,
		},
		{
			name:           "mismatching iss rejected when supported",
			authServer:     func(u string) (any, bool) { return u, true },
			metaIssuer:     func(u string) string { return u },
			issSupported:   true,
			callbackIss:    func(string) (string, bool) { return "https://evil.example.com", true },
			wantErrContain: "does not match expected issuer",
			wantExchanged:  false,
			wantAction:     tools.ElicitationActionDecline,
			wantBrowser:    true,
		},
		{
			name:           "auth_server vs metadata issuer mismatch rejected before browser",
			authServer:     func(u string) (any, bool) { return u, true },
			metaIssuer:     func(string) string { return "https://evil.example.com" },
			issSupported:   true,
			callbackIss:    func(u string) (string, bool) { return u, true },
			wantErrContain: "does not match expected issuer",
			wantExchanged:  false,
			wantAction:     tools.ElicitationActionDecline,
			wantBrowser:    false,
		},
		{
			name:           "absent auth_server with advertised iss support rejected before browser",
			authServer:     func(string) (any, bool) { return nil, false },
			metaIssuer:     func(u string) string { return u },
			issSupported:   true,
			callbackIss:    func(u string) (string, bool) { return u, true },
			wantErrContain: "cannot be verified without auth_server",
			wantExchanged:  false,
			wantAction:     tools.ElicitationActionDecline,
			wantBrowser:    false,
		},
		{
			name:           "absent auth_server without support rejects supplied iss",
			authServer:     func(string) (any, bool) { return nil, false },
			metaIssuer:     func(u string) string { return u },
			issSupported:   false,
			callbackIss:    func(u string) (string, bool) { return u, true },
			wantErrContain: "without an expected issuer",
			wantExchanged:  false,
			wantAction:     tools.ElicitationActionDecline,
			wantBrowser:    true,
		},
		{
			name:           "empty auth_server rejected before browser",
			authServer:     func(string) (any, bool) { return "", true },
			metaIssuer:     func(u string) string { return u },
			issSupported:   false,
			callbackIss:    func(string) (string, bool) { return "", false },
			wantErrContain: "auth_server in elicitation metadata must be a non-empty string",
			wantExchanged:  false,
			wantAction:     tools.ElicitationActionDecline,
			wantBrowser:    false,
		},
		{
			name:           "non-string auth_server rejected before browser",
			authServer:     func(string) (any, bool) { return 42, true },
			metaIssuer:     func(u string) string { return u },
			issSupported:   false,
			callbackIss:    func(string) (string, bool) { return "", false },
			wantErrContain: "auth_server in elicitation metadata must be a non-empty string",
			wantExchanged:  false,
			wantAction:     tools.ElicitationActionDecline,
			wantBrowser:    false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var exchanged, browserOpened bool
			mux := http.NewServeMux()
			server := httptest.NewServer(mux)
			defer server.Close()
			mux.HandleFunc("/register", func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"client_id":"registered"}`)
			})
			mux.HandleFunc("/token", func(w http.ResponseWriter, _ *http.Request) {
				exchanged = true
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"access_token":"token","token_type":"Bearer"}`)
			})

			restoreClient := oauthflow.SetHTTPClientForTesting(server.Client())
			defer restoreClient()
			restoreBrowser := oauthflow.SetBrowserOpenerForTesting(func(ctx context.Context, authURL string) error {
				browserOpened = true
				parsed, err := url.Parse(authURL)
				if err != nil {
					return err
				}
				callback, err := url.Parse(parsed.Query().Get("redirect_uri"))
				if err != nil {
					return err
				}
				query := callback.Query()
				query.Set("code", "code")
				query.Set("state", parsed.Query().Get("state"))
				if iss, ok := tc.callbackIss(server.URL); ok {
					query.Set("iss", iss)
				}
				callback.RawQuery = query.Encode()
				req, err := http.NewRequestWithContext(ctx, http.MethodGet, callback.String(), http.NoBody)
				if err != nil {
					return err
				}
				resp, err := server.Client().Do(req)
				if err != nil {
					return err
				}
				defer resp.Body.Close()
				_, err = io.Copy(io.Discard, resp.Body)
				return err
			})
			defer restoreBrowser()

			client := &elicitationRecordingClient{}
			rt, err := NewRuntime(client)
			require.NoError(t, err)
			meta := map[string]any{
				"docker-agent/server_url": server.URL,
				"auth_server_metadata": map[string]any{
					"issuer":                 tc.metaIssuer(server.URL),
					"authorization_endpoint": server.URL + "/authorize",
					"registration_endpoint":  server.URL + "/register",
					"token_endpoint":         server.URL + "/token",
					"authorization_response_iss_parameter_supported": tc.issSupported,
				},
			}
			if authServer, ok := tc.authServer(server.URL); ok {
				meta["auth_server"] = authServer
			}
			err = rt.handleOAuthElicitation(t.Context(), "session", &agentruntime.ElicitationRequestEvent{
				ElicitationID: "oauth-request",
				Meta:          meta,
			})

			if tc.wantErrContain == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.wantErrContain)
			}
			assert.Equal(t, tc.wantExchanged, exchanged)
			assert.Equal(t, tc.wantBrowser, browserOpened)
			assert.Equal(t, []tools.ElicitationAction{tc.wantAction}, client.actions)
			assert.Equal(t, []string{"oauth-request"}, client.ids)
		})
	}
}
