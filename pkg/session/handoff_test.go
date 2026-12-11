package session

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestAgentHandoffsOptInAndClone(t *testing.T) {
	t.Parallel()
	pinned := New(WithAgentName("root"))
	assert.False(t, pinned.AllowsAgentHandoffs())
	assert.False(t, pinned.TryAgentHandoff("other"))
	fork := New(WithAgentName("root"), WithAgentHandoffs())
	assert.True(t, fork.AllowsAgentHandoffs())
	assert.False(t, fork.TryAgentHandoff(""))
	assert.True(t, fork.TryAgentHandoff("other"))
	assert.Equal(t, "root", fork.AgentName)
	clone := fork.Clone()
	assert.True(t, clone.AllowsAgentHandoffs())
	assert.Equal(t, "other", clone.HandoffAgent())
	assert.True(t, clone.TryAgentHandoff("third"))
	assert.Equal(t, "other", fork.HandoffAgent())
}

func TestSessionRouteAgentStateIncrementsGeneration(t *testing.T) {
	t.Parallel()

	sess := New()
	agent, gen0 := sess.RouteAgentState()
	assert.Empty(t, agent)
	assert.Zero(t, gen0)

	sess.SetRouteAgent("specialist")
	agent, gen1 := sess.RouteAgentState()
	assert.Equal(t, "specialist", agent)
	assert.Greater(t, gen1, gen0)

	// Re-setting the same name or clearing still advances generation so callers
	// can detect intervening transitions (e.g. specialist -> analyst -> specialist).
	sess.SetRouteAgent("specialist")
	agent, gen2 := sess.RouteAgentState()
	assert.Equal(t, "specialist", agent)
	assert.Greater(t, gen2, gen1)

	sess.SetRouteAgent("")
	agent, gen3 := sess.RouteAgentState()
	assert.Empty(t, agent)
	assert.Greater(t, gen3, gen2)
}
