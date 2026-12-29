package prompt_test

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/prompt"
	"github.com/docker/docker-agent/pkg/session"
)

func nativeCompaction() *chat.CompactionResult {
	return &chat.CompactionResult{
		Summary:  "native summary",
		Block:    json.RawMessage(`{"type":"compaction","content":"opaque"}`),
		Provider: "anthropic",
		Model:    "claude-test",
		Usage:    chat.Usage{InputTokens: 10, OutputTokens: 2},
	}
}

func TestSummaryMessageCarriesCompaction(t *testing.T) {
	t.Parallel()

	sess := session.New(session.WithMessages([]session.Item{
		session.NewMessageItem(session.UserMessage("old")),
		{Summary: "native summary", FirstKeptEntry: 1, Compaction: nativeCompaction()},
		session.NewMessageItem(session.UserMessage("new")),
	}))
	a := agent.New("test", "instruction")

	messages := prompt.Messages(sess, a)
	var summaryMsg *chat.Message
	for i := range messages {
		if messages[i].Compaction != nil {
			summaryMsg = &messages[i]
		}
	}
	require.NotNil(t, summaryMsg)
	assert.Equal(t, chat.MessageRoleUser, summaryMsg.Role)
	assert.Equal(t, session.SummaryMessageContent("native summary"), summaryMsg.Content, "text stays readable for non-native providers")
	assert.NotNil(t, summaryMsg.ReplayableCompaction("anthropic"))
	assert.Nil(t, summaryMsg.ReplayableCompaction("openai"))

	summaryMsg.Compaction.Block[0] = 'X'
	assert.Equal(t, byte('{'), sess.Messages[1].Compaction.Block[0])

	input, _, _ := sess.CompactionInput()
	require.NotEmpty(t, input)
	assert.Equal(t, session.SummaryMessageContent("native summary"), input[0].Content)
	assert.Nil(t, input[0].Compaction, "the LLM strategy summarizes the readable text, never a foreign signed block")
}

func TestEditedSummaryIsNotReplayed(t *testing.T) {
	t.Parallel()

	compaction := nativeCompaction()
	sess := session.New(session.WithMessages([]session.Item{
		{Summary: "edited by user", FirstKeptEntry: 0, Compaction: compaction},
	}))
	a := agent.New("test", "instruction")

	for _, msg := range prompt.Messages(sess, a) {
		if msg.Compaction == nil {
			continue
		}
		assert.Equal(t, session.SummaryMessageContent("edited by user"), msg.Content)
		assert.Nil(t, msg.ReplayableCompaction("anthropic"), "a summary edited after compaction must not resurrect the original block")
		return
	}
	t.Fatal("expected the prompt to carry the summary message")
}

func TestBuildItemCountMatchesSnapshot(t *testing.T) {
	t.Parallel()

	sess := session.New(session.WithMessages([]session.Item{
		session.NewMessageItem(session.UserMessage("a")),
		session.NewMessageItem(&session.Message{Message: chat.Message{Role: chat.MessageRoleAssistant, Content: "b"}}),
	}))
	a := agent.New("test", "instruction")

	built := prompt.Build(sess, a)
	assert.Equal(t, 2, built.ItemCount)
	assert.Equal(t, prompt.Messages(sess, a), built.Messages)

	sess.AddMessage(session.UserMessage("late"))
	sess.ApplyCompaction(1, 0, session.Item{Summary: "s", FirstKeptEntry: built.ItemCount})
	var conversation []string
	for _, msg := range prompt.Messages(sess, a) {
		if msg.Role != chat.MessageRoleSystem {
			conversation = append(conversation, msg.Content)
		}
	}
	assert.Equal(t, []string{session.SummaryMessageContent("s"), "late"}, conversation)
}
