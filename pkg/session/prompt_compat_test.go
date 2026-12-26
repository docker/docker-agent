package session_test

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tools"
)

func TestSessionPromptMethodCompatibility(t *testing.T) {
	t.Parallel()

	// Compile-time check for the original *session.Session prompt method set.
	type promptSession interface {
		GetMessages(a *agent.Agent, extraSystemMessages ...chat.Message) []chat.Message
		GetMessagesWithoutInstructionContext(a *agent.Agent, extraSystemMessages ...chat.Message) []chat.Message
		GetMessagesAndLastSummary(a *agent.Agent, extraSystemMessages ...chat.Message) ([]chat.Message, string)
		GetMessagesAndItemCount(a *agent.Agent) ([]chat.Message, int)
		GetMessagesWithInstructionContext(a *agent.Agent, state *session.InstructionContextState) ([]chat.Message, int)
	}
	var _ promptSession = (*session.Session)(nil)

	a := agent.New("root", "system instruction")
	s := session.New(session.WithUserMessage("hello"))
	require.True(t, s.PrepareInstructionContext([]session.InstructionSource{{
		Key:       "env",
		Label:     "Environment",
		Content:   "project instructions",
		Available: true,
	}}))
	s.Messages = append(s.Messages, session.Item{
		Summary: "earlier summary",
		Compaction: &chat.CompactionResult{
			Provider: "anthropic",
			Block:    json.RawMessage(`"opaque-block"`),
		},
	})
	s.AddMessage(session.UserMessage("follow-up"))

	extra := chat.Message{Role: chat.MessageRoleSystem, Content: "turn-scoped extra"}

	containsText := func(msgs []chat.Message, needle string) bool {
		for _, m := range msgs {
			if strings.Contains(m.Content, needle) {
				return true
			}
		}
		return false
	}

	msgs := s.GetMessages(a, extra)
	require.NotEmpty(t, msgs)
	assert.Equal(t, "system instruction", msgs[0].Content)
	assert.True(t, containsText(msgs, "project instructions"), "GetMessages should include saved instruction context")

	msgsWithSummary, summary := s.GetMessagesAndLastSummary(a, extra)
	assert.Equal(t, "earlier summary", summary)
	assert.Len(t, msgsWithSummary, len(msgs))
	assert.True(t, containsText(msgsWithSummary, "project instructions"))

	var sawCompaction bool
	for _, m := range msgsWithSummary {
		if m.Compaction != nil && string(m.Compaction.Block) == `"opaque-block"` {
			sawCompaction = true
		}
	}
	assert.True(t, sawCompaction, "prompt summary message should retain native compaction payload")

	legacy := s.GetMessagesWithoutInstructionContext(a, extra)
	assert.False(t, containsText(legacy, "project instructions"), "GetMessagesWithoutInstructionContext should exclude saved instruction context")

	msgsWithCount, count := s.GetMessagesAndItemCount(a)
	assert.Equal(t, 3, count)
	assert.NotEmpty(t, msgsWithCount)
	assert.True(t, containsText(msgsWithCount, "project instructions"))

	snap := s.InstructionContextSnapshot()
	require.NotNil(t, snap)
	msgsExplicit, countExplicit := s.GetMessagesWithInstructionContext(a, snap)
	assert.Equal(t, count, countExplicit)
	assert.Len(t, msgsExplicit, len(msgsWithCount))
	assert.True(t, containsText(msgsExplicit, "project instructions"), "GetMessagesWithInstructionContext should include explicit instruction snapshot")
}

type callbackInstructionToolSet struct {
	onInstructions func() string
}

func (c *callbackInstructionToolSet) Tools(context.Context) ([]tools.Tool, error) { return nil, nil }

func (c *callbackInstructionToolSet) Instructions() string { return c.onInstructions() }

func TestSessionGetMessagesCollectsInvariantInstructionsBeforeSnapshot(t *testing.T) {
	t.Parallel()

	s := session.New(session.WithUserMessage("initial"))
	ts := &callbackInstructionToolSet{
		onInstructions: func() string {
			s.AddMessage(session.UserMessage("appended-during-instructions"))
			return "toolset instruction"
		},
	}
	a := agent.New("root", "system instruction", agent.WithToolSets(ts))

	msgs, count := s.GetMessagesAndItemCount(a)
	assert.Equal(t, 2, count)

	var contents []string
	for _, m := range msgs {
		contents = append(contents, m.Content)
	}
	assert.Contains(t, contents, "toolset instruction")
	assert.Contains(t, contents, "initial")
	assert.Contains(t, contents, "appended-during-instructions")
}

func TestSessionSafetyPolicyTypeAndLiteralCompatibility(t *testing.T) {
	t.Parallel()

	typ := reflect.TypeFor[session.SafetyPolicy]()
	assert.Equal(t, "github.com/docker/docker-agent/pkg/session", typ.PkgPath())
	assert.Equal(t, "SafetyPolicy", typ.Name())

	perms := &session.PermissionsConfig{Allow: []string{"read_file"}}
	s := session.Session{
		ToolsApproved:     true,
		SafetyPolicy:      session.SafetyPolicyBalanced,
		PriorSafetyPolicy: session.SafetyPolicyStrict,
		Permissions:       perms,
	}
	assert.True(t, s.ToolsApproved)
	assert.Equal(t, session.SafetyPolicyBalanced, s.GetSafetyPolicy())
	assert.Equal(t, session.SafetyPolicyStrict, s.GetPriorSafetyPolicy())
	assert.Equal(t, perms, s.ClonePermissions())
}

func TestLatestSummaryWindowSharedWithCompactionInput(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	compaction := &chat.CompactionResult{Provider: "anthropic", Block: json.RawMessage(`"signed"`)}
	items := []session.Item{
		session.NewMessageItem(session.UserMessage("old-0")),
		session.NewMessageItem(session.UserMessage("kept-1")),
		{
			Summary:        "summary text",
			FirstKeptEntry: 1,
			Compaction:     compaction,
		},
		session.NewMessageItem(session.UserMessage("after-3")),
	}

	w := session.LatestSummaryWindow(items, now)
	assert.Equal(t, 2, w.Index)
	assert.Equal(t, 1, w.StartIndex)
	assert.Equal(t, "summary text", w.Summary)
	assert.Equal(t, session.SummaryMessageContent("summary text"), w.Message.Content)
	assert.Equal(t, now.Format(time.RFC3339), w.Message.CreatedAt)
	assert.Equal(t, compaction, w.Message.Compaction)

	s := &session.Session{Messages: items}
	compMsgs, indices, itemCount := s.CompactionInput()
	assert.Equal(t, len(items), itemCount)
	require.Len(t, compMsgs, 3)
	assert.Equal(t, []int{2, 1, 3}, indices)
	assert.Nil(t, compMsgs[0].Compaction, "CompactionInput must strip native compaction data")
	assert.Equal(t, "kept-1", compMsgs[1].Content)
	assert.Equal(t, "after-3", compMsgs[2].Content)
}
