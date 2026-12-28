package runtime

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/hooks"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/team"
	"github.com/docker/docker-agent/pkg/tools"
	agenttool "github.com/docker/docker-agent/pkg/tools/builtin/agent"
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

func (p *answeringProvider) secondCall(t *testing.T) []chat.Message {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	require.GreaterOrEqual(t, len(p.calls), 2)
	return p.calls[1]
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

	sent := prov.secondCall(t)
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
	assert.NotContains(t, contents(prov.secondCall(t)), "answer 1")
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
	assert.Contains(t, contents(prov.secondCall(t)), "answer 1")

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

// scriptedPersistentRuntime builds a root agent that delegates to a
// persistent designer, whose Nth model call is answered by respond(N).
func scriptedPersistentRuntime(t *testing.T, respond func(call int) chat.MessageStream, designerOpts []agent.Opt, opts ...Opt) *LocalRuntime {
	t.Helper()
	var mu sync.Mutex
	calls := 0
	prov := &delegationFuncProvider{
		id: "test/mock-model",
		fn: func(context.Context, []chat.Message, []tools.Tool) (chat.MessageStream, error) {
			mu.Lock()
			defer mu.Unlock()
			calls++
			return respond(calls), nil
		},
	}
	designerOpts = append([]agent.Opt{agent.WithModel(prov), agent.WithPersistentSession(true)}, designerOpts...)
	designer := agent.New("designer", "Designer agent", designerOpts...)
	root := agent.New("root", "Root agent",
		agent.WithModel(&mockProvider{id: "test/mock-model", stream: &mockStream{}}),
		agent.WithHooks(&hooks.Config{
			SubagentStop: []hooks.Hook{{Type: hooks.HookTypeBuiltin, Command: "test_record_persistent_stop"}},
		}),
	)
	agent.WithSubAgents(designer)(root)

	opts = append([]Opt{WithSessionCompaction(false), WithModelStore(mockModelStore{})}, opts...)
	rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root, designer)), opts...)
	require.NoError(t, err)
	return rt
}

func answerStream(content string) chat.MessageStream {
	return newStreamBuilder().AddContent(content).AddStopWithUsage(10, 5).Build()
}

func TestTransferTask_PersistentSessionStartsOnNamedAgentAfterHandoff(t *testing.T) {
	t.Parallel()

	for _, reload := range []bool{false, true} {
		t.Run(fmt.Sprintf("reload=%t", reload), func(t *testing.T) {
			t.Parallel()

			ctx := t.Context()
			store := openSessionStore(t, filepath.Join(t.TempDir(), "sessions.db"))
			designerProv, specialistProv := newAnsweringProvider(), newAnsweringProvider()
			designer := agent.New("designer", "Designer agent", agent.WithModel(designerProv), agent.WithPersistentSession(true))
			specialist := agent.New("specialist", "Specialist agent", agent.WithModel(specialistProv))
			root := agent.New("root", "Root agent", agent.WithModel(&mockProvider{id: "test/mock-model", stream: &mockStream{}}))
			agent.WithSubAgents(designer)(root)
			agent.WithHandoffs(specialist)(designer)
			rt, err := NewLocalRuntime(ctx, team.New(team.WithAgents(root, designer, specialist)),
				WithSessionCompaction(false), WithModelStore(mockModelStore{}), WithSessionStore(store))
			require.NoError(t, err)

			parent := session.New(session.WithUserMessage("Test"), session.WithToolsApproved(true))
			require.NoError(t, store.AddSession(ctx, parent))
			require.False(t, transferTask(t, rt, parent, "draft the landing page").IsError)
			child := subSessions(parent)[0]
			require.True(t, child.TryAgentHandoff("specialist"))
			require.Equal(t, "specialist", rt.resolveSessionAgent(child).Name())

			if reload {
				parent, err = store.GetSession(ctx, parent.ID)
				require.NoError(t, err)
			}
			second := transferTask(t, rt, parent, "make the header blue")
			require.False(t, second.IsError, second.Output)
			assert.Contains(t, contents(designerProv.secondCall(t)), "answer 1")
			assert.Empty(t, specialistProv.calls, "the follow-up must start on the named agent")
			assert.True(t, subSessions(parent)[0].AllowsAgentHandoffs(), "the new delegation may hand off again")
		})
	}
}

func TestTransferTask_PersistentSessionDropsEarlierApproval(t *testing.T) {
	t.Parallel()

	ran := 0
	write := tools.Tool{
		Name:       "write_design",
		Parameters: map[string]any{},
		Handler: func(context.Context, tools.ToolCall, tools.Runtime) (*tools.ToolCallResult, error) {
			ran++
			return tools.ResultSuccess("written"), nil
		},
	}
	rt := scriptedPersistentRuntime(t, func(call int) chat.MessageStream {
		if call%2 == 1 {
			id := fmt.Sprintf("write_%d", call)
			return newStreamBuilder().AddToolCallName(id, "write_design").AddToolCallArguments(id, "{}").AddToolCallStopWithUsage(10, 5).Build()
		}
		return answerStream("done")
	}, []agent.Opt{agent.WithToolSets(newStubToolSet(nil, []tools.Tool{write}, nil))})

	parent := session.New(session.WithUserMessage("Test"))
	require.Empty(t, parent.GetSafetyPolicy())
	transfer := func(task string, answer ResumeRequest) int {
		prompts := 0
		sink := EventSinkFunc(func(ev Event) {
			if _, ok := ev.(*ToolCallConfirmationEvent); ok {
				prompts++
				rt.Resume(t.Context(), answer)
			}
		})
		result, err := rt.handleTaskTransfer(t.Context(), parent, taskToolCall("designer", task), sink, rt.resolveSessionAgent(parent))
		require.NoError(t, err)
		require.False(t, result.IsError, result.Output)
		return prompts
	}

	assert.Equal(t, 1, transfer("draft the landing page", ResumeApproveAutonomous()))
	require.Equal(t, 1, ran)
	require.Equal(t, session.SafetyPolicyAutonomous, subSessions(parent)[0].GetSafetyPolicy())

	assert.Equal(t, 1, transfer("make the header blue", ResumeReject("no")), "the follow-up must ask again")
	assert.Equal(t, 1, ran, "the rejected call must not run")
	assert.Empty(t, subSessions(parent)[0].GetSafetyPolicy())
}

func TestTransferTask_PersistentSessionConcurrentSnapshot(t *testing.T) {
	t.Parallel()

	rt, _ := newPersistentTeamRuntime(t, true)
	sess := session.New(session.WithUserMessage("Test"), session.WithToolsApproved(true), session.WithWorkingDir(t.TempDir()),
		session.WithPermissions(&session.PermissionsConfig{Allow: []string{"read_*"}}))
	require.False(t, transferTask(t, rt, sess, "draft the landing page").IsError)

	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
				sess.Clone()
			}
		}
	})
	for i := range 10 {
		assert.False(t, transferTask(t, rt, sess, fmt.Sprintf("follow-up %d", i)).IsError)
	}
	close(stop)
	wg.Wait()
	assert.Len(t, subSessions(sess), 1)
}

func TestTransferTask_PersistentSessionEmptyFollowUpReturnsNoOldAnswer(t *testing.T) {
	t.Parallel()

	rt := scriptedPersistentRuntime(t, func(call int) chat.MessageStream {
		if call == 1 {
			return answerStream("first answer")
		}
		return newStreamBuilder().AddStopWithUsage(10, 0).Build()
	}, nil)
	var mu sync.Mutex
	var stops []string
	require.NoError(t, rt.hooksRegistry.RegisterBuiltin("test_record_persistent_stop", func(_ context.Context, in *hooks.Input, _ []string) (*hooks.Output, error) {
		mu.Lock()
		defer mu.Unlock()
		stops = append(stops, in.StopResponse)
		return nil, nil
	}))
	rt.buildHooksExecutors()
	sess := session.New(session.WithUserMessage("Test"), session.WithToolsApproved(true))

	assert.Equal(t, "first answer", transferTask(t, rt, sess, "draft the landing page").Output)
	second := transferTask(t, rt, sess, "make the header blue")
	assert.False(t, second.IsError)
	assert.Empty(t, second.Output)

	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, []string{"first answer", ""}, stops)
}

func TestTransferTask_ResumedChildMovesRestoredCostOffParent(t *testing.T) {
	t.Parallel()

	rt, _ := newPersistentTeamRuntime(t, true)
	parent := session.New(session.WithUserMessage("Test"), session.WithToolsApproved(true))
	child := session.New(session.WithAttributes(map[string]string{persistentSubSessionAttribute: "designer"}))
	child.AddMessage(&session.Message{AgentName: "designer", Message: chat.Message{Role: chat.MessageRoleAssistant, Content: "done", Cost: 0.05}})
	parent.AddSubSession(child)

	costs := map[string]float64{}
	var order []string
	sink := EventSinkFunc(func(ev Event) {
		if usage, ok := ev.(*TokenUsageEvent); ok {
			costs[usage.SessionID] = usage.Usage.Cost
			order = append(order, usage.SessionID)
		}
	})
	_, err := rt.handleTaskTransfer(t.Context(), parent, taskToolCall("designer", "make the header blue"), sink, rt.resolveSessionAgent(parent))
	require.NoError(t, err)

	require.GreaterOrEqual(t, len(order), 2)
	assert.Equal(t, []string{child.ID, parent.ID}, order[:2], "the child claims its cost before the parent drops it")
	assert.InDelta(t, 0.05, costs[child.ID], 1e-9)
	assert.InDelta(t, 0, costs[parent.ID], 1e-9)
}

func TestTransferTask_PersistentSessionKeepsLateBackgroundResult(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	store := openSessionStore(t, filepath.Join(t.TempDir(), "sessions.db"))
	started, release, finished := make(chan struct{}), make(chan struct{}), make(chan struct{})
	helperProv := &delegationFuncProvider{
		id: "test/mock-model",
		fn: func(context.Context, []chat.Message, []tools.Tool) (chat.MessageStream, error) {
			close(started)
			<-release
			return answerStream("background answer"), nil
		},
	}
	var calls atomic.Int32
	designerProv := &delegationFuncProvider{
		id: "test/mock-model",
		fn: func(context.Context, []chat.Message, []tools.Tool) (chat.MessageStream, error) {
			call := calls.Add(1)
			if call == 2 {
				// The background task finishes and is stored during the resumed transfer.
				close(release)
				<-finished
			}
			return answerStream(fmt.Sprintf("answer %d", call)), nil
		},
	}
	helper := agent.New("helper", "Helper agent", agent.WithModel(helperProv))
	designer := agent.New("designer", "Designer agent", agent.WithModel(designerProv), agent.WithPersistentSession(true))
	root := agent.New("root", "Root agent", agent.WithModel(&mockProvider{id: "test/mock-model", stream: &mockStream{}}))
	agent.WithSubAgents(helper)(designer)
	agent.WithSubAgents(designer)(root)
	rt, err := NewLocalRuntime(ctx, team.New(team.WithAgents(root, designer, helper)),
		WithSessionCompaction(false), WithModelStore(mockModelStore{}), WithSessionStore(store))
	require.NoError(t, err)

	parent := session.New(session.WithUserMessage("Test"), session.WithToolsApproved(true))
	require.NoError(t, store.AddSession(ctx, parent))
	require.False(t, transferTask(t, rt, parent, "draft the landing page").IsError)
	child := subSessions(parent)[0]

	var background *agenttool.RunResult
	go func() {
		defer close(finished)
		background = rt.RunAgent(ctx, agenttool.RunParams{AgentName: "helper", Task: "collect assets", ParentSession: child})
	}()
	<-started
	second := transferTask(t, rt, parent, "make the header blue")
	require.False(t, second.IsError, second.Output)
	<-finished
	require.Empty(t, background.ErrMsg)
	assert.Equal(t, "background answer", background.Result)

	assertHistories := func(t *testing.T, parent *session.Session) {
		t.Helper()
		subs := subSessions(parent)
		require.Len(t, subs, 1)
		resumed := subs[0]
		var answers []string
		for _, m := range resumed.GetAllMessages() {
			if m.Message.Role == chat.MessageRoleAssistant {
				answers = append(answers, m.Message.Content)
			}
		}
		assert.Equal(t, []string{"answer 1", "background answer", "answer 2"}, answers, "both histories must survive")
		nested := subSessions(resumed)
		require.Len(t, nested, 1, "the background result must reach the resumed session")
		assert.Equal(t, "background answer", nested[0].GetLastAssistantMessageContent())
	}
	t.Run("in memory", func(t *testing.T) { assertHistories(t, parent) })
	t.Run("after reload", func(t *testing.T) {
		reloaded, err := store.GetSession(ctx, parent.ID)
		require.NoError(t, err)
		assertHistories(t, reloaded)
	})
}
