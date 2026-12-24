package runtime

import (
	"context"
	"sync"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/telemetry/genai"
)

type agentRunKey struct{}

// agentRun holds the invoke_agent span of the agent a stream is running. A
// handoff or a route ends it and opens the next agent's, so each run of an
// agent is one span, under the stream's runtime.session span.
type agentRun struct {
	r      *LocalRuntime
	sess   *session.Session
	parent trace.Span

	mu           sync.Mutex
	span         trace.Span
	agent        string
	inputTokens  int64
	outputTokens int64
	errorType    string
	canceled     bool
	finishReason chat.FinishReason
}

// withAgentRun gives the stream's own code its agent run. Every stream sets
// it, so a sub-agent's stream never reports on its parent's span.
func withAgentRun(ctx context.Context, ar *agentRun) context.Context {
	return context.WithValue(ctx, agentRunKey{}, ar)
}

func agentRunFrom(ctx context.Context) *agentRun {
	ar, _ := ctx.Value(agentRunKey{}).(*agentRun)
	return ar
}

// enter returns ctx under the invoke_agent span of a, opened if a is not the
// agent already running.
func (ar *agentRun) enter(ctx context.Context, a *agent.Agent) context.Context {
	if ar.r.tracer == nil {
		return ctx
	}
	ar.mu.Lock()
	defer ar.mu.Unlock()
	if ar.span != nil && ar.agent == a.Name() {
		return trace.ContextWithSpan(ctx, ar.span)
	}
	ar.end()

	attrs := []attribute.KeyValue{
		attribute.String(genai.AttrOperationName, genai.OperationInvokeAgent),
		attribute.String(genai.AttrAgentName, a.Name()),
		attribute.String(genai.AttrAgentNameRuntime, a.Name()),
		attribute.String(genai.AttrConversationID, ar.sess.ID),
	}
	if description := a.Description(); description != "" {
		attrs = append(attrs, attribute.String(genai.AttrAgentDescription, description))
	}
	ctx, ar.span = ar.r.tracer.Start(trace.ContextWithSpan(ctx, ar.parent),
		genai.OperationInvokeAgent+" "+a.Name(),
		trace.WithSpanKind(trace.SpanKindInternal),
		trace.WithAttributes(attrs...),
	)
	ar.agent = a.Name()
	return ctx
}

// current returns ctx under the span of the agent running, if any.
func (ar *agentRun) current(ctx context.Context) context.Context {
	ar.mu.Lock()
	defer ar.mu.Unlock()
	if ar.span == nil {
		return ctx
	}
	return trace.ContextWithSpan(ctx, ar.span)
}

func (ar *agentRun) addUsage(input, output int64) {
	if ar == nil {
		return
	}
	ar.mu.Lock()
	defer ar.mu.Unlock()
	ar.inputTokens += input
	ar.outputTokens += output
}

// noteError keeps the code of an error the run reported. Errors without a
// code are either not fatal or end the stream with an error reason.
func (ar *agentRun) noteError(code string) {
	if ar == nil || code == "" {
		return
	}
	ar.mu.Lock()
	defer ar.mu.Unlock()
	ar.errorType = code
}

// noteFinish keeps the finish reason of the turn's answer, so a run ended by
// a switch to another agent reports its own. An empty reason clears it.
func (ar *agentRun) noteFinish(reason chat.FinishReason) {
	if ar == nil {
		return
	}
	ar.mu.Lock()
	defer ar.mu.Unlock()
	ar.finishReason = reason
}

// noteCanceled marks the run as stopped by its caller: not a failure.
func (ar *agentRun) noteCanceled() {
	if ar == nil {
		return
	}
	ar.mu.Lock()
	defer ar.mu.Unlock()
	ar.canceled = true
}

// finish ends the span of the agent running as the stream stops.
func (ar *agentRun) finish(reason string, finishReason chat.FinishReason) {
	ar.mu.Lock()
	defer ar.mu.Unlock()
	if ar.span == nil {
		return
	}
	ar.finishReason = finishReason
	failed := ar.errorType != "" || reason == turnEndReasonError || reason == turnEndReasonLoopDetected
	if failed && !ar.canceled {
		errorType := ar.errorType
		if errorType == "" {
			errorType = genai.ErrorTypeOther
		}
		ar.span.SetAttributes(attribute.String("error.type", errorType))
		ar.span.SetStatus(codes.Error, "agent run failed")
	}
	ar.end()
}

// end closes the open span; ar.mu is held.
func (ar *agentRun) end() {
	if ar.span == nil {
		return
	}
	if ar.finishReason != "" {
		ar.span.SetAttributes(attribute.StringSlice(genai.AttrResponseFinishReasons, []string{string(ar.finishReason)}))
	}
	if ar.inputTokens > 0 || ar.outputTokens > 0 {
		ar.span.SetAttributes(
			attribute.Int64(genai.AttrUsageInputTokens, ar.inputTokens),
			attribute.Int64(genai.AttrUsageOutputTokens, ar.outputTokens),
		)
	}
	ar.span.End()
	ar.span = nil
	ar.agent, ar.errorType, ar.canceled, ar.finishReason = "", "", false, ""
	ar.inputTokens, ar.outputTokens = 0, 0
}

// toolSpan returns the execute_tool span of the tool call ctx runs in. With
// no tracer the span in ctx is not the runtime's to decorate.
func (r *LocalRuntime) toolSpan(ctx context.Context) trace.Span {
	if r.tracer == nil {
		return noop.Span{}
	}
	return trace.SpanFromContext(ctx)
}
