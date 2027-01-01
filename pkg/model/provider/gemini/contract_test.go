package gemini

import (
	"context"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/model/provider/contracts/contracttest"
)

func TestStreamAdapter_Contract(t *testing.T) {
	t.Parallel()

	usage := map[string]any{
		"total_input_tokens":  10,
		"total_output_tokens": 5,
	}

	contracttest.RunStreamContract(t, contracttest.StreamHarness{
		TextStream: func(t *testing.T, trackUsage bool) chat.MessageStream {
			t.Helper()
			adapter, _ := newTestAdapter(t, trackUsage,
				interactionCreated(),
				stepStart(0, map[string]any{"type": "model_output"}),
				stepDelta(0, map[string]any{"type": "text", "text": "Hello, "}),
				stepDelta(0, map[string]any{"type": "text", "text": "world!"}),
				interactionCompleted("completed", usage),
			)
			return adapter
		},

		ToolCallStream: func(t *testing.T, trackUsage bool) chat.MessageStream {
			t.Helper()
			adapter, _ := newTestAdapter(t, trackUsage,
				interactionCreated(),
				functionCallStart(0, "native-1", contracttest.ExpectedToolName, map[string]any{}),
				argumentsDeltaEvent(0, `{"city":`),
				argumentsDeltaEvent(0, `"Paris"}`),
				stepStop(0),
				interactionCompleted("requires_action", usage),
			)
			return adapter
		},

		LengthStream: func(t *testing.T, withToolCall bool) chat.MessageStream {
			t.Helper()
			events := []sseEvent{interactionCreated()}
			if withToolCall {
				events = append(events,
					functionCallStart(0, "native-1", contracttest.ExpectedToolName, map[string]any{"city": "Paris"}),
					stepStop(0),
				)
			}
			events = append(events, interactionCompleted("incomplete", usage))
			adapter, _ := newTestAdapter(t, true, events...)
			return adapter
		},

		RefusalSkipReason: "Gemini Interactions API does not define a refusal interaction status",

		RateLimitStream: func(t *testing.T, retryAfter time.Duration) chat.MessageStream {
			t.Helper()
			header := http.Header{"Retry-After": []string{strconv.Itoa(int(retryAfter.Seconds()))}}
			open := func(context.Context) (*eventStream, error) {
				return nil, interactionClientError(http.StatusTooManyRequests, "quota exceeded", header)
			}
			return newStreamAdapter(t.Context(), open, "gemini-test", true)
		},

		InBandTransientErrorStream: func(t *testing.T) chat.MessageStream {
			t.Helper()
			adapter, _ := newTestAdapter(t, true,
				interactionCreated(),
				stepStart(0, map[string]any{"type": "model_output"}),
				stepDelta(0, map[string]any{"type": "text", "text": "partial "}),
				sseEvent{"event_type": "interaction.status_update", "interaction_id": "interaction-1", "status": "in_progress", "usage": usage},
				sseEvent{
					"event_type": "error",
					"error": map[string]any{
						"code":    "UNAVAILABLE",
						"message": "overloaded",
					},
				},
			)
			return adapter
		},
	})
}
