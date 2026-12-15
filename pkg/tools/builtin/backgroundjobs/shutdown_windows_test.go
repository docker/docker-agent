package backgroundjobs

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows"

	"github.com/docker/docker-agent/pkg/testutil"
	"github.com/docker/docker-agent/pkg/tools"
)

func TestShutdownClosesCompletedWindowsJob(t *testing.T) {
	t.Parallel()
	tool := newTestTool(t)
	t.Cleanup(func() { _ = tool.Stop(t.Context()) })
	result, err := tool.handler.RunBackgroundJob(t.Context(), RunBackgroundJobArgs{Cmd: testutil.StartWindowsChild}, tools.NopRuntime{})
	require.NoError(t, err)
	require.False(t, result.IsError, result.Output)
	var job *backgroundJob
	tool.handler.jobs.Range(func(_ string, candidate *backgroundJob) bool {
		job = candidate
		return false
	})
	require.NotNil(t, job)
	require.True(t, waitForJob(job.done, 20*time.Second))
	require.Equal(t, statusCompleted, job.status.Load(), job.output.String())

	child := testutil.LiveWindowsChild(t, tool.handler.workingDir)
	require.NoError(t, tool.Stop(t.Context()))
	state, err := windows.WaitForSingleObject(child, 5000)
	require.NoError(t, err)
	require.Equal(t, uint32(windows.WAIT_OBJECT_0), state, "child survived shutdown")
	require.NoError(t, tool.Stop(t.Context()))
}
