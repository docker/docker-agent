package oaistream

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	openaisdk "github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/packages/ssestream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/modelerrors"
)

// makeTestOpenAIError creates an *openai.Error with the given status code and
// optional Retry-After header value for testing.
func makeTestOpenAIError(t *testing.T, statusCode int, retryAfterValue string) *openaisdk.Error {
	t.Helper()
	header := http.Header{}
	if retryAfterValue != "" {
		header.Set("Retry-After", retryAfterValue)
	}
	resp := httptest.NewRecorder().Result()
	resp.StatusCode = statusCode
	resp.Header = header
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://api.openai.com/v1/chat/completions", http.NoBody)
	return &openaisdk.Error{
		StatusCode: statusCode,
		Response:   resp,
		Request:    req,
	}
}

func TestWrapOpenAIError(t *testing.T) {
	t.Parallel()

	t.Run("nil returns nil", func(t *testing.T) {
		t.Parallel()
		assert.NoError(t, WrapOpenAIError(nil))
	})

	t.Run("non-openai error passes through unchanged", func(t *testing.T) {
		t.Parallel()
		orig := errors.New("some network error")
		result := WrapOpenAIError(orig)
		assert.Equal(t, orig, result)
		var se *modelerrors.StatusError
		assert.NotErrorAs(t, result, &se)
	})

	t.Run("429 without Retry-After wraps with zero RetryAfter", func(t *testing.T) {
		t.Parallel()
		apiErr := makeTestOpenAIError(t, 429, "")
		result := WrapOpenAIError(apiErr)
		var se *modelerrors.StatusError
		require.ErrorAs(t, result, &se)
		assert.Equal(t, 429, se.StatusCode)
		assert.Equal(t, time.Duration(0), se.RetryAfter)
		// Original error still accessible
		assert.ErrorIs(t, result, apiErr)
	})

	t.Run("429 with Retry-After header sets RetryAfter", func(t *testing.T) {
		t.Parallel()
		apiErr := makeTestOpenAIError(t, 429, "30")
		result := WrapOpenAIError(apiErr)
		var se *modelerrors.StatusError
		require.ErrorAs(t, result, &se)
		assert.Equal(t, 429, se.StatusCode)
		assert.Equal(t, 30*time.Second, se.RetryAfter)
	})

	t.Run("500 wraps with correct status code", func(t *testing.T) {
		t.Parallel()
		apiErr := makeTestOpenAIError(t, 500, "")
		result := WrapOpenAIError(apiErr)
		var se *modelerrors.StatusError
		require.ErrorAs(t, result, &se)
		assert.Equal(t, 500, se.StatusCode)
	})

	t.Run("wrapped error is classified correctly by ClassifyModelError", func(t *testing.T) {
		t.Parallel()
		apiErr := makeTestOpenAIError(t, 429, "10")
		result := WrapOpenAIError(apiErr)
		retryable, rateLimited, retryAfter := modelerrors.ClassifyModelError(result)
		assert.False(t, retryable)
		assert.True(t, rateLimited)
		assert.Equal(t, 10*time.Second, retryAfter)
	})

	t.Run("X-Request-Id header is kept in the error message", func(t *testing.T) {
		t.Parallel()
		apiErr := makeTestOpenAIError(t, 400, "")
		apiErr.Response.Header.Set("X-Request-Id", "req_123")
		require.NoError(t, apiErr.UnmarshalJSON([]byte(`{"message":"Bad Request"}`)))
		result := WrapOpenAIError(apiErr)
		assert.Equal(t, "HTTP 400: Bad Request (Request-ID: req_123)", result.Error())
	})

	t.Run("no X-Request-Id header leaves the message unchanged", func(t *testing.T) {
		t.Parallel()
		apiErr := makeTestOpenAIError(t, 400, "")
		require.NoError(t, apiErr.UnmarshalJSON([]byte(`{"message":"Bad Request"}`)))
		result := WrapOpenAIError(apiErr)
		assert.Equal(t, "HTTP 400: Bad Request", result.Error())
	})

	t.Run("wrapped in fmt.Errorf still classified correctly", func(t *testing.T) {
		t.Parallel()
		apiErr := makeTestOpenAIError(t, 500, "")
		wrapped := fmt.Errorf("stream error: %w", WrapOpenAIError(apiErr))
		retryable, rateLimited, _ := modelerrors.ClassifyModelError(wrapped)
		assert.True(t, retryable)
		assert.False(t, rateLimited)
	})
}

// makeTestStreamError builds the *ssestream.StreamError the OpenAI SDK returns
// for an in-band SSE error event delivered on an otherwise-200 stream.
func makeTestStreamError(data string) *ssestream.StreamError {
	return &ssestream.StreamError{
		Message: "received error while streaming: " + data,
		Event:   ssestream.Event{Type: "error", Data: []byte(data)},
	}
}

func TestWrapOpenAIErrorStreamError(t *testing.T) {
	t.Parallel()

	t.Run("service_unavailable_error maps to 503 with retry-after", func(t *testing.T) {
		t.Parallel()
		streamErr := makeTestStreamError(`{"type":"error","error":{"message":"Our servers are currently overloaded. Please try again later.","type":"service_unavailable_error","param":null,"code":"server_is_overloaded","headers":{"retry-after":"330","retry-after-ms":"330000"}}}`)
		result := WrapOpenAIError(streamErr)

		var se *modelerrors.StatusError
		require.ErrorAs(t, result, &se)
		assert.Equal(t, http.StatusServiceUnavailable, se.StatusCode)
		assert.Equal(t, 330*time.Second, se.RetryAfter)
		require.ErrorIs(t, result, streamErr)

		retryable, rateLimited, _ := modelerrors.ClassifyModelError(result)
		assert.True(t, retryable)
		assert.False(t, rateLimited)
	})

	t.Run("retry-after-ms alone is honored", func(t *testing.T) {
		t.Parallel()
		streamErr := makeTestStreamError(`{"type":"error","error":{"type":"service_unavailable_error","code":"server_is_overloaded","headers":{"retry-after-ms":2500}}}`)
		var se *modelerrors.StatusError
		require.ErrorAs(t, WrapOpenAIError(streamErr), &se)
		assert.Equal(t, 2500*time.Millisecond, se.RetryAfter)
	})

	t.Run("rate_limit_error maps to 429", func(t *testing.T) {
		t.Parallel()
		streamErr := makeTestStreamError(`{"type":"error","error":{"type":"rate_limit_error","code":"rate_limit_exceeded","headers":{"retry-after":"7"}}}`)
		var se *modelerrors.StatusError
		require.ErrorAs(t, WrapOpenAIError(streamErr), &se)
		assert.Equal(t, http.StatusTooManyRequests, se.StatusCode)
		assert.Equal(t, 7*time.Second, se.RetryAfter)
	})

	t.Run("unknown in-band error passes through unchanged", func(t *testing.T) {
		t.Parallel()
		streamErr := makeTestStreamError(`{"type":"error","error":{"type":"weird_error","message":"boom"}}`)
		result := WrapOpenAIError(streamErr)
		assert.Equal(t, streamErr, result)
		var se *modelerrors.StatusError
		assert.NotErrorAs(t, result, &se)
	})
}
