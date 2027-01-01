// Package contracttest provides a reusable streaming contract test suite for
// model provider stream adapters. Only tests import it.
package contracttest

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/modelerrors"
)

// Canonical fixture values shared across all provider contract harnesses.
const (
	ExpectedText       = "Hello, world!"
	ExpectedToolName   = "get_weather"
	ExpectedToolArgs   = `{"city":"Paris"}`
	ExpectedRetryAfter = 7 * time.Second
)

const maxStreamChunks = 1000

// StreamHarness constructs local, hermetic streams for each contract scenario
// of a provider's chat.MessageStream adapter.
type StreamHarness struct {
	// TextStream builds a hermetic stream that emits ExpectedText across 2+
	// chunks with usage metadata when trackUsage is true, ending in
	// chat.FinishReasonStop.
	TextStream func(t *testing.T, trackUsage bool) chat.MessageStream

	// ToolCallStream builds a hermetic stream that emits one tool call
	// (ExpectedToolName, ExpectedToolArgs across deltas), ending in
	// chat.FinishReasonToolCalls.
	ToolCallStream func(t *testing.T, trackUsage bool) chat.MessageStream

	// LengthStream builds a hermetic stream ending in chat.FinishReasonLength.
	// When withToolCall is true, a tool call is streamed before the length stop.
	LengthStream func(t *testing.T, withToolCall bool) chat.MessageStream

	// RefusalStream builds a hermetic stream ending in chat.FinishReasonRefusal.
	// When withToolCall is true, a tool call is streamed before the refusal stop.
	// May be nil only when RefusalSkipReason is non-empty.
	RefusalStream     func(t *testing.T, withToolCall bool) chat.MessageStream
	RefusalSkipReason string

	// RateLimitStream builds a stream whose Recv returns a wrapped HTTP 429
	// carrying retryAfter in Retry-After (unless SkipRetryAfterReason is set).
	RateLimitStream      func(t *testing.T, retryAfter time.Duration) chat.MessageStream
	SkipRetryAfterReason string

	// InBandTransientErrorStream builds a stream that emits at least one output
	// chunk and then delivers a mid-stream transient/overloaded error (e.g.
	// 503/529) wrapped as *modelerrors.StatusError.
	InBandTransientErrorStream func(t *testing.T) chat.MessageStream
}

// RunStreamContract runs the shared streaming contract test suite against a
// provider adapter harness.
func RunStreamContract(t *testing.T, h StreamHarness) {
	t.Helper()

	t.Run("text_completion", func(t *testing.T) {
		t.Parallel()
		requireFactory(t, "TextStream", h.TextStream != nil)

		stream := h.TextStream(t, true)
		t.Cleanup(stream.Close)

		chunks, err := drainStream(t, stream)
		if err != nil {
			t.Fatalf("unexpected error draining text stream: %v", err)
		}

		reason, stopIdx := firstRuntimeStoppingReason(chunks)
		if reason != chat.FinishReasonStop {
			t.Fatalf("first runtime-stopping finish reason = %q, want %q", reason, chat.FinishReasonStop)
		}

		var text strings.Builder
		for _, chunk := range chunks[:stopIdx+1] {
			if len(chunk.Choices) > 0 {
				text.WriteString(chunk.Choices[0].Delta.Content)
			}
		}
		if got := text.String(); got != ExpectedText {
			t.Fatalf("text before stop = %q, want %q", got, ExpectedText)
		}
		if !hasNonZeroUsageThrough(chunks, stopIdx) {
			t.Fatal("expected non-zero usage at or before FinishReasonStop")
		}
		assertPostEOF(t, stream)
	})

	t.Run("tool_call_completion", func(t *testing.T) {
		t.Parallel()
		requireFactory(t, "ToolCallStream", h.ToolCallStream != nil)

		stream := h.ToolCallStream(t, true)
		t.Cleanup(stream.Close)

		chunks, err := drainStream(t, stream)
		if err != nil {
			t.Fatalf("unexpected error draining tool call stream: %v", err)
		}

		calls := mergeToolCalls(chunks)
		if len(calls) != 1 {
			t.Fatalf("got %d tool calls, want 1: %+v", len(calls), calls)
		}
		if calls[0].id == "" {
			t.Fatal("tool call ID must be non-empty")
		}
		if calls[0].name != ExpectedToolName {
			t.Fatalf("tool call name = %q, want %q", calls[0].name, ExpectedToolName)
		}
		assertJSONEqual(t, ExpectedToolArgs, calls[0].arguments)

		if r, idx := firstRuntimeStoppingReason(chunks); idx >= 0 {
			t.Fatalf("unexpected runtime-stopping finish reason %q at chunk %d in tool call stream", r, idx)
		}
		if got := finalFinishReason(chunks); got != chat.FinishReasonToolCalls {
			t.Fatalf("finish reason = %q, want %q", got, chat.FinishReasonToolCalls)
		}
		if !hasNonZeroUsageThrough(chunks, len(chunks)-1) {
			t.Fatal("expected non-zero usage in tool call stream when trackUsage is true")
		}
		assertPostEOF(t, stream)
	})

	t.Run("length_precedence", func(t *testing.T) {
		t.Parallel()
		requireFactory(t, "LengthStream", h.LengthStream != nil)

		for _, tc := range []struct {
			name         string
			withToolCall bool
		}{
			{name: "plain", withToolCall: false},
			{name: "after_tool_call", withToolCall: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				stream := h.LengthStream(t, tc.withToolCall)
				t.Cleanup(stream.Close)

				chunks, err := drainStream(t, stream)
				if err != nil {
					t.Fatalf("unexpected error draining length stream: %v", err)
				}
				reason, stopIdx := firstRuntimeStoppingReason(chunks)
				if reason != chat.FinishReasonLength {
					t.Fatalf("first runtime-stopping finish reason = %q, want %q", reason, chat.FinishReasonLength)
				}
				if !hasNonZeroUsageThrough(chunks, stopIdx) {
					t.Fatal("expected non-zero usage at or before FinishReasonLength")
				}
				assertPostEOF(t, stream)
			})
		}
	})

	t.Run("refusal_precedence", func(t *testing.T) {
		t.Parallel()
		if h.RefusalStream == nil {
			if h.RefusalSkipReason == "" {
				t.Fatal("RefusalStream is nil without RefusalSkipReason")
			}
			t.Skip(h.RefusalSkipReason)
		}

		for _, tc := range []struct {
			name         string
			withToolCall bool
		}{
			{name: "plain", withToolCall: false},
			{name: "after_tool_call", withToolCall: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				stream := h.RefusalStream(t, tc.withToolCall)
				t.Cleanup(stream.Close)

				chunks, err := drainStream(t, stream)
				if err != nil {
					t.Fatalf("unexpected error draining refusal stream: %v", err)
				}
				reason, stopIdx := firstRuntimeStoppingReason(chunks)
				if reason != chat.FinishReasonRefusal {
					t.Fatalf("first runtime-stopping finish reason = %q, want %q", reason, chat.FinishReasonRefusal)
				}
				if !hasNonZeroUsageThrough(chunks, stopIdx) {
					t.Fatal("expected non-zero usage at or before FinishReasonRefusal")
				}
				assertPostEOF(t, stream)
			})
		}
	})

	t.Run("usage_tracking_toggle", func(t *testing.T) {
		t.Parallel()
		requireFactory(t, "TextStream", h.TextStream != nil)

		t.Run("enabled", func(t *testing.T) {
			t.Parallel()
			stream := h.TextStream(t, true)
			t.Cleanup(stream.Close)

			chunks, err := drainStream(t, stream)
			if err != nil {
				t.Fatalf("unexpected error draining stream: %v", err)
			}
			reason, stopIdx := firstRuntimeStoppingReason(chunks)
			if reason != chat.FinishReasonStop {
				t.Fatalf("first runtime-stopping finish reason = %q, want %q", reason, chat.FinishReasonStop)
			}
			if !hasNonZeroUsageThrough(chunks, stopIdx) {
				t.Fatal("expected non-zero usage at or before FinishReasonStop when trackUsage is true")
			}
		})

		t.Run("disabled", func(t *testing.T) {
			t.Parallel()
			stream := h.TextStream(t, false)
			t.Cleanup(stream.Close)

			chunks, err := drainStream(t, stream)
			if err != nil {
				t.Fatalf("unexpected error draining stream: %v", err)
			}
			for i, chunk := range chunks {
				if chunk.Usage != nil {
					t.Fatalf("chunk %d reported Usage %+v when trackUsage is false", i, chunk.Usage)
				}
				if chunk.StartUsage != nil {
					t.Fatalf("chunk %d reported StartUsage %+v when trackUsage is false", i, chunk.StartUsage)
				}
			}
		})
	})

	t.Run("close_idempotent_and_post_close_recv", func(t *testing.T) {
		t.Parallel()
		requireFactory(t, "TextStream", h.TextStream != nil)

		for _, tc := range []struct {
			name          string
			recvBeforeEnd bool
		}{
			{name: "before_recv", recvBeforeEnd: false},
			{name: "after_first_recv", recvBeforeEnd: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				stream := h.TextStream(t, true)
				t.Cleanup(stream.Close)

				if tc.recvBeforeEnd {
					if _, err := stream.Recv(); err != nil {
						t.Fatalf("first Recv failed: %v", err)
					}
				}

				stream.Close()
				stream.Close()
				stream.Close()

				assertPostCloseEOF(t, stream)
			})
		}

		t.Run("before_pending_error", func(t *testing.T) {
			t.Parallel()
			requireFactory(t, "InBandTransientErrorStream", h.InBandTransientErrorStream != nil)

			probe := h.InBandTransientErrorStream(t)
			t.Cleanup(probe.Close)
			preErrorChunks, err := drainStream(t, probe)
			if err == nil {
				t.Fatal("expected error from in-band transient error stream, got nil")
			}
			if len(preErrorChunks) == 0 {
				t.Fatal("expected at least one chunk before in-band transient error")
			}

			stream := h.InBandTransientErrorStream(t)
			t.Cleanup(stream.Close)
			for i := range preErrorChunks {
				if _, err := stream.Recv(); err != nil {
					t.Fatalf("Recv %d/%d before pending error failed: %v", i+1, len(preErrorChunks), err)
				}
			}

			stream.Close()
			stream.Close()
			stream.Close()

			assertPostCloseEOF(t, stream)
		})
	})

	t.Run("rate_limit_error_wrapping", func(t *testing.T) {
		t.Parallel()
		requireFactory(t, "RateLimitStream", h.RateLimitStream != nil)

		stream := h.RateLimitStream(t, ExpectedRetryAfter)
		t.Cleanup(stream.Close)

		_, err := drainStream(t, stream)
		if err == nil {
			t.Fatal("expected error from rate limit stream, got nil")
		}

		statusErr, ok := errors.AsType[*modelerrors.StatusError](err)
		if !ok {
			t.Fatalf("error %T (%v) does not wrap *modelerrors.StatusError", err, err)
		}
		if statusErr.StatusCode != http.StatusTooManyRequests {
			t.Fatalf("StatusCode = %d, want %d", statusErr.StatusCode, http.StatusTooManyRequests)
		}

		retryable, rateLimited, gotRetryAfter := modelerrors.ClassifyModelError(err)
		if retryable {
			t.Fatalf("ClassifyModelError(%v) returned retryable=true, want false", err)
		}
		if !rateLimited {
			t.Fatalf("ClassifyModelError(%v) returned rateLimited=false, want true", err)
		}

		if h.SkipRetryAfterReason == "" {
			if statusErr.RetryAfter != ExpectedRetryAfter {
				t.Fatalf("StatusError.RetryAfter = %v, want %v", statusErr.RetryAfter, ExpectedRetryAfter)
			}
			if gotRetryAfter != ExpectedRetryAfter {
				t.Fatalf("ClassifyModelError retryAfter = %v, want %v", gotRetryAfter, ExpectedRetryAfter)
			}
		}
	})

	t.Run("in_band_transient_error_wrapping", func(t *testing.T) {
		t.Parallel()
		requireFactory(t, "InBandTransientErrorStream", h.InBandTransientErrorStream != nil)

		stream := h.InBandTransientErrorStream(t)
		t.Cleanup(stream.Close)

		chunks, err := drainStream(t, stream)
		if err == nil {
			t.Fatal("expected error from in-band transient error stream, got nil")
		}
		if !hasOutputContent(chunks) {
			t.Fatal("expected at least one output chunk before in-band transient error")
		}

		statusErr, ok := errors.AsType[*modelerrors.StatusError](err)
		if !ok {
			t.Fatalf("error %T (%v) does not wrap *modelerrors.StatusError", err, err)
		}
		if statusErr.StatusCode < http.StatusInternalServerError && statusErr.StatusCode != http.StatusTooManyRequests {
			t.Fatalf("StatusCode = %d, want >= 500 or 429", statusErr.StatusCode)
		}

		retryable, _, _ := modelerrors.ClassifyModelError(err)
		if !retryable {
			t.Fatalf("ClassifyModelError(%v) returned retryable=false, want true", err)
		}
	})
}

func requireFactory(t *testing.T, name string, ok bool) {
	t.Helper()
	if !ok {
		t.Fatalf("StreamHarness.%s must not be nil", name)
	}
}

func drainStream(t *testing.T, stream chat.MessageStream) ([]chat.MessageStreamResponse, error) {
	t.Helper()
	var chunks []chat.MessageStreamResponse
	for range maxStreamChunks {
		resp, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			return chunks, nil
		}
		if err != nil {
			return chunks, err
		}
		chunks = append(chunks, resp)
	}
	t.Fatalf("stream did not terminate within %d chunks", maxStreamChunks)
	return nil, nil
}

func assertPostEOF(t *testing.T, stream chat.MessageStream) {
	t.Helper()
	_, err := stream.Recv()
	if !errors.Is(err, io.EOF) {
		t.Fatalf("Recv after EOF returned %v, want io.EOF", err)
	}
}

func assertPostCloseEOF(t *testing.T, stream chat.MessageStream) {
	t.Helper()
	done := make(chan error, 1)
	go func() {
		_, err := stream.Recv()
		done <- err
	}()

	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()

	select {
	case err := <-done:
		if !errors.Is(err, io.EOF) {
			t.Fatalf("post-Close Recv error = %v, want io.EOF", err)
		}
	case <-timer.C:
		t.Fatal("Recv hung after Close")
	case <-t.Context().Done():
		t.Fatalf("test context cancelled while waiting for post-Close Recv: %v", t.Context().Err())
	}
}

func isRuntimeStoppingReason(r chat.FinishReason) bool {
	return r == chat.FinishReasonStop || r == chat.FinishReasonLength || r == chat.FinishReasonRefusal
}

func firstRuntimeStoppingReason(chunks []chat.MessageStreamResponse) (chat.FinishReason, int) {
	for i, chunk := range chunks {
		if len(chunk.Choices) > 0 && isRuntimeStoppingReason(chunk.Choices[0].FinishReason) {
			return chunk.Choices[0].FinishReason, i
		}
	}
	return "", -1
}

func hasNonZeroUsageThrough(chunks []chat.MessageStreamResponse, maxIdx int) bool {
	for i := 0; i <= maxIdx && i < len(chunks); i++ {
		if u := chunks[i].Usage; u != nil && (u.InputTokens > 0 || u.OutputTokens > 0) {
			return true
		}
	}
	return false
}

func hasOutputContent(chunks []chat.MessageStreamResponse) bool {
	for _, chunk := range chunks {
		if len(chunk.Choices) == 0 {
			continue
		}
		if chunk.Choices[0].Delta.Content != "" || len(chunk.Choices[0].Delta.ToolCalls) > 0 {
			return true
		}
	}
	return false
}

func finalFinishReason(chunks []chat.MessageStreamResponse) chat.FinishReason {
	var reason chat.FinishReason
	for _, chunk := range chunks {
		if len(chunk.Choices) == 0 {
			continue
		}
		if r := chunk.Choices[0].FinishReason; r != "" && r != chat.FinishReasonNull {
			reason = r
		}
	}
	return reason
}

type mergedToolCall struct {
	id        string
	name      string
	arguments string
}

func mergeToolCalls(chunks []chat.MessageStreamResponse) []mergedToolCall {
	var order []string
	byID := make(map[string]*mergedToolCall)
	for _, chunk := range chunks {
		if len(chunk.Choices) == 0 {
			continue
		}
		for _, tc := range chunk.Choices[0].Delta.ToolCalls {
			entry, ok := byID[tc.ID]
			if !ok {
				entry = &mergedToolCall{id: tc.ID}
				byID[tc.ID] = entry
				order = append(order, tc.ID)
			}
			if tc.Function.Name != "" {
				entry.name = tc.Function.Name
			}
			entry.arguments += tc.Function.Arguments
		}
	}
	calls := make([]mergedToolCall, 0, len(order))
	for _, id := range order {
		calls = append(calls, *byID[id])
	}
	return calls
}

func assertJSONEqual(t *testing.T, want, got string) {
	t.Helper()
	var wantVal, gotVal any
	if err := json.Unmarshal([]byte(want), &wantVal); err != nil {
		t.Fatalf("invalid expected JSON %q: %v", want, err)
	}
	if err := json.Unmarshal([]byte(got), &gotVal); err != nil {
		t.Fatalf("invalid tool arguments JSON %q: %v", got, err)
	}
	if !reflect.DeepEqual(wantVal, gotVal) {
		t.Fatalf("tool arguments = %s, want %s", got, want)
	}
}
