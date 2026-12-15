//go:build js

package processgroup

import (
	"errors"
	"os"
	"syscall"
)

type Group struct{}

func SysProcAttr() *syscall.SysProcAttr {
	return nil
}

func attach(_ *os.Process) (*Group, error) {
	return &Group{}, nil
}

func Terminate(_ *os.Process, _ *Group, _ bool) error {
	return errors.New("process termination not supported on js/wasm")
}

func (*Group) Release() {}

func (*Group) Close() bool { return false }
