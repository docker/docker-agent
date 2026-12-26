//go:build !js && !docker_agent_no_openai

package provider

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/environment"
	"github.com/docker/docker-agent/pkg/model/provider/options"
	"github.com/docker/docker-agent/pkg/tools"
)

type gmiCloudRoundTripper func(*http.Request) (*http.Response, error)

func (f gmiCloudRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// newGMICloudTestProvider keeps the built-in base URL and answers in-process,
// so the request URL can be asserted without reaching the network.
func newGMICloudTestProvider(t *testing.T, env map[string]string, respond gmiCloudRoundTripper) Provider {
	t.Helper()

	p, err := fullTestRegistry().New(t.Context(),
		&latest.ModelConfig{Provider: "gmicloud", Model: "deepseek-ai/DeepSeek-V4-Flash"},
		environment.NewMapEnvProvider(env),
		options.WithHTTPTransportWrapper(func(http.RoundTripper) http.RoundTripper { return respond }))
	require.NoError(t, err)
	return p
}

func gmiCloudResponse(req *http.Request, status int, contentType, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": {contentType}},
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    req,
	}
}

func TestGMICloudStreamsToolCalls(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		env  map[string]string
		want string
	}{
		{name: "primary key", env: map[string]string{"GMICLOUD_API_KEY": "primary", "GMI_API_KEY": "alternative"}, want: "Bearer primary"},
		{name: "alternative key", env: map[string]string{"GMI_API_KEY": "alternative"}, want: "Bearer alternative"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var url, auth string
			var body struct {
				Model  string `json:"model"`
				Stream bool   `json:"stream"`
				Tools  []struct {
					Function struct {
						Name string `json:"name"`
					} `json:"function"`
				} `json:"tools"`
			}
			p := newGMICloudTestProvider(t, tc.env, func(req *http.Request) (*http.Response, error) {
				url, auth = req.URL.String(), req.Header.Get("Authorization")
				if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
					return nil, err
				}
				return gmiCloudResponse(req, http.StatusOK, "text/event-stream",
					`data: {"id":"1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"query_weather","arguments":"{\"city\":"}}]}}]}`+"\n\n"+
						`data: {"id":"1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"Qingdao\"}"}}]}}]}`+"\n\n"+
						`data: {"id":"1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`+"\n\n"+
						"data: [DONE]\n\n"), nil
			})

			stream, err := p.CreateChatCompletionStream(t.Context(),
				[]chat.Message{{Role: chat.MessageRoleUser, Content: "weather?"}},
				[]tools.Tool{{Name: "query_weather", Parameters: map[string]any{
					"type":       "object",
					"properties": map[string]any{"city": map[string]any{"type": "string"}},
				}}})
			require.NoError(t, err)
			defer stream.Close()

			var id string
			var name, args strings.Builder
			var finish chat.FinishReason
			for {
				resp, err := stream.Recv()
				for _, choice := range resp.Choices {
					for _, call := range choice.Delta.ToolCalls {
						// The adapter repeats the ID on every argument delta.
						if call.ID != "" {
							id = call.ID
						}
						name.WriteString(call.Function.Name)
						args.WriteString(call.Function.Arguments)
					}
					if choice.FinishReason != "" {
						finish = choice.FinishReason
					}
				}
				if errors.Is(err, io.EOF) {
					break
				}
				require.NoError(t, err)
			}

			assert.Equal(t, "https://api.gmi-serving.com/v1/chat/completions", url)
			assert.Equal(t, tc.want, auth)
			assert.Equal(t, "deepseek-ai/DeepSeek-V4-Flash", body.Model)
			assert.True(t, body.Stream)
			require.Len(t, body.Tools, 1)
			assert.Equal(t, "query_weather", body.Tools[0].Function.Name)
			assert.Equal(t, "call_1", id)
			assert.Equal(t, "query_weather", name.String())
			assert.JSONEq(t, `{"city":"Qingdao"}`, args.String())
			assert.Equal(t, chat.FinishReasonToolCalls, finish)
		})
	}
}

func TestGMICloudSurfacesAPIErrors(t *testing.T) {
	t.Parallel()

	p := newGMICloudTestProvider(t, map[string]string{"GMICLOUD_API_KEY": "bad-key"}, func(req *http.Request) (*http.Response, error) {
		return gmiCloudResponse(req, http.StatusUnauthorized, "application/json",
			`{"error":{"message":"invalid api key","type":"authentication_error"}}`), nil
	})

	stream, err := p.CreateChatCompletionStream(t.Context(),
		[]chat.Message{{Role: chat.MessageRoleUser, Content: "hi"}}, nil)
	if err == nil {
		defer stream.Close()
		_, err = stream.Recv()
	}
	require.NotErrorIs(t, err, io.EOF)
	require.ErrorContains(t, err, "401")
	require.ErrorContains(t, err, "invalid api key")
}
