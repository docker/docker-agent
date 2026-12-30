package e2e_test

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/cmd/root"
	"github.com/docker/docker-agent/pkg/session/sqlitestore"
)

var emptySessionDB struct {
	once sync.Once
	data []byte
	err  error
}

// newEmptySessionDB returns the path to a fresh per-test SQLite session DB
// copied from a single pre-migrated template, avoiding repeated schema
// migrations across E2E tests.
func newEmptySessionDB(t *testing.T) string {
	t.Helper()

	emptySessionDB.once.Do(func() {
		templatePath := filepath.Join(t.TempDir(), "session.db")
		store, err := sqlitestore.New(t.Context(), templatePath)
		if err != nil {
			emptySessionDB.err = err
			return
		}
		if err := store.Close(); err != nil {
			emptySessionDB.err = err
			return
		}
		emptySessionDB.data, emptySessionDB.err = os.ReadFile(templatePath)
	})
	require.NoError(t, emptySessionDB.err)

	dst := filepath.Join(t.TempDir(), "session.db")
	require.NoError(t, os.WriteFile(dst, emptySessionDB.data, 0o600))
	return dst
}

// runCLI runs a docker agent CLI command and returns its stdout.
// The first argument is the command name ("exec", "debug", etc.).
// Commands that talk to an AI model ("exec", "debug title") automatically
// get a recording AI proxy. The "exec" command also gets a unique session DB.
func runCLI(t *testing.T, command string, moreArgs ...string) string {
	t.Helper()

	// Ensure root.Execute takes the standalone path even when the test
	// process inherits DOCKER_CLI_PLUGIN_ORIGINAL_CLI_COMMAND from a
	// Docker CLI plugin environment (e.g. running inside docker-agent).
	// We use os.Unsetenv instead of t.Setenv because some callers run
	// with t.Parallel(), and t.Setenv panics in that case.
	os.Unsetenv("DOCKER_CLI_PLUGIN_ORIGINAL_CLI_COMMAND")

	args := []string{command}

	// Use .env file to set dummy env vars so config loading doesn't fail.
	dotEnv := filepath.Join(t.TempDir(), ".env")
	err := os.WriteFile(dotEnv, []byte("OPENAI_API_KEY=DUMMY\nDOCKER_TOKEN=DUMMY"), 0o644)
	require.NoError(t, err)
	args = append(args, "--env-from-file", dotEnv)

	exec := (command == "run") && (len(moreArgs) > 0) && (moreArgs[0] == "--exec")

	// Commands that talk to an AI model need a recording AI proxy.
	needsProxy := exec || (command == "debug" && len(moreArgs) > 0 && moreArgs[0] == "title")
	if needsProxy {
		svr, _ := startRecordingAIProxy(t)
		args = append(args, "--models-gateway", svr.URL)
	}

	// The exec command needs a unique session DB per test.
	if exec {
		args = append(args, "--session-db", newEmptySessionDB(t))
	}

	var stdout bytes.Buffer
	err = root.Execute(t.Context(), nil, &stdout, io.Discard, append(args, moreArgs...)...)
	require.NoError(t, err)

	return stdout.String()
}
