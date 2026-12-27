package teamloader

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/config"
	"github.com/docker/docker-agent/pkg/environment"
	"github.com/docker/docker-agent/pkg/model/provider/options"
	"github.com/docker/docker-agent/pkg/modelsdev"
	"github.com/docker/docker-agent/pkg/modelsdev/embedded"
)

type outputBudgetRoundTripper func(*http.Request) (*http.Response, error)

func (f outputBudgetRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestGMICloudRequestOutputLimit(t *testing.T) {
	t.Parallel()

	named := func(provider, model, extra string) string {
		return "models:\n  m:\n    provider: " + provider + "\n    model: " + model + "\n" + extra +
			"agents:\n  root:\n    model: m\n    instruction: x\n"
	}
	inline := func(ref string) string {
		return "agents:\n  root:\n    model: " + ref + "\n    instruction: x\n"
	}
	const deepseek = "deepseek-ai/DeepSeek-V4-Flash"
	gmiKey := map[string]string{"GMICLOUD_API_KEY": "test-key"}

	explicit := "    max_tokens: 50000\n"
	custom := func(extra string) string {
		return "providers:\n  mine:\n    provider: gmicloud\n    base_url: https://api.gmi-serving.com/v1\n    token_key: GMICLOUD_API_KEY\n" +
			extra + inline("mine/"+deepseek)
	}
	fluenceKey := map[string]string{"FLUENCE_API_KEY": "test-key"}

	for _, tc := range []struct {
		name string
		yaml string
		env  map[string]string
		// want holds the token limit fields expected in the request body.
		want map[string]int64
	}{
		{name: "auto model", yaml: inline("auto"), env: gmiKey},
		{name: "named model", yaml: named("gmicloud", deepseek, ""), env: gmiKey},
		{name: "inline reference", yaml: inline("gmicloud/" + deepseek), env: gmiKey},
		{name: "openai model", yaml: inline("gmicloud/openai/gpt-5.5"), env: gmiKey},
		{name: "custom provider", yaml: custom(""), env: gmiKey},
		{name: "explicit value", yaml: named("gmicloud", deepseek, explicit), env: gmiKey, want: map[string]int64{"max_tokens": 50000}},
		{name: "explicit value on openai model", yaml: named("gmicloud", "openai/gpt-5.5", explicit), env: gmiKey, want: map[string]int64{"max_completion_tokens": 50000}},
		{name: "explicit value on custom provider", yaml: custom(explicit), env: gmiKey, want: map[string]int64{"max_tokens": 50000}},
		{name: "other provider auto model", yaml: inline("auto"), env: fluenceKey, want: map[string]int64{"max_tokens": 32000}},
		{name: "other provider named model", yaml: named("fluence", "z-ai/glm-5.3-flashx", ""), env: fluenceKey},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var body map[string]any
			transport := options.WithHTTPTransportWrapper(func(http.RoundTripper) http.RoundTripper {
				return outputBudgetRoundTripper(func(req *http.Request) (*http.Response, error) {
					if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
						return nil, err
					}
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": {"text/event-stream"}},
						Body:       io.NopCloser(strings.NewReader("data: [DONE]\n\n")),
						Request:    req,
					}, nil
				})
			})
			runConfig := &config.RuntimeConfig{
				EnvProviderForTests:    environment.NewMapEnvProvider(tc.env),
				ModelsDevStoreOverride: modelsdev.NewDatabaseStore(embedded.Snapshot()),
			}

			team, err := Load(t.Context(), config.NewBytesSource("agent.yaml", []byte(tc.yaml)), runConfig,
				append(withTestProviderRegistry(), WithModelOptions(transport))...)
			require.NoError(t, err)
			root, err := team.Agent("root")
			require.NoError(t, err)
			stream, err := root.Model(t.Context()).CreateChatCompletionStream(t.Context(),
				[]chat.Message{{Role: chat.MessageRoleUser, Content: "hi"}}, nil)
			require.NoError(t, err)
			defer stream.Close()
			_, _ = stream.Recv()

			require.NotEmpty(t, body)
			for _, field := range []string{"max_tokens", "max_completion_tokens"} {
				if want, ok := tc.want[field]; ok {
					assert.EqualValues(t, want, body[field], field)
				} else {
					assert.NotContains(t, body, field)
				}
			}
		})
	}
}
