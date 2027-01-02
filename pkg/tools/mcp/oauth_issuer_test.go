package mcp

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/tools"
	"github.com/docker/docker-agent/pkg/tools/mcp/oauthflow"
)

func TestAuthorizationServerMetadataDiscoveryIssuerValidation(t *testing.T) {
	t.Parallel()

	t.Run("missing issuer rejected without default fallback", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/.well-known/oauth-authorization-server" {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"authorization_endpoint":"https://example.com/authorize","token_endpoint":"https://example.com/token"}`)
				return
			}
			http.NotFound(w, r)
		}))
		defer srv.Close()

		o := &oauth{metadataClient: srv.Client()}
		_, err := o.getAuthorizationServerMetadata(t.Context(), srv.URL)
		require.ErrorContains(t, err, "missing issuer")
	})

	t.Run("mismatching issuer rejected without default fallback", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/.well-known/oauth-authorization-server" {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"issuer":"https://evil.example.com","authorization_endpoint":"https://evil.example.com/authorize","token_endpoint":"https://evil.example.com/token"}`)
				return
			}
			http.NotFound(w, r)
		}))
		defer srv.Close()

		o := &oauth{metadataClient: srv.Client()}
		_, err := o.getAuthorizationServerMetadata(t.Context(), srv.URL)
		require.ErrorContains(t, err, "does not match expected issuer")
	})

	t.Run("direct well-known URL verifies derived issuer", func(t *testing.T) {
		t.Parallel()
		var srv *httptest.Server
		srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/.well-known/oauth-authorization-server/tenant":
				_ = json.NewEncoder(w).Encode(AuthorizationServerMetadata{
					Issuer:                srv.URL + "/tenant",
					AuthorizationEndpoint: srv.URL + "/tenant/authorize",
					TokenEndpoint:         srv.URL + "/tenant/token",
					AuthorizationResponseIssParameterSupported: true,
				})
			case "/bad/.well-known/oauth-authorization-server":
				_ = json.NewEncoder(w).Encode(AuthorizationServerMetadata{
					Issuer:                srv.URL + "/other",
					AuthorizationEndpoint: srv.URL + "/other/authorize",
					TokenEndpoint:         srv.URL + "/other/token",
				})
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		o := &oauth{metadataClient: srv.Client()}
		meta, err := o.getAuthorizationServerMetadata(t.Context(), srv.URL+"/.well-known/oauth-authorization-server/tenant")
		require.NoError(t, err)
		assert.Equal(t, srv.URL+"/tenant", meta.Issuer)
		assert.True(t, meta.AuthorizationResponseIssParameterSupported)

		_, err = o.getAuthorizationServerMetadata(t.Context(), srv.URL+"/bad/.well-known/oauth-authorization-server")
		require.ErrorContains(t, err, "does not match expected issuer")
	})

	t.Run("all-404 legacy fallback sets derived issuer and leaves iss support false", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.NotFoundHandler())
		defer srv.Close()

		o := &oauth{metadataClient: srv.Client()}
		meta, err := o.getAuthorizationServerMetadata(t.Context(), srv.URL+"/.well-known/oauth-authorization-server/tenant")
		require.NoError(t, err)
		assert.Equal(t, srv.URL+"/tenant", meta.Issuer)
		assert.Equal(t, srv.URL+"/tenant/authorize", meta.AuthorizationEndpoint)
		assert.Equal(t, srv.URL+"/tenant/token", meta.TokenEndpoint)
		assert.False(t, meta.AuthorizationResponseIssParameterSupported)
	})

	t.Run("percent-escaped issuer path preserved in discovery probes and direct well-known URL", func(t *testing.T) {
		t.Parallel()
		var srv *httptest.Server
		srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.EscapedPath() == "/.well-known/oauth-authorization-server/team%2Fblue" {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(AuthorizationServerMetadata{
					Issuer:                srv.URL + "/team%2Fblue",
					AuthorizationEndpoint: srv.URL + "/team%2Fblue/authorize",
					TokenEndpoint:         srv.URL + "/team%2Fblue/token",
					AuthorizationResponseIssParameterSupported: true,
				})
				return
			}
			http.NotFound(w, r)
		}))
		defer srv.Close()

		o := &oauth{metadataClient: srv.Client()}

		meta, err := o.getAuthorizationServerMetadata(t.Context(), srv.URL+"/team%2Fblue")
		require.NoError(t, err)
		assert.Equal(t, srv.URL+"/team%2Fblue", meta.Issuer)
		assert.True(t, meta.AuthorizationResponseIssParameterSupported)

		directMeta, err := o.getAuthorizationServerMetadata(t.Context(), srv.URL+"/.well-known/oauth-authorization-server/team%2Fblue")
		require.NoError(t, err)
		assert.Equal(t, srv.URL+"/team%2Fblue", directMeta.Issuer)
		assert.True(t, directMeta.AuthorizationResponseIssParameterSupported)
	})

	t.Run("direct well-known URL accepts trailing-slash issuer and preserves exact issuer for callback check", func(t *testing.T) {
		t.Parallel()
		var srv *httptest.Server
		srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/.well-known/oauth-authorization-server":
				_ = json.NewEncoder(w).Encode(AuthorizationServerMetadata{
					Issuer:                srv.URL + "/",
					AuthorizationEndpoint: srv.URL + "/authorize",
					TokenEndpoint:         srv.URL + "/token",
					AuthorizationResponseIssParameterSupported: true,
				})
			case "/.well-known/oauth-authorization-server/tenant":
				_ = json.NewEncoder(w).Encode(AuthorizationServerMetadata{
					Issuer:                srv.URL + "/tenant/",
					AuthorizationEndpoint: srv.URL + "/tenant/authorize",
					TokenEndpoint:         srv.URL + "/tenant/token",
					AuthorizationResponseIssParameterSupported: true,
				})
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		o := &oauth{metadataClient: srv.Client()}

		rootMeta, err := o.getAuthorizationServerMetadata(t.Context(), srv.URL+"/.well-known/oauth-authorization-server")
		require.NoError(t, err)
		assert.Equal(t, srv.URL+"/", rootMeta.Issuer)
		require.NoError(t, oauthflow.ValidateAuthorizationResponseIssuer(rootMeta.Issuer, rootMeta.AuthorizationResponseIssParameterSupported, srv.URL+"/", true))
		require.ErrorContains(t, oauthflow.ValidateAuthorizationResponseIssuer(rootMeta.Issuer, rootMeta.AuthorizationResponseIssParameterSupported, srv.URL, true), "does not match expected issuer")

		tenantMeta, err := o.getAuthorizationServerMetadata(t.Context(), srv.URL+"/.well-known/oauth-authorization-server/tenant")
		require.NoError(t, err)
		assert.Equal(t, srv.URL+"/tenant/", tenantMeta.Issuer)
		require.NoError(t, oauthflow.ValidateAuthorizationResponseIssuer(tenantMeta.Issuer, tenantMeta.AuthorizationResponseIssParameterSupported, srv.URL+"/tenant/", true))
		require.ErrorContains(t, oauthflow.ValidateAuthorizationResponseIssuer(tenantMeta.Issuer, tenantMeta.AuthorizationResponseIssParameterSupported, srv.URL+"/tenant", true), "does not match expected issuer")
	})
}

type issuerFlowFixture struct {
	server    *httptest.Server
	tokenHits atomic.Int32
}

func newIssuerFlowFixture(t *testing.T, mode string) *issuerFlowFixture {
	t.Helper()
	f := &issuerFlowFixture{}
	mux := http.NewServeMux()
	f.server = httptest.NewServer(mux)
	t.Cleanup(f.server.Close)

	mux.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer fresh-token" {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+f.server.URL+`/.well-known/oauth-protected-resource"`)
		w.WriteHeader(http.StatusUnauthorized)
	})
	mux.HandleFunc("/.well-known/oauth-protected-resource", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(protectedResourceMetadata{
			Resource:             f.server.URL + "/mcp",
			AuthorizationServers: []string{f.server.URL},
		})
	})
	mux.HandleFunc("/.well-known/oauth-authorization-server", func(w http.ResponseWriter, _ *http.Request) {
		if mode == "legacy-404" {
			http.NotFound(w, nil)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(AuthorizationServerMetadata{
			Issuer:                f.server.URL,
			AuthorizationEndpoint: f.server.URL + "/authorize",
			TokenEndpoint:         f.server.URL + "/token",
			AuthorizationResponseIssParameterSupported: mode == "advertised",
		})
	})
	mux.HandleFunc("/.well-known/openid-configuration", http.NotFound)
	mux.HandleFunc("/token", func(w http.ResponseWriter, _ *http.Request) {
		f.tokenHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"access_token":"fresh-token","token_type":"Bearer","expires_in":3600}`)
	})
	return f
}

func TestManagedOAuthFlowIssuerValidation(t *testing.T) {
	// Uses process-wide browser opener override; do not parallelize.
	cases := []struct {
		name           string
		mode           string
		callbackQuery  func(state, issuer string) string
		wantErrContain string
		wantNotContain string
	}{
		{
			name: "advertised matching iss succeeds",
			mode: "advertised",
			callbackQuery: func(state, issuer string) string {
				return "code=ok&state=" + url.QueryEscape(state) + "&iss=" + url.QueryEscape(issuer)
			},
		},
		{
			name: "advertised missing iss rejected",
			mode: "advertised",
			callbackQuery: func(state, _ string) string {
				return "code=ok&state=" + url.QueryEscape(state)
			},
			wantErrContain: "missing required iss",
		},
		{
			name: "advertised empty iss rejected",
			mode: "advertised",
			callbackQuery: func(state, _ string) string {
				return "code=ok&state=" + url.QueryEscape(state) + "&iss="
			},
			wantErrContain: "iss parameter must not be empty",
		},
		{
			name: "advertised mismatching iss rejected",
			mode: "advertised",
			callbackQuery: func(state, _ string) string {
				return "code=ok&state=" + url.QueryEscape(state) + "&iss=" + url.QueryEscape("https://evil.example.com")
			},
			wantErrContain: "does not match expected issuer",
		},
		{
			name: "advertised AS error with mismatching iss rejected as issuer error",
			mode: "advertised",
			callbackQuery: func(state, _ string) string {
				return "error=access_denied&state=" + url.QueryEscape(state) + "&iss=" + url.QueryEscape("https://evil.example.com")
			},
			wantErrContain: "does not match expected issuer",
			wantNotContain: "access_denied",
		},
		{
			name: "legacy metadata missing iss succeeds",
			mode: "legacy",
			callbackQuery: func(state, _ string) string {
				return "code=ok&state=" + url.QueryEscape(state)
			},
		},
		{
			name: "legacy metadata matching iss succeeds",
			mode: "legacy",
			callbackQuery: func(state, issuer string) string {
				return "code=ok&state=" + url.QueryEscape(state) + "&iss=" + url.QueryEscape(issuer)
			},
		},
		{
			name: "legacy metadata empty iss rejected",
			mode: "legacy",
			callbackQuery: func(state, _ string) string {
				return "code=ok&state=" + url.QueryEscape(state) + "&iss="
			},
			wantErrContain: "iss parameter must not be empty",
		},
		{
			name: "legacy metadata mismatching iss rejected",
			mode: "legacy",
			callbackQuery: func(state, _ string) string {
				return "code=ok&state=" + url.QueryEscape(state) + "&iss=" + url.QueryEscape("https://evil.example.com")
			},
			wantErrContain: "does not match expected issuer",
		},
		{
			name: "legacy 404 fallback missing iss succeeds",
			mode: "legacy-404",
			callbackQuery: func(state, _ string) string {
				return "code=ok&state=" + url.QueryEscape(state)
			},
		},
		{
			name: "legacy 404 fallback mismatching iss rejected",
			mode: "legacy-404",
			callbackQuery: func(state, _ string) string {
				return "code=ok&state=" + url.QueryEscape(state) + "&iss=" + url.QueryEscape("https://evil.example.com")
			},
			wantErrContain: "does not match expected issuer",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newIssuerFlowFixture(t, tc.mode)
			restoreBrowser := oauthflow.SetBrowserOpenerForTesting(func(ctx context.Context, authURL string) error {
				parsed, err := url.Parse(authURL)
				if err != nil {
					return err
				}
				cbURL := parsed.Query().Get("redirect_uri") + "?" + tc.callbackQuery(parsed.Query().Get("state"), f.server.URL)
				req, err := http.NewRequestWithContext(ctx, http.MethodGet, cbURL, http.NoBody)
				if err != nil {
					return err
				}
				resp, err := f.server.Client().Do(req)
				if err != nil {
					return err
				}
				defer resp.Body.Close()
				_, err = io.Copy(io.Discard, resp.Body)
				return err
			})
			defer restoreBrowser()

			store := NewInMemoryTokenStore()
			tr := &oauthTransport{
				base:            f.server.Client().Transport,
				tokenStore:      store,
				baseURL:         f.server.URL + "/mcp",
				managed:         true,
				oauthHTTPClient: f.server.Client(),
				oauthConfig:     &latest.RemoteOAuthConfig{ClientID: "test-client"},
				requestElicitation: func(context.Context, *mcpsdk.ElicitParams) (tools.ElicitationResult, error) {
					return tools.ElicitationResult{Action: tools.ElicitationActionAccept}, nil
				},
			}

			err := tr.handleManagedOAuthFlow(t.Context(), f.server.URL, `Bearer resource_metadata="`+f.server.URL+`/.well-known/oauth-protected-resource"`)
			if tc.wantErrContain == "" {
				require.NoError(t, err)
				assert.Equal(t, int32(1), f.tokenHits.Load())
				tok, getErr := store.GetToken(f.server.URL + "/mcp")
				require.NoError(t, getErr)
				assert.Equal(t, "fresh-token", tok.AccessToken)
				return
			}
			require.ErrorContains(t, err, tc.wantErrContain)
			if tc.wantNotContain != "" {
				assert.NotContains(t, err.Error(), tc.wantNotContain)
			}
			assert.Zero(t, f.tokenHits.Load(), "rejected response must not trigger token exchange")
		})
	}
}

func TestPerformOAuthLoginIssuerValidation(t *testing.T) {
	// Uses process-wide client, token store, and browser opener overrides; do not parallelize.
	cases := []struct {
		name           string
		mode           string
		callbackQuery  func(state, issuer string) string
		wantErrContain string
		wantNotContain string
	}{
		{
			name: "advertised matching iss succeeds",
			mode: "advertised",
			callbackQuery: func(state, issuer string) string {
				return "code=ok&state=" + url.QueryEscape(state) + "&iss=" + url.QueryEscape(issuer)
			},
		},
		{
			name: "advertised missing iss rejected",
			mode: "advertised",
			callbackQuery: func(state, _ string) string {
				return "code=ok&state=" + url.QueryEscape(state)
			},
			wantErrContain: "missing required iss",
		},
		{
			name: "advertised empty iss rejected",
			mode: "advertised",
			callbackQuery: func(state, _ string) string {
				return "code=ok&state=" + url.QueryEscape(state) + "&iss="
			},
			wantErrContain: "iss parameter must not be empty",
		},
		{
			name: "advertised mismatching iss rejected",
			mode: "advertised",
			callbackQuery: func(state, _ string) string {
				return "code=ok&state=" + url.QueryEscape(state) + "&iss=" + url.QueryEscape("https://evil.example.com")
			},
			wantErrContain: "does not match expected issuer",
		},
		{
			name: "advertised AS error with mismatching iss rejected as issuer error",
			mode: "advertised",
			callbackQuery: func(state, _ string) string {
				return "error=access_denied&state=" + url.QueryEscape(state) + "&iss=" + url.QueryEscape("https://evil.example.com")
			},
			wantErrContain: "does not match expected issuer",
			wantNotContain: "access_denied",
		},
		{
			name: "legacy missing iss succeeds",
			mode: "legacy",
			callbackQuery: func(state, _ string) string {
				return "code=ok&state=" + url.QueryEscape(state)
			},
		},
		{
			name: "legacy mismatching iss rejected",
			mode: "legacy",
			callbackQuery: func(state, _ string) string {
				return "code=ok&state=" + url.QueryEscape(state) + "&iss=" + url.QueryEscape("https://evil.example.com")
			},
			wantErrContain: "does not match expected issuer",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newIssuerFlowFixture(t, tc.mode)
			resetDefaultStore(t)
			store := NewInMemoryTokenStore()
			SetDefaultTokenStoreFactory(func() OAuthTokenStore { return store })

			restoreClient := setOAuthLoginHTTPClientForTesting(f.server.Client())
			defer restoreClient()

			restoreBrowser := oauthflow.SetBrowserOpenerForTesting(func(ctx context.Context, authURL string) error {
				parsed, err := url.Parse(authURL)
				if err != nil {
					return err
				}
				cbURL := parsed.Query().Get("redirect_uri") + "?" + tc.callbackQuery(parsed.Query().Get("state"), f.server.URL)
				req, err := http.NewRequestWithContext(ctx, http.MethodGet, cbURL, http.NoBody)
				if err != nil {
					return err
				}
				resp, err := f.server.Client().Do(req)
				if err != nil {
					return err
				}
				defer resp.Body.Close()
				_, err = io.Copy(io.Discard, resp.Body)
				return err
			})
			defer restoreBrowser()

			err := PerformOAuthLogin(t.Context(), latest.Remote{
				URL:   f.server.URL + "/mcp",
				OAuth: &latest.RemoteOAuthConfig{ClientID: "test-client"},
			})
			if tc.wantErrContain == "" {
				require.NoError(t, err)
				assert.Equal(t, int32(1), f.tokenHits.Load())
				tok, getErr := store.GetToken(f.server.URL + "/mcp")
				require.NoError(t, getErr)
				assert.Equal(t, "fresh-token", tok.AccessToken)
				return
			}
			require.ErrorContains(t, err, tc.wantErrContain)
			if tc.wantNotContain != "" {
				assert.NotContains(t, err.Error(), tc.wantNotContain)
			}
			assert.Zero(t, f.tokenHits.Load(), "rejected response must not trigger token exchange")
		})
	}
}

func TestUnmanagedOAuthFlowDirectCallbackIssuerValidation(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name           string
		mode           string
		callback       func(issuer string) PendingOAuthCallback
		wantErrContain string
		wantNotContain string
	}{
		{
			name: "advertised matching iss succeeds",
			mode: "advertised",
			callback: func(issuer string) PendingOAuthCallback {
				return PendingOAuthCallback{Code: "ok", Issuer: issuer, HasIssuer: true}
			},
		},
		{
			name: "advertised missing iss rejected",
			mode: "advertised",
			callback: func(string) PendingOAuthCallback {
				return PendingOAuthCallback{Code: "ok"}
			},
			wantErrContain: "missing required iss",
		},
		{
			name: "advertised empty iss rejected",
			mode: "advertised",
			callback: func(string) PendingOAuthCallback {
				return PendingOAuthCallback{Code: "ok", Issuer: "", HasIssuer: true}
			},
			wantErrContain: "iss parameter must not be empty",
		},
		{
			name: "advertised mismatching iss rejected",
			mode: "advertised",
			callback: func(string) PendingOAuthCallback {
				return PendingOAuthCallback{Code: "ok", Issuer: "https://evil.example.com", HasIssuer: true}
			},
			wantErrContain: "does not match expected issuer",
		},
		{
			name: "advertised AS error with mismatching iss rejected as issuer error",
			mode: "advertised",
			callback: func(string) PendingOAuthCallback {
				return PendingOAuthCallback{Error: "access_denied", Issuer: "https://evil.example.com", HasIssuer: true}
			},
			wantErrContain: "does not match expected issuer",
			wantNotContain: "access_denied",
		},
		{
			name: "advertised AS error with matching iss surfaces provider error",
			mode: "advertised",
			callback: func(issuer string) PendingOAuthCallback {
				return PendingOAuthCallback{Error: "access_denied", ErrDesc: "denied", Issuer: issuer, HasIssuer: true}
			},
			wantErrContain: "OAuth flow declined by provider: access_denied: denied",
		},
		{
			name: "legacy missing iss succeeds",
			mode: "legacy",
			callback: func(string) PendingOAuthCallback {
				return PendingOAuthCallback{Code: "ok"}
			},
		},
		{
			name: "legacy empty iss rejected",
			mode: "legacy",
			callback: func(string) PendingOAuthCallback {
				return PendingOAuthCallback{Code: "ok", HasIssuer: true}
			},
			wantErrContain: "iss parameter must not be empty",
		},
		{
			name: "legacy mismatching iss rejected",
			mode: "legacy",
			callback: func(string) PendingOAuthCallback {
				return PendingOAuthCallback{Code: "ok", Issuer: "https://evil.example.com"}
			},
			wantErrContain: "does not match expected issuer",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newIssuerFlowFixture(t, tc.mode)
			store := NewInMemoryTokenStore()
			stateCh := make(chan string, 1)

			tr := &oauthTransport{
				base:                      f.server.Client().Transport,
				tokenStore:                store,
				baseURL:                   f.server.URL + "/mcp",
				managed:                   false,
				unmanagedOAuthRedirectURI: "https://redirect.example.com/cb",
				oauthHTTPClient:           f.server.Client(),
				oauthConfig:               &latest.RemoteOAuthConfig{ClientID: "test-client"},
				waitTimeout:               5 * time.Second,
				requestElicitation: func(ctx context.Context, params *mcpsdk.ElicitParams) (tools.ElicitationResult, error) {
					state, _ := params.Meta["docker-agent/state"].(string)
					stateCh <- state
					<-ctx.Done()
					return tools.ElicitationResult{}, ctx.Err()
				},
			}

			errCh := make(chan error, 1)
			go func() {
				errCh <- tr.handleUnmanagedOAuthFlow(t.Context(), f.server.URL, `Bearer resource_metadata="`+f.server.URL+`/.well-known/oauth-protected-resource"`)
			}()

			var state string
			select {
			case state = <-stateCh:
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for elicitation state")
			}

			require.NoError(t, DeliverPendingOAuthCallback(state, tc.callback(f.server.URL)))

			var err error
			select {
			case err = <-errCh:
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for unmanaged OAuth flow")
			}

			if tc.wantErrContain == "" {
				require.NoError(t, err)
				assert.Equal(t, int32(1), f.tokenHits.Load())
				tok, getErr := store.GetToken(f.server.URL + "/mcp")
				require.NoError(t, getErr)
				assert.Equal(t, "fresh-token", tok.AccessToken)
				return
			}
			require.ErrorContains(t, err, tc.wantErrContain)
			if tc.wantNotContain != "" {
				assert.NotContains(t, err.Error(), tc.wantNotContain)
			}
			assert.Zero(t, f.tokenHits.Load(), "rejected response must not trigger token exchange")
		})
	}
}

func TestUnmanagedOAuthFlowElicitationReplyIssuerValidation(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name           string
		mode           string
		content        func(state, issuer string) map[string]any
		wantErrContain string
	}{
		{
			name: "advertised matching iss succeeds",
			mode: "advertised",
			content: func(state, issuer string) map[string]any {
				return map[string]any{"code": "ok", "state": state, "iss": issuer}
			},
		},
		{
			name: "advertised missing iss rejected",
			mode: "advertised",
			content: func(state, _ string) map[string]any {
				return map[string]any{"code": "ok", "state": state}
			},
			wantErrContain: "missing required iss",
		},
		{
			name: "advertised empty iss rejected",
			mode: "advertised",
			content: func(state, _ string) map[string]any {
				return map[string]any{"code": "ok", "state": state, "iss": ""}
			},
			wantErrContain: "iss parameter must not be empty",
		},
		{
			name: "advertised non-string iss rejected",
			mode: "advertised",
			content: func(state, _ string) map[string]any {
				return map[string]any{"code": "ok", "state": state, "iss": 123}
			},
			wantErrContain: "iss parameter must be a string",
		},
		{
			name: "advertised mismatching iss rejected",
			mode: "advertised",
			content: func(state, _ string) map[string]any {
				return map[string]any{"code": "ok", "state": state, "iss": "https://evil.example.com"}
			},
			wantErrContain: "does not match expected issuer",
		},
		{
			name: "legacy missing iss succeeds",
			mode: "legacy",
			content: func(state, _ string) map[string]any {
				return map[string]any{"code": "ok", "state": state}
			},
		},
		{
			name: "legacy empty iss rejected",
			mode: "legacy",
			content: func(state, _ string) map[string]any {
				return map[string]any{"code": "ok", "state": state, "iss": ""}
			},
			wantErrContain: "iss parameter must not be empty",
		},
		{
			name: "legacy mismatching iss rejected",
			mode: "legacy",
			content: func(state, _ string) map[string]any {
				return map[string]any{"code": "ok", "state": state, "iss": "https://evil.example.com"}
			},
			wantErrContain: "does not match expected issuer",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newIssuerFlowFixture(t, tc.mode)
			store := NewInMemoryTokenStore()

			tr := &oauthTransport{
				base:                      f.server.Client().Transport,
				tokenStore:                store,
				baseURL:                   f.server.URL + "/mcp",
				managed:                   false,
				unmanagedOAuthRedirectURI: "https://redirect.example.com/cb",
				oauthHTTPClient:           f.server.Client(),
				oauthConfig:               &latest.RemoteOAuthConfig{ClientID: "test-client"},
				waitTimeout:               5 * time.Second,
				requestElicitation: func(_ context.Context, params *mcpsdk.ElicitParams) (tools.ElicitationResult, error) {
					state, _ := params.Meta["docker-agent/state"].(string)
					return tools.ElicitationResult{
						Action:  tools.ElicitationActionAccept,
						Content: tc.content(state, f.server.URL),
					}, nil
				},
			}

			err := tr.handleUnmanagedOAuthFlow(t.Context(), f.server.URL, `Bearer resource_metadata="`+f.server.URL+`/.well-known/oauth-protected-resource"`)
			if tc.wantErrContain == "" {
				require.NoError(t, err)
				assert.Equal(t, int32(1), f.tokenHits.Load())
				tok, getErr := store.GetToken(f.server.URL + "/mcp")
				require.NoError(t, getErr)
				assert.Equal(t, "fresh-token", tok.AccessToken)
				return
			}
			require.ErrorContains(t, err, tc.wantErrContain)
			assert.Zero(t, f.tokenHits.Load(), "rejected response must not trigger token exchange")
		})
	}
}
