package a2a

import (
	"context"
	"net"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2asrv"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/config"
)

// runA2AForHostTest runs the server on a loopback listener and returns its
// address once the agent card answers. The guard lives in Run, not newServer,
// so the test has to go through the real listener wiring.
func runA2AForHostTest(t *testing.T, options RunOptions) string {
	t.Helper()
	t.Setenv("OPENAI_API_KEY", "DUMMY")

	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := ln.Addr().String()

	// Register the temp dir before the shutdown cleanup: cleanups run LIFO, so
	// this ordering removes session.db only after Run has closed its stores.
	sessionDB := filepath.Join(t.TempDir(), "session.db")

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, "testdata/basic.yaml", "root", sessionDB, &config.RuntimeConfig{}, ln, options)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			assert.NoError(t, err)
		case <-time.After(10 * time.Second):
			t.Error("A2A server did not shut down")
		}
	})

	waitForA2A(t, addr)
	return addr
}

func waitForA2A(t *testing.T, addr string) {
	t.Helper()
	require.Eventually(t, func() bool {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+addr+a2asrv.WellKnownAgentCardPath, http.NoBody)
		if err != nil {
			return false
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return false
		}
		_ = resp.Body.Close()
		return true
	}, 10*time.Second, 20*time.Millisecond, "A2A server on %s never became ready", addr)
}

func cardStatus(t *testing.T, addr, host, token string) int {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+addr+a2asrv.WellKnownAgentCardPath, http.NoBody)
	require.NoError(t, err)
	req.Host = host
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	return resp.StatusCode
}

// An unauthenticated loopback listener is reachable from any page the browser
// can rebind onto 127.0.0.1, so the Host header is the only thing left to
// check. See pkg/server, pkg/agui and pkg/ahphost for the same guard.
//
// This covers the wiring, not the guard: it only uses Host values net/http
// transmits verbatim. Values the client rewrites (userinfo, empty) would pass
// for the wrong reason here; TestLoopbackHost in pkg/httpsec sets Host
// directly and owns those cases.
func TestRun_UnauthenticatedLoopbackRejectsRebindingHost(t *testing.T) {
	addr := runA2AForHostTest(t, RunOptions{})

	tests := map[string]struct {
		host string
		want int
	}{
		"rebound domain":    {"rebind.attacker.example", http.StatusForbidden},
		"rebound with port": {"rebind.attacker.example:8082", http.StatusForbidden},
		"localhost":         {"localhost", http.StatusOK},
		"ipv4 loopback":     {addr, http.StatusOK},
		"ipv6 loopback":     {"[::1]:8082", http.StatusOK},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, cardStatus(t, addr, tc.host, ""))
		})
	}
}

// With a bearer token the listener no longer depends on the Host check, and
// clients may legitimately reach it through a proxy or a custom hostname.
func TestRun_AuthenticatedListenerKeepsAnyHost(t *testing.T) {
	addr := runA2AForHostTest(t, RunOptions{AuthToken: "secret"})

	assert.Equal(t, http.StatusOK, cardStatus(t, addr, "proxy.internal.example", "secret"),
		"a token-protected listener must stay reachable behind a proxy hostname")
	assert.Equal(t, http.StatusUnauthorized, cardStatus(t, addr, "proxy.internal.example", ""),
		"bearer auth still applies")
}
