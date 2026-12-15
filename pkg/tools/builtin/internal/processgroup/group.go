// Package processgroup manages subprocesses for the shell and background job tools.
package processgroup

import (
	"os/exec"
	"time"
)

// Attach takes ownership of a started child, reaping it if setup fails.
// Release a finished shell or Close a background job at shutdown.
func Attach(cmd *exec.Cmd) (*Group, error) {
	pg, err := attach(cmd.Process)
	if err != nil {
		reapSpawnedChild(cmd)
		return nil, err
	}
	return pg, nil
}

func reapSpawnedChild(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = Terminate(cmd.Process, nil, false)

	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		_ = cmd.Process.Kill()
		<-done
	}
}
