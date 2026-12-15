package backgroundjobs

import (
	"os/exec"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/config"
	"github.com/docker/docker-agent/pkg/tools/builtin/internal/processgroup"
)

func TestShutdownClosesCompletedWindowsJob(t *testing.T) {
	t.Parallel()
	// Keep a job member alive on stdin after its owning shell is marked done.
	cmd := exec.CommandContext(t.Context(), "cmd.exe", "/d", "/q")
	stdin, err := cmd.StdinPipe()
	require.NoError(t, err)
	defer stdin.Close()
	require.NoError(t, cmd.Start())
	defer cmd.Process.Kill()
	pg, err := processgroup.Attach(cmd)
	require.NoError(t, err)
	defer pg.Close()
	job := &backgroundJob{processGroup: pg}
	job.status.Store(statusCompleted)
	tool := New(nil, &config.RuntimeConfig{})
	tool.handler.jobs.Store("completed", job)
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	require.NoError(t, tool.Stop(t.Context()))
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("job member survived shutdown")
	}
	require.NoError(t, tool.Stop(t.Context()))
}
