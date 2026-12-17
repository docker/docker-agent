//go:build unix

package markdowntransform

import (
	"os/exec"
	"syscall"
)

func setProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// processGroupKiller returns a func killing the descendants left in cmd's
// process group. Call it right after cmd is reaped, while live descendants
// still pin the group ID.
func processGroupKiller(cmd *exec.Cmd) func() {
	pgid := cmd.Process.Pid
	return func() { _ = syscall.Kill(-pgid, syscall.SIGKILL) }
}
