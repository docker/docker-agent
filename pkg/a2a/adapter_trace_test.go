package a2a

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/docker/docker-agent/pkg/servesafety"
	"github.com/docker/docker-agent/pkg/session"
	cgenai "github.com/docker/docker-agent/pkg/telemetry/genai"
)

// Not parallel: the adapter's runtime reads the global tracer provider.
func TestRunDockerAgent_OneInvokeAgentSpanPerRun(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	previous := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	t.Cleanup(func() { otel.SetTracerProvider(previous) })

	tm, root := newMockTeam("done")
	reqCtx, server := tp.Tracer("test").Start(t.Context(), "a2a.message")
	ctx := newFakeInvocationContext(reqCtx, "a2a-ctx-trace", "Hi")
	for _, err := range runDockerAgent(ctx, tm, root.Name(), root, session.NewInMemorySessionStore(), servesafety.Resolved{Policy: session.SafetyPolicyRestricted}, testWorkspaceRoot, testApprovals(ctx)) {
		require.NoError(t, err)
	}
	server.End()

	var runs []string
	for _, span := range recorder.Ended() {
		for _, attr := range span.Attributes() {
			if string(attr.Key) == cgenai.AttrOperationName && attr.Value.AsString() == cgenai.OperationInvokeAgent {
				runs = append(runs, span.Name())
			}
		}
	}
	assert.Equal(t, []string{"invoke_agent " + root.Name()}, runs, "the server span is not a second run")
}
