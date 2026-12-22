package leantui

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/runtime"
)

func TestLeanSameSessionNestedStreamCompletesItsOwnReplies(t *testing.T) {
	t.Parallel()
	m := bareModel(40)
	assertStreaming := transformInputs(t, m)
	deliver := func(eventType, payload string) {
		t.Helper()
		event, ok := runtime.NewEvent(eventType)
		require.True(t, ok)
		require.NoError(t, json.Unmarshal([]byte(payload), event))
		m.handleEvent(t.Context(), event)
	}
	deliver("stream_started", `{"type":"stream_started","session_id":"shared","agent_name":"agent","stream_id":"parent"}`)
	deliver("agent_choice", `{"type":"agent_choice","session_id":"shared","agent_name":"agent","stream_id":"parent","message_id":"p","content":"parent reply"}`)
	deliver("stream_stopped", `{"type":"stream_stopped","session_id":"shared","agent_name":"agent","stream_id":"failed-child","reason":"error"}`)
	require.Equal(t, 1, m.streamDepth, "a child that failed before start cannot stop the parent")
	assertStreaming("parent reply", true, "child failed before starting")
	deliver("stream_started", `{"type":"stream_started","session_id":"shared","agent_name":"agent","stream_id":"child"}`)
	deliver("agent_choice", `{"type":"agent_choice","session_id":"shared","agent_name":"agent","stream_id":"child","message_id":"c","content":"child reply"}`)
	assertStreaming("child reply", true, "before the child stops")
	deliver("stream_stopped", `{"type":"stream_stopped","session_id":"shared","agent_name":"agent","stream_id":"child","reason":"normal"}`)
	assertStreaming("child reply", false, "child stopped without a saved message")
	assertStreaming("parent reply", true, "parent still running")
	deliver("stream_stopped", `{"type":"stream_stopped","session_id":"shared","agent_name":"agent","stream_id":"parent","reason":"normal"}`)
	assertStreaming("parent reply", false, "parent stopped without a saved message")
}
