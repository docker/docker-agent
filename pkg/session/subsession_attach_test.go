package session

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/chat"
)

func costedChild(id string, cost float64) *Session {
	child := New(WithID(id))
	child.AddMessage(&Message{Message: chat.Message{Role: chat.MessageRoleAssistant, Content: "done", Cost: cost}})
	return child
}

func TestAddLiveSubSession_ReattachingMarksEmbeddedChildLive(t *testing.T) {
	t.Parallel()

	parent := New(WithID("parent"))
	child := costedChild("child", 0.05)
	parent.AddSubSession(child)
	require.InDelta(t, 0.05, parent.EmbeddedSubSessionCost(), 1e-9)

	parent.AddLiveSubSession(child)
	require.Len(t, parent.Messages, 1, "a reattached child keeps its single item")
	assert.Zero(t, parent.EmbeddedSubSessionCost(), "a resumed child reports its cost through live events")
	assert.InDelta(t, 0.05, parent.TotalCost(), 1e-9)

	parent.AddLiveSubSession(child)
	assert.Len(t, parent.Messages, 1)
}

func TestAddSubSession_ReplacesSameIDInPlace(t *testing.T) {
	t.Parallel()

	parent := New(WithID("parent"), WithUserMessage("start"))
	parent.AddSubSession(costedChild("child", 0.05))
	parent.AddMessage(UserMessage("after"))

	updated := costedChild("child", 0.07)
	parent.AddSubSession(updated)
	require.Len(t, parent.Messages, 3)
	assert.Same(t, updated, parent.Messages[1].SubSession, "the child keeps its position")
	assert.InDelta(t, 0.07, parent.EmbeddedSubSessionCost(), 1e-9)

	parent.AddSubSession(New())
	parent.AddSubSession(New())
	assert.Len(t, parent.Messages, 5, "distinct children are all attached")
}

func TestLatestSubSession(t *testing.T) {
	t.Parallel()

	parent := New(WithID("parent"))
	assert.Nil(t, parent.LatestSubSession(func(*Session) bool { return true }))

	first := New(WithID("first"), WithAttributes(map[string]string{"agent": "designer"}))
	other := New(WithID("other"), WithAttributes(map[string]string{"agent": "developer"}))
	second := New(WithID("second"), WithAttributes(map[string]string{"agent": "designer"}))
	parent.AddLiveSubSession(first)
	parent.AddLiveSubSession(other)
	parent.AddMessage(UserMessage("between"))
	parent.AddLiveSubSession(second)

	isDesigner := func(s *Session) bool { return s.AttributesSnapshot()["agent"] == "designer" }
	assert.Same(t, second, parent.LatestSubSession(isDesigner))
	assert.Same(t, other, parent.LatestSubSession(func(s *Session) bool { return s.AttributesSnapshot()["agent"] == "developer" }))
	assert.Nil(t, parent.LatestSubSession(func(s *Session) bool { return s.AttributesSnapshot()["agent"] == "reviewer" }))
}

func TestApply(t *testing.T) {
	t.Parallel()

	s := New(WithUserMessage("hi"))
	s.Apply(WithAgentName("designer"), WithMaxIterations(7), WithSafetyPolicy(SafetyPolicyStrict))
	assert.Equal(t, "designer", s.AgentName)
	assert.Equal(t, 7, s.MaxIterations)
	assert.Equal(t, SafetyPolicyStrict, s.SafetyPolicy)
	assert.Len(t, s.Messages, 1)
}
