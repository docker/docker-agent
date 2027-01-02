package openai

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	openaisdk "github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/packages/ssestream"
	"github.com/openai/openai-go/v3/responses"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/model/provider/contracts/contracttest"
)

func newContractResponseAdapter(sse string, trackUsage bool) *ResponseStreamAdapter {
	dec := ssestream.NewDecoder(&http.Response{
		Body: io.NopCloser(strings.NewReader(sse)),
	})
	return newResponseStreamAdapter(ssestream.NewStream[responses.ResponseStreamEventUnion](dec, nil), trackUsage)
}

func formatResponsesSSE(events ...string) string {
	var b strings.Builder
	for _, ev := range events {
		b.WriteString("data: ")
		b.WriteString(ev)
		b.WriteString("\n\n")
	}
	return b.String()
}

func TestResponseStreamAdapter_Contract(t *testing.T) {
	t.Parallel()

	contracttest.RunStreamContract(t, contracttest.StreamHarness{
		TextStream: func(_ *testing.T, trackUsage bool) chat.MessageStream {
			sse := formatResponsesSSE(
				`{"type":"response.output_text.delta","item_id":"msg_1","output_index":0,"content_index":0,"delta":"Hello, "}`,
				`{"type":"response.output_text.delta","item_id":"msg_1","output_index":0,"content_index":0,"delta":"world!"}`,
				`{"type":"response.completed","response":{"id":"resp_1","output":[],"usage":{"input_tokens":10,"output_tokens":5,"total_tokens":15}}}`,
			)
			return newContractResponseAdapter(sse, trackUsage)
		},

		ToolCallStream: func(_ *testing.T, trackUsage bool) chat.MessageStream {
			sse := formatResponsesSSE(
				fmt.Sprintf(`{"type":"response.output_item.added","output_index":0,"item":{"id":"fc_1","call_id":"call_1","type":"function_call","name":%q}}`, contracttest.ExpectedToolName),
				`{"type":"response.function_call_arguments.delta","item_id":"fc_1","output_index":0,"delta":"{\"city\":"}`,
				`{"type":"response.function_call_arguments.delta","item_id":"fc_1","output_index":0,"delta":"\"Paris\"}"}`,
				fmt.Sprintf(`{"type":"response.completed","response":{"id":"resp_1","output":[{"id":"fc_1","call_id":"call_1","type":"function_call","name":%q,"arguments":"{\"city\":\"Paris\"}"}],"usage":{"input_tokens":10,"output_tokens":5,"total_tokens":15}}}`, contracttest.ExpectedToolName),
			)
			return newContractResponseAdapter(sse, trackUsage)
		},

		LengthStream: func(_ *testing.T, withToolCall bool) chat.MessageStream {
			var events []string
			if withToolCall {
				events = append(events,
					fmt.Sprintf(`{"type":"response.output_item.added","output_index":0,"item":{"id":"fc_1","call_id":"call_1","type":"function_call","name":%q}}`, contracttest.ExpectedToolName),
					`{"type":"response.function_call_arguments.delta","item_id":"fc_1","output_index":0,"delta":"{\"city\":\"Paris\"}"}`,
				)
			}
			events = append(events,
				`{"type":"response.incomplete","response":{"id":"resp_1","incomplete_details":{"reason":"max_output_tokens"},"usage":{"input_tokens":10,"output_tokens":5,"total_tokens":15}}}`,
			)
			return newContractResponseAdapter(formatResponsesSSE(events...), true)
		},

		RefusalStream: func(_ *testing.T, withToolCall bool) chat.MessageStream {
			var events []string
			output := "[]"
			if withToolCall {
				events = append(events,
					fmt.Sprintf(`{"type":"response.output_item.added","output_index":0,"item":{"id":"fc_1","call_id":"call_1","type":"function_call","name":%q}}`, contracttest.ExpectedToolName),
					`{"type":"response.function_call_arguments.delta","item_id":"fc_1","output_index":0,"delta":"{\"city\":\"Paris\"}"}`,
				)
				output = fmt.Sprintf(`[{"id":"fc_1","call_id":"call_1","type":"function_call","name":%q,"arguments":"{\"city\":\"Paris\"}"}]`, contracttest.ExpectedToolName)
			}
			events = append(events,
				`{"type":"response.refusal.delta","item_id":"msg_1","output_index":1,"content_index":0,"delta":"I cannot help with that."}`,
				fmt.Sprintf(`{"type":"response.completed","response":{"id":"resp_1","output":%s,"usage":{"input_tokens":10,"output_tokens":5,"total_tokens":15}}}`, output),
			)
			return newContractResponseAdapter(formatResponsesSSE(events...), true)
		},

		RateLimitStream: func(t *testing.T, retryAfter time.Duration) chat.MessageStream {
			t.Helper()
			resp := httptest.NewRecorder().Result()
			resp.StatusCode = http.StatusTooManyRequests
			resp.Header = http.Header{"Retry-After": []string{strconv.Itoa(int(retryAfter.Seconds()))}}
			req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://api.openai.com/v1/responses", http.NoBody)
			apiErr := &openaisdk.Error{
				StatusCode: http.StatusTooManyRequests,
				Response:   resp,
				Request:    req,
			}
			return newResponseStreamAdapter(ssestream.NewStream[responses.ResponseStreamEventUnion](nil, apiErr), true)
		},

		InBandTransientErrorStream: func(_ *testing.T) chat.MessageStream {
			sse := formatResponsesSSE(
				`{"type":"response.output_text.delta","item_id":"msg_1","output_index":0,"content_index":0,"delta":"partial "}`,
				`{"type":"response.failed","response":{"id":"resp_1","error":{"code":"server_is_overloaded","type":"service_unavailable_error","message":"Servers are currently overloaded."},"usage":{"input_tokens":10,"output_tokens":5,"total_tokens":15}}}`,
			)
			return newContractResponseAdapter(sse, true)
		},
	})
}
