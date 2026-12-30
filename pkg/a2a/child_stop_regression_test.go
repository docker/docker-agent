package a2a

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	dagent "github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/modelsdev"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/skills"
	"github.com/docker/docker-agent/pkg/team"
	"github.com/docker/docker-agent/pkg/tools"
	skillstool "github.com/docker/docker-agent/pkg/tools/builtin/skills"
	"github.com/docker/docker-agent/pkg/tools/builtin/transfertask"
)

type scriptedModel struct {
	mockProvider

	calls   atomic.Int32
	streams []func() *mockStream
}

func (p *scriptedModel) CreateChatCompletionStream(context.Context, []chat.Message, []tools.Tool) (chat.MessageStream, error) {
	n := int(p.calls.Add(1)) - 1
	return p.streams[min(n, len(p.streams)-1)](), nil
}

func transferStream() *mockStream {
	return &mockStream{responses: []chat.MessageStreamResponse{
		{Choices: []chat.MessageStreamChoice{{Delta: chat.MessageDelta{ToolCalls: []tools.ToolCall{{
			ID: "call_1", Type: "function",
			Function: tools.FunctionCall{Name: "transfer_task", Arguments: `{"agent":"helper","task":"find it","expected_output":"text"}`},
		}}}}}},
		{Choices: []chat.MessageStreamChoice{{FinishReason: chat.FinishReasonToolCalls}}, Usage: &chat.Usage{InputTokens: 1, OutputTokens: 1}},
	}}
}

func runTeam(t *testing.T, rootStreams ...func() *mockStream) (final string, rootCalls int32) {
	t.Helper()

	rootModel := &scriptedModel{mockProvider: mockProvider{id: modelsdev.NewID("test", "mock-model")}, streams: rootStreams}
	helperModel := &scriptedModel{
		mockProvider: mockProvider{id: modelsdev.NewID("test", "mock-model")},
		streams:      []func() *mockStream{func() *mockStream { return answerStream("helper notes") }},
	}
	helper := dagent.New("helper", "helper", dagent.WithModel(helperModel), dagent.WithDescription("helper"))
	root := dagent.New("root", "root", dagent.WithModel(rootModel), dagent.WithToolSets(transfertask.New()), dagent.WithSubAgents(helper))
	tm := team.New(team.WithAgents(root, helper))

	events := collectRunEvents(newFakeInvocationContext(t.Context(), "repro-"+t.Name(), "question"), tm, root, session.NewInMemorySessionStore(), session.SafetyPolicyAutonomous)
	for _, e := range events {
		require.NoError(t, e.err)
		if e.event.TurnComplete {
			final = eventText(t, e.event)
		}
	}
	return final, rootModel.calls.Load()
}

func TestBugControlNoSubAgent(t *testing.T) {
	t.Parallel()
	final, calls := runTeam(t, func() *mockStream { return answerStream("root final answer") })
	assert.EqualValues(t, 1, calls)
	assert.Contains(t, final, "root final answer")
}

func TestBugSubAgentStopDoesNotEndTask(t *testing.T) {
	t.Parallel()
	final, calls := runTeam(t, transferStream, func() *mockStream { return answerStream("root final answer") })
	assert.EqualValues(t, 2, calls, "root must be called again with the helper's result")
	assert.Contains(t, final, "root final answer")
}

// One agent, no sub-agents: a skill with "context: fork" runs in a sub-session.
func TestBugForkSkillStopDoesNotEndTask(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	file := filepath.Join(dir, "SKILL.md")
	require.NoError(t, os.WriteFile(file, []byte("---\nname: review\ndescription: review\ncontext: fork\n---\nReview it.\n"), 0o600))

	model := &scriptedModel{mockProvider: mockProvider{id: modelsdev.NewID("test", "mock-model")}, streams: []func() *mockStream{
		func() *mockStream {
			return &mockStream{responses: []chat.MessageStreamResponse{
				{Choices: []chat.MessageStreamChoice{{Delta: chat.MessageDelta{ToolCalls: []tools.ToolCall{{
					ID: "call_1", Type: "function",
					Function: tools.FunctionCall{Name: "run_skill", Arguments: `{"name":"review","task":"check"}`},
				}}}}}},
				{Choices: []chat.MessageStreamChoice{{FinishReason: chat.FinishReasonToolCalls}}, Usage: &chat.Usage{InputTokens: 1, OutputTokens: 1}},
			}}
		},
		func() *mockStream { return answerStream("skill notes") },
		func() *mockStream { return answerStream("root final answer") },
	}}
	ts := skillstool.New([]skills.Skill{{Name: "review", Description: "review", FilePath: file, BaseDir: dir, Context: "fork", Local: true}}, dir)
	root := dagent.New("root", "root", dagent.WithModel(model), dagent.WithToolSets(ts))
	tm := team.New(team.WithAgents(root))

	var final string
	for _, e := range collectRunEvents(newFakeInvocationContext(t.Context(), "repro-skill", "question"), tm, root, session.NewInMemorySessionStore(), session.SafetyPolicyAutonomous) {
		require.NoError(t, e.err)
		if e.event.TurnComplete {
			final = eventText(t, e.event)
		}
	}
	assert.EqualValues(t, 3, model.calls.Load(), "root, skill, then root again")
	assert.Contains(t, final, "root final answer")
}

func TestChildModelErrorDoesNotEndTask(t *testing.T) {
	t.Parallel()
	rootModel := &scriptedModel{mockProvider: mockProvider{id: modelsdev.NewID("test", "mock-model")}, streams: []func() *mockStream{
		transferStream, func() *mockStream { return answerStream("root final answer") },
	}}
	helperModel := &mockProvider{id: modelsdev.NewID("test", "mock-model"), err: errors.New("helper unavailable")}
	helper := dagent.New("helper", "helper", dagent.WithModel(helperModel), dagent.WithDescription("helper"))
	root := dagent.New("root", "root", dagent.WithModel(rootModel), dagent.WithToolSets(transfertask.New()), dagent.WithSubAgents(helper))
	tm := team.New(team.WithAgents(root, helper))
	var final string
	for _, e := range collectRunEvents(newFakeInvocationContext(t.Context(), "child-error", "question"), tm, root, session.NewInMemorySessionStore(), session.SafetyPolicyAutonomous) {
		require.NoError(t, e.err)
		if e.event.TurnComplete {
			final = eventText(t, e.event)
		}
	}
	assert.EqualValues(t, 2, rootModel.calls.Load())
	assert.Contains(t, final, "root final answer")
}
