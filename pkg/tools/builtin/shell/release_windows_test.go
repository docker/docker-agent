package shell

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/config"
	"github.com/docker/docker-agent/pkg/testutil"
	"github.com/docker/docker-agent/pkg/tools"
)

func TestRunShellKeepsWindowsChildAlive(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	tool := New(nil, &config.RuntimeConfig{Config: config.Config{WorkingDir: dir}})
	result, err := tool.handler.RunShell(t.Context(), RunShellArgs{Cmd: testutil.StartWindowsChild, Timeout: 20}, tools.NopRuntime{})
	require.NoError(t, err)
	require.False(t, result.IsError, result.Output)
	testutil.LiveWindowsChild(t, dir)
}
