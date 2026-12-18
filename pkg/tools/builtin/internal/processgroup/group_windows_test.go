package processgroup

import (
	"bytes"
	"context"
	"io"
	"os/exec"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows"
)

func TestReleaseKeepsWindowsJobMemberAlive(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "cmd.exe", "/d", "/q")
	var out bytes.Buffer
	cmd.Stdout = &out
	stdin, err := cmd.StdinPipe()
	require.NoError(t, err)
	defer stdin.Close()
	require.NoError(t, cmd.Start())
	pg, err := Attach(cmd)
	require.NoError(t, err)
	pg.Release()
	_, writeErr := io.WriteString(stdin, "echo survived\r\nexit /b 0\r\n")
	waitErr := cmd.Wait()
	require.NoError(t, writeErr)
	require.NoError(t, waitErr)
	require.Contains(t, out.String(), "survived")
}

func TestRepeatedCleanupPreservesRecycledWindowsHandle(t *testing.T) {
	// Terminate also calls Kill. Use a reaped child so only the job handle is live.
	cmd := exec.CommandContext(t.Context(), "cmd.exe", "/d", "/c", "exit /b 0")
	require.NoError(t, cmd.Run())
	for _, first := range []string{"release", "close", "terminate"} {
		t.Run(first, func(t *testing.T) {
			handle, err := windows.CreateJobObject(nil, nil)
			require.NoError(t, err)
			pg := &Group{jobHandle: handle}
			switch first {
			case "release":
				pg.Release()
			case "close":
				pg.Close()
			case "terminate":
				_ = Terminate(cmd.Process, pg, true)
			}
			for range 4096 {
				// Retain events to encourage reuse of the closed handle's slot.
				event, err := windows.CreateEvent(nil, 0, 0, nil)
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, windows.CloseHandle(event)) })
				if event != handle {
					continue
				}
				pg.Release()
				require.NoError(t, windows.SetEvent(event))
				pg.Close()
				require.NoError(t, windows.SetEvent(event))
				_ = Terminate(cmd.Process, pg, true)
				require.NoError(t, windows.SetEvent(event))
				return
			}
			t.Skip("Windows did not reuse the job handle after 4096 event allocations")
		})
	}
}
