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
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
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

// ErrCredentialsChanged indicates the stored login changed during an authentication operation.
var ErrCredentialsChanged = errors.New("stored ChatGPT credentials changed")

// errCredentialsStorageUnavailable is returned when credential persistence is
// disabled for the current runtime (under `go test` without
// SetCredentialsPathForTests, or under js/wasm where host storage is isolated
// because Node/browser lack native cross-process file locking).
var errCredentialsStorageUnavailable = errors.New("ChatGPT credential storage is unavailable in this environment")

// CredentialsFingerprint identifies a stored credentials snapshot without
// carrying secrets, so interactive sign-out can verify that the login confirmed
// by the user has not been replaced by another account before unlinking.
type CredentialsFingerprint struct {
	Exists     bool
	Valid      bool
	Unreadable bool
	Digest     string
	LoginID    string
	AccountID  string
	Email      string
}

func (f *CredentialsFingerprint) matches(current CredentialsFingerprint) bool {
	if f == nil {
		return true
	}
	if !f.Exists || !current.Exists || f.LoginID != current.LoginID {
		return false
	}
	// Fail closed for unreadable, directory, or symlinked entries whose
	// contents cannot be verified by digest.
	if f.Unreadable || current.Unreadable {
		return false
	}
	if f.Digest != "" && f.Digest == current.Digest {
		return true
	}
	// Refreshes preserve the login ID and can fill in missing identity fields.
	return f.LoginID != "" && f.Valid && current.Valid &&
		(f.AccountID == "" || f.AccountID == current.AccountID) &&
		(f.Email == "" || strings.EqualFold(f.Email, current.Email))
}

// loginBaseCompatible reports whether current still matches the credential
// generation observed when a LoginSession began, preventing a pending login
// from resurrecting a removed login or clobbering a newer sign-in (even for
// the same account) while still allowing routine token refreshes of the
// original login generation.
func loginBaseCompatible(initial, current CredentialsFingerprint) bool {
	if !initial.Exists {
		return !current.Exists
	}
	if !current.Exists {
		return false
	}
	if initial.Unreadable || current.Unreadable {
		return false
	}
	if initial.Digest != "" && initial.Digest == current.Digest {
		return true
	}
	if initial.Valid && current.Valid {
		return initial.matches(current)
	}
	return false
}

// Credentials is the persisted result of a ChatGPT account login.
type Credentials struct {
	AccessToken  string    `json:"access_token"`
	RefreshToken string    `json:"refresh_token,omitempty"`
	IDToken      string    `json:"id_token,omitempty"`
	LoginID      string    `json:"login_id,omitempty"`
	AccountID    string    `json:"account_id,omitempty"`
	Email        string    `json:"email,omitempty"`
	Plan         string    `json:"plan,omitempty"`
	ExpiresAt    time.Time `json:"expires_at,omitzero"`
	LastRefresh  time.Time `json:"last_refresh,omitzero"`
}

// refreshWindow is how long before its real expiry an access token is
// refreshed so an in-flight request never carries a token that expires
// mid-stream.
const refreshWindow = 5 * time.Minute

// Expired reports whether the access token is past its real expiry. A zero
// ExpiresAt means the expiry could not be determined; the token is then
// treated as present and a 401 from the backend surfaces naturally.
func (c *Credentials) Expired() bool {
	return c.expiresWithin(0)
}

// NeedsRefresh reports whether the access token is expired or close enough
// to expiry that AccessToken should refresh it before use.
func (c *Credentials) NeedsRefresh() bool {
	return c.expiresWithin(refreshWindow)
}

func (c *Credentials) expiresWithin(lead time.Duration) bool {
	if c.ExpiresAt.IsZero() {
		return false
	}
	return time.Now().Add(lead).After(c.ExpiresAt)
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
// running under `go test` without an explicit override, or on platforms whose
// host credential store is isolated (js/wasm).
func credentialsPath() (path string, ok bool) {
	if p := pathOverride.Load(); p != nil {
		return *p, true
	}
	if testing.Testing() {
		return "", false
	}
	return defaultCredentialsPath()
}

// CredentialsPath returns the active credentials file path. ok is false when
// running under `go test` without an explicit SetCredentialsPathForTests override.
func CredentialsPath() (path string, ok bool) {
	return credentialsPath()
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

// LoadSnapshotWithFingerprint reads the stored credentials without acquiring
// storeMu and also returns a non-secret fingerprint of the file on disk.
func LoadSnapshotWithFingerprint() (*Credentials, CredentialsFingerprint, error) {
	path, ok := credentialsPath()
	if !ok {
		return nil, CredentialsFingerprint{}, ErrNotLoggedIn
	}
	return readCredentialsWithFingerprint(path)
}

// HasCredentialsFile reports whether the local credentials file currently
// exists on disk (even if empty, corrupt, or a dangling symlink) without
// acquiring storeMu or reading token contents.
func HasCredentialsFile() bool {
	path, ok := credentialsPath()
	if !ok {
		return false
	}
	_, err := os.Lstat(path)
	return err == nil
}

func digestBytes(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func readCredentialsWithFingerprint(path string) (*Credentials, CredentialsFingerprint, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, CredentialsFingerprint{}, ErrNotLoggedIn
	}
	if err != nil {
		return nil, CredentialsFingerprint{Exists: true, Unreadable: true}, fmt.Errorf("failed to inspect ChatGPT credentials: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, CredentialsFingerprint{Exists: true, Unreadable: true}, fmt.Errorf("ChatGPT credentials path %s is not a regular file", path)
	}

	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, CredentialsFingerprint{}, ErrNotLoggedIn
	}
	if err != nil {
		return nil, CredentialsFingerprint{Exists: true, Unreadable: true}, fmt.Errorf("failed to read ChatGPT credentials: %w", err)
	}

	fp := CredentialsFingerprint{
		Exists: true,
		Digest: digestBytes(data),
	}
	var creds Credentials
	if err := json.Unmarshal(data, &creds); err != nil {
		return nil, fp, fmt.Errorf("ChatGPT credentials file %s is corrupt: %w", path, err)
	}
	if creds.AccessToken == "" {
		return nil, fp, ErrNotLoggedIn
	}
	fp.Valid = true
	// Legacy logins use the original file digest until their first refresh persists it.
	fp.LoginID = cmp.Or(creds.LoginID, fp.Digest)
	fp.AccountID = creds.AccountID
	fp.Email = creds.Email
	return &creds, fp, nil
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

// Logout removes the stored login. It reports whether a login file existed.
func Logout() (bool, error) {
	lockStore()
	defer unlockStore()
	return removeCredentialsFile(nil, nil) //nolint:staticcheck // legacy context-free Logout API
}

// LogoutContext removes the stored login, respecting ctx cancellation while
// waiting for any in-flight credential operation (such as a network token
// refresh). It reports whether a credentials file existed and was removed.
func LogoutContext(ctx context.Context) (bool, error) {
	return LogoutIfMatchesContext(ctx, nil)
}

// LogoutIfMatchesContext removes the stored login if expected is nil or still
// matches the credentials currently on disk (allowing same-account token
// refreshes while refusing to delete a replacement login
// or an unreadable/symlinked entry). It coordinates with concurrent processes
// via the credentials lock file and respects ctx cancellation.
func LogoutIfMatchesContext(ctx context.Context, expected *CredentialsFingerprint) (bool, error) {
	if err := lockStoreContext(ctx); err != nil {
		return false, err
	}
	defer unlockStore()
	return removeCredentialsFile(ctx, expected)
}

// Test seam fired after persisting the logout generation, just before unlink.
var onBeforeRemoveCredentials func()

func removeCredentialsFile(ctx context.Context, expected *CredentialsFingerprint) (bool, error) {
	path, ok := credentialsPath()
	if !ok {
		return false, nil
	}
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		return false, nil
	}

	release, err := acquireStoreFileLock(ctx, path)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return false, err
		}
		return false, fmt.Errorf("failed to remove ChatGPT credentials: %w", err)
	}
	defer release()

	if expected != nil {
		_, current, _ := readCredentialsWithFingerprint(path)
		if !current.Exists {
			return false, nil
		}
		if !expected.matches(current) {
			return false, ErrCredentialsChanged
		}
	}

	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return false, err
		}
	}

	previousGeneration, err := readLogoutGeneration(path)
	if err != nil {
		return false, err
	}
	// Advance the generation before unlinking so a crash cannot leave an
	// absent file that looks unchanged to a pending login.
	generation, err := randomState()
	if err != nil {
		return false, fmt.Errorf("failed to generate ChatGPT sign-out generation: %w", err)
	}
	if err := writeLogoutGeneration(path, generation); err != nil {
		return false, err
	}
	if onBeforeRemoveCredentials != nil {
		onBeforeRemoveCredentials()
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return false, errors.Join(err, writeLogoutGeneration(path, previousGeneration))
		}
	}
	err = os.Remove(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, errors.Join(fmt.Errorf("failed to remove ChatGPT credentials: %w", err), writeLogoutGeneration(path, previousGeneration))
	}
	return true, nil
}

func readLogoutGeneration(path string) (string, error) {
	data, err := os.ReadFile(path + ".logout-generation")
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("failed to read ChatGPT sign-out generation: %w", err)
	}
	return string(data), nil
}

func writeLogoutGeneration(path, generation string) error {
	if err := atomicfile.Write(path+".logout-generation", strings.NewReader(generation), 0o600); err != nil {
		return fmt.Errorf("failed to store ChatGPT sign-out generation: %w", err)
	}
	return nil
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
	if refreshed.LoginID == "" {
		refreshed.LoginID = digestBytes(beforeRaw)
	}
	return save(refreshed)
}
