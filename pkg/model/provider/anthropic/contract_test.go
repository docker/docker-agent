package anthropic

import (
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/packages/ssestream"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/model/provider/contracts/contracttest"
)

func formatAnthropicSSE(events ...[2]string) string {
	var b strings.Builder
	for _, ev := range events {
		b.WriteString("event: ")
		b.WriteString(ev[0])
		b.WriteString("\ndata: ")
		b.WriteString(ev[1])
		b.WriteString("\n\n")
	}
	return b.String()
}

func anthropicContractHarness[T any](
	wrap func(*ssestream.Stream[T], bool) chat.MessageStream,
) contracttest.StreamHarness {
	const msgStart = `{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-test","content":[],"usage":{"input_tokens":10,"output_tokens":1}}}`
	const msgStop = `{"type":"message_stop"}`

	fromSSE := func(sse string, trackUsage bool) chat.MessageStream {
		dec := ssestream.NewDecoder(&http.Response{
			Body: io.NopCloser(strings.NewReader(sse)),
		})
		return wrap(ssestream.NewStream[T](dec, nil), trackUsage)
	}

	toolUseEvents := func() [][2]string {
		return [][2]string{
			{"content_block_start", fmt.Sprintf(`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":%q,"input":{}}}`, contracttest.ExpectedToolName)},
			{"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"city\":"}}`},
			{"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"\"Paris\"}"}}`},
			{"content_block_stop", `{"type":"content_block_stop","index":0}`},
		}
	}

	return contracttest.StreamHarness{
		TextStream: func(_ *testing.T, trackUsage bool) chat.MessageStream {
			sse := formatAnthropicSSE(
				[2]string{"message_start", msgStart},
				[2]string{"content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`},
				[2]string{"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hello, "}}`},
				[2]string{"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"world!"}}`},
				[2]string{"content_block_stop", `{"type":"content_block_stop","index":0}`},
				[2]string{"message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":5}}`},
				[2]string{"message_stop", msgStop},
			)
			return fromSSE(sse, trackUsage)
		},

		ToolCallStream: func(_ *testing.T, trackUsage bool) chat.MessageStream {
			events := [][2]string{{"message_start", msgStart}}
			events = append(events, toolUseEvents()...)
			events = append(events,
				[2]string{"message_delta", `{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":5}}`},
				[2]string{"message_stop", msgStop},
			)
			return fromSSE(formatAnthropicSSE(events...), trackUsage)
		},

		LengthStream: func(_ *testing.T, withToolCall bool) chat.MessageStream {
			events := [][2]string{{"message_start", msgStart}}
			if withToolCall {
				events = append(events, toolUseEvents()...)
			}
			events = append(events,
				[2]string{"message_delta", `{"type":"message_delta","delta":{"stop_reason":"max_tokens"},"usage":{"output_tokens":5}}`},
				[2]string{"message_stop", msgStop},
			)
			return fromSSE(formatAnthropicSSE(events...), true)
		},

		RefusalStream: func(_ *testing.T, withToolCall bool) chat.MessageStream {
			events := [][2]string{{"message_start", msgStart}}
			if withToolCall {
				events = append(events, toolUseEvents()...)
			}
			events = append(events,
				[2]string{"message_delta", `{"type":"message_delta","delta":{"stop_reason":"refusal"},"usage":{"output_tokens":5}}`},
				[2]string{"message_stop", msgStop},
			)
			return fromSSE(formatAnthropicSSE(events...), true)
		},

		RateLimitStream: func(t *testing.T, retryAfter time.Duration) chat.MessageStream {
			t.Helper()
			apiErr := makeTestAnthropicError(t, http.StatusTooManyRequests, strconv.Itoa(int(retryAfter.Seconds())))
			return wrap(ssestream.NewStream[T](nil, apiErr), true)
		},

		InBandTransientErrorStream: func(t *testing.T) chat.MessageStream {
			t.Helper()
			sse := formatAnthropicSSE(
				[2]string{"message_start", msgStart},
				[2]string{"content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`},
				[2]string{"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"partial "}}`},
				[2]string{"error", `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`},
			)
			req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://api.anthropic.com/v1/messages", http.NoBody)
			dec := ssestream.NewDecoder(&http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Request:    req,
				Body:       io.NopCloser(strings.NewReader(sse)),
			})
			return wrap(ssestream.NewStream[T](dec, nil), true)
		},
	}
}

func TestStreamAdapter_Contract(t *testing.T) {
	t.Parallel()

	t.Run("standard", func(t *testing.T) {
		t.Parallel()
		client := &Client{}
		contracttest.RunStreamContract(t, anthropicContractHarness(func(s *ssestream.Stream[anthropic.MessageStreamEventUnion], trackUsage bool) chat.MessageStream {
			return client.newStreamAdapter(s, trackUsage)
		}))
	})

	t.Run("beta", func(t *testing.T) {
		t.Parallel()
		client := &Client{}
		contracttest.RunStreamContract(t, anthropicContractHarness(func(s *ssestream.Stream[anthropic.BetaRawMessageStreamEventUnion], trackUsage bool) chat.MessageStream {
			return client.newBetaStreamAdapter(s, trackUsage)
		}))
	})
}
