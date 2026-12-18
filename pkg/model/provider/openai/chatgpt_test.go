package openai

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/chatgpt"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/environment"
	"github.com/docker/docker-agent/pkg/model/provider/catalog"
	"github.com/docker/docker-agent/pkg/model/provider/options"
	"github.com/docker/docker-agent/pkg/modelsdev"
	"github.com/docker/docker-agent/pkg/tools"
)

// chatgptTestToken builds an unsigned JWT carrying the ChatGPT account claim,
// the shape the middleware parses the account id from.
func chatgptTestToken(t *testing.T, accountID string) string {
	t.Helper()
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`))
	payload, err := json.Marshal(map[string]any{
		"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": accountID},
	})
	require.NoError(t, err)
	return header + "." + base64.RawURLEncoding.EncodeToString(payload) + ".sig"
}

// capturedRequest records what the fake Codex backend received.
type capturedRequest struct {
	path   string
	header http.Header
	body   map[string]any
}

func startFakeCodexBackend(t *testing.T) (*httptest.Server, func() capturedRequest) {
	t.Helper()
	var mu sync.Mutex
	var captured capturedRequest

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		captured = capturedRequest{path: r.URL.Path, header: r.Header.Clone(), body: body}
		mu.Unlock()
		writeResponsesSSEResponse(w)
	}))
	t.Cleanup(server.Close)

	return server, func() capturedRequest {
		mu.Lock()
		defer mu.Unlock()
		return captured
	}
}

func drainChatStream(t *testing.T, client *Client, messages []chat.Message) {
	t.Helper()
	stream, err := client.CreateChatCompletionStream(t.Context(), messages, nil)
	require.NoError(t, err)
	defer stream.Close()
	for {
		if _, err := stream.Recv(); err != nil {
			break
		}
	}
}

func TestChatGPTRequestShapeAndHeaders(t *testing.T) {
	server, captured := startFakeCodexBackend(t)

	token := chatgptTestToken(t, "acc_123")
	temperature := 0.5
	maxTokens := int64(32000)
	cfg := &latest.ModelConfig{
		Provider:    "chatgpt",
		Model:       "gpt-5.2",
		BaseURL:     server.URL,
		TokenKey:    chatgpt.TokenEnvVar,
		Temperature: &temperature,
		MaxTokens:   &maxTokens,
	}
	env := environment.NewMapEnvProvider(map[string]string{chatgpt.TokenEnvVar: token})

	client, err := NewClient(t.Context(), cfg, env)
	require.NoError(t, err)

	drainChatStream(t, client, []chat.Message{
		{Role: chat.MessageRoleSystem, Content: "You are a pirate."},
		{Role: chat.MessageRoleSystem, Content: "Answer briefly."},
		{Role: chat.MessageRoleUser, Content: "hi"},
	})

	got := captured()
	assert.Equal(t, "/responses", got.path, "the Codex backend only serves the Responses API")

	assert.Equal(t, "Bearer "+token, got.header.Get("Authorization"))
	assert.Equal(t, "acc_123", got.header.Get("chatgpt-account-id"))
	assert.Equal(t, "responses=experimental", got.header.Get("OpenAI-Beta"))
	assert.Equal(t, chatgpt.Originator, got.header.Get("originator"))
	assert.NotEmpty(t, got.header.Get("session_id"))

	assert.Equal(t, false, got.body["store"], "the backend requires store=false")
	assert.Equal(t, "You are a pirate.\n\nAnswer briefly.", got.body["instructions"], "system messages move into instructions")
	assert.NotContains(t, got.body, "temperature", "sampling params are dropped")
	assert.NotContains(t, got.body, "max_output_tokens", "output caps are dropped")

	input, ok := got.body["input"].([]any)
	require.True(t, ok)
	require.NotEmpty(t, input)
	for _, item := range input {
		msg, ok := item.(map[string]any)
		require.True(t, ok)
		assert.NotEqual(t, "system", msg["role"], "no system message remains in the input")
	}
}

func TestChatGPTIgnoresExplicitChatCompletionsAPIType(t *testing.T) {
	server, captured := startFakeCodexBackend(t)

	cfg := &latest.ModelConfig{
		Provider: "chatgpt",
		Model:    "gpt-5.2",
		BaseURL:  server.URL,
		TokenKey: chatgpt.TokenEnvVar,
		ProviderOpts: map[string]any{
			"api_type": "openai_chatcompletions",
		},
	}
	env := environment.NewMapEnvProvider(map[string]string{
		chatgpt.TokenEnvVar: chatgptTestToken(t, "acc_1"),
	})

	client, err := NewClient(t.Context(), cfg, env)
	require.NoError(t, err)

	drainChatStream(t, client, []chat.Message{{Role: chat.MessageRoleUser, Content: "hi"}})

	assert.Equal(t, "/responses", captured().path)
}

func TestChatGPTDefaultInstructionsWhenNoSystemMessage(t *testing.T) {
	server, captured := startFakeCodexBackend(t)

	cfg := &latest.ModelConfig{
		Provider: "chatgpt",
		Model:    "gpt-5.2",
		BaseURL:  server.URL,
		TokenKey: chatgpt.TokenEnvVar,
	}
	env := environment.NewMapEnvProvider(map[string]string{
		chatgpt.TokenEnvVar: chatgptTestToken(t, "acc_1"),
	})

	client, err := NewClient(t.Context(), cfg, env)
	require.NoError(t, err)

	drainChatStream(t, client, []chat.Message{{Role: chat.MessageRoleUser, Content: "hi"}})

	assert.Equal(t, chatgptDefaultInstructions, captured().body["instructions"])
}

func TestChatGPTKeepsToolCallItemsInInput(t *testing.T) {
	server, captured := startFakeCodexBackend(t)

	cfg := &latest.ModelConfig{
		Provider: "chatgpt",
		Model:    "gpt-5.2",
		BaseURL:  server.URL,
		TokenKey: chatgpt.TokenEnvVar,
	}
	env := environment.NewMapEnvProvider(map[string]string{
		chatgpt.TokenEnvVar: chatgptTestToken(t, "acc_1"),
	})

	client, err := NewClient(t.Context(), cfg, env)
	require.NoError(t, err)

	// A full agent turn: system + user + assistant tool call + tool result.
	drainChatStream(t, client, []chat.Message{
		{Role: chat.MessageRoleSystem, Content: "You are an agent."},
		{Role: chat.MessageRoleUser, Content: "list files"},
		{Role: chat.MessageRoleAssistant, ToolCalls: []tools.ToolCall{{
			ID:   "call_1",
			Type: "function",
			Function: tools.FunctionCall{
				Name:      "shell",
				Arguments: `{"cmd":"ls"}`,
			},
		}}},
		{Role: chat.MessageRoleTool, ToolCallID: "call_1", Content: "README.md"},
	})

	got := captured()
	assert.Equal(t, "You are an agent.", got.body["instructions"])

	input, ok := got.body["input"].([]any)
	require.True(t, ok)

	var types []string
	for _, item := range input {
		msg, ok := item.(map[string]any)
		require.True(t, ok)
		if typ, _ := msg["type"].(string); typ != "" {
			types = append(types, typ)
		}
		assert.NotEqual(t, "system", msg["role"], "no system message remains in the input")
	}
	// The tool-call exchange must survive the instructions extraction: the
	// backend rejects an orphaned function_call/function_call_output pair.
	assert.Contains(t, types, "function_call")
	assert.Contains(t, types, "function_call_output")
}

func TestChatGPTNotSignedInFailsFastWithGuidance(t *testing.T) {
	cfg := &latest.ModelConfig{
		Provider: "chatgpt",
		Model:    "gpt-5.2",
	}

	_, err := NewClient(t.Context(), cfg, environment.NewNoEnvProvider())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "docker agent setup")
	assert.Contains(t, err.Error(), chatgpt.TokenEnvVar)
}

func TestDeferredChatGPTAuthSuggestsInteractiveLogin(t *testing.T) {
	cfg := &latest.ModelConfig{Provider: chatgpt.ProviderName, Model: "gpt-5.2"}
	client, err := NewClient(t.Context(), cfg, environment.NewNoEnvProvider(), options.WithDeferredChatGPTAuth())
	require.NoError(t, err)
	_, err = client.chatgptAuth.tokenSource(t.Context())
	require.ErrorContains(t, err, "/login")
	assert.ErrorContains(t, err, "docker agent setup")
}

func TestChatGPTCustomEndpointRequiresExplicitCredentials(t *testing.T) {
	path := filepath.Join(t.TempDir(), "chatgpt-auth.json")
	require.NoError(t, os.WriteFile(path, []byte(`{"access_token":"stored-login"}`), 0o600))
	t.Cleanup(chatgpt.SetCredentialsPathForTests(path))
	server, captured := startFakeCodexBackend(t)
	t.Setenv("OPENAI_BASE_URL", server.URL)

	explicit := map[string]string{}
	env := environment.NewChain(environment.NewMapEnvProvider(explicit), environment.NewChatGPTLoginProvider())
	cfg := &latest.ModelConfig{Provider: chatgpt.ProviderName, Model: "gpt-5.2", BaseURL: server.URL}
	for _, source := range []environment.Provider{environment.NewNoEnvProvider(), env} {
		_, err := NewClient(t.Context(), cfg, source)
		require.ErrorContains(t, err, chatgpt.TokenEnvVar)
		_, err = NewClient(t.Context(), cfg, source, options.WithDeferredChatGPTAuth())
		require.ErrorContains(t, err, chatgpt.TokenEnvVar)
	}

	cfg.BaseURL = "" // OPENAI_BASE_URL must use the same policy.
	cfg.TokenKey = chatgpt.TokenEnvVar
	_, err := NewClient(t.Context(), cfg, env)
	require.ErrorContains(t, err, chatgpt.TokenEnvVar)
	explicit[chatgpt.TokenEnvVar] = "explicit-token"
	client, err := NewClient(t.Context(), cfg, env, options.WithDeferredChatGPTAuth())
	require.NoError(t, err)
	defer client.Close()
	drainChatStream(t, client, []chat.Message{{Role: chat.MessageRoleUser, Content: "hi"}})
	assert.Equal(t, "Bearer explicit-token", captured().header.Get("Authorization"))
	h, err := client.buildWSHeaderFn()(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "Bearer explicit-token", h.Get("Authorization"))

	delete(explicit, chatgpt.TokenEnvVar)
	_, err = client.buildWSHeaderFn()(t.Context())
	require.ErrorContains(t, err, chatgpt.TokenEnvVar)
	stream, err := client.CreateChatCompletionStream(t.Context(), []chat.Message{{Role: chat.MessageRoleUser, Content: "again"}}, nil)
	if err == nil {
		defer stream.Close()
		_, err = stream.Recv()
	}
	require.ErrorContains(t, err, chatgpt.TokenEnvVar)
	assert.Equal(t, "Bearer explicit-token", captured().header.Get("Authorization"))
}

func TestChatGPTFallsBackToStoredLogin(t *testing.T) {
	token := chatgptTestToken(t, "acc_stored")
	path := filepath.Join(t.TempDir(), "chatgpt-auth.json")
	creds := fmt.Sprintf(`{"access_token":%q,"expires_at":%q}`, token, time.Now().Add(time.Hour).Format(time.RFC3339))
	require.NoError(t, os.WriteFile(path, []byte(creds), 0o600))
	restore := chatgpt.SetCredentialsPathForTests(path)
	defer restore()

	server, captured := startFakeCodexBackend(t)

	cfg := &latest.ModelConfig{
		Provider: "chatgpt",
		Model:    "gpt-5.2",
		BaseURL:  catalog.Lookup(chatgpt.ProviderName).BaseURL,
	}

	// The env provider knows nothing about the token: the client falls back
	// to the stored login (embedders without the chatgpt-login source).
	redirect, _ := redirectTo(t, server.URL)
	client, err := NewClient(t.Context(), cfg, environment.NewNoEnvProvider(), redirect)
	require.NoError(t, err)

	drainChatStream(t, client, []chat.Message{{Role: chat.MessageRoleUser, Content: "hi"}})

	got := captured()
	assert.Equal(t, "Bearer "+token, got.header.Get("Authorization"))
	assert.Equal(t, "acc_stored", got.header.Get("chatgpt-account-id"))
}

func TestChatGPTImageInputFromOpenAICatalog(t *testing.T) {
	t.Parallel()

	store := modelsdev.NewDatabaseStore(&modelsdev.Database{Providers: map[string]modelsdev.Provider{
		"openai": {Models: map[string]modelsdev.Model{
			"gpt-6.1-sol": {Modalities: modelsdev.Modalities{Input: []string{"text", "image", "pdf", "audio", "video"}}},
		}},
	}})
	for _, tc := range []struct {
		name      string
		override  *latest.CapabilitiesConfig
		wantImage bool
	}{
		{name: "no override", wantImage: true},
		{name: "explicit image true", override: &latest.CapabilitiesConfig{Image: true}, wantImage: true},
		{name: "explicit image false", override: &latest.CapabilitiesConfig{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			server, captured := startFakeCodexBackend(t)
			cfg := &latest.ModelConfig{
				Provider: "chatgpt", Model: "gpt-6.1-sol", BaseURL: server.URL,
				TokenKey: chatgpt.TokenEnvVar, Capabilities: tc.override,
			}
			env := environment.NewMapEnvProvider(map[string]string{
				chatgpt.TokenEnvVar: chatgptTestToken(t, "acc_images"),
			})
			client, err := NewClient(t.Context(), cfg, env, options.WithModelsDevStore(store))
			require.NoError(t, err)

			image := chat.MessagePart{Type: chat.MessagePartTypeDocument, Document: &chat.Document{
				Name: "screenshot.png", MimeType: "image/png", Source: chat.DocumentSource{InlineData: []byte{1, 2, 3}},
			}}
			pdf := chat.MessagePart{Type: chat.MessagePartTypeDocument, Document: &chat.Document{
				Name: "report.pdf", MimeType: "application/pdf", Source: chat.DocumentSource{InlineData: []byte("%PDF")},
			}}
			drainChatStream(t, client, []chat.Message{
				{Role: chat.MessageRoleUser, MultiContent: []chat.MessagePart{
					{Type: chat.MessagePartTypeText, Text: "describe this image"}, image, pdf,
				}},
				{Role: chat.MessageRoleAssistant, ToolCalls: []tools.ToolCall{{
					ID: "call_image", Type: "function", Function: tools.FunctionCall{Name: "screenshot", Arguments: `{}`},
				}}},
				{Role: chat.MessageRoleTool, ToolCallID: "call_image", Content: "screenshot captured", MultiContent: []chat.MessagePart{image, pdf}},
			})

			input, ok := captured().body["input"].([]any)
			require.True(t, ok)
			require.Len(t, input, 3)
			user := input[0].(map[string]any)
			assert.Equal(t, "user", user["role"])
			toolCall := input[1].(map[string]any)
			assert.Equal(t, "function_call", toolCall["type"])
			toolOutput := input[2].(map[string]any)
			assert.Equal(t, "function_call_output", toolOutput["type"])
			assert.Equal(t, "call_image", toolOutput["call_id"])
			if tc.wantImage {
				output := toolOutput["output"].([]any)
				require.Len(t, output, 2)
				assert.Equal(t, "screenshot captured", output[0].(map[string]any)["text"])
			} else {
				assert.Equal(t, "screenshot captured", toolOutput["output"])
			}

			var images int
			for _, item := range input {
				msg := item.(map[string]any)
				content, _ := msg["content"].([]any)
				if msg["type"] == "function_call_output" {
					content, _ = msg["output"].([]any)
				}
				for _, part := range content {
					p := part.(map[string]any)
					assert.NotEqual(t, "input_file", p["type"], "OpenAI PDF input must not be inherited")
					if p["type"] == "input_image" {
						assert.Equal(t, "data:image/png;base64,AQID", p["image_url"])
						images++
					}
				}
			}
			if tc.wantImage {
				assert.Equal(t, 2, images, "attachment and tool image must both reach the backend")
				content := toolOutput["output"].([]any)
				require.Len(t, content, 2)
				assert.Equal(t, "input_image", content[1].(map[string]any)["type"])
			} else {
				assert.Zero(t, images)
			}
		})
	}
}

func TestChatGPTReLoginTakesEffectOnNextRequest(t *testing.T) {
	path := filepath.Join(t.TempDir(), "chatgpt-auth.json")
	restore := chatgpt.SetCredentialsPathForTests(path)
	defer restore()

	token1 := chatgptTestToken(t, "acc_first")
	creds1 := fmt.Sprintf(`{"access_token":%q,"expires_at":%q}`, token1, time.Now().Add(time.Hour).Format(time.RFC3339))
	require.NoError(t, os.WriteFile(path, []byte(creds1), 0o600))

	server, captured := startFakeCodexBackend(t)

	cfg := &latest.ModelConfig{
		Provider: "chatgpt",
		Model:    "gpt-5.2",
		BaseURL:  catalog.Lookup(chatgpt.ProviderName).BaseURL,
	}
	env := environment.NewChain(environment.NewChatGPTLoginProvider())
	redirect, _ := redirectTo(t, server.URL)
	client, err := NewClient(t.Context(), cfg, env, redirect, options.WithDeferredChatGPTAuth())
	require.NoError(t, err)

	drainChatStream(t, client, []chat.Message{{Role: chat.MessageRoleUser, Content: "first"}})
	got1 := captured()
	assert.Equal(t, "Bearer "+token1, got1.header.Get("Authorization"))
	assert.Equal(t, "acc_first", got1.header.Get("chatgpt-account-id"))

	// Simulate mid-session /login replacing the stored credentials file.
	token2 := chatgptTestToken(t, "acc_second")
	creds2 := fmt.Sprintf(`{"access_token":%q,"expires_at":%q}`, token2, time.Now().Add(time.Hour).Format(time.RFC3339))
	require.NoError(t, os.WriteFile(path, []byte(creds2), 0o600))

	// Existing client picks up the replacement credentials on the next request.
	drainChatStream(t, client, []chat.Message{{Role: chat.MessageRoleUser, Content: "second"}})
	got2 := captured()
	assert.Equal(t, "Bearer "+token2, got2.header.Get("Authorization"))
	assert.Equal(t, "acc_second", got2.header.Get("chatgpt-account-id"))
}

func TestChatGPTReLoginTakesEffectOverWebSocket(t *testing.T) {
	path := filepath.Join(t.TempDir(), "chatgpt-auth.json")
	restore := chatgpt.SetCredentialsPathForTests(path)
	defer restore()

	token1 := chatgptTestToken(t, "acc_ws_first")
	creds1 := fmt.Sprintf(`{"access_token":%q,"expires_at":%q}`, token1, time.Now().Add(time.Hour).Format(time.RFC3339))
	require.NoError(t, os.WriteFile(path, []byte(creds1), 0o600))

	var (
		mu          sync.Mutex
		dialHeaders []http.Header
		msgCount    int
	)
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/responses", r.URL.Path)
		mu.Lock()
		dialHeaders = append(dialHeaders, r.Header.Clone())
		mu.Unlock()

		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("WebSocket upgrade failed: %v", err)
			return
		}
		defer conn.Close()

		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
			mu.Lock()
			msgCount++
			respID := fmt.Sprintf("resp_ws_%d", msgCount)
			mu.Unlock()
			eventData, _ := json.Marshal(completedEvent(respID))
			if err := conn.WriteMessage(websocket.TextMessage, eventData); err != nil {
				return
			}
		}
	}))
	defer server.Close()

	cfg := &latest.ModelConfig{
		Provider: "chatgpt",
		Model:    "gpt-5.2",
		BaseURL:  catalog.Lookup(chatgpt.ProviderName).BaseURL,
		ProviderOpts: map[string]any{
			"transport": "websocket",
		},
	}
	env := environment.NewChain(environment.NewChatGPTLoginProvider())
	client, err := NewClient(t.Context(), cfg, env)
	require.NoError(t, err)
	defer client.Close()
	client.wsPool.wsURL = httpToWSURL(server.URL)

	// Request 1 opens the WebSocket with account 1's token and ChatGPT Codex headers.
	drainChatStream(t, client, []chat.Message{{Role: chat.MessageRoleUser, Content: "first"}})
	// Request 2 with the same login reuses the pooled WebSocket connection.
	drainChatStream(t, client, []chat.Message{{Role: chat.MessageRoleUser, Content: "second"}})

	// Simulate mid-session /login replacing the stored credentials file.
	token2 := chatgptTestToken(t, "acc_ws_second")
	creds2 := fmt.Sprintf(`{"access_token":%q,"expires_at":%q}`, token2, time.Now().Add(time.Hour).Format(time.RFC3339))
	require.NoError(t, os.WriteFile(path, []byte(creds2), 0o600))

	// Request 3 must invalidate the pooled connection and redial with account 2.
	drainChatStream(t, client, []chat.Message{{Role: chat.MessageRoleUser, Content: "third"}})

	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, 3, msgCount)
	require.Len(t, dialHeaders, 2, "must reuse connection while login is unchanged and redial after re-login")

	assert.Equal(t, "Bearer "+token1, dialHeaders[0].Get("Authorization"))
	assert.Equal(t, "acc_ws_first", dialHeaders[0].Get("chatgpt-account-id"))
	assert.Equal(t, "responses_websockets=2026-02-06", dialHeaders[0].Get("OpenAI-Beta"))
	assert.Equal(t, chatgpt.Originator, dialHeaders[0].Get("originator"))
	assert.NotEmpty(t, dialHeaders[0].Get("session_id"))

	assert.Equal(t, "Bearer "+token2, dialHeaders[1].Get("Authorization"))
	assert.Equal(t, "acc_ws_second", dialHeaders[1].Get("chatgpt-account-id"))
	assert.Equal(t, "responses_websockets=2026-02-06", dialHeaders[1].Get("OpenAI-Beta"))
	assert.Equal(t, chatgpt.Originator, dialHeaders[1].Get("originator"))
	assert.Equal(t, dialHeaders[0].Get("session_id"), dialHeaders[1].Get("session_id"))

	// Explicit provider_opts.http_headers override for OpenAI-Beta still wins on WebSocket.
	overrideCfg := &latest.ModelConfig{
		Provider: "chatgpt",
		Model:    "gpt-5.2",
		BaseURL:  cfg.BaseURL,
		ProviderOpts: map[string]any{
			"transport": "websocket",
			"http_headers": map[string]any{
				"OpenAI-Beta": "custom-ws-beta",
			},
		},
	}
	overrideClient, err := NewClient(t.Context(), overrideCfg, env)
	require.NoError(t, err)
	defer overrideClient.Close()
	h, err := overrideClient.buildWSHeaderFn()(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "custom-ws-beta", h.Get("OpenAI-Beta"))
	assert.Equal(t, "Bearer "+token2, h.Get("Authorization"))
}

func TestDeferredChatGPTAuthNeverUsesStoredLoginForExplicitKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "chatgpt-auth.json")
	require.NoError(t, os.WriteFile(path, []byte(`{"access_token":"stored-login"}`), 0o600))
	t.Cleanup(chatgpt.SetCredentialsPathForTests(path))

	env := environment.NewChain(environment.NewChatGPTLoginProvider())
	cfg := &latest.ModelConfig{
		Provider: "chatgpt",
		Model:    "gpt-5.2",
		BaseURL:  "https://example.invalid",
		TokenKey: "CUSTOM_TOKEN",
	}
	_, err := NewClient(t.Context(), cfg, env, options.WithDeferredChatGPTAuth())
	require.ErrorContains(t, err, "set CUSTOM_TOKEN")
	token, err := chatgptTokenSource(env, cfg.TokenKey, true, false)(t.Context())
	require.ErrorContains(t, err, "set CUSTOM_TOKEN")
	assert.Empty(t, token)

	_, err = NewClient(t.Context(), cfg, env)
	require.ErrorContains(t, err, "set CUSTOM_TOKEN")
	cfg.BaseURL = "https://chatgpt.com/backend-api/codex"
	client, err := NewClient(t.Context(), cfg, env)
	require.NoError(t, err)
	token, err = client.chatgptAuth.tokenSource(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "stored-login", token)

	cfg.TokenKey = chatgpt.TokenEnvVar
	client, err = NewClient(t.Context(), cfg, env)
	require.NoError(t, err)
	token, err = client.chatgptAuth.tokenSource(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "stored-login", token)
}
