package a2a

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
	"github.com/a2aproject/a2a-go/v2/a2asrv/taskstore"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/a2a/a2astore"
	"github.com/docker/docker-agent/pkg/a2a/pushsender"
	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/servesafety"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/team"
)

func TestRoutableAddr(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		addr string
		want string
	}{
		{"ipv6 wildcard", "[::]:8080", "localhost:8080"},
		{"ipv4 wildcard", "0.0.0.0:8080", "localhost:8080"},
		{"empty host", ":8080", "localhost:8080"},
		{"localhost stays", "localhost:8080", "localhost:8080"},
		{"ipv4 loopback stays", "127.0.0.1:8080", "127.0.0.1:8080"},
		{"specific ip stays", "192.168.1.1:9090", "192.168.1.1:9090"},
		{"hostname stays", "my-host:8080", "my-host:8080"},
		{"invalid addr returned as-is", "not-a-host-port", "not-a-host-port"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, routableAddr(tt.addr))
		})
	}
}

func TestRun_RejectsAutonomousYAMLSafety(t *testing.T) {
	t.Parallel()

	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()

	err = Run(t.Context(), "testdata/autonomous.yaml", "root", filepath.Join(t.TempDir(), "session.db"), offlineRuntimeConfig(), ln, RunOptions{})
	require.ErrorContains(t, err, "--safety autonomous")
}

// TestRun_StopsOnContextCancel: canceling the context must make Run stop
// serving and return, releasing the session store's file handles (otherwise
// t.TempDir cleanup fails on Windows with an open session.db).
func TestRun_StopsOnContextCancel(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", "127.0.0.1:0")
	require.NoError(t, err)

	sessionDB := newTestSessionDB(t)

	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, "testdata/basic.yaml", "root", sessionDB, offlineRuntimeConfig(), ln, RunOptions{})
	}()

	// Cancel only once the server actually serves, so the test exercises a
	// mid-serve shutdown rather than a pre-start one.
	cardURL := "http://" + ln.Addr().String() + a2asrv.WellKnownAgentCardPath
	require.Eventually(t, func() bool {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, cardURL, http.NoBody)
		if err != nil {
			return false
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return false
		}
		defer resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	}, 30*time.Second, 5*time.Millisecond, "A2A server never started serving")

	cancel()

	select {
	case err := <-done:
		require.NoError(t, err, "Run must return nil on context cancellation")
	case <-time.After(30 * time.Second):
		t.Fatal("Run did not return after context cancellation")
	}
}

func TestRun_LoopbackHostGuard(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name       string
		listenAddr string
		token      string
		wantRebind int
	}{
		{name: "loopback_unauthenticated", listenAddr: "127.0.0.1:0", wantRebind: http.StatusForbidden},
		{name: "loopback_authenticated", listenAddr: "127.0.0.1:0", token: "secret", wantRebind: http.StatusOK},
		{name: "non_loopback_unauthenticated", listenAddr: "0.0.0.0:0", wantRebind: http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()

			var lc net.ListenConfig
			ln, err := lc.Listen(ctx, "tcp4", tc.listenAddr)
			require.NoError(t, err)

			sessionDB := newTestSessionDB(t)
			done := make(chan error, 1)
			go func() {
				defer ln.Close()
				done <- Run(ctx, "testdata/basic.yaml", "root", sessionDB, offlineRuntimeConfig(), ln, RunOptions{AuthToken: tc.token})
			}()
			t.Cleanup(func() {
				cancel()
				select {
				case err := <-done:
					assert.NoError(t, err)
				case <-time.After(10 * time.Second):
					t.Error("Run did not return after context cancellation")
				}
			})

			cardURL := fmt.Sprintf("http://127.0.0.1:%d%s", ln.Addr().(*net.TCPAddr).Port, a2asrv.WellKnownAgentCardPath)
			client := &http.Client{}
			doReq := func(host string) int {
				t.Helper()
				req, reqErr := http.NewRequestWithContext(ctx, http.MethodGet, cardURL, http.NoBody)
				require.NoError(t, reqErr)
				req.Host = host
				if tc.token != "" {
					req.Header.Set("Authorization", "Bearer "+tc.token)
				}
				resp, doErr := client.Do(req)
				require.NoError(t, doErr)
				defer resp.Body.Close()
				return resp.StatusCode
			}

			assert.Equal(t, http.StatusOK, doReq("localhost:8082"))
			assert.Equal(t, tc.wantRebind, doReq("rebind.attacker.example:8082"))
		})
	}
}

func TestServerSecurity(t *testing.T) {
	t.Parallel()

	tm := team.New(team.WithAgents(agent.New("root", "test")))
	store := session.NewInMemorySessionStore()
	server, err := newServer(t.Context(), tm, "test.yaml", "root", store, newTestTaskDeps(t), servesafety.Resolved{}, testWorkspaceRoot, "127.0.0.1:0", RunOptions{AuthToken: "secret", CORSOrigin: "https://app.example.com"})
	require.NoError(t, err)

	request := func(method, path string, headers map[string]string) *httptest.ResponseRecorder {
		r := httptest.NewRequestWithContext(t.Context(), method, path, http.NoBody)
		for key, value := range headers {
			r.Header.Set(key, value)
		}
		w := httptest.NewRecorder()
		server.ServeHTTP(w, r)
		return w
	}

	for _, path := range []string{a2asrv.WellKnownAgentCardPath, "/invoke"} {
		response := request(http.MethodGet, path, nil)
		require.Equal(t, http.StatusUnauthorized, response.Code)
		require.Equal(t, "Bearer", response.Header().Get("WWW-Authenticate"))
	}
	response := request(http.MethodGet, a2asrv.WellKnownAgentCardPath, map[string]string{"Authorization": "Bearer secret"})
	require.Equal(t, http.StatusOK, response.Code)

	response = request(http.MethodOptions, "/invoke", map[string]string{
		"Origin": "https://app.example.com", "Access-Control-Request-Method": http.MethodPost,
		"Access-Control-Request-Headers": "authorization,content-type,a2a-version,a2a-extensions",
	})
	require.Equal(t, http.StatusNoContent, response.Code)
	require.Equal(t, "https://app.example.com", response.Header().Get("Access-Control-Allow-Origin"))
	require.Contains(t, response.Header().Get("Access-Control-Allow-Headers"), "Authorization")
	require.Contains(t, response.Header().Get("Access-Control-Allow-Headers"), a2a.SvcParamVersion)
	require.Contains(t, response.Header().Get("Access-Control-Allow-Headers"), a2a.SvcParamExtensions)

	response = request(http.MethodOptions, a2asrv.WellKnownAgentCardPath, map[string]string{
		"Origin": "https://app.example.com", "Access-Control-Request-Method": http.MethodGet,
		"Access-Control-Request-Headers": "authorization",
	})
	require.Equal(t, http.StatusNoContent, response.Code)
	require.Equal(t, "https://app.example.com", response.Header().Get("Access-Control-Allow-Origin"))
	require.Contains(t, response.Header().Get("Access-Control-Allow-Methods"), http.MethodGet)
	require.Contains(t, response.Header().Get("Access-Control-Allow-Headers"), "Authorization")
}

func TestCorsMiddlewareConfigRejectsInvalidOrigin(t *testing.T) {
	t.Parallel()
	_, err := corsMiddlewareConfig("not an origin")
	require.Error(t, err)
}

// A spec mixing a literal origin and a wildcard pattern must allow both. Echo
// ignores AllowOrigins once AllowOriginFunc is set, so the literal origin is
// dropped unless the func also matches literals (regression for #5086).
func TestCorsMiddlewareConfigMixedLiteralAndPattern(t *testing.T) {
	t.Parallel()

	tm := team.New(team.WithAgents(agent.New("root", "test")))
	store := session.NewInMemorySessionStore()
	server, err := newServer(t.Context(), tm, "test.yaml", "root", store, newTestTaskDeps(t), servesafety.Resolved{}, testWorkspaceRoot, "127.0.0.1:0", RunOptions{
		AuthToken:  "secret",
		CORSOrigin: "https://app.example.com,~^https://[a-z]+\\.preview\\.example\\.com$",
	})
	require.NoError(t, err)

	request := func(method string, headers map[string]string) *httptest.ResponseRecorder {
		r := httptest.NewRequestWithContext(t.Context(), method, "/invoke", http.NoBody)
		for key, value := range headers {
			r.Header.Set(key, value)
		}
		w := httptest.NewRecorder()
		server.ServeHTTP(w, r)
		return w
	}

	for _, origin := range []string{"https://app.example.com", "https://staging.preview.example.com"} {
		preflight := request(http.MethodOptions, map[string]string{
			"Origin": origin, "Access-Control-Request-Method": http.MethodPost,
		})
		require.Equal(t, http.StatusNoContent, preflight.Code, "preflight for %s", origin)
		require.Equal(t, origin, preflight.Header().Get("Access-Control-Allow-Origin"), "preflight for %s", origin)

		actual := request(http.MethodPost, map[string]string{"Origin": origin, "Authorization": "Bearer secret"})
		require.Equal(t, origin, actual.Header().Get("Access-Control-Allow-Origin"), "actual response for %s", origin)
	}
}

type failingTaskStore struct {
	taskstore.Store

	failID a2a.TaskID
	err    error
}

func (s *failingTaskStore) Get(ctx context.Context, taskID a2a.TaskID) (*taskstore.StoredTask, error) {
	if taskID == s.failID {
		return nil, s.err
	}
	return s.Store.Get(ctx, taskID)
}

func TestServer_SanitizesInternalErrors(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	store, err := a2astore.New(ctx, t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })

	sender := pushsender.New(pushsender.Config{AllowPrivateNetworks: true})
	t.Cleanup(func() { _ = sender.Close(ctx) })

	deps := taskDeps{
		tasks: &failingTaskStore{
			Store:  store.Tasks(a2asrv.NewTaskStoreAuthenticator()),
			failID: "boom-task",
			err:    errors.New("sqlite: /var/secret/a2a.db: disk I/O error"),
		},
		pushConfigs: store,
		pushSender:  sender,
	}

	_, endpoint := serveA2A(t, deps)
	client := newA2AClient(t, endpoint)

	// Internal store error must be sanitized without leaking internal details.
	_, err = client.GetTask(ctx, &a2a.GetTaskRequest{ID: "boom-task"})
	require.ErrorIs(t, err, a2a.ErrInternalError)
	assert.NotContains(t, err.Error(), "/var/secret/a2a.db")
	assert.NotContains(t, err.Error(), "disk I/O error")

	// Standard A2A sentinel errors must still surface.
	_, err = client.GetTask(ctx, &a2a.GetTaskRequest{ID: "missing-task"})
	require.ErrorIs(t, err, a2a.ErrTaskNotFound)

	// Create a real task, then trigger a validation *a2a.Error from a2astore.Store.Save.
	res, err := client.SendMessage(ctx, &a2a.SendMessageRequest{
		Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("hello")),
	})
	require.NoError(t, err)
	task, ok := res.(*a2a.Task)
	require.True(t, ok, "expected *a2a.Task, got %T", res)

	_, err = client.CreateTaskPushConfig(ctx, &a2a.PushConfig{
		TaskID: task.ID,
		URL:    "ftp://hook.example/cb",
	})
	require.ErrorIs(t, err, a2a.ErrInvalidParams)
	assert.Contains(t, err.Error(), "http or https")
}
