package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMain(m *testing.M) {
	if code, handled := maybeRunAgentShim(os.Args[1:]); handled {
		os.Exit(code)
	}
	os.Exit(m.Run())
}

func TestMockOpenAIServer_StreamingAndNonStreaming(t *testing.T) {
	srv, err := startMockOpenAIServer(t.Context(), backendConfig{
		CancelMarker: defaultCancelMarker,
		CancelHold:   5 * time.Second,
		ModelID:      defaultModelID,
	})
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 2*time.Second)
		defer cancel()
		_ = srv.Close(ctx)
	})

	client := &http.Client{Timeout: 5 * time.Second}

	t.Run("GET /v1/models", func(t *testing.T) {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL()+"/v1/models", http.NoBody)
		require.NoError(t, err)

		resp, err := client.Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()

		require.Equal(t, http.StatusOK, resp.StatusCode)
		var payload struct {
			Data []struct {
				ID string `json:"id"`
			} `json:"data"`
		}
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&payload))
		require.Len(t, payload.Data, 1)
		assert.Equal(t, defaultModelID, payload.Data[0].ID)
	})

	t.Run("streaming string content", func(t *testing.T) {
		body := `{"model":"acp-tck-model","stream":true,"messages":[{"role":"user","content":"hello"}]}`
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL()+"/v1/chat/completions", strings.NewReader(body))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")

		resp, err := client.Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()

		require.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Equal(t, "text/event-stream", resp.Header.Get("Content-Type"))

		raw, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		text := string(raw)
		assert.Contains(t, text, defaultReplyText)
		assert.Contains(t, text, `"finish_reason":"stop"`)
		assert.Contains(t, text, "data: [DONE]")
	})

	t.Run("streaming multimodal array content", func(t *testing.T) {
		body := `{"model":"acp-tck-model","stream":true,"messages":[{"role":"user","content":[{"type":"text","text":"hello from part"}]}]}`
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL()+"/v1/chat/completions", strings.NewReader(body))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")

		resp, err := client.Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()

		require.Equal(t, http.StatusOK, resp.StatusCode)
		raw, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		assert.Contains(t, string(raw), defaultReplyText)
	})

	t.Run("non-streaming completion", func(t *testing.T) {
		body := `{"model":"acp-tck-model","stream":false,"messages":[{"role":"user","content":"title please"}]}`
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL()+"/v1/chat/completions", strings.NewReader(body))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")

		resp, err := client.Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()

		require.Equal(t, http.StatusOK, resp.StatusCode)
		var payload struct {
			Choices []struct {
				Message struct {
					Role    string `json:"role"`
					Content string `json:"content"`
				} `json:"message"`
				FinishReason string `json:"finish_reason"`
			} `json:"choices"`
		}
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&payload))
		require.Len(t, payload.Choices, 1)
		assert.Equal(t, "assistant", payload.Choices[0].Message.Role)
		assert.Equal(t, defaultReplyText, payload.Choices[0].Message.Content)
		assert.Equal(t, "stop", payload.Choices[0].FinishReason)
	})
}

func TestMockOpenAIServer_CancellableTurn(t *testing.T) {
	handlerCancelled := make(chan struct{}, 1)
	srv, err := startMockOpenAIServer(t.Context(), backendConfig{
		CancelMarker: defaultCancelMarker,
		CancelHold:   10 * time.Second,
		ModelID:      defaultModelID,
		onCancelReturn: func() {
			select {
			case handlerCancelled <- struct{}{}:
			default:
			}
		},
	})
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 2*time.Second)
		defer cancel()
		require.NoError(t, srv.Close(ctx))
	})

	reqCtx, cancelReq := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancelReq()

	body := `{"model":"acp-tck-model","stream":true,"messages":[{"role":"user","content":"` + defaultCancelPrompt + `"}]}`
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, srv.URL()+"/v1/chat/completions", strings.NewReader(body))
	require.NoError(t, err)

	client := &http.Client{}
	resp, err := client.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()

	reader := bufio.NewReader(resp.Body)
	firstLineCh := make(chan struct {
		line string
		err  error
	}, 1)
	go func() {
		line, rerr := reader.ReadString('\n')
		firstLineCh <- struct {
			line string
			err  error
		}{line: line, err: rerr}
	}()

	select {
	case res := <-firstLineCh:
		require.NoError(t, res.err)
		assert.Contains(t, res.line, defaultCancelChunk)
	case <-time.After(2 * time.Second):
		t.Fatal("initial cancellable SSE chunk did not arrive promptly")
	}

	// Cancel the in-flight request; both the client reader and the server handler
	// must exit promptly rather than waiting for the 10s CancelHold.
	cancelReq()
	readDone := make(chan error, 1)
	go func() {
		_, rerr := io.ReadAll(reader)
		readDone <- rerr
	}()

	select {
	case err := <-readDone:
		require.Error(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("cancelled stream did not terminate promptly on client")
	}

	select {
	case <-handlerCancelled:
	case <-time.After(2 * time.Second):
		t.Fatal("server handler did not observe r.Context().Done() promptly")
	}

	// A follow-up turn whose history still contains the earlier cancelled prompt must complete normally.
	followUp := `{"model":"acp-tck-model","stream":true,"messages":[` +
		`{"role":"user","content":"` + defaultCancelPrompt + `"},` +
		`{"role":"assistant","content":"Streaming cancellable response... "},` +
		`{"role":"user","content":"follow up normal turn"}]}`
	followReq, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL()+"/v1/chat/completions", strings.NewReader(followUp))
	require.NoError(t, err)

	followClient := &http.Client{Timeout: 2 * time.Second}
	followResp, err := followClient.Do(followReq)
	require.NoError(t, err)
	defer followResp.Body.Close()

	raw, err := io.ReadAll(followResp.Body)
	require.NoError(t, err)
	assert.Contains(t, string(raw), defaultReplyText)
	assert.Contains(t, string(raw), "data: [DONE]")
}

func TestSanitizedEnv(t *testing.T) {
	base := []string{
		"PATH=/usr/bin",
		"HTTP_PROXY=http://proxy.internal:8080",
		"https_proxy=http://proxy.internal:8080",
		"ALL_PROXY=socks5://proxy.internal:1080",
		"NO_PROXY=example.com",
		"OPENAI_API_KEY=sk-live",
		"ANTHROPIC_API_KEY=sk-ant",
		"AWS_SECRET_ACCESS_KEY=secret",
		"DOCKER_AGENT_MODELS_GATEWAY=https://gateway.example",
		"OTEL_EXPORTER_OTLP_ENDPOINT=http://otel:4318",
		"DOCKER_CLI_PLUGIN_ORIGINAL_CLI_COMMAND=docker",
		"DOCKER_AGENT_AUTO_UPDATE=1",
		"DOCKER_AGENT_SELF_UPDATE_REEXEC=1",
		"DOCKER_AGENT_SELF_UPDATE_BACKUP=/tmp/backup",
		"GITHUB_TOKEN=ghp_live",
		"GH_TOKEN=gho_live",
		"GH_ENTERPRISE_TOKEN=ghe_live",
		"GITHUB_ENTERPRISE_TOKEN=ghe_live2",
		"PYTEST_ADDOPTS=--collect-only",
		"TMPDIR=/var/tmp",
		"TEMP=/var/tmp",
		"TMP=/var/tmp",
		"HOME=/real/home",
		"KEEP_ME=yes",
	}

	got := sanitizedEnv(base, map[string]string{
		"HOME":                     "/tmp/isolated-home",
		"TMPDIR":                   "/tmp/isolated-tmp",
		"TEMP":                     "/tmp/isolated-tmp",
		"TMP":                      "/tmp/isolated-tmp",
		"DOCKER_AGENT_AUTO_UPDATE": "false",
		"TELEMETRY_ENABLED":        "false",
		defaultAPIKeyEnv:           defaultAPIKeyValue,
		"NO_PROXY":                 "127.0.0.1,localhost",
	})

	envMap := make(map[string]string, len(got))
	for _, entry := range got {
		k, v, ok := strings.Cut(entry, "=")
		require.True(t, ok)
		envMap[k] = v
	}

	assert.Equal(t, "/usr/bin", envMap["PATH"])
	assert.Equal(t, "yes", envMap["KEEP_ME"])
	assert.Equal(t, "/tmp/isolated-home", envMap["HOME"])
	assert.Equal(t, "/tmp/isolated-tmp", envMap["TMPDIR"])
	assert.Equal(t, "/tmp/isolated-tmp", envMap["TEMP"])
	assert.Equal(t, "/tmp/isolated-tmp", envMap["TMP"])
	assert.Equal(t, "false", envMap["DOCKER_AGENT_AUTO_UPDATE"])
	assert.Equal(t, "false", envMap["TELEMETRY_ENABLED"])
	assert.Equal(t, defaultAPIKeyValue, envMap[defaultAPIKeyEnv])
	assert.Equal(t, "127.0.0.1,localhost", envMap["NO_PROXY"])

	for _, forbidden := range []string{
		"HTTP_PROXY",
		"https_proxy",
		"ALL_PROXY",
		"OPENAI_API_KEY",
		"ANTHROPIC_API_KEY",
		"AWS_SECRET_ACCESS_KEY",
		"DOCKER_AGENT_MODELS_GATEWAY",
		"OTEL_EXPORTER_OTLP_ENDPOINT",
		"DOCKER_CLI_PLUGIN_ORIGINAL_CLI_COMMAND",
		"DOCKER_AGENT_SELF_UPDATE_REEXEC",
		"DOCKER_AGENT_SELF_UPDATE_BACKUP",
		"GITHUB_TOKEN",
		"GH_TOKEN",
		"GH_ENTERPRISE_TOKEN",
		"GITHUB_ENTERPRISE_TOKEN",
		"PYTEST_ADDOPTS",
	} {
		assert.NotContains(t, envMap, forbidden)
	}
}

func TestBuildAgentYAML_UsesCustomProviderID(t *testing.T) {
	yaml := buildAgentYAML("http://127.0.0.1:12345", defaultModelID)
	assert.Contains(t, yaml, "api_type: openai_chatcompletions")
	assert.Contains(t, yaml, "provider: acp-tck")
	assert.NotContains(t, yaml, "provider: openai", "provider: openai triggers models.dev lookup on a cold cache")
}

func TestRun_InvokesTCKAndCleansUp(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell stub test is unix-only")
	}

	dir := t.TempDir()
	agentArgsFile := filepath.Join(dir, "agent-args.txt")
	dummyAgent := filepath.Join(dir, "docker-agent")
	require.NoError(t, os.WriteFile(dummyAgent, []byte("#!/bin/sh\nprintf '%s\\n' \"$@\" > "+agentArgsFile+"\nexit 0\n"), 0o700))

	t.Setenv("PYTEST_ADDOPTS", "--collect-only")

	argsFile := filepath.Join(dir, "args.txt")
	envFile := filepath.Join(dir, "env.txt")
	stubTCK := filepath.Join(dir, "stub-acp-tck")
	// Record TCK argv and key env vars, execute the agent command passed after
	// `--` to verify the launcher shim forwards to dummyAgent, then exit with code 3.
	script := "#!/bin/sh\n" +
		"printf '%s\\n' \"$@\" > " + argsFile + "\n" +
		"printf 'HOME=%s\\nTMPDIR=%s\\nTEMP=%s\\nTMP=%s\\nPYTEST_ADDOPTS=%s\\n' \"$HOME\" \"$TMPDIR\" \"$TEMP\" \"$TMP\" \"${PYTEST_ADDOPTS:-}\" > " + envFile + "\n" +
		"while [ \"$#\" -gt 0 ]; do\n" +
		"  if [ \"$1\" = \"--\" ]; then shift; break; fi\n" +
		"  shift\n" +
		"done\n" +
		"\"$@\"\n" +
		"exit 3\n"
	require.NoError(t, os.WriteFile(stubTCK, []byte(script), 0o700))

	reportPath := filepath.Join(dir, "report.json")
	var stdout, stderr bytes.Buffer
	code := run(t.Context(), []string{
		"--binary", dummyAgent,
		"--tck-bin", stubTCK,
		"--report-json", reportPath,
		"-k", "test_initialize",
		"-v",
	}, &stdout, &stderr)

	assert.Equal(t, 3, code, "must propagate acp-tck exit code without masking failures; stderr=%s", stderr.String())

	rawArgs, err := os.ReadFile(argsFile)
	require.NoError(t, err)
	lines := strings.Split(strings.TrimSpace(string(rawArgs)), "\n")

	assert.Contains(t, lines, "--protocol-version")
	assert.Contains(t, lines, "--agent-cwd")
	assert.Contains(t, lines, "--cancel-prompt")
	assert.Contains(t, lines, defaultCancelPrompt)
	assert.Contains(t, lines, "--report-json")
	assert.Contains(t, lines, reportPath)
	assert.Contains(t, lines, "-k")
	assert.Contains(t, lines, "test_initialize")
	assert.Contains(t, lines, "-v")
	assert.Contains(t, lines, "--")
	assert.Contains(t, lines, "serve")
	assert.Contains(t, lines, "acp")
	assert.Contains(t, lines, "--session-db")

	rawAgentArgs, err := os.ReadFile(agentArgsFile)
	require.NoError(t, err)
	agentLines := strings.Split(strings.TrimSpace(string(rawAgentArgs)), "\n")
	assert.Contains(t, agentLines, "serve")
	assert.Contains(t, agentLines, "acp")
	assert.Contains(t, agentLines, "--session-db")

	envBytes, err := os.ReadFile(envFile)
	require.NoError(t, err)
	childEnv := make(map[string]string)
	for line := range strings.SplitSeq(strings.TrimSpace(string(envBytes)), "\n") {
		k, v, ok := strings.Cut(line, "=")
		require.True(t, ok)
		childEnv[k] = v
	}

	tempRoot := filepath.Dir(childEnv["HOME"])
	assert.NotEmpty(t, tempRoot)
	expectedTmp := filepath.Join(tempRoot, "tmp")
	assert.Equal(t, expectedTmp, childEnv["TMPDIR"])
	assert.Equal(t, expectedTmp, childEnv["TEMP"])
	assert.Equal(t, expectedTmp, childEnv["TMP"])
	assert.Empty(t, childEnv["PYTEST_ADDOPTS"], "PYTEST_ADDOPTS must be stripped from child env")
	_, statErr := os.Stat(tempRoot)
	assert.True(t, os.IsNotExist(statErr), "temp dir %s should be cleaned up on exit", tempRoot)
}
