package runtime

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/environment"
	"github.com/docker/docker-agent/pkg/model/provider/openai"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/team"
	"github.com/docker/docker-agent/pkg/tools"
)

// TestRunStream_ChatCompletionsFinishReason drives a real *openai.Client on
// the Chat Completions API (the path DMR and OpenAI-compatible providers
// use) through LocalRuntime, with track_usage at its default. A provider
// "length" must reach stream_stopped and the turn's usage as length, so
// truncation is reported, and a stream with no usage chunk must still carry
// the provider's reason instead of an inferred one.
func TestRunStream_ChatCompletionsFinishReason(t *testing.T) {
	t.Parallel()

	const (
		content   = `data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"role":"assistant","content":"partial answer"},"finish_reason":null}]}` + "\n\n"
		usageOnly = `data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"m","choices":[],"usage":{"prompt_tokens":7,"completion_tokens":3,"total_tokens":10}}` + "\n\n"
		done      = "data: [DONE]\n\n"
	)
	finish := func(reason string) string {
		return `data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{},"finish_reason":"` + reason + `"}]}` + "\n\n"
	}

	tests := []struct {
		name       string
		sse        string
		want       chat.FinishReason
		wantOutput int64
	}{
		{"length with usage chunk", content + finish("length") + usageOnly + done, chat.FinishReasonLength, 3},
		{"length without usage chunk", content + finish("length") + done, chat.FinishReasonLength, 0},
		{"stop with usage chunk", content + finish("stop") + usageOnly + done, chat.FinishReasonStop, 3},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write([]byte(tt.sse))
			}))
			t.Cleanup(srv.Close)

			cfg := latest.ModelConfig{
				Provider:     "openai",
				Model:        "gpt-4o",
				BaseURL:      srv.URL,
				ProviderOpts: map[string]any{"api_type": "openai_chatcompletions"},
			}
			client, err := openai.NewClient(t.Context(), &cfg,
				environment.NewMapEnvProvider(map[string]string{"OPENAI_API_KEY": "test-key"}))
			require.NoError(t, err)

			root := agent.New("root", "test", agent.WithModel(client))
			rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root)), WithSessionCompaction(false), WithModelStore(mockModelStore{}))
			require.NoError(t, err)

			sess := session.New(session.WithUserMessage("hi"))
			sess.NonInteractive = true

			var stopped *StreamStoppedEvent
			var usageEvent *TokenUsageEvent
			for ev := range rt.RunStream(t.Context(), sess) {
				switch e := ev.(type) {
				case *ErrorEvent:
					t.Fatalf("unexpected error event: %s", e.Error)
				case *StreamStoppedEvent:
					stopped = e
				case *TokenUsageEvent:
					if e.Usage != nil && e.Usage.LastMessage != nil {
						usageEvent = e
					}
				}
			}

			require.NotNil(t, stopped)
			assert.Equal(t, tt.want, stopped.FinishReason)
			assert.False(t, stopped.FinishReasonInferred)
			stoppedJSON, err := json.Marshal(stopped)
			require.NoError(t, err)
			assert.NotContains(t, string(stoppedJSON), "finish_reason_inferred")

			if tt.wantOutput > 0 {
				require.NotNil(t, usageEvent)
				last := usageEvent.Usage.LastMessage
				assert.Equal(t, tt.want, last.FinishReason)
				assert.False(t, last.FinishReasonInferred)
				assert.Equal(t, tt.wantOutput, last.OutputTokens)
				usageJSON, err := json.Marshal(usageEvent)
				require.NoError(t, err)
				assert.NotContains(t, string(usageJSON), "finish_reason_inferred")
			}

			msgs := sess.GetAllMessages()
			require.NotEmpty(t, msgs)
			assistant := msgs[len(msgs)-1].Message
			assert.Equal(t, chat.MessageRoleAssistant, assistant.Role)
			assert.Equal(t, "partial answer", assistant.Content)
			assert.Equal(t, tt.want, assistant.FinishReason)
		})
	}
}

func TestRunStream_FinishReasonInferred(t *testing.T) {
	t.Parallel()

	const (
		contentWithUsage  = `data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"role":"assistant","content":"partial answer"},"finish_reason":null}],"usage":{"prompt_tokens":7,"completion_tokens":3,"total_tokens":10}}` + "\n\n"
		toolCallWithUsage = `data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"lookup","arguments":"{}"}}]},"finish_reason":null}],"usage":{"prompt_tokens":7,"completion_tokens":3,"total_tokens":10}}` + "\n\n"
		emptyWithUsage    = `data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{},"finish_reason":null}],"usage":{"prompt_tokens":7,"completion_tokens":0,"total_tokens":7}}` + "\n\n"
		usageOnly         = `data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"m","choices":[],"usage":{"prompt_tokens":7,"completion_tokens":3,"total_tokens":10}}` + "\n\n"
		finalStop         = `data: {"id":"c2","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"role":"assistant","content":"done"},"finish_reason":"stop"}]}` + "\n\n" + usageOnly + "data: [DONE]\n\n"
	)

	t.Run("bare EOF with content", func(t *testing.T) {
		t.Parallel()

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(contentWithUsage))
		}))
		t.Cleanup(srv.Close)

		cfg := latest.ModelConfig{
			Provider:     "openai",
			Model:        "gpt-4o",
			BaseURL:      srv.URL,
			ProviderOpts: map[string]any{"api_type": "openai_chatcompletions"},
		}
		client, err := openai.NewClient(t.Context(), &cfg,
			environment.NewMapEnvProvider(map[string]string{"OPENAI_API_KEY": "test-key"}))
		require.NoError(t, err)

		root := agent.New("root", "test", agent.WithModel(client))
		rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root)), WithSessionCompaction(false), WithModelStore(mockModelStore{}))
		require.NoError(t, err)

		sess := session.New(session.WithUserMessage("hi"))
		sess.NonInteractive = true

		var stopped *StreamStoppedEvent
		var usageEvent *TokenUsageEvent
		for ev := range rt.RunStream(t.Context(), sess) {
			switch e := ev.(type) {
			case *ErrorEvent:
				t.Fatalf("unexpected error event: %s", e.Error)
			case *StreamStoppedEvent:
				stopped = e
			case *TokenUsageEvent:
				if e.Usage != nil && e.Usage.LastMessage != nil {
					usageEvent = e
				}
			}
		}

		require.NotNil(t, stopped)
		assert.Equal(t, chat.FinishReasonStop, stopped.FinishReason)
		assert.True(t, stopped.FinishReasonInferred)
		stoppedJSON, err := json.Marshal(stopped)
		require.NoError(t, err)
		assert.Contains(t, string(stoppedJSON), `"finish_reason_inferred":true`)

		require.NotNil(t, usageEvent)
		assert.Equal(t, chat.FinishReasonStop, usageEvent.Usage.LastMessage.FinishReason)
		assert.True(t, usageEvent.Usage.LastMessage.FinishReasonInferred)
		usageJSON, err := json.Marshal(usageEvent)
		require.NoError(t, err)
		assert.Contains(t, string(usageJSON), `"finish_reason_inferred":true`)
	})

	t.Run("bare EOF with tool calls continues to next turn", func(t *testing.T) {
		t.Parallel()

		var reqs, toolRuns atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			if reqs.Add(1) == 1 {
				_, _ = w.Write([]byte(toolCallWithUsage))
				return
			}
			_, _ = w.Write([]byte(finalStop))
		}))
		t.Cleanup(srv.Close)

		cfg := latest.ModelConfig{
			Provider:     "openai",
			Model:        "gpt-4o",
			BaseURL:      srv.URL,
			ProviderOpts: map[string]any{"api_type": "openai_chatcompletions"},
		}
		client, err := openai.NewClient(t.Context(), &cfg,
			environment.NewMapEnvProvider(map[string]string{"OPENAI_API_KEY": "test-key"}))
		require.NoError(t, err)

		lookup := tools.Tool{
			Name: "lookup",
			Handler: func(_ context.Context, _ tools.ToolCall, _ tools.Runtime) (*tools.ToolCallResult, error) {
				toolRuns.Add(1)
				return tools.ResultSuccess("ok"), nil
			},
		}
		root := agent.New("root", "test", agent.WithModel(client), agent.WithToolSets(newStubToolSet(nil, []tools.Tool{lookup}, nil)))
		rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root)), WithSessionCompaction(false), WithModelStore(mockModelStore{}))
		require.NoError(t, err)

		sess := session.New(session.WithUserMessage("hi"), session.WithToolsApproved(true))
		sess.NonInteractive = true

		var stopped *StreamStoppedEvent
		var usageEvents []*TokenUsageEvent
		for ev := range rt.RunStream(t.Context(), sess) {
			switch e := ev.(type) {
			case *ErrorEvent:
				t.Fatalf("unexpected error event: %s", e.Error)
			case *StreamStoppedEvent:
				stopped = e
			case *TokenUsageEvent:
				if e.Usage != nil && e.Usage.LastMessage != nil {
					usageEvents = append(usageEvents, e)
				}
			}
		}

		assert.Equal(t, int32(1), toolRuns.Load(), "tool call from bare-EOF turn must execute")
		require.Len(t, usageEvents, 2)
		assert.Equal(t, chat.FinishReasonToolCalls, usageEvents[0].Usage.LastMessage.FinishReason)
		assert.True(t, usageEvents[0].Usage.LastMessage.FinishReasonInferred)
		firstUsageJSON, err := json.Marshal(usageEvents[0])
		require.NoError(t, err)
		assert.Contains(t, string(firstUsageJSON), `"finish_reason_inferred":true`)

		assert.Equal(t, chat.FinishReasonStop, usageEvents[1].Usage.LastMessage.FinishReason)
		assert.False(t, usageEvents[1].Usage.LastMessage.FinishReasonInferred)
		secondUsageJSON, err := json.Marshal(usageEvents[1])
		require.NoError(t, err)
		assert.NotContains(t, string(secondUsageJSON), "finish_reason_inferred")

		require.NotNil(t, stopped)
		assert.Equal(t, chat.FinishReasonStop, stopped.FinishReason)
		assert.False(t, stopped.FinishReasonInferred)
		stoppedJSON, err := json.Marshal(stopped)
		require.NoError(t, err)
		assert.NotContains(t, string(stoppedJSON), "finish_reason_inferred")
	})

	t.Run("bare EOF with no output", func(t *testing.T) {
		t.Parallel()

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(emptyWithUsage))
		}))
		t.Cleanup(srv.Close)

		cfg := latest.ModelConfig{
			Provider:     "openai",
			Model:        "gpt-4o",
			BaseURL:      srv.URL,
			ProviderOpts: map[string]any{"api_type": "openai_chatcompletions"},
		}
		client, err := openai.NewClient(t.Context(), &cfg,
			environment.NewMapEnvProvider(map[string]string{"OPENAI_API_KEY": "test-key"}))
		require.NoError(t, err)

		root := agent.New("root", "test", agent.WithModel(client))
		rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root)), WithSessionCompaction(false), WithModelStore(mockModelStore{}))
		require.NoError(t, err)

		sess := session.New(session.WithUserMessage("hi"))
		sess.NonInteractive = true

		var stopped *StreamStoppedEvent
		var usageEvent *TokenUsageEvent
		for ev := range rt.RunStream(t.Context(), sess) {
			switch e := ev.(type) {
			case *ErrorEvent:
				t.Fatalf("unexpected error event: %s", e.Error)
			case *StreamStoppedEvent:
				stopped = e
			case *TokenUsageEvent:
				if e.Usage != nil && e.Usage.LastMessage != nil {
					usageEvent = e
				}
			}
		}

		require.NotNil(t, stopped)
		assert.Equal(t, chat.FinishReasonNull, stopped.FinishReason)
		assert.True(t, stopped.FinishReasonInferred)
		stoppedJSON, err := json.Marshal(stopped)
		require.NoError(t, err)
		assert.Contains(t, string(stoppedJSON), `"finish_reason_inferred":true`)

		require.NotNil(t, usageEvent)
		assert.Equal(t, chat.FinishReasonNull, usageEvent.Usage.LastMessage.FinishReason)
		assert.True(t, usageEvent.Usage.LastMessage.FinishReasonInferred)
		usageJSON, err := json.Marshal(usageEvent)
		require.NoError(t, err)
		assert.Contains(t, string(usageJSON), `"finish_reason_inferred":true`)
	})

	t.Run("session restore preserves FinishReasonInferred", func(t *testing.T) {
		t.Parallel()

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(contentWithUsage))
		}))
		t.Cleanup(srv.Close)

		cfg := latest.ModelConfig{
			Provider:     "openai",
			Model:        "gpt-4o",
			BaseURL:      srv.URL,
			ProviderOpts: map[string]any{"api_type": "openai_chatcompletions"},
		}
		client, err := openai.NewClient(t.Context(), &cfg,
			environment.NewMapEnvProvider(map[string]string{"OPENAI_API_KEY": "test-key"}))
		require.NoError(t, err)

		store := durableStore(t)
		root := agent.New("root", "test", agent.WithModel(client))
		rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root)),
			WithSessionStore(store), WithSessionCompaction(false), WithModelStore(mockModelStore{}))
		require.NoError(t, err)
		t.Cleanup(func() { assert.NoError(t, rt.Close()) })

		sess := session.New(session.WithUserMessage("hi"))
		sess.NonInteractive = true
		require.NoError(t, store.AddSession(t.Context(), sess))

		for ev := range rt.RunStream(t.Context(), sess) {
			if errEv, ok := ev.(*ErrorEvent); ok {
				t.Fatalf("unexpected error event: %s", errEv.Error)
			}
		}

		reloaded, err := store.GetSession(t.Context(), sess.ID)
		require.NoError(t, err)

		msgs := reloaded.GetAllMessages()
		require.NotEmpty(t, msgs)
		assistant := msgs[len(msgs)-1].Message
		assert.Equal(t, chat.FinishReasonStop, assistant.FinishReason)
		assert.True(t, assistant.FinishReasonInferred)

		restoredRT, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root)),
			WithSessionStore(store), WithSessionCompaction(false), WithModelStore(mockModelStore{}))
		require.NoError(t, err)
		t.Cleanup(func() { assert.NoError(t, restoredRT.Close()) })

		startupEvents := make(chan Event, 32)
		restoredRT.EmitStartupInfo(t.Context(), reloaded, NewChannelSink(startupEvents))
		close(startupEvents)

		var restoredUsage *TokenUsageEvent
		for ev := range startupEvents {
			if te, ok := ev.(*TokenUsageEvent); ok {
				restoredUsage = te
			}
		}

		require.NotNil(t, restoredUsage)
		require.NotNil(t, restoredUsage.Usage.LastMessage)
		assert.Equal(t, chat.FinishReasonStop, restoredUsage.Usage.LastMessage.FinishReason)
		assert.True(t, restoredUsage.Usage.LastMessage.FinishReasonInferred)
		usageJSON, err := json.Marshal(restoredUsage)
		require.NoError(t, err)
		assert.Contains(t, string(usageJSON), `"finish_reason_inferred":true`)
	})
}
