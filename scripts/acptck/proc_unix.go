//go:build unix

package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	cancelGracePeriod = 2 * time.Second
	agentShimFlag     = "--internal-agent-shim"
)

func shutdownSignals() []os.Signal {
	return []os.Signal{os.Interrupt, syscall.SIGTERM}
}

// maybeRunAgentShim handles internal agent-shim invocation:
//
//	<self> --internal-agent-shim <pidsDir> <targetBin> -- <agentArgs...>
//
// It acquires a non-CLOEXEC exclusive flock on <pidsDir>/<pid>.lock, records
// its PID in that file, and execs targetBin in place. The kernel holds the
// flock for the exact lifetime of the spawned agent process (and releases it
// immediately upon exit), so cleanup never signals a recycled PID.
func maybeRunAgentShim(args []string) (int, bool) {
	if len(args) < 4 || args[0] != agentShimFlag {
		return 0, false
	}

	pidsDir := args[1]
	targetBin := args[2]
	if args[3] != "--" {
		fmt.Fprintf(os.Stderr, "acptck: invalid agent shim invocation\n")
		return 2, true
	}
	agentArgs := args[4:]

	if err := execWithLifetimeLease(pidsDir, targetBin, agentArgs); err != nil {
		fmt.Fprintf(os.Stderr, "acptck: agent shim: %v\n", err)
		return 1, true
	}
	return 0, true
}

func execWithLifetimeLease(pidsDir, targetBin string, agentArgs []string) error {
	pid := os.Getpid()
	lockPath := filepath.Join(pidsDir, strconv.Itoa(pid)+".lock")

	// Open without O_CLOEXEC so the kernel keeps the flock held across
	// syscall.Exec for the exact lifetime of targetBin.
	fd, err := syscall.Open(lockPath, syscall.O_CREAT|syscall.O_RDWR|syscall.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("open lease %s: %w", lockPath, err)
	}
	if err := syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = syscall.Close(fd)
		return fmt.Errorf("lock lease %s: %w", lockPath, err)
	}
	if _, err := syscall.Write(fd, []byte(strconv.Itoa(pid)+"\n")); err != nil {
		_ = syscall.Close(fd)
		return fmt.Errorf("write lease %s: %w", lockPath, err)
	}

	argv := make([]string, 0, len(agentArgs)+1)
	argv = append(argv, targetBin)
	argv = append(argv, agentArgs...)
	// #nosec G204 -- targetBin is the resolved local docker-agent binary.
	if err := syscall.Exec(targetBin, argv, os.Environ()); err != nil {
		_ = syscall.Close(fd)
		return fmt.Errorf("exec %s: %w", targetBin, err)
	}
	return nil
}

// prepareAgentLauncher wraps agentBin in a tiny POSIX exec shim that re-execs
// this executable in --internal-agent-shim mode. Because acp-tck launches the
// agent with start_new_session=True, the agent runs in a separate session and
// process group from acp-tck; the lifetime-bound flock lease lets cleanup
// terminate live stalled agents without risking signaling a recycled PID.
func prepareAgentLauncher(tempRoot, pidsDir, agentBin string) (string, error) {
	if err := os.MkdirAll(pidsDir, 0o750); err != nil {
		return "", fmt.Errorf("create pids dir: %w", err)
	}
	selfBin, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("resolve runner executable: %w", err)
	}

	shimPath := filepath.Join(tempRoot, "agent-shim")
	script := fmt.Sprintf("#!/bin/sh\nexec %s %s %s %s -- \"$@\"\n",
		shellQuote(selfBin), agentShimFlag, shellQuote(pidsDir), shellQuote(agentBin))
	// #nosec G306 -- shim script must be owner-executable (0700).
	if err := os.WriteFile(shimPath, []byte(script), 0o700); err != nil {
		return "", fmt.Errorf("write agent shim: %w", err)
	}
	return shimPath, nil
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func configureProcessGroup(cmd *exec.Cmd, pidsDir string, waitDone <-chan struct{}) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		pgid := cmd.Process.Pid
		signalProcessTree(pgid, pidsDir, syscall.SIGTERM)

		// Escalate to SIGKILL for both the TCK process group and any live
		// separate-session agent process groups if anything ignores SIGTERM.
		go func() {
			timer := time.NewTimer(cancelGracePeriod)
			defer timer.Stop()
			select {
			case <-waitDone:
				return
			case <-timer.C:
				signalProcessTree(pgid, pidsDir, syscall.SIGKILL)
			}
		}()
		return nil
	}
}

func cleanupProcessTree(pid int, pidsDir string) {
	signalProcessTree(pid, pidsDir, syscall.SIGKILL)
}

func signalProcessTree(tckPGID int, pidsDir string, sig syscall.Signal) {
	if tckPGID > 0 {
		_ = signalProcessGroup(tckPGID, sig)
	}
	for _, agentPID := range liveLeasedAgentPIDs(pidsDir) {
		if pgid, err := syscall.Getpgid(agentPID); err == nil && pgid == agentPID {
			_ = signalProcessGroup(agentPID, sig)
		}
	}
}

// liveLeasedAgentPIDs returns only PIDs whose flock lease is still actively
// held by the original spawned agent. A stale lock file left by an exited
// agent can be locked non-blockingly and is skipped, preventing signals to
// recycled PIDs.
func liveLeasedAgentPIDs(pidsDir string) []int {
	if pidsDir == "" {
		return nil
	}
	entries, err := os.ReadDir(pidsDir)
	if err != nil {
		return nil
	}
	pids := make([]int, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".lock") {
			continue
		}
		if pid, live := checkLiveLease(filepath.Join(pidsDir, entry.Name())); live {
			pids = append(pids, pid)
		}
	}
	return pids
}

func checkLiveLease(lockPath string) (int, bool) {
	f, err := os.OpenFile(lockPath, os.O_RDWR, 0)
	if err != nil {
		return 0, false
	}
	defer f.Close()

	err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if err == nil {
		// Lock succeeded: the original agent already exited and released its
		// lease. Do not signal whatever process may now own this numeric PID.
		return 0, false
	}
	if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN) {
		return 0, false
	}

	data, err := os.ReadFile(lockPath)
	if err != nil {
		return 0, false
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 {
		return 0, false
	}
	return pid, true
}

func signalProcessGroup(pgid int, sig syscall.Signal) error {
	err := syscall.Kill(-pgid, sig)
	if errors.Is(err, syscall.ESRCH) {
		return nil
	}
	return err
}
