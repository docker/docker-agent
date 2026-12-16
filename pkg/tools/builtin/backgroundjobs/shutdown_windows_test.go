package backgroundjobs

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows"

	"github.com/docker/docker-agent/pkg/testutil"
	"github.com/docker/docker-agent/pkg/tools"
)

func completedWindowsJob(t *testing.T) (*ToolSet, *backgroundJob, windows.Handle) {
	t.Helper()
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

	return tool, job, testutil.LiveWindowsChild(t, tool.handler.workingDir)
}

func TestExplicitStopClosesCompletedWindowsJob(t *testing.T) {
	t.Parallel()
	tool, job, child := completedWindowsJob(t)
	args := StopBackgroundJobArgs{JobID: job.id}
	result, err := tool.handler.StopBackgroundJob(t.Context(), args)
	require.NoError(t, err)
	require.False(t, result.IsError, result.Output)
	state, err := windows.WaitForSingleObject(child, 5000)
	require.NoError(t, err)
	require.Equal(t, uint32(windows.WAIT_OBJECT_0), state, "child survived explicit stop")
	require.Equal(t, statusCompleted, job.status.Load())

	result, err = tool.handler.StopBackgroundJob(t.Context(), args)
	require.NoError(t, err)
	require.True(t, result.IsError)
	require.Contains(t, result.Output, "not running")
}

func TestShutdownClosesCompletedWindowsJob(t *testing.T) {
	t.Parallel()
	tool, _, child := completedWindowsJob(t)
	require.NoError(t, tool.Stop(t.Context()))
	state, err := windows.WaitForSingleObject(child, 5000)
	require.NoError(t, err)
	require.Equal(t, uint32(windows.WAIT_OBJECT_0), state, "child survived shutdown")
	require.NoError(t, tool.Stop(t.Context()))
}
