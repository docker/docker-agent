package anthropic

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/packages/ssestream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/modelerrors"
)

// TestUsageFromMessage_RecordsReasoningTokens pins the fix for the invisible
// Anthropic thinking-cost bug: extended-thinking tokens are billed inside
// OutputTokens but were never surfaced as ReasoningTokens, so the cost dialog
// and usage dashboards showed zero reasoning for Claude while every other
// provider (OpenAI, Gemini) reported it. The SDK exposes the breakdown via
// OutputTokensDetails.ThinkingTokens; this asserts we map it through.
func TestUsageFromMessage_RecordsReasoningTokens(t *testing.T) {
	t.Parallel()
	u := anthropic.Usage{
		InputTokens:              100,
		OutputTokens:             80,
		CacheReadInputTokens:     20,
		CacheCreationInputTokens: 10,
		OutputTokensDetails:      anthropic.OutputTokensDetails{ThinkingTokens: 55},
	}

	got := usageFromMessage(u)

	require.NotNil(t, got)
	assert.Equal(t, int64(100), got.InputTokens)
	assert.Equal(t, int64(80), got.OutputTokens)
	assert.Equal(t, int64(20), got.CachedInputTokens)
	assert.Equal(t, int64(10), got.CacheWriteTokens)
	assert.Equal(t, int64(55), got.ReasoningTokens,
		"thinking tokens must be surfaced as ReasoningTokens, not dropped")
}

// TestBetaUsageFromMessage_RecordsReasoningTokens is the Beta-API twin of the
// above. Interleaved thinking (the common case for extended-thinking agents)
// routes through the Beta stream, so the breakdown must be mapped there too.
func TestBetaUsageFromMessage_RecordsReasoningTokens(t *testing.T) {
	t.Parallel()
	u := anthropic.BetaUsage{
		InputTokens:              200,
		OutputTokens:             150,
		CacheReadInputTokens:     40,
		CacheCreationInputTokens: 5,
		OutputTokensDetails:      anthropic.BetaOutputTokensDetails{ThinkingTokens: 90},
	}

	got := betaUsageFromMessage(u)

	require.NotNil(t, got)
	assert.Equal(t, int64(200), got.InputTokens)
	assert.Equal(t, int64(150), got.OutputTokens)
	assert.Equal(t, int64(40), got.CachedInputTokens)
	assert.Equal(t, int64(5), got.CacheWriteTokens)
	assert.Equal(t, int64(90), got.ReasoningTokens,
		"thinking tokens must be surfaced as ReasoningTokens on the Beta path too")
}

func TestFinishReason(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		stopReason anthropic.StopReason
		sawToolUse bool
		want       chat.FinishReason
	}{
		{"end_turn", anthropic.StopReasonEndTurn, false, chat.FinishReasonStop},
		{"stop_sequence", anthropic.StopReasonStopSequence, false, chat.FinishReasonStop},
		{"tool_use", anthropic.StopReasonToolUse, true, chat.FinishReasonToolCalls},
		{"max_tokens", anthropic.StopReasonMaxTokens, false, chat.FinishReasonLength},
		{"max_tokens with tool use seen", anthropic.StopReasonMaxTokens, true, chat.FinishReasonLength},
		{"model_context_window_exceeded", anthropic.StopReasonModelContextWindowExceeded, false, chat.FinishReasonLength},
		{"model_context_window_exceeded with tool use seen", anthropic.StopReasonModelContextWindowExceeded, true, chat.FinishReasonLength},
		{"refusal", anthropic.StopReasonRefusal, false, chat.FinishReasonRefusal},
		{"refusal with tool use seen", anthropic.StopReasonRefusal, true, chat.FinishReasonRefusal},
		{"missing stop reason without tool use", "", false, chat.FinishReasonStop},
		{"missing stop reason with tool use", "", true, chat.FinishReasonToolCalls},
		{"unknown stop reason falls back to tool use flag", "pause_turn", true, chat.FinishReasonToolCalls},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, finishReason(tt.stopReason, tt.sawToolUse))
		})
	}
}

func newTestSSEStream[T any](sse string) *ssestream.Stream[T] {
	decoder := ssestream.NewDecoder(&http.Response{Body: io.NopCloser(strings.NewReader(sse))})
	return ssestream.NewStream[T](decoder, nil)
}

func TestStreamAdapter_Truncation(t *testing.T) {
	t.Parallel()

	const (
		messageStart = "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m1\",\"type\":\"message\",\"role\":\"assistant\",\"content\":[],\"model\":\"claude-sonnet-4-6\",\"usage\":{\"input_tokens\":10,\"output_tokens\":0}}}\n\n"
		textBlock    = "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" +
			"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"partial\"}}\n\n"
		toolBlock = "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"toolu_1\",\"name\":\"read\",\"input\":{}}}\n\n" +
			"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"path\\\":\"}}\n\n"
		messageDelta = "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":5}}\n\n"
		messageStop  = "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
	)

	adapters := []struct {
		name string
		make func(sse string) chat.MessageStream
	}{
		{
			name: "standard",
			make: func(sse string) chat.MessageStream {
				return (&Client{}).newStreamAdapter(newTestSSEStream[anthropic.MessageStreamEventUnion](sse), true)
			},
		},
		{
			name: "beta",
			make: func(sse string) chat.MessageStream {
				return (&Client{}).newBetaStreamAdapter(newTestSSEStream[anthropic.BetaRawMessageStreamEventUnion](sse), true)
			},
		},
	}

	for _, adapter := range adapters {
		t.Run(adapter.name, func(t *testing.T) {
			t.Parallel()

			t.Run("truncated after text delta", func(t *testing.T) {
				t.Parallel()
				stream := adapter.make(messageStart + textBlock)
				defer stream.Close()

				var gotText strings.Builder
				var finalErr error
				for range 20 {
					resp, err := stream.Recv()
					if err != nil {
						finalErr = err
						break
					}
					for _, c := range resp.Choices {
						gotText.WriteString(c.Delta.Content)
					}
				}
				assert.Equal(t, "partial", gotText.String())
				require.ErrorIs(t, finalErr, io.ErrUnexpectedEOF)
				retryable, _, _ := modelerrors.ClassifyModelError(finalErr)
				assert.True(t, retryable)

				_, err := stream.Recv()
				assert.ErrorIs(t, err, io.EOF)
			})

			t.Run("truncated mid tool use", func(t *testing.T) {
				t.Parallel()
				stream := adapter.make(messageStart + toolBlock)
				defer stream.Close()

				var finalErr error
				for range 20 {
					_, err := stream.Recv()
					if err != nil {
						finalErr = err
						break
					}
				}
				require.ErrorIs(t, finalErr, io.ErrUnexpectedEOF)
				retryable, _, _ := modelerrors.ClassifyModelError(finalErr)
				assert.True(t, retryable)

				_, err := stream.Recv()
				assert.ErrorIs(t, err, io.EOF)
			})

			t.Run("empty stream", func(t *testing.T) {
				t.Parallel()
				stream := adapter.make("")
				defer stream.Close()

				_, err := stream.Recv()
				require.ErrorIs(t, err, io.ErrUnexpectedEOF)
				retryable, _, _ := modelerrors.ClassifyModelError(err)
				assert.True(t, retryable)

				_, err = stream.Recv()
				assert.ErrorIs(t, err, io.EOF)
			})

			t.Run("closed by caller", func(t *testing.T) {
				t.Parallel()
				stream := adapter.make(messageStart + textBlock)
				_, err := stream.Recv()
				require.NoError(t, err)

				stream.Close()
				_, err = stream.Recv()
				assert.ErrorIs(t, err, io.EOF)
			})

			t.Run("complete stream", func(t *testing.T) {
				t.Parallel()
				stream := adapter.make(messageStart + textBlock + messageDelta + messageStop)
				defer stream.Close()

				var finish chat.FinishReason
				var finalErr error
				for range 20 {
					resp, err := stream.Recv()
					if err != nil {
						finalErr = err
						break
					}
					for _, c := range resp.Choices {
						if c.FinishReason != "" {
							finish = c.FinishReason
						}
					}
				}
				assert.Equal(t, chat.FinishReasonStop, finish)
				require.ErrorIs(t, finalErr, io.EOF)

				_, err := stream.Recv()
				assert.ErrorIs(t, err, io.EOF)
			})
		})
	}
}
