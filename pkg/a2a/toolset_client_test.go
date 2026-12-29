package a2a

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/tools"
	a2atool "github.com/docker/docker-agent/pkg/tools/a2a"
)

// The server streams its answer in pieces, then sends it again in full.
func TestServer_A2AToolsetReceivesAnswerOnce(t *testing.T) {
	t.Parallel()

	tm, _ := newMockTeam("Hel", "lo")
	_, endpoint := serveTeam(t, tm, newTestTaskDeps(t))
	toolSet := a2atool.NewToolset("remote", strings.TrimSuffix(endpoint, "/invoke"), nil, a2atool.WithAllowPrivateIPs(true))
	require.NoError(t, toolSet.Start(t.Context()))
	list, err := toolSet.Tools(t.Context())
	require.NoError(t, err)

	result, err := list[0].Handler(t.Context(), tools.ToolCall{Function: tools.FunctionCall{Arguments: `{"message":"hi"}`}}, tools.NopRuntime{})
	require.NoError(t, err)
	assert.Equal(t, "Hello", result.Output)
}
