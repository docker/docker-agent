package chats

import (
	"testing"

	"github.com/microsoft/agent-host-protocol/clients/go/ahp"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/ahphost/internal/ahptest"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/tools"
)

// echoed reports whether the host echoed a client action of this type.
func echoed(m *chatMirror, want ahptypes.ActionType) bool {
	for _, env := range m.envelopes {
		if env.Origin != nil && string(want) == ahptest.ActionType(env.Action) {
			return true
		}
	}
	return false
}

func turnIDs(state *ahptypes.ChatState) []string {
	var ids []string
	for _, turn := range state.Turns {
		ids = append(ids, turn.Id)
	}
	return ids
}

// echoes replies with the user's text.
func echoes(turn *fakeTurn) {
	turn.emit(runtime.AgentChoice("root", "s", "re: "+turn.text))
}

func TestTruncateCutsTheAgentsHistory(t *testing.T) {
	h := startHost(t, echoes)
	client, _ := h.Connect(t)
	chat := createSession(t, client)
	m := mirrorChat(t, client, chat)
	for _, id := range []string{"t1", "t2"} {
		startTurn(t, client, chat, id, id)
		m.until(t, turnEnded(id))
	}

	// Truncate and start again at once: the new turn runs on the cut history.
	ahptest.Dispatch(t, client, chat, &ahptypes.ChatTruncatedAction{Type: ahptypes.ActionTypeChatTruncated, TurnId: new("t1")})
	startTurn(t, client, chat, "t3", "t3")
	m.until(t, turnEnded("t3"))

	assert.Equal(t, []string{"t1", "t3"}, turnIDs(&m.state))
	assert.Equal(t, []string{"t1", "reply", "t3", "reply"}, h.backend.chat(0).historySnapshot())
	assertConverged(t, client, m)
}

func TestTruncateAllStopsTheRunningTurn(t *testing.T) {
	h := startHost(t, func(turn *fakeTurn) {
		turn.emit(runtime.AgentChoice("root", "s", "working"))
		<-turn.ctx.Done()
	})
	client, _ := h.Connect(t)
	chat := createSession(t, client)
	m := mirrorChat(t, client, chat)
	startTurn(t, client, chat, "t1", "go")
	m.until(t, func(s *ahptypes.ChatState) bool { return s.ActiveTurn != nil && len(s.ActiveTurn.ResponseParts) > 0 })

	ahptest.Dispatch(t, client, chat, &ahptypes.ChatTruncatedAction{Type: ahptypes.ActionTypeChatTruncated})
	m.until(t, func(s *ahptypes.ChatState) bool { return s.ActiveTurn == nil })

	assert.Empty(t, m.state.Turns)
	assert.Eventually(t, func() bool { return len(h.backend.chat(0).historySnapshot()) == 0 }, waitTimeout, tick)
}

func TestResumeContinuesAFailedTurn(t *testing.T) {
	h := startHost(t, func(turn *fakeTurn) {
		if turn.text != "" {
			turn.emit(runtime.AgentChoice("root", "s", "partial"))
			turn.emit(runtime.ErrorWithCode(runtime.ErrorCodeRateLimited, "slow down"))
			return
		}
		turn.emit(runtime.AgentChoice("root", "s", "resumed"))
	})
	client, _ := h.Connect(t)
	chat := createSession(t, client)
	m := mirrorChat(t, client, chat)
	startTurn(t, client, chat, "t1", "go")
	m.until(t, turnEnded("t1"))
	require.Equal(t, ahptypes.TurnStateError, lastTurn(&m.state).State)

	ahptest.Dispatch(t, client, chat, &ahptypes.ChatTurnResumeAction{Type: ahptypes.ActionTypeChatTurnResume, TurnId: "t1"})
	m.until(t, func(s *ahptypes.ChatState) bool {
		last := lastTurn(s)
		return s.ActiveTurn == nil && last.State == ahptypes.TurnStateComplete
	})

	parts := lastTurn(&m.state).ResponseParts
	require.Len(t, parts, 3)
	assert.Equal(t, "partial", parts[0].Value.(*ahptypes.MarkdownResponsePart).Content)
	assert.IsType(t, &ahptypes.ErrorResponsePart{}, parts[1].Value)
	assert.Equal(t, "resumed", parts[2].Value.(*ahptypes.MarkdownResponsePart).Content)
	assert.Equal(t, []string{"go", "reply", "reply"}, h.backend.chat(0).historySnapshot(), "a resume adds no user message")
	assertConverged(t, client, m)
}

func TestForkAndSideChatBranchTheHistory(t *testing.T) {
	h := startHost(t, echoes)
	client, _ := h.Connect(t)
	chat := createSession(t, client)
	m := mirrorChat(t, client, chat)
	for _, id := range []string{"t1", "t2"} {
		startTurn(t, client, chat, id, id)
		m.until(t, turnEnded(id))
	}

	require.NoError(t, client.Request(t.Context(), "createChat", ahptypes.CreateChatParams{
		Channel: sessionURI, Chat: "ahp-chat:/fork",
		Source: &ahptypes.ChatSource{Value: &ahptypes.ForkChatSource{Kind: ahptypes.ChatSourceKindFork, Chat: chat, TurnId: "t1"}},
	}, nil))
	require.NoError(t, client.Request(t.Context(), "createChat", ahptypes.CreateChatParams{
		Channel: sessionURI, Chat: "ahp-chat:/side",
		Source: &ahptypes.ChatSource{Value: &ahptypes.SideChatSource{
			Kind: ahptypes.ChatSourceKindSideChat, Chat: chat, TurnId: "t2", Selection: &ahptypes.SideChatSelection{Text: "re: t2"},
		}},
	}, nil))

	fork := mirrorChat(t, client, "ahp-chat:/fork")
	assert.Equal(t, []string{"t1"}, turnIDs(&fork.state))
	assert.IsType(t, &ahptypes.ChatForkOrigin{}, fork.state.Origin.Value)
	assert.Equal(t, []string{"t1", "reply"}, h.backend.chat(1).historySnapshot())

	side := mirrorChat(t, client, "ahp-chat:/side")
	assert.Empty(t, side.state.Turns)
	history := h.backend.chat(2).historySnapshot()
	require.Len(t, history, 5)
	assert.Contains(t, history[4], "re: t2")

	// The fork knows where its copied turn ends.
	startTurn(t, client, "ahp-chat:/fork", "f1", "f1")
	fork.until(t, turnEnded("f1"))
	ahptest.Dispatch(t, client, "ahp-chat:/fork", &ahptypes.ChatTruncatedAction{Type: ahptypes.ActionTypeChatTruncated, TurnId: new("t1")})
	fork.until(t, func(s *ahptypes.ChatState) bool { return len(s.Turns) == 1 })
	assert.Eventually(t, func() bool { return len(h.backend.chat(1).historySnapshot()) == 2 }, waitTimeout, tick)

	err := client.Request(t.Context(), "createChat", ahptypes.CreateChatParams{
		Channel: sessionURI, Chat: "ahp-chat:/bad",
		Source: &ahptypes.ChatSource{Value: &ahptypes.ForkChatSource{Kind: ahptypes.ChatSourceKindFork, Chat: chat, TurnId: "nope"}},
	}, nil)
	assert.Equal(t, ahptypes.ErrorCodeInvalidParams, ahptest.RPCCode(t, err))
}

func TestQueuedMessagesStartTurnsInOrder(t *testing.T) {
	release := make(chan struct{})
	h := startHost(t, func(turn *fakeTurn) {
		if turn.text == "first" {
			select {
			case <-release:
			case <-turn.ctx.Done():
			}
		}
		echoes(turn)
	})
	client, _ := h.Connect(t)
	chat := createSession(t, client)
	m := mirrorChat(t, client, chat)
	startTurn(t, client, chat, "t1", "first")
	for _, text := range []string{"second", "third"} {
		ahptest.Dispatch(t, client, chat, &ahptypes.ChatPendingMessageSetAction{
			Type: ahptypes.ActionTypeChatPendingMessageSet, Kind: ahptypes.PendingMessageKindQueued, Id: "q-" + text,
			Message: ahptypes.Message{Text: text, Origin: ahptypes.MessageOrigin{Kind: ahptypes.MessageKindUser}},
		})
	}
	m.until(t, func(s *ahptypes.ChatState) bool { return len(s.QueuedMessages) == 2 })
	close(release)

	m.until(t, func(s *ahptypes.ChatState) bool { return len(s.Turns) == 3 && s.ActiveTurn == nil })
	var texts []string
	for _, turn := range m.state.Turns {
		texts = append(texts, turn.Message.Text)
	}
	assert.Equal(t, []string{"first", "second", "third"}, texts)
	assert.Empty(t, m.state.QueuedMessages)
	assertConverged(t, client, m)
}

func TestSteeringReachesTheRunningTurn(t *testing.T) {
	steer := make(chan struct{})
	h := startHost(t, func(turn *fakeTurn) {
		turn.emit(runtime.AgentChoice("root", "s", "thinking"))
		select {
		case <-steer:
		case <-turn.ctx.Done():
			return
		}
		turn.readSteers()
	})
	client, _ := h.Connect(t)
	chat := createSession(t, client)
	m := mirrorChat(t, client, chat)
	startTurn(t, client, chat, "t1", "go")
	m.until(t, func(s *ahptypes.ChatState) bool { return s.ActiveTurn != nil && len(s.ActiveTurn.ResponseParts) > 0 })

	for _, id := range []string{"s1", "s2"} {
		ahptest.Dispatch(t, client, chat, &ahptypes.ChatPendingMessageSetAction{
			Type: ahptypes.ActionTypeChatPendingMessageSet, Kind: ahptypes.PendingMessageKindSteering, Id: id,
			Message: ahptypes.Message{Text: "also " + id, Origin: ahptypes.MessageOrigin{Kind: ahptypes.MessageKindUser}},
		})
	}
	// Withdrawn before the agent reads it.
	ahptest.Dispatch(t, client, chat, &ahptypes.ChatPendingMessageRemovedAction{
		Type: ahptypes.ActionTypeChatPendingMessageRemoved, Kind: ahptypes.PendingMessageKindSteering, Id: "s2",
	})
	m.until(t, func(*ahptypes.ChatState) bool { return echoed(m, ahptypes.ActionTypeChatPendingMessageRemoved) })
	require.Len(t, m.state.QueuedMessages, 1)
	close(steer)

	m.until(t, turnEnded("t1"))
	assert.Empty(t, m.state.QueuedMessages, "the host reports the read steer")
	assert.Empty(t, m.rejected)
	assertConverged(t, client, m)
}

func TestAgentQuestionsBecomeInputRequests(t *testing.T) {
	answers := make(chan fakeAnswer, 1)
	h := startHost(t, func(turn *fakeTurn) {
		answer, ok := turn.ask(&runtime.ElicitationRequestEvent{
			Message: "Deploy?", ElicitationID: "e1",
			Schema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"env":   map[string]any{"type": "string", "enum": []any{"staging", "prod"}},
					"count": map[string]any{"type": "integer", "minimum": 1},
				},
				"required": []any{"env"},
			},
		})
		if ok {
			answers <- answer
		}
	})
	client, _ := h.Connect(t)
	chat := createSession(t, client)
	m := mirrorChat(t, client, chat)
	startTurn(t, client, chat, "t1", "deploy")
	m.until(t, func(s *ahptypes.ChatState) bool { return openInput(s, "e1") != nil })
	assert.True(t, m.state.Status.Has(ahptypes.SessionStatusInputNeeded))
	request := openInput(&m.state, "e1")
	require.Len(t, request.Questions, 2)
	number, ok := request.Questions[0].Value.(*ahptypes.ChatInputNumberQuestion)
	require.True(t, ok, "got %T", request.Questions[0].Value)
	assert.Equal(t, ahptypes.ChatInputQuestionKindInteger, number.Kind)
	assert.IsType(t, &ahptypes.ChatInputSingleSelectQuestion{}, request.Questions[1].Value)

	submitted := func(v ahptypes.ChatInputAnswerValue) ahptypes.ChatInputAnswer {
		return ahptypes.ChatInputAnswer{Value: &ahptypes.ChatInputAnswered{State: ahptypes.ChatInputAnswerStateSubmitted, Value: v}}
	}
	complete := func(answers map[string]ahptypes.ChatInputAnswer) {
		ahptest.Dispatch(t, client, chat, &ahptypes.ChatInputCompletedAction{
			Type: ahptypes.ActionTypeChatInputCompleted, RequestId: "e1", Response: ahptypes.ChatInputResponseKindAccept, Answers: answers,
		})
	}
	// The required question is missing: rejected, still open.
	complete(map[string]ahptypes.ChatInputAnswer{
		"count": submitted(ahptypes.ChatInputAnswerValue{Value: &ahptypes.ChatInputNumberAnswerValue{Kind: ahptypes.ChatInputAnswerValueKindNumber, Value: 2}}),
	})
	m.until(t, func(*ahptypes.ChatState) bool { return len(m.rejected) == 1 })
	complete(map[string]ahptypes.ChatInputAnswer{
		"env":   submitted(ahptypes.ChatInputAnswerValue{Value: &ahptypes.ChatInputSelectedAnswerValue{Kind: ahptypes.ChatInputAnswerValueKindSelected, Value: "prod"}}),
		"count": submitted(ahptypes.ChatInputAnswerValue{Value: &ahptypes.ChatInputNumberAnswerValue{Kind: ahptypes.ChatInputAnswerValueKindNumber, Value: 2}}),
	})

	answer := <-answers
	assert.Equal(t, tools.ElicitationActionAccept, answer.action)
	assert.Equal(t, map[string]any{"env": "prod", "count": int64(2)}, answer.content)
	m.until(t, turnEnded("t1"))
	assertConverged(t, client, m)
}

func TestToolArgumentsAndOutputStream(t *testing.T) {
	h := startHost(t, func(turn *fakeTurn) {
		call := tools.ToolCall{ID: "c1", Function: tools.FunctionCall{Name: "shell"}}
		def := tools.Tool{Name: "shell"}
		for _, args := range []string{`{"cmd":`, `"ls"}`} {
			call.Function.Arguments = args
			turn.emit(runtime.PartialToolCall(call, def, "root"))
		}
		call.Function.Arguments = `{"cmd":"ls"}`
		turn.emit(runtime.ToolCall(call, def, "root"))
		turn.emit(runtime.ToolCallOutput("c1", def, "a\n", "root"))
		turn.emit(runtime.ToolCallOutput("c1", def, "b\n", "root"))
	})
	client, _ := h.Connect(t)
	chat := createSession(t, client)
	m := mirrorChat(t, client, chat)
	startTurn(t, client, chat, "t1", "go")

	m.until(t, func(s *ahptypes.ChatState) bool {
		if s.ActiveTurn == nil || len(s.ActiveTurn.ResponseParts) == 0 {
			return false
		}
		running, ok := s.ActiveTurn.ResponseParts[0].Value.(*ahptypes.ToolCallResponsePart).ToolCall.Value.(*ahptypes.ToolCallRunningState)
		return ok && len(running.Content) == 1 && running.Content[0].Value.(*ahptypes.ToolResultTextContent).Text == "a\nb\n"
	})
	m.until(t, turnEnded("t1"))
	assertConverged(t, client, m)
}

func TestSessionSummarizesWhatChatsWaitFor(t *testing.T) {
	h := startHost(t, func(turn *fakeTurn) {
		call := tools.ToolCall{ID: "c1", Function: tools.FunctionCall{Name: "shell"}}
		turn.emit(runtime.ToolCallConfirmation(call, tools.Tool{Name: "shell"}, "root", nil))
		select {
		case <-turn.resumes:
		case <-turn.ctx.Done():
		}
	})
	client, _ := h.Connect(t)
	chat := createSession(t, client)
	snap, sub, err := client.Subscribe(t.Context(), sessionURI)
	require.NoError(t, err)
	session := *snap.Snapshot.State.Session
	until := func(done func() bool) {
		t.Helper()
		for !done() {
			select {
			case ev := <-sub.Events():
				if a, ok := ev.(ahp.SubscriptionEventAction); ok && a.Envelope.ServerSeq > snap.Snapshot.FromSeq {
					ahp.ApplyActionToSession(&session, a.Envelope.Action)
				}
			case <-t.Context().Done():
				t.Fatal("timed out")
			}
		}
	}

	startTurn(t, client, chat, "t1", "go")
	until(func() bool { return len(session.InputNeeded) == 1 })
	request := session.InputNeeded[0].Value.(*ahptypes.SessionToolConfirmationRequest)
	assert.Equal(t, chat, request.Chat)
	assert.Equal(t, "t1", request.TurnId)

	ahptest.Dispatch(t, client, chat, &ahptypes.ChatToolCallConfirmedAction{
		Type: ahptypes.ActionTypeChatToolCallConfirmed, TurnId: "t1", ToolCallId: toolCallIDOf(request.ToolCall), Approved: false,
	})
	until(func() bool { return len(session.InputNeeded) == 0 })
}

func TestSessionListsTheAgentsTools(t *testing.T) {
	h := startHost(t, nil)
	client, _ := h.Connect(t)
	createSession(t, client)

	var result ahptypes.SubscribeResult
	require.NoError(t, client.Request(t.Context(), "subscribe", ahptypes.SubscribeParams{Channel: sessionURI}, &result))
	defs := result.Snapshot.State.Session.ServerTools
	require.Len(t, defs, 1)
	assert.Equal(t, "read_file", defs[0].Name)
	assert.True(t, *defs[0].Annotations.ReadOnlyHint)
}

func TestClientToolsRunOnTheClient(t *testing.T) {
	got := make(chan string, 1)
	h := startHost(t, func(turn *fakeTurn) {
		def := turn.chat.clientTools()[0]
		call := tools.ToolCall{ID: "c1", Function: tools.FunctionCall{Name: def.Name, Arguments: "{}"}}
		turn.emit(runtime.PartialToolCall(call, def, "root"))
		turn.emit(runtime.ToolCall(call, def, "root"))
		result, err := def.Handler(turn.ctx, call, nil)
		if err != nil {
			return
		}
		got <- result.Output
		turn.emit(runtime.ToolCallResponse("c1", def, result, result.Output, "root"))
	})
	client, _ := h.Connect(t)
	chatURI := createSession(t, client)
	ahptest.Dispatch(t, client, sessionURI, &ahptypes.SessionActiveClientSetAction{
		Type: ahptypes.ActionTypeSessionActiveClientSet,
		ActiveClient: ahptypes.SessionActiveClient{ClientId: clientID, Tools: []ahptypes.ToolDefinition{
			{Name: "pick_color", Description: new("Asks the user for a color")},
		}},
	})
	assert.Eventually(t, func() bool { return len(h.backend.chat(0).clientTools()) == 1 }, waitTimeout, tick)

	m := mirrorChat(t, client, chatURI)
	startTurn(t, client, chatURI, "t1", "go")
	m.until(t, func(s *ahptypes.ChatState) bool {
		if s.ActiveTurn == nil || len(s.ActiveTurn.ResponseParts) == 0 {
			return false
		}
		running, ok := s.ActiveTurn.ResponseParts[0].Value.(*ahptypes.ToolCallResponsePart).ToolCall.Value.(*ahptypes.ToolCallRunningState)
		return ok && runBy(running, clientID)
	})
	ahptest.Dispatch(t, client, chatURI, &ahptypes.ChatToolCallCompleteAction{
		Type: ahptypes.ActionTypeChatToolCallComplete, TurnId: "t1", ToolCallId: activeToolCallID(&m.state),
		Result: ahptypes.ToolCallResult{
			Success: true, PastTenseMessage: ahptypes.NewStringOrMarkdownPlain("Picked a color"),
			Content: []ahptypes.ToolResultContent{{Value: &ahptypes.ToolResultTextContent{Type: ahptypes.ToolResultContentTypeText, Text: "blue"}}},
		},
	})

	assert.Equal(t, "blue", <-got)
	m.until(t, turnEnded("t1"))
	completed := lastTurn(&m.state).ResponseParts[0].Value.(*ahptypes.ToolCallResponsePart).ToolCall.Value.(*ahptypes.ToolCallCompletedState)
	assert.True(t, completed.Success)
	assertConverged(t, client, m)
}

func TestMoveChatReordersWithinItsSession(t *testing.T) {
	h := startHost(t, nil)
	client, _ := h.Connect(t)
	main := createSession(t, client)
	for _, uri := range []string{"ahp-chat:/b", "ahp-chat:/c"} {
		require.NoError(t, client.Request(t.Context(), "createChat", ahptypes.CreateChatParams{Channel: sessionURI, Chat: uri}, nil))
	}
	session := func() *ahptypes.SessionState {
		var result ahptypes.SubscribeResult
		require.NoError(t, client.Request(t.Context(), "subscribe", ahptypes.SubscribeParams{Channel: sessionURI}, &result))
		return result.Snapshot.State.Session
	}
	order := func() []string {
		var uris []string
		for _, c := range session().Chats {
			uris = append(uris, c.Resource)
		}
		return uris
	}
	move := func(chat string, after *string) error {
		return client.Request(t.Context(), "moveChat", ahptypes.MoveChatParams{
			Channel: chat,
			Destination: ahptypes.ChatMoveDestination{Value: &ahptypes.ChatMoveToSessionDestination{
				Kind: ahptypes.ChatMoveDestinationKindSession, Session: sessionURI, After: after,
			}},
		}, nil)
	}

	require.NoError(t, move("ahp-chat:/c", &main))
	assert.Equal(t, []string{main, "ahp-chat:/c", "ahp-chat:/b"}, order())
	require.NoError(t, move("ahp-chat:/b", nil))
	assert.Equal(t, []string{"ahp-chat:/b", main, "ahp-chat:/c"}, order())
	assert.Equal(t, ahptypes.ErrorCodeInvalidParams, ahptest.RPCCode(t, move(main, nil)), "the default chat is not movable")
	err := client.Request(t.Context(), "moveChat", ahptypes.MoveChatParams{
		Channel: "ahp-chat:/b", Destination: ahptypes.ChatMoveDestination{Value: &ahptypes.ChatMoveToNewSessionDestination{Kind: ahptypes.ChatMoveDestinationKindNewSession}},
	}, nil)
	assert.Equal(t, ahptypes.ErrorCodeInvalidParams, ahptest.RPCCode(t, err))

	// Another default chat: movability follows.
	ahptest.Dispatch(t, client, sessionURI, &ahptypes.SessionDefaultChatChangedAction{Type: ahptypes.ActionTypeSessionDefaultChatChanged, DefaultChat: new("ahp-chat:/c")})
	assert.Eventually(t, func() bool {
		movable := map[string]bool{}
		for _, c := range session().Chats {
			movable[c.Resource] = c.Movable != nil && *c.Movable
		}
		return movable[main] && !movable["ahp-chat:/c"] && movable["ahp-chat:/b"]
	}, waitTimeout, tick)
}
