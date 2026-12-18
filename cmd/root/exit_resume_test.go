package root

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/cli"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tui"
)

func TestBuildExitResumeCommand(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		opts exitResumeOptions
		want string
	}{
		{
			name: "standalone default agent",
			opts: exitResumeOptions{
				sessionID: "sess-123",
			},
			want: "docker-agent run --session sess-123",
		},
		{
			name: "plugin mode with agent ref",
			opts: exitResumeOptions{
				isPlugin:  true,
				agentRef:  "./agent.yaml",
				sessionID: "sess-123",
			},
			want: "docker agent run ./agent.yaml --session sess-123",
		},
		{
			name: "oci ref and explicit location flags with spaces",
			opts: exitResumeOptions{
				isPlugin:  true,
				agentRef:  "myorg/agent:v1",
				agentName: "code reviewer",
				sessionDB: "/tmp/my sessions/db.sqlite",
				dataDir:   "/tmp/data dir",
				configDir: "/tmp/config'dir",
				sessionID: "sess-abc",
			},
			want: "docker agent run myorg/agent:v1 --agent 'code reviewer' --session-db '/tmp/my sessions/db.sqlite' --data-dir '/tmp/data dir' --config-dir '/tmp/config'\\''dir' --session sess-abc",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, buildExitResumeCommand(tt.opts))
		})
	}
}

func TestCaptureExitResumeOptions(t *testing.T) {
	t.Setenv("DOCKER_CLI_PLUGIN_ORIGINAL_CLI_COMMAND", "/docker-agent")

	cmd, _ := newRootCmd()
	runCmd, _, err := cmd.Find([]string{"run"})
	require.NoError(t, err)
	require.NoError(t, cmd.PersistentFlags().Set("data-dir", "/tmp/custom data"))
	require.NoError(t, runCmd.Flags().Set("agent", "helper"))
	require.NoError(t, runCmd.Flags().Set("session-db", "/tmp/s.db"))

	opts := captureExitResumeOptions(runCmd, "./my agent.yaml")
	assert.True(t, opts.isPlugin)
	assert.Equal(t, "./my agent.yaml", opts.agentRef)
	assert.Equal(t, "helper", opts.agentName)
	assert.Equal(t, "/tmp/s.db", opts.sessionDB)
	assert.Equal(t, "/tmp/custom data", opts.dataDir)
	assert.Empty(t, opts.configDir)

	defaultOpts := captureExitResumeOptions(runCmd, "default")
	assert.Empty(t, defaultOpts.agentRef)
}

func TestShouldPrintExitResume(t *testing.T) {
	origTTY := exitResumeTTYCheck
	t.Cleanup(func() { exitResumeTTYCheck = origTTY })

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
