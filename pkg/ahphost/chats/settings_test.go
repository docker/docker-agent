package chats

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/microsoft/agent-host-protocol/clients/go/ahp"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/ahphost/internal/ahptest"
	"github.com/docker/docker-agent/pkg/ahphost/internal/wire"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tools/lifecycle"
)

func TestSessionSafetySetting(t *testing.T) {
	h := startHost(t, nil)
	client, _ := h.Connect(t)

	err := client.Request(t.Context(), "createSession", ahptypes.CreateSessionParams{
		Channel: "ahp-session:/loose", Config: map[string]json.RawMessage{safetyKey: json.RawMessage(`"autonomous"`)},
	}, nil)
	assert.Equal(t, ahptypes.ErrorCodeInvalidParams, ahptest.RPCCode(t, err), "looser than the server allows")

	createSessionWith(t, client, ahptypes.CreateSessionParams{
		Channel: sessionURI, Config: map[string]json.RawMessage{safetyKey: json.RawMessage(`"strict"`)},
	})
	_, _, safety := h.backend.chat(0).snapshot()
	assert.Equal(t, session.SafetyPolicyStrict, safety)

	_, sub, err := client.Subscribe(t.Context(), sessionURI)
	require.NoError(t, err)
	for _, policy := range []string{`"autonomous"`, `"balanced"`} {
		ahptest.Dispatch(t, client, sessionURI, &ahptypes.SessionConfigChangedAction{
			Type: ahptypes.ActionTypeSessionConfigChanged, Config: map[string]json.RawMessage{safetyKey: json.RawMessage(policy)},
		})
	}
	var rejected, accepted int
	for rejected+accepted < 2 {
		select {
		case ev := <-sub.Events():
			if env, ok := echoOf(ev); ok {
				if env.RejectionReason != nil {
					rejected++
				} else {
					accepted++
				}
			}
		case <-time.After(waitTimeout):
			t.Fatal("no echo")
		}
	}
	assert.Equal(t, 1, rejected)
	assert.Eventually(t, func() bool {
		_, _, safety := h.backend.chat(0).snapshot()
		return safety == session.SafetyPolicyBalanced
	}, waitTimeout, tick)
}

func TestMessageModelAndAttachments(t *testing.T) {
	h := startHost(t, echoes)
	client, _ := h.Connect(t)
	chatURI := createSession(t, client)
	m := mirrorChat(t, client, chatURI)
	startTurn(t, client, chatURI, "t1", "first")
	m.until(t, turnEnded("t1"))

	pngData := base64.StdEncoding.EncodeToString(testPNG(t))
	message := ahptypes.Message{
		Text: "look", Origin: ahptypes.MessageOrigin{Kind: ahptypes.MessageKindUser},
		Model: &ahptypes.ModelSelection{Id: "smart"},
		Attachments: []ahptypes.MessageAttachment{
			{Value: &ahptypes.SimpleMessageAttachment{Type: ahptypes.MessageAttachmentKindSimple, Label: "note", ModelRepresentation: new("remember the milk")}},
			{Value: &ahptypes.MessageEmbeddedResourceAttachment{Type: ahptypes.MessageAttachmentKindEmbeddedResource, Label: "pixel.png", ContentType: "image/png", Data: pngData}},
			{Value: &ahptypes.MessageChatAttachment{Type: ahptypes.MessageAttachmentKindChat, Label: "earlier", Resource: chatURI}},
		},
	}
	ahptest.Dispatch(t, client, chatURI, &ahptypes.ChatTurnStartedAction{Type: ahptypes.ActionTypeChatTurnStarted, TurnId: "t2", StartedAt: wire.Timestamp(time.Now()), Message: message})
	m.until(t, turnEnded("t2"))

	prompts, models, _ := h.backend.chat(0).snapshot()
	assert.Equal(t, []string{"", "smart"}, models, "a turn without a selection runs on the agent's own model")
	prompt := prompts[1].Message
	assert.Contains(t, prompt.Content, "remember the milk")
	assert.Contains(t, prompt.Content, "User: first\nAssistant: re: first")
	require.Len(t, prompt.MultiContent, 2)
	assert.Equal(t, chat.MessagePartTypeDocument, prompt.MultiContent[1].Type)

	// Unknown model, and a chat attachment to nothing: rejected.
	for _, bad := range []ahptypes.Message{
		{Text: "x", Origin: message.Origin, Model: &ahptypes.ModelSelection{Id: "nope"}},
		{Text: "x", Origin: message.Origin, Attachments: []ahptypes.MessageAttachment{{Value: &ahptypes.MessageChatAttachment{Type: ahptypes.MessageAttachmentKindChat, Label: "x", Resource: "ahp-chat:/gone"}}}},
	} {
		ahptest.Dispatch(t, client, chatURI, &ahptypes.ChatTurnStartedAction{Type: ahptypes.ActionTypeChatTurnStarted, TurnId: "bad", StartedAt: wire.Timestamp(time.Now()), Message: bad})
	}
	m.until(t, func(*ahptypes.ChatState) bool { return len(m.rejected) == 2 })
}

// echoOf returns the envelope of a client action the host echoed.
func echoOf(ev ahp.SubscriptionEvent) (ahptypes.ActionEnvelope, bool) {
	a, ok := ev.(ahp.SubscriptionEventAction)
	if !ok || a.Envelope.Origin == nil {
		return ahptypes.ActionEnvelope{}, false
	}
	return a.Envelope, true
}

func testPNG(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	require.NoError(t, png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 1, 1))))
	return buf.Bytes()
}

func TestMentionCompletions(t *testing.T) {
	h := startHost(t, nil)
	client, _ := h.Connect(t)
	dir := t.TempDir()
	for _, name := range []string{"src/main.go", "src/util.go", "README.md", ".git/config"} {
		require.NoError(t, os.MkdirAll(filepath.Join(dir, filepath.Dir(name)), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), nil, 0o644))
	}
	chatURI := createSessionWith(t, client, ahptypes.CreateSessionParams{Channel: sessionURI, WorkingDirectories: []ahptypes.URI{wire.FileURI(dir)}})

	var result ahptypes.CompletionsResult
	text := "look at @src/ma please"
	require.NoError(t, client.Request(t.Context(), "completions", ahptypes.CompletionsParams{
		Channel: chatURI, Kind: ahptypes.CompletionItemKindUserMessage, Text: text, Offset: int64(len("look at @src/ma")),
	}, &result))
	require.Len(t, result.Items, 1)
	item := result.Items[0]
	assert.Equal(t, "@src/main.go", item.InsertText)
	assert.Equal(t, "@src/ma", text[*item.RangeStart:*item.RangeEnd])
	assert.Equal(t, wire.FileURI(filepath.Join(dir, "src", "main.go")), item.Attachment.Value.(*ahptypes.MessageResourceAttachment).Uri)

	require.NoError(t, client.Request(t.Context(), "completions", ahptypes.CompletionsParams{
		Channel: chatURI, Kind: ahptypes.CompletionItemKindUserMessage, Text: "no mention", Offset: 3,
	}, &result))
	assert.Empty(t, result.Items)
}

func TestSessionListsMcpServers(t *testing.T) {
	h := startHost(t, echoes)
	client, _ := h.Connect(t)
	chatURI := createSession(t, client)
	sessionSnapshot := func() *ahptypes.SessionState {
		var result ahptypes.SubscribeResult
		require.NoError(t, client.Request(t.Context(), "subscribe", ahptypes.SubscribeParams{Channel: sessionURI}, &result))
		return result.Snapshot.State.Session
	}
	server := func() *ahptypes.McpServerCustomization {
		customizations := sessionSnapshot().Customizations
		require.Len(t, customizations, 1, "only MCP toolsets are servers")
		return customizations[0].Value.(*ahptypes.McpServerCustomization)
	}
	assert.IsType(t, &ahptypes.McpServerStoppedState{}, server().State.Value)

	// The state is refreshed after a turn.
	h.backend.mu.Lock()
	h.backend.mcpState = lifecycle.StateReady
	h.backend.mu.Unlock()
	m := mirrorChat(t, client, chatURI)
	startTurn(t, client, chatURI, "t1", "go")
	m.until(t, turnEnded("t1"))
	assert.Eventually(t, func() bool {
		_, ready := server().State.Value.(*ahptypes.McpServerReadyState)
		return ready
	}, waitTimeout, tick)

	ahptest.Dispatch(t, client, sessionURI, &ahptypes.SessionMcpServerStartRequestedAction{Type: ahptypes.ActionTypeSessionMcpServerStartRequested, Id: "github"})
	assert.Eventually(t, func() bool {
		h.backend.mu.Lock()
		defer h.backend.mu.Unlock()
		return slices.Equal(h.backend.restarts, []string{"github"})
	}, waitTimeout, tick)
}
