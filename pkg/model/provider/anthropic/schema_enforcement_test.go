package anthropic

import (
	"errors"
	"io"
	"testing"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/model/provider/anthropic/anthropictest"
	"github.com/docker/docker-agent/pkg/modelerrors"
)

// Every reader of a response fails on schema_enforcement_failed: none may
// report the calls or the text that came before it as usable. Streams report
// the usage first, since the failed response is billed.
func TestSchemaEnforcementFailedIsAnError(t *testing.T) {
	t.Parallel()

	server := anthropictest.NewServer(t, anthropictest.SchemaFailureReply("msg_1", "partial", "record"))
	client := anthropic.NewClient(option.WithBaseURL(server.URL()), option.WithAPIKey("test-key"))

	drain := func(t *testing.T, stream chat.MessageStream) error {
		t.Helper()
		defer stream.Close()
		var usage *chat.Usage
		for {
			response, err := stream.Recv()
			if err != nil {
				require.Equal(t, &chat.Usage{InputTokens: 10, OutputTokens: 7}, usage)
				if errors.Is(err, io.EOF) {
					return nil
				}
				return err
			}
			if response.Usage != nil {
				usage = response.Usage
			}
		}
	}
	readers := map[string]func(*testing.T) error{
		"standard": func(t *testing.T) error {
			t.Helper()
			return drain(t, (&Client{}).newStreamAdapter(client.Messages.NewStreaming(t.Context(), anthropic.MessageNewParams{}), true))
		},
		"beta": func(t *testing.T) error {
			t.Helper()
			return drain(t, (&Client{}).newBetaStreamAdapter(client.Beta.Messages.NewStreaming(t.Context(), anthropic.BetaMessageNewParams{}), true))
		},
		"rerank": func(t *testing.T) error {
			t.Helper()
			_, err := accumulateBetaStreamResponse(client.Beta.Messages.NewStreaming(t.Context(), anthropic.BetaMessageNewParams{}))
			return err
		},
	}
	for name, read := range readers {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			require.ErrorIs(t, read(t), modelerrors.ErrSchemaEnforcementFailed)
		})
	}
}

// A stream that breaks before message_delta still reports the input that
// message_start billed.
func TestInterruptedStreamReportsStartUsage(t *testing.T) {
	t.Parallel()

	server := anthropictest.NewServer(t, anthropictest.Truncate(anthropictest.TextReply("msg_1", "partial", 10), "message_delta"))
	client := anthropic.NewClient(option.WithBaseURL(server.URL()), option.WithAPIKey("test-key"))
	for name, stream := range map[string]chat.MessageStream{
		"standard": (&Client{}).newStreamAdapter(client.Messages.NewStreaming(t.Context(), anthropic.MessageNewParams{}), true),
		"beta":     (&Client{}).newBetaStreamAdapter(client.Beta.Messages.NewStreaming(t.Context(), anthropic.BetaMessageNewParams{}), true),
	} {
		var start *chat.Usage
		for {
			response, err := stream.Recv()
			if err != nil {
				break
			}
			require.Nil(t, response.Usage, name)
			if response.StartUsage != nil {
				start = response.StartUsage
			}
		}
		stream.Close()
		require.Equal(t, &chat.Usage{InputTokens: 10}, start, name)
	}
}
