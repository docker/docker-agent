package oaistream

import (
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	openaisdk "github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/packages/ssestream"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/model/provider/contracts/contracttest"
)

func newContractStreamAdapter(sse string, trackUsage bool) *StreamAdapter {
	dec := ssestream.NewDecoder(&http.Response{
		Body: io.NopCloser(strings.NewReader(sse)),
	})
	return NewStreamAdapter(ssestream.NewStream[openaisdk.ChatCompletionChunk](dec, nil), trackUsage)
}

func formatSSE(events ...string) string {
	var b strings.Builder
	for _, ev := range events {
		b.WriteString("data: ")
		b.WriteString(ev)
		b.WriteString("\n\n")
	}
	b.WriteString("data: [DONE]\n\n")
	return b.String()
}

func TestStreamAdapter_Contract(t *testing.T) {
	t.Parallel()

	const usageChunk = `{"id":"chatcmpl-1","object":"chat.completion.chunk","created":1,"model":"gpt-test","choices":[],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`

	contracttest.RunStreamContract(t, contracttest.StreamHarness{
		TextStream: func(_ *testing.T, trackUsage bool) chat.MessageStream {
			sse := formatSSE(
				`{"id":"chatcmpl-1","object":"chat.completion.chunk","created":1,"model":"gpt-test","choices":[{"index":0,"delta":{"role":"assistant","content":"Hello, "}}]}`,
				`{"id":"chatcmpl-1","object":"chat.completion.chunk","created":1,"model":"gpt-test","choices":[{"index":0,"delta":{"content":"world!"},"finish_reason":"stop"}]}`,
				usageChunk,
			)
			return newContractStreamAdapter(sse, trackUsage)
		},

		ToolCallStream: func(_ *testing.T, trackUsage bool) chat.MessageStream {
			sse := formatSSE(
				fmt.Sprintf(`{"id":"chatcmpl-1","object":"chat.completion.chunk","created":1,"model":"gpt-test","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":%q,"arguments":"{\"city\":"}}]}}]}`, contracttest.ExpectedToolName),
				`{"id":"chatcmpl-1","object":"chat.completion.chunk","created":1,"model":"gpt-test","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"Paris\"}"}}]}}]}`,
				`{"id":"chatcmpl-1","object":"chat.completion.chunk","created":1,"model":"gpt-test","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
				usageChunk,
			)
			return newContractStreamAdapter(sse, trackUsage)
		},

		LengthStream: func(_ *testing.T, withToolCall bool) chat.MessageStream {
			var events []string
			if withToolCall {
				events = append(events, fmt.Sprintf(
					`{"id":"chatcmpl-1","object":"chat.completion.chunk","created":1,"model":"gpt-test","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":%q,"arguments":"{\"city\":\"Paris\"}"}}]}}]}`,
					contracttest.ExpectedToolName,
				))
			}
			events = append(events,
				`{"id":"chatcmpl-1","object":"chat.completion.chunk","created":1,"model":"gpt-test","choices":[{"index":0,"delta":{"content":"partial"},"finish_reason":"length"}]}`,
				usageChunk,
			)
			return newContractStreamAdapter(formatSSE(events...), true)
		},

		RefusalStream: func(_ *testing.T, withToolCall bool) chat.MessageStream {
			var events []string
			if withToolCall {
				events = append(events, fmt.Sprintf(
					`{"id":"chatcmpl-1","object":"chat.completion.chunk","created":1,"model":"gpt-test","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":%q,"arguments":"{\"city\":\"Paris\"}"}}]}}]}`,
					contracttest.ExpectedToolName,
				))
			}
			events = append(events,
				`{"id":"chatcmpl-1","object":"chat.completion.chunk","created":1,"model":"gpt-test","choices":[{"index":0,"delta":{"refusal":"I cannot help with that."},"finish_reason":"stop"}]}`,
				usageChunk,
			)
			return newContractStreamAdapter(formatSSE(events...), true)
		},

		RateLimitStream: func(t *testing.T, retryAfter time.Duration) chat.MessageStream {
			t.Helper()
			apiErr := makeTestOpenAIError(t, http.StatusTooManyRequests, strconv.Itoa(int(retryAfter.Seconds())))
			return NewStreamAdapter(ssestream.NewStream[openaisdk.ChatCompletionChunk](nil, apiErr), true)
		},

		InBandTransientErrorStream: func(_ *testing.T) chat.MessageStream {
			sse := "data: {\"id\":\"chatcmpl-1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"gpt-test\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"partial \"}}]}\n\n" +
				"event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"service_unavailable_error\",\"code\":\"server_is_overloaded\",\"message\":\"overloaded\"}}\n\n"
			return newContractStreamAdapter(sse, true)
		},
	})
}
