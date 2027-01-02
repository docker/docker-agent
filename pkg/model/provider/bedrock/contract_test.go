package bedrock

import (
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/model/provider/contracts/contracttest"
)

func scriptedAdapterWithUsage(trackUsage bool, err error, events ...types.ConverseStreamOutput) *streamAdapter {
	r := &fakeReader{events: make(chan types.ConverseStreamOutput, len(events)), err: err}
	for _, ev := range events {
		r.events <- ev
	}
	close(r.events)
	stream := bedrockruntime.NewConverseStreamEventStream(func(es *bedrockruntime.ConverseStreamEventStream) { es.Reader = r })
	return newStreamAdapter(stream, "anthropic.claude-sonnet-5-5", trackUsage)
}

func metadataWithUsage() types.ConverseStreamOutput {
	return &types.ConverseStreamOutputMemberMetadata{
		Value: types.ConverseStreamMetadataEvent{
			Usage: &types.TokenUsage{
				InputTokens:  new(int32(10)),
				OutputTokens: new(int32(5)),
				TotalTokens:  new(int32(15)),
			},
		},
	}
}

func TestStreamAdapter_Contract(t *testing.T) {
	t.Parallel()

	contracttest.RunStreamContract(t, contracttest.StreamHarness{
		TextStream: func(_ *testing.T, trackUsage bool) chat.MessageStream {
			return scriptedAdapterWithUsage(trackUsage, nil,
				textDelta(0, "Hello, "),
				textDelta(0, "world!"),
				blockStop(0),
				messageStop(types.StopReasonEndTurn),
				metadataWithUsage(),
			)
		},

		ToolCallStream: func(_ *testing.T, trackUsage bool) chat.MessageStream {
			return scriptedAdapterWithUsage(trackUsage, nil,
				toolStart(0, "toolu_1", contracttest.ExpectedToolName),
				toolInputDelta(0, `{"city":`),
				toolInputDelta(0, `"Paris"}`),
				blockStop(0),
				messageStop(types.StopReasonToolUse),
				metadataWithUsage(),
			)
		},

		LengthStream: func(_ *testing.T, withToolCall bool) chat.MessageStream {
			var events []types.ConverseStreamOutput
			if withToolCall {
				events = append(events,
					toolStart(0, "toolu_1", contracttest.ExpectedToolName),
					toolInputDelta(0, contracttest.ExpectedToolArgs),
					blockStop(0),
				)
			}
			events = append(events,
				messageStop(types.StopReasonMaxTokens),
				metadataWithUsage(),
			)
			return scriptedAdapterWithUsage(true, nil, events...)
		},

		RefusalStream: func(_ *testing.T, withToolCall bool) chat.MessageStream {
			var events []types.ConverseStreamOutput
			if withToolCall {
				events = append(events,
					toolStart(0, "toolu_1", contracttest.ExpectedToolName),
					toolInputDelta(0, contracttest.ExpectedToolArgs),
					blockStop(0),
				)
			}
			events = append(events,
				messageStop(types.StopReasonGuardrailIntervened),
				metadataWithUsage(),
			)
			return scriptedAdapterWithUsage(true, nil, events...)
		},

		RateLimitStream: func(_ *testing.T, retryAfter time.Duration) chat.MessageStream {
			return scriptedAdapterWithUsage(true, makeTestBedrockError(http.StatusTooManyRequests, strconv.Itoa(int(retryAfter.Seconds()))))
		},

		InBandTransientErrorStream: func(_ *testing.T) chat.MessageStream {
			return scriptedAdapterWithUsage(true, &types.ServiceUnavailableException{
				Message: new("service unavailable"),
			}, textDelta(0, "partial "))
		},
	})
}
