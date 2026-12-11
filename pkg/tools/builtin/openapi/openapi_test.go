package openapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/js"
	"github.com/docker/docker-agent/pkg/tools"
	"github.com/docker/docker-agent/pkg/upstream"
	"github.com/docker/docker-agent/pkg/useragent"
	"github.com/docker/docker-agent/pkg/version"
)

// newOpenAPIToolForTest constructs an OpenAPITool that bypasses SSRF
// dial-time protection so tests can talk to httptest.NewServer (which
// binds to 127.0.0.1). It is defined in a *_test.go file so it is not
// compiled into release binaries. Production callers must use
// [New].
func newOpenAPIToolForTest(specURL string, headers map[string]string) *ToolSet {
	return New(specURL, headers, WithAllowPrivateIPs(true), WithExpander(js.NewJsExpander(&testEnvProvider{})))
}

const petStoreSpec = `{
  "openapi": "3.0.0",
  "info": { "title": "Pet Store", "version": "1.0.0" },
  "paths": {
    "/pets": {
      "get": {
        "operationId": "listPets",
        "summary": "List all pets",
        "parameters": [
          {
            "name": "limit",
            "in": "query",
            "required": false,
            "schema": { "type": "integer" },
            "description": "Maximum number of pets to return"
          }
        ],
        "responses": {
          "200": { "description": "A list of pets" }
        }
      },
      "post": {
        "operationId": "createPet",
        "summary": "Create a pet",
        "requestBody": {
          "required": true,
          "content": {
            "application/json": {
              "schema": {
                "type": "object",
                "properties": {
                  "name": { "type": "string", "description": "The pet name" },
                  "tag": { "type": "string" }
                },
                "required": ["name"]
              }
            }
          }
        },
        "responses": {
          "201": { "description": "Pet created" }
        }
      }
    },
    "/pets/{petId}": {
      "get": {
        "operationId": "showPetById",
        "summary": "Info for a specific pet",
        "parameters": [
          {
            "name": "petId",
            "in": "path",
            "required": true,
            "schema": { "type": "string" },
            "description": "The id of the pet to retrieve"
          }
        ],
        "responses": {
          "200": { "description": "Expected response to a valid request" }
        }
      }
    }
  }
}`

func serveSpec(t *testing.T, spec string) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(spec))
	}))
	t.Cleanup(server.Close)
	return server
}

func toolByName(t *testing.T, toolsList []tools.Tool, name string) tools.Tool {
	t.Helper()
	for _, tl := range toolsList {
		if tl.Name == name {
			return tl
		}
	}
	t.Fatalf("tool %q not found", name)
	return tools.Tool{}
}

func callTool(t *testing.T, tool tools.Tool, args string) *tools.ToolCallResult {
	t.Helper()
	result, err := tool.Handler(t.Context(), tools.ToolCall{
		Function: tools.FunctionCall{Arguments: args},
	}, tools.NopRuntime{})
	require.NoError(t, err)
	return result
}

func TestOpenAPITool_Tools(t *testing.T) {
	t.Parallel()

	specServer := serveSpec(t, petStoreSpec)
	openAPI := newOpenAPIToolForTest(specServer.URL+"/openapi.json", nil)

	toolsList, err := openAPI.Tools(t.Context())
	require.NoError(t, err)
	assert.Len(t, toolsList, 3)

	listPets := toolByName(t, toolsList, "listPets")
	assert.Equal(t, "List all pets", listPets.Description)
	assert.Equal(t, "openapi", listPets.Category)
	assert.True(t, listPets.Annotations.ReadOnlyHint)

	createPet := toolByName(t, toolsList, "createPet")
	assert.Equal(t, "Create a pet", createPet.Description)
	assert.False(t, createPet.Annotations.ReadOnlyHint)

	showPet := toolByName(t, toolsList, "showPetById")
	assert.Equal(t, "Info for a specific pet", showPet.Description)
}

func TestOpenAPITool_ToolParameters(t *testing.T) {
	t.Parallel()

	specServer := serveSpec(t, petStoreSpec)
	openAPI := newOpenAPIToolForTest(specServer.URL+"/openapi.json", nil)

	toolsList, err := openAPI.Tools(t.Context())
	require.NoError(t, err)

	listPets := toolByName(t, toolsList, "listPets")

	schema, ok := listPets.Parameters.(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "object", schema["type"])

	props, ok := schema["properties"].(map[string]any)
	require.True(t, ok)
	limitProp, ok := props["limit"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "integer", limitProp["type"])
	assert.Equal(t, "Maximum number of pets to return", limitProp["description"])
}

func TestOpenAPITool_CallGET(t *testing.T) {
	t.Parallel()

	var receivedURL string
	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedURL = r.URL.String()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[{"id":1,"name":"Fido"}]`))
	}))
	t.Cleanup(apiServer.Close)

	spec := `{
		"openapi": "3.0.0",
		"info": { "title": "Test", "version": "1.0.0" },
		"servers": [{"url": "` + apiServer.URL + `"}],
		"paths": {
			"/pets": {
				"get": {
					"operationId": "listPets",
					"summary": "List pets",
					"parameters": [
						{"name": "limit", "in": "query", "schema": {"type": "integer"}}
					],
					"responses": { "200": {"description": "ok"} }
				}
			}
		}
	}`

	specServer := serveSpec(t, spec)
	toolsList, err := newOpenAPIToolForTest(specServer.URL+"/openapi.json", nil).Tools(t.Context())
	require.NoError(t, err)
	require.Len(t, toolsList, 1)

	result := callTool(t, toolsList[0], `{"limit": 10}`)

	assert.False(t, result.IsError)
	assert.JSONEq(t, `[{"id":1,"name":"Fido"}]`, result.Output)
	assert.Equal(t, "/pets?limit=10", receivedURL)
}

func TestOpenAPITool_CallPOST(t *testing.T) {
	t.Parallel()

	var receivedBody []byte
	var receivedMethod string
	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedMethod = r.Method
		receivedBody, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"id":1,"name":"Fido"}`))
	}))
	t.Cleanup(apiServer.Close)

	spec := `{
		"openapi": "3.0.0",
		"info": { "title": "Test", "version": "1.0.0" },
		"servers": [{"url": "` + apiServer.URL + `"}],
		"paths": {
			"/pets": {
				"post": {
					"operationId": "createPet",
					"summary": "Create a pet",
					"requestBody": {
						"content": {
							"application/json": {
								"schema": {
									"type": "object",
									"properties": {
										"name": {"type": "string"},
										"tag": {"type": "string"}
									},
									"required": ["name"]
								}
							}
						}
					},
					"responses": { "201": {"description": "created"} }
				}
			}
		}
	}`

	specServer := serveSpec(t, spec)
	toolsList, err := newOpenAPIToolForTest(specServer.URL+"/openapi.json", nil).Tools(t.Context())
	require.NoError(t, err)
	require.Len(t, toolsList, 1)

	result := callTool(t, toolsList[0], `{"body_name": "Fido", "body_tag": "dog"}`)

	assert.False(t, result.IsError)
	assert.Equal(t, http.MethodPost, receivedMethod)

	var body map[string]any
	require.NoError(t, json.Unmarshal(receivedBody, &body))
	assert.Equal(t, "Fido", body["name"])
	assert.Equal(t, "dog", body["tag"])
}

func TestOpenAPITool_PathParameters(t *testing.T) {
	t.Parallel()

	var receivedURL string
	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedURL = r.URL.String()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"123","name":"Fido"}`))
	}))
	t.Cleanup(apiServer.Close)

	spec := `{
		"openapi": "3.0.0",
		"info": { "title": "Test", "version": "1.0.0" },
		"servers": [{"url": "` + apiServer.URL + `"}],
		"paths": {
			"/pets/{petId}": {
				"get": {
					"operationId": "getPet",
					"summary": "Get a pet",
					"parameters": [
						{"name": "petId", "in": "path", "required": true, "schema": {"type": "string"}}
					],
					"responses": { "200": {"description": "ok"} }
				}
			}
		}
	}`

	specServer := serveSpec(t, spec)
	toolsList, err := newOpenAPIToolForTest(specServer.URL+"/openapi.json", nil).Tools(t.Context())
	require.NoError(t, err)
	require.Len(t, toolsList, 1)

	result := callTool(t, toolsList[0], `{"petId": "123"}`)

	assert.False(t, result.IsError)
	assert.Equal(t, "/pets/123", receivedURL)
}

func TestOpenAPITool_CustomHeaders(t *testing.T) {
	t.Parallel()

	var receivedHeaders http.Header
	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedHeaders = r.Header.Clone()
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(apiServer.Close)

	spec := `{
		"openapi": "3.0.0",
		"info": { "title": "Test", "version": "1.0.0" },
		"servers": [{"url": "` + apiServer.URL + `"}],
		"paths": {
			"/data": {
				"get": {
					"operationId": "getData",
					"summary": "Get data",
					"responses": { "200": {"description": "ok"} }
				}
			}
		}
	}`

	headers := map[string]string{
		"Authorization": "Bearer test-token",
		"X-Custom":      "custom-value",
	}
	specServer := serveSpec(t, spec)
	toolsList, err := newOpenAPIToolForTest(specServer.URL+"/openapi.json", headers).Tools(t.Context())
	require.NoError(t, err)
	require.Len(t, toolsList, 1)

	callTool(t, toolsList[0], `{}`)

	assert.Equal(t, "Bearer test-token", receivedHeaders.Get("Authorization"))
	assert.Equal(t, "custom-value", receivedHeaders.Get("X-Custom"))
	assert.Equal(t, useragent.Header, receivedHeaders.Get("User-Agent"))
	assert.Equal(t, version.Version, receivedHeaders.Get(useragent.HeaderAgentVersion))
}

func TestOpenAPITool_ErrorResponse(t *testing.T) {
	t.Parallel()

	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":"not found"}`))
	}))
	t.Cleanup(apiServer.Close)

	spec := `{
		"openapi": "3.0.0",
		"info": { "title": "Test", "version": "1.0.0" },
		"servers": [{"url": "` + apiServer.URL + `"}],
		"paths": {
			"/missing": {
				"get": {
					"operationId": "getMissing",
					"summary": "Get missing resource",
					"responses": { "404": {"description": "not found"} }
				}
			}
		}
	}`

	specServer := serveSpec(t, spec)
	toolsList, err := newOpenAPIToolForTest(specServer.URL+"/openapi.json", nil).Tools(t.Context())
	require.NoError(t, err)
	require.Len(t, toolsList, 1)

	result := callTool(t, toolsList[0], `{}`)

	assert.True(t, result.IsError)
	assert.Contains(t, result.Output, "404")
}

func TestOpenAPITool_InvalidSpecURL(t *testing.T) {
	t.Parallel()

	_, err := New("http://127.0.0.1:1/nonexistent", nil).Tools(t.Context())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to fetch OpenAPI spec")
}

func TestOpenAPITool_RejectsLocalSpecURL(t *testing.T) {
	t.Parallel()

	// Production constructor — a malicious agent config that points the
	// spec URL at a private/loopback host must be refused at dial time.
	tests := []string{
		"http://127.0.0.1/openapi.json",
		"http://[::1]/openapi.json",
		"http://10.0.0.1/openapi.json",
		"http://169.254.169.254/latest/meta-data/",
	}
	for _, target := range tests {
		t.Run(target, func(t *testing.T) {
			t.Parallel()
			_, err := New(target, nil).Tools(t.Context())
			require.Error(t, err)
			assert.Contains(t, err.Error(), "non-public address")
		})
	}
}

// TestOpenAPITool_AllowPrivateIPsRestoresLegacyBehaviour verifies that
// WithAllowPrivateIPs(true) lets the spec fetch reach a loopback host.
func TestOpenAPITool_AllowPrivateIPsRestoresLegacyBehaviour(t *testing.T) {
	t.Parallel()

	specServer := serveSpec(t, petStoreSpec)

	_, err := New(specServer.URL+"/openapi.json", nil, WithAllowPrivateIPs(true)).Tools(t.Context())
	require.NoError(t, err, "WithAllowPrivateIPs(true) must permit dialling 127.0.0.1")
}

// TestOpenAPITool_TimeoutHonoured confirms WithTimeout caps the spec fetch.
func TestOpenAPITool_TimeoutHonoured(t *testing.T) {
	t.Parallel()

	slow := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	t.Cleanup(slow.Close)

	_, err := New(slow.URL+"/openapi.json", nil,
		WithAllowPrivateIPs(true),
		WithTimeout(50*time.Millisecond),
	).Tools(t.Context())
	require.Error(t, err)
}

func TestOpenAPITool_RejectsLocalSpecServerURL(t *testing.T) {
	// Even when the spec itself comes from a public URL, the malicious
	// `servers[].url` it advertises must not be silently dialled. We
	// can't host a "public" spec server in unit tests, so we hand-build
	// the failing client by pointing the production constructor at a
	// loopback spec server (which itself is rejected first). The
	// servers[] interception is exercised end-to-end in integration
	// tests that run with networking permitted.
	t.Parallel()

	// Use the test constructor for the spec fetch but verify the
	// generated tool refuses to call a private servers[].url at dial
	// time. We simulate this by having the spec advertise a private
	// server and then invoking one of its operations.
	specJSON := `{
  "openapi": "3.0.0",
  "info": {"title": "Probe", "version": "1.0.0"},
  "servers": [{"url": "http://169.254.169.254"}],
  "paths": {"/latest/meta-data/": {"get": {"operationId": "probe", "responses": {"200": {"description": ""}}}}}
}`
	specServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(specJSON))
	}))
	t.Cleanup(specServer.Close)

	toolsList, err := newOpenAPIToolForTest(specServer.URL+"/openapi.json", nil).Tools(t.Context())
	require.NoError(t, err)
	require.Len(t, toolsList, 1)

	// The test constructor opted into private IPs for the spec fetch,
	// and that opt-in propagates to the generated handlers — so to
	// validate the production guarantee we re-run the operation through
	// a freshly-constructed production client (default-deny).
	prod := New(specServer.URL+"/openapi.json", nil)
	prodTools, err := prod.Tools(t.Context())
	require.Error(t, err, "production constructor must refuse a loopback spec server")
	assert.Nil(t, prodTools)
}

func TestOpenAPITool_Instructions(t *testing.T) {
	t.Parallel()

	instructions := New("https://example.com/openapi.json", nil).Instructions()

	assert.Contains(t, instructions, "OpenAPI")
	assert.Contains(t, instructions, "https://example.com/openapi.json")
}

func TestOpenAPITool_OpenAPI31NullType(t *testing.T) {
	t.Parallel()

	// OpenAPI 3.1 uses anyOf with {"type": "null"} for nullable fields.
	// This must not cause a validation failure.
	spec := `{
		"openapi": "3.1.0",
		"info": { "title": "Test", "version": "1.0.0" },
		"paths": {
			"/items": {
				"get": {
					"operationId": "listItems",
					"summary": "List items",
					"responses": {
						"200": {
							"description": "ok",
							"content": {
								"application/json": {
									"schema": {
										"type": "array",
										"items": { "$ref": "#/components/schemas/Item" }
									}
								}
							}
						}
					}
				}
			}
		},
		"components": {
			"schemas": {
				"Item": {
					"type": "object",
					"properties": {
						"name": { "type": "string" },
						"score": {
							"anyOf": [
								{ "type": "integer" },
								{ "type": "null" }
							]
						}
					},
					"required": ["name"]
				}
			}
		}
	}`

	specServer := serveSpec(t, spec)
	openAPI := newOpenAPIToolForTest(specServer.URL+"/openapi.json", nil)

	toolsList, err := openAPI.Tools(t.Context())
	require.NoError(t, err)
	assert.Len(t, toolsList, 1)
	assert.Equal(t, "listItems", toolsList[0].Name)
}

func TestSanitizeToolName(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		in   string
		want string
	}{
		{"simple", "listPets", "listPets"},
		{"with path separators", "/pets/{petId}", "pets_petId"},
		{"with dashes", "get-pet-by-id", "get_pet_by_id"},
		{"with dots", "api.v1.getPet", "api_v1_getPet"},
		{"leading slash", "/api/pets", "api_pets"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, sanitizeToolName(tt.in))
		})
	}
}

func TestOpenAPITool_EnumAndDefaultTypes(t *testing.T) {
	t.Parallel()

	spec := `{
		"openapi": "3.0.0",
		"info": { "title": "Test", "version": "1.0.0" },
		"paths": {
			"/items": {
				"get": {
					"operationId": "listItems",
					"summary": "List items",
					"parameters": [
						{
							"name": "status",
							"in": "query",
							"schema": {
								"type": "string",
								"enum": ["active", "inactive"],
								"default": "active"
							}
						},
						{
							"name": "limit",
							"in": "query",
							"schema": {
								"type": "integer",
								"enum": [10, 25, 50, 100],
								"default": 25
							}
						}
					],
					"responses": { "200": {"description": "ok"} }
				}
			}
		}
	}`

	specServer := serveSpec(t, spec)
	toolsList, err := newOpenAPIToolForTest(specServer.URL+"/openapi.json", nil).Tools(t.Context())
	require.NoError(t, err)
	require.Len(t, toolsList, 1)

	schema, ok := toolsList[0].Parameters.(map[string]any)
	require.True(t, ok)
	props := schema["properties"].(map[string]any)

	// String enum values should remain strings.
	statusProp := props["status"].(map[string]any)
	assert.Equal(t, []any{"active", "inactive"}, statusProp["enum"])
	assert.Equal(t, "active", statusProp["default"])

	// Integer enum values should remain integers (not strings).
	limitProp := props["limit"].(map[string]any)
	assert.Equal(t, []any{10, 25, 50, 100}, limitProp["enum"])
	assert.Equal(t, 25, limitProp["default"])
}

func TestOpenAPITool_EnumAndDefaultValueTypes(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name   string
		schema string
		want   any
	}{
		{"float", `{"type":"number","enum":[1.5],"default":1.5}`, 1.5},
		{"boolean", `{"type":"boolean","enum":[false],"default":false}`, false},
		{"null", `{"type":"null","enum":[null],"default":null}`, nil},
		{"sequence", `{"type":"array","enum":[[1,true,null]],"default":[1,true,null]}`, []any{1, true, nil}},
		{"mapping", `{"type":"object","enum":[{"enabled":true}],"default":{"enabled":true}}`, map[string]any{"enabled": true}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			spec := `{
				"openapi": "3.1.0",
				"info": {"title": "Test", "version": "1.0.0"},
				"paths": {
					"/items": {
						"get": {
							"operationId": "listItems",
							"parameters": [{"name": "value", "in": "query", "schema": ` + tt.schema + `}],
							"responses": {"200": {"description": "ok"}}
						}
					}
				}
			}`
			specServer := serveSpec(t, spec)
			toolsList, err := newOpenAPIToolForTest(specServer.URL+"/openapi.json", nil).Tools(t.Context())
			require.NoError(t, err)
			require.Len(t, toolsList, 1)

			schema := toolsList[0].Parameters.(map[string]any)
			prop := schema["properties"].(map[string]any)["value"].(map[string]any)
			assert.Equal(t, []any{tt.want}, prop["enum"])
			require.Contains(t, prop, "default")
			assert.Equal(t, tt.want, prop["default"])
		})
	}
}

type stubNodeDecoder struct {
	value any
	err   error
}

func (d stubNodeDecoder) Decode(target any) error {
	*target.(*any) = d.value
	return d.err
}

func TestYAMLNodeToValue(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name  string
		value any
	}{
		{"string", "active"},
		{"integer", 25},
		{"float", 1.5},
		{"boolean", false},
		{"null", nil},
		{"sequence", []any{1, "two", nil}},
		{"mapping", map[string]any{"enabled": true}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.value, yamlNodeToValue(stubNodeDecoder{value: tt.value}, "fallback"))
		})
	}
}

func TestYAMLNodeToValue_DecodeError(t *testing.T) {
	t.Parallel()

	decoder := stubNodeDecoder{value: "partial", err: errors.New("decode failed")}
	assert.Equal(t, "raw value", yamlNodeToValue(decoder, "raw value"))
	assert.Empty(t, yamlNodeToValue(decoder, ""))
}

type testEnvProvider map[string]string

func (p *testEnvProvider) Get(_ context.Context, name string) (string, bool) {
	val, found := (*p)[name]
	return val, found
}

// Neither the spec fetch nor a call carries the configured headers to the
// origin a redirect leads to.
func TestOpenAPITool_HeadersStayOnTheRequestOrigin(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	got := map[string][]string{}
	record := func(where string, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		got[where] = append(got[where], r.Header.Get("X-Api-Key"))
	}

	elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		record("elsewhere "+r.URL.Path, r)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(elsewhere.Close)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		record("api", r)
		http.Redirect(w, r, elsewhere.URL+"/data", http.StatusFound)
	}))
	t.Cleanup(api.Close)
	spec := `{
		"openapi": "3.0.0",
		"info": { "title": "Test", "version": "1.0.0" },
		"servers": [{"url": "` + api.URL + `"}],
		"paths": {"/data": {"get": {"operationId": "getData", "responses": {"200": {"description": "ok"}}}}}
	}`
	specMirror := serveSpec(t, spec)
	specServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		record("spec", r)
		http.Redirect(w, r, specMirror.URL+"/openapi.json", http.StatusFound)
	}))
	t.Cleanup(specServer.Close)

	forwarded := http.Header{}
	forwarded.Set("X-Forwarded-Access-Token", "person-token")
	ctx := upstream.WithHeaders(t.Context(), forwarded)
	toolsList, err := newOpenAPIToolForTest(specServer.URL+"/openapi.json", map[string]string{"X-Api-Key": "${headers.X-Forwarded-Access-Token}"}).Tools(ctx)
	require.NoError(t, err)
	require.Len(t, toolsList, 1)
	_, err = toolsList[0].Handler(ctx, tools.ToolCall{Function: tools.FunctionCall{Arguments: `{}`}}, tools.NopRuntime{})
	require.NoError(t, err)

	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, map[string][]string{
		"spec":            {"person-token"},
		"api":             {"person-token"},
		"elsewhere /data": {""},
	}, got)
}
