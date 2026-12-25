package openai

import (
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/modelerrors"
)

// response.incomplete is a terminal event: it must yield a finish reason and
// carry usage, instead of being dropped as "unhandled" (which surfaced as an
// empty turn with stop reason null and zero tokens).
func TestResponseStream_IncompleteMaxOutputTokens(t *testing.T) {
	t.Parallel()

	events := decodeEvents(t, []map[string]any{{
		"type": "response.incomplete",
		"response": map[string]any{
			"id":                 "resp_123",
			"status":             "incomplete",
			"incomplete_details": map[string]any{"reason": "max_output_tokens"},
			"output":             []any{},
			"usage": map[string]any{
				"input_tokens":          8212,
				"output_tokens":         4000,
				"total_tokens":          12212,
				"input_tokens_details":  map[string]any{"cached_tokens": 0, "cache_write_tokens": 8209},
				"output_tokens_details": map[string]any{"reasoning_tokens": 4000},
			},
		},
	}})

	a := newResponseStreamAdapter(&fakeEventStream{events: events}, true)
	resp, err := a.Recv()
	require.NoError(t, err)
	require.Len(t, resp.Choices, 1)
	assert.Equal(t, chat.FinishReasonLength, resp.Choices[0].FinishReason)
	require.NotNil(t, resp.Usage)
	assert.Equal(t, int64(4000), resp.Usage.OutputTokens)
	assert.Equal(t, int64(4000), resp.Usage.ReasoningTokens)
	assert.Equal(t, int64(8209), resp.Usage.CacheWriteTokens)
	assert.Equal(t, int64(3), resp.Usage.InputTokens)
}

func TestResponseStream_IncompleteContentFilter(t *testing.T) {
	t.Parallel()

	events := decodeEvents(t, []map[string]any{{
		"type": "response.incomplete",
		"response": map[string]any{
			"id":                 "resp_456",
			"status":             "incomplete",
			"incomplete_details": map[string]any{"reason": "content_filter"},
			"output":             []any{},
		},
	}})

	a := newResponseStreamAdapter(&fakeEventStream{events: events}, true)
	resp, err := a.Recv()
	require.NoError(t, err)
	require.Len(t, resp.Choices, 1)
	assert.Equal(t, chat.FinishReasonRefusal, resp.Choices[0].FinishReason)
}

// response.failed is a terminal event carrying a provider error; it must be
// returned as an error rather than silently ending the stream.
func TestResponseStream_FailedReturnsError(t *testing.T) {
	t.Parallel()

	events := decodeEvents(t, []map[string]any{{
		"type": "response.failed",
		"response": map[string]any{
			"id":     "resp_789",
			"status": "failed",
			"error":  map[string]any{"code": "server_error", "message": "upstream exploded"},
		},
	}})

	a := newResponseStreamAdapter(&fakeEventStream{events: events}, true)
	_, err := a.Recv()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "server_error")
	assert.Contains(t, err.Error(), "upstream exploded")
	assert.Contains(t, err.Error(), "resp_789")
}

// A failed response is billed: its usage comes before the error, without a
// finish reason that would make it look complete.
func TestResponseStream_FailedReportsUsageFirst(t *testing.T) {
	t.Parallel()

	events := decodeEvents(t, []map[string]any{{
		"type": "response.failed",
		"response": map[string]any{
			"id":     "resp_789",
			"status": "failed",
			"error":  map[string]any{"code": "server_error", "message": "upstream exploded"},
			"usage":  map[string]any{"input_tokens": 10, "output_tokens": 7, "total_tokens": 17},
		},
	}})

	a := newResponseStreamAdapter(&fakeEventStream{events: events}, true)
	response, err := a.Recv()
	require.NoError(t, err)
	assert.Equal(t, chat.MessageStreamResponse{Usage: &chat.Usage{InputTokens: 10, OutputTokens: 7}}, response)
	_, err = a.Recv()
	require.ErrorContains(t, err, "upstream exploded")
}

func TestResponseStream_FailedOverloadedIsRetryable(t *testing.T) {
	t.Parallel()

	events := decodeEvents(t, []map[string]any{{
		"type": "response.failed",
		"response": map[string]any{
			"id":     "resp_overloaded",
			"status": "failed",
			"error": map[string]any{
				"code":    "server_is_overloaded",
				"message": "Our servers are currently overloaded. Please try again later.",
				"type":    "service_unavailable_error",
				"headers": map[string]any{
					"retry-after":    "330",
					"retry-after-ms": "330000",
				},
			},
		},
	}})

	a := newResponseStreamAdapter(&fakeEventStream{events: events}, true)
	_, err := a.Recv()
	require.Error(t, err)

	var se *modelerrors.StatusError
	require.ErrorAs(t, err, &se)
	assert.Equal(t, http.StatusServiceUnavailable, se.StatusCode)
	assert.Equal(t, 330*time.Second, se.RetryAfter)
	assert.Contains(t, err.Error(), "overloaded")

	retryable, rateLimited, _ := modelerrors.ClassifyModelError(err)
	assert.True(t, retryable)
	assert.False(t, rateLimited)
}

func TestResponseStream_FailedOverloadedNumericRetryHeaders(t *testing.T) {
	t.Parallel()

	events := decodeEvents(t, []map[string]any{{
		"type": "response.failed",
		"response": map[string]any{
			"id":     "resp_overloaded_numeric",
			"status": "failed",
			"error": map[string]any{
				"code":    "server_is_overloaded",
				"message": "Our servers are currently overloaded. Please try again later.",
				"type":    "service_unavailable_error",
				"headers": map[string]any{
					"retry-after":    "not-a-number",
					"retry-after-ms": 2500,
				},
			},
		},
	}})

	a := newResponseStreamAdapter(&fakeEventStream{events: events}, true)
	_, err := a.Recv()
	require.Error(t, err)

	var se *modelerrors.StatusError
	require.ErrorAs(t, err, &se)
	assert.Equal(t, http.StatusServiceUnavailable, se.StatusCode)
	assert.Equal(t, 2500*time.Millisecond, se.RetryAfter)
}

func TestResponseStream_ServiceTier(t *testing.T) {
	t.Parallel()

	for _, terminal := range []string{"response.completed", "response.done", "response.incomplete"} {
		for _, tc := range []struct {
			name, early, final, want string
		}{
			{name: "fast", final: "fast", want: "fast"},
			{name: "priority alias", final: "priority", want: "priority"},
			{name: "ultrafast", final: "ultrafast", want: "ultrafast"},
			{name: "early tier retained", early: "fast", want: "fast"},
			{name: "terminal downgrade wins", early: "fast", final: "default", want: "default"},
			{name: "null retains earlier tier", early: "ultrafast", final: "null", want: "ultrafast"},
			{name: "missing tier"},
			{name: "null tier", final: "null"},
			{name: "unknown tier", final: "future-tier", want: "future-tier"},
		} {
			t.Run(terminal+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				early := map[string]any{"id": "resp_tier"}
				if tc.early != "" {
					early["service_tier"] = tc.early
				}
				final := map[string]any{
					"id": "resp_tier",
					"usage": map[string]any{
						"input_tokens": 100, "output_tokens": 7, "total_tokens": 107,
						"input_tokens_details":  map[string]any{"cached_tokens": 20, "cache_write_tokens": 30},
						"output_tokens_details": map[string]any{"reasoning_tokens": 3},
					},
				}
				if tc.final != "" {
					final["service_tier"] = tc.final
					if tc.final == "null" {
						final["service_tier"] = nil
					}
				}
				events := decodeEvents(t, []map[string]any{
					{"type": "response.created", "response": early},
					{"type": terminal, "response": final},
				})
				adapter := newResponseStreamAdapter(&fakeEventStream{events: events}, true)
				defer adapter.Close()
				_, err := adapter.Recv()
				require.NoError(t, err)
				resp, err := adapter.Recv()
				require.NoError(t, err)
				require.NotNil(t, resp.Usage)
				assert.Equal(t, tc.want, resp.Usage.ServiceTier)
				assert.Equal(t, int64(50), resp.Usage.InputTokens)
				assert.Equal(t, int64(100), resp.Usage.PromptTokens())
				assert.Equal(t, int64(7), resp.Usage.OutputTokens)
				assert.Equal(t, int64(3), resp.Usage.ReasoningTokens)
			})
		}
	}
}

func TestResponseStream_TrackingDisabled(t *testing.T) {
	t.Parallel()
	for _, terminal := range []string{"response.completed", "response.done", "response.incomplete"} {
		t.Run(terminal, func(t *testing.T) {
			t.Parallel()
			c := responseStateClient()
			c.ModelConfig.TrackUsage = new(false)
			events := decodeEvents(t, []map[string]any{{
				"type": terminal,
				"response": map[string]any{
					"id":    "resp_1",
					"usage": map[string]any{"input_tokens": 10, "output_tokens": 5, "total_tokens": 15},
				},
			}})
			adapter := c.responseAdapter(t.Context(), &fakeEventStream{events: events})
			defer adapter.Close()
			r, err := adapter.Recv()
			require.NoError(t, err)
			assert.Nil(t, r.Usage)
			require.Len(t, r.Choices, 1)
			want := chat.FinishReasonStop
			if terminal == "response.incomplete" {
				want = chat.FinishReasonLength
			}
			assert.Equal(t, want, r.Choices[0].FinishReason)
			require.NotNil(t, r.Choices[0].Delta.OpenAIResponse)
			assert.Equal(t, "resp_1", r.Choices[0].Delta.OpenAIResponse.ID)
		})
	}
}
