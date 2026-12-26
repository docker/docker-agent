package chat

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/tui/components/sidebar"
)

func TestStreamStateNestingAndLifecycle(t *testing.T) {
	t.Parallel()

	var started, cancelled int
	var finishedReasons []string
	s := streamState{
		lifecycle: runLifecycle{
			onStart:  func() { started++ },
			onCancel: func() { cancelled++ },
			onFinish: func(r string) { finishedReasons = append(finishedReasons, r) },
		},
	}

	assert.True(t, s.readyForNextTurn())
	s.beginRun()
	assert.Equal(t, 1, started)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s.armCancel(cancel)
	assert.False(t, s.readyForNextTurn())

	s.startStream("sess-1", "s-parent", "root")
	assert.Equal(t, 1, s.depth)
	assert.Equal(t, []string{"root"}, s.agentStack)

	s.startStream("sess-2", "s-child", "worker")
	assert.Equal(t, 2, s.depth)
	sender, label := s.pendingSpinnerContext()
	assert.Equal(t, "worker", sender)
	assert.Equal(t, "root → worker", label)

	// Child stop keeps parent active and does not fire onFinish.
	childStop := s.stopStream("sess-2", "s-child", "normal")
	require.True(t, childStop.handled)
	assert.True(t, childStop.stillNested)
	assert.Equal(t, 1, s.depth)
	assert.Equal(t, []string{"root"}, s.agentStack)
	assert.Empty(t, finishedReasons)

	// Duplicate child stop is ignored.
	dupStop := s.stopStream("sess-2", "s-child", "normal")
	assert.False(t, dupStop.handled)
	assert.Equal(t, 1, s.depth)

	// Parent stop cleans up and fires onFinish.
	parentStop := s.stopStream("sess-1", "s-parent", "normal")
	require.True(t, parentStop.handled)
	assert.False(t, parentStop.stillNested)
	assert.Zero(t, s.depth)
	assert.Empty(t, s.agentStack)
	assert.Nil(t, s.msgCancel)
	assert.Equal(t, []string{"normal"}, finishedReasons)
	require.NoError(t, ctx.Err())
	assert.Zero(t, cancelled)
}

func TestStreamStateCancelActiveVsDetached(t *testing.T) {
	t.Parallel()

	var cancelled int
	s := streamState{lifecycle: runLifecycle{onCancel: func() { cancelled++ }}}

	assert.False(t, s.cancelActive(), "no active cancel func")

	ctx1, cancel1 := context.WithCancel(t.Context())
	s.armCancel(cancel1)
	s.startStream("sess", "s1", "root")
	require.True(t, s.cancelActive())
	require.ErrorIs(t, ctx1.Err(), context.Canceled)
	assert.Equal(t, 1, cancelled)
	assert.True(t, s.cancelled)
	assert.True(t, s.routeCancelled())
	assert.Zero(t, s.depth)

	// Arming a replacement run clears routeCancelled even before StreamStarted.
	ctx2, cancel2 := context.WithCancel(t.Context())
	s.armCancel(cancel2)
	assert.False(t, s.routeCancelled())

	// Detached cancel cancels context without incrementing onCancel or setting cancelled.
	s.cancelled = false
	s.cancelDetached()
	require.ErrorIs(t, ctx2.Err(), context.Canceled)
	assert.Equal(t, 1, cancelled)
	assert.False(t, s.cancelled)
}

func TestStreamStateShellCommandsAndTurnTiming(t *testing.T) {
	t.Parallel()

	var s streamState
	s.trackShellCommand("cmd-1")
	assert.False(t, s.readyForNextTurn())
	assert.False(t, s.finishShellCommand("unknown"))
	assert.True(t, s.finishShellCommand("cmd-1"))
	assert.True(t, s.readyForNextTurn())

	assert.True(t, s.setWorking(true))
	assert.False(t, s.setWorking(true))
	s.workStartedAt = time.Now().Add(-2 * time.Second)
	// Pausing working for attention does not clear workStartedAt.
	assert.True(t, s.setWorking(false))
	changed, elapsed := s.finishTurn()
	assert.False(t, changed, "already paused")
	assert.GreaterOrEqual(t, elapsed, 2*time.Second)
}

func TestSidebarResizeState(t *testing.T) {
	t.Parallel()

	clamp := func(w, inner int) int { return min(max(w, sidebar.MinWidth), inner/2) }
	sl := sidebarLayout{
		mode:          sidebarVertical,
		sidebarOnLeft: false,
		innerWidth:    140,
		sidebarWidth:  35,
	}

	var r sidebarResize
	r.start(100, 35)
	assert.True(t, r.isDragging())
	assert.Zero(t, r.clippedColumns())

	// Movement smaller than dragThreshold does not move the divider.
	assert.False(t, r.dragMotion(98, sl, clamp))
	assert.Equal(t, 35, r.width)

	// Dragging left widens a right-docked sidebar.
	assert.True(t, r.dragMotion(90, sl, clamp))
	assert.Equal(t, 45, r.width)
	assert.Equal(t, 10, r.clippedColumns())

	// Dragging past minimum width collapses on release (width == 0).
	width, changed := r.finish(135, sl, clamp)
	assert.False(t, r.isDragging())
	assert.True(t, changed)
	assert.Zero(t, width)
}

func TestMediaTrackerDeduplicatesLegacyAndCurrentKeys(t *testing.T) {
	t.Parallel()

	var m mediaTracker
	part := chat.MessagePart{
		Type: chat.MessagePartTypeDocument,
		Document: &chat.Document{
			Name:     "plot.png",
			MimeType: "image/png",
			Source: chat.DocumentSource{
				ArtifactOwnerSessionID: "sess-1",
				ArtifactRoot:           chat.ArtifactRootWorkspace,
				ArtifactPath:           "plot.png",
			},
		},
	}

	media1, reqs1 := m.extractImageMedia("sess-1", "legacy:0", []chat.MessagePart{part})
	require.Len(t, media1, 1)
	require.Len(t, reqs1, 1)
	assert.NotZero(t, media1[0].ID)

	// Re-extracting the same artifact with an empty messageID reuses the ID and emits no duplicate request.
	media2, reqs2 := m.extractImageMedia("sess-1", "", []chat.MessagePart{part})
	require.Len(t, media2, 1)
	assert.Empty(t, reqs2)
	assert.Equal(t, media1[0].ID, media2[0].ID)
}
