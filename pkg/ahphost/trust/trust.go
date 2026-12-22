// Package trust is workspace trust: the root setting that lists the
// folders agents, terminals and file writes may work in.
package trust

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"

	"github.com/docker/docker-agent/pkg/ahphost/internal/wire"
	"github.com/docker/docker-agent/pkg/ahphost/protocol"
)

// Key is the root setting VS Code's agent host defines for workspace
// trust; clients built for it send their trust decisions there.
const Key = "workspaceTrust"

// Trust reads the trust clients set in the root config.
type Trust struct {
	hub *protocol.Hub
}

// New publishes the setting, disabled, in the root config.
func New(hub *protocol.Hub) *Trust {
	hub.Do(func(tx *protocol.Tx) { tx.Root().Config = rootConfig() })
	return &Trust{hub: hub}
}

func (t *Trust) Register(s *protocol.Server) {
	protocol.OnAction(s, func(_ context.Context, channel ahptypes.URI, a *ahptypes.RootConfigChangedAction) protocol.Rule {
		return protocol.Rule{Validate: func(protocol.Channel) error {
			if channel != ahptypes.RootResourceURI {
				return errors.New("not the root channel")
			}
			return validateRootConfig(a)
		}}
	})
}

// Allows reports whether dir is a trusted folder or under one. While
// trust is disabled, every folder is.
func (t *Trust) Allows(dir string) bool {
	var trust workspaceTrust
	t.hub.Do(func(tx *protocol.Tx) {
		// Values are validated when set.
		trust, _ = decodeWorkspaceTrust(tx.Root().Config.Values[Key])
	})
	return trust.allows(dir)
}

// Check refuses a folder that trust does not cover.
func (t *Trust) Check(dir string) error {
	if t.Allows(dir) {
		return nil
	}
	return protocol.Errorf(ahptypes.ErrorCodePermissionDenied, "%s is not a trusted folder", wire.FileURI(dir))
}

type workspaceTrust struct {
	Enabled     bool     `json:"enabled"`
	TrustedURIs []string `json:"trustedUris"`
}

func rootConfig() *ahptypes.RootConfigState {
	untrusting, _ := json.Marshal(workspaceTrust{TrustedURIs: []string{}})
	return &ahptypes.RootConfigState{
		Schema: ahptypes.ConfigSchema{
			Type: "object",
			Properties: map[string]ahptypes.ConfigPropertySchema{
				Key: {
					Type:        "object",
					Title:       "Workspace Trust",
					Description: new("When enabled, sessions start only in trusted folders and their subfolders."),
					Default:     new(json.RawMessage(untrusting)),
					// Like VS Code: set by the client's trust prompt, not edited as a setting.
					ReadOnly: new(true),
					Properties: map[string]ahptypes.ConfigPropertySchema{
						"enabled":     {Type: "boolean", Title: "Enabled"},
						"trustedUris": {Type: "array", Title: "Trusted Folders", Items: &ahptypes.ConfigPropertySchema{Type: "string", Title: "Folder URI"}},
					},
					Required: []string{"enabled", "trustedUris"},
				},
			},
		},
		Values: map[string]json.RawMessage{Key: untrusting},
	}
}

// validateRootConfig accepts a change that sets only known settings, each
// to a well-formed value.
func validateRootConfig(a *ahptypes.RootConfigChangedAction) error {
	for key, value := range a.Config {
		switch key {
		case Key:
			if _, err := decodeWorkspaceTrust(value); err != nil {
				return fmt.Errorf("%s: %w", key, err)
			}
		default:
			return fmt.Errorf("unknown setting %q", key)
		}
	}
	return nil
}

// decodeWorkspaceTrust reads a workspaceTrust value; absent means the default.
func decodeWorkspaceTrust(raw json.RawMessage) (workspaceTrust, error) {
	if raw == nil {
		return workspaceTrust{}, nil
	}
	var v struct {
		Enabled     *bool     `json:"enabled"`
		TrustedURIs *[]string `json:"trustedUris"`
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		return workspaceTrust{}, err
	}
	if v.Enabled == nil || v.TrustedURIs == nil {
		return workspaceTrust{}, errors.New("enabled and trustedUris are required")
	}
	for _, uri := range *v.TrustedURIs {
		if _, err := wire.FilePath(uri); err != nil {
			return workspaceTrust{}, err
		}
	}
	return workspaceTrust{Enabled: *v.Enabled, TrustedURIs: *v.TrustedURIs}, nil
}

// allows reports whether dir, or a folder it is in, is a trusted folder.
// Folders are compared as the file system identifies them, links resolved,
// so a link in a trusted folder does not reach outside it, and path case
// matters exactly where the file system says it does.
func (w workspaceTrust) allows(dir string) bool {
	if !w.Enabled {
		return true
	}
	var roots []os.FileInfo
	for _, uri := range w.TrustedURIs {
		root, err := wire.FilePath(uri)
		if err != nil {
			continue
		}
		if info, err := os.Stat(root); err == nil && info.IsDir() {
			roots = append(roots, info)
		}
	}
	for p := wire.RealPath(dir); ; {
		if info, err := os.Stat(p); err == nil && slices.ContainsFunc(roots, func(root os.FileInfo) bool { return os.SameFile(info, root) }) {
			return true
		}
		parent := filepath.Dir(p)
		if parent == p {
			return false
		}
		p = parent
	}
}
