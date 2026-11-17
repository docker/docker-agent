//go:build !unix && !windows

package markdowntransform

import "os/exec"

func setProcessGroup(*exec.Cmd) {}

func processGroupKiller(*exec.Cmd) func() {
	return func() {}
}
