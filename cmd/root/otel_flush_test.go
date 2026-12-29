package root

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/docker/cli/cli-plugins/metadata"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	collectormetrics "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	collectortrace "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/protobuf/proto"

	"github.com/docker/docker-agent/pkg/paths"
)

// otlpCollector records the names of the spans and metrics it receives.
type otlpCollector struct {
	URL string

	mu             sync.Mutex
	metricRequests int
	spans, metrics []string
}

func newOTLPCollector(t *testing.T) *otlpCollector {
	t.Helper()
	c := &otlpCollector{}
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		c.mu.Lock()
		defer c.mu.Unlock()
		switch r.URL.Path {
		case "/v1/traces":
			var req collectortrace.ExportTraceServiceRequest
			assert.NoError(t, proto.Unmarshal(body, &req))
			for _, rs := range req.GetResourceSpans() {
				for _, ss := range rs.GetScopeSpans() {
					for _, span := range ss.GetSpans() {
						c.spans = append(c.spans, span.GetName())
					}
				}
			}
		case "/v1/metrics":
			c.metricRequests++
			var req collectormetrics.ExportMetricsServiceRequest
			assert.NoError(t, proto.Unmarshal(body, &req))
			for _, rm := range req.GetResourceMetrics() {
				for _, sm := range rm.GetScopeMetrics() {
					for _, m := range sm.GetMetrics() {
						c.metrics = append(c.metrics, m.GetName())
					}
				}
			}
		}
	}))
	t.Cleanup(server.Close)
	c.URL = server.URL
	return c
}

func writeFakeModelAgent(t *testing.T) string {
	t.Helper()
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
	return agentFile
}

func otelDataDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	logger := slog.Default()
	t.Cleanup(func() {
		paths.SetDataDir("")
		slog.SetDefault(logger)
	})
	return dir
}

// main calls os.Exit as soon as Execute returns, so the spans of a run must
// have been exported by then.
func TestExecuteExportsSpansBeforeReturning(t *testing.T) {
	collector := newOTLPCollector(t)
	agentFile := writeFakeModelAgent(t)
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", collector.URL)
	t.Setenv("TELEMETRY_ENABLED", "false")

	dataDir := otelDataDir(t)
	seedTestSessionDB(t, filepath.Join(dataDir, "session.db"))

	var stdout, stderr strings.Builder
	err := Execute(t.Context(), strings.NewReader(""), &stdout, &stderr,
		"--otel", "--data-dir", dataDir, "run", "--exec", agentFile, "hello")
	require.NoError(t, err, stderr.String())

	assert.Contains(t, stdout.String(), "hi")
	collector.mu.Lock()
	defer collector.mu.Unlock()
	assert.Contains(t, collector.spans, "runtime.session")
}

// A pre-run hook can fail after OpenTelemetry has been initialized.
func TestExecuteFlushesTelemetryWhenPreRunFails(t *testing.T) {
	collector := newOTLPCollector(t)
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", collector.URL)
	t.Setenv("TELEMETRY_ENABLED", "false")

	err := Execute(t.Context(), strings.NewReader(""), io.Discard, io.Discard,
		"--otel", "--data-dir", otelDataDir(t), "run", "--exec",
		"--env-from-file", filepath.Join(t.TempDir(), "missing.env"), "agent.yaml")
	require.ErrorContains(t, err, "--env-from-file")

	collector.mu.Lock()
	defer collector.mu.Unlock()
	assert.Positive(t, collector.metricRequests, "meter provider not flushed")
}

// As a Docker CLI plugin, the plugin framework records command.time after the
// command returns, so the providers must still be running at that point. The
// plugin reads os.Args and may exit the process, hence the subprocess.
func TestPluginExportsCommandMetric(t *testing.T) {
	const argsEnv = "TEST_OTEL_PLUGIN_ARGS"
	if args := os.Getenv(argsEnv); args != "" {
		os.Args = append([]string{"docker-agent"}, strings.Split(args, "\n")...)
		if err := Execute(t.Context(), os.Stdin, os.Stdout, os.Stderr, os.Args[1:]...); err != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}

	t.Parallel()

	collector := newOTLPCollector(t)
	agentFile := writeFakeModelAgent(t)
	dataDir := t.TempDir()
	seedTestSessionDB(t, filepath.Join(dataDir, "session.db"))
	args := []string{"agent", "--otel", "--data-dir", dataDir, "run", "--exec", agentFile, "hello"}

	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestPluginExportsCommandMetric$")
	cmd.Env = append(os.Environ(),
		argsEnv+"="+strings.Join(args, "\n"),
		metadata.ReexecEnvvar+"=docker",
		"DOCKER_CONFIG="+t.TempDir(),
		"OTEL_EXPORTER_OTLP_ENDPOINT="+collector.URL,
		"TELEMETRY_ENABLED=false",
	)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))

	collector.mu.Lock()
	defer collector.mu.Unlock()
	assert.Contains(t, collector.metrics, "command.time")
	assert.Contains(t, collector.spans, "runtime.session")
}
