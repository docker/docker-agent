package programresume

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

const (
	instanceVersion     = 1
	maxInstanceBytes    = 1024 * 1024
	maxInstanceTabs     = 100
	instanceDirName     = "resume-instances"
	StaleInstanceMaxAge = 30 * 24 * time.Hour
)

var (
	instanceIDPattern      = regexp.MustCompile(`^[0-9a-f]{32}$`)
	permissionsHashPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// Instance contains only the launch context and persisted tab identities, not
// conversation contents, credentials, or one-shot inputs.
type Instance struct {
	Version        int    `json:"version"`
	Agent          string `json:"agent"`
	AgentCanonical string `json:"agent_canonical"`
	ConfigDir      string `json:"config_dir"`
	DataDir        string `json:"data_dir"`
	SessionDB      string `json:"session_db"`
	Tabs           []Tab  `json:"tabs"`
	Active         string `json:"active"`
}

// Tab identifies one persisted session tab inside an instance.
type Tab struct {
	SessionID       string `json:"session_id"`
	WorkingDir      string `json:"working_dir"`
	Canonical       string `json:"canonical"`
	Safety          string `json:"safety"`
	PermissionsHash string `json:"permissions_hash,omitempty"`
}

// Version returns the currently supported on-disk instance format.
func Version() int { return instanceVersion }

// NewInstanceID generates a random 128-bit hex instance identifier.
func NewInstanceID() (string, error) {
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(id[:]), nil
}

// ValidInstanceID reports whether id is a valid generated instance identifier.
func ValidInstanceID(id string) bool {
	return instanceIDPattern.MatchString(id)
}

// PermissionsHash returns a deterministic SHA-256 fingerprint for a session's
// permission rules, or "" when no rules are present.
func PermissionsHash(allow, ask, deny []string) string {
	if len(allow) == 0 && len(ask) == 0 && len(deny) == 0 {
		return ""
	}
	canonical := struct {
		Allow []string `json:"allow"`
		Ask   []string `json:"ask"`
		Deny  []string `json:"deny"`
	}{
		Allow: nonNilSlice(allow),
		Ask:   nonNilSlice(ask),
		Deny:  nonNilSlice(deny),
	}
	data, _ := json.Marshal(canonical)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func nonNilSlice(s []string) []string {
	if len(s) == 0 {
		return []string{}
	}
	return s
}

func validAbsPath(p string) bool {
	return filepath.IsAbs(p) && validText(p)
}

func (i Instance) Validate() error {
	if i.Version != instanceVersion ||
		!validAbsPath(i.Agent) ||
		!validAbsPath(i.AgentCanonical) ||
		!validAbsPath(i.ConfigDir) ||
		!validAbsPath(i.DataDir) ||
		!validAbsPath(i.SessionDB) ||
		len(i.Tabs) == 0 || len(i.Tabs) > maxInstanceTabs {
		return errors.New("invalid instance launch context")
	}
	seen := make(map[string]bool, len(i.Tabs))
	for _, tab := range i.Tabs {
		if tab.SessionID == "" || !validText(tab.SessionID) || seen[tab.SessionID] || !validAbsPath(tab.WorkingDir) || !validAbsPath(tab.Canonical) {
			return errors.New("invalid instance tab")
		}
		switch tab.Safety {
		case "", "strict", "balanced", "restricted", "autonomous":
		default:
			return errors.New("invalid instance tab safety")
		}
		if tab.PermissionsHash != "" && !permissionsHashPattern.MatchString(tab.PermissionsHash) {
			return errors.New("invalid instance tab permissions hash")
		}
		seen[tab.SessionID] = true
	}
	if !seen[i.Active] {
		return errors.New("invalid active instance tab")
	}
	return nil
}

// InstanceStore confines reads and atomic replacements to the private state directory.
type InstanceStore struct {
	root      *os.Root
	closeOnce sync.Once
	closeErr  error
}

// OpenInstanceStore opens (creating if necessary) the private instance state
// directory inside a verified dataDir.
func OpenInstanceStore(dataDir string) (*InstanceStore, error) {
	return openInstanceStore(dataDir, true)
}

// OpenExistingInstanceStore opens an already-existing private instance state
// directory without creating missing directories.
func OpenExistingInstanceStore(dataDir string) (*InstanceStore, error) {
	return openInstanceStore(dataDir, false)
}

func openInstanceStore(dataDir string, create bool) (*InstanceStore, error) {
	if !filepath.IsAbs(dataDir) {
		return nil, errors.New("instance data directory must be absolute")
	}
	root, err := openTrustedInstanceRoot(dataDir, create)
	if err != nil {
		return nil, err
	}
	return &InstanceStore{root: root}, nil
}

func (s *InstanceStore) Close() error {
	s.closeOnce.Do(func() {
		s.closeErr = s.root.Close()
	})
	return s.closeErr
}

func instanceName(id string) (string, error) {
	if !ValidInstanceID(id) {
		return "", errors.New("invalid instance ID")
	}
	return id + ".json", nil
}

func (s *InstanceStore) Save(id string, state Instance) error {
	name, err := instanceName(id)
	if err != nil {
		return err
	}
	if err := state.Validate(); err != nil {
		return err
	}
	data, err := json.Marshal(state)
	if err != nil {
		return err
	}
	if len(data) > maxInstanceBytes {
		return errors.New("instance state exceeds maximum size")
	}
	random, err := NewInstanceID()
	if err != nil {
		return err
	}
	tmp := "." + random + ".tmp"
	f, err := s.root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = s.root.Remove(tmp) }()
	info, err := f.Stat()
	if err == nil {
		err = verifyPrivateFile(f, info)
	}
	if err == nil {
		_, err = f.Write(data)
	}
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return s.root.Rename(tmp, name)
}

func (s *InstanceStore) Load(id string) (Instance, error) {
	var state Instance
	name, err := instanceName(id)
	if err != nil {
		return state, err
	}
	info, err := s.root.Lstat(name)
	if err != nil {
		return state, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 || info.Size() > maxInstanceBytes {
		return state, errors.New("unsafe instance state file")
	}
	f, err := s.root.Open(name)
	if err != nil {
		return state, err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !os.SameFile(info, opened) {
		return state, errors.New("instance state file changed")
	}
	if err := verifyPrivateFile(f, opened); err != nil {
		return state, err
	}
	dec := json.NewDecoder(io.LimitReader(f, maxInstanceBytes+1))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&state); err != nil {
		return state, fmt.Errorf("invalid instance state: %w", err)
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return state, errors.New("trailing instance state")
	}
	if err := state.Validate(); err != nil {
		return state, err
	}
	return state, nil
}

func (s *InstanceStore) Delete(id string) error {
	name, err := instanceName(id)
	if err != nil {
		return err
	}
	return s.root.Remove(name)
}

// Exists reports whether a regular private instance state file currently exists for id.
func (s *InstanceStore) Exists(id string) bool {
	name, err := instanceName(id)
	if err != nil {
		return false
	}
	info, err := s.root.Lstat(name)
	return err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0o077 == 0
}

// Prune removes abandoned instance files and leftover temporary files older
// than maxAge, never removing keepID.
func (s *InstanceStore) Prune(now time.Time, maxAge time.Duration, keepID string) {
	if maxAge <= 0 {
		return
	}
	dir, err := s.root.Open(".")
	if err != nil {
		return
	}
	entries, err := dir.ReadDir(-1)
	_ = dir.Close()
	if err != nil {
		return
	}
	keepName := keepID + ".json"
	for _, entry := range entries {
		name := entry.Name()
		if name == keepName {
			continue
		}
		isInstance := strings.HasSuffix(name, ".json") && ValidInstanceID(strings.TrimSuffix(name, ".json"))
		isTemp := strings.HasPrefix(name, ".") && strings.HasSuffix(name, ".tmp")
		if !isInstance && !isTemp {
			continue
		}
		info, err := s.root.Lstat(name)
		if err != nil || !info.Mode().IsRegular() || now.Sub(info.ModTime()) <= maxAge {
			continue
		}
		_ = s.root.Remove(name)
	}
}
