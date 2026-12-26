package chatserver

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/team"
	"github.com/docker/docker-agent/pkg/tools"
)

func TestChatCompletionTruncatedTurn(t *testing.T) {
	t.Parallel()
	history := []ChatCompletionMessage{
		{Role: "user", Content: "first"},
		{Role: "assistant", Content: "answer-one"},
		{Role: "user", Content: "second"},
	}
	for _, tc := range []struct {
		name      string
		messages  []ChatCompletionMessage
		cached    bool
		reasoning string
		reply     string
	}{
		{name: "request history", messages: history},
		{name: "cached history", messages: history[2:], cached: true},
		{name: "no history", messages: history[2:]},
		{name: "reasoning only", messages: history, reasoning: "thinking"},
		{name: "partial answer", messages: history, reply: "partial"},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", tc.name, stream), func(t *testing.T) {
				t.Parallel()
				model := &replyModel{reply: "answer-one"}
				root := agent.New("root", "", agent.WithModel(model))
				rt, err := runtime.NewLocalRuntime(t.Context(), team.New(team.WithAgents(root)),
					runtime.WithSessionCompaction(false), runtime.WithModelStore(unpriced{}))
				require.NoError(t, err)
				t.Cleanup(func() { _ = rt.Close() })
				s := newConvServer(t)
				s.runtimes = newRuntimePool(t.Context(), nil, 1)
				s.runtimes.Put("root", rt)
				if !tc.cached {
					s.conversations = newConversationStore(0, defaultConversationTTL)
				}
				handler := newRouter(s, Options{})
				if tc.cached {
					first := httptest.NewRecorder()
					handler.ServeHTTP(first, chatRequest(t, "first", false))
					require.Equal(t, http.StatusOK, first.Code)
					require.Contains(t, first.Body.String(), "answer-one")
				}

				model.reply, model.reasoning, model.finish = tc.reply, tc.reasoning, chat.FinishReasonLength
				body, err := json.Marshal(ChatCompletionRequest{Messages: tc.messages, Stream: stream})
				require.NoError(t, err)
				req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
				if tc.cached {
					req.Header.Set("X-Conversation-Id", "conversation")
				}
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, req)
				require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
				sawHistory := slices.ContainsFunc(model.messages, func(msg chat.Message) bool {
					return msg.Role == chat.MessageRoleAssistant && msg.Content == "answer-one"
				})
				assert.Equal(t, tc.cached || len(tc.messages) > 1, sawHistory)
				if stream {
					assert.Equal(t, tc.reply, streamContent(t, rec.Body.String()))
					return
				}
				assert.Equal(t, tc.reply, responseContent(t, rec))
			})
		}
	}
}

func responseContent(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var response ChatCompletionResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &response))
	require.Len(t, response.Choices, 1)
	require.Equal(t, "assistant", response.Choices[0].Message.Role)
	return response.Choices[0].Message.Content
}

func streamContent(t *testing.T, body string) string {
	t.Helper()
	require.Contains(t, body, "data: [DONE]")
	var content strings.Builder
	for line := range strings.Lines(body) {
		data, ok := strings.CutPrefix(strings.TrimSpace(line), "data: ")
		if !ok || data == "[DONE]" {
			continue
		}
		var chunk ChatCompletionStreamResponse
		require.NoError(t, json.Unmarshal([]byte(data), &chunk))
		require.Len(t, chunk.Choices, 1)
		content.WriteString(chunk.Choices[0].Delta.Content)
	}
	return content.String()
}

func TestChatCompletionFinalAnswer(t *testing.T) {
	t.Parallel()
	call := tools.ToolCall{ID: "call", Type: "function", Function: tools.FunctionCall{Name: "lookup"}}
	for _, tc := range []struct {
		name  string
		retry chat.Message
		want  string
	}{
		{name: "answered", retry: chat.Message{Content: "final", FinishReason: chat.FinishReasonStop}, want: "final"},
		{name: "truncated", retry: chat.Message{FinishReason: chat.FinishReasonLength}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := newConvServer(t)
			s.runtimes = newRuntimePool(t.Context(), nil, 1)
			s.runtimes.Put("root", &stubRunner{onRun: func(_ context.Context, sess *session.Session) {
				sess.AddMessage(&session.Message{Message: chat.Message{Role: chat.MessageRoleAssistant, Content: "routing"}})
				sess.AddMessage(session.ImplicitUserMessage("handoff"))
				sess.AddMessage(&session.Message{Message: chat.Message{Role: chat.MessageRoleAssistant, Content: "checking", ToolCalls: []tools.ToolCall{call}}})
				sess.AddMessage(&session.Message{Message: chat.Message{Role: chat.MessageRoleTool, ToolCallID: call.ID, Content: "result"}})
				sess.AddMessage(&session.Message{Message: chat.Message{Role: chat.MessageRoleAssistant, MessageID: "attempt", Content: "discarded"}})
				retry := tc.retry
				retry.Role, retry.MessageID, retry.RetryOf = chat.MessageRoleAssistant, "retry", "attempt"
				sess.AddMessage(&session.Message{Message: retry})
			}})
			rec := httptest.NewRecorder()
			newRouter(s, Options{}).ServeHTTP(rec, chatRequest(t, "question", false))
			require.Equal(t, http.StatusOK, rec.Code)
			assert.Equal(t, tc.want, responseContent(t, rec))
		})
	}
}

type historyMetadata struct {
	marshaled bool
}

func (meta *historyMetadata) MarshalJSON() ([]byte, error) {
	meta.marshaled = true
	return []byte(`{}`), nil
}

func TestChatCompletionSkipsCopyingHistory(t *testing.T) {
	t.Parallel()
	srv, router := newTestServer()
	sess := session.New()
	meta := &historyMetadata{}
	sess.AddMessage(&session.Message{Message: chat.Message{Role: chat.MessageRoleTool, ToolResultMeta: meta}})
	sess.AddMessage(session.UserMessage("next"))

	rec := httptest.NewRecorder()
	ctx := router.NewContext(chatRequest(t, "next", false), rec)
	srv.chatCompletion(ctx, &stubRunner{}, sess, "root", func(err error) { require.NoError(t, err) })

	assert.Empty(t, responseContent(t, rec))
	assert.False(t, meta.marshaled, "reading the reply copied a previous tool result")
}

func TestChatCompletionWhileBackgroundAgentFinishes(t *testing.T) {
	t.Parallel()
	s := newConvServer(t)
	s.runtimes = newRuntimePool(t.Context(), nil, 1)
	done := make(chan struct{})
	s.runtimes.Put("root", &stubRunner{onRun: func(_ context.Context, sess *session.Session) {
		sess.AddMessage(&session.Message{Message: chat.Message{Role: chat.MessageRoleAssistant, Content: "foreground"}})
		child := session.New()
		child.AddMessage(&session.Message{Message: chat.Message{Role: chat.MessageRoleAssistant, Content: "background"}})
		go func() {
			defer close(done)
			sess.AddLiveSubSession(child)
		}()
	}})
	rec := httptest.NewRecorder()
	newRouter(s, Options{}).ServeHTTP(rec, chatRequest(t, "question", false))
	waitForChat(t, done)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "foreground", responseContent(t, rec))
}
