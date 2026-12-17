package hooks

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/environment"
	"github.com/docker/docker-agent/pkg/evaluator/provider"
)

func TestRoutingWithGeminiEvaluatorAcceptsRoundedProbabilities(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct{ probabilities, agent string }{
		"sum 0.994":        {`{"a":0.99,"b":0.004,"c":0}`, "agent_a"},
		"sum at the bound": {`{"a":0.96,"b":0.02,"c":0}`, "agent_a"},
		"sum 1.01":         {`{"a":0.9,"b":0.06,"c":0.05}`, "agent_a"},
		"provider rejects a sum outside the tolerance": {`{"a":0.9,"b":0.04,"c":0.02}`, "fallback"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				_, err := io.WriteString(w, `{"answers":{"evaluation":{"type":"choice","choice":"a","probabilities":`+tt.probabilities+`}}}`)
				assert.NoError(t, err)
			}))
			t.Cleanup(server.Close)

			client, err := provider.New(t.Context(), latest.EvaluatorConfig{
				Provider: "google", Model: "gemini-decision-1", Endpoint: server.URL, Type: "choice", Instructions: "Route the request.",
				Choices: map[string]string{"a": "A", "b": "B", "c": "C"},
			}, environment.NewMapEnvProvider(map[string]string{"GOOGLE_API_KEY": "key"}))
			require.NoError(t, err)

			out, err := runRouting(t, routingHandler(client), Input{AgentName: "root", TaskInput: "hello"})
			require.NoError(t, err)
			hso := out.HookSpecificOutput
			assert.Equal(t, tt.agent, hso.Transition.Agent)
		})
	}
}
