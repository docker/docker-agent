package root

import (
	"bytes"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/paths"
	"github.com/docker/docker-agent/pkg/telemetry"
)

func TestUnwritableDebugLogDoesNotStreamToStderr(t *testing.T) {
	previous := slog.Default()
	t.Cleanup(func() {
		slog.SetDefault(previous)
		telemetry.SetGlobalTelemetryDebugMode(false)
		paths.SetConfigDir("")
	})
	t.Setenv(envConfigDir, t.TempDir())
	t.Setenv(envDataDir, "")
	t.Setenv("DOCKER_AGENT_HIDE_TELEMETRY_BANNER", "1")

	var stderr bytes.Buffer
	cmd := NewRootCmd()
	cmd.SetErr(&stderr)
	dir := t.TempDir() // Opening a directory as a log file fails even as root.
	require.NoError(t, cmd.ParseFlags([]string{"--debug", "--log-file", dir}))
	require.NoError(t, cmd.PersistentPreRunE(cmd, nil))

	slog.Debug("private request body")
	slog.Info("Model selected")
	assert.NotContains(t, stderr.String(), "private request body")
	assert.NotContains(t, stderr.String(), "Model selected")
	assert.Contains(t, stderr.String(), dir)
}
