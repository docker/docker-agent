//go:build windows

package root

import (
	"bytes"
	"encoding/json"
	"flag"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/shellpath"
)

func TestExitResumeArgsHelper(t *testing.T) {
	if os.Getenv("DOCKER_AGENT_EXIT_RESUME_HELPER") != "1" {
		return
	}
	_ = json.NewEncoder(os.Stdout).Encode(flag.Args())
	os.Exit(0)
}

func TestBuildExitResumeCommand_WindowsShellRoundTrip(t *testing.T) {
	t.Parallel()

	exe, err := os.Executable()
	require.NoError(t, err)

	opts := exitResumeOptions{
		agentRef:   `C:\My Projects\O'Brien's\agent.yaml`,
		agentName:  `code reviewer`,
		workingDir: `C:\My Projects\`,
		sessionDB:  `C:\My Sessions\O'Brien's\session.db`,
		dataDir:    `C:\Data Dir\O'Brien`,
		configDir:  `C:\Config's Dir`,
		sessionID:  "sess-win",
	}
	want := []string{
		opts.agentRef,
		"--agent", opts.agentName,
		"--working-dir", opts.workingDir,
		"--session-db", opts.sessionDB,
		"--data-dir", opts.dataDir,
		"--config-dir", opts.configDir,
		"--session", opts.sessionID,
	}

	formatted := buildExitResumeCommandForOS(opts, "windows")
	argLine, ok := strings.CutPrefix(formatted, "docker-agent run ")
	require.True(t, ok)

	quotedExe := shellQuoteForOS(exe, "windows")
	cmdInner := quotedExe + " -test.run=^TestExitResumeArgsHelper$ -- " + argLine
	// Quote -test.run and -- so PowerShell neither splits on the dot nor consumes --.
	psInner := quotedExe + " '-test.run=^TestExitResumeArgsHelper$' '--' " + argLine

	t.Run("cmd.exe", func(t *testing.T) {
		t.Parallel()
		cmdExe := shellpath.WindowsCmdExe()
		cmd := exec.CommandContext(t.Context(), cmdExe)
		cmd.Env = append(os.Environ(), "DOCKER_AGENT_EXIT_RESUME_HELPER=1")
		// Wrap the full /c payload in quotes so cmd.exe preserves quotes on exe and args.
		cmd.SysProcAttr = &syscall.SysProcAttr{
			CmdLine: `"` + cmdExe + `" /d /c "` + cmdInner + `"`,
		}
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		require.NoError(t, cmd.Run(), "stderr: %s", stderr.String())
		var got []string
		require.NoError(t, json.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &got), "stdout: %s, stderr: %s", stdout.String(), stderr.String())
		assert.Equal(t, want, got)
	})

	for _, psName := range []string{"powershell.exe", "pwsh.exe"} {
		psPath, lookErr := exec.LookPath(psName)
		if lookErr != nil {
			continue
		}
		t.Run(psName, func(t *testing.T) {
			t.Parallel()
			cmd := exec.CommandContext(t.Context(), psPath, "-NoProfile", "-NonInteractive", "-Command", "& "+psInner)
			cmd.Env = append(os.Environ(), "DOCKER_AGENT_EXIT_RESUME_HELPER=1")
			var stdout, stderr bytes.Buffer
			cmd.Stdout = &stdout
			cmd.Stderr = &stderr
			require.NoError(t, cmd.Run(), "stderr: %s", stderr.String())
			var got []string
			require.NoError(t, json.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &got), "stdout: %s, stderr: %s", stdout.String(), stderr.String())
			assert.Equal(t, want, got)
		})
	}
}
