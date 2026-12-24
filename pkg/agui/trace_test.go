package agui

import (
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

// Not parallel: otelhttp reads the global tracer provider.
func TestRouteHandler_ServerSpanFollowsHTTPSemconv(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	previous := otel.GetTracerProvider()
	otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder)))
	t.Cleanup(func() { otel.SetTracerProvider(previous) })

	handler, err := routeHandler(RunOptions{}, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)}, headerUse{}, func(c echo.Context) error {
		return c.NoContent(http.StatusNoContent)
	})
	require.NoError(t, err)

	serve := func(method, path string) sdktrace.ReadOnlySpan {
		t.Helper()
		req := httptest.NewRequestWithContext(t.Context(), method, path, strings.NewReader(`{}`))
		req.Host = "127.0.0.1"
		req.Header.Set("Content-Type", "application/json")
		handler.ServeHTTP(httptest.NewRecorder(), req)
		ended := recorder.Ended()
		require.NotEmpty(t, ended)
		return ended[len(ended)-1]
	}
	route := func(span sdktrace.ReadOnlySpan) (string, bool) {
		for _, attr := range span.Attributes() {
			if attr.Key == "http.route" {
				return attr.Value.AsString(), true
			}
		}
		return "", false
	}

	run := serve(http.MethodPost, Path)
	assert.Equal(t, "POST "+Path, run.Name())
	assert.Equal(t, trace.SpanKindServer, run.SpanKind())
	got, ok := route(run)
	assert.True(t, ok, "http.route is set on the run")
	assert.Equal(t, Path, got)

	// A path that is no route has none to report: the name is the method.
	other := serve(http.MethodGet, "/elsewhere")
	assert.Equal(t, "GET", other.Name())
	_, ok = route(other)
	assert.False(t, ok, "no http.route off the route")
}
