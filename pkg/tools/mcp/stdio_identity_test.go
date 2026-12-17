package mcp

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"gotest.tools/v3/assert"
	is "gotest.tools/v3/assert/cmp"

	"github.com/docker/docker-agent/pkg/config"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/environment"
)

// A stdio server's identity must not depend on where its command resolved to:
// the same configured server is found in the auto-install bin directory on
// one run and by its bare name on another (auto-install off, an install that
// failed and will be retried, or the tool later installed on PATH).
func TestToolsetSourceIdentity_StdioIgnoresResolvedCommandPath(t *testing.T) {
	toolsDir := t.TempDir()
	t.Setenv("DOCKER_AGENT_TOOLS_DIR", toolsDir)
	const command = "docker-agent-test-identity-server"
	// The resolver looks for the platform's executable name in the bin
	// directory: <command>.exe on Windows.
	fileName := command
	if runtime.GOOS == "windows" {
		fileName += ".exe"
	}
	binPath := filepath.Join(toolsDir, "bin", fileName)
	assert.NilError(t, os.MkdirAll(filepath.Dir(binPath), 0o755))
	assert.NilError(t, os.WriteFile(binPath, []byte("#!/bin/sh\n"), 0o755))

	cfg := latest.Toolset{Type: "mcp", Command: command, Args: []string{"--stdio"}, Version: "owner/repo@v1"}
	runConfig := &config.RuntimeConfig{EnvProviderOverride: environment.NewMapEnvProvider(nil)}
	build := func() *Toolset {
		ts, err := createToolSet(t.Context(), cfg, runConfig)
		assert.NilError(t, err)
		stdio, ok := ts.(*Toolset)
		assert.Assert(t, ok, "createToolSet returned %T", ts)
		return stdio
	}

	t.Setenv("DOCKER_AGENT_AUTO_INSTALL", "")
	installed := build()
	t.Setenv("DOCKER_AGENT_AUTO_INSTALL", "false")
	bare := build()

	// Both constructions must really take the paths under test; otherwise the
	// identities could match without exercising the fix.
	assert.Check(t, is.Equal(installed.logID, binPath), "first construction must run the fixture")
	assert.Check(t, is.Equal(bare.logID, command), "second construction must run the bare command")

	assert.Check(t, installed.SourceIdentity() != "")
	assert.Check(t, is.Equal(installed.SourceIdentity(), bare.SourceIdentity()))
}
