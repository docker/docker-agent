package mcp

import (
	"os"
	"path/filepath"
	"testing"

	"gotest.tools/v3/assert"
	is "gotest.tools/v3/assert/cmp"

	"github.com/docker/docker-agent/pkg/config"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/environment"
	"github.com/docker/docker-agent/pkg/tools"
)

// A stdio server's identity must not depend on where its command resolved to:
// the same configured server is found in the auto-install bin directory on
// one run and by its bare name on another (auto-install off, an install that
// failed and will be retried, or the tool later installed on PATH).
func TestToolsetSourceIdentity_StdioIgnoresResolvedCommandPath(t *testing.T) {
	toolsDir := t.TempDir()
	t.Setenv("DOCKER_AGENT_TOOLS_DIR", toolsDir)
	const command = "docker-agent-test-identity-server"
	binPath := filepath.Join(toolsDir, "bin", command)
	assert.NilError(t, os.MkdirAll(filepath.Dir(binPath), 0o755))
	assert.NilError(t, os.WriteFile(binPath, []byte("#!/bin/sh\n"), 0o755))

	cfg := latest.Toolset{Type: "mcp", Command: command, Args: []string{"--stdio"}, Version: "owner/repo@v1"}
	runConfig := &config.RuntimeConfig{EnvProviderOverride: environment.NewMapEnvProvider(nil)}
	identity := func() string {
		ts, err := createToolSet(t.Context(), cfg, runConfig)
		assert.NilError(t, err)
		return ts.(tools.SourceIdentifier).SourceIdentity()
	}

	t.Setenv("DOCKER_AGENT_AUTO_INSTALL", "")
	installed := identity()
	t.Setenv("DOCKER_AGENT_AUTO_INSTALL", "false")
	bare := identity()

	assert.Check(t, installed != "")
	assert.Check(t, is.Equal(installed, bare))
}
