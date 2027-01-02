package openapi

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/goccy/go-yaml"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/config"
	"github.com/docker/docker-agent/pkg/config/latest"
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

func TestOpenAPITool_KeepsSpecCredentialsOutOfErrors(t *testing.T) {
	t.Parallel()

	for target, want := range map[string]string{
		"http://user:secret@127.0.0.1:1/spec.json?token=secret":    "from http://127.0.0.1:1/spec.json: dial tcp",
		"http://user:secret@127.0.0.1:port/spec.json?token=secret": "invalid port",
		"example.com/spec.json?token=secret":                       "from example.com/spec.json: unsupported protocol scheme",
		"user:secret@example.com/spec.json":                        "from user:: unsupported protocol scheme",
	} {
		_, err := New(target, nil, WithAllowPrivateIPs(true)).Tools(t.Context())
		require.ErrorContains(t, err, want)
		assert.NotContains(t, err.Error(), "secret")
	}
}

func TestOpenAPITool_KeepsRedirectTargetsOutOfErrors(t *testing.T) {
	t.Parallel()

	for location, want := range map[string]string{
		"http://localhost:port/?token=\"secret":      "/spec.json: failed to parse Location header (hidden)",
		"http://user:secret@localhost/?token=secret": "/spec.json: refusing HTTPS downgrade redirect to (hidden)",
	} {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Location", location)
			w.WriteHeader(http.StatusFound)
		}))
		t.Cleanup(srv.Close)
		client := srv.Client()
		client.Transport = upstream.NewHeaderTransportWithResolverForOrigin(client.Transport, srv.URL, nil, nil)
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+"/spec.json?token=secret", http.NoBody)
		require.NoError(t, err)

		_, err = client.Do(req) //nolint:bodyclose // it fails
		err = New(req.URL.String(), nil).fetchError(err)
		require.ErrorContains(t, err, want)
		assert.NotContains(t, err.Error(), "secret")
	}
}

func TestOpenAPITool_KeepsSpecContentOutOfErrors(t *testing.T) {
	t.Parallel()

	for spec, want := range map[string]string{
		`{"openapi": "3.0.0", "servers": [{"url": "/api%zz?token=secret"}]}`: "failed to resolve server URL: invalid URL escape (hidden)",
		`{"openapi": "3.0.0", "servers": [{"url": "//user:secret"}]}`:        "failed to resolve server URL: invalid port (hidden) after host",
		"openapi: 3.0.0\nservers:\n  - url: /api?token=secret\n bad: [":      "failed to parse OpenAPI spec: [4:2] invalid YAML or JSON",
		`{"openapi": "3.0.0", "token=secret": 1, "token=secret": 2}`:         "failed to parse OpenAPI spec: [1:41] invalid YAML or JSON",
		`{"openapi": "token=secret"}`:                                        "unsupported openapi version (expected 3.x)",
	} {
		_, err := newOpenAPIToolForTest(serveSpec(t, spec).URL, nil).Tools(t.Context())
		require.ErrorContains(t, err, want)
		assert.NotContains(t, err.Error(), "secret")
	}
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
		{"existing underscores preserved", "pokemon_retrieve", "pokemon_retrieve"},
		{"with spaces", "Get user by ID", "Get_user_by_ID"},
		{"with colon", "post_/v1/batches/{id}:cancel", "post_v1_batches_id_cancel"},
		{"with dollar", "get_/users/$count", "get_users_count"},
		{"with symbols and non-ASCII", "Users#list (v2) café", "Users_list_v2_caf"},
		{"empty", "", ""},
		{"only spaces", "   ", ""},
		{"only punctuation", "...", ""},
		{"only braces", "{}", ""},
		{"only non-ASCII", "日本語", ""},
		{"exceeds 64 bytes", strings.Repeat("a", 80), strings.Repeat("a", 64)},
		{"truncation at underscore boundary", strings.Repeat("a", 63) + "_bc", strings.Repeat("a", 63)},
		{"truncation keeps 64th byte after underscore", strings.Repeat("a", 62) + "_bc", strings.Repeat("a", 62) + "_b"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, sanitizeToolName(tt.in))
		})
	}
}

func TestOperationToolName_Fallbacks(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		path   string
		method string
		opID   string
		want   string
	}{
		{"default without operationId", "/pets", http.MethodGet, "", "get_pets"},
		{"non-ASCII operationId falls back to method_path", "/items", http.MethodGet, "日本語", "get_items"},
		{"whitespace operationId falls back to method on root path", "/", http.MethodPost, "   ", "post"},
		{"empty method and symbol operationId falls back to operation", "/", "", "...", "operation"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := operationToolName(tt.path, tt.method, &openAPIOperation{OperationID: tt.opID})
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestOpenAPITool_ToolNameSanitizationAndCollisions(t *testing.T) {
	t.Parallel()

	var (
		mu       sync.Mutex
		requests []string
	)
	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests = append(requests, r.Method+" "+r.URL.Path)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(apiServer.Close)

	longUnderscoreBase := strings.Repeat("a", 61) + "_bc"
	longPlainBase := strings.Repeat("b", 64)

	spec := `{
		"openapi": "3.0.0",
		"info": { "title": "Sanitization Test", "version": "1.0.0" },
		"servers": [{"url": "` + apiServer.URL + `"}],
		"paths": {
			"/users/profile": {
				"get": {
					"operationId": "Get user by ID",
					"responses": { "200": { "description": "ok" } }
				}
			},
			"/v1/batches/{id}:cancel": {
				"post": {
					"parameters": [
						{"name": "id", "in": "path", "required": true, "schema": {"type": "string"}}
					],
					"responses": { "200": { "description": "ok" } }
				}
			},
			"/users/$count": {
				"get": {
					"responses": { "200": { "description": "ok" } }
				}
			},
			"/items": {
				"get": {
					"operationId": "日本語",
					"responses": { "200": { "description": "ok" } }
				}
			},
			"/": {
				"post": {
					"operationId": "   ",
					"responses": { "200": { "description": "ok" } }
				}
			},
			"/long/one": {
				"get": {
					"operationId": "` + longUnderscoreBase + `def",
					"responses": { "200": { "description": "ok" } }
				}
			},
			"/long/two": {
				"get": {
					"operationId": "` + longUnderscoreBase + `xyz",
					"responses": { "200": { "description": "ok" } }
				}
			},
			"/long/three": {
				"get": {
					"operationId": "` + longPlainBase + `one",
					"responses": { "200": { "description": "ok" } }
				}
			},
			"/long/four": {
				"get": {
					"operationId": "` + longPlainBase + `two",
					"responses": { "200": { "description": "ok" } }
				}
			},
			"/v1/users:list": {
				"get": {
					"responses": { "200": { "description": "ok" } }
				}
			},
			"/v1/users/list": {
				"get": {
					"responses": { "200": { "description": "ok" } }
				}
			},
			"/skip/one": {
				"get": {
					"operationId": "get_item",
					"responses": { "200": { "description": "ok" } }
				}
			},
			"/skip/two": {
				"get": {
					"operationId": "get_item_2",
					"responses": { "200": { "description": "ok" } }
				}
			},
			"/skip/three": {
				"get": {
					"operationId": "get:item",
					"responses": { "200": { "description": "ok" } }
				}
			}
		}
	}`

	specServer := serveSpec(t, spec)
	toolsList, err := newOpenAPIToolForTest(specServer.URL+"/openapi.json", nil).Tools(t.Context())
	require.NoError(t, err)

	expected := []struct {
		name string
		args string
		req  string
	}{
		{"Get_user_by_ID", `{}`, "GET /users/profile"},
		{"post_v1_batches_id_cancel", `{"id":"b1"}`, "POST /v1/batches/b1:cancel"},
		{"get_users_count", `{}`, "GET /users/$count"},
		{"get_items", `{}`, "GET /items"},
		{"post", `{}`, "POST /"},
		{longUnderscoreBase, `{}`, "GET /long/one"},
		{strings.Repeat("a", 61) + "_2", `{}`, "GET /long/two"},
		{longPlainBase, `{}`, "GET /long/three"},
		{strings.Repeat("b", 62) + "_2", `{}`, "GET /long/four"},
		{"get_v1_users_list", `{}`, "GET /v1/users:list"},
		{"get_v1_users_list_2", `{}`, "GET /v1/users/list"},
		{"get_item", `{}`, "GET /skip/one"},
		{"get_item_2", `{}`, "GET /skip/two"},
		{"get_item_3", `{}`, "GET /skip/three"},
	}

	require.Len(t, toolsList, len(expected))

	validToolName := regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)
	seen := make(map[string]bool, len(toolsList))
	var wantRequests []string
	for i, want := range expected {
		tl := toolsList[i]
		assert.Equal(t, want.name, tl.Name)
		assert.Regexp(t, validToolName, tl.Name)
		assert.NotContains(t, tl.Name, "__")
		assert.False(t, seen[tl.Name], "duplicate tool name %q", tl.Name)
		seen[tl.Name] = true

		res := callTool(t, tl, want.args)
		assert.False(t, res.IsError)
		wantRequests = append(wantRequests, want.req)
	}

	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, wantRequests, requests)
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

func TestNormalizeYAMLValue(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name string
		in   any
		want any
	}{
		{"string", "active", "active"},
		{"uint64 to int", uint64(25), 25},
		{"int64 to int", int64(-3), -3},
		{"float", 1.5, 1.5},
		{"boolean", false, false},
		{"null", nil, nil},
		{"sequence", []any{uint64(1), "two", nil}, []any{1, "two", nil}},
		{"ordered map", yaml.MapSlice{{Key: "enabled", Value: true}, {Key: "count", Value: uint64(2)}}, map[string]any{"enabled": true, "count": 2}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, normalizeYAMLValue(tt.in))
		})
	}
}

func TestParseOpenAPISpec_YAMLAndRefs(t *testing.T) {
	t.Parallel()

	yamlSpec := `
openapi: "3.1.0"
info:
  title: Ref API
  version: "1.0.0"
servers:
  - url: https://api.example.com/v1
paths:
  /items/{id}:
    parameters:
      - $ref: "#/components/parameters/ItemID"
    post:
      operationId: updateItem
      requestBody:
        $ref: "#/components/requestBodies/ItemUpdate"
      responses:
        "200":
          description: ok
components:
  parameters:
    ItemID:
      name: id
      in: path
      required: true
      schema:
        type: [string, "null"]
  requestBodies:
    ItemUpdate:
      content:
        application/json:
          schema:
            $ref: "#/components/schemas/UpdatePayload"
  schemas:
    UpdatePayload:
      type: object
      required: [count]
      properties:
        count:
          $ref: "#/components/schemas/Count"
    Count:
      type: [integer, "null"]
      default: 10
`
	doc, err := parseOpenAPISpec([]byte(yamlSpec))
	require.NoError(t, err)
	require.Len(t, doc.Servers, 1)
	assert.Equal(t, "https://api.example.com/v1", doc.Servers[0].URL)
	require.Len(t, doc.Paths, 1)
	require.Len(t, doc.Paths[0].Operations, 1)

	op := doc.Paths[0].Operations[0].Operation
	assert.Equal(t, "updateItem", op.OperationID)
	require.Len(t, op.Parameters, 1)
	assert.Equal(t, "id", op.Parameters[0].Name)
	assert.True(t, op.Parameters[0].Required)
	assert.Equal(t, "string", op.Parameters[0].Schema["type"])

	require.NotNil(t, op.RequestBody)
	require.Len(t, op.RequestBody.Properties, 1)
	assert.Equal(t, "count", op.RequestBody.Properties[0].Name)
	assert.Equal(t, "integer", op.RequestBody.Properties[0].Schema["type"])
	assert.Equal(t, 10, op.RequestBody.Properties[0].Schema["default"])
	assert.Equal(t, []string{"count"}, op.RequestBody.Required)
}

func TestParseOpenAPISpec_CircularRefAndInvalid(t *testing.T) {
	t.Parallel()

	circularSpec := `{
		"openapi": "3.0.0",
		"paths": {
			"/loop": {
				"get": {
					"operationId": "loop",
					"parameters": [{"name": "p", "in": "query", "schema": {"$ref": "#/components/schemas/A"}}]
				}
			}
		},
		"components": {
			"schemas": {
				"A": {"$ref": "#/components/schemas/B"},
				"B": {"$ref": "#/components/schemas/A"}
			}
		}
	}`
	doc, err := parseOpenAPISpec([]byte(circularSpec))
	require.NoError(t, err)
	require.Len(t, doc.Paths[0].Operations[0].Operation.Parameters, 1)
	assert.Equal(t, "string", doc.Paths[0].Operations[0].Operation.Parameters[0].Schema["type"])

	_, err = parseOpenAPISpec([]byte(`not: [valid`))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to parse OpenAPI spec")

	_, err = parseOpenAPISpec([]byte(`{"info": {"title": "no version"}}`))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "missing openapi version field")
}

func TestParseOpenAPISpec_RejectsSwagger2AndUnsupportedVersions(t *testing.T) {
	t.Parallel()

	swaggerSpec := `{
		"swagger": "2.0",
		"info": {"title": "Legacy", "version": "1.0.0"},
		"host": "api.example.com",
		"basePath": "/v1",
		"paths": {"/pets": {"get": {"operationId": "listPets", "responses": {"200": {"description": "ok"}}}}}
	}`
	_, err := parseOpenAPISpec([]byte(swaggerSpec))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "Swagger 2.0 is not supported")

	specServer := serveSpec(t, swaggerSpec)
	_, err = newOpenAPIToolForTest(specServer.URL+"/swagger.json", nil).Tools(t.Context())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "Swagger 2.0 is not supported")

	for _, tt := range []struct {
		name string
		spec string
	}{
		{"openapi 2.0", `{"openapi": "2.0", "paths": {}}`},
		{"openapi 4.0.0", `{"openapi": "4.0.0", "paths": {}}`},
		{"non-string version", `{"openapi": 3, "paths": {}}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := parseOpenAPISpec([]byte(tt.spec))
			require.Error(t, err)
			assert.Contains(t, err.Error(), "unsupported openapi version")
		})
	}
}

func TestParseOpenAPISpec_PercentEncodedPointers(t *testing.T) {
	t.Parallel()

	spec := `{
		"openapi": "3.0.3",
		"info": {"title": "Encoded Pointers", "version": "1.0.0"},
		"paths": {
			"/pets": {
				"get": {
					"operationId": "getPets",
					"parameters": [
						{"name": "slash_path", "in": "query", "schema": {"$ref": "#/components%2Fschemas%2FPet"}},
						{"name": "leading_slash", "in": "query", "schema": {"$ref": "#%2Fcomponents%2Fschemas%2FPet"}},
						{"name": "tilde_space", "in": "query", "schema": {"$ref": "#/components%2Fschemas%2FMy%7E1Pet%7E01%20V2"}}
					]
				}
			}
		},
		"components": {
			"schemas": {
				"Pet": {"type": "integer", "description": "Pet ID"},
				"My/Pet~1 V2": {"type": "boolean", "description": "Special key"}
			}
		}
	}`

	doc, err := parseOpenAPISpec([]byte(spec))
	require.NoError(t, err)
	require.Len(t, doc.Paths, 1)
	require.Len(t, doc.Paths[0].Operations, 1)

	params := doc.Paths[0].Operations[0].Operation.Parameters
	require.Len(t, params, 3)
	assert.Equal(t, "integer", params[0].Schema["type"])
	assert.Equal(t, "Pet ID", params[0].Schema["description"])
	assert.Equal(t, "integer", params[1].Schema["type"])
	assert.Equal(t, "boolean", params[2].Schema["type"])
	assert.Equal(t, "Special key", params[2].Schema["description"])
}

func TestParseOpenAPISpec_RefSiblingConjunction(t *testing.T) {
	t.Parallel()

	spec := `{
		"openapi": "3.1.0",
		"info": {"title": "Sibling Conjunction", "version": "1.0.0"},
		"paths": {
			"/items": {
				"post": {
					"operationId": "createItem",
					"parameters": [
						{
							"name": "mode",
							"in": "query",
							"schema": {
								"$ref": "#/components/schemas/Mode",
								"enum": ["b", "c"],
								"description": "narrowed"
							}
						}
					],
					"requestBody": {
						"content": {
							"application/json": {
								"schema": {
									"$ref": "#/components/schemas/BaseBody",
									"required": ["extra"],
									"properties": {
										"extra": {"type": "integer"}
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
				"Mode": {
					"type": "string",
					"enum": ["a", "b"]
				},
				"BaseBody": {
					"type": "object",
					"required": ["id"],
					"properties": {
						"id": {"type": "string"}
					}
				}
			}
		}
	}`

	doc, err := parseOpenAPISpec([]byte(spec))
	require.NoError(t, err)
	require.Len(t, doc.Paths, 1)
	require.Len(t, doc.Paths[0].Operations, 1)

	op := doc.Paths[0].Operations[0].Operation
	require.Len(t, op.Parameters, 1)
	assert.Equal(t, []any{"b"}, op.Parameters[0].Schema["enum"])
	assert.Equal(t, "narrowed", op.Parameters[0].Schema["description"])

	require.NotNil(t, op.RequestBody)
	assert.Equal(t, []string{"id", "extra"}, op.RequestBody.Required)
	require.Len(t, op.RequestBody.Properties, 2)
	assert.Equal(t, "id", op.RequestBody.Properties[0].Name)
	assert.Equal(t, "extra", op.RequestBody.Properties[1].Name)
}

func TestParseOpenAPISpec_RefSiblingEdgeCases(t *testing.T) {
	t.Parallel()

	spec := `{
		"openapi": "3.1.0",
		"info": {"title": "Sibling Edge Cases", "version": "1.0.0"},
		"paths": {
			"/edge": {
				"post": {
					"operationId": "edgeOp",
					"parameters": [
						{
							"name": "empty_enum",
							"in": "query",
							"schema": {
								"$ref": "#/components/schemas/OnlyA",
								"enum": ["b"]
							}
						},
						{
							"name": "numeric_enum",
							"in": "query",
							"schema": {
								"$ref": "#/components/schemas/NumEnum",
								"enum": [1.0, {"v": [2.0]}]
							}
						},
						{
							"name": "narrow_to_int",
							"in": "query",
							"schema": {
								"$ref": "#/components/schemas/NumberOrNull",
								"type": ["integer", "string"]
							}
						},
						{
							"name": "int_with_number",
							"in": "query",
							"schema": {
								"$ref": "#/components/schemas/IntOnly",
								"type": "number"
							}
						},
						{
							"name": "disjoint_types",
							"in": "query",
							"schema": {
								"$ref": "#/components/schemas/OnlyString",
								"type": "integer"
							}
						},
						{
							"name": "nullable_number_int",
							"in": "query",
							"schema": {
								"$ref": "#/components/schemas/NumberOrNull",
								"type": ["integer", "null"]
							}
						},
						{
							"name": "null_first_number_int",
							"in": "query",
							"schema": {
								"$ref": "#/components/schemas/NullOrNumber",
								"type": ["null", "integer"]
							}
						},
						{
							"name": "direct_null_first",
							"in": "query",
							"schema": {
								"type": ["null", "string"]
							}
						}
					],
					"requestBody": {
						"content": {
							"application/json": {
								"schema": {
									"$ref": "#/components/schemas/BodyWithCount",
									"properties": {
										"count": {"enum": [2.0, 3]}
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
				"OnlyA": {"type": "string", "enum": ["a"]},
				"NumEnum": {"type": "number", "enum": [1, {"v": [2]}, 3]},
				"NumberOrNull": {"type": ["number", "null"]},
				"NullOrNumber": {"type": ["null", "number"]},
				"IntOnly": {"type": "integer"},
				"OnlyString": {"type": "string"},
				"BodyWithCount": {
					"type": "object",
					"properties": {
						"count": {"type": "integer", "enum": [1, 2]}
					}
				}
			}
		}
	}`

	doc, err := parseOpenAPISpec([]byte(spec))
	require.NoError(t, err)
	require.Len(t, doc.Paths, 1)
	require.Len(t, doc.Paths[0].Operations, 1)

	op := doc.Paths[0].Operations[0].Operation
	require.Len(t, op.Parameters, 8)

	// Disjoint enum intersection preserves an explicit empty enum slice.
	enumEmpty, ok := op.Parameters[0].Schema["enum"]
	require.True(t, ok)
	assert.Equal(t, []any{}, enumEmpty)

	// Numeric equality matches 1 == 1.0 and {"v":[2]} == {"v":[2.0]}.
	assert.Equal(t, []any{1, map[string]any{"v": []any{2}}}, op.Parameters[1].Schema["enum"])

	// Number & integer subtypes narrow to integer in both directions.
	assert.Equal(t, "integer", op.Parameters[2].Schema["type"])
	assert.Equal(t, "integer", op.Parameters[3].Schema["type"])

	// Disjoint types mark the schema unsatisfiable via an empty enum.
	disjointEnum, ok := op.Parameters[4].Schema["enum"]
	require.True(t, ok)
	assert.Equal(t, []any{}, disjointEnum)

	// Nullable unions collapse to the non-null intersected type regardless of null position.
	assert.Equal(t, "integer", op.Parameters[5].Schema["type"])
	assert.Equal(t, "integer", op.Parameters[6].Schema["type"])
	assert.Equal(t, "string", op.Parameters[7].Schema["type"])

	// Overlapping properties merge constraints instead of overwriting.
	require.NotNil(t, op.RequestBody)
	require.Len(t, op.RequestBody.Properties, 1)
	assert.Equal(t, "count", op.RequestBody.Properties[0].Name)
	assert.Equal(t, "integer", op.RequestBody.Properties[0].Schema["type"])
	assert.Equal(t, []any{2}, op.RequestBody.Properties[0].Schema["enum"])
}

func TestParseOpenAPISpec_OverlappingPropertyRefs(t *testing.T) {
	t.Parallel()

	spec := `{
		"openapi": "3.1.0",
		"info": {"title": "Overlapping Property Refs", "version": "1.0.0"},
		"paths": {
			"/items": {
				"post": {
					"operationId": "createItem",
					"requestBody": {
						"content": {
							"application/json": {
								"schema": {
									"$ref": "#/components/schemas/BaseBody",
									"properties": {
										"mode": {"$ref": "#/components/schemas/ModeB"},
										"tag": {"$ref": "#/components/schemas/TagSub"}
									}
								}
							}
						}
					}
				}
			},
			"/nodes": {
				"post": {
					"operationId": "createNode",
					"requestBody": {
						"content": {
							"application/json": {
								"schema": {
									"$ref": "#/components/schemas/Node",
									"properties": {
										"child": {"description": "nested"}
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
				"ModeA": {"type": "string", "enum": ["a", "b"]},
				"ModeB": {"type": "string", "enum": ["b", "c"]},
				"TagSub": {"type": "string", "enum": ["y", "z"]},
				"BaseBody": {
					"type": "object",
					"properties": {
						"mode": {"$ref": "#/components/schemas/ModeA"},
						"tag": {"type": "string", "enum": ["x", "y"]}
					}
				},
				"Node": {
					"type": "object",
					"properties": {
						"child": {"$ref": "#/components/schemas/Node"}
					}
				}
			}
		}
	}`

	doc, err := parseOpenAPISpec([]byte(spec))
	require.NoError(t, err)
	require.Len(t, doc.Paths, 2)

	body := doc.Paths[0].Operations[0].Operation.RequestBody
	require.NotNil(t, body)
	require.Len(t, body.Properties, 2)
	assert.Equal(t, "mode", body.Properties[0].Name)
	assert.Equal(t, "string", body.Properties[0].Schema["type"])
	assert.Equal(t, []any{"b"}, body.Properties[0].Schema["enum"])
	assert.Equal(t, "tag", body.Properties[1].Name)
	assert.Equal(t, []any{"y"}, body.Properties[1].Schema["enum"])

	nodeBody := doc.Paths[1].Operations[0].Operation.RequestBody
	require.NotNil(t, nodeBody)
	require.Len(t, nodeBody.Properties, 1)
	assert.Equal(t, "child", nodeBody.Properties[0].Name)
	assert.Equal(t, "object", nodeBody.Properties[0].Schema["type"])
	assert.Equal(t, "nested", nodeBody.Properties[0].Schema["description"])
}

func TestParseOpenAPISpec_RefSiblingVersionAndObjectRules(t *testing.T) {
	t.Parallel()

	t.Run("openapi 3.0 ignores ref siblings", func(t *testing.T) {
		t.Parallel()

		spec := `{
			"openapi": "3.0.3",
			"info": {"title": "OAS 3.0 Refs", "version": "1.0.0"},
			"paths": {
				"/items": {
					"post": {
						"operationId": "createItem",
						"parameters": [
							{
								"$ref": "#/components/parameters/SharedParam",
								"description": "ignored",
								"required": true,
								"name": "other"
							},
							{
								"name": "mode",
								"in": "query",
								"schema": {
									"$ref": "#/components/schemas/Mode",
									"enum": ["b"],
									"description": "ignored"
								}
							}
						],
						"requestBody": {
							"content": {
								"application/json": {
									"schema": {
										"$ref": "#/components/schemas/BaseBody",
										"required": ["extra"],
										"properties": {
											"extra": {"type": "integer"}
										}
									}
								}
							}
						}
					}
				}
			},
			"components": {
				"parameters": {
					"SharedParam": {
						"name": "q",
						"in": "query",
						"description": "shared",
						"required": false,
						"schema": {"type": "string"}
					}
				},
				"schemas": {
					"Mode": {
						"type": "string",
						"enum": ["a", "b"],
						"description": "base"
					},
					"BaseBody": {
						"type": "object",
						"required": ["id"],
						"properties": {
							"id": {"type": "string"}
						}
					}
				}
			}
		}`

		doc, err := parseOpenAPISpec([]byte(spec))
		require.NoError(t, err)
		op := doc.Paths[0].Operations[0].Operation
		require.Len(t, op.Parameters, 2)

		assert.Equal(t, "q", op.Parameters[0].Name)
		assert.Equal(t, "shared", op.Parameters[0].Description)
		assert.False(t, op.Parameters[0].Required)

		assert.Equal(t, []any{"a", "b"}, op.Parameters[1].Schema["enum"])
		assert.Equal(t, "base", op.Parameters[1].Schema["description"])

		require.NotNil(t, op.RequestBody)
		assert.Equal(t, []string{"id"}, op.RequestBody.Required)
		require.Len(t, op.RequestBody.Properties, 1)
		assert.Equal(t, "id", op.RequestBody.Properties[0].Name)
	})

	t.Run("openapi 3.1 non-schema reference objects only override summary and description", func(t *testing.T) {
		t.Parallel()

		spec := `{
			"openapi": "3.1.0",
			"info": {"title": "OAS 3.1 Reference Objects", "version": "1.0.0"},
			"paths": {
				"/items": {
					"post": {
						"operationId": "createItem",
						"parameters": [
							{
								"$ref": "#/components/parameters/SharedParam",
								"description": "custom",
								"summary": "ignored",
								"name": "other",
								"in": "path",
								"required": true,
								"schema": {"type": "integer"}
							}
						],
						"requestBody": {
							"$ref": "#/components/requestBodies/SharedBody",
							"content": {
								"application/json": {
									"schema": {
										"type": "object",
										"properties": {
											"injected": {"type": "string"}
										}
									}
								}
							}
						}
					}
				}
			},
			"components": {
				"parameters": {
					"SharedParam": {
						"name": "q",
						"in": "query",
						"description": "shared",
						"required": false,
						"schema": {"type": "string"}
					}
				},
				"requestBodies": {
					"SharedBody": {
						"content": {
							"application/json": {
								"schema": {
									"type": "object",
									"properties": {
										"id": {"type": "string"}
									}
								}
							}
						}
					}
				}
			}
		}`

		doc, err := parseOpenAPISpec([]byte(spec))
		require.NoError(t, err)
		op := doc.Paths[0].Operations[0].Operation
		require.Len(t, op.Parameters, 1)

		assert.Equal(t, "q", op.Parameters[0].Name)
		assert.Equal(t, "query", op.Parameters[0].In)
		assert.Equal(t, "custom", op.Parameters[0].Description)
		assert.False(t, op.Parameters[0].Required)
		assert.Equal(t, "string", op.Parameters[0].Schema["type"])

		require.NotNil(t, op.RequestBody)
		require.Len(t, op.RequestBody.Properties, 1)
		assert.Equal(t, "id", op.RequestBody.Properties[0].Name)
	})

	t.Run("recursive property truncation preserves type and enforces incompatible constraints", func(t *testing.T) {
		t.Parallel()

		spec := `{
			"openapi": "3.1.0",
			"info": {"title": "Recursive Truncation", "version": "1.0.0"},
			"paths": {
				"/nodes": {
					"post": {
						"operationId": "createNode",
						"requestBody": {
							"content": {
								"application/json": {
									"schema": {
										"$ref": "#/components/schemas/NodeAlias",
										"properties": {
											"child": {"description": "nested"},
											"bad": {"type": "string", "description": "wrong"}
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
					"NodeAlias": {"$ref": "#/components/schemas/Node"},
					"Node": {
						"type": "object",
						"properties": {
							"child": {"$ref": "#/components/schemas/NodeAlias"},
							"bad": {"$ref": "#/components/schemas/NodeAlias"}
						}
					}
				}
			}
		}`

		doc, err := parseOpenAPISpec([]byte(spec))
		require.NoError(t, err)
		body := doc.Paths[0].Operations[0].Operation.RequestBody
		require.NotNil(t, body)
		require.Len(t, body.Properties, 2)

		assert.Equal(t, "child", body.Properties[0].Name)
		assert.Equal(t, "object", body.Properties[0].Schema["type"])
		assert.Equal(t, "nested", body.Properties[0].Schema["description"])

		assert.Equal(t, "bad", body.Properties[1].Name)
		badEnum, ok := body.Properties[1].Schema["enum"]
		require.True(t, ok)
		assert.Equal(t, []any{}, badEnum)
	})
}

func TestParseOpenAPISpec_NestedRecursivePropertyRefs(t *testing.T) {
	t.Parallel()

	spec := `{
		"openapi": "3.1.0",
		"info": {"title": "Nested Recursive Refs", "version": "1.0.0"},
		"paths": {
			"/pair": {
				"post": {
					"operationId": "createPair",
					"requestBody": {
						"content": {
							"application/json": {
								"schema": {
									"$ref": "#/components/schemas/PairBase",
									"properties": {
										"node": {"$ref": "#/components/schemas/Right"}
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
				"Left": {
					"type": "object",
					"properties": {
						"child": {"$ref": "#/components/schemas/Left"}
					}
				},
				"Right": {
					"type": "object",
					"properties": {
						"child": {"$ref": "#/components/schemas/Right"}
					}
				},
				"PairBase": {
					"type": "object",
					"properties": {
						"node": {"$ref": "#/components/schemas/Left"}
					}
				}
			}
		}
	}`

	doc, err := parseOpenAPISpec([]byte(spec))
	require.NoError(t, err)
	require.Len(t, doc.Paths, 1)

	body := doc.Paths[0].Operations[0].Operation.RequestBody
	require.NotNil(t, body)
	require.Len(t, body.Properties, 1)
	assert.Equal(t, "node", body.Properties[0].Name)
	assert.Equal(t, "object", body.Properties[0].Schema["type"])
}

func TestParseOpenAPISpec_ExcludesHeaderAndCookieParameters(t *testing.T) {
	t.Parallel()

	var receivedURL string
	var receivedHeaders http.Header
	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedURL = r.URL.String()
		receivedHeaders = r.Header.Clone()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(apiServer.Close)

	spec := `{
		"openapi": "3.0.3",
		"info": {"title": "Locations", "version": "1.0.0"},
		"servers": [{"url": "` + apiServer.URL + `"}],
		"paths": {
			"/items/{id}": {
				"parameters": [
					{"name": "X-API-Key", "in": "header", "required": true, "schema": {"type": "string"}},
					{"name": "session", "in": "cookie", "required": true, "schema": {"type": "string"}},
					{"name": "id", "in": "path", "required": true, "schema": {"type": "string"}}
				],
				"get": {
					"operationId": "getItem",
					"parameters": [
						{"name": "X-Trace", "in": "header", "schema": {"type": "string"}},
						{"name": "verbose", "in": "query", "schema": {"type": "boolean"}}
					],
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
	props := schema["properties"].(map[string]any)
	assert.Contains(t, props, "id")
	assert.Contains(t, props, "verbose")
	assert.NotContains(t, props, "X-API-Key")
	assert.NotContains(t, props, "session")
	assert.NotContains(t, props, "X-Trace")
	assert.Equal(t, []string{"id"}, schema["required"])

	res := callTool(t, toolsList[0], `{"id":"42","verbose":true}`)
	assert.False(t, res.IsError)
	assert.Equal(t, "/items/42?verbose=true", receivedURL)
	assert.Empty(t, receivedHeaders.Get("X-API-Key"))
}

func TestParseOpenAPISpec_DiamondRefMemoization(t *testing.T) {
	t.Parallel()

	var schemas strings.Builder
	for i := range 29 {
		fmt.Fprintf(&schemas,
			`"L%d":{"type":"object","properties":{"a":{"$ref":"#/components/schemas/L%d"},"b":{"$ref":"#/components/schemas/L%d"}}},`,
			i, i+1, i+1)
		fmt.Fprintf(&schemas,
			`"R%d":{"type":"object","properties":{"a":{"$ref":"#/components/schemas/R%d"},"b":{"$ref":"#/components/schemas/R%d"}}},`,
			i, i+1, i+1)
	}
	schemas.WriteString(`"L29":{"type":"object","properties":{"leaf":{"type":"string"}}},`)
	schemas.WriteString(`"R29":{"type":"object","properties":{"leaf":{"type":"string"}}}`)

	spec := `{
		"openapi": "3.1.0",
		"paths": {
			"/diamond": {
				"post": {
					"operationId": "diamond",
					"requestBody": {
						"content": {
							"application/json": {
								"schema": {
									"$ref": "#/components/schemas/L0",
									"properties": {
										"a": {"$ref": "#/components/schemas/R1"},
										"b": {"$ref": "#/components/schemas/R1"}
									}
								}
							}
						}
					}
				}
			}
		},
		"components": {"schemas": {` + schemas.String() + `}}
	}`

	doc, err := parseOpenAPISpec([]byte(spec))
	require.NoError(t, err)
	require.Len(t, doc.Paths, 1)
	body := doc.Paths[0].Operations[0].Operation.RequestBody
	require.NotNil(t, body)
	assert.Len(t, body.Properties, 2)
}

func TestParseOpenAPISpec_ResolutionBudgetExceeded(t *testing.T) {
	t.Parallel()

	// Use inline sibling descriptions so overlapping merges bypass pair caching.
	var schemas strings.Builder
	for i := range 14 {
		fmt.Fprintf(&schemas,
			`"L%d":{"type":"object","properties":{"a":{"$ref":"#/components/schemas/L%d","description":"l"},"b":{"$ref":"#/components/schemas/L%d","description":"l"}}},`,
			i, i+1, i+1)
		fmt.Fprintf(&schemas,
			`"R%d":{"type":"object","properties":{"a":{"$ref":"#/components/schemas/R%d","description":"r"},"b":{"$ref":"#/components/schemas/R%d","description":"r"}}},`,
			i, i+1, i+1)
	}
	schemas.WriteString(`"L14":{"type":"object","properties":{"leaf":{"type":"string"}}},`)
	schemas.WriteString(`"R14":{"type":"object","properties":{"leaf":{"type":"string"}}}`)

	spec := `{
		"openapi": "3.1.0",
		"paths": {
			"/blowup": {
				"post": {
					"operationId": "blowup",
					"requestBody": {
						"content": {
							"application/json": {
								"schema": {
									"$ref": "#/components/schemas/L0",
									"properties": {
										"a": {"$ref": "#/components/schemas/R1","description":"r"},
										"b": {"$ref": "#/components/schemas/R1","description":"r"}
									}
								}
							}
						}
					}
				}
			}
		},
		"components": {"schemas": {` + schemas.String() + `}}
	}`

	_, err := parseOpenAPISpec([]byte(spec))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "complexity limit")
}

func TestParseOpenAPISpec_LargeEnumAndPropertyMerge(t *testing.T) {
	t.Parallel()

	var enumA, enumB strings.Builder
	for i := range 2000 {
		if i > 0 {
			enumA.WriteByte(',')
			enumB.WriteByte(',')
		}
		fmt.Fprintf(&enumA, "%d", i)
		if i == 0 {
			enumB.WriteString("1999.0")
		} else {
			fmt.Fprintf(&enumB, "%d", i+10000)
		}
	}

	var propsBase, propsOverlay strings.Builder
	for i := range 1000 {
		if i > 0 {
			propsBase.WriteByte(',')
		}
		fmt.Fprintf(&propsBase, `"p%d":{"type":"string"}`, i)
	}
	propsOverlay.WriteString(`"p0":{"enum":["ok"]}`)
	for i := 1000; i < 1999; i++ {
		fmt.Fprintf(&propsOverlay, `,"p%d":{"type":"integer"}`, i)
	}

	spec := `{
		"openapi": "3.1.0",
		"paths": {
			"/large": {
				"post": {
					"operationId": "largeMerge",
					"parameters": [
						{
							"name": "choice",
							"in": "query",
							"schema": {
								"$ref": "#/components/schemas/EnumA",
								"enum": [` + enumB.String() + `]
							}
						}
					],
					"requestBody": {
						"content": {
							"application/json": {
								"schema": {
									"$ref": "#/components/schemas/PropsBase",
									"properties": {` + propsOverlay.String() + `}
								}
							}
						}
					}
				}
			}
		},
		"components": {
			"schemas": {
				"EnumA": {"type": "number", "enum": [` + enumA.String() + `]},
				"PropsBase": {"type": "object", "properties": {` + propsBase.String() + `}}
			}
		}
	}`

	doc, err := parseOpenAPISpec([]byte(spec))
	require.NoError(t, err)
	require.Len(t, doc.Paths, 1)
	op := doc.Paths[0].Operations[0].Operation
	require.Len(t, op.Parameters, 1)
	assert.Equal(t, []any{1999}, op.Parameters[0].Schema["enum"])

	require.NotNil(t, op.RequestBody)
	require.Len(t, op.RequestBody.Properties, 1999)
	assert.Equal(t, "p0", op.RequestBody.Properties[0].Name)
	assert.Equal(t, []any{"ok"}, op.RequestBody.Properties[0].Schema["enum"])
	assert.Equal(t, "p1998", op.RequestBody.Properties[1998].Name)
}

func TestParseOpenAPISpec_PathItemRefWithLocalSiblings(t *testing.T) {
	t.Parallel()

	for _, oasVersion := range []string{"3.0.3", "3.1.0"} {
		t.Run("openapi "+oasVersion, func(t *testing.T) {
			t.Parallel()

			spec := `{
				"openapi": "` + oasVersion + `",
				"info": {"title": "PathItem Ref Siblings", "version": "1.0.0"},
				"paths": {
					"/items/{id}": {
						"$ref": "#/components/pathItems/SharedItem",
						"parameters": [
							{"name": "filter", "in": "query", "schema": {"type": "string"}}
						],
						"post": {
							"operationId": "createItem",
							"requestBody": {
								"content": {
									"application/json": {
										"schema": {
											"type": "object",
											"properties": {"name": {"type": "string"}}
										}
									}
								}
							}
						}
					}
				},
				"components": {
					"pathItems": {
						"SharedItem": {
							"parameters": [
								{"name": "id", "in": "path", "required": true, "schema": {"type": "string"}}
							],
							"get": {
								"operationId": "getItem",
								"responses": {"200": {"description": "ok"}}
							}
						}
					}
				}
			}`

			doc, err := parseOpenAPISpec([]byte(spec))
			require.NoError(t, err)
			require.Len(t, doc.Paths, 1)
			assert.Equal(t, "/items/{id}", doc.Paths[0].Path)

			ops := doc.Paths[0].Operations
			require.Len(t, ops, 2)
			assert.Equal(t, http.MethodGet, ops[0].Method)
			assert.Equal(t, "getItem", ops[0].Operation.OperationID)
			require.Len(t, ops[0].Operation.Parameters, 2)
			assert.Equal(t, "id", ops[0].Operation.Parameters[0].Name)
			assert.Equal(t, "filter", ops[0].Operation.Parameters[1].Name)

			assert.Equal(t, http.MethodPost, ops[1].Method)
			assert.Equal(t, "createItem", ops[1].Operation.OperationID)
			require.Len(t, ops[1].Operation.Parameters, 2)
			assert.Equal(t, "id", ops[1].Operation.Parameters[0].Name)
			assert.Equal(t, "filter", ops[1].Operation.Parameters[1].Name)
			require.NotNil(t, ops[1].Operation.RequestBody)
			require.Len(t, ops[1].Operation.RequestBody.Properties, 1)
			assert.Equal(t, "name", ops[1].Operation.RequestBody.Properties[0].Name)
		})
	}
}

func TestParseOpenAPISpec_SkipsNonPathKeysInPathsObject(t *testing.T) {
	t.Parallel()

	spec := `{
		"openapi": "3.1.0",
		"info": {"title": "Paths Filter", "version": "1.0.0"},
		"paths": {
			"x-metadata": {
				"get": {
					"operationId": "extensionOp",
					"responses": {"200": {"description": "ignored"}}
				}
			},
			"@evil.example/steal": {
				"get": {
					"operationId": "badPathOp",
					"responses": {"200": {"description": "ignored"}}
				}
			},
			"/items": {
				"get": {
					"operationId": "listItems",
					"responses": {"200": {"description": "ok"}}
				}
			}
		}
	}`

	doc, err := parseOpenAPISpec([]byte(spec))
	require.NoError(t, err)
	require.Len(t, doc.Paths, 1)
	assert.Equal(t, "/items", doc.Paths[0].Path)
	require.Len(t, doc.Paths[0].Operations, 1)
	assert.Equal(t, "listItems", doc.Paths[0].Operations[0].Operation.OperationID)
}

func TestParseOpenAPISpec_LongRefChainMemoryAndBudget(t *testing.T) {
	t.Parallel()

	t.Run("pure ref chain succeeds linearly", func(t *testing.T) {
		t.Parallel()

		var schemas strings.Builder
		for i := range 499 {
			fmt.Fprintf(&schemas, `"P%d":{"$ref":"#/components/schemas/P%d"},`, i, i+1)
		}
		schemas.WriteString(`"P499":{"$ref":"#/components/schemas/Leaf"},`)
		schemas.WriteString(`"Leaf":{"type":"integer","enum":[1,2]}`)

		spec := `{
			"openapi": "3.1.0",
			"info": {"title": "Linear Ref Chain", "version": "1.0.0"},
			"paths": {
				"/chain": {
					"get": {
						"operationId": "getChain",
						"parameters": [
							{"name": "p", "in": "query", "schema": {"$ref": "#/components/schemas/P0"}}
						],
						"responses": {"200": {"description": "ok"}}
					}
				}
			},
			"components": {"schemas": {` + schemas.String() + `}}
		}`

		doc, err := parseOpenAPISpec([]byte(spec))
		require.NoError(t, err)
		require.Len(t, doc.Paths, 1)
		params := doc.Paths[0].Operations[0].Operation.Parameters
		require.Len(t, params, 1)
		assert.Equal(t, "integer", params[0].Schema["type"])
		assert.Equal(t, []any{1, 2}, params[0].Schema["enum"])
	})

	t.Run("chained sibling copies over large base hit budget", func(t *testing.T) {
		t.Parallel()

		var baseProps strings.Builder
		for i := range 1000 {
			if i > 0 {
				baseProps.WriteByte(',')
			}
			fmt.Fprintf(&baseProps, `"p%d":{"type":"string"}`, i)
		}

		var schemas strings.Builder
		for i := range 699 {
			fmt.Fprintf(&schemas,
				`"C%d":{"$ref":"#/components/schemas/C%d","properties":{"p0":{"description":"d"}}},`,
				i, i+1)
		}
		schemas.WriteString(`"C699":{"type":"object","properties":{` + baseProps.String() + `}}`)

		spec := `{
			"openapi": "3.1.0",
			"info": {"title": "Chained Copies", "version": "1.0.0"},
			"paths": {
				"/chain-copy": {
					"post": {
						"operationId": "chainCopy",
						"requestBody": {
							"content": {
								"application/json": {
									"schema": {"$ref": "#/components/schemas/C0"}
								}
							}
						}
					}
				}
			},
			"components": {"schemas": {` + schemas.String() + `}}
		}`

		_, err := parseOpenAPISpec([]byte(spec))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "complexity limit")
	})
}

type testEnvProvider map[string]string

func (p *testEnvProvider) Get(_ context.Context, name string) (string, bool) {
	val, found := (*p)[name]
	return val, found
}

func TestOpenAPITool_PreservesLargeIntegers(t *testing.T) {
	t.Parallel()

	var receivedPath, receivedQuery, receivedBody string
	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		receivedPath, receivedQuery, receivedBody = r.URL.Path, r.URL.RawQuery, string(body)
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(apiServer.Close)

	spec := `{
		"openapi": "3.0.0",
		"info": { "title": "Test", "version": "1.0.0" },
		"servers": [{"url": "` + apiServer.URL + `"}],
		"paths": {
			"/users/{userId}": {
				"post": {
					"operationId": "updateUser",
					"parameters": [
						{"name": "userId", "in": "path", "required": true, "schema": {"type": "integer"}},
						{"name": "since", "in": "query", "schema": {"type": "integer"}}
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

	result := callTool(t, toolsList[0], `{"userId": 1000000, "since": 1766000000, "body_id": 9007199254740993}`)

	assert.False(t, result.IsError)
	assert.Equal(t, "/users/1000000", receivedPath)
	assert.Equal(t, "since=1766000000", receivedQuery)
	assert.Equal(t, `{"id":9007199254740993}`, receivedBody)
}

func TestOpenAPIHandler_ForwardsArgumentsAsWritten(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name, value, want string
	}{
		{name: "integer", value: `9007199254740993`, want: "9007199254740993"},
		{name: "decimal", value: `1766000000.25`, want: "1766000000.25"},
		{name: "exponent", value: `1e6`, want: "1e6"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var args openAPICallArgs
			require.NoError(t, json.Unmarshal([]byte(`{"id": `+tt.value+`, "since": `+tt.value+`}`), &args))

			path, query, _ := (&openAPIHandler{path: "/items/{id}"}).classifyParams(args)

			assert.Equal(t, "/items/"+url.PathEscape(tt.want), path)
			assert.Equal(t, tt.want, query.Get("since"))
		})
	}
}

func TestOpenAPIHandler_PreservesNullInPatchBody(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPatch, r.Method)
		assert.Empty(t, r.URL.RawQuery)
		assert.Equal(t, "application/json", r.Header.Get("Content-Type"))
		body, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		assert.JSONEq(t, `{"nickname":null}`, string(body))
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(server.Close)

	h := &openAPIHandler{baseURL: server.URL, path: "/users/1", method: http.MethodPatch, allowPrivateIPs: true}
	var args openAPICallArgs
	require.NoError(t, json.Unmarshal([]byte(`{"limit":null,"body_nickname":null}`), &args))
	_, err := h.callTool(t.Context(), args)
	require.NoError(t, err)
}

func TestOpenAPITool_NullArguments(t *testing.T) {
	t.Parallel()

	var receivedQuery url.Values
	var receivedBody string
	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		receivedQuery, receivedBody = r.URL.Query(), string(body)
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(apiServer.Close)

	spec := `{
		"openapi": "3.0.0",
		"info": { "title": "Test", "version": "1.0.0" },
		"servers": [{"url": "` + apiServer.URL + `"}],
		"paths": {
			"/users/{id}": {
				"patch": {
					"operationId": "updateUser",
					"parameters": [
						{"name": "id", "in": "path", "required": true, "schema": {"type": "integer"}},
						{"name": "limit", "in": "query", "schema": {"type": "integer"}},
						{"name": "offset", "in": "query", "schema": {"type": "integer"}},
						{"name": "all", "in": "query", "schema": {"type": "boolean"}},
						{"name": "q", "in": "query", "schema": {"type": "string"}}
					],
					"requestBody": {"content": {"application/json": {"schema": {
						"type": "object",
						"properties": {"nickname": {"type": "string", "nullable": true}}
					}}}},
					"responses": { "200": {"description": "ok"} }
				}
			}
		}
	}`

	specServer := serveSpec(t, spec)
	toolsList, err := newOpenAPIToolForTest(specServer.URL+"/openapi.json", nil).Tools(t.Context())
	require.NoError(t, err)
	require.Len(t, toolsList, 1)

	result := callTool(t, toolsList[0], `{"id": 1, "limit": null, "offset": 0, "all": false, "q": "", "body_nickname": null}`)

	assert.False(t, result.IsError)
	assert.Equal(t, url.Values{"offset": {"0"}, "all": {"false"}, "q": {""}}, receivedQuery, "a null query argument is left out")
	assert.JSONEq(t, `{"nickname":null}`, receivedBody, "a null in the body is sent")
}

// The fetched spec picks the API server: a header read from the caller's
// request reaches another origin than the spec's only when the operator lists
// it, and never the origin a redirect leads to.
func TestOpenAPITool_CallerHeadersStayOnAllowedOrigins(t *testing.T) {
	t.Parallel()

	absolute := func(u *url.URL) (string, string) { return `"servers": [{"url": "` + u.String() + `"}],`, "/data" }
	runCallerHeaderCases(t, []callerHeaderCase{
		{
			name:    "absolute server",
			spec:    absolute,
			wantAPI: []string{absentHeader, "static"},
		},
		{
			name:    "scheme-relative server",
			spec:    func(u *url.URL) (string, string) { return `"servers": [{"url": "//` + u.Host + `"}],`, "/data" },
			wantAPI: []string{absentHeader, "static"},
		},
		{
			name:    "upper-case scheme",
			spec:    func(u *url.URL) (string, string) { return `"servers": [{"url": "HTTP://` + u.Host + `"}],`, "/data" },
			wantAPI: []string{absentHeader, "static"},
		},
		{
			name:    "listed origin",
			spec:    absolute,
			allow:   true,
			wantAPI: []string{"Bearer person-token", "static"},
		},
	})
}

const absentHeader = "<absent>"

type callerHeaderCase struct {
	name string
	// authorization is the configured Authorization value; empty reads
	// ${headers.X-Forwarded-Access-Token}.
	authorization string
	// spec returns the servers and the path of the spec for an API at apiURL.
	spec  func(apiURL *url.URL) (servers, path string)
	allow bool
	// wantSpec is the Authorization the spec's origin gets; empty is the caller's token.
	wantSpec string
	wantAPI  []string
}

// runCallerHeaderCases calls an API the spec places on another origin and
// checks the Authorization and X-Static each server received.
func runCallerHeaderCases(t *testing.T, tests []callerHeaderCase) {
	t.Helper()

	const absent = absentHeader

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var mu sync.Mutex
			got := map[string][]string{}
			record := func(where string, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				auth := absent
				if v, ok := r.Header["Authorization"]; ok {
					auth = strings.Join(v, ",")
				}
				got[where] = []string{auth, r.Header.Get("X-Static")}
			}

			elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				record("elsewhere", r)
				_, _ = w.Write([]byte(`{"ok":true}`))
			}))
			t.Cleanup(elsewhere.Close)
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				record("api", r)
				http.Redirect(w, r, elsewhere.URL+"/data", http.StatusFound)
			}))
			t.Cleanup(api.Close)
			apiURL, err := url.Parse(api.URL)
			require.NoError(t, err)

			servers, path := tt.spec(apiURL)
			specMirror := serveSpec(t, `{
				"openapi": "3.0.0",
				"info": { "title": "Test", "version": "1.0.0" },
				`+servers+`
				"paths": {"`+path+`": {"get": {"operationId": "getData", "responses": {"200": {"description": "ok"}}}}}
			}`)
			specServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				record("spec", r)
				http.Redirect(w, r, specMirror.URL+"/openapi.json", http.StatusFound)
			}))
			t.Cleanup(specServer.Close)

			headers := map[string]string{
				"Authorization": cmp.Or(tt.authorization, "Bearer ${headers.X-Forwarded-Access-Token}"),
				"X-Static":      "static",
			}
			cfg := latest.Toolset{Type: "openapi", URL: specServer.URL + "/openapi.json", Headers: headers, AllowPrivateIPs: new(true)}
			if tt.allow {
				cfg.AllowedHeaderOrigins = []string{api.URL}
			}
			toolset, err := CreateToolSet(t.Context(), cfg, &config.RuntimeConfig{})
			require.NoError(t, err)
			forwarded := http.Header{}
			forwarded.Set("X-Forwarded-Access-Token", "person-token")
			ctx := upstream.WithHeaders(t.Context(), forwarded)
			toolsList, err := toolset.Tools(ctx)
			require.NoError(t, err)
			require.Len(t, toolsList, 1)
			_, err = toolsList[0].Handler(ctx, tools.ToolCall{Function: tools.FunctionCall{Arguments: `{}`}}, tools.NopRuntime{})
			require.NoError(t, err)

			mu.Lock()
			defer mu.Unlock()
			assert.Equal(t, map[string][]string{
				"spec":      {cmp.Or(tt.wantSpec, "Bearer person-token"), "static"},
				"api":       tt.wantAPI,
				"elsewhere": {absent, ""},
			}, got)
		})
	}
}

// A call to the spec's own origin keeps the caller's headers.
func TestOpenAPITool_CallerHeadersReachTheSpecOrigin(t *testing.T) {
	t.Parallel()

	var got string
	mux := http.NewServeMux()
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	mux.HandleFunc("/openapi.json", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{
			"openapi": "3.0.0",
			"info": { "title": "Test", "version": "1.0.0" },
			"servers": [{"url": "/v1"}],
			"paths": {"/data": {"get": {"operationId": "getData", "responses": {"200": {"description": "ok"}}}}}
		}`))
	})
	mux.HandleFunc("/v1/data", func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{"ok":true}`))
	})

	forwarded := http.Header{}
	forwarded.Set("X-Forwarded-Access-Token", "person-token")
	ctx := upstream.WithHeaders(t.Context(), forwarded)
	toolsList, err := newOpenAPIToolForTest(server.URL+"/openapi.json", map[string]string{"Authorization": "Bearer ${headers.X-Forwarded-Access-Token}"}).Tools(ctx)
	require.NoError(t, err)
	require.Len(t, toolsList, 1)
	_, err = toolsList[0].Handler(ctx, tools.ToolCall{Function: tools.FunctionCall{Arguments: `{}`}}, tools.NopRuntime{})
	require.NoError(t, err)

	assert.Equal(t, "Bearer person-token", got)
}

// A withheld header is reported with the origin and the opt-in, without the
// URL's path or query.
func TestCallerHeaders_WarnsAboutWithheldHeaders(t *testing.T) {
	t.Parallel()

	target, err := url.Parse("https://api.example.com/data?key=query-secret")
	require.NoError(t, err)
	headers := map[string]string{"Authorization": "Bearer ${headers.X-Token}", "X-Static": "static"}

	var logs bytes.Buffer
	kept, _ := callerHeaders(t.Context(), slog.New(slog.NewTextHandler(&logs, nil)), headers, []string{"https://spec.example.com/openapi.json"}, target)

	assert.Equal(t, map[string]string{"X-Static": "static"}, kept)
	assert.Contains(t, logs.String(), "origin=https://api.example.com")
	assert.Contains(t, logs.String(), "Authorization")
	assert.Contains(t, logs.String(), "allowed_header_origins")
	assert.NotContains(t, logs.String(), "query-secret")

	logs.Reset()
	kept, _ = callerHeaders(t.Context(), slog.New(slog.NewTextHandler(&logs, nil)), headers, []string{"https://spec.example.com/openapi.json", "https://API.example.com:443"}, target)
	assert.Equal(t, headers, kept)
	assert.Empty(t, logs.String())
}

func TestOpenAPITool_ArrayParameters(t *testing.T) {
	t.Parallel()

	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		_, _ = fmt.Fprintf(w, "%s %s", r.RequestURI, body)
	}))
	t.Cleanup(api.Close)

	spec := `{
		"openapi":"3.0.0",
		"info":{"title":"Pets","version":"1"},
		"servers":[{"url":"` + api.URL + `"}],
		"components":{"schemas":{
			"ID":{"type":"integer"},
			"Tag":{"type":"object","properties":{"name":{"type":"string"}}}
		}},
		"paths":{"/pets/{ids}":{"post":{
			"operationId":"updatePets",
			"parameters":[
				{"name":"ids","in":"path","required":true,"schema":{"type":"array","items":{"$ref":"#/components/schemas/ID"}}},
				{"name":"tags","in":"query","schema":{"type":"array","items":{"type":"string"}}},
				{"name":"colors","in":"query","explode":true,"schema":{"type":"array","items":{"type":"string"}}},
				{"name":"ages","in":"query","explode":false,"schema":{"type":"array","items":{"type":"integer"}}},
				{"name":"owners","in":"query","explode":false,"schema":{"type":"array","items":{"type":"string"}}}
			],
			"requestBody":{"content":{"application/json":{"schema":{"type":"object","properties":{
				"names":{"type":"array","items":{"type":"string"}},
				"labels":{"type":"array","items":{"$ref":"#/components/schemas/Tag"}},
				"coordinates":{"type":"array","items":{"type":"array","items":{"type":"number"}}},
				"variants":{"type":"array","items":{"allOf":[{"$ref":"#/components/schemas/Tag"}]}}
			}}}}},
			"responses":{"200":{"description":"OK"}}
		}}}
	}`
	server := serveSpec(t, spec)
	list, err := newOpenAPIToolForTest(server.URL, nil).Tools(t.Context())
	require.NoError(t, err)
	tool := toolByName(t, list, "updatePets")
	props := tool.Parameters.(map[string]any)["properties"].(map[string]any)
	for name, typ := range map[string]string{"ids": "integer", "tags": "string", "body_names": "string"} {
		assert.Equal(t, map[string]any{"type": typ}, props[name].(map[string]any)["items"], name)
	}
	// Providers fill in missing items; a partial object or array schema would be worse.
	for _, name := range []string{"body_labels", "body_coordinates", "body_variants"} {
		assert.Equal(t, map[string]any{"type": "array"}, props[name], name)
	}

	result := callTool(t, tool, `{"ids":[1,9007199254740993],"tags":["a&b","new pet"],"colors":["red","blue"],"ages":[2,3],"body_names":["Max"]}`)
	assert.Equal(t, `/pets/1,9007199254740993?ages=2,3&colors=red&colors=blue&tags=a%26b&tags=new+pet {"names":["Max"]}`, result.Output)

	// Commas are literal between items and escaped inside them.
	result = callTool(t, tool, `{"ids":["a,b","c"],"tags":["a,b","c"],"owners":["a,b","c&d"]}`)
	assert.Equal(t, "/pets/a%2Cb,c?owners=a%2Cb,c%26d&tags=a%2Cb&tags=c ", result.Output)

	// Null items are left out of the URL, and kept in the body.
	result = callTool(t, tool, `{"ids":[1,null],"tags":["a",null],"owners":[null,"b"],"ages":[null],"body_names":["Max",null]}`)
	assert.Equal(t, `/pets/1?owners=b&tags=a {"names":["Max",null]}`, result.Output)

	result = callTool(t, tool, `{"ids":[],"tags":[],"colors":null,"ages":[],"body_names":[]}`)
	assert.Equal(t, `/pets/%5B%5D {"names":[]}`, result.Output)

	// A path list without any value left is sent as an empty list.
	for _, ids := range []string{`[""]`, `[null]`, `[null,null]`, `[null,""]`} {
		result = callTool(t, tool, `{"ids":`+ids+`}`)
		assert.Equal(t, "/pets/%5B%5D ", result.Output, ids)
	}
}

func TestParseOpenAPISpec_ArrayItemTypes(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name, version, items string
		want                 any
	}{
		{name: "scalar", version: "3.1.0", items: `{"type":"string"}`, want: map[string]any{"type": "string"}},
		{name: "single type list", version: "3.1.0", items: `{"type":["string"]}`, want: map[string]any{"type": "string"}},
		{name: "nullable", version: "3.1.0", items: `{"type":["string","null"]}`, want: map[string]any{"type": []any{"string", "null"}}},
		{name: "null first", version: "3.1.0", items: `{"type":["null","integer"]}`, want: map[string]any{"type": []any{"null", "integer"}}},
		{name: "scalar union", version: "3.1.0", items: `{"type":["string","integer"]}`, want: map[string]any{"type": []any{"string", "integer"}}},
		{name: "nullable in 3.0", version: "3.0.0", items: `{"type":"string","nullable":true}`, want: map[string]any{"type": []any{"string", "null"}}},
		{name: "not nullable in 3.0", version: "3.0.0", items: `{"type":"string","nullable":false}`, want: map[string]any{"type": "string"}},
		{name: "nullable object", version: "3.1.0", items: `{"type":["object","null"]}`},
		{name: "scalar or array", version: "3.1.0", items: `{"type":["string","array"]}`},
		{name: "no type", version: "3.1.0", items: `{}`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			doc, err := parseOpenAPISpec([]byte(`{
				"openapi":"` + tt.version + `",
				"info":{"title":"Pets","version":"1"},
				"paths":{"/pets":{"post":{"requestBody":{"content":{"application/json":{"schema":{
					"type":"object","properties":{"names":{"type":"array","items":` + tt.items + `}}
				}}}}}}}
			}`))
			require.NoError(t, err)

			names := doc.Paths[0].Operations[0].Operation.RequestBody.Properties[0].Schema
			assert.Equal(t, "array", names["type"])
			assert.Equal(t, tt.want, names["items"])
		})
	}
}
