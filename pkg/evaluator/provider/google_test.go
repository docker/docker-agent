package provider

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/environment"
	"github.com/docker/docker-agent/pkg/evaluator"
	"github.com/docker/docker-agent/pkg/model/provider/options"
)

func googleConfig(kind, endpoint string) latest.EvaluatorConfig {
	cfg := testConfig(kind)
	cfg.Provider, cfg.Model, cfg.Endpoint = "google", "gemini-decision-1", endpoint
	return cfg
}

func googleAnswers(answer string) string {
	return `{"answers":{"evaluation":` + answer + `},"usage":{"total_input_tokens":12,"total_output_tokens":0,"total_thought_tokens":0}}`
}

func mapEnv(values map[string]string) environment.Provider {
	return environmentFunc(func(_ context.Context, name string) (string, bool) {
		value, ok := values[name]
		return value, ok
	})
}

func googleServer(t *testing.T, status int, body string, check func(*http.Request, map[string]any)) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		var payload map[string]any
		assert.NoError(t, json.Unmarshal(raw, &payload))
		if check != nil {
			check(r, payload)
		}
		w.WriteHeader(status)
		_, err = io.WriteString(w, body)
		assert.NoError(t, err)
	}))
	t.Cleanup(server.Close)
	return server
}

func TestGoogleRequestShape(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		kind      string
		answer    string
		state     any
		wantInput string
		question  string
	}{
		{"boolean", `{"type":"noul","noul":0.9,"confidence":0.9}`, map[string]string{"tool": "shell"}, `{"tool":"shell"}`, `{"type":"noul","instructions":"Assess the state."}`},
		{"choice", `{"type":"choice","choice":"safe","probabilities":{"safe":0.75,"unsafe":0.25}}`, "raw text", "raw text", `{"type":"choice","instructions":"Assess the state.","criteria":{"safe":"Safe to proceed","unsafe":"Do not proceed"}}`},
		{"score", `{"type":"score","score":1.5,"legend":{"0":"Low"},"probabilities":{"0":0.25,"1":0.5,"2":0.25}}`, []int{1, 2}, `[1,2]`, `{"type":"score","instructions":"Assess the state.","criteria":["Low","Medium","High"]}`},
	} {
		t.Run(tt.kind, func(t *testing.T) {
			t.Parallel()
			server := googleServer(t, http.StatusOK, googleAnswers(tt.answer), func(r *http.Request, payload map[string]any) {
				assert.Equal(t, "/v1beta/decisions", r.URL.Path)
				assert.Empty(t, r.URL.RawQuery)
				assert.Equal(t, "key", r.Header.Get("X-Goog-Api-Key"))
				assert.Empty(t, r.Header.Get("Authorization"))
				assert.Equal(t, "gemini-decision-1", payload["model"])
				assert.Equal(t, tt.wantInput, payload["input"])
				assert.NotContains(t, payload, "state")
				questions, _ := json.Marshal(payload["questions"])
				assert.JSONEq(t, `{"evaluation":`+tt.question+`}`, string(questions))
			})
			client, err := New(t.Context(), googleConfig(tt.kind, server.URL+"/v1beta/decisions"), mapEnv(map[string]string{"GOOGLE_API_KEY": "key"}))
			require.NoError(t, err)
			result, err := client.Evaluate(t.Context(), tt.state)
			require.NoError(t, err)
			assert.Equal(t, "gemini-decision-1", result.Model)
			assert.Equal(t, evaluator.Usage{InputTokens: 12}, result.Usage)
		})
	}
}

func TestGoogleCredentials(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name     string
		tokenKey string
		env      map[string]string
		want     string
	}{
		{name: "google key", env: map[string]string{"GOOGLE_API_KEY": "google"}, want: "google"},
		{name: "gemini fallback", env: map[string]string{"GEMINI_API_KEY": "gemini"}, want: "gemini"},
		{name: "google wins", env: map[string]string{"GOOGLE_API_KEY": "google", "GEMINI_API_KEY": "gemini"}, want: "google"},
		{name: "blank google falls back", env: map[string]string{"GOOGLE_API_KEY": " ", "GEMINI_API_KEY": "gemini"}, want: "gemini"},
		{name: "explicit google key also falls back", tokenKey: "GOOGLE_API_KEY", env: map[string]string{"GEMINI_API_KEY": "gemini"}, want: "gemini"},
		{name: "explicit gemini key", tokenKey: "GEMINI_API_KEY", env: map[string]string{"GEMINI_API_KEY": "gemini", "GOOGLE_API_KEY": "google"}, want: "gemini"},
		{name: "explicit gemini key is exclusive", tokenKey: "GEMINI_API_KEY", env: map[string]string{"GOOGLE_API_KEY": "google"}},
		{name: "custom key is exclusive", tokenKey: "CUSTOM", env: map[string]string{"GOOGLE_API_KEY": "google", "GEMINI_API_KEY": "gemini"}},
		{name: "custom key", tokenKey: "CUSTOM", env: map[string]string{"CUSTOM": "custom"}, want: "custom"},
		{name: "no key"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var got string
			server := googleServer(t, http.StatusOK, googleAnswers(`{"type":"noul","noul":0.5}`), func(r *http.Request, _ map[string]any) {
				got = r.Header.Get("X-Goog-Api-Key")
			})
			cfg := googleConfig("boolean", server.URL)
			cfg.TokenKey = tt.tokenKey
			resolved, err := cfg.Resolve(nil)
			require.NoError(t, err)
			client, err := New(t.Context(), resolved, mapEnv(tt.env))
			require.NoError(t, err)
			_, err = client.Evaluate(t.Context(), "state")
			if tt.want == "" {
				require.EqualError(t, err, "evaluator API key is missing")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestGoogleTokenSourceUsesBearer(t *testing.T) {
	t.Parallel()
	server := googleServer(t, http.StatusOK, googleAnswers(`{"type":"noul","noul":0.5}`), func(r *http.Request, _ map[string]any) {
		assert.Equal(t, "Bearer oauth", r.Header.Get("Authorization"))
		assert.Empty(t, r.Header.Get("X-Goog-Api-Key"))
	})
	source := func(context.Context) (string, error) { return "oauth", nil }
	client, err := New(t.Context(), googleConfig("boolean", server.URL), environment.NewNoEnvProvider(), options.WithTokenSource(source))
	require.NoError(t, err)
	_, err = client.Evaluate(t.Context(), "state")
	require.NoError(t, err)
}

func TestGoogleDocumentedAnswers(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		kind, answer string
	}{
		{"choice", `{"type":"choice","choice":"safe","probabilities":{"safe":0.996,"unsafe":0.003}}`},
		{"score", `{"type":"score","score":1.12,"probabilities":{"0":0.03,"1":0.83,"2":0.15}}`},
	} {
		server := googleServer(t, http.StatusOK, googleAnswers(tt.answer), nil)
		client, err := New(t.Context(), googleConfig(tt.kind, server.URL), mapEnv(map[string]string{"GOOGLE_API_KEY": "key"}))
		require.NoError(t, err)
		result, err := client.Evaluate(t.Context(), "state")
		require.NoError(t, err, tt.kind)
		assert.Len(t, result.Probabilities, map[string]int{"choice": 2, "score": 3}[tt.kind])
	}

	server := googleServer(t, http.StatusOK, googleAnswers(`{"type":"choice","choice":"safe","probabilities":{"safe":0.99,"unsafe":0.004}}`), nil)
	client, err := New(t.Context(), googleConfig("choice", server.URL), mapEnv(map[string]string{"GOOGLE_API_KEY": "key"}))
	require.NoError(t, err)
	_, err = client.Evaluate(t.Context(), "state")
	require.NoError(t, err, "a 0.994 sum is within the Gemini tolerance")

	for _, answer := range []string{
		`{"type":"choice","choice":"safe","probabilities":{"safe":0.99,"unsafe":0.004}}`,
		`{"type":"choice","choice":"safe","probabilities":{"safe":0.99,"unsafe":0.03}}`,
		`{"type":"choice","choice":"safe","probabilities":{"safe":0.96,"unsafe":0.02}}`,
	} {
		server := googleServer(t, http.StatusOK, googleAnswers(answer), nil)
		client, err := New(t.Context(), googleConfig("choice", server.URL), mapEnv(map[string]string{"GOOGLE_API_KEY": "key"}))
		require.NoError(t, err)
		result, err := client.Evaluate(t.Context(), "state")
		require.NoError(t, err, answer)
		assert.InDelta(t, googleSumTolerance, result.ProbabilityTolerance, 0)
	}
}

func TestGoogleRejectsInvalidResponses(t *testing.T) {
	t.Parallel()
	const key = "GOOGLE_API_KEY"
	for _, tt := range []struct {
		name    string
		kind    string
		status  int
		body    string
		wantErr string
	}{
		{"wrong type", "boolean", 200, googleAnswers(`{"type":"choice","choice":"a"}`), "does not match the question"},
		{"missing evaluation", "boolean", 200, `{"answers":{}}`, "missing the evaluation answer"},
		{"probability above one", "boolean", 200, googleAnswers(`{"type":"noul","noul":1.5}`), "invalid probability"},
		{"sum outside tolerance", "choice", 200, googleAnswers(`{"type":"choice","choice":"safe","probabilities":{"safe":0.8,"unsafe":0.23}}`), "do not sum to one"},
		{"unknown choice", "choice", 200, googleAnswers(`{"type":"choice","choice":"other","probabilities":{"safe":0.5,"unsafe":0.5}}`), "unknown choice"},
		{"non-max choice", "choice", 200, googleAnswers(`{"type":"choice","choice":"unsafe","probabilities":{"safe":0.8,"unsafe":0.2}}`), "highest-probability"},
		{"score out of range", "score", 200, googleAnswers(`{"type":"score","score":3,"probabilities":{"0":0.3,"1":0.3,"2":0.4}}`), "invalid score"},
		{"non-string model", "boolean", 200, `{"model":5,"answers":{"evaluation":{"type":"noul","noul":0.5}}}`, "invalid evaluator response JSON"},
		{"blocked prompt", "boolean", 200, `{"answers":{},"prompt_feedback":{"block_reason":"safety"}}`, "blocked by provider filters (safety)"},
		{"unknown block reason", "boolean", 200, `{"answers":{},"prompt_feedback":{"block_reason":"secret detail"}}`, "blocked by provider filters"},
		{"blocked status", "boolean", 400, `{"error":{"code":"prohibited_content","message":"upstream secret"}}`, "blocked by provider filters (prohibited_content)"},
		{"other bad request", "boolean", 400, `{"error":{"code":"invalid_argument","message":"upstream secret"}}`, "HTTP status 400"},
		{"numeric error code", "boolean", 400, `{"error":{"code":400,"message":"upstream secret"}}`, "HTTP status 400"},
		{"server error", "boolean", 500, `{}`, "HTTP status 500"},
		{"oversized", "boolean", 200, strings.Repeat(" ", maxResponseBytes+1), "exceeds size limit"},
		{"negative usage", "boolean", 200, `{"answers":{"evaluation":{"type":"noul","noul":0.5}},"usage":{"total_input_tokens":-1}}`, "invalid token usage"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			server := googleServer(t, tt.status, tt.body, nil)
			client, err := New(t.Context(), googleConfig(tt.kind, server.URL), mapEnv(map[string]string{key: "k"}))
			require.NoError(t, err)
			result, err := client.Evaluate(t.Context(), "state")
			require.ErrorContains(t, err, tt.wantErr)
			assert.NotContains(t, err.Error(), "upstream secret")
			assert.Nil(t, result)
		})
	}
}

func TestGoogleDoesNotFollowRedirects(t *testing.T) {
	t.Parallel()
	var followed bool
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { followed = true }))
	t.Cleanup(target.Close)
	server := httptest.NewServer(http.RedirectHandler(target.URL, http.StatusTemporaryRedirect))
	t.Cleanup(server.Close)
	client, err := New(t.Context(), googleConfig("boolean", server.URL), mapEnv(map[string]string{"GOOGLE_API_KEY": "k"}))
	require.NoError(t, err)
	_, err = client.Evaluate(t.Context(), "state")
	require.ErrorContains(t, err, "HTTP status 307")
	assert.False(t, followed)
}

func TestGoogleEndpointAndPricing(t *testing.T) {
	t.Parallel()
	const official = googleBaseURL + "/v1beta/decisions"
	for _, tt := range []struct {
		name, baseURL, endpoint, want string
		priced                        bool
	}{
		{"default", "", "", official, true},
		{"base without version", "https://proxy.example/x/", "", "https://proxy.example/x/v1beta/decisions", false},
		{"base with version", "https://proxy.example/v1beta", "", "https://proxy.example/v1beta/decisions", false},
		{"official base", googleBaseURL + "/", "", official, true},
		{"official base with version", googleBaseURL + "/v1beta", "", official, true},
		{"exact endpoint", "", "https://proxy.example/custom", "https://proxy.example/custom", false},
		{"exact official endpoint", "", official, official, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg := googleConfig("boolean", tt.endpoint)
			cfg.BaseURL = tt.baseURL
			client, err := New(t.Context(), cfg, environment.NewNoEnvProvider())
			require.NoError(t, err)
			p := client.(*google)
			assert.Equal(t, tt.want, p.endpoint)
			assert.Equal(t, tt.priced, p.officialPricing)
			assert.Equal(t, "GOOGLE_API_KEY", p.tokenKey)
			cost := p.estimateCost("gemini-decision-1", &evaluator.Usage{InputTokens: 1_000_000})
			if tt.priced {
				require.NotNil(t, cost)
				assert.InDelta(t, 0.1, *cost, 1e-9)
				assert.Nil(t, p.estimateCost("other-model", &evaluator.Usage{InputTokens: 1}))
			} else {
				assert.Nil(t, cost)
			}
		})
	}
}

func TestReportedGoogleUsage(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		raw     string
		want    *evaluator.Usage
		invalid bool
	}{
		{`{"total_input_tokens":12}`, &evaluator.Usage{InputTokens: 12}, false},
		{`{"total_input_tokens":12,"total_output_tokens":0,"total_thought_tokens":0,"total_tokens":12}`, &evaluator.Usage{InputTokens: 12}, false},
		{`{"total_input_tokens":12,"total_output_tokens":2,"total_thought_tokens":3}`, &evaluator.Usage{InputTokens: 12, OutputTokens: 5}, false},
		{`{}`, nil, false},
		{`null`, nil, false},
		{`{"total_input_tokens":null}`, nil, false},
		{`{"total_input_tokens":-1}`, nil, true},
		{`{"total_input_tokens":1,"total_thought_tokens":-1}`, nil, true},
		{`{"total_input_tokens":9223372036854775807,"total_output_tokens":1}`, nil, true},
		{`{"total_input_tokens":1.5}`, nil, true},
		{`{"total_output_tokens":-1}`, nil, true},
		{`{"total_input_tokens":null,"total_thought_tokens":-1}`, nil, true},
		{`{"total_output_tokens":9223372036854775807,"total_thought_tokens":1}`, nil, true},
		{`{"total_output_tokens":2}`, nil, false},
	} {
		usage, err := reportedGoogleUsage(json.RawMessage(tt.raw))
		if tt.invalid {
			require.Error(t, err, tt.raw)
		} else {
			require.NoError(t, err, tt.raw)
		}
		assert.Equal(t, tt.want, usage, tt.raw)
	}
	usage, err := reportedGoogleUsage(nil)
	require.NoError(t, err)
	assert.Nil(t, usage)
}
