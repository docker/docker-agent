package tui

import (
	"testing"
	"testing/synctest"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// startTestProgram runs a bubbletea program around root in the background and
// guarantees teardown even when an assertion aborts the test: Quit, wait for
// Run to return, then stop the animation runtime. Without this a failed
// require leaks a live render loop whose View() keeps reading the styles
// package globals while later tests call styles.ApplyTheme, which the race
// detector reports against unrelated tests.
func startTestProgram(t *testing.T, root *appModel, model tea.Model, opts ...tea.ProgramOption) *tea.Program {
	t.Helper()
	defaults := []tea.ProgramOption{tea.WithInput(nil), tea.WithoutSignalHandler(), tea.WithWindowSize(120, 40)}
	program := tea.NewProgram(model, append(defaults, opts...)...)
	done := make(chan error, 1)
	go func() { _, err := program.Run(); done <- err }()
	t.Cleanup(func() {
		program.Quit()
		select {
		case err := <-done:
			assert.NoError(t, err, "program run")
		case <-time.After(10 * time.Second):
			program.Kill()
			t.Error("program did not exit within 10s of Quit")
		}
		root.ar.Stop()
	})
	return program
}

func TestStreamingMotionModelReadyAfterStartupResizeFrame(t *testing.T) {
	t.Parallel()
	root, _, _ := frozenClockRoot(t, 120, 40)
	model := &streamingMotionModel{root: root, ready: make(chan struct{})}
	isReady := func() bool {
		select {
		case <-model.ready:
			return true
		default:
			return false
		}
	}

	_ = model.View()
	require.False(t, isReady(), "the initial view precedes the asynchronous startup resize")
	_, _ = model.Update(struct{}{})
	_ = model.View()
	require.False(t, isReady(), "unrelated messages must not signal readiness")

	_, _ = model.Update(tea.WindowSizeMsg{Width: 120, Height: 40})
	require.False(t, isReady(), "the resized frame must be rendered before signaling readiness")
	_ = model.View()
	require.True(t, isReady())

	_, _ = model.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	_ = model.View()
	require.True(t, isReady(), "later resizes must not close the channel again")
}

// startStreamingMotionProgram is startTestProgram for a streamingMotionModel;
// it additionally blocks until the first frame following the startup size message.
func startStreamingMotionProgram(t *testing.T, model *streamingMotionModel, opts ...tea.ProgramOption) *tea.Program {
	t.Helper()
	program := startTestProgram(t, model.root, model, opts...)
	<-model.ready
	return program
}

// startSynctestStreamingMotionProgram is startStreamingMotionProgram for tests
// running inside synctest.Test. Bubble Tea intentionally lets in-flight
// tea.Tick commands outlive Program.Quit; advancing the fake clock on cleanup
// lets those goroutines finish before the bubble exits.
func startSynctestStreamingMotionProgram(t *testing.T, model *streamingMotionModel, opts ...tea.ProgramOption) *tea.Program {
	t.Helper()
	t.Cleanup(func() {
		time.Sleep(time.Minute) //nolint:forbidigo // synctest fake clock: drain in-flight Bubble Tea ticks
		synctest.Wait()
	})
	return startStreamingMotionProgram(t, model, opts...)
}

// flushSynctestRenderer acks all messages sent so far and advances the bubble's
// fake clock past Bubble Tea's ~16.7ms (60fps) renderer tick so any pending
// view diff flushes to the output writer mid-burst.
func flushSynctestRenderer(t *testing.T, program *tea.Program) {
	t.Helper()
	programAck(t, program)
	time.Sleep(20 * time.Millisecond) //nolint:forbidigo // synctest fake clock: trigger a 60fps Bubble Tea renderer flush
	synctest.Wait()
}
