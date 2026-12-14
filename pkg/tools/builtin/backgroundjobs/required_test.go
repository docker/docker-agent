package backgroundjobs

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/tools"
)

type requiredRuntime struct {
	tools.NopRuntime

	work []tools.RequiredWork
}

func (r *requiredRuntime) Supports(capability tools.Capability) bool {
	return capability == tools.CapabilityRequiredWork
}

func (r *requiredRuntime) RegisterRequiredWork(_ context.Context, work tools.RequiredWork) error {
	r.work = append(r.work, work)
	return nil
}

func TestRequiredBackgroundJob(t *testing.T) {
	tool := newTestTool(t)
	require.NoError(t, tool.Start(t.Context()))
	t.Cleanup(func() { require.NoError(t, tool.Stop(t.Context())) })
	rt := &requiredRuntime{}
	result, err := tool.handler.RunBackgroundJob(t.Context(), RunBackgroundJobArgs{Cmd: "echo complete", Required: true, CompletionTimeout: 30}, rt)
	require.NoError(t, err)
	require.False(t, result.IsError, result.Output)
	require.Len(t, rt.work, 1)
	assert.WithinDuration(t, time.Now().Add(30*time.Second), rt.work[0].Deadline, time.Second)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	output, err := rt.work[0].Wait(ctx)
	require.NoError(t, err)
	assert.Contains(t, output, "Exit Code: 0")
	assert.Contains(t, output, "complete")
}

func TestRequiredBackgroundJobFailureAndCancellation(t *testing.T) {
	tool := newTestTool(t)
	require.NoError(t, tool.Start(t.Context()))
	t.Cleanup(func() { require.NoError(t, tool.Stop(t.Context())) })
	rt := &requiredRuntime{}
	result, err := tool.handler.RunBackgroundJob(t.Context(), RunBackgroundJobArgs{Cmd: "exit 7", Required: true}, rt)
	require.NoError(t, err)
	require.False(t, result.IsError, result.Output)
	require.Len(t, rt.work, 1)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = rt.work[0].Wait(ctx)
	// The process may have exited before the canceled wait starts.
	if err != nil {
		require.ErrorIs(t, err, context.Canceled)
	}
	ctx, cancel = context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	output, err := rt.work[0].Wait(ctx)
	require.NoError(t, err)
	assert.Contains(t, output, "Status: failed")
	assert.Contains(t, output, "Exit Code: 7")
}

func TestRequiredBackgroundJobRejectsUnsupportedHostBeforeSpawn(t *testing.T) {
	tool := newTestTool(t)
	result, err := tool.handler.RunBackgroundJob(t.Context(), RunBackgroundJobArgs{Cmd: "echo must-not-run", Required: true}, tools.NopRuntime{})
	require.NoError(t, err)
	assert.True(t, result.IsError)
	assert.Zero(t, tool.handler.jobs.Length())
}

func TestRequiredBackgroundJobArguments(t *testing.T) {
	for _, recall := range []bool{false, true} {
		data := []byte(`{"cmd":"echo test","required":true,"completion_timeout":42,"recall":true}`)
		if recall {
			var args RunBackgroundJobRecallArgs
			require.NoError(t, json.Unmarshal(data, &args))
			assert.True(t, args.Required)
			assert.Equal(t, 42, args.CompletionTimeout)
		} else {
			var args RunBackgroundJobArgs
			require.NoError(t, json.Unmarshal(data, &args))
			assert.True(t, args.Required)
			assert.Equal(t, 42, args.CompletionTimeout)
		}
	}
	tool := newTestTool(t)
	result, err := tool.handler.RunBackgroundJob(t.Context(), RunBackgroundJobArgs{Cmd: "echo test", CompletionTimeout: 1}, &requiredRuntime{})
	require.NoError(t, err)
	assert.True(t, result.IsError)
	assert.Zero(t, tool.handler.jobs.Length())
}
