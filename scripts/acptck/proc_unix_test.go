//go:build unix

package main

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testHelperSeparateSessionEnv = "ACP_TCK_TEST_HELPER_SEPARATE_SESSION"

// TestHelperSeparateSessionTCK is invoked as a stub acp-tck subprocess by
// TestRun_KillsSeparateSessionAgentOnTimeout. It mirrors acp-tck's
// asyncio.create_subprocess_exec(..., start_new_session=True) by launching the
// agent command in a new session (Setsid: true) and then hanging without
// tearing it down.
func TestHelperSeparateSessionTCK(t *testing.T) {
	if os.Getenv(testHelperSeparateSessionEnv) != "1" {
		return
	}

	// Find the agent command after the last "--" separator in os.Args.
	sepIdx := -1
	for i, arg := range os.Args {
		if arg == "--" {
			sepIdx = i
		}
	}
	if sepIdx < 0 || sepIdx+1 >= len(os.Args) {
		t.Fatalf("missing agent command after -- in args: %v", os.Args)
	}

	agentArgs := os.Args[sepIdx+1:]
	// #nosec G204 -- test helper executes the local stub agent passed by the parent test.
	cmd := exec.CommandContext(t.Context(), agentArgs[0], agentArgs[1:]...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start separate-session agent: %v", err)
	}

	// Block until terminated without cleaning up the child so only the
	// harness's timeout cleanup can terminate the separate-session agent.
	// Using signal.Notify avoids Go's all-goroutines-asleep deadlock panic.
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGUSR1)
	<-sigCh
}

func TestRun_KillsSeparateSessionAgentOnTimeout(t *testing.T) {
	dir := t.TempDir()
	fifoPath := filepath.Join(dir, "agent-alive.fifo")
	require.NoError(t, syscall.Mkfifo(fifoPath, 0o600))

	// Open the FIFO read end in a goroutine: reading "ready\n" proves the
	// separate-session agent started, and subsequent EOF proves the kernel
	// closed the agent's FD on process termination even if PID 1 never reaps
	// a zombie.
	readyCh := make(chan error, 1)
	eofCh := make(chan error, 1)
	go func() {
		f, err := os.OpenFile(fifoPath, os.O_RDONLY, 0)
		if err != nil {
			readyCh <- err
			eofCh <- err
			return
		}
		defer f.Close()

		reader := bufio.NewReader(f)
		line, err := reader.ReadString('\n')
		if err != nil {
			readyCh <- err
			eofCh <- err
			return
		}
		if line != "ready\n" {
			readyCh <- fmt.Errorf("unexpected ready line %q", line)
			eofCh <- nil
			return
		}
		readyCh <- nil

		_, err = io.ReadAll(reader)
		eofCh <- err
	}()

	dummyAgent := filepath.Join(dir, "docker-agent")
	agentScript := fmt.Sprintf("#!/bin/sh\ntrap '' TERM\nexec 7> %s\nprintf 'ready\\n' >&7\nexec sleep 60\n", shellQuote(fifoPath))
	require.NoError(t, os.WriteFile(dummyAgent, []byte(agentScript), 0o700))

	testBin, err := os.Executable()
	require.NoError(t, err)
	stubTCK := filepath.Join(dir, "stub-acp-tck-setsid")
	stubScript := fmt.Sprintf("#!/bin/sh\nexec %s -test.run='^TestHelperSeparateSessionTCK$' -- \"$@\"\n", shellQuote(testBin))
	require.NoError(t, os.WriteFile(stubTCK, []byte(stubScript), 0o700))

	t.Setenv(testHelperSeparateSessionEnv, "1")

	start := time.Now()
	var stdout, stderr bytes.Buffer
	code := run(t.Context(), []string{
		"--binary", dummyAgent,
		"--tck-bin", stubTCK,
		"--overall-timeout", "500ms",
	}, &stdout, &stderr)
	elapsed := time.Since(start)

	assert.NotEqual(t, 0, code)
	assert.GreaterOrEqual(t, elapsed, 400*time.Millisecond, "stub TCK should have remained alive until overall timeout")
	assert.Less(t, elapsed, 10*time.Second, "timeout cleanup must complete promptly")

	select {
	case err := <-readyCh:
		require.NoError(t, err, "separate-session agent should have started and signaled readiness")
	case <-time.After(2 * time.Second):
		t.Fatal("separate-session agent never signaled readiness")
	}

	select {
	case err := <-eofCh:
		require.NoError(t, err, "separate-session agent FIFO should reach EOF once terminated")
	case <-time.After(2 * time.Second):
		t.Fatal("separate-session agent is still holding FIFO open after harness returned")
	}
}

func TestRun_IgnoresStaleLeaseForUnrelatedSessionLeader(t *testing.T) {
	// Start an unrelated disposable session leader (PGID == PID) to simulate
	// an OS PID recycled after a previous agent exited and released its lease.
	unrelated := exec.CommandContext(t.Context(), "sleep", "60")
	unrelated.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	require.NoError(t, unrelated.Start())

	unrelatedPID := unrelated.Process.Pid
	var unrelatedErr error
	unrelatedDone := make(chan struct{})
	go func() {
		defer close(unrelatedDone)
		unrelatedErr = unrelated.Wait()
	}()
	t.Cleanup(func() {
		_ = syscall.Kill(-unrelatedPID, syscall.SIGKILL)
		<-unrelatedDone
	})

	dir := t.TempDir()
	dummyAgent := filepath.Join(dir, "docker-agent")
	require.NoError(t, os.WriteFile(dummyAgent, []byte("#!/bin/sh\nexit 0\n"), 0o700))

	// Stub TCK plants an unlocked (stale) lease file naming unrelatedPID in
	// <tempRoot>/pids/ and exits 0.
	stubTCK := filepath.Join(dir, "stub-acp-tck-stale")
	stubScript := fmt.Sprintf("#!/bin/sh\nTEMP_ROOT=\"$(dirname \"$HOME\")\"\nprintf '%%d\\n' %d > \"$TEMP_ROOT/pids/%d.lock\"\nexit 0\n",
		unrelatedPID, unrelatedPID)
	require.NoError(t, os.WriteFile(stubTCK, []byte(stubScript), 0o700))

	var stdout, stderr bytes.Buffer
	code := run(t.Context(), []string{
		"--binary", dummyAgent,
		"--tck-bin", stubTCK,
	}, &stdout, &stderr)
	require.Equal(t, 0, code, "stderr=%s", stderr.String())

	// The unrelated session leader must still be alive: cleanup must ignore
	// stale lease files whose flock is not held.
	select {
	case <-unrelatedDone:
		t.Fatalf("unrelated session leader %d was terminated by stale lease cleanup: %v", unrelatedPID, unrelatedErr)
	default:
	}
	assert.NoError(t, syscall.Kill(unrelatedPID, 0), "unrelated session leader %d must remain running", unrelatedPID)
}

func TestShutdownSignals_IncludesSIGTERM(t *testing.T) {
	sigs := shutdownSignals()
	assert.Contains(t, sigs, os.Interrupt)
	assert.Contains(t, sigs, syscall.SIGTERM)
}
