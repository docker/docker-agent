package leantui

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/runtime/eventmerge"
)

func TestLeanSameSessionNestedStreamCompletesItsOwnReplies(t *testing.T) {
	t.Parallel()
	m := bareModel(40)
	assertStreaming := transformInputs(t, m)
	decode := func(eventType, payload string) runtime.Event {
		t.Helper()
		event, ok := runtime.NewEvent(eventType)
		require.True(t, ok)
		require.NoError(t, json.Unmarshal([]byte(payload), event))
		return event
	}
	deliver := func(eventType, payload string) {
		m.handleEvent(t.Context(), decode(eventType, payload))
	}
	deliverChunks := func(payloads ...string) {
		events := make([]runtime.Event, 0, len(payloads))
		for _, payload := range payloads {
			events = append(events, decode("agent_choice", payload))
		}
		for _, event := range eventmerge.Merge(events) {
			m.handleEvent(t.Context(), event)
		}
	}
	deliver("stream_started", `{"type":"stream_started","session_id":"shared","agent_name":"agent","stream_id":"parent"}`)
	deliver("agent_choice", `{"type":"agent_choice","session_id":"shared","agent_name":"agent","stream_id":"parent","message_id":"p","content":"parent reply"}`)
	deliver("stream_stopped", `{"type":"stream_stopped","session_id":"shared","agent_name":"agent","stream_id":"failed-child","reason":"error"}`)
	require.Equal(t, 1, m.streamDepth, "a child that failed before start cannot stop the parent")
	assertStreaming("parent reply", true, "child failed before starting")
	deliver("stream_started", `{"type":"stream_started","session_id":"shared","agent_name":"agent","stream_id":"child"}`)
	deliverChunks(
		`{"type":"agent_choice","session_id":"shared","agent_name":"agent","stream_id":"child","message_id":"c","content":"child "}`,
		`{"type":"agent_choice","session_id":"shared","agent_name":"agent","stream_id":"child","message_id":"c","content":"reply"}`,
	)
	assertStreaming("child reply", true, "before the child stops")
	deliver("stream_stopped", `{"type":"stream_stopped","session_id":"shared","agent_name":"agent","stream_id":"child","reason":"normal"}`)
	assertStreaming("child reply", false, "child stopped without a saved message")
	// A new render width requires a post-stop snapshot of the existing reply.
	const postStopWidth = 101
	assertStreaming("parent reply", true, "parent still running", postStopWidth)
	deliverChunks(
		`{"type":"agent_choice","session_id":"shared","agent_name":"agent","stream_id":"parent","message_id":"p2","content":"parent "}`,
		`{"type":"agent_choice","session_id":"shared","agent_name":"agent","stream_id":"parent","message_id":"p2","content":"continues"}`,
	)
	assertStreaming("parent continues", true, "parent can stream another reply", postStopWidth)
	deliver("stream_stopped", `{"type":"stream_stopped","session_id":"shared","agent_name":"agent","stream_id":"parent","reason":"normal"}`)
	assertStreaming("parent reply", false, "parent stopped without a saved message", postStopWidth)
	assertStreaming("parent continues", false, "parent's continued reply completes too", postStopWidth)
}
