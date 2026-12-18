package gemini

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/chat"
)

// sseEvent is one Interactions server-sent event; its event_type doubles as
// the SSE event name.
type sseEvent map[string]any

func interactionCreated() sseEvent {
	return sseEvent{"event_type": "interaction.created", "interaction": map[string]any{"id": "interaction-1", "status": "in_progress"}}
}

func interactionCompleted(status string, usage map[string]any) sseEvent {
	interaction := map[string]any{"id": "interaction-1", "status": status}
	if usage != nil {
		interaction["usage"] = usage
	}
	return sseEvent{"event_type": "interaction.completed", "interaction": interaction}
}

func stepStart(index int, step map[string]any) sseEvent {
	return sseEvent{"event_type": "step.start", "index": index, "step": step}
}

func stepDelta(index int, delta map[string]any) sseEvent {
	return sseEvent{"event_type": "step.delta", "index": index, "delta": delta}
}

func stepStop(index int) sseEvent {
	return sseEvent{"event_type": "step.stop", "index": index}
}

// textResponseEvents is a complete streamed text answer.
func textResponseEvents(text string) []sseEvent {
	return []sseEvent{
		interactionCreated(),
		stepStart(0, map[string]any{"type": "model_output"}),
		stepDelta(0, map[string]any{"type": "text", "text": text}),
		stepStop(0),
		interactionCompleted("completed", map[string]any{"total_input_tokens": 1, "total_output_tokens": 1}),
	}
}

func formatSSE(events ...sseEvent) string {
	var out strings.Builder
	for _, event := range events {
		data, err := json.Marshal(event)
		if err != nil {
			panic(err)
		}
		fmt.Fprintf(&out, "event: %s\ndata: %s\n\n", event["event_type"], data)
	}
	out.WriteString("data: [DONE]\n\n")
	return out.String()
}

func writeInteractionEvents(w http.ResponseWriter, events ...sseEvent) {
	w.Header().Set("Content-Type", "text/event-stream")
	_, _ = io.WriteString(w, formatSSE(events...))
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	}
}

// writeGeminiSSEResponse writes a minimal valid streamed interaction.
func writeGeminiSSEResponse(w http.ResponseWriter) {
	writeInteractionEvents(w, textResponseEvents("hi")...)
}

// writeInteractionJSONResponse writes a completed non-streamed interaction.
func writeInteractionJSONResponse(w http.ResponseWriter, text string) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"id":     "interaction-1",
		"status": "completed",
		"steps": []any{map[string]any{
			"type":    "model_output",
			"content": []any{map[string]any{"type": "text", "text": text}},
		}},
	})
}

type capturedRequests struct {
	mu     sync.Mutex
	bodies [][]byte
}

func (c *capturedRequests) add(b []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.bodies = append(c.bodies, b)
}

func (c *capturedRequests) all() [][]byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.bodies)
}

// newBodyCapturingGeminiServer records every request body, then lets respond
// write the reply.
func newBodyCapturingGeminiServer(t *testing.T, respond func(w http.ResponseWriter)) (*httptest.Server, *capturedRequests) {
	t.Helper()
	captured := &capturedRequests{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		captured.add(body)
		respond(w)
	}))
	t.Cleanup(server.Close)
	return server, captured
}

// interactionRequest is the subset of a create-interaction body tests inspect.
type interactionRequest struct {
	Model             string           `json:"model"`
	Input             []map[string]any `json:"input"`
	SystemInstruction string           `json:"system_instruction"`
	Tools             []map[string]any `json:"tools"`
	ResponseFormat    []map[string]any `json:"response_format"`
	GenerationConfig  map[string]any   `json:"generation_config"`
	ServiceTier       string           `json:"service_tier"`
	Store             *bool            `json:"store"`
	Stream            *bool            `json:"stream"`
}

func decodeInteractionRequest(t *testing.T, body []byte) interactionRequest {
	t.Helper()
	var req interactionRequest
	require.NoError(t, json.Unmarshal(body, &req))
	return req
}

func responseFormatTypes(req interactionRequest) []string {
	var types []string
	for _, format := range req.ResponseFormat {
		types = append(types, format["type"].(string))
	}
	return types
}

func toolTypes(req interactionRequest) []string {
	var types []string
	for _, tool := range req.Tools {
		types = append(types, tool["type"].(string))
	}
	return types
}

// drainStream reads a stream to the end and returns every response.
func drainStream(t *testing.T, stream chat.MessageStream) []chat.MessageStreamResponse {
	t.Helper()
	defer stream.Close()
	var responses []chat.MessageStreamResponse
	for {
		resp, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			return responses
		}
		require.NoError(t, err)
		responses = append(responses, resp)
	}
}
