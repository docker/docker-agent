//go:build !unix && !windows

package main

import (
	"os"
	"os/exec"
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

func configureProcessGroup(_ *exec.Cmd, _ string, _ <-chan struct{}) {}

func cleanupProcessTree(_ int, _ string) {}
