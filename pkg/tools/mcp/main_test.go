package mcp

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/tools/mcp/oauthflow"
)

var eventsDemo struct {
	once   sync.Once
	dir    string
	path   string
	err    error
	output []byte
}

// eventsDemoBinary compiles examples/mcp-events once per test binary invocation
// and reuses the resulting executable across all tests that need it.
func eventsDemoBinary(t *testing.T) string {
	t.Helper()
	eventsDemo.once.Do(func() {
		dir, err := os.MkdirTemp("", "mcp-events-demo-*") //nolint:forbidigo,usetesting // Shared across parallel tests; cleaned up in TestMain.
		if err != nil {
			eventsDemo.err = err
			return
		}
		eventsDemo.dir = dir
		name := "events-demo"
		if runtime.GOOS == "windows" {
			name += ".exe"
		}
		bin := filepath.Join(dir, name)
		cmd := exec.CommandContext(t.Context(), "go", "build", "-o", bin, "../../../examples/mcp-events")
		eventsDemo.output, eventsDemo.err = cmd.CombinedOutput()
		if eventsDemo.err == nil {
			eventsDemo.path = bin
		}
	})
	require.NoError(t, eventsDemo.err, string(eventsDemo.output))
	return eventsDemo.path
}

// TestMain swaps the OAuth helpers' SSRF-safe HTTP client for the
// loopback-allowing variant so tests can hit httptest.NewServer (which
// binds to 127.0.0.1). Production code keeps the safe client. The variant
// carries its own connection pool, so parallel tests closing httptest
// servers (which prunes http.DefaultTransport's pool) can't break its
// in-flight requests.
func TestMain(m *testing.M) {
	oauthflow.SetHTTPClientForTesting(oauthflow.HTTPClientForAllowPrivateIPs(true))
	code := m.Run()
	if eventsDemo.dir != "" {
		_ = os.RemoveAll(eventsDemo.dir)
	}
	os.Exit(code)
}
