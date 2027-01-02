package client

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/js"
	"github.com/docker/docker-agent/pkg/tools"
	"github.com/docker/docker-agent/pkg/upstream"
	"github.com/docker/docker-agent/pkg/useragent"
	"github.com/docker/docker-agent/pkg/version"
)

// newAPIToolForTest constructs an APITool that bypasses SSRF dial-time
// protection so tests can talk to httptest.NewServer (which binds to
// 127.0.0.1). It is defined in a *_test.go file so it is not compiled
// into release binaries. Production callers must use [New].
func newAPIToolForTest(apiConfig latest.APIToolConfig, expander *js.Expander) *ToolSet {
	return New(apiConfig, expander, WithAllowPrivateIPs(true))
}

type testServer struct {
	serverURL       string
	receivedURL     string
	receivedHeaders http.Header
	receivedMethod  string
	receivedBody    []byte
}

func getTestServer(t *testing.T) *testServer {
	t.Helper()

	ts := &testServer{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ts.receivedHeaders = r.Header.Clone()
		ts.receivedURL = r.URL.String()
		ts.receivedMethod = r.Method

		var err error
		ts.receivedBody, err = io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	}))

	ts.serverURL = server.URL

	t.Cleanup(func() {
		server.Close()
	})

	return ts
}

func TestAPITool_GET(t *testing.T) {
	t.Parallel()
	ts := getTestServer(t)

	tool := newAPIToolForTest(latest.APIToolConfig{
		Method:   http.MethodGet,
		Endpoint: ts.serverURL + "/api?key=${key}&value=${value}",
	}, testExpander())

	result, err := tool.callTool(t.Context(), tools.ToolCall{
		Function: tools.FunctionCall{
			Arguments: `{"key": "mykey", "value": "myvalue"}`,
		},
	}, tools.NopRuntime{})

	require.NoError(t, err)
	assert.JSONEq(t, `{"status":"ok"}`, result.Output)
	assert.Equal(t, http.MethodGet, ts.receivedMethod)
	assert.Equal(t, "/api?key=mykey&value=myvalue", ts.receivedURL)
}

func TestAPITool_GET_ArgumentTypes(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name, value, want string
	}{
		{name: "string", value: `"5"`, want: "5"},
		{name: "integer", value: `5`, want: "5"},
		{name: "integer above 2^53", value: `9007199254740993`, want: "9007199254740993"},
		{name: "whole decimal above 2^53", value: `9007199254740993.0`, want: "9007199254740993.0"},
		{name: "decimal", value: `1.5`, want: "1.5"},
		{name: "exponent", value: `1e6`, want: "1e6"},
		{name: "boolean", value: `true`, want: "true"},
		{name: "empty string", value: `""`, want: ""},
		{name: "null", value: `null`, want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ts := getTestServer(t)

			tool := newAPIToolForTest(latest.APIToolConfig{
				Method:   http.MethodGet,
				Endpoint: ts.serverURL + "/items?id=${id}",
			}, testExpander())

			_, err := tool.callTool(t.Context(), tools.ToolCall{
				Function: tools.FunctionCall{
					Arguments: `{"id": ` + tt.value + `}`,
				},
			}, tools.NopRuntime{})

			require.NoError(t, err)
			assert.Equal(t, "/items?id="+tt.want, ts.receivedURL)
		})
	}
}

func TestAPITool_GET_RejectsArraysAndObjects(t *testing.T) {
	t.Parallel()

	for _, value := range []string{`[1, 2]`, `{"a": 1}`} {
		t.Run(value, func(t *testing.T) {
			t.Parallel()
			ts := getTestServer(t)

			tool := newAPIToolForTest(latest.APIToolConfig{
				Method:   http.MethodGet,
				Endpoint: ts.serverURL + "/items?id=${id}",
			}, testExpander())

			_, err := tool.callTool(t.Context(), tools.ToolCall{
				Function: tools.FunctionCall{
					Arguments: `{"id": ` + value + `}`,
				},
			}, tools.NopRuntime{})

			require.ErrorContains(t, err, "invalid arguments")
			assert.Empty(t, ts.receivedURL)
		})
	}
}

func TestAPITool_POST(t *testing.T) {
	t.Parallel()
	ts := getTestServer(t)

	tool := newAPIToolForTest(latest.APIToolConfig{
		Method:   http.MethodPost,
		Endpoint: ts.serverURL,
	}, testExpander())

	result, err := tool.callTool(t.Context(), tools.ToolCall{
		Function: tools.FunctionCall{
			Arguments: `{"name":"John Doe","age":30}`,
		},
	}, tools.NopRuntime{})

	require.NoError(t, err)
	assert.JSONEq(t, `{"status":"ok"}`, result.Output)
	assert.Equal(t, http.MethodPost, ts.receivedMethod)
	assert.Equal(t, "application/json", ts.receivedHeaders.Get("Content-Type"))

	var receivedData map[string]any
	err = json.Unmarshal(ts.receivedBody, &receivedData)
	require.NoError(t, err)
	assert.Equal(t, "John Doe", receivedData["name"])
	assert.InEpsilon(t, 30.0, receivedData["age"], 0.01)
}

func TestAPITool_POST_PreservesLargeIntegers(t *testing.T) {
	t.Parallel()
	ts := getTestServer(t)

	tool := newAPIToolForTest(latest.APIToolConfig{
		Method:   http.MethodPost,
		Endpoint: ts.serverURL,
	}, testExpander())

	_, err := tool.callTool(t.Context(), tools.ToolCall{
		Function: tools.FunctionCall{
			Arguments: `{"id": 9007199254740993, "nested": {"ids": [9007199254740993]}, "note": null}`,
		},
	}, tools.NopRuntime{})

	require.NoError(t, err)
	assert.Equal(t, `{"id":9007199254740993,"nested":{"ids":[9007199254740993]},"note":null}`, string(ts.receivedBody)) //nolint:testifylint // JSONEq converts numbers to float64.
}

func TestAPITool_Headers(t *testing.T) {
	t.Parallel()
	ts := getTestServer(t)

	tool := newAPIToolForTest(latest.APIToolConfig{
		Method:   http.MethodGet,
		Endpoint: ts.serverURL,
		Headers: map[string]string{
			"X-Custom-Header":  "custom-value",
			"X-API-Key":        "secret-key",
			"X-Another-Header": "another-value",
		},
	}, testExpander())

	result, err := tool.callTool(t.Context(), tools.ToolCall{}, tools.NopRuntime{})

	require.NoError(t, err)
	assert.JSONEq(t, `{"status":"ok"}`, result.Output)
	assert.Equal(t, "custom-value", ts.receivedHeaders.Get("X-Custom-Header"))
	assert.Equal(t, "secret-key", ts.receivedHeaders.Get("X-API-Key"))
	assert.Equal(t, "another-value", ts.receivedHeaders.Get("X-Another-Header"))
}

// TestAPITool_IdentityHeaders pins the docker-agent identity headers that
// every built-in tool sends so backends can attribute traffic to a specific
// docker-agent install. X-Docker-Desktop-Version is only present when
// Docker Desktop is reachable, so we accept its absence.
func TestAPITool_IdentityHeaders(t *testing.T) {
	t.Parallel()
	ts := getTestServer(t)

	tool := newAPIToolForTest(latest.APIToolConfig{
		Method:   http.MethodGet,
		Endpoint: ts.serverURL,
	}, testExpander())

	_, err := tool.callTool(t.Context(), tools.ToolCall{}, tools.NopRuntime{})
	require.NoError(t, err)

	assert.Equal(t, useragent.Header, ts.receivedHeaders.Get("User-Agent"))
	assert.Equal(t, version.Version, ts.receivedHeaders.Get(useragent.HeaderAgentVersion))
}

func TestAPITool_ReadOnlyHint(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		method   string
		readOnly bool
	}{
		{name: "GET", method: http.MethodGet, readOnly: true},
		{name: "POST", method: http.MethodPost},
		{name: "PUT", method: http.MethodPut},
		{name: "PATCH", method: http.MethodPatch},
		{name: "DELETE", method: http.MethodDelete},
		{name: "HEAD", method: http.MethodHead},
		{name: "OPTIONS", method: http.MethodOptions},
		{name: "empty"},
		{name: "lowercase", method: "get"},
		{name: "whitespace", method: " GET "},
		{name: "custom", method: "CUSTOM"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			tool := New(latest.APIToolConfig{
				Name:     "test_api",
				Method:   tc.method,
				Endpoint: "https://example.com/api",
			}, testExpander())

			toolsList, err := tool.Tools(t.Context())
			require.NoError(t, err)
			require.Len(t, toolsList, 1)
			assert.Equal(t, tc.readOnly, toolsList[0].Annotations.ReadOnlyHint)
			assert.Nil(t, toolsList[0].Annotations.DestructiveHint)
		})
	}
}

func TestAPITool_DefaultOutputSchema(t *testing.T) {
	t.Parallel()

	tool := New(latest.APIToolConfig{
		Name:     "default-schema",
		Method:   http.MethodGet,
		Endpoint: "https://example.com/api",
	}, testExpander())

	toolsList, err := tool.Tools(t.Context())
	require.NoError(t, err)
	require.Len(t, toolsList, 1)

	assert.Equal(t, tools.MustSchemaFor[string](), toolsList[0].OutputSchema)
}

func TestAPITool_CustomOutputSchema(t *testing.T) {
	t.Parallel()

	customSchema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"first_name": map[string]any{"type": "string"},
			"last_name":  map[string]any{"type": "string"},
			"age":        map[string]any{"type": "number"},
		},
		"required": []string{"first_name", "last_name"},
	}

	tool := New(latest.APIToolConfig{
		Name:         "user-info",
		Method:       http.MethodGet,
		Endpoint:     "https://example.com/api/users/${id}",
		Required:     []string{"id"},
		Args:         map[string]any{"id": map[string]any{"type": "number"}},
		OutputSchema: customSchema,
	}, testExpander())

	toolsList, err := tool.Tools(t.Context())
	require.NoError(t, err)
	require.Len(t, toolsList, 1)

	schema, ok := toolsList[0].OutputSchema.(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "object", schema["type"])

	props, ok := schema["properties"].(map[string]any)
	require.True(t, ok)
	assert.Contains(t, props, "first_name")
	assert.Contains(t, props, "age")
}

func TestAPITool_RejectsLocalAddresses(t *testing.T) {
	t.Parallel()

	// Production constructor — must refuse loopback at dial time so a
	// crafted endpoint cannot be used to probe internal services or the
	// cloud metadata endpoint at 169.254.169.254.
	tests := []string{
		"http://127.0.0.1/api",
		"http://[::1]/api",
		"http://10.0.0.1/api",
		"http://169.254.169.254/latest/meta-data/",
		"http://0.0.0.0/api",
	}
	for _, target := range tests {
		t.Run(target, func(t *testing.T) {
			t.Parallel()
			tool := New(latest.APIToolConfig{
				Method:   http.MethodGet,
				Endpoint: target,
			}, testExpander())

			_, err := tool.callTool(t.Context(), tools.ToolCall{}, tools.NopRuntime{})
			require.Error(t, err)
			assert.Contains(t, err.Error(), "non-public address")
		})
	}
}

// TestAPITool_AllowPrivateIPsRestoresLegacyBehaviour verifies that the
// allow_private_ips opt-in actually disables the SSRF dial filter.
func TestAPITool_AllowPrivateIPsRestoresLegacyBehaviour(t *testing.T) {
	t.Parallel()
	ts := getTestServer(t)

	tool := New(latest.APIToolConfig{
		Method:   http.MethodGet,
		Endpoint: ts.serverURL,
	}, testExpander(), WithAllowPrivateIPs(true))

	_, err := tool.callTool(t.Context(), tools.ToolCall{}, tools.NopRuntime{})
	require.NoError(t, err, "WithAllowPrivateIPs(true) must permit dialling 127.0.0.1")
}

// TestAPITool_TimeoutHonoured confirms WithTimeout caps the request.
func TestAPITool_TimeoutHonoured(t *testing.T) {
	t.Parallel()

	slow := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	t.Cleanup(slow.Close)

	tool := New(latest.APIToolConfig{
		Method:   http.MethodGet,
		Endpoint: slow.URL,
	}, testExpander(), WithAllowPrivateIPs(true), WithTimeout(50*time.Millisecond))

	_, err := tool.callTool(t.Context(), tools.ToolCall{}, tools.NopRuntime{})
	require.Error(t, err)
}

type noopEnvProvider struct{}

func (noopEnvProvider) Get(context.Context, string) (string, bool) { return "", false }

func testExpander() *js.Expander {
	return js.NewJsExpander(noopEnvProvider{})
}

func TestAPITool_ErrorStatusCode(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"internal server error"}`))
	}))
	t.Cleanup(func() {
		server.Close()
	})

	tool := newAPIToolForTest(latest.APIToolConfig{
		Method:   http.MethodGet,
		Endpoint: server.URL,
	}, testExpander())

	result, err := tool.callTool(t.Context(), tools.ToolCall{}, tools.NopRuntime{})
	require.NoError(t, err)

	assert.True(t, result.IsError)
	assert.Contains(t, result.Output, "API request failed with status 500")
	assert.Contains(t, result.Output, "internal server error")
}

// headerSink records the headers of the requests it receives.
type headerSink struct {
	mu   sync.Mutex
	seen []http.Header
}

func (s *headerSink) record(r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seen = append(s.seen, r.Header.Clone())
}

func (s *headerSink) values(name string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, h := range s.seen {
		out = append(out, h.Get(name))
	}
	return out
}

// A redirect to another origin must not carry the configured headers, a
// forwarded credential least of all.
func TestAPITool_HeadersStayOnTheEndpointOrigin(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		method string
		status int
	}{{http.MethodGet, http.StatusFound}, {http.MethodPost, http.StatusTemporaryRedirect}} {
		t.Run(tc.method, func(t *testing.T) {
			t.Parallel()

			var elsewhere, origin headerSink
			other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				elsewhere.record(r)
				_, _ = w.Write([]byte(`{}`))
			}))
			t.Cleanup(other.Close)
			endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				origin.record(r)
				http.Redirect(w, r, other.URL+"/landing", tc.status)
			}))
			t.Cleanup(endpoint.Close)

			tool := New(latest.APIToolConfig{
				Method:   tc.method,
				Endpoint: endpoint.URL,
				Headers: map[string]string{
					"X-Api-Key":     "${headers.X-Forwarded-Access-Token}",
					"Authorization": "Bearer static",
				},
			}, testExpander(), WithAllowPrivateIPs(true), WithHeaderResolver(upstream.ResolveHeaders))

			forwarded := http.Header{}
			forwarded.Set("X-Forwarded-Access-Token", "person-token")
			_, err := tool.callTool(upstream.WithHeaders(t.Context(), forwarded), tools.ToolCall{Function: tools.FunctionCall{Arguments: `{}`}}, tools.NopRuntime{})
			require.NoError(t, err)

			assert.Equal(t, []string{"person-token"}, origin.values("X-Api-Key"))
			assert.Equal(t, []string{"Bearer static"}, origin.values("Authorization"))
			assert.Equal(t, []string{""}, elsewhere.values("X-Api-Key"))
			assert.Equal(t, []string{""}, elsewhere.values("Authorization"))
			assert.Equal(t, []string{useragent.Header}, elsewhere.values("User-Agent"))
		})
	}
}
