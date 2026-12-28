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

func TestResumeCopy(t *testing.T) {
	t.Parallel()

	s := New(
		WithUserMessage("hi"),
		WithAgentHandoffs(),
		WithSafetyPolicy(SafetyPolicyAutonomous),
		WithExcludedTools([]string{"run_skill"}),
	)
	require.True(t, s.TryAgentHandoff("specialist"))

	resumed := s.ResumeCopy(WithAgentName("designer"), WithMaxIterations(7), WithToolsApproved(false), WithSafetyPolicy(""))
	assert.Equal(t, s.ID, resumed.ID)
	assert.Len(t, resumed.Messages, 1)
	assert.Equal(t, "designer", resumed.AgentName)
	assert.Equal(t, 7, resumed.MaxIterations)
	assert.Empty(t, resumed.HandoffAgent())
	assert.False(t, resumed.AllowsAgentHandoffs())
	assert.Empty(t, resumed.GetSafetyPolicy())
	assert.Empty(t, resumed.ExcludedTools)

	assert.Equal(t, "specialist", s.HandoffAgent(), "the original must not change")
	assert.Equal(t, SafetyPolicyAutonomous, s.GetSafetyPolicy())
	assert.Equal(t, SafetyPolicyStrict, s.ResumeCopy(WithSafetyPolicy(SafetyPolicyStrict)).GetSafetyPolicy())
}

func TestResumeCopy_LateSubSessionsReachLatestCopy(t *testing.T) {
	t.Parallel()

	orig := New(WithID("child"))
	first := orig.ResumeCopy()
	orig.AddLiveSubSession(costedChild("bg-1", 0.01))
	second := first.ResumeCopy()
	orig.AddLiveSubSession(costedChild("bg-2", 0.02))

	assert.Empty(t, orig.Messages)
	assert.Len(t, first.Messages, 1, "bg-1 arrived before the second resume")
	require.Len(t, second.Messages, 2)
	assert.Equal(t, "bg-1", second.Messages[0].SubSession.ID)
	assert.Equal(t, "bg-2", second.Messages[1].SubSession.ID)
}

func TestLastAssistantMessageContentFrom(t *testing.T) {
	t.Parallel()

	assistant := func(content string) *Message {
		return &Message{Message: chat.Message{Role: chat.MessageRoleAssistant, Content: content, Usage: &chat.Usage{OutputTokens: 1}}}
	}
	s := New()
	s.AddMessage(assistant("old answer"))
	start := s.AddMessage(UserMessage("follow-up"))
	assert.Empty(t, s.LastAssistantMessageContentFrom(start))

	s.AddMessage(assistant(""))
	assert.Empty(t, s.LastAssistantMessageContentFrom(start), "a usage-only record must not expose the old answer")
	assert.Equal(t, "old answer", s.GetLastAssistantMessageContent())

	s.AddMessage(assistant("new answer"))
	s.AddMessage(assistant(""))
	assert.Equal(t, "new answer", s.LastAssistantMessageContentFrom(start))
	assert.Empty(t, s.LastAssistantMessageContentFrom(len(s.Messages)+1))
}
