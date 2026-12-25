package root

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/cli"
	"github.com/docker/docker-agent/pkg/config"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tui"
)

func TestBuildExitResumeCommand(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		goos string
		opts exitResumeOptions
		want string
	}{
		{
			name: "standalone omitted agent",
			goos: "linux",
			opts: exitResumeOptions{
				sessionID: "sess-123",
			},
			want: "docker-agent run --session sess-123",
		},
		{
			name: "explicit default agent preserved",
			goos: "linux",
			opts: exitResumeOptions{
				agentRef:  "default",
				sessionID: "sess-123",
			},
			want: "docker-agent run default --session sess-123",
		},
		{
			name: "plugin mode with agent ref",
			goos: "linux",
			opts: exitResumeOptions{
				isPlugin:  true,
				agentRef:  "./agent.yaml",
				sessionID: "sess-123",
			},
			want: "docker agent run ./agent.yaml --session sess-123",
		},
		{
			name: "oci ref and explicit location flags with spaces and apostrophes on posix",
			goos: "linux",
			opts: exitResumeOptions{
				isPlugin:   true,
				agentRef:   "myorg/agent:v1",
				agentName:  "code reviewer",
				workingDir: "/tmp/my project",
				sessionDB:  "/tmp/my sessions/db.sqlite",
				dataDir:    "/tmp/data dir",
				configDir:  "/tmp/config'dir",
				sessionID:  "sess-abc",
			},
			want: "docker agent run myorg/agent:v1 --agent 'code reviewer' --working-dir '/tmp/my project' --session-db '/tmp/my sessions/db.sqlite' --data-dir '/tmp/data dir' --config-dir '/tmp/config'\\''dir' --session sess-abc",
		},
		{
			name: "windows quoting with spaces apostrophes and trailing backslash",
			goos: "windows",
			opts: exitResumeOptions{
				agentRef:   `C:\My Projects\O'Brien's\agent.yaml`,
				agentName:  `a"b`,
				workingDir: `C:\My Projects\`,
				sessionDB:  `C:\My Sessions\O'Brien's\session.db`,
				dataDir:    `C:\Users\bob\data`,
				configDir:  `C:\Config's Dir`,
				sessionID:  "sess-win",
			},
			want: `docker-agent run "C:\My Projects\O'Brien's\agent.yaml" --agent "a\"b" --working-dir "C:\My Projects\\" --session-db "C:\My Sessions\O'Brien's\session.db" --data-dir C:\Users\bob\data --config-dir "C:\Config's Dir" --session sess-win`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, buildExitResumeCommandForOS(tt.opts, tt.goos))
		})
	}
}

func TestShellQuoteWindows(t *testing.T) {
	t.Parallel()

	assert.Equal(t, `""`, shellQuoteForOS("", "windows"))
	assert.Equal(t, `C:\Users\bob\session.db`, shellQuoteForOS(`C:\Users\bob\session.db`, "windows"))
	assert.Equal(t, `"C:\My Sessions\session.db"`, shellQuoteForOS(`C:\My Sessions\session.db`, "windows"))
	assert.Equal(t, `"C:\O'Brien's Sessions\session.db"`, shellQuoteForOS(`C:\O'Brien's Sessions\session.db`, "windows"))
	assert.Equal(t, `"C:\My Sessions\\"`, shellQuoteForOS(`C:\My Sessions\`, "windows"))
	assert.Equal(t, `"a\\\"b"`, shellQuoteForOS(`a\"b`, "windows"))
	assert.Equal(t, `"@agent"`, shellQuoteForOS("@agent", "windows"))
}

func TestCaptureExitResumeOptions(t *testing.T) {
	t.Setenv("DOCKER_CLI_PLUGIN_ORIGINAL_CLI_COMMAND", "/docker-agent")

	cmd, _ := newRootCmd()
	runCmd, _, err := cmd.Find([]string{"run"})
	require.NoError(t, err)

	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	project := filepath.Join(base, "project")
	require.NoError(t, os.Mkdir(project, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(project, "my agent.yaml"), []byte(""), 0o644))
	t.Chdir(base)

	require.NoError(t, setupWorkingDirectory(&config.RuntimeConfig{Config: config.Config{WorkingDir: "./project"}}))
	require.NoError(t, cmd.PersistentFlags().Set("data-dir", "./custom data"))
	require.NoError(t, cmd.PersistentFlags().Set("config-dir", "./custom cfg"))
	require.NoError(t, runCmd.Flags().Set("agent", "helper"))
	require.NoError(t, runCmd.Flags().Set("session-db", "./s.db"))

	opts := captureExitResumeOptions(runCmd, "./my agent.yaml")
	// Switch back to the parent directory to verify the hint resolves there.
	t.Chdir(base)
	assert.True(t, opts.isPlugin)
	assert.Equal(t, filepath.Join(project, "my agent.yaml"), opts.agentRef)
	assert.Equal(t, "helper", opts.agentName)
	assert.Equal(t, filepath.Join(project, "s.db"), opts.sessionDB)
	assert.Equal(t, filepath.Join(project, "custom data"), opts.dataDir)
	assert.Equal(t, filepath.Join(project, "custom cfg"), opts.configDir)

	defaultOpts := captureExitResumeOptions(runCmd, "default")
	assert.Equal(t, "default", defaultOpts.agentRef)
	assert.Contains(t, buildExitResumeCommandForOS(defaultOpts, "linux"), "docker agent run default ")

	omittedOpts := captureExitResumeOptions(runCmd, "")
	assert.Empty(t, omittedOpts.agentRef)
	assert.NotContains(t, buildExitResumeCommandForOS(omittedOpts, "linux"), " default ")

	assert.Equal(t, "myorg/agent:v1", captureExitResumeOptions(runCmd, "myorg/agent:v1").agentRef)
	assert.Equal(t, "https://example.com/agent.yaml", captureExitResumeOptions(runCmd, "https://example.com/agent.yaml").agentRef)
}

func TestShouldPrintExitResume(t *testing.T) {
	origTTY := exitResumeTTYCheck
	t.Cleanup(func() { exitResumeTTYCheck = origTTY })
	t.Setenv("SANDBOX_VM_ID", "")

	exitResumeTTYCheck = func() bool { return true }

	base := &runExecFlags{}
	assert.False(t, (&runExecFlags{remoteAddress: "localhost"}).shouldPrintExitResume(true, "", false))
	assert.True(t, base.shouldPrintExitResume(true, "", false))
	assert.False(t, base.shouldPrintExitResume(false, "", false))
	assert.False(t, base.shouldPrintExitResume(true, "cassette.yaml", false))
	assert.False(t, base.shouldPrintExitResume(true, "", true))

	assert.False(t, (&runExecFlags{dryRun: true}).shouldPrintExitResume(true, "", false))
	assert.False(t, (&runExecFlags{tour: true}).shouldPrintExitResume(true, "", false))
	assert.False(t, (&runExecFlags{fakeResponses: "fake.yaml"}).shouldPrintExitResume(true, "", false))
	assert.False(t, (&runExecFlags{exitAfterResponse: true}).shouldPrintExitResume(true, "", false))
	assert.False(t, (&runExecFlags{sessionReadOnly: true}).shouldPrintExitResume(true, "", false))

	t.Setenv("SANDBOX_VM_ID", "vm-123")
	assert.False(t, base.shouldPrintExitResume(true, "", false))
	t.Setenv("SANDBOX_VM_ID", "")

	exitResumeTTYCheck = func() bool { return false }
	assert.False(t, base.shouldPrintExitResume(true, "", false))
}

func TestPrintExitResumeNotice_PersistedAndUnpersisted(t *testing.T) {
	t.Parallel()

	store := session.NewInMemorySessionStore()
	persisted := session.New()
	require.NoError(t, store.AddSession(t.Context(), persisted))

	var buf bytes.Buffer
	out := cli.NewPrinter(&buf)
	opts := exitResumeOptions{
		isPlugin: true,
		agentRef: "./agent.yaml",
	}

	// Unpersisted-only candidate suppresses output.
	printExitResumeNotice(t.Context(), out, store, opts, []string{"unpersisted-id"})
	assert.Empty(t, buf.String())

	// Falls back to the first persisted open tab candidate.
	printExitResumeNotice(t.Context(), out, store, opts, []string{"unpersisted-id", persisted.ID})
	assert.Equal(t, "\nResume this session with:\ndocker agent run ./agent.yaml --session "+persisted.ID+"\n", buf.String())
}

func TestExitSessionsPreferActiveTab(t *testing.T) {
	t.Parallel()
	var ids exitSessions
	ids.capture(tui.ProgramResumeSnapshot{
		Tabs:        []tui.ProgramResumeTab{{SessionID: "first"}, {SessionID: "active"}, {SessionID: "last"}},
		ActiveIndex: 1,
	})
	assert.Equal(t, exitSessions{"active", "first", "last"}, ids)
}
