package runtime

import (
	"context"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/team"
)

// slowEndRecorder delays every span end in fake time, so that inside a
// synctest bubble a span ended after the event channel closes is reliably
// still missing when the consumer returns.
type slowEndRecorder struct{ *tracetest.SpanRecorder }

func (r slowEndRecorder) OnEnd(s sdktrace.ReadOnlySpan) {
	<-time.After(100 * time.Millisecond)
	r.SpanRecorder.OnEnd(s)
}

func TestRunStreamEndsSessionSpanBeforeClosingChannel(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		recorder := tracetest.NewSpanRecorder()
		tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(slowEndRecorder{recorder}))
		t.Cleanup(func() { _ = tp.Shutdown(context.WithoutCancel(t.Context())) })

		stream := newStreamBuilder().AddContent("hi").AddStopWithUsage(1, 1).Build()
		root := agent.New("root", "test", agent.WithModel(&mockProvider{id: "test/model", stream: stream}))
		rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root)),
			WithModelStore(mockModelStore{}), WithTracer(tp.Tracer("test")))
		require.NoError(t, err)

		for range rt.RunStream(t.Context(), session.New(session.WithUserMessage("hello"))) {
		}

		assert.True(t, slices.ContainsFunc(recorder.Ended(), func(s sdktrace.ReadOnlySpan) bool {
			return s.Name() == "runtime.session"
		}), "runtime.session not ended when the stream closed")
	})
}
