package chatgpt

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// startFakeIssuer serves the /oauth/token authorization-code exchange and
// records the form it received.
func startFakeIssuer(t *testing.T, accessToken, idToken string) (gotForm *url.Values) {
	t.Helper()
	var form url.Values
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/oauth/token", r.URL.Path)
		assert.NoError(t, r.ParseForm())
		form = r.PostForm
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  accessToken,
			"refresh_token": "refresh-1",
			"id_token":      idToken,
			"expires_in":    3600,
		})
	}))
	t.Cleanup(server.Close)
	restore := setAuthBaseURLForTests(server.URL)
	t.Cleanup(restore)
	return &form
}

// fakeBrowser simulates the user completing (or failing) the IdP flow: it
// parses the authorization URL docker-agent would open and immediately calls
// the localhost callback back, like the real redirect would.
func fakeBrowser(t *testing.T, mutate func(callback url.Values)) func(context.Context, string) error {
	t.Helper()
	return func(_ context.Context, authURL string) error {
		parsed, err := url.Parse(authURL)
		require.NoError(t, err)
		query := parsed.Query()

		assert.Equal(t, "code", query.Get("response_type"))
		assert.Equal(t, clientID, query.Get("client_id"))
		assert.Equal(t, "S256", query.Get("code_challenge_method"))
		assert.NotEmpty(t, query.Get("code_challenge"))
		assert.Equal(t, "openid profile email offline_access", query.Get("scope"))
		assert.Equal(t, "true", query.Get("codex_cli_simplified_flow"))
		assert.Equal(t, Originator, query.Get("originator"))

		callback := url.Values{
			"code":  {"auth-code-1"},
			"state": {query.Get("state")},
		}
		if mutate != nil {
			mutate(callback)
		}

		// The redirect happens on a separate "browser" flow, not on the
		// goroutine that opened the URL.
		go func() {
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet,
				query.Get("redirect_uri")+"?"+callback.Encode(), http.NoBody)
			if err != nil {
				return
			}
			resp, err := http.DefaultClient.Do(req)
			if err == nil {
				_, _ = io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
			}
		}()
		return nil
	}
}

func TestLogin_EndToEnd(t *testing.T) {
	useTempCredentials(t)

	idClaims := chatgptClaims("acc_7", "plus")
	idClaims["email"] = "user@example.com"
	accessToken := makeJWT(t, chatgptClaims("acc_7", "plus"))
	idToken := makeJWT(t, idClaims)

	gotForm := startFakeIssuer(t, accessToken, idToken)
	restoreAddr := setCallbackAddrForTests("127.0.0.1:0")
	defer restoreAddr()
	restoreBrowser := setBrowserOpenerForTests(fakeBrowser(t, nil))
	defer restoreBrowser()

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	var out strings.Builder
	result, err := Login(ctx, &out)
	require.NoError(t, err)

	assert.Equal(t, "user@example.com", result.Email)
	assert.Equal(t, "plus", result.Plan)
	assert.Equal(t, "acc_7", result.AccountID)
	assert.Contains(t, out.String(), "/oauth/authorize", "the authorization URL is printed for manual use")

	assert.Equal(t, "authorization_code", gotForm.Get("grant_type"))
	assert.Equal(t, "auth-code-1", gotForm.Get("code"))
	assert.NotEmpty(t, gotForm.Get("code_verifier"))

	creds, err := Load()
	require.NoError(t, err)
	assert.Equal(t, accessToken, creds.AccessToken)
	assert.Equal(t, "refresh-1", creds.RefreshToken)
	assert.Equal(t, "acc_7", creds.AccountID)
	assert.Equal(t, "user@example.com", creds.Email)
	assert.WithinDuration(t, time.Now().Add(time.Hour), creds.ExpiresAt, 5*time.Second)
}

func TestLogin_StateMismatchIsRejected(t *testing.T) {
	useTempCredentials(t)

	startFakeIssuer(t, makeJWT(t, chatgptClaims("acc", "plus")), "")
	restoreAddr := setCallbackAddrForTests("127.0.0.1:0")
	defer restoreAddr()
	restoreBrowser := setBrowserOpenerForTests(fakeBrowser(t, func(callback url.Values) {
		callback.Set("state", "forged")
	}))
	defer restoreBrowser()

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	_, err := Login(ctx, io.Discard)
	require.ErrorContains(t, err, "state mismatch")
	assert.False(t, LoggedIn())
}

func TestLogin_AuthorizationErrorIsSurfaced(t *testing.T) {
	useTempCredentials(t)

	startFakeIssuer(t, "unused", "")
	restoreAddr := setCallbackAddrForTests("127.0.0.1:0")
	defer restoreAddr()
	restoreBrowser := setBrowserOpenerForTests(fakeBrowser(t, func(callback url.Values) {
		callback.Del("code")
		callback.Set("error", "access_denied")
		callback.Set("error_description", "the user cancelled")
	}))
	defer restoreBrowser()

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	_, err := Login(ctx, io.Discard)
	require.ErrorContains(t, err, "access_denied")
	assert.False(t, LoggedIn())
}

func triggerCallbackAsync(ctx context.Context, authURL string, mutate func(callback url.Values)) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		parsed, err := url.Parse(authURL)
		if err != nil {
			return
		}
		query := parsed.Query()

		callback := url.Values{
			"code":  {"auth-code-1"},
			"state": {query.Get("state")},
		}
		if mutate != nil {
			mutate(callback)
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodGet,
			query.Get("redirect_uri")+"?"+callback.Encode(), http.NoBody)
		if err != nil {
			return
		}
		resp, err := http.DefaultClient.Do(req)
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
		}
	}()
	return done
}

func TestStartLogin_ManualURLWithoutBrowserAndReLoginReplacesCredentials(t *testing.T) {
	useTempCredentials(t)

	// Seed existing credentials to verify re-login replacement behavior.
	writeCredentials(t, &Credentials{
		AccessToken:  "old-access-token",
		RefreshToken: "old-refresh-token",
		AccountID:    "acc_old",
		Email:        "old@example.com",
		Plan:         "plus",
		ExpiresAt:    time.Now().Add(time.Hour).UTC(),
	})

	var browserCalls atomic.Int32
	restoreBrowser := setBrowserOpenerForTests(func(context.Context, string) error {
		browserCalls.Add(1)
		return errors.New("browser unavailable in sandbox")
	})
	defer restoreBrowser()

	newIDClaims := chatgptClaims("acc_new", "pro")
	newIDClaims["email"] = "new@example.com"
	newAccess := makeJWT(t, chatgptClaims("acc_new", "pro"))
	newID := makeJWT(t, newIDClaims)
	startFakeIssuer(t, newAccess, newID)

	restoreAddr := setCallbackAddrForTests("127.0.0.1:0")
	defer restoreAddr()

	session, err := StartLogin(t.Context())
	require.NoError(t, err)
	defer func() { _ = session.Close() }()

	// StartLogin must never auto-launch a browser; manual URL usage must work.
	assert.Zero(t, browserCalls.Load())
	assert.Contains(t, session.AuthURL, "/oauth/authorize")

	// Even if the user attempts OpenBrowser and it fails, the flow stays usable.
	require.ErrorContains(t, session.OpenBrowser(t.Context()), "browser unavailable")
	assert.Equal(t, int32(1), browserCalls.Load())

	cbDone := triggerCallbackAsync(t.Context(), session.AuthURL, nil)

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	result, err := session.Wait(ctx)
	<-cbDone
	require.NoError(t, err)
	assert.Equal(t, "new@example.com", result.Email)
	assert.Equal(t, "pro", result.Plan)
	assert.Equal(t, "acc_new", result.AccountID)

	creds, err := Load()
	require.NoError(t, err)
	assert.Equal(t, newAccess, creds.AccessToken)
	assert.Equal(t, "acc_new", creds.AccountID)
	assert.Equal(t, "new@example.com", creds.Email)
}

func TestStartLogin_CancelPreservesExistingCredentials(t *testing.T) {
	useTempCredentials(t)

	existing := &Credentials{
		AccessToken:  "existing-access-token",
		RefreshToken: "existing-refresh-token",
		AccountID:    "acc_existing",
		Email:        "existing@example.com",
		Plan:         "plus",
		ExpiresAt:    time.Now().Add(time.Hour).UTC(),
	}
	writeCredentials(t, existing)

	restoreAddr := setCallbackAddrForTests("127.0.0.1:0")
	defer restoreAddr()

	t.Run("cancel via context", func(t *testing.T) {
		session, err := StartLogin(t.Context())
		require.NoError(t, err)
		defer func() { _ = session.Close() }()

		waitCtx, cancel := context.WithCancel(t.Context())
		cancel()

		_, err = session.Wait(waitCtx)
		require.ErrorIs(t, err, context.Canceled)

		creds, err := Load()
		require.NoError(t, err)
		assert.Equal(t, existing.AccessToken, creds.AccessToken)
		assert.Equal(t, existing.Email, creds.Email)
	})

	t.Run("cancel via Close unblocks Wait and keeps credentials", func(t *testing.T) {
		session, err := StartLogin(t.Context())
		require.NoError(t, err)

		waitDone := make(chan error, 1)
		go func() {
			_, err := session.Wait(t.Context())
			waitDone <- err
		}()

		require.NoError(t, session.Close())

		select {
		case err := <-waitDone:
			require.ErrorIs(t, err, context.Canceled)
		case <-time.After(5 * time.Second):
			t.Fatal("Wait did not unblock after Close")
		}

		creds, err := Load()
		require.NoError(t, err)
		assert.Equal(t, existing.AccessToken, creds.AccessToken)
		assert.Equal(t, existing.AccountID, creds.AccountID)
	})
}

func TestStartLogin_CancelDuringTokenExchangePreservesExistingCredentials(t *testing.T) {
	useTempCredentials(t)

	existing := &Credentials{
		AccessToken:  "existing-access-token",
		RefreshToken: "existing-refresh-token",
		AccountID:    "acc_existing",
		Email:        "existing@example.com",
		Plan:         "plus",
		ExpiresAt:    time.Now().Add(time.Hour).UTC(),
	}
	writeCredentials(t, existing)

	exchangeStarted := make(chan struct{})
	releaseExchange := make(chan struct{})
	issuer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(exchangeStarted)
		select {
		case <-releaseExchange:
		case <-r.Context().Done():
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "should-not-be-saved",
			"refresh_token": "should-not-be-saved-refresh",
			"expires_in":    3600,
		})
	}))
	defer issuer.Close()
	defer setAuthBaseURLForTests(issuer.URL)()
	defer setCallbackAddrForTests("127.0.0.1:0")()

	session, err := StartLogin(t.Context())
	require.NoError(t, err)

	waitDone := make(chan error, 1)
	go func() {
		_, err := session.Wait(t.Context())
		waitDone <- err
	}()

	cbDone := triggerCallbackAsync(t.Context(), session.AuthURL, nil)

	select {
	case <-exchangeStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("token exchange never started")
	}

	// Cancel while the token exchange is in flight.
	_ = session.Close()
	close(releaseExchange)

	select {
	case err := <-waitDone:
		require.Error(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("Wait did not return after cancellation during exchange")
	}
	<-cbDone

	creds, err := Load()
	require.NoError(t, err)
	assert.Equal(t, existing.AccessToken, creds.AccessToken)
	assert.Equal(t, existing.Email, creds.Email)
}

func TestStartLogin_FailuresPreserveExistingCredentials(t *testing.T) {
	useTempCredentials(t)

	existing := &Credentials{
		AccessToken:  "existing-access-token",
		RefreshToken: "existing-refresh-token",
		AccountID:    "acc_existing",
		Email:        "existing@example.com",
		Plan:         "plus",
		ExpiresAt:    time.Now().Add(time.Hour).UTC(),
	}
	writeCredentials(t, existing)

	failingIssuer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "invalid_grant", http.StatusBadRequest)
	}))
	defer failingIssuer.Close()
	defer setAuthBaseURLForTests(failingIssuer.URL)()
	defer setCallbackAddrForTests("127.0.0.1:0")()

	cases := []struct {
		name    string
		mutate  func(url.Values)
		wantErr string
	}{
		{
			name: "state mismatch",
			mutate: func(v url.Values) {
				v.Set("state", "wrong-state")
			},
			wantErr: "state mismatch",
		},
		{
			name: "authorization denied",
			mutate: func(v url.Values) {
				v.Del("code")
				v.Set("error", "access_denied")
				v.Set("error_description", "cancelled by user")
			},
			wantErr: "access_denied",
		},
		{
			name: "missing code",
			mutate: func(v url.Values) {
				v.Del("code")
			},
			wantErr: "no authorization code",
		},
		{
			name:    "token exchange HTTP failure",
			mutate:  nil,
			wantErr: "HTTP 400",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			session, err := StartLogin(t.Context())
			require.NoError(t, err)
			defer func() { _ = session.Close() }()

			cbDone := triggerCallbackAsync(t.Context(), session.AuthURL, tc.mutate)

			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			_, err = session.Wait(ctx)
			<-cbDone
			require.ErrorContains(t, err, tc.wantErr)

			creds, loadErr := Load()
			require.NoError(t, loadErr)
			assert.Equal(t, existing.AccessToken, creds.AccessToken)
			assert.Equal(t, existing.RefreshToken, creds.RefreshToken)
			assert.Equal(t, existing.Email, creds.Email)
		})
	}
}

func TestStartLogin_PortAlreadyInUsePreservesCredentials(t *testing.T) {
	useTempCredentials(t)

	existing := &Credentials{
		AccessToken: "existing-access-token",
		Email:       "existing@example.com",
		ExpiresAt:   time.Now().Add(time.Hour).UTC(),
	}
	writeCredentials(t, existing)

	occupied, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer occupied.Close()

	defer setCallbackAddrForTests(occupied.Addr().String())()

	_, err = StartLogin(t.Context())
	require.ErrorContains(t, err, "is another sign-in already in progress")

	creds, loadErr := Load()
	require.NoError(t, loadErr)
	assert.Equal(t, existing.AccessToken, creds.AccessToken)
}

func TestStartLogin_SaveFailureReturnsHTTPErrorToBrowser(t *testing.T) {
	// Point credentials path under a regular file so MkdirAll/save fails
	// deterministically regardless of user privileges.
	blocker := filepath.Join(t.TempDir(), "not-a-dir")
	restorePath := SetCredentialsPathForTests(filepath.Join(blocker, "chatgpt-auth.json"))
	t.Cleanup(restorePath)

	access := makeJWT(t, chatgptClaims("acc_fail_save", "plus"))
	startFakeIssuer(t, access, "")
	defer setCallbackAddrForTests("127.0.0.1:0")()

	session, err := StartLogin(t.Context())
	require.NoError(t, err)
	defer func() { _ = session.Close() }()
	require.NoError(t, os.RemoveAll(blocker))
	require.NoError(t, os.WriteFile(blocker, []byte("x"), 0o600))

	type cbResp struct {
		status int
		body   string
		err    error
	}
	cbCh := make(chan cbResp, 1)
	go func() {
		parsed, parseErr := url.Parse(session.AuthURL)
		if parseErr != nil {
			cbCh <- cbResp{err: parseErr}
			return
		}
		q := parsed.Query()
		cb := url.Values{"code": {"auth-code-1"}, "state": {q.Get("state")}}
		req, reqErr := http.NewRequestWithContext(t.Context(), http.MethodGet,
			q.Get("redirect_uri")+"?"+cb.Encode(), http.NoBody)
		if reqErr != nil {
			cbCh <- cbResp{err: reqErr}
			return
		}
		resp, doErr := http.DefaultClient.Do(req)
		if doErr != nil {
			cbCh <- cbResp{err: doErr}
			return
		}
		bodyBytes, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		cbCh <- cbResp{status: resp.StatusCode, body: string(bodyBytes)}
	}()

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	_, waitErr := session.Wait(ctx)
	require.Error(t, waitErr)

	cb := <-cbCh
	require.NoError(t, cb.err)
	assert.Equal(t, http.StatusInternalServerError, cb.status)
	assert.Contains(t, cb.body, "Sign-in failed")
	assert.NotContains(t, cb.body, "Signed in to ChatGPT")
}

func TestCancelPreservesSettledLoginFailure(t *testing.T) {
	useTempCredentials(t)
	defer setCallbackAddrForTests("127.0.0.1:0")()
	s, err := StartLogin(t.Context())
	require.NoError(t, err)
	defer func() { _ = s.Close() }()
	failure := errors.New("authorization failed")
	s.settleError(failure)
	result, cancelErr := s.Cancel()
	assert.Nil(t, result)
	require.ErrorIs(t, cancelErr, failure)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = s.Wait(ctx)
	require.ErrorIs(t, err, failure)
}

func TestStartLogin_CancelAfterCommitReportsCommittedResult(t *testing.T) {
	useTempCredentials(t)

	idClaims := chatgptClaims("acc_commit", "pro")
	idClaims["email"] = "committed@example.com"
	access := makeJWT(t, chatgptClaims("acc_commit", "pro"))
	idTok := makeJWT(t, idClaims)
	startFakeIssuer(t, access, idTok)
	defer setCallbackAddrForTests("127.0.0.1:0")()

	session, err := StartLogin(t.Context())
	require.NoError(t, err)
	defer func() { _ = session.Close() }()

	// Complete the browser callback before Wait or Cancel runs.
	cbDone := triggerCallbackAsync(t.Context(), session.AuthURL, nil)
	<-cbDone

	// Cancel now races after persistence already succeeded: it must report the
	// committed result instead of falsely claiming cancellation.
	committed, err := session.Cancel()
	require.NoError(t, err)
	require.NotNil(t, committed)
	assert.Equal(t, "committed@example.com", committed.Email)

	waitResult, waitErr := session.Wait(t.Context())
	require.NoError(t, waitErr)
	require.NotNil(t, waitResult)
	assert.Equal(t, "committed@example.com", waitResult.Email)
}

func TestLoadSnapshot_DoesNotBlockBehindTokenRefresh(t *testing.T) {
	useTempCredentials(t)

	writeCredentials(t, &Credentials{
		AccessToken:  "expired-access",
		RefreshToken: "refresh-token",
		Email:        "snap@example.com",
		Plan:         "plus",
		ExpiresAt:    time.Now().Add(-time.Hour).UTC(),
	})

	refreshStarted := make(chan struct{})
	releaseRefresh := make(chan struct{})
	issuer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(refreshStarted)
		select {
		case <-releaseRefresh:
		case <-r.Context().Done():
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "refreshed-access",
			"expires_in":   3600,
		})
	}))
	defer issuer.Close()
	defer setAuthBaseURLForTests(issuer.URL)()

	refreshDone := make(chan error, 1)
	go func() {
		_, err := AccessToken(t.Context())
		refreshDone <- err
	}()

	select {
	case <-refreshStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("token refresh never started")
	}

	// While AccessToken holds storeMu across the in-flight HTTP refresh,
	// LoadSnapshot must return immediately without blocking.
	snapDone := make(chan *Credentials, 1)
	go func() {
		creds, err := LoadSnapshot()
		if err == nil {
			snapDone <- creds
		} else {
			snapDone <- nil
		}
	}()

	select {
	case creds := <-snapDone:
		require.NotNil(t, creds)
		assert.Equal(t, "snap@example.com", creds.Email)
	case <-time.After(2 * time.Second):
		t.Fatal("LoadSnapshot blocked behind in-flight token refresh")
	}

	close(releaseRefresh)
	require.NoError(t, <-refreshDone)
}

func TestStartLogin_CancelWhileCallbackBlockedBehindTokenRefresh(t *testing.T) {
	useTempCredentials(t)

	writeCredentials(t, &Credentials{
		AccessToken:  "expired-existing-access",
		RefreshToken: "existing-refresh-token",
		Email:        "existing@example.com",
		Plan:         "plus",
		ExpiresAt:    time.Now().Add(-time.Hour).UTC(),
	})

	refreshStarted := make(chan struct{})
	releaseRefresh := make(chan struct{})
	codeExchanged := make(chan struct{})

	issuer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.Header.Get("Content-Type"), "application/json") {
			// Refresh grant from AccessToken (holds storeMu).
			close(refreshStarted)
			select {
			case <-releaseRefresh:
			case <-r.Context().Done():
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "refreshed-existing-access",
				"refresh_token": "existing-refresh-token",
				"expires_in":    3600,
			})
			return
		}
		// Authorization-code exchange from the new login callback.
		newAccess := makeJWT(t, chatgptClaims("acc_cancelled_login", "pro"))
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  newAccess,
			"refresh_token": "cancelled-login-refresh",
			"expires_in":    3600,
		})
		close(codeExchanged)
	}))
	defer issuer.Close()
	defer setAuthBaseURLForTests(issuer.URL)()
	defer setCallbackAddrForTests("127.0.0.1:0")()

	// Start a refresh so storeMu is held across the HTTP call.
	refreshDone := make(chan error, 1)
	go func() {
		_, err := AccessToken(t.Context())
		refreshDone <- err
	}()
	select {
	case <-refreshStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("token refresh never started")
	}

	session, err := StartLogin(t.Context())
	require.NoError(t, err)

	waitDone := make(chan error, 1)
	go func() {
		_, err := session.Wait(t.Context())
		waitDone <- err
	}()

	// Trigger the OAuth callback; it exchanges its code and then blocks on
	// storeMu inside commitCredentials behind the in-flight refresh.
	cbDone := triggerCallbackAsync(t.Context(), session.AuthURL, nil)
	select {
	case <-codeExchanged:
	case <-time.After(5 * time.Second):
		t.Fatal("authorization code exchange never completed")
	}

	// Cancel must return immediately without waiting for storeMu or the 5s
	// HTTP server shutdown, and must settle cancellation before save runs.
	cancelDone := make(chan error, 1)
	go func() {
		_, cancelErr := session.Cancel()
		cancelDone <- cancelErr
	}()
	select {
	case cancelErr := <-cancelDone:
		require.ErrorIs(t, cancelErr, context.Canceled, "cancel must win before commitCredentials acquires storeMu")
	case <-time.After(2 * time.Second):
		t.Fatal("Cancel blocked behind in-flight token refresh")
	}

	// Now let the refresh finish and release storeMu.
	close(releaseRefresh)
	require.NoError(t, <-refreshDone)
	<-cbDone

	select {
	case err := <-waitDone:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(5 * time.Second):
		t.Fatal("Wait did not return after Cancel")
	}

	// Credentials on disk must reflect the refreshed existing login, NOT the
	// cancelled new login.
	creds, err := Load()
	require.NoError(t, err)
	assert.Equal(t, "refreshed-existing-access", creds.AccessToken)
	assert.Equal(t, "existing@example.com", creds.Email)
}

func TestStartLogin_CancelDoesNotBlockBehindGracefulShutdown(t *testing.T) {
	useTempCredentials(t)
	defer setCallbackAddrForTests("127.0.0.1:0")()

	session, err := StartLogin(t.Context())
	require.NoError(t, err)

	handlerEntered := make(chan struct{})
	releaseHandler := make(chan struct{})
	mux, ok := session.server.Handler.(*http.ServeMux)
	require.True(t, ok)
	mux.HandleFunc("/test-stuck", func(w http.ResponseWriter, _ *http.Request) {
		close(handlerEntered)
		<-releaseHandler
		w.WriteHeader(http.StatusOK)
	})

	shutdownEntered := make(chan struct{})
	session.server.RegisterOnShutdown(func() {
		close(shutdownEntered)
	})

	parsed, err := url.Parse(session.RedirectURI)
	require.NoError(t, err)
	stuckURL := parsed.Scheme + "://" + parsed.Host + "/test-stuck"

	reqDone := make(chan struct{})
	go func() {
		defer close(reqDone)
		req, reqErr := http.NewRequestWithContext(t.Context(), http.MethodGet, stuckURL, http.NoBody)
		if reqErr != nil {
			return
		}
		resp, doErr := http.DefaultClient.Do(req)
		if doErr == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
		}
	}()

	select {
	case <-handlerEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("stuck handler was never entered")
	}

	closeDone := make(chan error, 1)
	go func() {
		closeDone <- session.Close()
	}()

	select {
	case <-shutdownEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("graceful Shutdown was never entered")
	}

	// Cancel must abort immediately rather than blocking behind Close's 5s
	// graceful Shutdown on a shared sync.Once, and must interrupt Shutdown too.
	start := time.Now()
	cancelDone := make(chan error, 1)
	go func() {
		_, cancelErr := session.Cancel()
		cancelDone <- cancelErr
	}()

	select {
	case cancelErr := <-cancelDone:
		require.ErrorIs(t, cancelErr, context.Canceled)
		assert.Less(t, time.Since(start), time.Second, "Cancel blocked behind graceful shutdown")
	case <-time.After(time.Second):
		close(releaseHandler)
		t.Fatal("Cancel blocked behind graceful shutdown")
	}

	select {
	case closeErr := <-closeDone:
		require.NoError(t, closeErr)
	case <-time.After(time.Second):
		close(releaseHandler)
		t.Fatal("Close did not unblock after Cancel interrupted graceful shutdown")
	}

	close(releaseHandler)
	<-reqDone
}

func TestStartLogin_OverlappingCallbacksSettleAtomically(t *testing.T) {
	t.Run("failure settled first prevents concurrent callback from saving", func(t *testing.T) {
		useTempCredentials(t)
		writeCredentials(t, &Credentials{
			AccessToken: "existing-access",
			Email:       "existing@example.com",
			ExpiresAt:   time.Now().Add(time.Hour).UTC(),
		})

		startFakeIssuer(t, "should-not-overwrite", "")
		defer setCallbackAddrForTests("127.0.0.1:0")()

		session, err := StartLogin(t.Context())
		require.NoError(t, err)

		cb2AtCommit := make(chan struct{})
		releaseCB2Commit := make(chan struct{})
		var releaseCB2Once sync.Once
		unblockCB2 := func() { releaseCB2Once.Do(func() { close(releaseCB2Commit) }) }
		defer unblockCB2()

		// Pause Callback 2 right at commitCredentials (strictly after
		// exchangeAuthorizationCode succeeds).
		session.onBeforeCommit = func() {
			close(cb2AtCommit)
			<-releaseCB2Commit
		}

		waitCh := make(chan error, 1)
		go func() {
			_, err := session.Wait(t.Context())
			waitCh <- err
		}()

		// Trigger Callback 2 with a valid code and capture its HTTP response
		// so we prove it reached commitCredentials and was rejected there
		// (HTTP 400 "Sign-in cancelled"), not aborted during token exchange.
		type callbackResponse struct {
			status int
			body   string
			err    error
		}
		cb2RespCh := make(chan callbackResponse, 1)
		go func() {
			parsed, parseErr := url.Parse(session.AuthURL)
			if parseErr != nil {
				cb2RespCh <- callbackResponse{err: parseErr}
				return
			}
			q := parsed.Query()
			cb := url.Values{"code": {"auth-code-1"}, "state": {q.Get("state")}}
			req, reqErr := http.NewRequestWithContext(t.Context(), http.MethodGet,
				q.Get("redirect_uri")+"?"+cb.Encode(), http.NoBody)
			if reqErr != nil {
				cb2RespCh <- callbackResponse{err: reqErr}
				return
			}
			resp, doErr := http.DefaultClient.Do(req)
			if doErr != nil {
				cb2RespCh <- callbackResponse{err: doErr}
				return
			}
			bodyBytes, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			cb2RespCh <- callbackResponse{status: resp.StatusCode, body: string(bodyBytes)}
		}()

		select {
		case <-cb2AtCommit:
		case <-time.After(5 * time.Second):
			t.Fatal("callback 2 did not finish code exchange and reach commitCredentials")
		}

		// Callback 1 arrives with an OAuth error and immediately settles the
		// session under s.mu.
		cb1Done := triggerCallbackAsync(t.Context(), session.AuthURL, func(v url.Values) {
			v.Del("code")
			v.Set("error", "access_denied")
			v.Set("error_description", "denied")
		})
		<-cb1Done

		select {
		case <-session.settled:
		case <-time.After(5 * time.Second):
			t.Fatal("callback 1 did not settle session failure")
		}

		// Release Callback 2 into commitCredentials: the settled failure must
		// block persistence atomically.
		unblockCB2()

		var cb2Resp callbackResponse
		select {
		case cb2Resp = <-cb2RespCh:
		case <-time.After(5 * time.Second):
			t.Fatal("callback 2 did not complete after release")
		}
		require.NoError(t, cb2Resp.err)
		assert.Equal(t, http.StatusBadRequest, cb2Resp.status,
			"callback 2 must be rejected at commitCredentials, not during code exchange")
		assert.Contains(t, cb2Resp.body, "Sign-in cancelled")
		assert.NotContains(t, cb2Resp.body, "Signed in to ChatGPT")

		select {
		case err := <-waitCh:
			require.ErrorContains(t, err, "access_denied")
		case <-time.After(5 * time.Second):
			t.Fatal("Wait did not return failure")
		}

		// Because settleError settled atomically under mu, existing credentials
		// were NOT overwritten.
		creds, err := Load()
		require.NoError(t, err)
		assert.Equal(t, "existing-access", creds.AccessToken)
		assert.Equal(t, "existing@example.com", creds.Email)
	})

	t.Run("commit winning before error Wait returns committed result", func(t *testing.T) {
		useTempCredentials(t)

		idClaims := chatgptClaims("acc_winner", "pro")
		idClaims["email"] = "winner@example.com"
		startFakeIssuer(t, makeJWT(t, chatgptClaims("acc_winner", "pro")), makeJWT(t, idClaims))
		defer setCallbackAddrForTests("127.0.0.1:0")()

		session, err := StartLogin(t.Context())
		require.NoError(t, err)
		defer func() { _ = session.Close() }()

		// Callback 1 succeeds and commits while Wait is not yet reading; a
		// later error callback must not overwrite the committed outcome.
		cb1Done := triggerCallbackAsync(t.Context(), session.AuthURL, nil)
		<-cb1Done

		cb2Done := triggerCallbackAsync(t.Context(), session.AuthURL, func(v url.Values) {
			v.Del("code")
			v.Set("error", "access_denied")
		})
		<-cb2Done

		res, err := session.Wait(t.Context())
		require.NoError(t, err)
		require.NotNil(t, res)
		assert.Equal(t, "winner@example.com", res.Email)
	})
}

func TestStartLogin_ListenerFreedImmediatelyOnCancelCloseErrorSuccess(t *testing.T) {
	rebindableAddr := func(t *testing.T, redirectURI string) string {
		t.Helper()
		parsed, err := url.Parse(redirectURI)
		require.NoError(t, err)
		return parsed.Host
	}
	assertRebindable := func(t *testing.T, addr string) {
		t.Helper()
		ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", addr)
		require.NoError(t, err, "listener on %s must be released and rebindable", addr)
		require.NoError(t, ln.Close())
	}

	t.Run("cancel", func(t *testing.T) {
		useTempCredentials(t)
		defer setCallbackAddrForTests("127.0.0.1:0")()

		session, err := StartLogin(t.Context())
		require.NoError(t, err)
		addr := rebindableAddr(t, session.RedirectURI)

		_, cancelErr := session.Cancel()
		require.ErrorIs(t, cancelErr, context.Canceled)
		assertRebindable(t, addr)
	})

	t.Run("close", func(t *testing.T) {
		useTempCredentials(t)
		defer setCallbackAddrForTests("127.0.0.1:0")()

		session, err := StartLogin(t.Context())
		require.NoError(t, err)
		addr := rebindableAddr(t, session.RedirectURI)

		require.NoError(t, session.Close())
		assertRebindable(t, addr)
	})

	t.Run("error", func(t *testing.T) {
		useTempCredentials(t)
		defer setCallbackAddrForTests("127.0.0.1:0")()

		session, err := StartLogin(t.Context())
		require.NoError(t, err)
		addr := rebindableAddr(t, session.RedirectURI)

		cbDone := triggerCallbackAsync(t.Context(), session.AuthURL, func(v url.Values) {
			v.Del("code")
			v.Set("error", "access_denied")
		})
		_, waitErr := session.Wait(t.Context())
		<-cbDone
		require.ErrorContains(t, waitErr, "access_denied")
		assertRebindable(t, addr)
	})

	t.Run("success", func(t *testing.T) {
		useTempCredentials(t)
		startFakeIssuer(t, makeJWT(t, chatgptClaims("acc_ok", "plus")), "")
		defer setCallbackAddrForTests("127.0.0.1:0")()

		session, err := StartLogin(t.Context())
		require.NoError(t, err)
		addr := rebindableAddr(t, session.RedirectURI)

		cbDone := triggerCallbackAsync(t.Context(), session.AuthURL, nil)
		_, waitErr := session.Wait(t.Context())
		<-cbDone
		require.NoError(t, waitErr)
		assertRebindable(t, addr)
	})

	t.Run("committed cancel waits for shared listener close while Wait shuts down and 200 OK completes", func(t *testing.T) {
		useTempCredentials(t)
		idClaims := chatgptClaims("acc_comm_cancel", "pro")
		idClaims["email"] = "commcancel@example.com"
		startFakeIssuer(t, makeJWT(t, chatgptClaims("acc_comm_cancel", "pro")), makeJWT(t, idClaims))
		defer setCallbackAddrForTests("127.0.0.1:0")()

		var gated *gatedCloseListener
		defer setCallbackListenerForTests(func(ctx context.Context, network, addr string) (net.Listener, error) {
			raw, err := (&net.ListenConfig{}).Listen(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			gated = newGatedCloseListener(raw, nil)
			return gated, nil
		})()

		session, err := StartLogin(t.Context())
		require.NoError(t, err)
		require.NotNil(t, gated)
		defer func() { _ = session.Close() }()
		defer gated.release()
		addr := rebindableAddr(t, session.RedirectURI)

		shutdownEntered := make(chan struct{})
		session.server.RegisterOnShutdown(func() {
			close(shutdownEntered)
		})

		afterCommit := make(chan struct{})
		releaseResponse := make(chan struct{})
		var releaseOnce sync.Once
		unblockResponse := func() { releaseOnce.Do(func() { close(releaseResponse) }) }
		defer unblockResponse()

		session.onAfterCommit = func() {
			close(afterCommit)
			<-releaseResponse
		}

		type waitOutcome struct {
			res *LoginResult
			err error
		}
		waitCh := make(chan waitOutcome, 1)
		go func() {
			res, wErr := session.Wait(t.Context())
			waitCh <- waitOutcome{res: res, err: wErr}
		}()

		type cbResp struct {
			status int
			body   string
			err    error
		}
		cbCh := make(chan cbResp, 1)
		go func() {
			parsed, parseErr := url.Parse(session.AuthURL)
			if parseErr != nil {
				cbCh <- cbResp{err: parseErr}
				return
			}
			q := parsed.Query()
			cb := url.Values{"code": {"auth-code-1"}, "state": {q.Get("state")}}
			req, reqErr := http.NewRequestWithContext(t.Context(), http.MethodGet,
				q.Get("redirect_uri")+"?"+cb.Encode(), http.NoBody)
			if reqErr != nil {
				cbCh <- cbResp{err: reqErr}
				return
			}
			resp, doErr := http.DefaultClient.Do(req)
			if doErr != nil {
				cbCh <- cbResp{err: doErr}
				return
			}
			bodyBytes, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			cbCh <- cbResp{status: resp.StatusCode, body: string(bodyBytes)}
		}()

		select {
		case <-afterCommit:
		case <-time.After(5 * time.Second):
			t.Fatal("callback did not commit credentials")
		}
		// Wait wakes on commit and its deferred Close enters http.Server.Shutdown,
		// which calls Close on the shared onceCloseListener and pauses inside the
		// gated underlying Close while the winning 200 OK handler is still paused.
		select {
		case <-gated.closeEntered:
		case <-time.After(5 * time.Second):
			t.Fatal("Wait deferred Shutdown did not begin closing listener")
		}

		// Cancel while Shutdown's underlying listener Close is still in progress
		// and the 200 OK response is still in flight: Cancel must wait for the
		// shared onceCloseListener to finish closing before returning.
		type cancelOutcome struct {
			res *LoginResult
			err error
		}
		cancelCh := make(chan cancelOutcome, 1)
		go func() {
			committed, err := session.Cancel()
			cancelCh <- cancelOutcome{res: committed, err: err}
		}()

		select {
		case out := <-cancelCh:
			t.Fatalf("Cancel returned (%+v, %v) before underlying listener Close finished", out.res, out.err)
		case <-time.After(50 * time.Millisecond):
		}
		assert.False(t, gated.closeFinished.Load(), "underlying Close must still be blocked")
		assert.Equal(t, int32(1), gated.closeCalls.Load(), "underlying Close must only be entered once")

		gated.release()

		var canceled cancelOutcome
		select {
		case canceled = <-cancelCh:
		case <-time.After(5 * time.Second):
			t.Fatal("Cancel did not return after underlying listener Close finished")
		}
		require.NoError(t, canceled.err)
		require.NotNil(t, canceled.res)
		assert.Equal(t, "commcancel@example.com", canceled.res.Email)
		assert.True(t, gated.closeFinished.Load(), "underlying listener must be fully closed before Cancel returns")
		assert.Equal(t, int32(1), gated.closeCalls.Load(), "underlying listener Close must run exactly once")

		assertRebindable(t, addr)

		// Verify graceful Shutdown proceeded past listener close and is still
		// awaiting the in-flight 200 OK handler rather than aborting it.
		select {
		case <-shutdownEntered:
		case <-time.After(5 * time.Second):
			t.Fatal("Wait deferred Shutdown did not proceed after listener close")
		}

		unblockResponse()
		var cb cbResp
		select {
		case cb = <-cbCh:
		case <-time.After(5 * time.Second):
			t.Fatal("browser response did not finish after committed Cancel")
		}
		require.NoError(t, cb.err)
		assert.Equal(t, http.StatusOK, cb.status)
		assert.Contains(t, cb.body, "Signed in to ChatGPT")

		select {
		case w := <-waitCh:
			require.NoError(t, w.err)
			require.NotNil(t, w.res)
			assert.Equal(t, "commcancel@example.com", w.res.Email)
		case <-time.After(5 * time.Second):
			t.Fatal("Wait did not return after response completed")
		}
	})

	t.Run("losing overlapping token exchange does not delay Wait after commit", func(t *testing.T) {
		useTempCredentials(t)

		idClaims := chatgptClaims("acc_fast", "pro")
		idClaims["email"] = "fast@example.com"
		accessToken := makeJWT(t, chatgptClaims("acc_fast", "pro"))
		idToken := makeJWT(t, idClaims)

		slowStarted := make(chan struct{})
		slowCancelled := make(chan struct{})
		issuer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !assert.NoError(t, r.ParseForm()) {
				http.Error(w, "bad form", http.StatusBadRequest)
				return
			}
			if r.PostForm.Get("code") == "slow-code" {
				close(slowStarted)
				<-r.Context().Done()
				close(slowCancelled)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  accessToken,
				"refresh_token": "refresh-fast",
				"id_token":      idToken,
				"expires_in":    3600,
			})
		}))
		defer issuer.Close()
		defer setAuthBaseURLForTests(issuer.URL)()
		defer setCallbackAddrForTests("127.0.0.1:0")()

		session, err := StartLogin(t.Context())
		require.NoError(t, err)

		// Start a losing callback whose token exchange hangs until r.Context() is cancelled.
		slowDone := triggerCallbackAsync(t.Context(), session.AuthURL, func(v url.Values) {
			v.Set("code", "slow-code")
		})
		select {
		case <-slowStarted:
		case <-time.After(5 * time.Second):
			t.Fatal("slow exchange never started")
		}

		// Second callback completes quickly and commits.
		fastDone := triggerCallbackAsync(t.Context(), session.AuthURL, func(v url.Values) {
			v.Set("code", "fast-code")
		})

		start := time.Now()
		res, waitErr := session.Wait(t.Context())
		require.NoError(t, waitErr)
		require.NotNil(t, res)
		assert.Equal(t, "fast@example.com", res.Email)
		assert.Less(t, time.Since(start), 2*time.Second, "Wait must not block for 5s shutdown timeout behind losing exchange")

		<-fastDone
		<-slowCancelled
		<-slowDone
	})
}

func TestStartLogin_CancelPromptlyWhileExternalFileLockHeld(t *testing.T) {
	requireOSFileLock(t)
	path := useTempCredentials(t)
	startFakeIssuer(t, makeJWT(t, chatgptClaims("acc_new", "pro")), "")
	defer setCallbackAddrForTests("127.0.0.1:0")()

	session, err := StartLogin(t.Context())
	require.NoError(t, err)
	defer func() { _ = session.Close() }()

	// Hold the cross-process lock externally so commitCredentials blocks in
	// acquireStoreFileLock rather than finishing immediately.
	releaseRaw, err := tryAcquireFileLock(path + ".lock")
	require.NoError(t, err)
	var releaseOnce sync.Once
	releaseLock := func() {
		releaseOnce.Do(releaseRaw)
	}
	defer releaseLock()

	contended := make(chan struct{})
	var contendedOnce sync.Once
	onFileLockContended = func() {
		contendedOnce.Do(func() { close(contended) })
	}
	t.Cleanup(func() { onFileLockContended = nil })

	cbDone := triggerCallbackAsync(t.Context(), session.AuthURL, nil)
	select {
	case <-contended:
	case <-time.After(5 * time.Second):
		t.Fatal("commitCredentials did not reach file-lock contention")
	}

	// Cancel must return immediately without blocking on the 5s file-lock wait.
	start := time.Now()
	cancelDone := make(chan error, 1)
	go func() {
		_, cancelErr := session.Cancel()
		cancelDone <- cancelErr
	}()
	select {
	case cancelErr := <-cancelDone:
		require.ErrorIs(t, cancelErr, context.Canceled)
		assert.Less(t, time.Since(start), time.Second, "Cancel must not block while commitCredentials waits on the cross-process lock")
	case <-time.After(time.Second):
		releaseLock()
		t.Fatal("Cancel blocked while commitCredentials waited on the cross-process lock")
	}

	// Wait for callback goroutine to exit after reqCtx cancellation, then
	// release the external lock and verify no credentials were persisted.
	select {
	case <-cbDone:
	case <-time.After(2 * time.Second):
		t.Fatal("callback handler did not unwind after Cancel")
	}
	releaseLock()
	assert.False(t, LoggedIn(), "cancelled login must not persist credentials after external lock releases")
}

func TestStartLogin_RequiresRemovalOfUnreadableEntry(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("creating symlinks requires elevated Windows privileges")
	}
	path := useTempCredentials(t)
	target := filepath.Join(t.TempDir(), "missing")
	require.NoError(t, os.Symlink(target, path))

	session, err := StartLogin(t.Context())
	require.ErrorContains(t, err, "remove it manually")
	assert.Nil(t, session)
	link, err := os.Readlink(path)
	require.NoError(t, err)
	assert.Equal(t, target, link)
}

func TestStartLogin_CrossProcessCASPreventsResurrectionAndClobber(t *testing.T) {
	t.Run("does not resurrect credentials after cross-process logout", func(t *testing.T) {
		useTempCredentials(t)
		writeCredentials(t, &Credentials{
			AccessToken: "old-A",
			LoginID:     "login-1",
			AccountID:   "acc_A",
			Email:       "alice@example.com",
			ExpiresAt:   time.Now().Add(time.Hour),
		})

		idClaims := chatgptClaims("acc_A", "pro")
		idClaims["email"] = "alice@example.com"
		startFakeIssuer(t, makeJWT(t, chatgptClaims("acc_A", "pro")), makeJWT(t, idClaims))
		defer setCallbackAddrForTests("127.0.0.1:0")()

		session, err := StartLogin(t.Context())
		require.NoError(t, err)
		defer func() { _ = session.Close() }()

		// Another process signs out while this login is pending.
		removed, err := removeCredentialsFile(t.Context(), nil)
		require.NoError(t, err)
		require.True(t, removed)

		cbDone := triggerCallbackAsync(t.Context(), session.AuthURL, nil)
		<-cbDone

		_, waitErr := session.Wait(t.Context())
		require.ErrorIs(t, waitErr, ErrCredentialsChanged)
		assert.False(t, HasCredentialsFile(), "stale login must not resurrect credentials removed by another process")
	})

	t.Run("rejects stale callback when credentials appeared and were removed", func(t *testing.T) {
		useTempCredentials(t)
		startFakeIssuer(t, makeJWT(t, chatgptClaims("acc_A", "pro")), "")
		defer setCallbackAddrForTests("127.0.0.1:0")()

		session, err := StartLogin(t.Context())
		require.NoError(t, err)
		defer func() { _ = session.Close() }()

		saveWithFileLockForTests(t, &Credentials{AccessToken: "another-login", LoginID: "another-generation"})
		removed, err := removeCredentialsFile(t.Context(), nil)
		require.NoError(t, err)
		require.True(t, removed)

		<-triggerCallbackAsync(t.Context(), session.AuthURL, nil)
		_, err = session.Wait(t.Context())
		require.ErrorIs(t, err, ErrCredentialsChanged)
		assert.False(t, HasCredentialsFile())
	})

	t.Run("does not clobber newer login committed by another process", func(t *testing.T) {
		useTempCredentials(t)
		idClaims := chatgptClaims("acc_old", "plus")
		idClaims["email"] = "old@example.com"
		startFakeIssuer(t, makeJWT(t, chatgptClaims("acc_old", "plus")), makeJWT(t, idClaims))
		defer setCallbackAddrForTests("127.0.0.1:0")()

		session, err := StartLogin(t.Context())
		require.NoError(t, err)
		defer func() { _ = session.Close() }()

		// Another process commits a newer login while this login is pending.
		saveWithFileLockForTests(t, &Credentials{
			AccessToken: "newer-B",
			LoginID:     "login-B",
			AccountID:   "acc_B",
			Email:       "bob@example.com",
			ExpiresAt:   time.Now().Add(time.Hour),
		})

		cbDone := triggerCallbackAsync(t.Context(), session.AuthURL, nil)
		<-cbDone

		_, waitErr := session.Wait(t.Context())
		require.ErrorIs(t, waitErr, ErrCredentialsChanged)

		stored, err := Load()
		require.NoError(t, err)
		assert.Equal(t, "newer-B", stored.AccessToken, "stale login must not overwrite newer credentials")
		assert.Equal(t, "bob@example.com", stored.Email)
	})

	for _, tc := range []struct {
		name, initialID, replacementID string
	}{
		{"new login ID", "login-gen-1", "login-gen-2"},
		{"changed legacy credentials", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			useTempCredentials(t)
			writeCredentials(t, &Credentials{
				AccessToken: "access-A-gen1",
				LoginID:     tc.initialID,
				AccountID:   "acc_A",
				Email:       "alice@example.com",
				ExpiresAt:   time.Now().Add(time.Hour),
			})

			idClaims := chatgptClaims("acc_A", "plus")
			idClaims["email"] = "alice@example.com"
			startFakeIssuer(t, makeJWT(t, chatgptClaims("acc_A", "plus")), makeJWT(t, idClaims))
			defer setCallbackAddrForTests("127.0.0.1:0")()

			session, err := StartLogin(t.Context())
			require.NoError(t, err)
			defer func() { _ = session.Close() }()

			// Another sign-in to the same account completes before this callback.
			saveWithFileLockForTests(t, &Credentials{
				AccessToken: "access-A-newer-signin",
				LoginID:     tc.replacementID,
				AccountID:   "acc_A",
				Email:       "alice@example.com",
				ExpiresAt:   time.Now().Add(time.Hour),
			})

			cbDone := triggerCallbackAsync(t.Context(), session.AuthURL, nil)
			<-cbDone

			_, waitErr := session.Wait(t.Context())
			require.ErrorIs(t, waitErr, ErrCredentialsChanged)

			stored, err := Load()
			require.NoError(t, err)
			assert.Equal(t, "access-A-newer-signin", stored.AccessToken, "stale callback must not overwrite newer same-account sign-in")
			assert.Equal(t, tc.replacementID, stored.LoginID)
		})
	}

	t.Run("allows commit after routine same-account token refresh", func(t *testing.T) {
		useTempCredentials(t)
		writeCredentials(t, &Credentials{
			AccessToken: "access-A-1",
			LoginID:     "login-gen-1",
			AccountID:   "acc_A",
			Email:       "alice@example.com",
			ExpiresAt:   time.Now().Add(time.Minute),
		})

		idClaims := chatgptClaims("acc_B", "pro")
		idClaims["email"] = "bob@example.com"
		startFakeIssuer(t, makeJWT(t, chatgptClaims("acc_B", "pro")), makeJWT(t, idClaims))
		defer setCallbackAddrForTests("127.0.0.1:0")()

		session, err := StartLogin(t.Context())
		require.NoError(t, err)
		defer func() { _ = session.Close() }()

		// Routine background refresh of Account A preserves LoginID while user signs into Account B.
		saveWithFileLockForTests(t, &Credentials{
			AccessToken: "access-A-refreshed",
			LoginID:     "login-gen-1",
			AccountID:   "acc_A",
			Email:       "alice@example.com",
			ExpiresAt:   time.Now().Add(time.Hour),
		})

		cbDone := triggerCallbackAsync(t.Context(), session.AuthURL, nil)
		<-cbDone

		res, waitErr := session.Wait(t.Context())
		require.NoError(t, waitErr)
		require.NotNil(t, res)
		assert.Equal(t, "bob@example.com", res.Email)

		stored, err := Load()
		require.NoError(t, err)
		assert.NotEmpty(t, stored.LoginID)
		assert.NotEqual(t, "login-gen-1", stored.LoginID, "fresh sign-in must stamp a new LoginID")
	})
}

func TestStartLogin_CancelReturnsPromptlyWhileRevalidatePaused(t *testing.T) {
	useTempCredentials(t)

	startFakeIssuer(t, makeJWT(t, chatgptClaims("acc_new", "pro")), "")
	defer setCallbackAddrForTests("127.0.0.1:0")()

	session, err := StartLogin(t.Context())
	require.NoError(t, err)
	defer func() { _ = session.Close() }()

	addr := session.listener.Addr().String()
	revalidateEntered := make(chan struct{})
	releaseRevalidate := make(chan struct{})
	var releaseOnce sync.Once
	unblockRevalidate := func() { releaseOnce.Do(func() { close(releaseRevalidate) }) }
	t.Cleanup(unblockRevalidate)

	session.onBeforeRevalidate = func() {
		close(revalidateEntered)
		<-releaseRevalidate
	}

	type cbResp struct {
		status int
		body   string
		err    error
	}
	cbCh := make(chan cbResp, 1)
	go func() {
		u, parseErr := url.Parse(session.AuthURL)
		if parseErr != nil {
			cbCh <- cbResp{err: parseErr}
			return
		}
		cbURL := u.Query().Get("redirect_uri") + "?code=auth-code&state=" + url.QueryEscape(u.Query().Get("state"))
		resp, reqErr := http.Get(cbURL) //nolint:noctx // local test callback
		if reqErr != nil {
			cbCh <- cbResp{err: reqErr}
			return
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		cbCh <- cbResp{status: resp.StatusCode, body: string(body)}
	}()

	select {
	case <-revalidateEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("commitCredentials did not reach onBeforeRevalidate")
	}

	// Cancel must return promptly without waiting for stalled disk revalidation
	// and must release the callback port immediately.
	start := time.Now()
	cancelDone := make(chan error, 1)
	go func() {
		_, cancelErr := session.Cancel()
		cancelDone <- cancelErr
	}()
	select {
	case cancelErr := <-cancelDone:
		require.ErrorIs(t, cancelErr, context.Canceled)
		assert.Less(t, time.Since(start), time.Second, "Cancel must not block while commitCredentials revalidates on disk")
	case <-time.After(time.Second):
		unblockRevalidate()
		t.Fatal("Cancel blocked while commitCredentials revalidated on disk")
	}

	rebound, bindErr := (&net.ListenConfig{}).Listen(t.Context(), "tcp", addr)
	require.NoError(t, bindErr, "callback port must be immediately rebindable after Cancel")
	_ = rebound.Close()

	// Unblocking revalidation must not save credentials after cancellation.
	unblockRevalidate()

	select {
	case r := <-cbCh:
		if r.err == nil {
			assert.Equal(t, http.StatusBadRequest, r.status)
			assert.Contains(t, r.body, "Sign-in cancelled")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("callback did not exit after revalidation unblocked")
	}

	assert.False(t, LoggedIn(), "cancelled login must not persist credentials after stalled revalidation resumes")
}

type gatedCloseListener struct {
	net.Listener

	closeEntered  chan struct{}
	releaseClose  chan struct{}
	releaseOnce   sync.Once
	closeCalls    atomic.Int32
	closeFinished atomic.Bool
	closeErr      error
}

func newGatedCloseListener(inner net.Listener, closeErr error) *gatedCloseListener {
	return &gatedCloseListener{
		Listener:     inner,
		closeEntered: make(chan struct{}),
		releaseClose: make(chan struct{}),
		closeErr:     closeErr,
	}
}

func (l *gatedCloseListener) release() {
	l.releaseOnce.Do(func() { close(l.releaseClose) })
}

func (l *gatedCloseListener) Close() error {
	if l.closeCalls.Add(1) == 1 {
		close(l.closeEntered)
		<-l.releaseClose
		err := l.Listener.Close()
		l.closeFinished.Store(true)
		if l.closeErr != nil {
			return l.closeErr
		}
		return err
	}
	// Simulate a raw listener whose concurrent Close races ahead with
	// net.ErrClosed while the first Close is still closing the socket.
	return net.ErrClosed
}

func TestOnceCloseListener_ConcurrentCloseWaitsForUnderlyingClose(t *testing.T) {
	t.Run("waits for underlying close to finish and releases port once", func(t *testing.T) {
		raw, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
		require.NoError(t, err)
		addr := raw.Addr().String()

		gated := newGatedCloseListener(raw, nil)
		defer gated.release()
		l := &onceCloseListener{Listener: gated}

		firstErr := make(chan error, 1)
		go func() { firstErr <- l.Close() }()

		select {
		case <-gated.closeEntered:
		case <-time.After(5 * time.Second):
			t.Fatal("first Close did not enter underlying listener Close")
		}

		secondErr := make(chan error, 1)
		go func() { secondErr <- l.Close() }()

		select {
		case err := <-secondErr:
			t.Fatalf("second Close returned (%v) before underlying listener Close finished", err)
		case <-time.After(50 * time.Millisecond):
		}
		assert.False(t, gated.closeFinished.Load())
		assert.Equal(t, int32(1), gated.closeCalls.Load())

		gated.release()

		require.NoError(t, <-firstErr)
		require.NoError(t, <-secondErr)
		assert.True(t, gated.closeFinished.Load())
		assert.Equal(t, int32(1), gated.closeCalls.Load())
		require.NoError(t, l.Close())
		assert.Equal(t, int32(1), gated.closeCalls.Load())

		rebound, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", addr)
		require.NoError(t, err, "listener on %s must be rebindable after Close returns", addr)
		require.NoError(t, rebound.Close())
	})

	t.Run("propagates underlying close error to concurrent callers", func(t *testing.T) {
		raw, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
		require.NoError(t, err)

		wantErr := errors.New("underlying close failed")
		gated := newGatedCloseListener(raw, wantErr)
		defer gated.release()
		l := &onceCloseListener{Listener: gated}

		firstErr := make(chan error, 1)
		go func() { firstErr <- l.Close() }()

		select {
		case <-gated.closeEntered:
		case <-time.After(5 * time.Second):
			t.Fatal("first Close did not enter underlying listener Close")
		}

		secondErr := make(chan error, 1)
		go func() { secondErr <- l.Close() }()

		select {
		case err := <-secondErr:
			t.Fatalf("second Close returned (%v) before underlying listener Close finished", err)
		case <-time.After(50 * time.Millisecond):
		}

		gated.release()

		require.ErrorIs(t, <-firstErr, wantErr)
		require.ErrorIs(t, <-secondErr, wantErr)
		require.ErrorIs(t, l.Close(), wantErr)
		assert.True(t, gated.closeFinished.Load())
		assert.Equal(t, int32(1), gated.closeCalls.Load())
	})
}

func TestStartLogin_SanitizesAndBoundsUntrustedCallbackError(t *testing.T) {
	useTempCredentials(t)
	restoreAddr := setCallbackAddrForTests("127.0.0.1:0")
	defer restoreAddr()

	session, err := StartLogin(t.Context())
	require.NoError(t, err)
	defer func() { _ = session.Close() }()

	evilCode := "access_denied\x1b[31m" + strings.Repeat("x", 200)
	evilDesc := "denied\x1b]52;c;ZXZpbA==\x07\r\n\u009b2J" + strings.Repeat("y", 1000)

	cbDone := triggerCallbackAsync(t.Context(), session.AuthURL, func(v url.Values) {
		v.Del("code")
		v.Set("error", evilCode)
		v.Set("error_description", evilDesc)
	})

	_, waitErr := session.Wait(t.Context())
	<-cbDone

	require.Error(t, waitErr)
	msg := waitErr.Error()
	assert.Contains(t, msg, "access_denied")
	assert.Contains(t, msg, "...")
	assert.Less(t, len(msg), 600, "untrusted callback error must be bounded")
	for _, r := range msg {
		assert.False(t, r < 0x20 || (r >= 0x7f && r <= 0x9f),
			"error must not contain raw terminal control character %U: %q", r, msg)
	}
}

func TestStartLoginSnapshotsAfterCancelledLogoutRollsBack(t *testing.T) {
	requireOSFileLock(t)
	path := useTempCredentials(t)
	writeCredentials(t, &Credentials{AccessToken: "before", LoginID: "existing"})
	require.NoError(t, writeLogoutGeneration(path, "prior-generation"))
	defer setCallbackAddrForTests("127.0.0.1:0")()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	logoutCtx, cancelLogout := context.WithCancel(ctx)
	defer cancelLogout()
	generationWritten := make(chan struct{})
	onBeforeRemoveCredentials = func() {
		close(generationWritten)
		<-logoutCtx.Done()
	}
	contended := make(chan struct{})
	onFileLockContended = sync.OnceFunc(func() { close(contended) })
	t.Cleanup(func() {
		onBeforeRemoveCredentials = nil
		onFileLockContended = nil
	})

	logoutDone := make(chan error, 1)
	go func() {
		_, err := LogoutContext(logoutCtx)
		logoutDone <- err
	}()
	select {
	case <-generationWritten:
	case <-ctx.Done():
		t.Fatal("logout did not write the provisional generation")
	}

	type loginResult struct {
		session *LoginSession
		err     error
	}
	loginDone := make(chan loginResult, 1)
	go func() {
		session, err := StartLogin(ctx)
		loginDone <- loginResult{session: session, err: err}
	}()
	select {
	case <-contended:
		cancelLogout()
	case <-ctx.Done():
		t.Fatal("login did not wait for the pending logout")
	}

	require.ErrorIs(t, <-logoutDone, context.Canceled)
	result := <-loginDone
	require.NoError(t, result.err)
	defer func() { _ = result.session.Close() }()
	assert.Equal(t, "prior-generation", result.session.logoutGeneration)
	assert.Equal(t, "existing", result.session.initialFP.LoginID)
}
