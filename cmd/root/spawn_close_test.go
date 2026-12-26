package root

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/config"
	"github.com/docker/docker-agent/pkg/environment"
	"github.com/docker/docker-agent/pkg/modelsdev"
	"github.com/docker/docker-agent/pkg/session"
)

const backgroundTabManifest = `agents:
  root:
    model: fake/root-model
    instruction: test agent
    sub_agents: [worker]
    toolsets:
      - type: background_agents
  worker:
    model: fake/worker-model
    instruction: test worker
providers:
  fake:
    provider: openai
    base_url: %s/v1
    token_key: TAB_TEST_TOKEN
    api_type: openai_chatcompletions
`

// The root model starts a background agent, whose model call never ends by itself.
func TestClosingSpawnedTabStopsItsBackgroundAgents(t *testing.T) {
	t.Parallel()

	started, stopped := make(chan struct{}), make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), "worker-model") {
			close(started)
			<-r.Context().Done()
			close(stopped)
			return
		}
		delta := `{"content":"ok"}`
		if !strings.Contains(string(body), `"role":"tool"`) {
			delta = `{"tool_calls":[{"index":0,"id":"call","type":"function","function":{"name":"run_background_agent","arguments":"{\"agent\":\"worker\",\"task\":\"wait\"}"}}]}`
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintf(w, "data: {\"choices\":[{\"index\":0,\"delta\":%s}]}\n\ndata: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n", delta)
	}))
	t.Cleanup(server.Close)
	waitFor := func(signal chan struct{}, message string) {
		t.Helper()
		select {
		case <-signal:
		case <-time.After(10 * time.Second):
			server.CloseClientConnections()
			require.FailNow(t, message)
		}
	}

	f := &runExecFlags{
		autoApprove: true,
		runConfig: config.RuntimeConfig{
			EnvProviderOverride:    environment.NewMapEnvProvider(map[string]string{"TAB_TEST_TOKEN": "test"}),
			ModelsDevStoreOverride: modelsdev.NewDatabaseStore(&modelsdev.Database{}),
		},
	}
	spawn := f.createSessionSpawner(config.NewBytesSource("agent.yaml", fmt.Appendf(nil, backgroundTabManifest, server.URL)), session.NewInMemorySessionStore())
	tab, _, closeTab, err := spawn(t.Context(), t.TempDir())
	require.NoError(t, err)
	runCtx, cancel := context.WithCancel(t.Context())
	defer cancel()
	tab.Run(runCtx, cancel, "go", nil)
	waitFor(started, "the background agent did not start")

	closeTab()
	waitFor(stopped, "the background agent is still calling its model")
}

type slowTools struct{ released <-chan struct{} }

func (s slowTools) StopToolSets(ctx context.Context) error {
	select {
	case <-s.released:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

type closerFunc func() error

func (f closerFunc) Close() error { return f() }

func TestCloseRuntimeDoesNotWaitForSlowTools(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		closed := make(chan struct{})
		start := time.Now()
		closeRuntime(t.Context(), slowTools{released: closed}, closerFunc(func() error {
			close(closed)
			return nil
		}))
		require.Zero(t, time.Since(start), "the runtime was closed after the tools")
	})
}
