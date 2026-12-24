//go:build !windows && !js

package processgroup

import (
	"os"
	"syscall"
)

type Group struct{}

func SysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setpgid: true}
}

func attach(_ *os.Process) (*Group, error) {
	return &Group{}, nil
}

func Terminate(proc *os.Process, _ *Group, force bool) error {
	signal := syscall.SIGTERM
	if force {
		signal = syscall.SIGKILL
	}
	return syscall.Kill(-proc.Pid, signal)
}

func (*Group) Release() {}

func (*Group) Close() bool { return false }
