package trust

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/ahphost/internal/wire"
)

func TestWorkspaceTrustAllows(t *testing.T) {
	root := t.TempDir()
	for _, dir := range []string{"repo/sub", "repository"} {
		require.NoError(t, os.MkdirAll(filepath.Join(root, dir), 0o755))
	}
	trust := workspaceTrust{Enabled: true, TrustedURIs: []string{wire.FileURI(filepath.Join(root, "repo"))}}

	assert.True(t, workspaceTrust{}.allows("/anywhere"), "disabled trust allows everything")
	assert.True(t, trust.allows(filepath.Join(root, "repo")))
	assert.True(t, trust.allows(filepath.Join(root, "repo", "sub")))
	assert.False(t, trust.allows(filepath.Join(root, "repository")), "a shared prefix is not a parent")
	assert.False(t, trust.allows(root))
}

func TestValidateRootConfig(t *testing.T) {
	change := func(key, value string) *ahptypes.RootConfigChangedAction {
		return &ahptypes.RootConfigChangedAction{Config: map[string]json.RawMessage{key: json.RawMessage(value)}}
	}

	require.NoError(t, validateRootConfig(change(Key, `{"enabled":true,"trustedUris":["`+wire.FileURI(t.TempDir())+`"]}`)))
	require.Error(t, validateRootConfig(change(Key, `{"enabled":true}`)))
	require.Error(t, validateRootConfig(change(Key, `{"enabled":true,"trustedUris":["https://example.com"]}`)))
	require.Error(t, validateRootConfig(change("somethingElse", `true`)))
}
