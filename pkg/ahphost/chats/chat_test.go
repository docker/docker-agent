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

func TestTurnStartMaterializedPromptChargedToEffectBudget(t *testing.T) {
	h := startHost(t, nil)
	client, _ := h.Connect(t)
	chat := createSession(t, client)
	m := mirrorChat(t, client, chat)

	path := filepath.Join(t.TempDir(), "attachment.pdf")
	data := bytes.Repeat([]byte("a"), 4096)
	require.NoError(t, os.WriteFile(path, data, 0o600))
	file := ahptypes.MessageAttachment{Value: &ahptypes.MessageResourceAttachment{
		Type:        ahptypes.MessageAttachmentKindResource,
		Uri:         wire.FileURI(path),
		Label:       "attachment.pdf",
		ContentType: new("application/pdf"),
	}}
	msg := userPrompt("read this", file)

	// Budget exceeds the small received JSON plus per-entry overhead,
	// but is smaller than the materialized attachment prompt.
	h.Server.Hub().SetEffectBudget(2000)
	ahptest.Dispatch(t, client, chat, &ahptypes.ChatTurnStartedAction{
		Type:      ahptypes.ActionTypeChatTurnStarted,
		TurnId:    "t1",
		Message:   msg,
		StartedAt: wire.Timestamp(time.Now()),
	})
	m.until(t, func(s *ahptypes.ChatState) bool {
		return len(m.rejected) > 0 || s.ActiveTurn != nil || len(s.Turns) > 0
	})
	require.Len(t, m.rejected, 1)
	require.NotNil(t, m.rejected[0].RejectionReason)
	assert.Contains(t, *m.rejected[0].RejectionReason, "effect queue byte budget")
	assert.Nil(t, m.state.ActiveTurn)
	assert.Empty(t, m.state.Turns)

	h.Server.Hub().SetEffectBudget(64 << 20)
	ahptest.Dispatch(t, client, chat, &ahptypes.ChatTurnStartedAction{
		Type:      ahptypes.ActionTypeChatTurnStarted,
		TurnId:    "t1",
		Message:   msg,
		StartedAt: wire.Timestamp(time.Now()),
	})
	m.until(t, turnEnded("t1"))
	prompts, _, _ := h.backend.chat(0).snapshot()
	require.Len(t, prompts, 1)
	require.Len(t, prompts[0].Message.MultiContent, 2)
	require.NotNil(t, prompts[0].Message.MultiContent[1].Document)
	assert.Equal(t, data, prompts[0].Message.MultiContent[1].Document.Source.InlineData)
}

func TestInputCompletionSavedDraftChargedToEffectBudget(t *testing.T) {
	largeDraft := strings.Repeat("x", 4096)
	setup := func(t *testing.T) (*testHost, *ahp.Client, string, *chatMirror, <-chan fakeAnswer) {
		t.Helper()
		answers := make(chan fakeAnswer, 1)
		h := startHost(t, func(turn *fakeTurn) {
			answer, ok := turn.ask(&runtime.ElicitationRequestEvent{
				ElicitationID: "e1", Message: "Notes",
				Schema: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"note": map[string]any{"type": "string"},
					},
					"required": []any{"note"},
				},
			})
			if ok {
				answers <- answer
			}
		})
		client, _ := h.Connect(t)
		chat := createSession(t, client)
		m := mirrorChat(t, client, chat)
		startTurn(t, client, chat, "t1", "go")
		m.until(t, func(s *ahptypes.ChatState) bool { return openInput(s, "e1") != nil })

		ahptest.Dispatch(t, client, chat, &ahptypes.ChatInputAnswerChangedAction{
			Type:       ahptypes.ActionTypeChatInputAnswerChanged,
			RequestId:  "e1",
			QuestionId: "note",
			Answer: &ahptypes.ChatInputAnswer{Value: &ahptypes.ChatInputAnswered{
				State: ahptypes.ChatInputAnswerStateSubmitted,
				Value: ahptypes.ChatInputAnswerValue{Value: &ahptypes.ChatInputTextAnswerValue{
					Kind: ahptypes.ChatInputAnswerValueKindText, Value: largeDraft,
				}},
			}},
		})
		m.until(t, func(s *ahptypes.ChatState) bool {
			req := openInput(s, "e1")
			return req != nil && len(req.Answers) == 1
		})

		// Budget exceeds the tiny completion payload plus per-entry overhead,
		// but is smaller than the merged saved draft retained by the effect.
		h.Server.Hub().SetEffectBudget(2000)
		ahptest.Dispatch(t, client, chat, &ahptypes.ChatInputCompletedAction{
			Type:      ahptypes.ActionTypeChatInputCompleted,
			RequestId: "e1",
			Response:  ahptypes.ChatInputResponseKindAccept,
		})
		m.until(t, func(s *ahptypes.ChatState) bool {
			return len(m.rejected) > 0 || openInput(s, "e1") == nil
		})
		require.Len(t, m.rejected, 1)
		require.NotNil(t, m.rejected[0].RejectionReason)
		assert.Contains(t, *m.rejected[0].RejectionReason, "effect queue byte budget")
		assert.NotNil(t, openInput(&m.state, "e1"))

		return h, client, chat, m, answers
	}

	awaitAnswer := func(t *testing.T, m *chatMirror, answers <-chan fakeAnswer) fakeAnswer {
		t.Helper()
		m.until(t, func(s *ahptypes.ChatState) bool {
			return len(m.rejected) > 1 || openInput(s, "e1") == nil
		})
		require.Len(t, m.rejected, 1, "completion action unexpectedly rejected")
		select {
		case answer := <-answers:
			return answer
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for elicitation answer")
			return fakeAnswer{}
		}
	}

	t.Run("accept succeeds after budget increase", func(t *testing.T) {
		h, client, chat, m, answers := setup(t)
		h.Server.Hub().SetEffectBudget(64 << 20)
		ahptest.Dispatch(t, client, chat, &ahptypes.ChatInputCompletedAction{
			Type:      ahptypes.ActionTypeChatInputCompleted,
			RequestId: "e1",
			Response:  ahptypes.ChatInputResponseKindAccept,
		})
		answer := awaitAnswer(t, m, answers)
		assert.Equal(t, tools.ElicitationActionAccept, answer.action)
		assert.Equal(t, map[string]any{"note": largeDraft}, answer.content)
		m.until(t, turnEnded("t1"))
		assertConverged(t, client, m)
	})

	for _, tc := range []struct {
		name     string
		response ahptypes.ChatInputResponseKind
		want     tools.ElicitationAction
	}{
		{name: "decline succeeds under tight budget", response: ahptypes.ChatInputResponseKindDecline, want: tools.ElicitationActionDecline},
		{name: "cancel succeeds under tight budget", response: ahptypes.ChatInputResponseKindCancel, want: tools.ElicitationActionCancel},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, client, chat, m, answers := setup(t)
			ahptest.Dispatch(t, client, chat, &ahptypes.ChatInputCompletedAction{
				Type:      ahptypes.ActionTypeChatInputCompleted,
				RequestId: "e1",
				Response:  tc.response,
			})
			answer := awaitAnswer(t, m, answers)
			assert.Equal(t, tc.want, answer.action)
			assert.Nil(t, answer.content)
			m.until(t, turnEnded("t1"))
			assertConverged(t, client, m)
		})
	}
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

func dialPeer(t *testing.T, h *testHost, id string) *ahp.Client {
	t.Helper()
	peer := h.Dial(t)
	_, err := peer.Initialize(t.Context(), id, []string{"1.1.0"}, nil)
	require.NoError(t, err)
	return peer
}

func countAccepted(m *chatMirror, typ ahptypes.ActionType) int {
	n := 0
	for _, env := range m.envelopes {
		if env.Origin != nil && env.RejectionReason == nil && string(typ) == ahptest.ActionType(env.Action) {
			n++
		}
	}
	return n
}

func TestSteeringMutationBeforeDelayedSetEffect(t *testing.T) {
	setup := func(t *testing.T) (
		h *testHost, client, clientA, clientB *ahp.Client, chat string, m *chatMirror,
		backend *fakeChat, release chan struct{}, drain func(),
	) {
		t.Helper()
		release = make(chan struct{})
		h = startHost(t, func(turn *fakeTurn) {
			if turn.text == "blocked" {
				def := tools.Tool{Name: "shell"}
				call := tools.ToolCall{ID: "call", Function: tools.FunctionCall{Name: def.Name}}
				turn.emit(runtime.ToolCallConfirmation(call, def, "root", nil))
				select {
				case <-release:
				case <-turn.ctx.Done():
					return
				}
				turn.readSteers()
			}
			echoes(turn)
		})
		client, _ = h.Connect(t)
		blocker := dialPeer(t, h, "blocker")
		clientA = dialPeer(t, h, "client-a")
		clientB = dialPeer(t, h, "client-b")
		chat = createSession(t, client)
		m = mirrorChat(t, client, chat)
		backend = h.backend.chat(0)
		// Block the channel's effect queue on a tool confirmation so subsequent
		// steering set effects stay queued while another client mutates the entry.
		backend.resumes <- runtime.ResumeRequest{}
		drain = sync.OnceFunc(func() { <-backend.resumes })
		t.Cleanup(drain)

		startTurn(t, client, chat, "t1", "blocked")
		m.until(t, func(s *ahptypes.ChatState) bool { return awaitsConfirmation(s, "t1", activeToolCallID(s)) })
		ahptest.Dispatch(t, blocker, chat, &ahptypes.ChatToolCallConfirmedAction{
			Type: ahptypes.ActionTypeChatToolCallConfirmed, TurnId: "t1", ToolCallId: activeToolCallID(&m.state),
			Approved: true, Confirmed: new(ahptypes.ToolCallConfirmationReasonUserAction),
		})
		select {
		case <-backend.resuming:
		case <-time.After(waitTimeout):
			t.Fatal("confirmation did not reach the backend")
		}
		return h, client, clientA, clientB, chat, m, backend, release, drain
	}

	t.Run("remove", func(t *testing.T) {
		_, client, clientA, clientB, chat, m, backend, release, drain := setup(t)

		setPending(t, clientA, chat, "s1", ahptypes.PendingMessageKindSteering, userPrompt("stale steer"))
		m.until(t, pendingVersion("s1", "stale steer", ahptypes.PendingMessageKindSteering))

		ahptest.Dispatch(t, clientB, chat, &ahptypes.ChatPendingMessageRemovedAction{
			Type: ahptypes.ActionTypeChatPendingMessageRemoved, Kind: ahptypes.PendingMessageKindSteering, Id: "s1",
		})
		m.until(t, func(s *ahptypes.ChatState) bool { return pendingMessage(s, "s1") == nil })
		require.Empty(t, m.rejected)

		drain()
		// Wait for clientA's queued effect to finish before the turn reads steers.
		ahptest.Dispatch(t, clientA, chat, &ahptypes.ChatIsReadChangedAction{
			Type: ahptypes.ActionTypeChatIsReadChanged, IsRead: true,
		})
		m.until(t, func(s *ahptypes.ChatState) bool { return s.Status.Has(ahptypes.SessionStatusIsRead) })

		close(release)
		m.until(t, turnEnded("t1"))

		calls, _, delivered := backend.steerSnapshot()
		assert.Empty(t, calls)
		assert.Empty(t, delivered)
		assert.Empty(t, m.state.QueuedMessages)
		assert.Empty(t, m.rejected)
		assertConverged(t, client, m)
	})

	t.Run("convert_to_queued", func(t *testing.T) {
		h, client, clientA, clientB, chat, m, backend, release, drain := setup(t)

		setPending(t, clientA, chat, "s1", ahptypes.PendingMessageKindSteering, userPrompt("stale steer"))
		m.until(t, pendingVersion("s1", "stale steer", ahptypes.PendingMessageKindSteering))

		path := filepath.Join(t.TempDir(), "pixel.png")
		data := testPNG(t)
		require.NoError(t, os.WriteFile(path, data, 0o600))
		msg := userPrompt("now queued", ahptypes.MessageAttachment{Value: &ahptypes.MessageResourceAttachment{
			Type: ahptypes.MessageAttachmentKindResource, Uri: wire.FileURI(path), Label: "pixel.png", ContentType: new("image/png"),
		}})
		queuePrompt(t, clientB, chat, "s1", msg)
		m.until(t, pendingVersion("s1", msg.Text, ahptypes.PendingMessageKindQueued))
		require.NoError(t, os.Remove(path))

		drain()
		ahptest.Dispatch(t, clientB, chat, &ahptypes.ChatIsReadChangedAction{
			Type: ahptypes.ActionTypeChatIsReadChanged, IsRead: true,
		})
		m.until(t, func(s *ahptypes.ChatState) bool { return s.Status.Has(ahptypes.SessionStatusIsRead) })

		close(release)
		m.until(t, queuedTurnEnded(2))

		calls, _, delivered := backend.steerSnapshot()
		assert.Empty(t, calls)
		assert.Empty(t, delivered)
		prompts, _, _ := backend.snapshot()
		require.Len(t, prompts, 2)
		assert.Equal(t, "now queued", prompts[1].Message.Content)
		require.Len(t, prompts[1].Message.MultiContent, 2)
		require.NotNil(t, prompts[1].Message.MultiContent[1].Document)
		assert.Equal(t, data, prompts[1].Message.MultiContent[1].Document.Source.InlineData)
		h.Server.Hub().Do(func(tx *protocol.Tx) {
			c := chatOf(tx, chat)
			assert.Empty(t, c.queuedPrompts)
			assert.Zero(t, c.queuedBudget.used)
		})
		assert.Empty(t, m.rejected)
		assertConverged(t, client, m)
	})

	t.Run("edit", func(t *testing.T) {
		_, client, clientA, clientB, chat, m, backend, release, drain := setup(t)

		setPending(t, clientA, chat, "s1", ahptypes.PendingMessageKindSteering, userPrompt("old steer"))
		m.until(t, pendingVersion("s1", "old steer", ahptypes.PendingMessageKindSteering))

		setPending(t, clientB, chat, "s1", ahptypes.PendingMessageKindSteering, userPrompt("edited steer"))
		m.until(t, pendingVersion("s1", "edited steer", ahptypes.PendingMessageKindSteering))

		drain()
		ahptest.Dispatch(t, clientB, chat, &ahptypes.ChatIsReadChangedAction{
			Type: ahptypes.ActionTypeChatIsReadChanged, IsRead: true,
		})
		m.until(t, func(s *ahptypes.ChatState) bool { return s.Status.Has(ahptypes.SessionStatusIsRead) })

		close(release)
		m.until(t, turnEnded("t1"))

		calls, _, delivered := backend.steerSnapshot()
		require.Len(t, calls, 1)
		assert.Equal(t, "s1", calls[0].ID)
		assert.Equal(t, "edited steer", calls[0].Content)
		require.Len(t, delivered, 1)
		assert.Equal(t, "s1", delivered[0].ID)
		assert.Equal(t, "edited steer", delivered[0].Content)
		assert.Empty(t, m.state.QueuedMessages)
		assert.Empty(t, m.rejected)
		assertConverged(t, client, m)
	})
}

func TestSteeringConsumptionBoundary(t *testing.T) {
	take := make(chan struct{})
	taken := make(chan struct{})
	emit := make(chan struct{})
	emitted := make(chan struct{})
	finish := make(chan struct{})
	h := startHost(t, func(turn *fakeTurn) {
		turn.emit(runtime.AgentChoice("root", "s", "working"))
		select {
		case <-take:
		case <-turn.ctx.Done():
			return
		}
		steers := turn.takeSteers()
		close(taken)
		select {
		case <-emit:
		case <-turn.ctx.Done():
			return
		}
		turn.emitSteers(steers)
		close(emitted)
		select {
		case <-finish:
		case <-turn.ctx.Done():
			return
		}
		turn.readSteers()
	})
	client, _ := h.Connect(t)
	chat := createSession(t, client)
	m := mirrorChat(t, client, chat)
	backend := h.backend.chat(0)

	startTurn(t, client, chat, "t1", "go")
	m.until(t, func(s *ahptypes.ChatState) bool { return s.ActiveTurn != nil && len(s.ActiveTurn.ResponseParts) > 0 })

	setPending(t, client, chat, "s1", ahptypes.PendingMessageKindSteering, userPrompt("first"))
	m.until(t, pendingVersion("s1", "first", ahptypes.PendingMessageKindSteering))
	require.Eventually(t, func() bool {
		calls, _, _ := backend.steerSnapshot()
		return len(calls) == 1
	}, waitTimeout, tick)

	close(take)
	<-taken

	// Runtime has taken s1, before UserMessageEvent is published: mutations must be rejected.
	setPending(t, client, chat, "s1", ahptypes.PendingMessageKindSteering, userPrompt("late edit"))
	queuePrompt(t, client, chat, "s1", userPrompt("late queued"))
	ahptest.Dispatch(t, client, chat, &ahptypes.ChatPendingMessageRemovedAction{
		Type: ahptypes.ActionTypeChatPendingMessageRemoved, Kind: ahptypes.PendingMessageKindSteering, Id: "s1",
	})
	m.until(t, func(*ahptypes.ChatState) bool { return len(m.rejected) == 3 })
	for _, r := range m.rejected {
		require.NotNil(t, r.RejectionReason)
		assert.Equal(t, errSteerHandedIn.Error(), *r.RejectionReason)
	}
	assert.True(t, pendingVersion("s1", "first", ahptypes.PendingMessageKindSteering)(&m.state))
	h.Server.Hub().Do(func(tx *protocol.Tx) {
		c := chatOf(tx, chat)
		assert.Empty(t, c.queuedPrompts)
		assert.Zero(t, c.queuedBudget.used)
	})

	// Hold the hub lock while UserMessageEvent is delivered to the runner:
	// the runner must not pop its steer record before the hub removes the
	// pending entry in the same transaction.
	runner := h.chats.runner(chat)
	require.NotNil(t, runner)
	consuming := make(chan struct{})
	runner.onConsumeSteer = sync.OnceFunc(func() { close(consuming) })
	h.Server.Hub().Do(func(tx *protocol.Tx) {
		close(emit)
		select {
		case <-emitted:
		case <-time.After(waitTimeout):
			t.Fatal("steer event was not received by runner")
		}
		select {
		case <-consuming:
		case <-time.After(waitTimeout):
			t.Fatal("runner did not reach consumeSteer")
		}
		c := chatOf(tx, chat)
		require.NotNil(t, pendingMessage(c.state, "s1"))
		require.ErrorIs(t, runner.withdrawSteer("s1"), errSteerHandedIn)
		runner.mu.Lock()
		defer runner.mu.Unlock()
		require.Len(t, runner.steers, 1)
		assert.Equal(t, "s1", runner.steers[0].id)
	})
	m.until(t, func(s *ahptypes.ChatState) bool { return pendingMessage(s, "s1") == nil })

	// A removal after server removal is rejected as missing; a new set with the same ID succeeds.
	ahptest.Dispatch(t, client, chat, &ahptypes.ChatPendingMessageRemovedAction{
		Type: ahptypes.ActionTypeChatPendingMessageRemoved, Kind: ahptypes.PendingMessageKindSteering, Id: "s1",
	})
	m.until(t, func(*ahptypes.ChatState) bool { return len(m.rejected) == 4 })
	setPending(t, client, chat, "s1", ahptypes.PendingMessageKindSteering, userPrompt("second"))
	m.until(t, pendingVersion("s1", "second", ahptypes.PendingMessageKindSteering))
	require.Eventually(t, func() bool {
		calls, _, _ := backend.steerSnapshot()
		return len(calls) == 2
	}, waitTimeout, tick)

	close(finish)
	m.until(t, turnEnded("t1"))

	_, _, delivered := backend.steerSnapshot()
	require.Len(t, delivered, 2)
	assert.Equal(t, []string{"first", "second"}, []string{delivered[0].Content, delivered[1].Content})
	assert.Empty(t, m.state.QueuedMessages)
	assertConverged(t, client, m)
}

func TestSteeringConsumedWithoutEventIsRemovedOnTurnEnd(t *testing.T) {
	take := make(chan struct{})
	h := startHost(t, func(turn *fakeTurn) {
		turn.emit(runtime.AgentChoice("root", "s", "working"))
		select {
		case <-take:
		case <-turn.ctx.Done():
			return
		}
		// Dequeue without emitting UserMessageEvent before the turn ends.
		_ = turn.takeSteers()
	})
	client, _ := h.Connect(t)
	chat := createSession(t, client)
	m := mirrorChat(t, client, chat)
	backend := h.backend.chat(0)

	startTurn(t, client, chat, "t1", "go")
	m.until(t, func(s *ahptypes.ChatState) bool { return s.ActiveTurn != nil && len(s.ActiveTurn.ResponseParts) > 0 })

	setPending(t, client, chat, "s1", ahptypes.PendingMessageKindSteering, userPrompt("taken"))
	m.until(t, pendingVersion("s1", "taken", ahptypes.PendingMessageKindSteering))
	require.Eventually(t, func() bool {
		calls, _, _ := backend.steerSnapshot()
		return len(calls) == 1
	}, waitTimeout, tick)

	close(take)
	m.until(t, func(s *ahptypes.ChatState) bool { return turnEnded("t1")(s) && len(s.QueuedMessages) == 0 })
	assert.Empty(t, m.rejected)
	assertConverged(t, client, m)
}

func TestSteeringIdenticalUpsertAndHeldWhileIdle(t *testing.T) {
	readT1 := make(chan struct{})
	h := startHost(t, func(turn *fakeTurn) {
		turn.emit(runtime.AgentChoice("root", "s", turn.text))
		switch turn.text {
		case "t1":
			select {
			case <-readT1:
			case <-turn.ctx.Done():
				return
			}
			turn.readSteers()
		case "t3":
			turn.readSteers()
		}
	})
	client, _ := h.Connect(t)
	chat := createSession(t, client)
	m := mirrorChat(t, client, chat)
	backend := h.backend.chat(0)

	// Identical upsert while streaming must not withdraw, re-enqueue, or reorder.
	startTurn(t, client, chat, "t1", "t1")
	m.until(t, func(s *ahptypes.ChatState) bool { return s.ActiveTurn != nil && len(s.ActiveTurn.ResponseParts) > 0 })

	setPending(t, client, chat, "s1", ahptypes.PendingMessageKindSteering, userPrompt("first"))
	setPending(t, client, chat, "s2", ahptypes.PendingMessageKindSteering, userPrompt("second"))
	m.until(t, func(s *ahptypes.ChatState) bool { return len(s.QueuedMessages) == 2 })
	require.Eventually(t, func() bool {
		calls, _, _ := backend.steerSnapshot()
		return len(calls) == 2
	}, waitTimeout, tick)

	setPending(t, client, chat, "s1", ahptypes.PendingMessageKindSteering, userPrompt("first"))
	m.until(t, func(*ahptypes.ChatState) bool { return countAccepted(m, ahptypes.ActionTypeChatPendingMessageSet) == 3 })

	calls, cancelCalls, _ := backend.steerSnapshot()
	assert.Empty(t, cancelCalls)
	require.Len(t, calls, 2)
	assert.Equal(t, []string{"s1", "s2"}, []string{calls[0].ID, calls[1].ID})

	close(readT1)
	m.until(t, turnEnded("t1"))
	_, _, delivered := backend.steerSnapshot()
	require.Len(t, delivered, 2)
	assert.Equal(t, []string{"s1", "s2"}, []string{delivered[0].ID, delivered[1].ID})
	assert.Equal(t, []string{"first", "second"}, []string{delivered[0].Content, delivered[1].Content})

	// Held while idle with distinct IDs and identical upsert, then carried across an unread turn.
	setPending(t, client, chat, "s3", ahptypes.PendingMessageKindSteering, userPrompt("idle one"))
	setPending(t, client, chat, "s4", ahptypes.PendingMessageKindSteering, userPrompt("idle two"))
	setPending(t, client, chat, "s3", ahptypes.PendingMessageKindSteering, userPrompt("idle one"))
	m.until(t, func(s *ahptypes.ChatState) bool {
		return len(s.QueuedMessages) == 2 && countAccepted(m, ahptypes.ActionTypeChatPendingMessageSet) == 6
	})
	assert.Nil(t, m.state.ActiveTurn)
	calls, _, _ = backend.steerSnapshot()
	assert.Len(t, calls, 2, "idle steers stay held until a turn streams")

	// t2 does not read steers; they remain held for t3.
	startTurn(t, client, chat, "t2", "t2")
	m.until(t, turnEnded("t2"))
	require.Len(t, m.state.QueuedMessages, 2)
	assert.Equal(t, []string{"s3", "s4"}, []string{m.state.QueuedMessages[0].Id, m.state.QueuedMessages[1].Id})

	startTurn(t, client, chat, "t3", "t3")
	m.until(t, turnEnded("t3"))
	_, _, delivered = backend.steerSnapshot()
	require.Len(t, delivered, 4)
	assert.Equal(t, []string{"s3", "s4"}, []string{delivered[2].ID, delivered[3].ID})
	assert.Equal(t, []string{"idle one", "idle two"}, []string{delivered[2].Content, delivered[3].Content})
	assert.Empty(t, m.state.QueuedMessages)
	assert.Empty(t, m.rejected)
	assertConverged(t, client, m)
}

func TestSteeringOrdinaryPromptWithSameTextDoesNotRetireSteer(t *testing.T) {
	readSteer := make(chan struct{})
	h := startHost(t, func(turn *fakeTurn) {
		if turn.text == "same" {
			// Real runtime emits the turn's own prompt as a UserMessageEvent
			// before draining the steering queue.
			turn.emit(runtime.UserMessage(turn.text, "s", nil))
			turn.emit(runtime.AgentChoice("root", "s", "working"))
			select {
			case <-readSteer:
			case <-turn.ctx.Done():
				return
			}
			turn.readSteers()
			return
		}
		echoes(turn)
	})
	client, _ := h.Connect(t)
	chat := createSession(t, client)
	m := mirrorChat(t, client, chat)
	backend := h.backend.chat(0)

	setPending(t, client, chat, "s1", ahptypes.PendingMessageKindSteering, userPrompt("same"))
	m.until(t, pendingVersion("s1", "same", ahptypes.PendingMessageKindSteering))

	startTurn(t, client, chat, "t1", "same")
	m.until(t, func(s *ahptypes.ChatState) bool { return s.ActiveTurn != nil && len(s.ActiveTurn.ResponseParts) > 0 })

	// The ordinary prompt must not retire the still-unread steer with the same text.
	require.True(t, pendingVersion("s1", "same", ahptypes.PendingMessageKindSteering)(&m.state))

	// Converting s1 to queued must withdraw the old steer from the runtime.
	queuePrompt(t, client, chat, "s1", userPrompt("queued replacement"))
	m.until(t, pendingVersion("s1", "queued replacement", ahptypes.PendingMessageKindQueued))

	close(readSteer)
	m.until(t, queuedTurnEnded(2))

	_, cancelCalls, delivered := backend.steerSnapshot()
	assert.Empty(t, delivered)
	assert.Equal(t, []string{"s1"}, cancelCalls)
	prompts, _, _ := backend.snapshot()
	require.Len(t, prompts, 2)
	assert.Equal(t, "same", prompts[0].Message.Content)
	assert.Equal(t, "queued replacement", prompts[1].Message.Content)
	assert.Empty(t, m.state.QueuedMessages)
	assert.Empty(t, m.rejected)
	assertConverged(t, client, m)
}

func TestSteeringRetryDoesNotDeliverToCancelledTurn(t *testing.T) {
	emitS1 := make(chan struct{})
	afterRetry := make(chan struct{})
	h := startHost(t, func(turn *fakeTurn) {
		if turn.text == "t1" {
			def := tools.Tool{Name: "shell"}
			call := tools.ToolCall{ID: "call", Function: tools.FunctionCall{Name: def.Name}}
			turn.emit(runtime.ToolCallConfirmation(call, def, "root", nil))
			select {
			case <-emitS1:
			case <-turn.ctx.Done():
				return
			}
			turn.readSteers()
			// Unbuffered send completes only after observe finishes consumeSteer and any retry.
			turn.emit(runtime.AgentChoice("root", "s", "after-s1"))
			turn.readSteers()
			close(afterRetry)
			<-turn.ctx.Done()
			return
		}
		// Emit before reading steers so begin(run) has handed off held steers.
		echoes(turn)
		turn.readSteers()
	})
	client, _ := h.Connect(t)
	blocker := dialPeer(t, h, "blocker")
	clientA := dialPeer(t, h, "client-a")
	clientB := dialPeer(t, h, "client-b")
	chat := createSession(t, client)
	m := mirrorChat(t, client, chat)
	backend := h.backend.chat(0)

	startTurn(t, client, chat, "t1", "t1")
	m.until(t, func(s *ahptypes.ChatState) bool { return awaitsConfirmation(s, "t1", activeToolCallID(s)) })

	setPending(t, clientA, chat, "s1", ahptypes.PendingMessageKindSteering, userPrompt("first steer"))
	require.Eventually(t, func() bool {
		calls, _, _ := backend.steerSnapshot()
		return len(calls) == 1
	}, waitTimeout, tick)

	// Block the channel's effect queue so the cancel effect stays queued.
	backend.resumes <- runtime.ResumeRequest{}
	drain := sync.OnceFunc(func() { <-backend.resumes })
	t.Cleanup(drain)

	ahptest.Dispatch(t, blocker, chat, &ahptypes.ChatToolCallConfirmedAction{
		Type: ahptypes.ActionTypeChatToolCallConfirmed, TurnId: "t1", ToolCallId: activeToolCallID(&m.state),
		Approved: true, Confirmed: new(ahptypes.ToolCallConfirmationReasonUserAction),
	})
	select {
	case <-backend.resuming:
	case <-time.After(waitTimeout):
		t.Fatal("confirmation did not reach the backend")
	}

	ahptest.Dispatch(t, clientA, chat, &ahptypes.ChatTurnCancelledAction{
		Type: ahptypes.ActionTypeChatTurnCancelled, TurnId: "t1", Duration: 10,
	})
	m.until(t, func(s *ahptypes.ChatState) bool { return s.ActiveTurn == nil })

	// Stage a new steer after cancellation while r.cancel has not yet run.
	setPending(t, clientB, chat, "s2", ahptypes.PendingMessageKindSteering, userPrompt("for next turn"))
	m.until(t, pendingVersion("s2", "for next turn", ahptypes.PendingMessageKindSteering))

	// Emit s1's UserMessageEvent to trigger observe's retry path on the cancelled turn.
	close(emitS1)
	select {
	case <-afterRetry:
	case <-time.After(waitTimeout):
		t.Fatal("t1 did not finish steer retry check")
	}
	m.until(t, func(s *ahptypes.ChatState) bool { return pendingMessage(s, "s1") == nil })

	calls, _, delivered := backend.steerSnapshot()
	require.Len(t, calls, 1, "cancelled turn must not receive s2")
	assert.Equal(t, "s1", calls[0].ID)
	require.Len(t, delivered, 1)
	assert.Equal(t, "s1", delivered[0].ID)
	require.True(t, pendingVersion("s2", "for next turn", ahptypes.PendingMessageKindSteering)(&m.state))

	// Release the blocked cancel effect and verify s2 is held for the next turn.
	drain()
	startTurn(t, client, chat, "t2", "t2")
	m.until(t, turnEnded("t2"))

	calls, _, delivered = backend.steerSnapshot()
	require.Len(t, calls, 2)
	assert.Equal(t, []string{"s1", "s2"}, []string{calls[0].ID, calls[1].ID})
	require.Len(t, delivered, 2)
	assert.Equal(t, []string{"s1", "s2"}, []string{delivered[0].ID, delivered[1].ID})
	assert.Equal(t, []string{"first steer", "for next turn"}, []string{delivered[0].Content, delivered[1].Content})
	assert.Empty(t, m.state.QueuedMessages)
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
