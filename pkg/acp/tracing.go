package acp

import (
	"context"
	"maps"

	"github.com/coder/acp-go-sdk"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"

	"github.com/docker/docker-agent/pkg/version"
)

// Trace metadata is request-scoped. Never import client baggage or arbitrary meta.
func startACPRequest(ctx context.Context, method string, meta acp.Meta) (context.Context, trace.Span) {
	carrier := propagation.MapCarrier{}
	for _, key := range []string{"traceparent", "tracestate"} {
		var value string
		if err := meta.Get(key, &value); err == nil && len(value) <= 512 {
			carrier[key] = value
		}
	}
	ctx = (propagation.TraceContext{}).Extract(ctx, carrier)
	ctx, span := otel.Tracer(version.AppName).Start(ctx, "acp."+method,
		trace.WithSpanKind(trace.SpanKindServer), trace.WithAttributes(attribute.String("rpc.method", method)))
	// Downstream code may annotate its current span with paths or raw errors.
	// Carry parentage without giving it the writable ACP boundary span.
	return trace.ContextWithSpanContext(ctx, span.SpanContext()), span
}

func traceMeta(ctx context.Context, meta acp.Meta) acp.Meta {
	result := maps.Clone(meta)
	// Metadata may have come from an MCP peer or an earlier attempt.
	delete(result, "traceparent")
	delete(result, "tracestate")
	delete(result, "baggage")
	carrier := propagation.MapCarrier{}
	(propagation.TraceContext{}).Inject(ctx, carrier)
	for key, value := range carrier {
		_ = result.Set(key, value)
	}
	if len(result) == 0 {
		return nil
	}
	return result
}
