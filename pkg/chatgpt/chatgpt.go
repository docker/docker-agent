// Package chatgpt implements "Sign in with ChatGPT" authentication for the
// chatgpt model provider.
//
// It performs the same OAuth 2.0 authorization-code + PKCE flow as OpenAI's
// Codex CLI (issuer https://auth.openai.com, public Codex client ID, fixed
// localhost callback on port 1455) so a ChatGPT Plus/Pro/Business
// subscription can be used instead of an OPENAI_API_KEY. The resulting
// access/refresh tokens authenticate requests against the ChatGPT Codex
// backend (https://chatgpt.com/backend-api/codex), which serves the gpt-5
// model family over the Responses API.
//
// Credentials are stored in <config-dir>/chatgpt-auth.json (owner-only), the
// same layout Codex CLI uses for ~/.codex/auth.json, and the access token is
// refreshed transparently when it approaches expiry.
package chatgpt

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/docker/docker-agent/pkg/atomicfile"
	"github.com/docker/docker-agent/pkg/paths"
)

const (
	// ProviderName is the built-in model provider name backed by this login.
	ProviderName = "chatgpt"

	// TokenEnvVar is the virtual environment variable through which the
	// stored login is exposed to the rest of docker-agent (credential
	// detection, doctor, first_available, ...). It resolves to a fresh
	// access token via the "chatgpt-login" environment source, and can be
	// set explicitly to inject a pre-minted access token (e.g. in CI).
	TokenEnvVar = "CHATGPT_OAUTH_TOKEN"

	// BaseURL is the ChatGPT Codex backend served to signed-in accounts.
	// It only exposes the Responses API (/responses).
	BaseURL = "https://chatgpt.com/backend-api/codex"

	// Originator identifies the client integration to the Codex backend.
	// The backend rejects requests from unknown originators, so we reuse
	// the Codex CLI value that is valid for every ChatGPT plan.
	Originator = "codex_cli_rs"

	// authFileName is the credentials file under the config directory.
	authFileName = "chatgpt-auth.json"

	// clientID is OpenAI's public OAuth client for Codex CLI sign-in. It is
	// a public (non-secret) identifier; PKCE protects the exchange.
	clientID = "app_EMoamEEZ73f0CkXaXp7hrann"
)

// ErrNotLoggedIn is returned when no ChatGPT account login is stored.
var ErrNotLoggedIn = errors.New("not signed in with a ChatGPT account")

// errCredentialsStorageUnavailable is returned when credential persistence is
// disabled for the current runtime (under `go test` without
// SetCredentialsPathForTests, or under js/wasm where host storage is isolated
// because Node/browser lack native cross-process file locking).
var errCredentialsStorageUnavailable = errors.New("ChatGPT credential storage is unavailable in this environment")

// Credentials is the persisted result of a ChatGPT account login.
type Credentials struct {
	AccessToken  string    `json:"access_token"`
	RefreshToken string    `json:"refresh_token,omitempty"`
	IDToken      string    `json:"id_token,omitempty"`
	AccountID    string    `json:"account_id,omitempty"`
	Email        string    `json:"email,omitempty"`
	Plan         string    `json:"plan,omitempty"`
	ExpiresAt    time.Time `json:"expires_at,omitzero"`
	LastRefresh  time.Time `json:"last_refresh,omitzero"`
}

// Expired reports whether the access token is expired or about to expire.
// A zero ExpiresAt means the expiry could not be determined; the token is
// then used as-is and a 401 from the backend surfaces naturally.
func (c *Credentials) Expired() bool {
	if c.ExpiresAt.IsZero() {
		return false
	}
	// Refresh slightly early so an in-flight request never carries a token
	// that expires mid-stream.
	return time.Now().Add(5 * time.Minute).After(c.ExpiresAt)
}

// storeMu serializes load/refresh/save/logout so concurrent model clients in
// one process trigger at most one token refresh and sign-out cannot race an
// in-flight refresh. A 1-buffered channel allows context-aware acquisition so
// interactive sign-out or login cancellation never blocks behind a refresh.
var storeMu = make(chan struct{}, 1)

func lockStore() {
	storeMu <- struct{}{}
}

func lockStoreContext(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case storeMu <- struct{}{}:
		if err := ctx.Err(); err != nil {
			<-storeMu
			return err
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func unlockStore() {
	<-storeMu
}

// pathOverride redirects credential storage in tests. Production always
// derives the path from the config directory.
var pathOverride atomic.Pointer[string]

// SetCredentialsPathForTests points credential storage at path and returns a
// restore function. Without an override, every credential operation under
// `go test` behaves as "not signed in" so the developer's real login is never
// read, refreshed over the network, or overwritten by tests.
func SetCredentialsPathForTests(path string) (restore func()) {
	if !testing.Testing() {
		panic("SetCredentialsPathForTests called outside of tests")
	}
	pathOverride.Store(&path)
	return func() { pathOverride.Store(nil) }
}

// defaultCredentialsPath returns the host credentials file path on platforms
// that support sharing the host config directory safely across processes.
func defaultCredentialsPath() (string, bool) {
	if !allowDefaultHostStore {
		return "", false
	}
	return filepath.Join(paths.GetConfigDir(), authFileName), true
}

// credentialsPath returns the credentials file location. ok is false when
// running under `go test` without an explicit override.
func credentialsPath() (path string, ok bool) {
	if p := pathOverride.Load(); p != nil {
		return *p, true
	}
	if testing.Testing() {
		return "", false
	}
	return defaultCredentialsPath()
}

// LoggedIn reports whether a ChatGPT account login is stored.
func LoggedIn() bool {
	_, err := Load()
	return err == nil
}

// Load returns the stored credentials without refreshing them. Callers that
// need a usable token should use AccessToken instead.
func Load() (*Credentials, error) {
	lockStore()
	defer unlockStore()
	return load()
}

// LoadSnapshot reads the last atomically persisted credentials file without
// acquiring storeMu. Because save writes via atomic temp-file + rename, this
// always observes either the previous or newly committed file and never blocks
// interactive UI paths behind an in-flight network token refresh.
func LoadSnapshot() (*Credentials, error) {
	return load()
}

func loadWithRaw() (*Credentials, []byte, error) {
	path, ok := credentialsPath()
	if !ok {
		return nil, nil, ErrNotLoggedIn
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil, ErrNotLoggedIn
	}
	if err != nil {
		return nil, nil, fmt.Errorf("failed to read ChatGPT credentials: %w", err)
	}
	var creds Credentials
	if err := json.Unmarshal(data, &creds); err != nil {
		return nil, nil, fmt.Errorf("ChatGPT credentials file %s is corrupt: %w", path, err)
	}
	if creds.AccessToken == "" {
		return nil, nil, ErrNotLoggedIn
	}
	return &creds, data, nil
}

func load() (*Credentials, error) {
	creds, _, err := loadWithRaw()
	return creds, err
}

func save(creds *Credentials) error {
	path, ok := credentialsPath()
	if !ok {
		return errCredentialsStorageUnavailable
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("failed to create config directory: %w", err)
	}
	data, err := json.MarshalIndent(creds, "", "  ") //nolint:gosec // credentials are intentionally serialized for storage
	if err != nil {
		return fmt.Errorf("failed to marshal ChatGPT credentials: %w", err)
	}
	if err := atomicfile.Write(path, bytes.NewReader(data), 0o600); err != nil {
		return fmt.Errorf("failed to write ChatGPT credentials: %w", err)
	}
	return nil
}

// Logout removes the stored login. It reports whether a login existed.
func Logout() (bool, error) {
	lockStore()
	defer unlockStore()

	path, ok := credentialsPath()
	if !ok {
		return false, nil
	}
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	release, err := acquireStoreFileLock(nil, path) //nolint:staticcheck // Legacy Logout has no caller context.
	if err != nil {
		return false, fmt.Errorf("failed to remove ChatGPT credentials: %w", err)
	}
	defer release()
	err = os.Remove(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("failed to remove ChatGPT credentials: %w", err)
	}
	return true, nil
}

// saveIfUnchanged persists refreshed creds only if the credentials file on disk
// still exists and matches beforeRaw. This prevents an in-flight refresh in one
// process from resurrecting a file removed by another process's /logout or
// clobbering a newly committed login.
func saveIfUnchanged(ctx context.Context, beforeRaw []byte, refreshed *Credentials) error {
	path, ok := credentialsPath()
	if !ok {
		return errCredentialsStorageUnavailable
	}
	release, err := acquireStoreFileLock(ctx, path)
	if err != nil {
		return err
	}
	defer release()

	currentRaw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("failed to verify ChatGPT credentials before saving refresh: %w", err)
	}
	if !bytes.Equal(currentRaw, beforeRaw) {
		return nil
	}
	return save(refreshed)
}
