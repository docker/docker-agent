package toolexec_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/runtime/toolexec"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tools"
)

// An allowed client-executed call is handed to the client, which answers
// it: the runtime records no result.
func TestDispatcher_ClientExecutedCallIsHandedToTheClient(t *testing.T) {
	t.Parallel()
	a := newAgent()
	d := &toolexec.Dispatcher{AgentFor: func(*session.Session) *agent.Agent { return a }}
	em := &captureEmitter{}
	sess := session.New(session.WithSafetyPolicy(session.SafetyPolicyAutonomous))
	call := []tools.ToolCall{{ID: "c1", Function: tools.FunctionCall{Name: "pick_date", Arguments: `{}`}}}

	d.Process(t.Context(), sess, call, []tools.Tool{{Name: "pick_date", ClientExecuted: true}}, em)

	require.Len(t, em.calls, 1)
	assert.Equal(t, "c1", em.calls[0].ID)
	assert.Empty(t, em.responses)
	assert.Empty(t, sess.OwnMessages())
}
