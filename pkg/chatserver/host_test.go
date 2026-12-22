package chatserver

import (
	"context"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/config"
	"github.com/docker/docker-agent/pkg/modelsdev"
)

var hostTestClient = &http.Client{Transport: &http.Transport{}}

// runChatForHostTest runs the server on a loopback listener and returns its
// address once it answers. The guard lives in Run, not newRouter, so the test
// has to go through the real listener wiring.
func runChatForHostTest(t *testing.T, opts Options) string {
	t.Helper()
	t.Setenv("OPENAI_API_KEY", "DUMMY")

	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := ln.Addr().String()

	opts.RunConfig = &config.RuntimeConfig{ModelsDevStoreOverride: modelsdev.NewDatabaseStore(&modelsdev.Database{})}

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		defer ln.Close()
		done <- Run(ctx, "testdata/basic.yaml", opts, ln)
	}()
	t.Cleanup(func() {
		// Graceful shutdown waits for idle connections; drop ours first.
		hostTestClient.CloseIdleConnections()
		cancel()
		assert.NoError(t, waitForChat(t, done))
	})

	waitForChatServer(t, addr)
	return addr
}

func waitForChatServer(t *testing.T, addr string) {
	t.Helper()
	require.Eventually(t, func() bool {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+addr+"/openapi.json", http.NoBody)
		if err != nil {
			return false
		}
		resp, err := hostTestClient.Do(req)
		if err != nil {
			return false
		}
		_ = resp.Body.Close()
		return true
	}, 10*time.Second, 20*time.Millisecond, "chat server on %s never became ready", addr)
}

func openAPIStatus(t *testing.T, addr, host string) int {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+addr+"/openapi.json", http.NoBody)
	require.NoError(t, err)
	req.Host = host
	resp, err := hostTestClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	return resp.StatusCode
}

// An unauthenticated loopback listener is reachable from any page the browser
// can rebind onto 127.0.0.1, so the Host header is the only thing left to
// check. /openapi.json deliberately bypasses bearer auth, which makes it the
// surface the Host guard has to cover. See pkg/server, pkg/agui and
// pkg/ahphost for the same guard.
//
// This covers the wiring, not the guard: it only uses Host values net/http
// transmits verbatim. Values the client rewrites (userinfo, empty) would pass
// for the wrong reason here; TestLoopbackHost in pkg/httpsec sets Host
// directly and owns those cases.
func TestRun_UnauthenticatedLoopbackRejectsRebindingHost(t *testing.T) {
	addr := runChatForHostTest(t, Options{})

	tests := map[string]struct {
		host string
		want int
	}{
		"rebound domain":    {"rebind.attacker.example", http.StatusForbidden},
		"rebound with port": {"rebind.attacker.example:8083", http.StatusForbidden},
		"localhost":         {"localhost", http.StatusOK},
		"ipv4 loopback":     {addr, http.StatusOK},
		"ipv6 loopback":     {"[::1]:8083", http.StatusOK},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, openAPIStatus(t, addr, tc.host))
		})
	}
}

// With an API key the listener no longer depends on the Host check, and
// clients may legitimately reach it through a proxy or a custom hostname.
func TestRun_APIKeyListenerKeepsAnyHost(t *testing.T) {
	addr := runChatForHostTest(t, Options{APIKey: "secret"})

	assert.Equal(t, http.StatusOK, openAPIStatus(t, addr, "proxy.internal.example"))
}
