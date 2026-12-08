package root

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// main calls os.Exit as soon as Execute returns, so the spans of a run must
// have been exported by then.
func TestExecuteExportsSpansBeforeReturning(t *testing.T) {
	var traceExports atomic.Int32
	collector := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/traces" {
			traceExports.Add(1)
		}
	}))
	t.Cleanup(collector.Close)

	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"id":"1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant","content":"hi"},"finish_reason":"stop"}]}`+"\n\ndata: [DONE]\n\n")
	}))
	t.Cleanup(model.Close)

	agentFile := filepath.Join(t.TempDir(), "agent.yaml")
	require.NoError(t, os.WriteFile(agentFile, []byte(`
providers:
  fake:
    api_type: openai_chatcompletions
    base_url: `+model.URL+`
models:
  fake:
    provider: fake
    model: fake-model
agents:
  root:
    model: fake
    instruction: Say hi.
`), 0o600))

	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", collector.URL)
	t.Setenv("TELEMETRY_ENABLED", "false")

	var stdout, stderr strings.Builder
	err := Execute(t.Context(), strings.NewReader(""), &stdout, &stderr,
		"--otel", "--data-dir", t.TempDir(), "run", "--exec", agentFile, "hello")
	require.NoError(t, err, stderr.String())

	assert.Contains(t, stdout.String(), "hi")
	assert.Positive(t, traceExports.Load(), "no spans exported before Execute returned")
}
