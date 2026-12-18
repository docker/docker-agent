package runtime

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/team"
	"github.com/docker/docker-agent/pkg/tools"
)

// answeringProvider replies "answer N" to the Nth call and records the
// messages each call received.
type answeringProvider struct {
	*delegationFuncProvider

	mu    sync.Mutex
	calls [][]chat.Message
}

func newAnsweringProvider() *answeringProvider {
	p := &answeringProvider{}
	p.delegationFuncProvider = &delegationFuncProvider{
		id: "test/mock-model",
		fn: func(_ context.Context, messages []chat.Message, _ []tools.Tool) (chat.MessageStream, error) {
			p.mu.Lock()
			defer p.mu.Unlock()
			p.calls = append(p.calls, messages)
			return newStreamBuilder().AddContent(fmt.Sprintf("answer %d", len(p.calls))).AddStopWithUsage(10, 5).Build(), nil
		},
	}
	return p
}

func (p *answeringProvider) call(t *testing.T, i int) []chat.Message {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	require.Greater(t, len(p.calls), i)
	return p.calls[i]
}

func newPersistentTeamRuntime(t *testing.T, persistent bool, opts ...Opt) (*LocalRuntime, *answeringProvider) {
	t.Helper()
	prov := newAnsweringProvider()
	designer := agent.New("designer", "Designer agent", agent.WithModel(prov), agent.WithPersistentSession(persistent))
	root := agent.New("root", "Root agent", agent.WithModel(&mockProvider{id: "test/mock-model", stream: &mockStream{}}))
	agent.WithSubAgents(designer)(root)

	opts = append([]Opt{WithSessionCompaction(false), WithModelStore(mockModelStore{})}, opts...)
	rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root, designer)), opts...)
	require.NoError(t, err)
	return rt, prov
}

func taskToolCall(target, task string) tools.ToolCall {
	return tools.ToolCall{
		ID:   "call_" + task,
		Type: "function",
		Function: tools.FunctionCall{
			Name:      "transfer_task",
			Arguments: fmt.Sprintf(`{"agent":%q,"task":%q,"expected_output":"a design"}`, target, task),
		},
	}
}

func transferTask(t *testing.T, rt *LocalRuntime, sess *session.Session, task string) *tools.ToolCallResult {
	t.Helper()
	evts := make(chan Event, 256)
	result, err := rt.handleTaskTransfer(t.Context(), sess, taskToolCall("designer", task), NewChannelSink(evts), rt.resolveSessionAgent(sess))
	close(evts)
	require.NoError(t, err)
	require.NotNil(t, result)
	return result
}

func subSessions(s *session.Session) []*session.Session {
	var subs []*session.Session
	for _, item := range s.MessagesSnapshot() {
		if item.SubSession != nil {
			subs = append(subs, item.SubSession)
		}
	}
	return subs
}

func contents(messages []chat.Message) []string {
	out := make([]string, len(messages))
	for i, m := range messages {
		out[i] = m.Content
	}
	return out
}

func TestTransferTask_PersistentSessionContinuesHistory(t *testing.T) {
	t.Parallel()

	rt, prov := newPersistentTeamRuntime(t, true)
	sess := session.New(session.WithUserMessage("Test"), session.WithToolsApproved(true))

	first := transferTask(t, rt, sess, "draft the landing page")
	require.False(t, first.IsError, first.Output)
	assert.Equal(t, "answer 1", first.Output)

	second := transferTask(t, rt, sess, "make the header blue")
	require.False(t, second.IsError, second.Output)
	assert.Equal(t, "answer 2", second.Output)

	subs := subSessions(sess)
	require.Len(t, subs, 1, "the second transfer must continue the first sub-session")
	child := subs[0]
	assert.Equal(t, "designer", child.AttributesSnapshot()[persistentSubSessionAttribute])
	assert.Equal(t, "answer 2", child.GetLastAssistantMessageContent())

	sent := prov.call(t, 1)
	firstTask := slices.IndexFunc(sent, func(m chat.Message) bool {
		return m.Role == chat.MessageRoleSystem && strings.Contains(m.Content, "draft the landing page")
	})
	assert.GreaterOrEqual(t, firstTask, 0, "the original task stays in the system prompt")
	history := contents(sent)
	assert.Contains(t, history, "answer 1", "the agent must see its earlier answer")
	require.Equal(t, chat.MessageRoleUser, sent[len(sent)-1].Role)
	followUp := history[len(history)-1]
	assert.Contains(t, followUp, "<task>\nmake the header blue\n</task>")
	assert.Contains(t, followUp, "<expected_output>\na design\n</expected_output>")
	assert.NotContains(t, followUp, "draft the landing page")

	var firstAnswers int
	for _, m := range sess.GetAllMessages() {
		if m.Message.Content == "answer 1" {
			firstAnswers++
		}
	}
	assert.Equal(t, 1, firstAnswers, "the resumed sub-session must not be attached twice")
}

func TestTransferTask_WithoutPersistentSessionStartsFresh(t *testing.T) {
	t.Parallel()

	rt, prov := newPersistentTeamRuntime(t, false)
	sess := session.New(session.WithUserMessage("Test"), session.WithToolsApproved(true))

	require.False(t, transferTask(t, rt, sess, "draft the landing page").IsError)
	require.False(t, transferTask(t, rt, sess, "make the header blue").IsError)

	subs := subSessions(sess)
	require.Len(t, subs, 2)
	assert.NotEqual(t, subs[0].ID, subs[1].ID)
	assert.NotContains(t, subs[1].AttributesSnapshot(), persistentSubSessionAttribute)
	assert.NotContains(t, contents(prov.call(t, 1)), "answer 1")
}

func TestTransferTask_PersistentSessionRejectsConcurrentTransfer(t *testing.T) {
	t.Parallel()

	rt, _ := newPersistentTeamRuntime(t, true)
	sess := session.New(session.WithUserMessage("Test"), session.WithToolsApproved(true))

	release, ok := rt.persistentTransfers.claim(sess.ID, "designer")
	require.True(t, ok)

	busy := transferTask(t, rt, sess, "draft the landing page")
	assert.True(t, busy.IsError)
	assert.Contains(t, busy.Output, "already working on a task in its persistent session")
	assert.Empty(t, subSessions(sess))

	other := session.New(session.WithUserMessage("Other"), session.WithToolsApproved(true))
	assert.False(t, transferTask(t, rt, other, "draft the landing page").IsError,
		"another parent session has its own persistent sub-session")

	release()
	assert.False(t, transferTask(t, rt, sess, "draft the landing page").IsError)
	_, ok = rt.persistentTransfers.claim(sess.ID, "designer")
	assert.True(t, ok, "a finished transfer must release its claim")
}

func TestTransferTask_PersistentSessionSurvivesReload(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	store := openSessionStore(t, filepath.Join(t.TempDir(), "sessions.db"))
	rt, prov := newPersistentTeamRuntime(t, true, WithSessionStore(store))

	parent := session.New(session.WithUserMessage("Test"), session.WithToolsApproved(true))
	require.NoError(t, store.AddSession(ctx, parent))
	require.False(t, transferTask(t, rt, parent, "draft the landing page").IsError)
	firstChild := subSessions(parent)[0]

	loaded, err := store.GetSession(ctx, parent.ID)
	require.NoError(t, err)
	require.False(t, transferTask(t, rt, loaded, "make the header blue").IsError)

	subs := subSessions(loaded)
	require.Len(t, subs, 1)
	assert.Equal(t, firstChild.ID, subs[0].ID)
	assert.Equal(t, "designer", subs[0].AgentName, "the resumed session must be pinned again")
	assert.Contains(t, contents(prov.call(t, 1)), "answer 1")

	reloaded, err := store.GetSession(ctx, parent.ID)
	require.NoError(t, err)
	subs = subSessions(reloaded)
	require.Len(t, subs, 1, "the store must keep one link to the resumed sub-session")
	assert.Equal(t, firstChild.ID, subs[0].ID)
	assert.Equal(t, "answer 2", subs[0].GetLastAssistantMessageContent())
	var answers []string
	for _, m := range subs[0].GetAllMessages() {
		if m.Message.Role == chat.MessageRoleAssistant {
			answers = append(answers, m.Message.Content)
		}
	}
	assert.Equal(t, []string{"answer 1", "answer 2"}, answers)
}

func TestNewSubSession_PersistentMarkerIsNotInherited(t *testing.T) {
	t.Parallel()

	child := agent.New("child", "Child agent")
	parent := session.New(session.WithAttributes(map[string]string{
		persistentSubSessionAttribute: "designer",
		"tenant":                      "acme",
	}))

	plain := newSubSession(parent, SubSessionConfig{AgentName: "child", Task: "t"}, child)
	assert.NotContains(t, plain.AttributesSnapshot(), persistentSubSessionAttribute)
	assert.Equal(t, "acme", plain.AttributesSnapshot()["tenant"])

	persistent := newSubSession(parent, SubSessionConfig{AgentName: "child", Task: "t", Persistent: true}, child)
	assert.Equal(t, "child", persistent.AttributesSnapshot()[persistentSubSessionAttribute])
}

func TestBuildFollowUpTaskMessage(t *testing.T) {
	t.Parallel()

	msg := buildFollowUpTaskMessage("add a footer", "", []string{"/work/brief.md"})
	assert.Contains(t, msg, "Build on your earlier work")
	assert.Contains(t, msg, "<task>\nadd a footer\n</task>")
	assert.NotContains(t, msg, "<expected_output>")
	assert.Contains(t, msg, "- /work/brief.md")
}
