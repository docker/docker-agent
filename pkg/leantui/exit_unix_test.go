//go:build !windows

package leantui

import (
	"context"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/creack/pty"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/app"
	"github.com/docker/docker-agent/pkg/history"
	"github.com/docker/docker-agent/pkg/session"
)

func runWithPTY(t *testing.T, ctx context.Context, act func(in *os.File, firstOutput <-chan struct{})) (int32, error) {
	t.Helper()

	inMaster, inTTY, err := pty.Open()
	require.NoError(t, err)
	t.Cleanup(func() { _ = inMaster.Close(); _ = inTTY.Close() })

	outMaster, outTTY, err := pty.Open()
	require.NoError(t, err)
	t.Cleanup(func() { _ = outMaster.Close(); _ = outTTY.Close() })
	require.NoError(t, pty.Setsize(outMaster, &pty.Winsize{Cols: 80, Rows: 24}))

	oldStdin, oldStdout := os.Stdin, os.Stdout
	os.Stdin, os.Stdout = inTTY, outTTY
	t.Cleanup(func() { os.Stdin, os.Stdout = oldStdin, oldStdout })

	firstOutput := make(chan struct{})
	drainDone := make(chan struct{})
	go func() {
		defer close(drainDone)
		buf := make([]byte, 4096)
		signaled := false
		for {
			n, readErr := outMaster.Read(buf)
			if n > 0 && !signaled {
				signaled = true
				close(firstOutput)
			}
			if readErr != nil {
				return
			}
		}
	}()

	h, err := history.New(t.TempDir())
	require.NoError(t, err)
	var exited atomic.Int32

	runErr := make(chan error, 1)
	go func() {
		runErr <- Run(ctx, Config{
			App:        app.New(ctx, &cycleThinkingRuntime{}, session.New()),
			WorkingDir: t.TempDir(),
			History:    h,
			OnExit:     func() { exited.Add(1) },
		})
	}()

	act(inMaster, firstOutput)

	select {
	case err = <-runErr:
	case <-time.After(5 * time.Second):
		t.Fatal("leantui.Run did not exit in time")
	}
	// Close the slave side first so the master Read unblocks cleanly on macOS.
	_ = outTTY.Close()
	_ = outMaster.Close()
	<-drainDone
	return exited.Load(), err
}

func TestRun_OnExitOnlyOnIntentionalQuit(t *testing.T) {
	t.Run("slash exit calls OnExit", func(t *testing.T) {
		exited, err := runWithPTY(t, t.Context(), func(in *os.File, firstOutput <-chan struct{}) {
			select {
			case <-firstOutput:
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for initial lean TUI output")
			}
			_, writeErr := in.Write([]byte("/exit\r"))
			require.NoError(t, writeErr)
		})
		require.NoError(t, err)
		assert.Equal(t, int32(1), exited)
	})

	t.Run("context cancel skips OnExit", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		exited, err := runWithPTY(t, ctx, func(_ *os.File, firstOutput <-chan struct{}) {
			select {
			case <-firstOutput:
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for initial lean TUI output")
			}
			cancel()
		})
		require.NoError(t, err)
		assert.Zero(t, exited)
	})
}
