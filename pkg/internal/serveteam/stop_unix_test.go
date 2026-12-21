//go:build unix

package serveteam

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/docker/docker-agent/pkg/tools"
	"github.com/docker/docker-agent/pkg/tools/builtin/backgroundjobs"
)

func TestStopReapsJobsAcrossAgents(t *testing.T) {
	t.Setenv("SHELL", "/bin/sh")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	loaded := loadBackgroundTeam(t, ctx)
	var pids []int
	for _, name := range []string{"root", "helper"} {
		a, err := loaded.Team.Agent(name)
		require.NoError(t, err)
		available, err := a.Tools(ctx)
		require.NoError(t, err)
		idx := slices.IndexFunc(available, func(tool tools.Tool) bool { return tool.Name == backgroundjobs.ToolNameRunBackgroundJob })
		require.GreaterOrEqual(t, idx, 0)
		pids = append(pids, startJob(t, ctx, available[idx]))
	}
	require.NotEqual(t, pids[0], pids[1])

	cancel()
	for _, pid := range pids {
		require.NoError(t, unix.Kill(pid, 0))
	}
	loaded.Stop(ctx)
	for _, pid := range pids {
		require.ErrorIs(t, unix.Kill(pid, 0), unix.ESRCH)
	}
}

func startJob(t *testing.T, ctx context.Context, tool tools.Tool) int {
	t.Helper()
	dir := t.TempDir()
	// exec keeps the recorded PID when the shell becomes the sleeper.
	args, err := json.Marshal(backgroundjobs.RunBackgroundJobArgs{Cmd: "echo $$ > pid; exec sleep 45", Cwd: dir})
	require.NoError(t, err)
	call := tools.ToolCall{Function: tools.FunctionCall{Name: tool.Name, Arguments: string(args)}}
	result, err := tool.Handler(ctx, call, tools.NopRuntime{})
	require.NoError(t, err)
	require.False(t, result.IsError, result.Output)

	var pid int
	require.Eventually(t, func() bool {
		data, err := os.ReadFile(filepath.Join(dir, "pid"))
		if err != nil {
			return false
		}
		pid, err = strconv.Atoi(strings.TrimSpace(string(data)))
		return err == nil && pid > 0
	}, 5*time.Second, 10*time.Millisecond)
	return pid
}
