package chatserver

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/config"
	"github.com/docker/docker-agent/pkg/environment"
	"github.com/docker/docker-agent/pkg/modelsdev"
)

func TestRun_AgentRouting(t *testing.T) {
	t.Parallel()
	// The response's model field echoes the caller's choice. Return the actual
	// upstream model as content so we can tell which agent ran.
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model string `json:"model"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintf(w, `data: {"choices":[{"index":0,"delta":{"content":%q}}]}

data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}

data: [DONE]

`, req.Model)
	}))
	defer provider.Close()

	filename := filepath.Join(t.TempDir(), "team.yaml")
	yaml := fmt.Sprintf(`agents:
  root: {model: primary, instruction: Answer as root.}
  analyst: {model: secondary, instruction: Answer as analyst.}
models:
  primary: {provider: private, model: gpt-4o}
  secondary: {provider: private, model: gpt-4o-mini}
providers:
  private: {base_url: "%s/v1", token_key: CHAT_TEST_TOKEN, api_type: openai_chatcompletions}
`, provider.URL)
	require.NoError(t, os.WriteFile(filename, []byte(yaml), 0o600))

	for _, tc := range []struct {
		name, pin string
		exposed   []string
		fallback  string
	}{
		{"all", "", []string{"root", "analyst"}, "gpt-4o"},
		{"pinned", "analyst", []string{"analyst"}, "gpt-4o-mini"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			var lc net.ListenConfig
			ln, err := lc.Listen(ctx, "tcp", "127.0.0.1:0")
			require.NoError(t, err)
			cfg := &config.RuntimeConfig{
				Config:                 config.Config{WorkingDir: t.TempDir()},
				EnvProviderOverride:    environment.NewMapEnvProvider(map[string]string{"CHAT_TEST_TOKEN": "fixture"}),
				ModelsDevStoreOverride: modelsdev.NewDatabaseStore(&modelsdev.Database{}),
			}
			done := make(chan error, 1)
			go func() {
				defer ln.Close()
				done <- Run(ctx, filename, Options{AgentName: tc.pin, RunConfig: cfg}, ln)
			}()
			defer func() {
				cancel()
				assert.NoError(t, waitForChat(t, done))
			}()

			client := openai.NewClient(option.WithBaseURL("http://"+ln.Addr().String()+"/v1"), option.WithAPIKey("fixture"), option.WithMaxRetries(0))
			page, err := client.Models.List(ctx)
			require.NoError(t, err)
			var ids []string
			for _, model := range page.Data {
				ids = append(ids, model.ID)
			}
			assert.ElementsMatch(t, tc.exposed, ids)
			for model, want := range map[string]string{"root": tc.fallback, "analyst": "gpt-4o-mini", "unknown": tc.fallback} {
				resp, err := client.Chat.Completions.New(ctx, openai.ChatCompletionNewParams{
					Model: model, Messages: []openai.ChatCompletionMessageParamUnion{openai.UserMessage("hello")},
				})
				require.NoError(t, err)
				require.Len(t, resp.Choices, 1)
				assert.Equal(t, want, resp.Choices[0].Message.Content, "request for %q", model)
			}
		})
	}
}

func TestRun_LoopbackHostGuard(t *testing.T) {
	t.Parallel()

	filename := filepath.Join(t.TempDir(), "team.yaml")
	yaml := `agents:
  root: {model: primary, instruction: Answer as root.}
models:
  primary: {provider: private, model: gpt-4o}
providers:
  private: {base_url: "http://127.0.0.1:1/v1", token_key: CHAT_TEST_TOKEN, api_type: openai_chatcompletions}
`
	require.NoError(t, os.WriteFile(filename, []byte(yaml), 0o600))

	for _, tc := range []struct {
		name       string
		listenAddr string
		apiKey     string
		wantRebind int
	}{
		{name: "loopback_unauthenticated", listenAddr: "127.0.0.1:0", wantRebind: http.StatusForbidden},
		{name: "loopback_authenticated", listenAddr: "127.0.0.1:0", apiKey: "secret", wantRebind: http.StatusOK},
		{name: "non_loopback_unauthenticated", listenAddr: "0.0.0.0:0", wantRebind: http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()

			var lc net.ListenConfig
			ln, err := lc.Listen(ctx, "tcp4", tc.listenAddr)
			require.NoError(t, err)

			cfg := &config.RuntimeConfig{
				Config:                 config.Config{WorkingDir: t.TempDir()},
				EnvProviderOverride:    environment.NewMapEnvProvider(map[string]string{"CHAT_TEST_TOKEN": "fixture"}),
				ModelsDevStoreOverride: modelsdev.NewDatabaseStore(&modelsdev.Database{}),
			}
			done := make(chan error, 1)
			go func() {
				defer ln.Close()
				done <- Run(ctx, filename, Options{APIKey: tc.apiKey, RunConfig: cfg}, ln)
			}()
			t.Cleanup(func() {
				cancel()
				assert.NoError(t, waitForChat(t, done))
			})

			modelsURL := fmt.Sprintf("http://127.0.0.1:%d/v1/models", ln.Addr().(*net.TCPAddr).Port)
			client := &http.Client{}
			doReq := func(host string) int {
				t.Helper()
				req, reqErr := http.NewRequestWithContext(ctx, http.MethodGet, modelsURL, http.NoBody)
				require.NoError(t, reqErr)
				req.Host = host
				if tc.apiKey != "" {
					req.Header.Set("Authorization", "Bearer "+tc.apiKey)
				}
				resp, doErr := client.Do(req)
				require.NoError(t, doErr)
				defer resp.Body.Close()
				return resp.StatusCode
			}

			assert.Equal(t, http.StatusOK, doReq("localhost:8083"))
			assert.Equal(t, tc.wantRebind, doReq("rebind.attacker.example:8083"))
		})
	}
}
