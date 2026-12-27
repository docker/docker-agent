package chats

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/microsoft/agent-host-protocol/clients/go/ahp"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/ahphost/internal/ahptest"
	"github.com/docker/docker-agent/pkg/ahphost/internal/wire"
	"github.com/docker/docker-agent/pkg/ahphost/protocol"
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

func setPending(t *testing.T, client *ahp.Client, chat, id string, kind ahptypes.PendingMessageKind, message ahptypes.Message) {
	t.Helper()
	ahptest.Dispatch(t, client, chat, &ahptypes.ChatPendingMessageSetAction{
		Type: ahptypes.ActionTypeChatPendingMessageSet, Kind: kind, Id: id, Message: message,
	})
}

func queuePrompt(t *testing.T, client *ahp.Client, chat, id string, message ahptypes.Message) {
	t.Helper()
	setPending(t, client, chat, id, ahptypes.PendingMessageKindQueued, message)
}

func userPrompt(text string, attachments ...ahptypes.MessageAttachment) ahptypes.Message {
	return ahptypes.Message{Text: text, Origin: ahptypes.MessageOrigin{Kind: ahptypes.MessageKindUser}, Attachments: attachments}
}

func openTranscriptSource(t *testing.T, client *ahp.Client) *chatMirror {
	t.Helper()
	const source = "ahp-chat:/source"
	require.NoError(t, client.Request(t.Context(), "createChat", ahptypes.CreateChatParams{Channel: sessionURI, Chat: source}, nil))
	m := mirrorChat(t, client, source)
	startTurn(t, client, source, "s1", "source first")
	m.until(t, turnEnded("s1"))
	return m
}

func blockFirstTurn(release <-chan struct{}) script {
	return func(turn *fakeTurn) {
		if turn.text == "blocked" {
			select {
			case <-release:
			case <-turn.ctx.Done():
				return
			}
		}
		echoes(turn)
	}
}

func pendingVersion(id, text string, kind ahptypes.PendingMessageKind) func(*ahptypes.ChatState) bool {
	return func(s *ahptypes.ChatState) bool {
		m := pendingMessage(s, id)
		return m != nil && m.Message.Text == text && pendingKind(*m) == kind
	}
}

func queuedTurnEnded(turns int) func(*ahptypes.ChatState) bool {
	return func(s *ahptypes.ChatState) bool {
		return len(s.Turns) == turns && s.ActiveTurn == nil
	}
}

func TestQueuedPromptKeepsTheTranscriptItWasAcceptedWith(t *testing.T) {
	release := make(chan struct{})
	h := startHost(t, blockFirstTurn(release))
	client, _ := h.Connect(t)
	chat := createSession(t, client)
	m := mirrorChat(t, client, chat)
	source := openTranscriptSource(t, client)
	startTurn(t, client, chat, "t1", "blocked")

	msg := userPrompt("use the transcript", ahptypes.MessageAttachment{Value: &ahptypes.MessageChatAttachment{
		Type: ahptypes.MessageAttachmentKindChat, Resource: source.state.Resource, Label: "source",
	}})
	msg.Model = &ahptypes.ModelSelection{Id: "smart"}
	queuePrompt(t, client, chat, "q", msg)
	m.until(t, pendingVersion("q", msg.Text, ahptypes.PendingMessageKindQueued))

	startTurn(t, client, source.state.Resource, "s2", "source later")
	source.until(t, turnEnded("s2"))
	close(release)

	m.until(t, queuedTurnEnded(2))
	prompts, models, _ := h.backend.chat(0).snapshot()
	require.Len(t, prompts, 2)
	assert.Equal(t, "use the transcript\n\n<chat name=\"source\">\nUser: source first\nAssistant: re: source first\n</chat>", prompts[1].Message.Content)
	assert.Equal(t, []string{"", "smart"}, models)
	assert.Equal(t, msg, lastTurn(&m.state).Message)
	for i, env := range m.envelopes {
		started, ok := env.Action.Value.(*ahptypes.ChatTurnStartedAction)
		if !ok || started.TurnId != lastTurn(&m.state).Id {
			continue
		}
		require.Equal(t, new("q"), started.QueuedMessageId)
		require.Positive(t, i)
		removed, ok := m.envelopes[i-1].Action.Value.(*ahptypes.ChatPendingMessageRemovedAction)
		require.True(t, ok)
		assert.Equal(t, "q", removed.Id)
		assert.Equal(t, ahptypes.PendingMessageKindQueued, removed.Kind)
		assertConverged(t, client, m)
		return
	}
	t.Fatal("missing queued turn start")
}

func TestQueuedPromptOutlivesItsSourceChat(t *testing.T) {
	for _, dispose := range []bool{false, true} {
		name := "truncate"
		if dispose {
			name = "dispose"
		}
		t.Run(name, func(t *testing.T) {
			release := make(chan struct{})
			h := startHost(t, blockFirstTurn(release))
			client, _ := h.Connect(t)
			chat := createSession(t, client)
			m := mirrorChat(t, client, chat)
			source := openTranscriptSource(t, client)
			startTurn(t, client, chat, "t1", "blocked")

			msg := userPrompt("use the saved turn", ahptypes.MessageAttachment{Value: &ahptypes.MessageChatAttachment{
				Type: ahptypes.MessageAttachmentKindChat, Resource: source.state.Resource, Label: "source", EndTurn: new("s1"),
			}})
			queuePrompt(t, client, chat, "q", msg)
			m.until(t, pendingVersion("q", msg.Text, ahptypes.PendingMessageKindQueued))
			if dispose {
				require.NoError(t, client.Request(t.Context(), "disposeChat", ahptypes.DisposeChatParams{Channel: source.state.Resource}, nil))
			} else {
				ahptest.Dispatch(t, client, source.state.Resource, &ahptypes.ChatTruncatedAction{Type: ahptypes.ActionTypeChatTruncated})
				source.until(t, func(s *ahptypes.ChatState) bool { return len(s.Turns) == 0 })
			}
			close(release)

			m.until(t, queuedTurnEnded(2))
			require.Equal(t, ahptypes.TurnStateComplete, lastTurn(&m.state).State)
			prompts, _, _ := h.backend.chat(0).snapshot()
			require.Len(t, prompts, 2)
			assert.Contains(t, prompts[1].Message.Content, "User: source first\nAssistant: re: source first")
		})
	}
}

func TestQueuedPromptIsReadyBeforeItsEffect(t *testing.T) {
	release := make(chan struct{})
	h := startHost(t, func(turn *fakeTurn) {
		if turn.text == "blocked" {
			def := tools.Tool{Name: "shell"}
			call := tools.ToolCall{ID: "call", Function: tools.FunctionCall{Name: def.Name}}
			turn.emit(runtime.ToolCallConfirmation(call, def, "root", nil))
			select {
			case <-release:
			case <-turn.ctx.Done():
				return
			}
		}
		echoes(turn)
	})
	client, _ := h.Connect(t)
	editor := h.Dial(t)
	_, err := editor.Initialize(t.Context(), "editor", []string{"1.1.0"}, nil)
	require.NoError(t, err)
	chat := createSession(t, client)
	m := mirrorChat(t, client, chat)
	backend := h.backend.chat(0)
	// Keep the confirmation effect blocked while the edit is accepted.
	backend.resumes <- runtime.ResumeRequest{}
	drain := sync.OnceFunc(func() { <-backend.resumes })
	t.Cleanup(drain)

	startTurn(t, client, chat, "t1", "blocked")
	m.until(t, func(s *ahptypes.ChatState) bool { return awaitsConfirmation(s, "t1", activeToolCallID(s)) })
	queuePrompt(t, client, chat, "q", userPrompt("old"))
	m.until(t, pendingVersion("q", "old", ahptypes.PendingMessageKindQueued))
	ahptest.Dispatch(t, client, chat, &ahptypes.ChatToolCallConfirmedAction{
		Type: ahptypes.ActionTypeChatToolCallConfirmed, TurnId: "t1", ToolCallId: activeToolCallID(&m.state),
		Approved: true, Confirmed: new(ahptypes.ToolCallConfirmationReasonUserAction),
	})
	select {
	case <-backend.resuming:
	case <-time.After(waitTimeout):
		t.Fatal("confirmation did not reach the backend")
	}

	path := filepath.Join(t.TempDir(), "pixel.png")
	data := testPNG(t)
	require.NoError(t, os.WriteFile(path, data, 0o600))
	msg := userPrompt("new", ahptypes.MessageAttachment{Value: &ahptypes.MessageResourceAttachment{
		Type: ahptypes.MessageAttachmentKindResource, Uri: wire.FileURI(path), Label: "pixel.png", ContentType: new("image/png"),
	}})
	queuePrompt(t, editor, chat, "q", msg)
	m.until(t, pendingVersion("q", msg.Text, ahptypes.PendingMessageKindQueued))
	require.NoError(t, os.Remove(path))
	close(release)

	m.until(t, queuedTurnEnded(2))
	drain()
	assertConverged(t, editor, m)
	require.Equal(t, ahptypes.TurnStateComplete, lastTurn(&m.state).State)
	assert.Equal(t, msg, lastTurn(&m.state).Message)
	prompts, _, _ := backend.snapshot()
	require.Len(t, prompts, 2)
	assert.Equal(t, "new", prompts[1].Message.Content)
	require.Len(t, prompts[1].Message.MultiContent, 2)
	require.NotNil(t, prompts[1].Message.MultiContent[1].Document)
	assert.Equal(t, data, prompts[1].Message.MultiContent[1].Document.Source.InlineData)
}

func TestQueuedPromptFollowsItsMessage(t *testing.T) {
	release := make(chan struct{})
	h := startHost(t, blockFirstTurn(release))
	client, _ := h.Connect(t)
	chat := createSession(t, client)
	m := mirrorChat(t, client, chat)
	startTurn(t, client, chat, "t1", "blocked")

	queuePrompt(t, client, chat, "q1", userPrompt("old first"))
	queuePrompt(t, client, chat, "q2", userPrompt("old second"))
	queuePrompt(t, client, chat, "q3", userPrompt("removed"))
	queuePrompt(t, client, chat, "q1", userPrompt("new first"))
	queuePrompt(t, client, chat, "q1", userPrompt("invalid", ahptypes.MessageAttachment{Value: &ahptypes.MessageChatAttachment{
		Type: ahptypes.MessageAttachmentKindChat, Resource: "ahp-chat:/missing", Label: "missing",
	}}))
	m.until(t, func(*ahptypes.ChatState) bool { return len(m.rejected) == 1 })

	setPending(t, client, chat, "q2", ahptypes.PendingMessageKindSteering, userPrompt("steer"))
	m.until(t, pendingVersion("q2", "steer", ahptypes.PendingMessageKindSteering))
	ahptest.Dispatch(t, client, chat, &ahptypes.ChatPendingMessageRemovedAction{
		Type: ahptypes.ActionTypeChatPendingMessageRemoved, Kind: ahptypes.PendingMessageKindQueued, Id: "q3",
	})
	m.until(t, func(s *ahptypes.ChatState) bool { return pendingMessage(s, "q3") == nil })
	h.Server.Hub().Do(func(tx *protocol.Tx) {
		c := chatOf(tx, chat)
		prompts := c.queuedPrompts
		assert.Len(t, prompts, 1)
		assert.NotContains(t, prompts, "q2")
		assert.NotContains(t, prompts, "q3")
		assert.Equal(t, prompts["q1"].bytes, c.queuedBudget.used)
	})

	queuePrompt(t, client, chat, "q2", userPrompt("new second"))
	m.until(t, pendingVersion("q2", "new second", ahptypes.PendingMessageKindQueued))
	// A late steering removal must leave the queued replacement intact.
	h.Server.Hub().Dispatch(chat, ahptypes.StateAction{Value: &ahptypes.ChatPendingMessageRemovedAction{
		Type: ahptypes.ActionTypeChatPendingMessageRemoved, Kind: ahptypes.PendingMessageKindSteering, Id: "q2",
	}})
	close(release)
	m.until(t, queuedTurnEnded(3))

	// An idle chat starts a reused ID immediately.
	queuePrompt(t, client, chat, "q3", userPrompt("reused"))
	m.until(t, queuedTurnEnded(4))
	prompts, _, _ := h.backend.chat(0).snapshot()
	require.Len(t, prompts, 4)
	assert.Equal(t, "new first", prompts[1].Message.Content)
	assert.Equal(t, "new second", prompts[2].Message.Content)
	assert.Equal(t, "reused", prompts[3].Message.Content)
	h.Server.Hub().Do(func(tx *protocol.Tx) {
		c := chatOf(tx, chat)
		assert.Empty(t, c.queuedPrompts)
		assert.Zero(t, c.queuedBudget.used)
	})
	assertConverged(t, client, m)
}

func TestQueuedPromptBudgetIsSharedAndPreservesRejectedEdits(t *testing.T) {
	release := make(chan struct{})
	h := startHost(t, blockFirstTurn(release))
	h.Server.Hub().Do(func(*protocol.Tx) {
		h.chats.store.queuedBudget.limit = 5500
	})
	client, _ := h.Connect(t)
	chat := createSession(t, client)
	m := mirrorChat(t, client, chat)
	const otherSession = "ahp-session:/other"
	other := createSessionWith(t, client, ahptypes.CreateSessionParams{Channel: otherSession})
	otherMirror := mirrorChat(t, client, other)
	transcriptText := strings.Repeat("x", 1500)
	startTurn(t, client, other, "source", transcriptText)
	otherMirror.until(t, turnEnded("source"))
	startTurn(t, client, other, "t1", "blocked")
	startTurn(t, client, chat, "t1", "blocked")

	path := filepath.Join(t.TempDir(), "attachment.pdf")
	data := bytes.Repeat([]byte("a"), 3000)
	require.NoError(t, os.WriteFile(path, data, 0o600))
	file := ahptypes.MessageAttachment{Value: &ahptypes.MessageResourceAttachment{
		Type: ahptypes.MessageAttachmentKindResource, Uri: wire.FileURI(path), Label: "attachment.pdf", ContentType: new("application/pdf"),
	}}
	transcript := ahptypes.MessageAttachment{Value: &ahptypes.MessageChatAttachment{
		Type: ahptypes.MessageAttachmentKindChat, Resource: other, Label: "source",
	}}
	accepted := userPrompt("original", file)
	queuePrompt(t, client, chat, "q", accepted)
	m.until(t, pendingVersion("q", "original", ahptypes.PendingMessageKindQueued))
	// An equal-sized edit can reuse the entry's existing budget.
	accepted = userPrompt("accepted", file)
	queuePrompt(t, client, chat, "q", accepted)
	m.until(t, pendingVersion("q", "accepted", ahptypes.PendingMessageKindQueued))

	queuePrompt(t, client, other, "q", userPrompt("transcript", transcript))
	otherMirror.until(t, func(s *ahptypes.ChatState) bool {
		return len(otherMirror.rejected) > 0 || len(s.QueuedMessages) > 0
	})
	require.Len(t, otherMirror.rejected, 1)
	assert.Empty(t, otherMirror.state.QueuedMessages)
	require.NotNil(t, otherMirror.rejected[0].RejectionReason)
	assert.Contains(t, *otherMirror.rejected[0].RejectionReason, "queued prompt byte budget")

	queuePrompt(t, client, chat, "q", userPrompt("too large", file, transcript))
	m.until(t, func(s *ahptypes.ChatState) bool {
		return len(m.rejected) > 0 || pendingVersion("q", "too large", ahptypes.PendingMessageKindQueued)(s)
	})
	require.Len(t, m.rejected, 1)
	assert.Equal(t, accepted, pendingMessage(&m.state, "q").Message)
	require.NoError(t, os.Remove(path))
	close(release)

	m.until(t, queuedTurnEnded(2))
	otherMirror.until(t, turnEnded("t1"))
	assert.Equal(t, accepted, lastTurn(&m.state).Message)
	prompts, _, _ := h.backend.chat(0).snapshot()
	require.Len(t, prompts, 2)
	require.Len(t, prompts[1].Message.MultiContent, 2)
	require.NotNil(t, prompts[1].Message.MultiContent[1].Document)
	assert.Equal(t, data, prompts[1].Message.MultiContent[1].Document.Source.InlineData)

	queuePrompt(t, client, other, "q", userPrompt("transcript", transcript))
	otherMirror.until(t, queuedTurnEnded(3))
	prompts, _, _ = h.backend.chat(1).snapshot()
	require.Len(t, prompts, 3)
	assert.Contains(t, prompts[2].Message.Content, "User: "+transcriptText)
}

func TestQueuedPromptBudgetIsReleasedOnDisposal(t *testing.T) {
	h := startHost(t, blockFirstTurn(make(chan struct{})))
	client, _ := h.Connect(t)
	chat := createSession(t, client)
	const side = "ahp-chat:/side"
	require.NoError(t, client.Request(t.Context(), "createChat", ahptypes.CreateChatParams{Channel: sessionURI, Chat: side}, nil))
	for _, uri := range []string{chat, side} {
		m := mirrorChat(t, client, uri)
		startTurn(t, client, uri, "t1", "blocked")
		queuePrompt(t, client, uri, "q", userPrompt(uri))
		m.until(t, pendingVersion("q", uri, ahptypes.PendingMessageKindQueued))
	}

	var defaultBytes int64
	h.Server.Hub().Do(func(tx *protocol.Tx) {
		defaultBytes = chatOf(tx, chat).queuedPrompts["q"].bytes
		assert.Positive(t, defaultBytes)
		assert.Greater(t, h.chats.store.queuedBudget.used, defaultBytes)
	})
	require.NoError(t, client.Request(t.Context(), "disposeChat", ahptypes.DisposeChatParams{Channel: side}, nil))
	h.Server.Hub().Do(func(*protocol.Tx) {
		assert.Equal(t, defaultBytes, h.chats.store.queuedBudget.used)
	})
	require.NoError(t, client.Request(t.Context(), "disposeSession", ahptypes.DisposeSessionParams{Channel: sessionURI}, nil))
	h.Server.Hub().Do(func(*protocol.Tx) {
		assert.Zero(t, h.chats.store.queuedBudget.used)
	})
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
