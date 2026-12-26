package runtime

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/environment"
	"github.com/docker/docker-agent/pkg/model/provider/providers"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/team"
	"github.com/docker/docker-agent/pkg/telemetry/genai"
)

// Every fake answer reports a prompt of 1000 tokens, 900 of them from the cache, and 5 output tokens.
var fakeAnswers = map[string]string{
	"/chat/completions": `data: {"id":"resp-1","object":"chat.completion.chunk","created":1,"model":"served-model","choices":[{"index":0,"delta":{"role":"assistant","content":"hi"},"finish_reason":null}]}

data: {"id":"resp-1","object":"chat.completion.chunk","created":1,"model":"served-model","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}

data: {"id":"resp-1","object":"chat.completion.chunk","created":1,"model":"served-model","choices":[],"usage":{"prompt_tokens":1000,"completion_tokens":5,"total_tokens":1005,"prompt_tokens_details":{"cached_tokens":900}}}

data: [DONE]

`,
	"/responses": `event: response.created
data: {"type":"response.created","response":{"id":"resp-1","object":"response","model":"served-model","status":"in_progress","output":[]}}

event: response.output_text.delta
data: {"type":"response.output_text.delta","item_id":"m1","output_index":0,"content_index":0,"delta":"hi"}

event: response.completed
data: {"type":"response.completed","response":{"id":"resp-1","object":"response","model":"served-model","status":"completed","output":[{"type":"message","id":"m1","role":"assistant","status":"completed","content":[{"type":"output_text","text":"hi","annotations":[]}]}],"usage":{"input_tokens":1000,"input_tokens_details":{"cached_tokens":900},"output_tokens":5,"output_tokens_details":{"reasoning_tokens":0},"total_tokens":1005}}}

`,
	"/v1/messages": `event: message_start
data: {"type":"message_start","message":{"id":"resp-1","type":"message","role":"assistant","model":"served-model","content":[],"stop_reason":null,"usage":{"input_tokens":100,"cache_read_input_tokens":900,"cache_creation_input_tokens":0,"output_tokens":1}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hi"}}

event: content_block_stop
data: {"type":"content_block_stop","index":0}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"input_tokens":100,"cache_read_input_tokens":900,"cache_creation_input_tokens":0,"output_tokens":5}}

event: message_stop
data: {"type":"message_stop"}

`,
}

func runAgainstFakeAPI(t *testing.T, cfg *latest.ModelConfig) recordedSpans {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for path, body := range fakeAnswers {
			if strings.HasSuffix(r.URL.Path, path) {
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, body)
				return
			}
		}
		t.Errorf("unexpected request %s", r.URL.Path)
	}))
	t.Cleanup(server.Close)
	cfg.BaseURL = server.URL

	recorder := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	previous := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	t.Cleanup(func() { otel.SetTracerProvider(previous) })

	env := environment.NewMapEnvProvider(map[string]string{"OPENAI_API_KEY": "k", "ANTHROPIC_API_KEY": "k"})
	model, err := providers.NewDefaultRegistry().New(t.Context(), cfg, env)
	require.NoError(t, err)
	root := agent.New("root", "root agent", agent.WithModel(model))
	rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root)),
		WithSessionCompaction(false), WithModelStore(mockModelStore{}), WithTracer(tp.Tracer("test")))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, rt.Close()) })
	runToEnd(rt.RunStream(t.Context(), session.New(session.WithTitle("t"), session.WithUserMessage("go"))))
	return recorder.Ended()
}

var spanCases = []struct {
	name string
	cfg  latest.ModelConfig
}{
	{"anthropic (control)", latest.ModelConfig{Provider: "anthropic", Model: "claude-haiku-5-5"}},
	{"openai chat completions", latest.ModelConfig{Provider: "openai", Model: "gpt-4o", ProviderOpts: map[string]any{"api_type": "openai_chatcompletions"}}},
	{"openai responses", latest.ModelConfig{Provider: "openai", Model: "gpt-5", ProviderOpts: map[string]any{"api_type": "openai_responses"}}},
}

func TestBugChatSpanCountsCachedInputTokens(t *testing.T) {
	for _, tc := range spanCases {
		t.Run(tc.name, func(t *testing.T) {
			spans := runAgainstFakeAPI(t, &tc.cfg)
			run, _ := spanAttr(spans.named(t, "invoke_agent root"), genai.AttrUsageInputTokens)
			chat, _ := spanAttr(spans.named(t, "chat "+tc.cfg.Model), genai.AttrUsageInputTokens)
			cached, _ := spanAttr(spans.named(t, "chat "+tc.cfg.Model), genai.AttrUsageCacheReadInputTokens)
			assert.Equal(t, int64(1000), run.AsInt64(), "invoke_agent span")
			assert.Equal(t, int64(900), cached.AsInt64(), "cache read on the chat span")
			assert.Equal(t, int64(1000), chat.AsInt64(), "chat span")
		})
	}
}

