package chats

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/microsoft/agent-host-protocol/clients/go/ahp"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/ahphost/internal/ahptest"
	"github.com/docker/docker-agent/pkg/ahphost/internal/wire"
	"github.com/docker/docker-agent/pkg/ahphost/protocol"
	"github.com/docker/docker-agent/pkg/ahphost/translate"
	"github.com/docker/docker-agent/pkg/ahphost/trust"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tools"
	"github.com/docker/docker-agent/pkg/tools/lifecycle"
)

const (
	waitTimeout = ahptest.WaitTimeout
	tick        = ahptest.Tick
	clientID    = ahptest.ClientID
	sessionURI  = "ahp-session:/s1"
)

// script plays one turn of a fake agent.
type script func(turn *fakeTurn)

type fakeBackend struct {
	script script

	mu    sync.Mutex
	chats []*fakeChat
	dirs  []string
	// mcpState is the state of the fake "github" MCP server.
	mcpState  lifecycle.State
	restarts  []string
	onNewChat func(context.Context) error
}

func (b *fakeBackend) Agents() []ahptypes.AgentInfo {
	info := ahptypes.AgentInfo{Provider: "root", DisplayName: "root"}
	info.Models = []ahptypes.SessionModelInfo{{Id: "fast", Provider: "root", Name: "Fast"}, {Id: "smart", Provider: "root", Name: "Smart"}}
	return []ahptypes.AgentInfo{info}
}

func (b *fakeBackend) Safety(string) session.SafetyPolicy { return session.SafetyPolicyRestricted }

func (b *fakeBackend) DefaultProvider() string { return "root" }

func (b *fakeBackend) NewChat(ctx context.Context, _, workingDir string) (Conversation, error) {
	b.mu.Lock()
	b.dirs = append(b.dirs, workingDir)
	hook := b.onNewChat
	b.mu.Unlock()
	if hook != nil {
		if err := hook(ctx); err != nil {
			return nil, err
		}
	}
	return b.newChat(nil), nil
}

func (b *fakeBackend) newChat(history []string) *fakeChat {
	c := &fakeChat{
		backend: b, history: history, resumes: make(chan runtime.ResumeRequest, 1),
		resuming: make(chan struct{}, 1), answers: make(chan fakeAnswer, 1),
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.chats = append(b.chats, c)
	return c
}

func (b *fakeBackend) chat(i int) *fakeChat {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.chats[i]
}

// fakeTurn is a turn a script plays.
type fakeTurn struct {
	ctx     context.Context //nolint:containedctx // the turn's lifetime
	text    string
	chat    *fakeChat
	resumes <-chan runtime.ResumeRequest
	events  chan<- runtime.Event
}

func (t *fakeTurn) emit(e runtime.Event) {
	select {
	case t.events <- e:
	case <-t.ctx.Done():
	}
}

type fakeAnswer struct {
	id      string
	action  tools.ElicitationAction
	content map[string]any
}

// ask raises a question and waits for its answer.
func (t *fakeTurn) ask(e *runtime.ElicitationRequestEvent) (fakeAnswer, bool) {
	t.chat.mu.Lock()
	elicit := t.chat.elicit
	t.chat.mu.Unlock()
	go elicit(e)
	select {
	case a := <-t.chat.answers:
		return a, true
	case <-t.ctx.Done():
		return fakeAnswer{}, false
	}
}

// readSteers reads the steered messages, as the runtime does between steps.
func (t *fakeTurn) readSteers() {
	t.emitSteers(t.takeSteers())
}

func (t *fakeTurn) takeSteers() []runtime.QueuedMessage {
	t.chat.mu.Lock()
	defer t.chat.mu.Unlock()
	steers := t.chat.steers
	t.chat.steers = nil
	t.chat.deliveredSteers = append(t.chat.deliveredSteers, steers...)
	t.chat.history = append(t.chat.history, "steer")
	return steers
}

func (t *fakeTurn) emitSteers(steers []runtime.QueuedMessage) {
	for _, m := range steers {
		ev := runtime.UserMessage(m.Content, "s", nil).(*runtime.UserMessageEvent)
		ev.QueuedMessageID = m.ID
		t.emit(ev)
	}
}

// fakeChat keeps a history of one entry per message and one per reply.
type fakeChat struct {
	backend  *fakeBackend
	resumes  chan runtime.ResumeRequest
	resuming chan struct{}
	answers  chan fakeAnswer
	closed   atomic.Bool

	mu               sync.Mutex
	history          []string
	prompts          []*session.Message
	models           []string
	safety           session.SafetyPolicy
	tools            []tools.Tool
	steers           []runtime.QueuedMessage
	steerCalls       []runtime.QueuedMessage
	cancelSteerCalls []string
	deliveredSteers  []runtime.QueuedMessage
	elicit           func(*runtime.ElicitationRequestEvent)
}

func (c *fakeChat) Run(ctx context.Context, prompt *session.Message) <-chan runtime.Event {
	text := prompt.Message.Content
	c.mu.Lock()
	c.history = append(c.history, text)
	c.prompts = append(c.prompts, prompt)
	c.mu.Unlock()
	return c.play(ctx, text)
}

func (c *fakeChat) SetModel(_ context.Context, id string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.models = append(c.models, id)
	return nil
}

func (c *fakeChat) SetSafety(policy session.SafetyPolicy) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.safety = policy
}

func (c *fakeChat) snapshot() (prompts []*session.Message, models []string, safety session.SafetyPolicy) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.prompts), slices.Clone(c.models), c.safety
}

func (c *fakeChat) Continue(ctx context.Context) <-chan runtime.Event { return c.play(ctx, "") }

func (c *fakeChat) play(ctx context.Context, text string) <-chan runtime.Event {
	events := make(chan runtime.Event)
	go func() {
		defer close(events)
		if c.backend.script != nil {
			c.backend.script(&fakeTurn{ctx: ctx, text: text, chat: c, resumes: c.resumes, events: events})
		}
		c.record("reply")
	}()
	return events
}

func (c *fakeChat) record(entry string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.history = append(c.history, entry)
}

func (c *fakeChat) Resume(_ context.Context, req runtime.ResumeRequest) {
	select {
	case c.resuming <- struct{}{}:
	default:
	}
	c.resumes <- req
}

func (c *fakeChat) OnElicitation(handle func(*runtime.ElicitationRequestEvent)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.elicit = handle
}

func (c *fakeChat) AnswerElicitation(_ context.Context, id string, action tools.ElicitationAction, content map[string]any) error {
	select {
	case c.answers <- fakeAnswer{id: id, action: action, content: content}:
	default:
	}
	return nil
}

func (c *fakeChat) Steer(_ context.Context, id string, message *session.Message) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	m := runtime.QueuedMessage{ID: id, Content: message.Message.Content, MultiContent: message.Message.MultiContent}
	c.steers = append(c.steers, m)
	c.steerCalls = append(c.steerCalls, m)
	return nil
}

func (c *fakeChat) CancelSteer(_ context.Context, id string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cancelSteerCalls = append(c.cancelSteerCalls, id)
	for i, m := range c.steers {
		if m.ID == id {
			c.steers = append(c.steers[:i], c.steers[i+1:]...)
			return true
		}
	}
	return false
}

func (c *fakeChat) steerSnapshot() (calls []runtime.QueuedMessage, cancelCalls []string, delivered []runtime.QueuedMessage) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.steerCalls), slices.Clone(c.cancelSteerCalls), slices.Clone(c.deliveredSteers)
}

func (c *fakeChat) Tools(context.Context) ([]tools.Tool, error) {
	return []tools.Tool{{Name: "read_file", Description: "Reads a file", Annotations: tools.ToolAnnotations{ReadOnlyHint: true}}}, nil
}

func (c *fakeChat) SetClientTools(list []tools.Tool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.tools = list
}

func (c *fakeChat) clientTools() []tools.Tool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.tools
}

func (c *fakeChat) Toolsets() []tools.ToolsetStatus {
	c.backend.mu.Lock()
	defer c.backend.mu.Unlock()
	return []tools.ToolsetStatus{
		{Name: "github", Kind: "Remote MCP", State: c.backend.mcpState, Restartable: true},
		{Name: "shell", Kind: ""},
	}
}

func (c *fakeChat) RestartToolset(_ context.Context, name string) error {
	c.backend.mu.Lock()
	defer c.backend.mu.Unlock()
	c.backend.restarts = append(c.backend.restarts, name)
	return nil
}

func (c *fakeChat) Position() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.history)
}

func (c *fakeChat) Truncate(position int) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.history = c.history[:position]
	return nil
}

func (c *fakeChat) Branch(_ context.Context, position int, note string) (Conversation, error) {
	history := c.historySnapshot()[:position]
	if note != "" {
		history = append(history, note)
	}
	return c.backend.newChat(history), nil
}

func (c *fakeChat) Close(context.Context) error {
	c.closed.Store(true)
	return nil
}

func (c *fakeChat) historySnapshot() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.history)
}

type testHost struct {
	*ahptest.Host

	backend *fakeBackend
	chats   *Chats
}

// startHost serves sessions of a fake agent that plays s, under workspace trust.
func startHost(t *testing.T, s script) *testHost {
	t.Helper()
	backend := &fakeBackend{script: s}
	var chats *Chats
	host := ahptest.Serve(t, func(srv *protocol.Server) {
		folders := trust.New(srv.Hub())
		folders.Register(srv)
		chats = New(srv.Hub(), backend, "/work", folders)
		chats.Register(srv)
	})
	return &testHost{Host: host, backend: backend, chats: chats}
}

// chatMirror is a client's copy of a chat, kept with the client reducers.
type chatMirror struct {
	state     ahptypes.ChatState
	fromSeq   int64
	sub       *ahp.Subscription
	rejected  []ahptypes.ActionEnvelope
	envelopes []ahptypes.ActionEnvelope
}

func mirrorChat(t *testing.T, client *ahp.Client, uri string) *chatMirror {
	t.Helper()
	result, sub, err := client.Subscribe(t.Context(), uri)
	require.NoError(t, err)
	require.NotNil(t, result.Snapshot.State.Chat)
	return &chatMirror{state: *result.Snapshot.State.Chat, fromSeq: result.Snapshot.FromSeq, sub: sub}
}

// until applies actions until done holds for the mirrored state.
func (m *chatMirror) until(t *testing.T, done func(*ahptypes.ChatState) bool) {
	t.Helper()
	deadline := time.After(waitTimeout)
	for !done(&m.state) {
		select {
		case ev := <-m.sub.Events():
			action, ok := ev.(ahp.SubscriptionEventAction)
			if !ok || action.Envelope.ServerSeq <= m.fromSeq {
				continue
			}
			m.envelopes = append(m.envelopes, action.Envelope)
			if action.Envelope.RejectionReason != nil {
				m.rejected = append(m.rejected, action.Envelope)
				continue
			}
			ahp.ApplyActionToChat(&m.state, action.Envelope.Action)
		case <-deadline:
			state, _ := json.Marshal(m.state)
			if len(m.rejected) > 0 {
				rejected, _ := json.Marshal(m.rejected)
				t.Fatalf("timed out; chat state: %s; rejected: %s", state, rejected)
			}
			t.Fatalf("timed out; chat state: %s", state)
		}
	}
}

// untilAccepted waits for the action dispatched by originClientID with handle
// to arrive in the mirror and fails immediately if the host rejected it.
func (m *chatMirror) untilAccepted(t *testing.T, originClientID string, handle ahp.DispatchHandle) {
	t.Helper()
	var matched *ahptypes.ActionEnvelope
	m.until(t, func(*ahptypes.ChatState) bool {
		for i := range m.envelopes {
			env := &m.envelopes[i]
			if env.Origin != nil && env.Origin.ClientId == originClientID && env.Origin.ClientSeq == handle.ClientSeq {
				matched = env
				return true
			}
		}
		return false
	})
	if matched.RejectionReason != nil {
		t.Fatalf("action from %s seq %d rejected: %s", originClientID, handle.ClientSeq, *matched.RejectionReason)
	}
}

func createSession(t *testing.T, client *ahp.Client) (chat string) {
	t.Helper()
	return createSessionWith(t, client, ahptypes.CreateSessionParams{Channel: sessionURI})
}

func createSessionWith(t *testing.T, client *ahp.Client, params ahptypes.CreateSessionParams) (chat string) {
	t.Helper()
	uri := params.Channel
	result, sub, err := client.Subscribe(t.Context(), ahptypes.RootResourceURI)
	require.NoError(t, err)
	require.NotNil(t, result.Snapshot)
	require.NoError(t, client.Request(t.Context(), "createSession", params, nil))

	snap, sessionSub, err := client.Subscribe(t.Context(), uri)
	require.NoError(t, err)
	sessionState := *snap.Snapshot.State.Session
	deadline := time.After(waitTimeout)
	for sessionState.Lifecycle != ahptypes.SessionLifecycleReady {
		select {
		case ev := <-sessionSub.Events():
			if action, ok := ev.(ahp.SubscriptionEventAction); ok && action.Envelope.ServerSeq > snap.Snapshot.FromSeq {
				ahp.ApplyActionToSession(&sessionState, action.Envelope.Action)
			}
		case <-deadline:
			t.Fatal("session never became ready")
		}
	}
	sub.Close()
	require.NotNil(t, sessionState.DefaultChat)
	require.Len(t, sessionState.Chats, 1)
	return *sessionState.DefaultChat
}

func startTurn(t *testing.T, client *ahp.Client, chat, turnID, text string) ahp.DispatchHandle {
	t.Helper()
	handle, err := client.Dispatch(t.Context(), chat, ahptypes.StateAction{Value: &ahptypes.ChatTurnStartedAction{
		Type: ahptypes.ActionTypeChatTurnStarted, TurnId: turnID, StartedAt: wire.Timestamp(time.Now()),
		Message: ahptypes.Message{Text: text, Origin: ahptypes.MessageOrigin{Kind: ahptypes.MessageKindUser}},
	}})
	require.NoError(t, err)
	return handle
}

// activeToolCallID is the ID the host gave the active turn's first tool call.
func activeToolCallID(state *ahptypes.ChatState) string {
	if state.ActiveTurn == nil {
		return ""
	}
	for _, part := range state.ActiveTurn.ResponseParts {
		if tc, ok := part.Value.(*ahptypes.ToolCallResponsePart); ok {
			return toolCallIDOf(tc.ToolCall)
		}
	}
	return ""
}

// toolCallIDOf is the ID of a tool call in any state.
func toolCallIDOf(state any) string {
	var call struct {
		ToolCallID string `json:"toolCallId"`
	}
	raw, _ := json.Marshal(state)
	_ = json.Unmarshal(raw, &call)
	return call.ToolCallID
}

func lastTurn(state *ahptypes.ChatState) *ahptypes.Turn {
	if len(state.Turns) == 0 {
		return nil
	}
	return &state.Turns[len(state.Turns)-1]
}

func turnEnded(id string) func(*ahptypes.ChatState) bool {
	return func(s *ahptypes.ChatState) bool {
		last := lastTurn(s)
		return s.ActiveTurn == nil && last != nil && last.Id == id
	}
}

// assertConverged checks a mirror against a fresh snapshot of the host.
func assertConverged(t *testing.T, client *ahp.Client, m *chatMirror) {
	t.Helper()
	var result ahptypes.SubscribeResult
	require.NoError(t, client.Request(t.Context(), "subscribe", ahptypes.SubscribeParams{Channel: m.state.Resource}, &result))
	want, err := json.Marshal(result.Snapshot.State.Chat)
	require.NoError(t, err)
	got, err := json.Marshal(m.state)
	require.NoError(t, err)
	assert.JSONEq(t, string(want), string(got))
}

func TestInitializeNegotiatesVersionAndSnapshotsRoot(t *testing.T) {
	h := startHost(t, nil)
	_, result := h.Connect(t, ahptypes.RootResourceURI)

	assert.Equal(t, "1.0.0", result.ProtocolVersion)
	require.Len(t, result.Snapshots, 1)
	root := result.Snapshots[0].State.Root
	require.NotNil(t, root)
	require.Len(t, root.Agents, 1)
	assert.Equal(t, "root", root.Agents[0].Provider)
	assert.Equal(t, "file:///work", *result.DefaultDirectory)
}

func TestTurnStreamsTextReasoningAndTools(t *testing.T) {
	h := startHost(t, func(turn *fakeTurn) {
		turn.emit(runtime.AgentChoiceReasoning("root", "s", "thinking"))
		turn.emit(runtime.AgentChoice("root", "s", "Hel"))
		turn.emit(runtime.AgentChoice("root", "s", "lo "+turn.text))
		call := tools.ToolCall{ID: "call-1", Function: tools.FunctionCall{Name: "read_file", Arguments: `{"path":"a"}`}}
		def := tools.Tool{Name: "read_file"}
		turn.emit(runtime.PartialToolCall(call, def, "root"))
		turn.emit(runtime.ToolCall(call, def, "root"))
		turn.emit(runtime.ToolCallResponse(call.ID, def, &tools.ToolCallResult{Output: "contents"}, "contents", "root"))
		turn.emit(runtime.AgentChoice("root", "s", "done"))
	})
	client, _ := h.Connect(t)
	chat := createSession(t, client)
	m := mirrorChat(t, client, chat)

	startTurn(t, client, chat, "t1", "world")
	m.until(t, turnEnded("t1"))

	turn := lastTurn(&m.state)
	assert.Equal(t, ahptypes.TurnStateComplete, turn.State)
	require.Len(t, turn.ResponseParts, 4)
	reasoning := turn.ResponseParts[0].Value.(*ahptypes.ReasoningResponsePart)
	assert.Equal(t, "thinking", reasoning.Content)
	assert.NotNil(t, reasoning.Duration)
	assert.Equal(t, "Hello world", turn.ResponseParts[1].Value.(*ahptypes.MarkdownResponsePart).Content)
	completed := turn.ResponseParts[2].Value.(*ahptypes.ToolCallResponsePart).ToolCall.Value.(*ahptypes.ToolCallCompletedState)
	assert.True(t, completed.Success)
	assert.Equal(t, "done", turn.ResponseParts[3].Value.(*ahptypes.MarkdownResponsePart).Content)
	assertConverged(t, client, m)
}

func TestToolConfirmationResumesTheAgent(t *testing.T) {
	answered := make(chan runtime.ResumeRequest, 1)
	h := startHost(t, func(turn *fakeTurn) {
		call := tools.ToolCall{ID: "call-1", Function: tools.FunctionCall{Name: "shell", Arguments: `{"cmd":"ls"}`}}
		def := tools.Tool{Name: "shell"}
		turn.emit(runtime.ToolCallConfirmation(call, def, "root", nil))
		select {
		case req := <-turn.resumes:
			answered <- req
		case <-turn.ctx.Done():
			return
		}
		turn.emit(runtime.ToolCall(call, def, "root"))
		turn.emit(runtime.ToolCallResponse(call.ID, def, &tools.ToolCallResult{Output: "a b"}, "a b", "root"))
	})
	client, _ := h.Connect(t)
	chat := createSession(t, client)
	m := mirrorChat(t, client, chat)

	startTurn(t, client, chat, "t1", "list")
	m.until(t, func(s *ahptypes.ChatState) bool { return awaitsConfirmation(s, "t1", activeToolCallID(s)) })
	assert.True(t, m.state.Status.Has(ahptypes.SessionStatusInputNeeded))

	_, err := client.Dispatch(t.Context(), chat, ahptypes.StateAction{Value: &ahptypes.ChatToolCallConfirmedAction{
		Type: ahptypes.ActionTypeChatToolCallConfirmed, TurnId: "t1", ToolCallId: activeToolCallID(&m.state),
		Approved: true, SelectedOptionId: new(translate.OptionApproveAlways),
		Confirmed: new(ahptypes.ToolCallConfirmationReasonUserAction),
	}})
	require.NoError(t, err)
	m.until(t, turnEnded("t1"))

	assert.Equal(t, runtime.ResumeApproveTool("shell"), <-answered)
	completed := lastTurn(&m.state).ResponseParts[0].Value.(*ahptypes.ToolCallResponsePart).ToolCall.Value.(*ahptypes.ToolCallCompletedState)
	assert.Equal(t, ahptypes.ToolCallConfirmationReasonUserAction, completed.Confirmed)
	assertConverged(t, client, m)
}

func TestCancelEndsTheTurnAndAllowsTheNext(t *testing.T) {
	h := startHost(t, func(turn *fakeTurn) {
		turn.emit(runtime.AgentChoice("root", "s", turn.text))
		if turn.text == "block" {
			<-turn.ctx.Done()
		}
	})
	client, _ := h.Connect(t)
	chat := createSession(t, client)
	m := mirrorChat(t, client, chat)

	startTurn(t, client, chat, "t1", "block")
	m.until(t, func(s *ahptypes.ChatState) bool { return s.ActiveTurn != nil && len(s.ActiveTurn.ResponseParts) == 1 })
	_, err := client.Dispatch(t.Context(), chat, ahptypes.StateAction{Value: &ahptypes.ChatTurnCancelledAction{
		Type: ahptypes.ActionTypeChatTurnCancelled, TurnId: "t1", Duration: 5,
	}})
	require.NoError(t, err)
	m.until(t, turnEnded("t1"))
	assert.Equal(t, ahptypes.TurnStateCancelled, lastTurn(&m.state).State)

	startTurn(t, client, chat, "t2", "again")
	m.until(t, turnEnded("t2"))
	assert.Equal(t, ahptypes.TurnStateComplete, lastTurn(&m.state).State)
	assertConverged(t, client, m)
}

func TestInvalidClientActionIsRejected(t *testing.T) {
	release := make(chan struct{})
	h := startHost(t, func(turn *fakeTurn) {
		select {
		case <-release:
		case <-turn.ctx.Done():
		}
	})
	client, _ := h.Connect(t)
	chat := createSession(t, client)
	m := mirrorChat(t, client, chat)

	startTurn(t, client, chat, "t1", "first")
	startTurn(t, client, chat, "t2", "second")
	m.until(t, func(*ahptypes.ChatState) bool { return len(m.rejected) == 1 })
	close(release)
	m.until(t, turnEnded("t1"))

	rejected := m.rejected[0]
	assert.Equal(t, clientID, rejected.Origin.ClientId)
	assert.Equal(t, "t2", rejected.Action.Value.(*ahptypes.ChatTurnStartedAction).TurnId)
	assert.Len(t, m.state.Turns, 1)
}

func TestSessionLifecycleNotifiesRoot(t *testing.T) {
	h := startHost(t, nil)
	client, _ := h.Connect(t)
	_, root, err := client.Subscribe(t.Context(), ahptypes.RootResourceURI)
	require.NoError(t, err)

	require.NoError(t, client.Request(t.Context(), "createSession", ahptypes.CreateSessionParams{Channel: sessionURI}, nil))
	err = client.Request(t.Context(), "createSession", ahptypes.CreateSessionParams{Channel: sessionURI}, nil)
	rpcErr, ok := errors.AsType[*ahp.RPCError](err)
	require.True(t, ok)
	assert.Equal(t, ahptypes.ErrorCodeSessionAlreadyExists, rpcErr.Code)

	var list ahptypes.ListSessionsResult
	require.NoError(t, client.Request(t.Context(), "listSessions", ahptypes.ListSessionsParams{Channel: ahptypes.RootResourceURI}, &list))
	require.Len(t, list.Items, 1)
	assert.Equal(t, sessionURI, list.Items[0].Resource)

	require.NoError(t, client.Request(t.Context(), "disposeSession", ahptypes.DisposeSessionParams{Channel: sessionURI}, nil))

	var added, removed bool
	deadline := time.After(waitTimeout)
	for !added || !removed {
		select {
		case ev := <-root.Events():
			switch ev.(type) {
			case ahp.SubscriptionEventSessionAdded:
				added = true
			case ahp.SubscriptionEventSessionRemoved:
				removed = true
			}
		case <-deadline:
			t.Fatal("missing root notifications")
		}
	}
	require.NoError(t, client.Request(t.Context(), "listSessions", ahptypes.ListSessionsParams{Channel: ahptypes.RootResourceURI}, &list))
	assert.Empty(t, list.Items)
}

func TestSessionRunsInTheChosenDirectory(t *testing.T) {
	h := startHost(t, nil)
	client, _ := h.Connect(t)
	dir := t.TempDir()

	chat := createSessionWith(t, client, ahptypes.CreateSessionParams{Channel: sessionURI, WorkingDirectories: []ahptypes.URI{wire.FileURI(dir)}})
	require.NoError(t, client.Request(t.Context(), "createChat", ahptypes.CreateChatParams{Channel: sessionURI, Chat: "ahp-chat:/second"}, nil))

	h.backend.mu.Lock()
	assert.Equal(t, []string{dir, dir}, h.backend.dirs)
	h.backend.mu.Unlock()
	assert.NotEmpty(t, chat)

	var list ahptypes.ListSessionsResult
	require.NoError(t, client.Request(t.Context(), "listSessions", ahptypes.ListSessionsParams{Channel: ahptypes.RootResourceURI}, &list))
	assert.Equal(t, []ahptypes.URI{wire.FileURI(dir)}, list.Items[0].WorkingDirectories)
}

func TestSessionRefusesAMissingDirectory(t *testing.T) {
	h := startHost(t, nil)
	client, _ := h.Connect(t)

	err := client.Request(t.Context(), "createSession", ahptypes.CreateSessionParams{
		Channel: sessionURI, WorkingDirectories: []ahptypes.URI{wire.FileURI(t.TempDir() + "/missing")},
	}, nil)

	rpcErr, ok := errors.AsType[*ahp.RPCError](err)
	require.True(t, ok, "got %v", err)
	assert.Equal(t, ahptypes.ErrorCodeInvalidParams, rpcErr.Code)
}

func TestDisposeChatKeepsTheDefaultChat(t *testing.T) {
	h := startHost(t, nil)
	client, _ := h.Connect(t)
	defaultChat := createSession(t, client)
	require.NoError(t, client.Request(t.Context(), "createChat", ahptypes.CreateChatParams{Channel: sessionURI, Chat: "ahp-chat:/second"}, nil))

	require.NoError(t, client.Request(t.Context(), "disposeChat", ahptypes.DisposeChatParams{Channel: "ahp-chat:/second"}, nil))
	err := client.Request(t.Context(), "disposeChat", ahptypes.DisposeChatParams{Channel: defaultChat}, nil)
	require.Error(t, err)

	var result ahptypes.SubscribeResult
	require.NoError(t, client.Request(t.Context(), "subscribe", ahptypes.SubscribeParams{Channel: sessionURI}, &result))
	chats := result.Snapshot.State.Session.Chats
	require.Len(t, chats, 1)
	assert.Equal(t, defaultChat, chats[0].Resource)
	assert.Eventually(t, func() bool {
		h.backend.mu.Lock()
		defer h.backend.mu.Unlock()
		return h.backend.chats[1].closed.Load()
	}, waitTimeout, 10*time.Millisecond)
}

func TestResolveSessionConfig(t *testing.T) {
	h := startHost(t, nil)
	client, _ := h.Connect(t)

	var result ahptypes.ResolveSessionConfigResult
	require.NoError(t, client.Request(t.Context(), "resolveSessionConfig", ahptypes.ResolveSessionConfigParams{
		Channel: ahptypes.RootResourceURI, Provider: new("root"), WorkingDirectory: new(wire.FileURI(t.TempDir())),
	}, &result))
	assert.Equal(t, "object", result.Schema.Type)
	safety := result.Schema.Properties[safetyKey]
	assert.Len(t, safety.Enum, 3, "nothing looser than the server's restricted policy")
	assert.JSONEq(t, `"restricted"`, string(result.Values[safetyKey]))

	err := client.Request(t.Context(), "resolveSessionConfig", ahptypes.ResolveSessionConfigParams{
		Channel: ahptypes.RootResourceURI, Provider: new("nobody"),
	}, nil)
	rpcErr, ok := errors.AsType[*ahp.RPCError](err)
	require.True(t, ok)
	assert.Equal(t, ahptypes.ErrorCodeProviderNotFound, rpcErr.Code)
}

func TestClientsSetOnlyThemselvesActive(t *testing.T) {
	h := startHost(t, nil)
	client, _ := h.Connect(t)
	createSession(t, client)
	_, sub, err := client.Subscribe(t.Context(), sessionURI)
	require.NoError(t, err)

	for _, id := range []string{"someone-else", clientID} {
		_, err := client.Dispatch(t.Context(), sessionURI, ahptypes.StateAction{Value: &ahptypes.SessionActiveClientSetAction{
			Type: ahptypes.ActionTypeSessionActiveClientSet, ActiveClient: ahptypes.SessionActiveClient{ClientId: id, Tools: []ahptypes.ToolDefinition{}},
		}})
		require.NoError(t, err)
	}

	var outcomes []bool
	deadline := time.After(waitTimeout)
	for len(outcomes) < 2 {
		select {
		case ev := <-sub.Events():
			if a, ok := ev.(ahp.SubscriptionEventAction); ok && a.Envelope.Origin != nil {
				outcomes = append(outcomes, a.Envelope.RejectionReason == nil)
			}
		case <-deadline:
			t.Fatal("missing echoes")
		}
	}
	assert.Equal(t, []bool{false, true}, outcomes)
}
