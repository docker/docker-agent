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
// report the calls or the text that came before it as usable.
func TestSchemaEnforcementFailedIsAnError(t *testing.T) {
	t.Parallel()

	server := anthropictest.NewServer(t, anthropictest.SchemaFailureReply("msg_1", "partial", "record"))
	client := anthropic.NewClient(option.WithBaseURL(server.URL()), option.WithAPIKey("test-key"))

	drain := func(stream chat.MessageStream) error {
		defer stream.Close()
		for {
			if _, err := stream.Recv(); err != nil {
				if errors.Is(err, io.EOF) {
					return nil
				}
				return err
			}
		}
	}
	readers := map[string]func(*testing.T) error{
		"standard": func(t *testing.T) error {
			t.Helper()
			return drain((&Client{}).newStreamAdapter(client.Messages.NewStreaming(t.Context(), anthropic.MessageNewParams{}), true))
		},
		"beta": func(t *testing.T) error {
			t.Helper()
			return drain((&Client{}).newBetaStreamAdapter(client.Beta.Messages.NewStreaming(t.Context(), anthropic.BetaMessageNewParams{}), true))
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
