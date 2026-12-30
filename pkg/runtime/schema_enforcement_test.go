package runtime

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/model/provider/anthropic/anthropictest"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tools"
)

// Output that never matched its schema is discarded and the same request is
// sent again, up to the retry limit. No tool call it carried runs, complete
// or not, and none of its text is kept in the session or sent to the model.
// The text may still have been streamed to the user.
func TestSchemaEnforcementFailureIsRetriedWithoutRunningTools(t *testing.T) {
	t.Parallel()

	failure := anthropictest.SchemaFailureReply("msg_failed", "partial answer", "record")
	tests := []struct {
		name         string
		replies      []string
		wantRequests int
		wantAnswer   string
		wantError    string
	}{
		{"recovers", []string{failure, anthropictest.TextReply("msg_ok", "done", 10)}, 2, "done", ""},
		{"gives up", []string{failure}, 3, "", "did not match the required schema"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			// Open SQLite outside the synctest bubble so its background opener
			// goroutine and process-wide template cache live outside the bubble.
			store := openMemorySQLiteStore(t)
			synctest.Test(t, func(t *testing.T) {
				var ran atomic.Int32
				record := tools.Tool{Name: "record", Handler: func(context.Context, tools.ToolCall, tools.Runtime) (*tools.ToolCallResult, error) {
					ran.Add(1)
					return tools.ResultSuccess("ok"), nil
				}}
				server := anthropictest.NewHandler(tt.replies...)
				rt := anthropicRuntime(t, server, "claude-sonnet-5-6", nil, store,
					mockModelStoreWithCostAndLimit{limit: 1_000_000}, agent.WithToolSets(newStubToolSet(nil, []tools.Tool{record}, nil)))
				sess := session.New(session.WithUserMessage("go"), session.WithToolsApproved(true))

				var retracted []string
				var failures []string
				for _, ev := range drainRunStream(t, rt, sess) {
					switch ev := ev.(type) {
					case *ToolCallsRetractedEvent:
						retracted = append(retracted, ev.ToolCallIDs...)
					case *ErrorEvent:
						failures = append(failures, ev.Error)
					}
				}

				assert.Zero(t, ran.Load(), "no call of a failed response may run")
				assert.Contains(t, retracted, "msg_failed_call_1")
				assert.Contains(t, retracted, "msg_failed_call_2")
				assert.Equal(t, tt.wantAnswer, sess.GetLastAssistantMessageContent())
				requests := server.Requests()
				require.Len(t, requests, tt.wantRequests)
				for _, req := range requests[1:] {
					assert.Equal(t, requests[0].Body["messages"], req.Body["messages"], "the retry must not carry the failed response")
				}

				reloaded, err := store.GetSession(t.Context(), sess.ID)
				require.NoError(t, err)
				assert.Equal(t, tt.wantAnswer, reloaded.GetLastAssistantMessageContent())
				reloaded.AddMessage(session.UserMessage("next"))
				drainRunStream(t, rt, reloaded)
				assert.NotContains(t, server.Requests()[tt.wantRequests].Raw, "partial answer", "a later turn must not carry the failed response")

				if tt.wantError == "" {
					assert.Empty(t, failures)
					return
				}
				require.Len(t, failures, 1)
				assert.Contains(t, failures[0], tt.wantError)
			})
		})
	}
}
