package chatgpt

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/paths"
)

// makeJWT builds an unsigned JWT carrying the given claims. Signature
// verification is never performed on these tokens, so "sig" is enough.
func makeJWT(t *testing.T, claims map[string]any) string {
	t.Helper()
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`))
	payload, err := json.Marshal(claims)
	require.NoError(t, err)
	return header + "." + base64.RawURLEncoding.EncodeToString(payload) + ".sig"
}

func chatgptClaims(accountID, plan string) map[string]any {
	return map[string]any{
		openAIAuthClaim: map[string]any{
			"chatgpt_account_id": accountID,
			"chatgpt_plan_type":  plan,
		},
	}
}

// useTempCredentials points credential storage at a temp file and returns
// its path.
func useTempCredentials(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "chatgpt-auth.json")
	restore := SetCredentialsPathForTests(path)
	t.Cleanup(restore)
	return path
}

func writeCredentials(t *testing.T, creds *Credentials) {
	t.Helper()
	require.NoError(t, save(creds))
}

func TestParseClaims(t *testing.T) {
	claims := chatgptClaims("acc_123", "plus")
	claims["email"] = "user@example.com"
	claims["exp"] = time.Now().Add(time.Hour).Unix()
	token := makeJWT(t, claims)

	parsed := parseClaims(token)

	assert.Equal(t, "acc_123", parsed.AccountID)
	assert.Equal(t, "plus", parsed.Plan)
	assert.Equal(t, "user@example.com", parsed.Email)
	assert.WithinDuration(t, time.Now().Add(time.Hour), parsed.ExpiresAt, 5*time.Second)

	assert.Zero(t, parseClaims(""), "empty token yields zero claims")
	assert.Zero(t, parseClaims("not-a-jwt"), "malformed token yields zero claims")
}

func TestAccountIDFromToken(t *testing.T) {
	token := makeJWT(t, chatgptClaims("acc_42", "pro"))
	assert.Equal(t, "acc_42", AccountIDFromToken(token))
	assert.Empty(t, AccountIDFromToken(makeJWT(t, map[string]any{"email": "x@y.z"})))
}

func TestCredentialsStoreRoundTrip(t *testing.T) {
	path := useTempCredentials(t)

	_, err := Load()
	require.ErrorIs(t, err, ErrNotLoggedIn)
	assert.False(t, LoggedIn())

	creds := &Credentials{
		AccessToken:  "access",
		RefreshToken: "refresh",
		AccountID:    "acc_1",
		Email:        "user@example.com",
		Plan:         "plus",
		ExpiresAt:    time.Now().Add(time.Hour).UTC(),
	}
	writeCredentials(t, creds)

	info, err := os.Stat(path)
	require.NoError(t, err)
	if runtime.GOOS != "windows" {
		assert.Equal(t, os.FileMode(0o600), info.Mode().Perm(), "credentials must be owner-only")
	}

	loaded, err := Load()
	require.NoError(t, err)
	assert.Equal(t, creds.AccessToken, loaded.AccessToken)
	assert.Equal(t, creds.Email, loaded.Email)
	assert.True(t, LoggedIn())

	removed, err := Logout()
	require.NoError(t, err)
	assert.True(t, removed)
	assert.False(t, LoggedIn())

	removed, err = Logout()
	require.NoError(t, err)
	assert.False(t, removed, "second logout finds nothing to remove")
}

func TestLoadCorruptFile(t *testing.T) {
	path := useTempCredentials(t)
	require.NoError(t, os.WriteFile(path, []byte("{not json"), 0o600))

	_, err := Load()
	require.ErrorContains(t, err, "corrupt")
}

func TestCredentialStorageUnavailableUnderTestsWithoutOverride(t *testing.T) {
	// No SetCredentialsPathForTests: the developer's real login must never
	// be read or written by the test suite.
	_, err := Load()
	require.ErrorIs(t, err, ErrNotLoggedIn)
	assert.False(t, LoggedIn())

	removed, err := Logout()
	require.NoError(t, err)
	assert.False(t, removed)

	require.ErrorIs(t, save(&Credentials{AccessToken: "x"}), errCredentialsStorageUnavailable)

	listenCalled := false
	defer setCallbackListenerForTests(func(context.Context, string, string) (net.Listener, error) {
		listenCalled = true
		return nil, assert.AnError
	})()
	_, startErr := StartLogin(t.Context())
	require.ErrorIs(t, startErr, errCredentialsStorageUnavailable)
	assert.False(t, listenCalled, "StartLogin must fail upfront when credential storage is unavailable")
}

func TestAccessToken_ValidTokenIsReturnedWithoutRefresh(t *testing.T) {
	useTempCredentials(t)
	writeCredentials(t, &Credentials{
		AccessToken: "still-valid",
		ExpiresAt:   time.Now().Add(time.Hour),
	})

	token, err := AccessToken(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "still-valid", token)
}

func TestAccessToken_NotLoggedIn(t *testing.T) {
	useTempCredentials(t)

	_, err := AccessToken(t.Context())
	require.ErrorIs(t, err, ErrNotLoggedIn)
}

func TestAccessToken_RefreshesExpiredToken(t *testing.T) {
	useTempCredentials(t)

	newAccess := makeJWT(t, chatgptClaims("acc_9", "pro"))
	var gotRequest map[string]string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/oauth/token", r.URL.Path)
		assert.Equal(t, "application/json", r.Header.Get("Content-Type"))
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&gotRequest))
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  newAccess,
			"refresh_token": "refresh-2",
			"expires_in":    3600,
		})
	}))
	defer server.Close()
	restore := setAuthBaseURLForTests(server.URL)
	defer restore()

	writeCredentials(t, &Credentials{
		AccessToken:  "expired",
		RefreshToken: "refresh-1",
		Plan:         "plus",
		ExpiresAt:    time.Now().Add(-time.Minute),
	})
	_, legacy, err := LoadSnapshotWithFingerprint()
	require.NoError(t, err)

	token, err := AccessToken(t.Context())
	require.NoError(t, err)
	assert.Equal(t, newAccess, token)

	assert.Equal(t, "refresh_token", gotRequest["grant_type"])
	assert.Equal(t, "refresh-1", gotRequest["refresh_token"])
	assert.Equal(t, clientID, gotRequest["client_id"])

	// The refreshed credentials are persisted with rotated tokens and
	// identity re-derived from the fresh access token.
	stored, current, err := LoadSnapshotWithFingerprint()
	require.NoError(t, err)
	assert.NotEmpty(t, stored.LoginID)
	assert.True(t, loginBaseCompatible(legacy, current), "refresh must preserve a pending login on legacy credentials")
	assert.True(t, legacy.matches(current))
	assert.Equal(t, newAccess, stored.AccessToken)
	assert.Equal(t, "refresh-2", stored.RefreshToken)
	assert.Equal(t, "acc_9", stored.AccountID)
	assert.Equal(t, "pro", stored.Plan)
	assert.WithinDuration(t, time.Now().Add(time.Hour), stored.ExpiresAt, 5*time.Second)
}

func TestAccessToken_RefreshRejectedSuggestsSigningInAgain(t *testing.T) {
	useTempCredentials(t)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest)
	}))
	defer server.Close()
	restore := setAuthBaseURLForTests(server.URL)
	defer restore()

	writeCredentials(t, &Credentials{
		AccessToken:  "expired",
		RefreshToken: "revoked",
		ExpiresAt:    time.Now().Add(-time.Minute),
	})

	_, err := AccessToken(t.Context())
	require.ErrorContains(t, err, "docker agent setup")
}

func TestAccessToken_ExpiredWithoutRefreshToken(t *testing.T) {
	useTempCredentials(t)
	writeCredentials(t, &Credentials{
		AccessToken: "expired",
		ExpiresAt:   time.Now().Add(-time.Minute),
	})

	_, err := AccessToken(t.Context())
	require.ErrorIs(t, err, ErrNotLoggedIn)
}

func TestExpiryFromToken(t *testing.T) {
	fromExpiresIn := expiryFromToken(tokenResponse{AccessToken: "x", ExpiresIn: 60})
	assert.WithinDuration(t, time.Now().Add(time.Minute), fromExpiresIn, 5*time.Second)

	exp := time.Now().Add(30 * time.Minute)
	jwtToken := makeJWT(t, map[string]any{"exp": exp.Unix()})
	fromClaim := expiryFromToken(tokenResponse{AccessToken: jwtToken})
	assert.WithinDuration(t, exp, fromClaim, 5*time.Second)

	assert.True(t, expiryFromToken(tokenResponse{AccessToken: "opaque"}).IsZero())
}

func TestCredentialsExpired(t *testing.T) {
	assert.False(t, (&Credentials{}).Expired(), "unknown expiry is not treated as expired")
	assert.False(t, (&Credentials{ExpiresAt: time.Now().Add(time.Hour)}).Expired())
	assert.False(t, (&Credentials{ExpiresAt: time.Now().Add(time.Minute)}).Expired(), "a token with time left has not expired")
	assert.True(t, (&Credentials{ExpiresAt: time.Now().Add(-time.Hour)}).Expired())
}

func TestCredentialsNeedsRefresh(t *testing.T) {
	assert.False(t, (&Credentials{}).NeedsRefresh(), "unknown expiry is not refreshed early")
	assert.False(t, (&Credentials{ExpiresAt: time.Now().Add(time.Hour)}).NeedsRefresh())
	assert.True(t, (&Credentials{ExpiresAt: time.Now().Add(time.Minute)}).NeedsRefresh(), "tokens about to expire refresh early")
	assert.True(t, (&Credentials{ExpiresAt: time.Now().Add(-time.Hour)}).NeedsRefresh())
}

func TestStoredAccessTokenStatus_UsesRealExpiry(t *testing.T) {
	useTempCredentials(t)

	writeCredentials(t, &Credentials{
		AccessToken:  "nearly-expired",
		RefreshToken: "refresh-1",
		ExpiresAt:    time.Now().Add(time.Minute),
	})

	token, expired, err := StoredAccessTokenStatus()
	require.NoError(t, err)
	assert.Equal(t, "nearly-expired", token)
	assert.False(t, expired, "the early-refresh window is not an expiry")
}

func TestRefreshDoesNotReplaceNewLogin(t *testing.T) {
	path := useTempCredentials(t)
	writeCredentials(t, &Credentials{
		AccessToken: "old", RefreshToken: "old-refresh", ExpiresAt: time.Now().Add(-time.Hour),
	})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"access_token":"refreshed"}`))
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(setAuthBaseURLForTests(srv.URL))
	onBeforePersistRefresh = func() {
		// The separate writer takes the file lock without sharing storeMu.
		release, err := acquireStoreFileLock(t.Context(), path)
		require.NoError(t, err)
		defer release()
		require.NoError(t, save(&Credentials{AccessToken: "replacement"}))
	}
	t.Cleanup(func() { onBeforePersistRefresh = nil })

	_, err := AccessToken(t.Context())
	require.NoError(t, err)
	stored, err := Load()
	require.NoError(t, err)
	assert.Equal(t, "replacement", stored.AccessToken)
}

func requireOSFileLock(t *testing.T) {
	t.Helper()
	if activeFileLockMode != storeFileLockOS {
		t.Skip("OS-enforced cross-process file lock is unavailable on this platform")
	}
}

func saveWithFileLockForTests(t *testing.T, creds *Credentials) {
	t.Helper()
	path, ok := credentialsPath()
	require.True(t, ok)
	release, err := acquireStoreFileLock(t.Context(), path)
	require.NoError(t, err)
	defer release()
	require.NoError(t, save(creds))
}

func TestAcquireStoreFileLock_PlatformBehavior(t *testing.T) {
	t.Run("native platform lock mode and host store policy", func(t *testing.T) {
		cfgDir := t.TempDir()
		paths.SetConfigDir(cfgDir)
		t.Cleanup(func() { paths.SetConfigDir("") })

		hostAuthPath := filepath.Join(cfgDir, authFileName)
		hostBytes := []byte(`{"access_token":"native-host-token","account_id":"acc_host","email":"host@example.com"}`)
		require.NoError(t, os.WriteFile(hostAuthPath, hostBytes, 0o600))

		switch defaultFileLockMode {
		case storeFileLockOS:
			gotPath, ok := defaultCredentialsPath()
			require.True(t, ok, "OS-locked platforms must expose the default host credentials path")
			assert.Equal(t, hostAuthPath, gotPath)

			path := useTempCredentials(t)
			release, err := acquireStoreFileLock(t.Context(), path)
			require.NoError(t, err)

			// A second non-blocking attempt must observe contention until released.
			_, contendErr := tryAcquireFileLock(path + ".lock")
			require.Error(t, contendErr)
			assert.True(t, isLockUnavailable(contendErr))

			release()

			release2, err := acquireStoreFileLock(t.Context(), path)
			require.NoError(t, err)
			release2()
		case storeFileLockSingleProcessNoop:
			assert.Equal(t, "js", runtime.GOOS)

			// Enforced isolation: js/wasm must never expose or mutate the host's
			// shared <config-dir>/chatgpt-auth.json even under Node where fs works.
			gotPath, ok := defaultCredentialsPath()
			assert.False(t, ok, "js/wasm must isolate itself from the shared host credential store")
			assert.Empty(t, gotPath)

			assert.False(t, HasCredentialsFile())
			_, loadErr := Load()
			require.ErrorIs(t, loadErr, ErrNotLoggedIn)
			_, tokErr := AccessToken(t.Context())
			require.ErrorIs(t, tokErr, ErrNotLoggedIn)
			removed, logoutErr := LogoutContext(t.Context())
			require.NoError(t, logoutErr)
			assert.False(t, removed)

			listenCalled := false
			restoreListen := setCallbackListenerForTests(func(context.Context, string, string) (net.Listener, error) {
				listenCalled = true
				return nil, assert.AnError
			})
			_, startErr := StartLogin(t.Context())
			restoreListen()
			require.ErrorIs(t, startErr, errCredentialsStorageUnavailable)
			assert.False(t, listenCalled, "StartLogin must fail upfront when host store is isolated")

			afterHost, readErr := os.ReadFile(hostAuthPath)
			require.NoError(t, readErr)
			assert.Equal(t, hostBytes, afterHost, "isolated js/wasm must leave host credentials untouched")

			// With an explicit test-private path, in-process locking and CAS work
			// without creating a sentinel lockfile.
			path := useTempCredentials(t)
			release, err := acquireStoreFileLock(t.Context(), path)
			require.NoError(t, err)
			release()

			_, statErr := os.Lstat(path + ".lock")
			require.ErrorIs(t, statErr, os.ErrNotExist, "js/wasm no-op lock must not create a sentinel lockfile")

			canceledCtx, cancel := context.WithCancel(t.Context())
			cancel()
			_, cancelErr := acquireStoreFileLock(canceledCtx, path)
			require.ErrorIs(t, cancelErr, context.Canceled)
		case storeFileLockUnsupported:
			path := useTempCredentials(t)
			_, lockErr := acquireStoreFileLock(t.Context(), path)
			require.ErrorIs(t, lockErr, errUnsupportedFileLock)
		default:
			t.Fatalf("unexpected defaultFileLockMode: %d", defaultFileLockMode)
		}
	})

	t.Run("unsupported platform fails closed upfront", func(t *testing.T) {
		path := useTempCredentials(t)
		writeCredentials(t, &Credentials{
			AccessToken: "keep-me",
			AccountID:   "acc_A",
			Email:       "alice@example.com",
			ExpiresAt:   time.Now().Add(time.Hour),
		})
		_, fp, err := LoadSnapshotWithFingerprint()
		require.NoError(t, err)
		rawBefore, err := os.ReadFile(path)
		require.NoError(t, err)

		defer setFileLockModeForTests(storeFileLockUnsupported)()

		listenCalled := false
		defer setCallbackListenerForTests(func(context.Context, string, string) (net.Listener, error) {
			listenCalled = true
			return nil, assert.AnError
		})()

		_, startErr := StartLogin(t.Context())
		require.ErrorIs(t, startErr, errUnsupportedFileLock)
		assert.False(t, listenCalled, "StartLogin must fail upfront before binding the callback listener")

		_, lockErr := acquireStoreFileLock(t.Context(), path)
		require.ErrorIs(t, lockErr, errUnsupportedFileLock)

		removed, logoutErr := LogoutIfMatchesContext(t.Context(), &fp)
		require.ErrorIs(t, logoutErr, errUnsupportedFileLock)
		assert.False(t, removed)
		assert.True(t, LoggedIn(), "fail-closed refusal must leave credentials intact")

		saveErr := saveIfUnchanged(t.Context(), rawBefore, &Credentials{AccessToken: "new"})
		require.ErrorIs(t, saveErr, errUnsupportedFileLock)

		_, statErr := os.Lstat(path + ".lock")
		require.ErrorIs(t, statErr, os.ErrNotExist, "unsupported target must not create a sentinel lockfile")
	})
}

func TestHasCredentialsFile(t *testing.T) {
	// Without override under go test, must never inspect the developer's real file.
	assert.False(t, HasCredentialsFile())

	path := useTempCredentials(t)
	assert.False(t, HasCredentialsFile())

	require.NoError(t, os.WriteFile(path, []byte(`{"refresh_token":"rt"}`), 0o600))
	assert.True(t, HasCredentialsFile())
	_, err := LoadSnapshot()
	require.ErrorIs(t, err, ErrNotLoggedIn)

	removed, err := LogoutContext(t.Context())
	require.NoError(t, err)
	assert.True(t, removed)
	assert.False(t, HasCredentialsFile())
}

func TestLogoutContext_RemovesCorruptFile(t *testing.T) {
	path := useTempCredentials(t)
	require.NoError(t, os.WriteFile(path, []byte("{not json"), 0o600))

	removed, err := LogoutContext(t.Context())
	require.NoError(t, err)
	assert.True(t, removed)
	assert.False(t, HasCredentialsFile())
}

func TestLogoutContext_PreCanceledLeavesCredentialsIntact(t *testing.T) {
	useTempCredentials(t)
	writeCredentials(t, &Credentials{
		AccessToken: "keep-me",
		ExpiresAt:   time.Now().Add(time.Hour),
	})

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	removed, err := LogoutContext(ctx)
	require.ErrorIs(t, err, context.Canceled)
	assert.False(t, removed)

	stored, err := Load()
	require.NoError(t, err)
	assert.Equal(t, "keep-me", stored.AccessToken)
}

func TestLogoutContext_CancelsWhileRefreshHoldsStoreLock(t *testing.T) {
	useTempCredentials(t)

	refreshStarted := make(chan struct{})
	releaseRefresh := make(chan struct{})
	unblockRefresh := sync.OnceFunc(func() { close(releaseRefresh) })
	newAccess := makeJWT(t, chatgptClaims("acc_refreshed", "plus"))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(refreshStarted)
		<-releaseRefresh
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  newAccess,
			"refresh_token": "refresh-2",
			"expires_in":    3600,
		})
	}))
	defer server.Close()
	defer unblockRefresh()
	restore := setAuthBaseURLForTests(server.URL)
	defer restore()

	writeCredentials(t, &Credentials{
		AccessToken:  "expired",
		RefreshToken: "refresh-1",
		ExpiresAt:    time.Now().Add(-time.Minute),
	})

	refreshDone := make(chan error, 1)
	go func() {
		_, err := AccessToken(t.Context())
		refreshDone <- err
	}()

	<-refreshStarted

	logoutCtx, cancelLogout := context.WithCancel(t.Context())
	type logoutRes struct {
		removed bool
		err     error
	}
	logoutDone := make(chan logoutRes, 1)
	go func() {
		removed, err := LogoutContext(logoutCtx)
		logoutDone <- logoutRes{removed: removed, err: err}
	}()

	// Cancel logout while AccessToken still holds storeMu across the HTTP call.
	cancelLogout()

	select {
	case res := <-logoutDone:
		require.ErrorIs(t, res.err, context.Canceled)
		assert.False(t, res.removed)
	case <-time.After(2 * time.Second):
		t.Fatal("LogoutContext blocked on storeMu instead of respecting cancellation")
	}

	unblockRefresh()
	require.NoError(t, <-refreshDone)

	// Because logout was cancelled before acquiring storeMu, credentials remain intact.
	stored, err := Load()
	require.NoError(t, err)
	assert.Equal(t, newAccess, stored.AccessToken)
}

func TestLogoutContext_SerializedAfterRefreshPreventsResurrection(t *testing.T) {
	useTempCredentials(t)

	refreshStarted := make(chan struct{})
	releaseRefresh := make(chan struct{})
	newAccess := makeJWT(t, chatgptClaims("acc_refreshed", "plus"))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(refreshStarted)
		<-releaseRefresh
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  newAccess,
			"refresh_token": "refresh-2",
			"expires_in":    3600,
		})
	}))
	defer server.Close()
	restore := setAuthBaseURLForTests(server.URL)
	defer restore()

	writeCredentials(t, &Credentials{
		AccessToken:  "expired",
		RefreshToken: "refresh-1",
		ExpiresAt:    time.Now().Add(-time.Minute),
	})

	refreshDone := make(chan error, 1)
	go func() {
		_, err := AccessToken(t.Context())
		refreshDone <- err
	}()

	<-refreshStarted

	type logoutRes struct {
		removed bool
		err     error
	}
	logoutDone := make(chan logoutRes, 1)
	go func() {
		removed, err := LogoutContext(t.Context())
		logoutDone <- logoutRes{removed: removed, err: err}
	}()

	close(releaseRefresh)
	require.NoError(t, <-refreshDone)

	res := <-logoutDone
	require.NoError(t, res.err)
	assert.True(t, res.removed)
	assert.False(t, LoggedIn(), "in-flight refresh must not resurrect credentials after logout")
}

func TestAccessToken_CrossProcessUnlinkDuringRefreshDoesNotResurrect(t *testing.T) {
	path := useTempCredentials(t)

	refreshStarted := make(chan struct{})
	releaseRefresh := make(chan struct{})
	var releaseOnce sync.Once
	unblockRefresh := func() { releaseOnce.Do(func() { close(releaseRefresh) }) }
	newAccess := makeJWT(t, chatgptClaims("acc_A", "plus"))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(refreshStarted)
		<-releaseRefresh
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  newAccess,
			"refresh_token": "refresh-2",
			"expires_in":    3600,
		})
	}))
	defer server.Close()
	defer unblockRefresh()
	restore := setAuthBaseURLForTests(server.URL)
	defer restore()

	writeCredentials(t, &Credentials{
		AccessToken:  "expired",
		RefreshToken: "refresh-1",
		AccountID:    "acc_A",
		Email:        "alice@example.com",
		ExpiresAt:    time.Now().Add(-time.Minute),
	})

	refreshDone := make(chan error, 1)
	go func() {
		_, err := AccessToken(t.Context())
		refreshDone <- err
	}()

	<-refreshStarted

	// Simulate a second process signing out while Process A's HTTP refresh is
	// in flight (bypasses in-process storeMu, uses the cross-process file lock).
	removed, err := removeCredentialsFile(t.Context(), nil)
	require.NoError(t, err)
	assert.True(t, removed)

	unblockRefresh()
	require.NoError(t, <-refreshDone)

	// The completed refresh in Process A must NOT recreate the unlinked file.
	_, statErr := os.Stat(path)
	require.ErrorIs(t, statErr, os.ErrNotExist)
	assert.False(t, HasCredentialsFile())
}

func TestAccessToken_CrossProcessReplacementDuringRefreshDoesNotClobber(t *testing.T) {
	useTempCredentials(t)

	refreshStarted := make(chan struct{})
	releaseRefresh := make(chan struct{})
	var releaseOnce sync.Once
	unblockRefresh := func() { releaseOnce.Do(func() { close(releaseRefresh) }) }
	refreshedA := makeJWT(t, chatgptClaims("acc_A", "plus"))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(refreshStarted)
		<-releaseRefresh
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  refreshedA,
			"refresh_token": "refresh-A-2",
			"expires_in":    3600,
		})
	}))
	defer server.Close()
	defer unblockRefresh()
	restore := setAuthBaseURLForTests(server.URL)
	defer restore()

	writeCredentials(t, &Credentials{
		AccessToken:  "expired-A",
		RefreshToken: "refresh-A-1",
		AccountID:    "acc_A",
		Email:        "alice@example.com",
		ExpiresAt:    time.Now().Add(-time.Minute),
	})

	refreshDone := make(chan error, 1)
	go func() {
		_, err := AccessToken(t.Context())
		refreshDone <- err
	}()

	<-refreshStarted

	// Simulate a second process replacing the file with Account B.
	saveWithFileLockForTests(t, &Credentials{
		AccessToken:  "access-B",
		RefreshToken: "refresh-B",
		AccountID:    "acc_B",
		Email:        "bob@example.com",
		ExpiresAt:    time.Now().Add(time.Hour),
	})

	unblockRefresh()
	require.NoError(t, <-refreshDone)

	stored, err := Load()
	require.NoError(t, err)
	assert.Equal(t, "access-B", stored.AccessToken, "stale refresh must not overwrite Account B")
	assert.Equal(t, "bob@example.com", stored.Email)
}

func TestLogoutIfMatchesContext_GuardsAgainstStaleConfirmationAndAllowsSameAccountRefresh(t *testing.T) {
	t.Run("rejects deleting replacement account", func(t *testing.T) {
		useTempCredentials(t)
		writeCredentials(t, &Credentials{
			AccessToken: "access-A",
			AccountID:   "acc_A",
			Email:       "alice@example.com",
			ExpiresAt:   time.Now().Add(time.Hour),
		})

		_, fpA, err := LoadSnapshotWithFingerprint()
		require.NoError(t, err)

		// Another process signs in as Account B before confirmation executes.
		writeCredentials(t, &Credentials{
			AccessToken: "access-B",
			AccountID:   "acc_B",
			Email:       "bob@example.com",
			ExpiresAt:   time.Now().Add(time.Hour),
		})

		removed, err := LogoutIfMatchesContext(t.Context(), &fpA)
		require.ErrorIs(t, err, ErrCredentialsChanged)
		assert.False(t, removed)

		stored, loadErr := Load()
		require.NoError(t, loadErr)
		assert.Equal(t, "bob@example.com", stored.Email)
	})

	t.Run("removes matching corrupt file and rejects replacement after corrupt confirmation", func(t *testing.T) {
		path := useTempCredentials(t)
		require.NoError(t, os.WriteFile(path, []byte("{corrupt"), 0o600))

		_, fpCorrupt, err := LoadSnapshotWithFingerprint()
		require.Error(t, err)
		require.True(t, fpCorrupt.Exists)
		require.False(t, fpCorrupt.Unreadable)
		require.NotEmpty(t, fpCorrupt.Digest)

		// Replacing the corrupt file with a valid login must be refused.
		writeCredentials(t, &Credentials{
			AccessToken: "fresh-valid",
			AccountID:   "acc_B",
			Email:       "bob@example.com",
			ExpiresAt:   time.Now().Add(time.Hour),
		})

		removed, err := LogoutIfMatchesContext(t.Context(), &fpCorrupt)
		require.ErrorIs(t, err, ErrCredentialsChanged)
		assert.False(t, removed)
		assert.True(t, LoggedIn())

		// Confirming an unchanged corrupt file removes it cleanly.
		require.NoError(t, os.WriteFile(path, []byte("{corrupt-2"), 0o600))
		_, fpCorrupt2, err := LoadSnapshotWithFingerprint()
		require.Error(t, err)
		removed, err = LogoutIfMatchesContext(t.Context(), &fpCorrupt2)
		require.NoError(t, err)
		assert.True(t, removed)
		assert.False(t, HasCredentialsFile())
	})

	t.Run("rejects stale confirmation after a new login to the same account", func(t *testing.T) {
		useTempCredentials(t)
		creds := &Credentials{AccessToken: "old", AccountID: "acc_A", Email: "alice@example.com", LoginID: "first"}
		writeCredentials(t, creds)
		_, fingerprint, err := LoadSnapshotWithFingerprint()
		require.NoError(t, err)

		creds.AccessToken = "new"
		creds.LoginID = "second"
		saveWithFileLockForTests(t, creds)

		removed, err := LogoutIfMatchesContext(t.Context(), &fingerprint)
		require.ErrorIs(t, err, ErrCredentialsChanged)
		assert.False(t, removed)
		stored, err := Load()
		require.NoError(t, err)
		assert.Equal(t, "second", stored.LoginID)
	})

	t.Run("requires fresh confirmation after same-account legacy credentials change", func(t *testing.T) {
		useTempCredentials(t)
		creds := &Credentials{AccessToken: "old", AccountID: "acc_A", Email: "alice@example.com"}
		writeCredentials(t, creds)
		_, expected, err := LoadSnapshotWithFingerprint()
		require.NoError(t, err)

		creds.AccessToken = "replacement"
		saveWithFileLockForTests(t, creds)
		removed, err := LogoutIfMatchesContext(t.Context(), &expected)
		require.ErrorIs(t, err, ErrCredentialsChanged)
		assert.False(t, removed)

		_, current, err := LoadSnapshotWithFingerprint()
		require.NoError(t, err)
		removed, err = LogoutIfMatchesContext(t.Context(), &current)
		require.NoError(t, err)
		assert.True(t, removed)
	})

	t.Run("allows removal after same-account token refresh", func(t *testing.T) {
		useTempCredentials(t)
		writeCredentials(t, &Credentials{
			AccessToken: "access-A-1",
			AccountID:   "acc_A",
			LoginID:     "first",
			Email:       "alice@example.com",
			ExpiresAt:   time.Now().Add(time.Minute),
		})

		_, fpA, err := LoadSnapshotWithFingerprint()
		require.NoError(t, err)

		// Routine token refresh for the same account updates access token.
		writeCredentials(t, &Credentials{
			AccessToken: "access-A-2",
			AccountID:   "acc_A",
			LoginID:     "first",
			Email:       "alice@example.com",
			ExpiresAt:   time.Now().Add(time.Hour),
		})

		removed, err := LogoutIfMatchesContext(t.Context(), &fpA)
		require.NoError(t, err)
		assert.True(t, removed)
		assert.False(t, LoggedIn())
	})

	t.Run("allows same-account refresh without AccountID via email fallback and enriches missing AccountID", func(t *testing.T) {
		useTempCredentials(t)
		writeCredentials(t, &Credentials{
			AccessToken: "access-1",
			LoginID:     "same-login",
			Email:       "Alice@Example.com",
			ExpiresAt:   time.Now().Add(time.Minute),
		})

		_, fpAlice, err := LoadSnapshotWithFingerprint()
		require.NoError(t, err)
		assert.Empty(t, fpAlice.AccountID)

		// Different account without AccountID must be refused.
		writeCredentials(t, &Credentials{
			AccessToken: "access-bob",
			LoginID:     "same-login",
			Email:       "bob@example.com",
			ExpiresAt:   time.Now().Add(time.Hour),
		})
		removed, err := LogoutIfMatchesContext(t.Context(), &fpAlice)
		require.ErrorIs(t, err, ErrCredentialsChanged)
		assert.False(t, removed)

		// Different email with a new AccountID must be refused.
		writeCredentials(t, &Credentials{
			AccessToken: "access-bob-id",
			LoginID:     "same-login",
			AccountID:   "acc_bob",
			Email:       "bob@example.com",
			ExpiresAt:   time.Now().Add(time.Hour),
		})
		removed, err = LogoutIfMatchesContext(t.Context(), &fpAlice)
		require.ErrorIs(t, err, ErrCredentialsChanged)
		assert.False(t, removed)

		// Refresh that populates a previously missing AccountID for the same
		// email (case-insensitive) must be allowed.
		writeCredentials(t, &Credentials{
			AccessToken: "access-enriched",
			LoginID:     "same-login",
			AccountID:   "acc_alice",
			Email:       "alice@example.com",
			ExpiresAt:   time.Now().Add(time.Hour),
		})
		removed, err = LogoutIfMatchesContext(t.Context(), &fpAlice)
		require.NoError(t, err)
		assert.True(t, removed)
		assert.False(t, LoggedIn())

		// Same email with a conflicting AccountID or a dropped AccountID must be refused.
		writeCredentials(t, &Credentials{
			AccessToken: "access-id-1",
			LoginID:     "same-login",
			AccountID:   "acc_workspace_1",
			Email:       "alice@example.com",
			ExpiresAt:   time.Now().Add(time.Hour),
		})
		_, fpWithID, err := LoadSnapshotWithFingerprint()
		require.NoError(t, err)

		writeCredentials(t, &Credentials{
			AccessToken: "access-id-2",
			LoginID:     "same-login",
			AccountID:   "acc_workspace_2",
			Email:       "alice@example.com",
			ExpiresAt:   time.Now().Add(time.Hour),
		})
		removed, err = LogoutIfMatchesContext(t.Context(), &fpWithID)
		require.ErrorIs(t, err, ErrCredentialsChanged)
		assert.False(t, removed)

		writeCredentials(t, &Credentials{
			AccessToken: "access-no-id",
			LoginID:     "same-login",
			Email:       "alice@example.com",
			ExpiresAt:   time.Now().Add(time.Hour),
		})
		removed, err = LogoutIfMatchesContext(t.Context(), &fpWithID)
		require.ErrorIs(t, err, ErrCredentialsChanged)
		assert.False(t, removed)

		// Same email (case-insensitive) with empty AccountID on both sides succeeds.
		writeCredentials(t, &Credentials{
			AccessToken: "access-2",
			LoginID:     "same-login",
			Email:       "alice@example.com",
			ExpiresAt:   time.Now().Add(time.Hour),
		})
		removed, err = LogoutIfMatchesContext(t.Context(), &fpAlice)
		require.NoError(t, err)
		assert.True(t, removed)
		assert.False(t, LoggedIn())
	})

	t.Run("cancels promptly while file lock is held externally", func(t *testing.T) {
		requireOSFileLock(t)
		path := useTempCredentials(t)
		writeCredentials(t, &Credentials{
			AccessToken: "access-A",
			AccountID:   "acc_A",
			Email:       "alice@example.com",
			ExpiresAt:   time.Now().Add(time.Hour),
		})
		_, fpA, err := LoadSnapshotWithFingerprint()
		require.NoError(t, err)

		releaseLock, err := tryAcquireFileLock(path + ".lock")
		require.NoError(t, err)
		defer releaseLock()

		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() {
			_, err := LogoutIfMatchesContext(ctx, &fpA)
			done <- err
		}()

		cancel()
		select {
		case err := <-done:
			require.ErrorIs(t, err, context.Canceled)
		case <-time.After(2 * time.Second):
			t.Fatal("LogoutIfMatchesContext did not respect cancellation while waiting on file lock")
		}
		assert.True(t, LoggedIn(), "cancelled logout must leave credentials intact")
	})

	t.Run("unreadable file directory and symlinks fail closed", func(t *testing.T) {
		// Unreadable fingerprint never matches another fingerprint.
		unreadableFP := CredentialsFingerprint{Exists: true, Unreadable: true}
		assert.False(t, unreadableFP.matches(unreadableFP))

		// Directory at credentials path fails closed on every OS (including Windows).
		path := useTempCredentials(t)
		require.NoError(t, os.Mkdir(path, 0o700))

		_, fpDir, err := LoadSnapshotWithFingerprint()
		require.Error(t, err)
		assert.True(t, fpDir.Exists)
		assert.True(t, fpDir.Unreadable)

		removed, err := LogoutIfMatchesContext(t.Context(), &fpDir)
		require.ErrorIs(t, err, ErrCredentialsChanged)
		assert.False(t, removed)
		assert.True(t, HasCredentialsFile(), "directory must remain intact when fingerprint fails closed")
		require.NoError(t, os.Remove(path))

		if runtime.GOOS != "windows" {
			if os.Geteuid() != 0 {
				// Permission-denied regular file fails closed.
				require.NoError(t, os.WriteFile(path, []byte("secret"), 0o600))
				require.NoError(t, os.Chmod(path, 0o000))
				t.Cleanup(func() { _ = os.Chmod(path, 0o600) })

				_, fpPerm, err := LoadSnapshotWithFingerprint()
				require.Error(t, err)
				assert.True(t, fpPerm.Exists)
				assert.True(t, fpPerm.Unreadable)

				removed, err = LogoutIfMatchesContext(t.Context(), &fpPerm)
				require.ErrorIs(t, err, ErrCredentialsChanged)
				assert.False(t, removed)
				assert.True(t, HasCredentialsFile())
				require.NoError(t, os.Chmod(path, 0o600))
				require.NoError(t, os.Remove(path))
			}

			// Dangling symlink fails closed.
			require.NoError(t, os.Symlink(filepath.Join(t.TempDir(), "missing"), path))
			_, fpDangling, err := LoadSnapshotWithFingerprint()
			require.Error(t, err)
			assert.True(t, fpDangling.Exists)
			assert.True(t, fpDangling.Unreadable)

			removed, err = LogoutIfMatchesContext(t.Context(), &fpDangling)
			require.ErrorIs(t, err, ErrCredentialsChanged)
			assert.False(t, removed)
			assert.True(t, HasCredentialsFile())
			require.NoError(t, os.Remove(path))

			// Readable symlink also fails closed instead of following the link.
			target := filepath.Join(t.TempDir(), "real-auth.json")
			require.NoError(t, os.WriteFile(target, []byte(`{"access_token":"tok"}`), 0o600))
			require.NoError(t, os.Symlink(target, path))
			_, fpLink, err := LoadSnapshotWithFingerprint()
			require.Error(t, err)
			assert.True(t, fpLink.Exists)
			assert.True(t, fpLink.Unreadable)

			removed, err = LogoutIfMatchesContext(t.Context(), &fpLink)
			require.ErrorIs(t, err, ErrCredentialsChanged)
			assert.False(t, removed)
			assert.True(t, HasCredentialsFile())
		}
	})

	t.Run("cancel after generation write preserves credentials while post-unlink cancel preserves removal", func(t *testing.T) {
		path := useTempCredentials(t)
		require.NoError(t, writeLogoutGeneration(path, "prior-generation"))
		writeCredentials(t, &Credentials{
			AccessToken: "keep-if-cancelled",
			AccountID:   "acc_A",
			Email:       "alice@example.com",
			ExpiresAt:   time.Now().Add(time.Hour),
		})
		_, fpA, err := LoadSnapshotWithFingerprint()
		require.NoError(t, err)

		// Cancel after the generation write and before os.Remove.
		ctx, cancel := context.WithCancel(t.Context())
		onBeforeRemoveCredentials = func() {
			cancel()
		}
		t.Cleanup(func() { onBeforeRemoveCredentials = nil })

		removed, err := LogoutIfMatchesContext(ctx, &fpA)
		onBeforeRemoveCredentials = nil
		require.ErrorIs(t, err, context.Canceled)
		assert.False(t, removed)
		assert.True(t, LoggedIn(), "cancellation before unlink must leave credentials intact")
		generation, err := readLogoutGeneration(path)
		require.NoError(t, err)
		assert.Equal(t, "prior-generation", generation)

		// Ordering 2: unlink completes before cancel -> returns (true, nil).
		ctx2, cancel2 := context.WithCancel(t.Context())
		removed, err = LogoutIfMatchesContext(ctx2, &fpA)
		cancel2()
		require.NoError(t, err)
		assert.True(t, removed)
		assert.False(t, LoggedIn())
	})
}

func TestAccessToken_CallerCancelAfterExchangeStillPersistsRotatedRefreshToken(t *testing.T) {
	useTempCredentials(t)

	ctx, cancel := context.WithCancel(t.Context())
	newAccess := makeJWT(t, chatgptClaims("acc_A", "plus"))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  newAccess,
			"refresh_token": "rotated-refresh-2",
			"expires_in":    3600,
		})
	}))
	defer server.Close()
	restore := setAuthBaseURLForTests(server.URL)
	defer restore()

	writeCredentials(t, &Credentials{
		AccessToken:  "expired",
		RefreshToken: "old-refresh-1",
		LoginID:      "login-gen-1",
		AccountID:    "acc_A",
		Email:        "alice@example.com",
		ExpiresAt:    time.Now().Add(-time.Minute),
	})

	// Deterministically cancel caller ctx after refreshCredentials decoded the
	// rotated token and immediately before saveIfUnchanged runs.
	var persistHookCalled bool
	onBeforePersistRefresh = func() {
		persistHookCalled = true
		cancel()
	}
	t.Cleanup(func() { onBeforePersistRefresh = nil })

	tok, err := AccessToken(ctx)
	require.NoError(t, err)
	require.True(t, persistHookCalled, "test must deterministically cancel between exchange and persist")
	require.ErrorIs(t, ctx.Err(), context.Canceled)
	assert.Equal(t, newAccess, tok)

	stored, err := Load()
	require.NoError(t, err)
	assert.Equal(t, "rotated-refresh-2", stored.RefreshToken, "rotated refresh token must be persisted even if caller cancelled after exchange")
	assert.Equal(t, "login-gen-1", stored.LoginID, "refresh must preserve LoginID generation")
}

func TestLogoutRestoresGenerationWhenRemovalFails(t *testing.T) {
	path := useTempCredentials(t)
	require.NoError(t, writeLogoutGeneration(path, "prior-generation"))
	require.NoError(t, os.Mkdir(path, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(path, "child"), []byte("keep"), 0o600))

	removed, err := LogoutContext(t.Context())
	require.ErrorContains(t, err, "failed to remove ChatGPT credentials")
	assert.False(t, removed)
	generation, err := readLogoutGeneration(path)
	require.NoError(t, err)
	assert.Equal(t, "prior-generation", generation)
}

func TestRefreshedLoginGenerationAllowsPreviouslyUnknownIdentity(t *testing.T) {
	t.Parallel()
	initial := CredentialsFingerprint{Exists: true, Valid: true, LoginID: "login", Digest: "old"}
	for _, current := range []CredentialsFingerprint{
		{Exists: true, Valid: true, LoginID: "login", Digest: "refreshed"},
		{Exists: true, Valid: true, LoginID: "login", Digest: "enriched", Email: "alice@example.com", AccountID: "account"},
	} {
		assert.True(t, initial.matches(current))
		assert.True(t, loginBaseCompatible(initial, current))
	}
}
