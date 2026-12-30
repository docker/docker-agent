package mcp

import (
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	gomcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/config"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/environment"
)

func TestCreateToolSetStandaloneSSE(t *testing.T) {
	t.Parallel()

	for _, enabled := range []bool{false, true} {
		runConfig := &config.RuntimeConfig{EnvProviderOverride: environment.NewMapEnvProvider(nil)}
		toolset := latest.Toolset{
			Type:   "mcp",
			Remote: latest.Remote{URL: "https://mcp.example.com/mcp", TransportType: "streamable-http", StandaloneSSE: enabled},
		}

		ts, err := CreateToolSet(WithOAuthTokenStore(t.Context(), NewInMemoryTokenStore()), toolset, runConfig)
		require.NoError(t, err)

		client, ok := ts.(*Toolset).mcpClient.(*remoteMCPClient)
		require.True(t, ok)
		client.mu.RLock()
		got := client.standaloneSSE
		client.mu.RUnlock()
		assert.Equal(t, enabled, got)
	}
}

func TestRemoteClientStandaloneSSEOpensGetStream(t *testing.T) {
	t.Parallel()

	for _, enabled := range []bool{false, true} {
		t.Run(map[bool]string{false: "disabled", true: "enabled"}[enabled], func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				var gets atomic.Int32
				gotGET := make(chan struct{})
				var gotGETOnce sync.Once
				handler := gomcp.NewStreamableHTTPHandler(func(*http.Request) *gomcp.Server {
					return gomcp.NewServer(&gomcp.Implementation{Name: "test", Version: "1.0.0"}, nil)
				}, nil)
				baseURL, tr, cleanup := newPipeHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Method == http.MethodGet {
						gets.Add(1)
						gotGETOnce.Do(func() { close(gotGET) })
					}
					handler.ServeHTTP(w, r)
				}))
				defer cleanup()

				client := newRemoteClient(baseURL, "streamable-http", nil, NewInMemoryTokenStore(), nil, true, nil)
				client.baseTransport = tr
				client.SetStandaloneSSE(enabled)
				_, err := client.Initialize(t.Context(), nil)
				require.NoError(t, err)
				defer func() { _ = client.Close(t.Context()) }()

				if enabled {
					select {
					case <-gotGET:
					case <-time.After(5 * time.Second):
						t.Fatal("standalone SSE GET stream was not opened")
					}
					assert.Positive(t, gets.Load())
					return
				}
				synctest.Sleep(200 * time.Millisecond)
				synctest.Wait()
				assert.Zero(t, gets.Load())
			})
		})
	}
}
