package anthropic

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/concurrent"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/environment"
	"github.com/docker/docker-agent/pkg/model/provider/options"
	"github.com/docker/docker-agent/pkg/telemetry/genai"
)

// A model hook's request can hold a hidden tool input. Its calls run under
// genai.WithoutContentCapture, and the SDK traces them too.
const hiddenInput = "plain-sensitive-value-4821"

func recordSpans(t *testing.T) *tracetest.InMemoryExporter {
	t.Helper()
	spans := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(spans))
	previous := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	t.Cleanup(func() {
		otel.SetTracerProvider(previous)
		require.NoError(t, tp.Shutdown(context.WithoutCancel(t.Context())))
	})
	return spans
}

func tracedText(spans tracetest.SpanStubs) string {
	var b strings.Builder
	for _, span := range spans {
		b.WriteString(span.Name + " " + span.Status.Code.String() + " " + span.Status.Description + "\n")
		for _, attr := range span.Attributes {
			b.WriteString(string(attr.Key) + "=" + attr.Value.String() + "\n")
		}
		for _, event := range span.Events {
			b.WriteString(event.Name + "\n")
			for _, attr := range event.Attributes {
				b.WriteString(string(attr.Key) + "=" + attr.Value.String() + "\n")
			}
		}
	}
	return b.String()
}

func TestContentCaptureOffKeepsTheRequestOffTheSDKSpans(t *testing.T) {
	// Not parallel: it sets the environment and the global tracer.
	t.Setenv("ANTHROPIC_OPEN_TELEMETRY_TRACES_CONTENT_MODE", "content")
	spans := recordSpans(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeMinimalAnthropicSSE(w)
	}))
	defer server.Close()
	env := environment.NewMapEnvProvider(map[string]string{"ANTHROPIC_API_KEY": "test-key"})
	verdict := &latest.StructuredOutput{Name: "verdict", Schema: map[string]any{"type": "object"}}

	for _, api := range []struct {
		name string
		opts []options.Opt
	}{
		{"messages", nil},
		{"beta messages", []options.Opt{options.WithStructuredOutput(verdict)}},
	} {
		client, err := NewClient(t.Context(), &latest.ModelConfig{Provider: "anthropic", Model: "claude-sonnet-4-6", BaseURL: server.URL}, env, api.opts...)
		require.NoError(t, err)
		for _, off := range []bool{true, false} {
			spans.Reset()
			ctx := t.Context()
			if off {
				ctx = genai.WithoutContentCapture(ctx)
			}
			stream, err := client.CreateChatCompletionStream(ctx, []chat.Message{{Role: chat.MessageRoleUser, Content: "review " + hiddenInput}}, nil)
			require.NoError(t, err, api.name)
			for {
				if _, err := stream.Recv(); err != nil {
					break
				}
			}
			stream.Close()

			traced := tracedText(spans.GetSpans())
			if off {
				assert.NotEmpty(t, traced, "%s: the SDK still traces the call", api.name)
				assert.NotContains(t, traced, hiddenInput, api.name)
			} else {
				assert.Contains(t, traced, hiddenInput, "%s: the SDK's content mode records the request", api.name)
			}
		}
	}
}

func TestContentCaptureOffKeepsTheTokenCountErrorOffTheSpans(t *testing.T) {
	// Not parallel: it sets the environment and the global tracer.
	t.Setenv("ANTHROPIC_OPEN_TELEMETRY_TRACES_CONTENT_MODE", "content")
	spans := recordSpans(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("content-type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"type":"error","error":{"type":"invalid_request_error","message":"bad text: ` + hiddenInput + `"}}`))
	}))
	defer server.Close()
	client := anthropic.NewClient(option.WithAPIKey("test-key"), option.WithBaseURL(server.URL), option.WithMaxRetries(0))
	messages := []anthropic.MessageParam{anthropic.NewUserMessage(anthropic.NewTextBlock("review " + hiddenInput))}

	for _, off := range []bool{true, false} {
		spans.Reset()
		ctx := t.Context()
		if off {
			ctx = genai.WithoutContentCapture(ctx)
		}
		_, err := countAnthropicTokens(ctx, client, "claude-sonnet-4-6", messages, nil, nil)
		require.ErrorContains(t, err, hiddenInput, "the provider error quotes the request")

		traced := tracedText(spans.GetSpans())
		assert.Contains(t, traced, "anthropic.tokens.count Error", "the count still fails on its span")
		if off {
			assert.NotContains(t, traced, hiddenInput)
		} else {
			assert.Contains(t, traced, hiddenInput)
		}
	}
}

func TestContentCaptureOffKeepsTheTokenCountErrorOffTheRetryLog(t *testing.T) {
	// Not parallel: it sets the default logger.
	logs := &concurrent.Buffer{}
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		message := "prompt is too long: 250000 tokens > 200000 maximum"
		if strings.HasSuffix(r.URL.Path, "/count_tokens") {
			message = "bad text: " + hiddenInput
		}
		w.Header().Set("content-type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"type":"error","error":{"type":"invalid_request_error","message":"` + message + `"}}`))
	}))
	defer server.Close()
	env := environment.NewMapEnvProvider(map[string]string{"ANTHROPIC_API_KEY": "test-key"})
	verdict := &latest.StructuredOutput{Name: "verdict", Schema: map[string]any{"type": "object"}}

	for _, api := range []struct {
		name string
		opts []options.Opt
	}{
		{"messages", nil},
		{"beta messages", []options.Opt{options.WithStructuredOutput(verdict)}},
	} {
		client, err := NewClient(t.Context(), &latest.ModelConfig{Provider: "anthropic", Model: "claude-sonnet-4-6", BaseURL: server.URL}, env, api.opts...)
		require.NoError(t, err)
		for _, off := range []bool{true, false} {
			logs.Reset()
			ctx := t.Context()
			if off {
				ctx = genai.WithoutContentCapture(ctx)
			}
			stream, err := client.CreateChatCompletionStream(ctx, []chat.Message{{Role: chat.MessageRoleUser, Content: "review " + hiddenInput}}, nil)
			require.NoError(t, err, api.name)
			_, err = stream.Recv()
			require.ErrorContains(t, err, "prompt is too long", api.name)
			stream.Close()

			logged := logs.String()
			assert.Contains(t, logged, "Failed to count tokens for retry", "%s: the retry ran and its count failed", api.name)
			if off {
				assert.NotContains(t, logged, hiddenInput, api.name)
			} else {
				assert.Contains(t, logged, hiddenInput, "%s: the count error quotes the request", api.name)
			}
		}
	}
}
