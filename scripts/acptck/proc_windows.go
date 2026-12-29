//go:build windows

package main

import (
	"context"
	"os"
	"os/exec"
	"strconv"
	"time"
)

func shutdownSignals() []os.Signal {
	return []os.Signal{os.Interrupt}
}

func maybeRunAgentShim(_ []string) (int, bool) {
	return 0, false
}

func prepareAgentLauncher(_, _, agentBin string) (string, error) {
	return agentBin, nil
}

func configureProcessGroup(cmd *exec.Cmd, _ string, _ <-chan struct{}) {
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		// Best-effort process-tree termination while the root PID is still alive.
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		// #nosec G204 -- pid is an integer formatted with strconv.Itoa.
		_ = exec.CommandContext(ctx, "taskkill", "/T", "/F", "/PID", strconv.Itoa(cmd.Process.Pid)).Run()
		return nil
	}
}

func cleanupProcessTree(_ int, _ string) {}
