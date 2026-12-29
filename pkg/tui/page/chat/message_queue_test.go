package chat

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	msgtypes "github.com/docker/docker-agent/pkg/tui/messages"
)

func TestMessageQueueEnqueueCapacityAndOrder(t *testing.T) {
	t.Parallel()

	var q messageQueue
	assert.Zero(t, q.len())

	for i := range maxQueuedMessages {
		n, ok := q.enqueue(msgtypes.SendMsg{Content: "msg"})
		require.True(t, ok)
		assert.Equal(t, i+1, n)
		assert.Equal(t, uint64(i+1), q.queued[i].order)
	}

	n, ok := q.enqueue(msgtypes.SendMsg{Content: "overflow"})
	assert.False(t, ok)
	assert.Equal(t, maxQueuedMessages, n)
	assert.Len(t, q.queued, maxQueuedMessages)
}

func TestMessageQueuePendingConsume(t *testing.T) {
	t.Parallel()

	var q messageQueue
	q.addPending(queuedMessage{id: "1", content: "first", runtimeContent: "first"})
	q.addPending(queuedMessage{id: "2", content: "second", runtimeContent: "second"})
	require.Len(t, q.pending, 2)
	assert.Equal(t, uint64(1), q.pending[0].order)
	assert.Equal(t, uint64(2), q.pending[1].order)

	assert.False(t, q.consumePending("unknown"))
	assert.Len(t, q.pending, 2)

	assert.True(t, q.consumePending("first\n"))
	require.Len(t, q.pending, 1)
	assert.Equal(t, "second", q.pending[0].content)

	assert.True(t, q.consumePending("second"))
	assert.Empty(t, q.pending)
}

func TestMessageQueueOrderedPendingInterleavesSources(t *testing.T) {
	t.Parallel()

	var q messageQueue
	assert.Nil(t, q.orderedPending())

	q.addPending(queuedMessage{id: "s1", content: "steer", runtimeContent: "steer"})
	q.deferStartup(msgtypes.StartupPromptsMsg{Prompts: []string{"startup-a", "startup-b"}}, false)
	_, ok := q.enqueue(msgtypes.SendMsg{Content: "local"})
	require.True(t, ok)

	ordered := q.orderedPending()
	require.Len(t, ordered, 4)
	assert.Equal(t, []string{"steer", "startup-a", "startup-b", "local"}, []string{
		ordered[0].content,
		ordered[1].content,
		ordered[2].content,
		ordered[3].content,
	})
}

func TestMessageQueueStartupLifecycleAndPopNext(t *testing.T) {
	t.Parallel()

	var q messageQueue
	prompts := msgtypes.StartupPromptsMsg{SessionID: "s1", Prompts: []string{"p1", "p2"}}

	// Deferring while ready and no earlier queued messages returns false (do not defer).
	assert.False(t, q.deferStartup(prompts, true))
	assert.False(t, q.hasStartupPending())
	q.finishStartup()

	// Enqueue local message first, then defer startup while ready: local has earlier order.
	_, ok := q.enqueue(msgtypes.SendMsg{Content: "before-startup"})
	require.True(t, ok)
	assert.True(t, q.deferStartup(prompts, true))
	assert.True(t, q.hasStartupPending())
	assert.Equal(t, 3, q.len())

	// Local message pops before startup because it was ordered earlier.
	startup, queued := q.popNext(true)
	assert.Nil(t, startup)
	require.NotNil(t, queued)
	assert.Equal(t, "before-startup", queued.content)

	// Startup waits when not ready for next turn.
	startup, queued = q.popNext(false)
	assert.Nil(t, startup)
	assert.Nil(t, queued)

	// Startup dispatches once ready, blocking further pops until released/finished.
	startup, queued = q.popNext(true)
	assert.Nil(t, queued)
	require.NotNil(t, startup)
	assert.Equal(t, prompts, *startup)
	assert.True(t, q.startupDispatching)

	_, ok = q.enqueue(msgtypes.SendMsg{Content: "after-startup"})
	require.True(t, ok)
	startup, queued = q.popNext(true)
	assert.Nil(t, startup)
	assert.Nil(t, queued)

	// Finishing startup clears startup state and lets the next queued item pop.
	q.finishStartup()
	assert.False(t, q.hasStartupPending())
	startup, queued = q.popNext(true)
	assert.Nil(t, startup)
	require.NotNil(t, queued)
	assert.Equal(t, "after-startup", queued.content)
	assert.Zero(t, q.len())
}

func TestMessageQueueResetStartupCancelledFlag(t *testing.T) {
	t.Parallel()

	var q messageQueue
	_, _ = q.enqueue(msgtypes.SendMsg{Content: "local"})
	q.reset()
	assert.False(t, q.startupCancelled, "reset without startup order must not mark startup cancelled")
	assert.Zero(t, q.len())

	q.reserveStartup(msgtypes.StartupPromptsMsg{Prompts: []string{"p1"}})
	assert.True(t, q.hasStartupPending())
	q.reset()
	assert.True(t, q.startupCancelled, "reset with active startup order must mark startup cancelled")
	assert.False(t, q.hasStartupPending())
	assert.Zero(t, q.startupOrder)
}

func TestMessageQueuePreviews(t *testing.T) {
	t.Parallel()

	var q messageQueue
	_, _ = q.enqueue(msgtypes.SendMsg{Content: "  first line\nsecond line  "})
	q.deferStartup(msgtypes.StartupPromptsMsg{Prompts: []string{"p1", "p2"}}, false)
	_, _ = q.enqueue(msgtypes.SendMsg{Content: "third\r\nignored"})

	assert.Equal(t, []string{
		"first line",
		"2 startup prompt(s)",
		"third",
	}, q.previews())
}
