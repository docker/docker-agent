package chatgpt

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const lockHelperPathEnv = "DOCKER_AGENT_TEST_CREDENTIAL_LOCK_PATH"

func TestCredentialFileLockAcrossProcesses(t *testing.T) {
	if defaultFileLockMode != storeFileLockOS {
		t.Skip("requires native credential file locking")
	}
	if path := os.Getenv(lockHelperPathEnv); path != "" {
		release, err := acquireStoreFileLock(t.Context(), path)
		require.NoError(t, err)
		defer release()
		_, err = fmt.Fprintln(os.Stdout, "locked")
		require.NoError(t, err)
		_, err = io.Copy(io.Discard, os.Stdin)
		require.NoError(t, err)
		return
	}

	path := useTempCredentials(t)
	writeCredentials(t, &Credentials{AccessToken: "before"})
	before, err := os.ReadFile(path)
	require.NoError(t, err)

	executable, err := os.Executable()
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	child := exec.CommandContext(ctx, executable, "-test.run=^TestCredentialFileLockAcrossProcesses$")
	child.Env = append(os.Environ(), lockHelperPathEnv+"="+path)
	stdin, err := child.StdinPipe()
	require.NoError(t, err)
	stdout, err := child.StdoutPipe()
	require.NoError(t, err)
	child.Stderr = os.Stderr
	require.NoError(t, child.Start())
	t.Cleanup(func() {
		if child.ProcessState == nil {
			cancel()
			_ = child.Wait()
		}
	})
	line, err := bufio.NewReader(stdout).ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, "locked\n", line)

	next := &Credentials{AccessToken: "after"}
	cancelled, stop := context.WithCancel(ctx)
	defer stop()
	onFileLockContended = stop
	t.Cleanup(func() { onFileLockContended = nil })
	require.ErrorIs(t, saveIfUnchanged(cancelled, before, next), context.Canceled)
	onFileLockContended = nil
	deadline, stopDeadline := context.WithTimeout(ctx, 100*time.Millisecond)
	defer stopDeadline()
	require.ErrorIs(t, saveIfUnchanged(deadline, before, next), context.DeadlineExceeded)
	stored, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, before, stored)

	require.NoError(t, stdin.Close())
	require.NoError(t, child.Wait())
	require.NoError(t, saveIfUnchanged(ctx, before, next))
	creds, err := load()
	require.NoError(t, err)
	assert.Equal(t, "after", creds.AccessToken)
}
