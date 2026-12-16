package chatgpt

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/oauth2"

	"github.com/docker/docker-agent/pkg/browser"
	"github.com/docker/docker-agent/pkg/httpclient"
)

// The redirect URI is registered with OpenAI's OAuth client, so both the
// port and the path are fixed: the flow cannot fall back to a random port
// the way dynamic-registration MCP OAuth does.
const (
	callbackPath = "/auth/callback"

	// loginTimeout bounds how long the login waits for the user to complete
	// the browser flow. Matches the MCP OAuth wait budget.
	loginTimeout = 10 * time.Minute

	maxCallbackErrorCodeRunes = 64
	maxCallbackErrorDescRunes = 256
)

// callbackAddr is a variable so tests can bind an ephemeral port.
var callbackAddr = "127.0.0.1:1455"

// openBrowser is a seam for tests; production opens the system browser.
var openBrowser = browser.Open

// listenCallback is a seam for tests; production binds a TCP listener.
var listenCallback = (&net.ListenConfig{}).Listen

// LoginResult summarizes a completed login for display.
type LoginResult struct {
	Email     string
	Plan      string
	AccountID string
}

type onceCloseListener struct {
	net.Listener

	once sync.Once
	err  error
}

func (l *onceCloseListener) Close() error {
	l.once.Do(func() { l.err = l.Listener.Close() })
	return l.err
}

// LoginSession represents an active ChatGPT OAuth authorization-code + PKCE
// flow with a running localhost callback server. Call Wait to await completion
// or Cancel/Close to abort early and release the callback port.
//
// A single mutex arbitrates committing credentials to disk vs. failure or
// cancellation: the browser receives a success page only after credentials are
// persisted, and Cancel reports whether a commit already won so callers never
// falsely claim credentials were preserved after they were replaced.
type LoginSession struct {
	AuthURL     string
	RedirectURI string

	server           *http.Server
	listener         net.Listener
	reqCtx           context.Context //nolint:containedctx // Cancelled by Cancel/Close to abort in-flight token exchanges and lock waits.
	cancelReqs       context.CancelFunc
	settled          chan struct{}
	initialFP        CredentialsFingerprint
	logoutGeneration string

	mu        sync.Mutex
	done      bool
	committed *LoginResult
	err       error

	shutdownCtx    context.Context //nolint:containedctx // Cancelled by immediate close to wake graceful Shutdown.
	cancelShutdown context.CancelFunc
	closeOnce      sync.Once
	shutdownOnce   sync.Once
	closedNow      atomic.Bool

	// Test seams (nil in production) for deterministic concurrency ordering.
	onBeforeCommit     func()
	onBeforeRevalidate func()
	onAfterCommit      func()
}

// StartLogin starts the localhost callback server and builds the authorization
// URL for the ChatGPT OAuth flow without opening a browser. Callers must call
// Close (or Cancel) when finished to release the callback port.
func StartLogin(ctx context.Context) (*LoginSession, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if activeFileLockMode == storeFileLockUnsupported {
		return nil, errUnsupportedFileLock
	}
	path, ok := credentialsPath()
	if !ok {
		return nil, errCredentialsStorageUnavailable
	}
	// Logout can roll back its generation while retaining the credential file.
	// Snapshot both under the same lock used by sign-out.
	release, err := acquireStoreFileLock(ctx, path)
	if err != nil {
		return nil, err
	}
	generation, err := readLogoutGeneration(path)
	_, initialFP, snapshotErr := readCredentialsWithFingerprint(path)
	release()
	if err != nil {
		return nil, err
	}
	if initialFP.Unreadable {
		return nil, fmt.Errorf("inspect the unreadable ChatGPT credentials entry and remove it manually before signing in: %w", snapshotErr)
	}

	verifier := oauth2.GenerateVerifier()
	state, err := randomState()
	if err != nil {
		return nil, err
	}

	rawListener, err := listenCallback(ctx, "tcp", callbackAddr)
	if err != nil {
		return nil, fmt.Errorf("failed to listen on %s (is another sign-in already in progress?): %w", callbackAddr, err)
	}
	// Share one sync.Once-guarded closer between http.Server.Serve/Shutdown and
	// Cancel/Close so concurrent closes wait for the underlying socket close to
	// complete instead of racing ahead with net.ErrClosed.
	listener := &onceCloseListener{Listener: rawListener}
	if err := ctx.Err(); err != nil {
		_ = listener.Close()
		return nil, err
	}

	redirectURI := "http://localhost:1455" + callbackPath
	if callbackAddr != "127.0.0.1:1455" {
		// Tests bind an ephemeral port; keep the redirect consistent with it.
		redirectURI = "http://" + listener.Addr().String() + callbackPath
	}

	baseCtx := context.WithoutCancel(ctx)
	reqCtx, cancelReqs := context.WithCancel(baseCtx)
	shutdownCtx, cancelShutdown := context.WithCancel(baseCtx)

	session := &LoginSession{
		AuthURL:          buildAuthorizationURL(redirectURI, state, oauth2.S256ChallengeFromVerifier(verifier)),
		RedirectURI:      redirectURI,
		listener:         listener,
		reqCtx:           reqCtx,
		cancelReqs:       cancelReqs,
		settled:          make(chan struct{}),
		initialFP:        initialFP,
		logoutGeneration: generation,
		shutdownCtx:      shutdownCtx,
		cancelShutdown:   cancelShutdown,
	}

	mux := http.NewServeMux()
	mux.HandleFunc(callbackPath, func(w http.ResponseWriter, r *http.Request) {
		if session.isSettled() {
			writeCallbackPage(w, http.StatusBadRequest, "Sign-in cancelled", "This sign-in attempt is no longer active.")
			return
		}
		query := r.URL.Query()
		if errCode := query.Get("error"); errCode != "" {
			errCode = boundRunes(errCode, maxCallbackErrorCodeRunes)
			description := boundRunes(query.Get("error_description"), maxCallbackErrorDescRunes)
			detail := errCode
			callbackErr := fmt.Errorf("authorization failed: %q", errCode)
			if description != "" {
				detail = errCode + ": " + description
				callbackErr = fmt.Errorf("authorization failed: %q: %q", errCode, description)
			}
			writeCallbackPage(w, http.StatusBadRequest, "Sign-in failed", detail)
			session.settleError(callbackErr)
			return
		}
		if subtle.ConstantTimeCompare([]byte(query.Get("state")), []byte(state)) != 1 {
			writeCallbackPage(w, http.StatusBadRequest, "Sign-in failed", "state mismatch in authorization response")
			session.settleError(errors.New("state mismatch in authorization response"))
			return
		}
		code := query.Get("code")
		if code == "" {
			writeCallbackPage(w, http.StatusBadRequest, "Sign-in failed", "no authorization code in callback")
			session.settleError(errors.New("no authorization code in callback"))
			return
		}

		creds, err := exchangeAuthorizationCode(r.Context(), code, verifier, redirectURI)
		if err != nil {
			writeCallbackPage(w, http.StatusInternalServerError, "Sign-in failed", err.Error())
			session.settleError(err)
			return
		}

		committed, saveErr := session.commitCredentials(creds)
		if saveErr != nil {
			status := http.StatusInternalServerError
			if errors.Is(saveErr, ErrCredentialsChanged) {
				status = http.StatusConflict
			}
			writeCallbackPage(w, status, "Sign-in failed", "Failed to save credentials: "+saveErr.Error())
			return
		}
		if !committed {
			writeCallbackPage(w, http.StatusBadRequest, "Sign-in cancelled", "This sign-in attempt was cancelled.")
			return
		}

		if session.onAfterCommit != nil {
			session.onAfterCommit()
		}
		writeCallbackPage(w, http.StatusOK, "Signed in to ChatGPT", "You can close this tab and return to the terminal.")
	})

	session.server = &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return reqCtx },
	}
	go func() {
		if err := session.server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, net.ErrClosed) {
			session.settleError(fmt.Errorf("callback server failed: %w", err))
		}
	}()

	return session, nil
}

func (s *LoginSession) isSettled() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.done
}

func (s *LoginSession) outcome() (*LoginResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.committed != nil {
		return new(*s.committed), nil
	}
	return nil, s.err
}

func (s *LoginSession) commitCredentials(creds *Credentials) (bool, error) {
	if s.onBeforeCommit != nil {
		s.onBeforeCommit()
	}
	// Take the store locks before s.mu so cancellation can interrupt either wait.
	if err := lockStoreContext(s.reqCtx); err != nil {
		return false, nil
	}
	defer unlockStore()

	path, ok := credentialsPath()
	if !ok {
		s.settleError(errCredentialsStorageUnavailable)
		return false, errCredentialsStorageUnavailable
	}
	releaseFileLock, err := acquireStoreFileLock(s.reqCtx, path)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return false, nil
		}
		s.settleError(err)
		return false, err
	}
	defer releaseFileLock()

	// Revalidate before taking s.mu so cancellation can still win during slow reads.
	if s.onBeforeRevalidate != nil {
		s.onBeforeRevalidate()
	}
	generation, err := readLogoutGeneration(path)
	if err != nil {
		s.settleError(err)
		return false, err
	}
	_, currentFP, _ := readCredentialsWithFingerprint(path)
	if generation != s.logoutGeneration || !loginBaseCompatible(s.initialFP, currentFP) {
		if _, alreadyCommitted := s.settleError(ErrCredentialsChanged); alreadyCommitted {
			return false, nil
		}
		return false, ErrCredentialsChanged
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.done {
		return false, nil
	}
	if err := save(creds); err != nil {
		s.done = true
		s.err = err
		close(s.settled)
		return false, err
	}
	s.committed = &LoginResult{
		Email:     creds.Email,
		Plan:      creds.Plan,
		AccountID: creds.AccountID,
	}
	s.done = true
	close(s.settled)
	return true, nil
}

// settleError atomically marks a pending session as failed/cancelled under s.mu
// so no concurrent callback can commit credentials afterward. If credentials
// were already persisted before settleError ran, it returns a copy of the
// committed LoginResult and true.
func (s *LoginSession) settleError(err error) (*LoginResult, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.done {
		if s.committed != nil {
			return new(*s.committed), true
		}
		return nil, false
	}
	s.done = true
	s.err = err
	close(s.settled)
	return nil, false
}

// OpenBrowser launches the system browser on the session's authorization URL.
func (s *LoginSession) OpenBrowser(ctx context.Context) error {
	return openBrowser(ctx, s.AuthURL)
}

// Wait blocks until the OAuth callback succeeds, fails, times out, or ctx is
// cancelled. If credentials were already persisted before cancellation or a
// concurrent failure, Wait returns the committed LoginResult rather than
// falsely reporting cancellation or failure.
func (s *LoginSession) Wait(ctx context.Context) (*LoginResult, error) {
	defer func() {
		if err := s.Close(); err != nil {
			slog.WarnContext(ctx, "Failed to shut down ChatGPT login callback server", "error", err)
		}
	}()

	timer := time.NewTimer(loginTimeout)
	defer timer.Stop()

	select {
	case <-s.settled:
		return s.outcome()
	case <-ctx.Done():
		return s.cancelWithError(ctx.Err())
	case <-timer.C:
		return s.cancelWithError(fmt.Errorf("timed out after %s waiting for the browser sign-in to complete", loginTimeout))
	}
}

// Cancel returns context.Canceled unless a commit or failure already won.
// It can wait for an in-progress credential write.
func (s *LoginSession) Cancel() (*LoginResult, error) {
	return s.cancelWithError(context.Canceled)
}

func (s *LoginSession) cancelWithError(cause error) (*LoginResult, error) {
	if committed, ok := s.settleError(cause); ok {
		// Free the port now while the winning callback flushes its response.
		_ = s.listener.Close()
		go func() { _ = s.shutdownServer() }()
		return committed, nil
	}
	s.closeListenerNow()
	return s.outcome()
}

// Close cancels any in-flight sign-in and shuts down the callback server.
// It is safe to call multiple times.
func (s *LoginSession) Close() error {
	s.settleError(context.Canceled)
	return s.shutdownServer()
}

func (s *LoginSession) closeListenerNow() {
	s.closedNow.Store(true)
	s.closeOnce.Do(func() {
		s.cancelReqs()
		s.cancelShutdown()
		_ = s.server.Close()
		// Close listener directly too in case Serve has not registered it yet.
		_ = s.listener.Close()
	})
}

func (s *LoginSession) shutdownServer() error {
	var closeErr error
	s.shutdownOnce.Do(func() {
		// Cancel request contexts immediately so losing/overlapping token
		// exchanges abort instead of stalling Shutdown; writing the winning
		// 200 OK HTML page does not depend on r.Context().
		s.cancelReqs()
		if s.closedNow.Load() {
			s.closeListenerNow()
			return
		}
		shutdownCtx, cancel := context.WithTimeout(s.shutdownCtx, 5*time.Second)
		defer cancel()
		if err := s.server.Shutdown(shutdownCtx); err != nil {
			if !s.closedNow.Load() {
				closeErr = err
			}
			s.closeListenerNow()
			return
		}
		// Close listener directly too in case Serve has not registered it yet.
		_ = s.listener.Close()
		s.cancelShutdown()
	})
	return closeErr
}

// Login runs the interactive "Sign in with ChatGPT" flow: it starts the
// localhost callback server, opens the browser on the authorization URL
// (also printed to out for manual use), exchanges the authorization code,
// and persists the resulting credentials.
func Login(ctx context.Context, out io.Writer) (*LoginResult, error) {
	session, err := StartLogin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err := session.Close(); err != nil {
			slog.WarnContext(ctx, "Failed to shut down ChatGPT login callback server", "error", err)
		}
	}()

	fmt.Fprintf(out, "Opening your browser to sign in with your ChatGPT account...\n\n")
	fmt.Fprintf(out, "If the browser does not open, visit:\n  %s\n\n", session.AuthURL)
	if err := session.OpenBrowser(ctx); err != nil {
		slog.WarnContext(ctx, "Failed to open the browser for ChatGPT sign-in", "error", err)
	}

	return session.Wait(ctx)
}

// buildAuthorizationURL composes the auth.openai.com authorize URL with the
// Codex-specific parameters (simplified flow, originator, organizations in
// the id_token) that the ChatGPT sign-in expects.
func buildAuthorizationURL(redirectURI, state, challenge string) string {
	query := url.Values{
		"response_type":              {"code"},
		"client_id":                  {clientID},
		"redirect_uri":               {redirectURI},
		"scope":                      {"openid profile email offline_access"},
		"code_challenge":             {challenge},
		"code_challenge_method":      {"S256"},
		"state":                      {state},
		"id_token_add_organizations": {"true"},
		"codex_cli_simplified_flow":  {"true"},
		"originator":                 {Originator},
	}
	return authBaseURL + "/oauth/authorize?" + query.Encode()
}

// exchangeAuthorizationCode trades the authorization code for tokens and
// derives the stored credentials from them.
func exchangeAuthorizationCode(ctx context.Context, code, verifier, redirectURI string) (*Credentials, error) {
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {redirectURI},
		"client_id":     {clientID},
		"code_verifier": {verifier},
	}

	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, authBaseURL+"/oauth/token", strings.NewReader(form.Encode()))
	if err != nil {
		return nil, fmt.Errorf("failed to create token request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := httpclient.NewHTTPClient(ctx).Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to exchange the authorization code: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		detail, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return nil, fmt.Errorf("failed to exchange the authorization code: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(detail)))
	}

	var token tokenResponse
	if err := json.NewDecoder(resp.Body).Decode(&token); err != nil {
		return nil, fmt.Errorf("failed to decode token response: %w", err)
	}
	if token.AccessToken == "" {
		return nil, errors.New("token response contained no access token")
	}

	loginID, err := randomState()
	if err != nil {
		return nil, err
	}
	creds := &Credentials{
		AccessToken:  token.AccessToken,
		RefreshToken: token.RefreshToken,
		IDToken:      token.IDToken,
		LoginID:      loginID,
		ExpiresAt:    expiryFromToken(token),
		LastRefresh:  time.Now(),
	}
	applyClaims(creds)
	return creds, nil
}

func boundRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	count := 0
	for i := range s {
		if count == maxRunes {
			return s[:i] + "..."
		}
		count++
	}
	return s
}

func randomState() (string, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("failed to generate state: %w", err)
	}
	return hex.EncodeToString(raw), nil
}

func writeCallbackPage(w http.ResponseWriter, status int, title, detail string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	fmt.Fprintf(w, `<!DOCTYPE html>
<html>
<head><title>%[1]s</title></head>
<body style="font-family: system-ui, sans-serif; text-align: center; padding-top: 4rem;">
<h1>%[1]s</h1>
<p>%[2]s</p>
</body>
</html>`, html.EscapeString(title), html.EscapeString(detail))
}
