package server

import (
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/config"
	"github.com/docker/docker-agent/pkg/environment"
	"github.com/docker/docker-agent/pkg/runtime/remote"
	"github.com/docker/docker-agent/pkg/session"
)

const toolCountConfig = `agents:
  root:
    model: openai/gpt-4o
    instruction: test
  review;team:
    model: openai/gpt-4o
    instruction: test
    toolsets:
      - type: think
`

func TestGetAgentToolCount_EscapedNames(t *testing.T) {
	t.Parallel()

	sources := config.Sources{}
	for _, id := range []string{"my agent", "100%", "100%25", "docker.io/org/agent:dev"} {
		sources[id] = config.NewBytesSource(id, []byte(toolCountConfig))
	}
	runConfig := &config.RuntimeConfig{
		EnvProviderOverride: environment.NewMapEnvProvider(map[string]string{"OPENAI_API_KEY": "test"}),
	}
	sm := NewSessionManager(t.Context(), sources, session.NewInMemorySessionStore(), 0, runConfig)
	srv := httptest.NewServer(NewWithManager(sm, "").e)
	t.Cleanup(srv.Close)

	client, err := remote.NewClient(srv.URL, remote.WithHTTPClient(newTestHTTPClient(t)))
	require.NoError(t, err)

	for id := range sources {
		for agentName, want := range map[string]int{"root": 0, "review;team": 1} {
			t.Run(id+" "+agentName, func(t *testing.T) {
				count, err := client.GetAgentToolCount(t.Context(), id, agentName)
				require.NoError(t, err)
				assert.Equal(t, want, count)
			})
		}
	}
}
