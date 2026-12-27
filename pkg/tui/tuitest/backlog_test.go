package tuitest

import (
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type backlogMsg int

type backlogModel struct {
	remaining backlogMsg
	draws     int
	drawTime  time.Duration
}

func (m *backlogModel) Init() tea.Cmd { return nil }

func (m *backlogModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	if remaining, ok := msg.(backlogMsg); ok {
		m.remaining = remaining
		if remaining > 0 {
			return m, func() tea.Msg { return remaining - 1 }
		}
	}
	return m, nil
}

func (m *backlogModel) View() tea.View {
	m.draws++
	if m.drawTime > 0 {
		time.Sleep(m.drawTime) //nolint:forbidigo // Simulate a slow draw in the real Bubble Tea loop.
	}
	if m.remaining == 0 {
		return tea.NewView("final answer")
	}
	return tea.NewView("working")
}

func TestCaptureModel_RendersOnlyOnRequest(t *testing.T) {
	inner := &backlogModel{}
	capture := &captureModel{inner: inner, frames: &frameStore{}}
	capture.Init()
	for i := range 100 {
		capture.Update(backlogMsg(99 - i))
		capture.View()
	}
	require.Zero(t, inner.draws)

	done := make(chan struct{})
	capture.Update(syncMsg{done: done})
	assert.Equal(t, 1, inner.draws)
	assert.Equal(t, "final answer", capture.frames.latest())
	select {
	case <-done:
	default:
		t.Fatal("capture did not acknowledge the frame request")
	}
}

func TestDriver_SlowRenderingDoesNotDelayQueuedMessages(t *testing.T) {
	origLive, origDump := *liveFrames, *dumpFrames
	*liveFrames, *dumpFrames = false, false
	t.Cleanup(func() { *liveFrames, *dumpFrames = origLive, origDump })

	// Drawing even once per update would take over four seconds for this burst.
	model := &backlogModel{remaining: 200, drawTime: 20 * time.Millisecond}
	d := New(t, model, 80, 24, WithTimeout(3*time.Second))
	d.Send(backlogMsg(200)).WaitFor(Contains("final answer"))
}
