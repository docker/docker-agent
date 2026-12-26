package session

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/tools"
)

type instructedToolSet struct{ instructions string }

func (s *instructedToolSet) Tools(context.Context) ([]tools.Tool, error) { return nil, nil }
func (s *instructedToolSet) Instructions() string                        { return s.instructions }

func declared(name, description string) tools.Tool {
	return tools.Tool{Name: name, Description: description, Parameters: map[string]any{"type": "object"}}
}

func TestPreparePrompt(t *testing.T) {
	t.Parallel()
	read, write := declared("read", "Read"), declared("write", "Write")
	high := &EffortObservation{Level: "high", Appendable: true}

	// started has had one answer to the prompt {read, high}.
	started := func(t *testing.T, a *agent.Agent) *Session {
		t.Helper()
		sess := New(WithUserMessage("u1"))
		require.True(t, sess.PreparePrompt(PromptObservation{Agent: a, Tools: []tools.Tool{read}, Effort: high}))
		sess.AddMessage(NewAgentMessage("root", &chat.Message{Role: chat.MessageRoleAssistant, Content: "a1"}))
		sess.AddMessage(UserMessage("u2"))
		return sess
	}

	t.Run("nothing changed", func(t *testing.T) {
		t.Parallel()
		a := agent.New("root", "base")
		assert.False(t, started(t, a).PreparePrompt(PromptObservation{Agent: a, Tools: []tools.Tool{read}, Effort: high}))
	})

	t.Run("tools and effort are appended", func(t *testing.T) {
		t.Parallel()
		a := agent.New("root", "base")
		sess := started(t, a)
		require.True(t, sess.PreparePrompt(PromptObservation{Agent: a, Tools: []tools.Tool{write}, Effort: &EffortObservation{Level: "low", Appendable: true}}))
		messages := sess.GetMessages(a)
		require.Len(t, messages, 5)
		assert.Equal(t, "read", messages[0].PromptUpdate.ToolsAdded[0].Name)
		assert.Equal(t, "high", messages[0].PromptUpdate.Effort)
		update := messages[4]
		assert.True(t, update.IsPromptUpdate())
		assert.Empty(t, update.Content)
		assert.Equal(t, "write", update.PromptUpdate.ToolsAdded[0].Name)
		assert.Equal(t, []string{"read"}, update.PromptUpdate.ToolsRemoved)
		assert.Equal(t, "low", update.PromptUpdate.Effort)
	})

	t.Run("a model without effort leaves it alone", func(t *testing.T) {
		t.Parallel()
		a := agent.New("root", "base")
		assert.False(t, started(t, a).PreparePrompt(PromptObservation{Agent: a, Tools: []tools.Tool{read}}))
	})

	t.Run("toolset instructions are frozen and updated", func(t *testing.T) {
		t.Parallel()
		set := &instructedToolSet{instructions: "one"}
		a := agent.New("root", "base", agent.WithToolSets(set))
		sess := started(t, a)
		set.instructions = "two"
		require.True(t, sess.PreparePrompt(PromptObservation{Agent: a, Tools: []tools.Tool{read}, Effort: high}))
		messages := sess.GetMessages(a)
		assert.Equal(t, "one", messages[1].Content)
		assert.Contains(t, messages[len(messages)-1].Content, "two")
		set.instructions = ""
		require.True(t, sess.PreparePrompt(PromptObservation{Agent: a, Tools: []tools.Tool{read}, Effort: high}))
		messages = sess.GetMessages(a)
		assert.Contains(t, messages[len(messages)-1].Content, "no longer applies")
	})

	for name, tc := range map[string]struct {
		change func(*Session)
		next   PromptObservation
	}{
		"another agent":      {next: PromptObservation{Agent: agent.New("other", "base"), Tools: []tools.Tool{read}, Effort: high}},
		"agent instructions": {next: PromptObservation{Agent: agent.New("root", "rewritten"), Tools: []tools.Tool{read}, Effort: high}},
		"tool definition":    {next: PromptObservation{Agent: agent.New("root", "base"), Tools: []tools.Tool{declared("read", "Changed")}, Effort: high}},
		"default effort":     {next: PromptObservation{Agent: agent.New("root", "base"), Tools: []tools.Tool{read}, Effort: &EffortObservation{Appendable: true}}},
		"fixed effort":       {next: PromptObservation{Agent: agent.New("root", "base"), Tools: []tools.Tool{read}, Effort: &EffortObservation{Level: "low"}}},
		"compaction": {
			change: func(s *Session) { s.ApplyCompaction(0, 0, Item{Summary: "summary"}) },
			next:   PromptObservation{Agent: agent.New("root", "base"), Tools: []tools.Tool{read}, Effort: high},
		},
		"history cut back": {
			change: func(s *Session) {
				s.InstructionContext.Updates = []InstructionUpdate{{Position: 9, Content: "lost"}}
			},
			next: PromptObservation{Agent: agent.New("root", "base"), Tools: []tools.Tool{read}, Effort: high},
		},
	} {
		t.Run(name+" starts over", func(t *testing.T) {
			t.Parallel()
			sess := started(t, agent.New("root", "base"))
			if tc.change != nil {
				tc.change(sess)
			}
			require.True(t, sess.PreparePrompt(tc.next))
			state := sess.InstructionContext
			assert.Empty(t, state.Updates)
			assert.Equal(t, tc.next.Agent.Name(), state.Agent)
			assert.Equal(t, tc.next.Tools[0].Description, state.Tools[0].Description)
			assert.Equal(t, tc.next.Effort.Level, state.Effort)
			assert.False(t, sess.PreparePrompt(tc.next), "and is stable from there")
		})
	}
}
